package projects_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/projects"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

// The project page tiles: empty state, conditional chips, most recently active first, outsiders see nothing.
func TestProjectPageBoardTiles(t *testing.T) {
	e, _, owner, plain := setup(t)
	p := call[projects.Project](t, e, "project.create", projects.CreateIn{Name: "Tiles"})
	quiet := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: p.ID, Name: "Quiet board"})
	busy := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: p.ID, Name: "Busy board"})
	empty := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: p.ID, Name: "Empty board"})
	for _, b := range []boards.Board{quiet, busy} {
		l := call[boards.List](t, e, "list.create", boards.ListCreateIn{BoardID: b.ID, Name: "Todo"})
		if _, err := e.DB.Exec(`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES(?,?,?,1,'Hidden card title',?,?)`,
			db.NewID(), b.ID, l.ID, db.Now(), db.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// activity: busy is newest, quiet went silent long ago, empty in between
	_, _ = e.DB.Exec(`UPDATE actions SET created_at='2020-01-01T00:00:00Z' WHERE board_id=?`, quiet.ID)
	_, _ = e.DB.Exec(`UPDATE actions SET created_at='2021-01-01T00:00:00Z' WHERE board_id=?`, empty.ID)
	get := func(u *ops.Principal) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		web.Mount(mux, func(r *http.Request) *ops.Env { c := *testutil.As(e, u); c.Req = r; c.Ctx = r.Context(); return &c })
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/projects/"+p.ID, nil))
		return w
	}
	w := get(owner)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("code %d: %s", w.Code, body)
	}
	bi, ei, qi := strings.Index(body, "Busy board"), strings.Index(body, "Empty board"), strings.Index(body, "Quiet board")
	if bi < 0 || !(bi < ei && ei < qi) {
		t.Fatalf("order busy=%d empty=%d quiet=%d (want most recently active first)", bi, ei, qi)
	}
	if strings.Index(body, "+ Create board") < qi {
		t.Fatal("the Create board tile stays last")
	}
	if !strings.Contains(body, "No cards yet") || !strings.Contains(body, `class="sr-only">: 1 open card, `) {
		t.Fatalf("empty state / sentence missing:\n%s", body)
	}
	if !strings.Contains(body, `class="projects-pulse"`) || !strings.Contains(body, `Project pulse: 3 boards, 2 open cards`) {
		t.Fatalf("project pulse banner missing:\n%s", body)
	}
	if !strings.Contains(body, `/projects/`+p.ID+`/calendar`) {
		t.Fatal("project page missing Calendar link")
	}
	if !strings.Contains(body, `data-children-url="/ui/projects/`+p.ID+`/children"`) {
		t.Fatal("project page missing data-children-url")
	}
	if !strings.Contains(body, `id="projects-boards-body"`) {
		t.Fatal("project page missing #projects-boards-body wrapper")
	}
	for _, no := range []string{"overdue", "due this week", "claimed", "listening", "0 open", "Hidden card title"} {
		if strings.Contains(body, no) {
			t.Errorf("page must not contain %q when the count is 0 (or card names ever)", no)
		}
	}
	if strings.Count(body, `class="projects-board pb"`) != 3 || strings.Count(body, "<a class=\"projects-board") != 3 {
		t.Fatal("each tile is exactly one link")
	}
	// an outsider gets no tiles (project not found)
	if w := get(plain); w.Code == 200 && strings.Contains(w.Body.String(), "Busy board") {
		t.Fatal("outsider sees board tiles")
	}
}

