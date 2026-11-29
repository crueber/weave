package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/events"
	"github.com/crueber/weave/internal/ops"
)

func openFeedTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "feed.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func makeFeedRow(t *testing.T, seq int64, env events.Envelope) events.Row {
	t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return events.Row{
		Seq:     seq,
		Type:    env.Type,
		BoardID: env.BoardID,
		Raw:     string(b),
	}
}

func TestProjectFeedBatchedLookupsAndSharedCache(t *testing.T) {
	d := openFeedTestDB(t)
	ctx := context.Background()

	// Seed 1 project, 3 boards, lists per board (active + closed), board-local labels,
	// a project-wide label, and a foreign project's board+label to verify zero cross-board leaks.
	stmts := []string{
		`INSERT INTO projects(id,name,created_at) VALUES('p1','Proj','2026-01-01T00:00:00Z'),('p2','Other','2026-01-01T00:00:00Z')`,
		`INSERT INTO boards(id,project_id,name,position,created_at) VALUES
			('b1','p1','Board One',1,'2026-01-01T00:00:00Z'),
			('b2','p1','Board Two',2,'2026-01-01T00:00:00Z'),
			('b3','p1','Board Three',3,'2026-01-01T00:00:00Z'),
			('bf','p2','Foreign Board',1,'2026-01-01T00:00:00Z')`,
		`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES
			('l1a','b1','active',1,'Backlog','2026-01-01T00:00:00Z'),
			('l1b','b1','closed',2,'Shipped','2026-01-01T00:00:00Z'),
			('l2a','b2','active',1,'In Progress','2026-01-01T00:00:00Z'),
			('l3a','b3','closed',1,'Archived Done','2026-01-01T00:00:00Z'),
			('lfa','bf','active',1,'Secret List','2026-01-01T00:00:00Z')`,
		`INSERT INTO labels(id,board_id,project_id,name,color,position,created_at) VALUES
			('lab1','b1',NULL,'Bug','berry-red',1,'2026-01-01T00:00:00Z'),
			('lab2','b2',NULL,'Docs','lagoon-blue',1,'2026-01-01T00:00:00Z'),
			('labp',NULL,'p1','SharedProj','bright-moss',1,'2026-01-01T00:00:00Z'),
			('labf','bf',NULL,'ForeignLabel','egg-yellow',1,'2026-01-01T00:00:00Z')`,
		`INSERT INTO users(id,email,name,role,created_at) VALUES('u1','a@x.io','Alice','boardUser','2026-01-01T00:00:00Z')`,
	}
	for _, s := range stmts {
		if _, err := d.ExecContext(ctx, s); err != nil {
			t.Fatalf("seed %q: %v", s, err)
		}
	}

	meta := map[string]boardMeta{
		"b1": {ID: "b1", Name: "Board One"},
		"b2": {ID: "b2", Name: "Board Two"},
		"b3": {ID: "b3", Name: "Board Three"},
	}

	rows := []events.Row{
		makeFeedRow(t, 1, events.Envelope{
			Type: "card.created", BoardID: "b1", ListID: "l1a", CardID: "c1",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"name": "Card 1"},
		}),
		makeFeedRow(t, 2, events.Envelope{
			Type: "card.moved", BoardID: "b1", FromListID: "l1a", ToListID: "l1b", CardID: "c1",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"name": "Card 1"},
		}),
		makeFeedRow(t, 3, events.Envelope{
			Type: "card.created", BoardID: "b2", ListID: "l2a", CardID: "c2",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"name": "Card 2"},
		}),
		makeFeedRow(t, 4, events.Envelope{
			Type: "card.moved", BoardID: "b3", FromListID: "l1a", ToListID: "l3a", CardID: "c3",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"name": "Card 3"},
		}),
		// Board-local label removed on b1, board-local label on b2, project-wide label on b3,
		// and a bogus foreign label referenced on b1 (must NOT resolve ForeignLabel!).
		makeFeedRow(t, 5, events.Envelope{
			Type: "label.removed", BoardID: "b1", CardID: "c1",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"labelId": "lab1"},
		}),
		makeFeedRow(t, 6, events.Envelope{
			Type: "label.removed", BoardID: "b2", CardID: "c2",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"labelId": "lab2"},
		}),
		makeFeedRow(t, 7, events.Envelope{
			Type: "label.removed", BoardID: "b3", CardID: "c3",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"labelId": "labp"},
		}),
		makeFeedRow(t, 8, events.Envelope{
			Type: "label.removed", BoardID: "b1", CardID: "c1",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"labelId": "labf"},
		}),
		// Foreign list ID referenced on b2 must NOT resolve Secret List.
		makeFeedRow(t, 9, events.Envelope{
			Type: "card.created", BoardID: "b2", ListID: "lfa", CardID: "c4",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"name": "Card 4"},
		}),
	}

	cache := feedCacheFor(d)
	p1 := newProjectFeedProjector(d, feedAuth, meta)
	items := p1.Project(ctx, rows)
	if len(items) != len(rows) {
		t.Fatalf("got %d items, want %d", len(items), len(rows))
	}

	// Verify batched query count: 3 boards resolved in exactly 1 lists query and 1 labels query!
	if got := cache.listQueries.Load(); got != 1 {
		t.Fatalf("listQueries = %d, want 1 batched query across 3 boards", got)
	}
	if got := cache.labelQueries.Load(); got != 1 {
		t.Fatalf("labelQueries = %d, want 1 batched query across 3 boards", got)
	}

	// Verify every projected verb & board scoping.
	wantVerbs := []string{
		"added to Backlog",
		"closed in Shipped",
		"added to In Progress",
		"closed in Archived Done",
		"removed label Bug",
		"removed label Docs",
		"removed label SharedProj",
		"removed a label", // labf belongs to bf, NOT b1 -> must not leak!
		"created",         // lfa belongs to bf, NOT b2 -> must not leak!
	}
	for i, want := range wantVerbs {
		if items[i].Verb != want {
			t.Errorf("item[%d] verb = %q, want %q (item=%+v)", i, items[i].Verb, want, items[i])
		}
	}

	// Verify 12 concurrent viewers projecting the same batch share the cached metadata (zero extra SQL queries).
	var wg sync.WaitGroup
	for v := 0; v < 12; v++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pv := newProjectFeedProjector(d, feedAuth, meta)
			got := pv.Project(ctx, rows)
			if len(got) != len(rows) {
				t.Errorf("viewer got %d items, want %d", len(got), len(rows))
				return
			}
			for i, want := range wantVerbs {
				if got[i].Verb != want {
					t.Errorf("viewer item[%d] verb = %q, want %q", i, got[i].Verb, want)
				}
			}
		}()
	}
	wg.Wait()

	if got := cache.listQueries.Load(); got != 1 {
		t.Fatalf("after 12 concurrent viewers, listQueries = %d, want 1", got)
	}
	if got := cache.labelQueries.Load(); got != 1 {
		t.Fatalf("after 12 concurrent viewers, labelQueries = %d, want 1", got)
	}

	// Verify invalidation on list.updated re-queries the updated list name.
	if _, err := d.ExecContext(ctx, `UPDATE lists SET name='Ready Now' WHERE id='l1a'`); err != nil {
		t.Fatal(err)
	}
	p2 := newProjectFeedProjector(d, feedAuth, meta)
	updatedRows := []events.Row{
		makeFeedRow(t, 10, events.Envelope{
			Type: "list.updated", BoardID: "b1", ListID: "l1a",
			Actor: events.Actor{ID: "u1", Name: "Alice"},
			Data:  map[string]any{"autoArchived": 2},
		}),
	}
	updItems := p2.Project(ctx, updatedRows)
	if len(updItems) != 1 || updItems[0].Detail != "Ready Now" {
		t.Fatalf("list.updated invalidation failed: %+v", updItems)
	}
	if got := cache.listQueries.Load(); got != 2 {
		t.Fatalf("expected 1 re-query after list.updated invalidation, listQueries=%d", got)
	}
}