func TestProjectPageLiveDwellMs(t *testing.T) {
	e, _, owner, _ := setup(t)
	p := call[projects.Project](t, e, "project.create", projects.CreateIn{Name: "Dwell"})
	get := func() string {
		mux := http.NewServeMux()
		web.Mount(mux, func(r *http.Request) *ops.Env { c := *testutil.As(e, owner); c.Req = r; c.Ctx = r.Context(); return &c })
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/projects/"+p.ID, nil))
		if w.Code != 200 {
			t.Fatalf("code %d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	// Default (0): no data-dwell-ms attribute emitted.
	if body := get(); strings.Contains(body, `data-dwell-ms=`) {
		t.Fatalf("expected no data-dwell-ms for default preference, got:\n%s", body)
	}

	// Configured (15s): emits data-dwell-ms="15000".
	if _, err := e.DB.Exec(`UPDATE users SET live_toast_seconds=15 WHERE id=?`, owner.UserID); err != nil {
		t.Fatal(err)
	}
	if body := get(); !strings.Contains(body, `data-dwell-ms="15000"`) {
		t.Fatalf("expected data-dwell-ms=\"15000\", got:\n%s", body)
	}

	// Above max (90s): clamped to 60s -> data-dwell-ms="60000".
	if _, err := e.DB.Exec(`UPDATE users SET live_toast_seconds=90 WHERE id=?`, owner.UserID); err != nil {
		t.Fatal(err)
	}
	if body := get(); !strings.Contains(body, `data-dwell-ms="60000"`) {
		t.Fatalf("expected clamped data-dwell-ms=\"60000\", got:\n%s", body)
	}

	// Below minimum (2s): treated as default (attribute omitted).
	if _, err := e.DB.Exec(`UPDATE users SET live_toast_seconds=2 WHERE id=?`, owner.UserID); err != nil {
		t.Fatal(err)
	}
	if body := get(); strings.Contains(body, `data-dwell-ms=`) {
		t.Fatalf("expected no data-dwell-ms for sub-min value, got:\n%s", body)
	}
}

func TestProjectTilesRefreshBodyAndEmptyState(t *testing.T) {
	e, _, owner, _ := setup(t)
	p := call[projects.Project](t, e, "project.create", projects.CreateIn{Name: "LiveTiles"})
	yes := true
	pub := call[projects.Project](t, e, "project.setPublic", projects.SetPublicIn{ID: p.ID, IsPublic: &yes})
	token := pub.PublicToken
	if token == "" {
		got, err := projects.Get(e, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		token = got.PublicToken
	}

	get := func(u *ops.Principal, path string) string {
		mux := http.NewServeMux()
		web.Mount(mux, func(r *http.Request) *ops.Env { c := *testutil.As(e, u); c.Req = r; c.Ctx = r.Context(); return &c })
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Fatalf("GET %s code %d: %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	// Project page carries data-children-url and hidden #plive-refresh-btn by default.
	pageBody := get(owner, "/projects/"+p.ID)
	if !strings.Contains(pageBody, `data-children-url="/ui/projects/`+p.ID+`/children"`) {
		t.Fatalf("missing data-children-url on project page:\n%s", pageBody)
	}
	if !strings.Contains(pageBody, `id="plive-refresh-btn"`) || !strings.Contains(pageBody, `data-plive-refresh hidden>`) {
		t.Fatalf("expected hidden #plive-refresh-btn on project page:\n%s", pageBody)
	}

	// 0 boards: auth & public tiles wrap grid + empty state in #projects-boards-body and emit OOB pulse.
	for _, tc := range []struct {
		name string
		u    *ops.Principal
		path string
	}{
		{"auth empty", owner, "/ui/projects/" + p.ID + "/tiles"},
		{"public empty", nil, "/public/projects/" + token + "/tiles"},
	} {
		body := get(tc.u, tc.path)
		if !strings.Contains(body, `id="projects-boards-body"`) || !strings.Contains(body, `id="projects-boards-grid"`) {
			t.Fatalf("%s: missing #projects-boards-body or #projects-boards-grid:\n%s", tc.name, body)
		}
		if !strings.Contains(body, `class="empty-state"`) {
			t.Fatalf("%s: expected .empty-state when 0 boards:\n%s", tc.name, body)
		}
		if !strings.Contains(body, `id="projects-pulse-wrap"`) || !strings.Contains(body, `hx-swap-oob="outerHTML"`) {
			t.Fatalf("%s: missing OOB #projects-pulse-wrap:\n%s", tc.name, body)
		}
		if strings.Index(body, `id="projects-boards-body"`) > strings.Index(body, `class="empty-state"`) {
			t.Fatalf("%s: .empty-state must sit inside #projects-boards-body:\n%s", tc.name, body)
		}
	}

	// >=1 board: auth & public tiles wrap grid in #projects-boards-body, omit .empty-state, and emit OOB pulse.
	call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: p.ID, Name: "Alpha Board"})
	for _, tc := range []struct {
		name string
		u    *ops.Principal
		path string
	}{
		{"auth non-empty", owner, "/ui/projects/" + p.ID + "/tiles"},
		{"public non-empty", nil, "/public/projects/" + token + "/tiles"},
	} {
		body := get(tc.u, tc.path)
		if !strings.Contains(body, `id="projects-boards-body"`) || !strings.Contains(body, `id="projects-boards-grid"`) {
			t.Fatalf("%s: missing #projects-boards-body or #projects-boards-grid:\n%s", tc.name, body)
		}
		if !strings.Contains(body, "Alpha Board") {
			t.Fatalf("%s: missing board tile:\n%s", tc.name, body)
		}
		if strings.Contains(body, `class="empty-state"`) {
			t.Fatalf("%s: unexpected .empty-state when >=1 board:\n%s", tc.name, body)
		}
		if !strings.Contains(body, `id="projects-pulse-wrap"`) || !strings.Contains(body, `hx-swap-oob="outerHTML"`) {
			t.Fatalf("%s: missing OOB #projects-pulse-wrap:\n%s", tc.name, body)
		}
	}
}