func TestProjectFeedLogsQueryErrors(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOut)

	p := newProjectFeedProjector(d, feedAuth, map[string]boardMeta{"b1": {ID: "b1", Name: "B1"}})
	p.lookupLists(context.Background(), map[string]map[string]struct{}{"b1": {"l1": {}}})
	p.lookupLabels(context.Background(), map[string]map[string]struct{}{"b1": {"lab1": {}}})
	p.lookupUsers(context.Background(), map[string]struct{}{"u1": {}})
	p.lookupCardNames(context.Background(), map[string]struct{}{"c1": {}})

	logged := buf.String()
	for _, want := range []string{
		"project feed: lookupLists:",
		"project feed: lookupLabels:",
		"project feed: lookupUsers:",
		"project feed: lookupCardNames:",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("missing expected log %q in %q", want, logged)
		}
	}
}

type trackingReadCloser struct {
	*bytes.Reader
	closed atomic.Bool
}

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

func TestBoardBackgroundServeOpCachingAndStreaming(t *testing.T) {
	payload := []byte("fake-png-stream-payload")
	var lastReader *trackingReadCloser

	s := &Server{}
	emptyType := reflect.TypeOf(struct{}{})
	op := &ops.Op{
		Name:   "test.serveop.stream.bg",
		Method: "GET",
		Path:   "/test-serveop-bg",
		Auth:   ops.AuthPublic,
		In:     emptyType,
		Handler: func(e *ops.Env, _ any) (any, error) {
			rc := &trackingReadCloser{Reader: bytes.NewReader(payload)}
			lastReader = rc
			return &ops.Stream{
				Name:         "img1.png",
				ContentType:  "image/png",
				ETag:         `"bg-img1-original"`,
				CacheControl: "private, max-age=86400, immutable",
				Reader:       rc,
			}, nil
		},
	}

	// 1. Fresh GET streams body, closes Reader, sets ETag & Cache-Control.
	rec := httptest.NewRecorder()
	s.serveOp(op, rec, httptest.NewRequest(http.MethodGet, "/api/v1/test-serveop-bg", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("body = %q, want %q", rec.Body.Bytes(), payload)
	}
	if !lastReader.closed.Load() {
		t.Fatal("stream Reader was not closed after 200 response")
	}
	if got := rec.Header().Get("ETag"); got != `"bg-img1-original"` {
		t.Fatalf("ETag = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=86400, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}

	// 2. Conditional GET with matching If-None-Match returns 304, empty body, and still closes Reader.
	for _, inm := range []string{`"bg-img1-original"`, `W/"bg-img1-original"`, `*`} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/test-serveop-bg", nil)
		req.Header.Set("If-None-Match", inm)
		rec304 := httptest.NewRecorder()
		s.serveOp(op, rec304, req)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match %q: status = %d, want 304", inm, rec304.Code)
		}
		if rec304.Body.Len() != 0 {
			t.Fatalf("304 body not empty: %d bytes", rec304.Body.Len())
		}
		if !lastReader.closed.Load() {
			t.Fatalf("stream Reader was not closed after 304 response (%q)", inm)
		}
		if got := rec304.Header().Get("Cache-Control"); got != "private, max-age=86400, immutable" {
			t.Fatalf("304 Cache-Control = %q", got)
		}
	}

	// 3. Stream without CacheControl defaults to no-store.
	noStoreOp := &ops.Op{
		Name:   "test.serveop.stream.nostore",
		Method: "GET",
		Path:   "/test-serveop-nostore",
		Auth:   ops.AuthPublic,
		In:     emptyType,
		Handler: func(e *ops.Env, _ any) (any, error) {
			return &ops.Stream{Name: "doc.txt", ContentType: "text/plain", Reader: io.NopCloser(strings.NewReader("hi"))}, nil
		},
	}
	recNoStore := httptest.NewRecorder()
	s.serveOp(noStoreOp, recNoStore, httptest.NewRequest(http.MethodGet, "/api/v1/test-serveop-nostore", nil))
	if got := recNoStore.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("default Cache-Control = %q, want no-store", got)
	}
}
