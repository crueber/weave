package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/events"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

// Global registry of active public project stream registries so domain mutations
// (project.setPublic, project.delete, board.update publicExcluded) can trigger an
// instant kill-switch across any running Server instance without import cycles.
var (
	pubRegMu sync.Mutex
	pubRegs  = map[*publicProjectRegistry]struct{}{}
)

// RevokePublicProject immediately terminates all active public SSE broadcasters and
// disconnects connected anonymous viewers for projectID.
func RevokePublicProject(projectID string) {
	if projectID == "" {
		return
	}
	pubRegMu.Lock()
	regs := make([]*publicProjectRegistry, 0, len(pubRegs))
	for r := range pubRegs {
		regs = append(regs, r)
	}
	pubRegMu.Unlock()
	for _, r := range regs {
		r.Revoke(projectID)
	}
}

type pubFrame struct {
	seq   string
	event string
	data  []byte
}

type publicSub struct {
	ch chan pubFrame
}

// publicProjectBroadcaster runs ONE SQLite actions poller for an active public project
// and fans projected, privacy-redacted project.activity frames out in memory to every
// connected anonymous viewer. Tears down automatically when subscriber count reaches 0.
type publicProjectBroadcaster struct {
	db        *db.DB
	hub       *realtime.Hub
	projectID string
	level     string

	mu     sync.Mutex
	subs   map[*publicSub]struct{}
	closed bool
	cancel context.CancelFunc
}

type publicProjectRegistry struct {
	db  *db.DB
	hub *realtime.Hub

	mu    sync.Mutex
	rooms map[string]*publicProjectBroadcaster // projectID -> active broadcaster
}

func newPublicProjectRegistry(d *db.DB, hub *realtime.Hub) *publicProjectRegistry {
	r := &publicProjectRegistry{db: d, hub: hub, rooms: map[string]*publicProjectBroadcaster{}}
	pubRegMu.Lock()
	pubRegs[r] = struct{}{}
	pubRegMu.Unlock()
	return r
}

func (r *publicProjectRegistry) Subscribe(projectID, level string) (*publicSub, func()) {
	r.mu.Lock()
	b := r.rooms[projectID]
	if b == nil {
		ctx, cancel := context.WithCancel(context.Background())
		b = &publicProjectBroadcaster{
			db:        r.db,
			hub:       r.hub,
			projectID: projectID,
			level:     level,
			subs:      map[*publicSub]struct{}{},
			cancel:    cancel,
		}
		r.rooms[projectID] = b
		go b.run(ctx, r)
	}
	sub := &publicSub{ch: make(chan pubFrame, 32)}
	b.mu.Lock()
	b.subs[sub] = struct{}{}
	b.mu.Unlock()
	r.mu.Unlock()

	var once sync.Once
	return sub, func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			b.mu.Lock()
			delete(b.subs, sub)
			empty := len(b.subs) == 0
			b.mu.Unlock()
			if empty && r.rooms[projectID] == b {
				delete(r.rooms, projectID)
				b.cancel()
			}
		})
	}
}

func (r *publicProjectRegistry) Revoke(projectID string) {
	r.mu.Lock()
	b := r.rooms[projectID]
	delete(r.rooms, projectID)
	r.mu.Unlock()
	if b != nil {
		b.revoke()
	}
}

func (b *publicProjectBroadcaster) revoke() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	for sub := range b.subs {
		select {
		case sub.ch <- pubFrame{event: "revoked", data: []byte(`{}`)}:
		default:
		}
		close(sub.ch)
	}
	b.subs = map[*publicSub]struct{}{}
	b.mu.Unlock()
	b.cancel()
}

func (b *publicProjectBroadcaster) broadcast(f pubFrame) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	for sub := range b.subs {
		select {
		case sub.ch <- f:
		default:
			// Drop oldest frame for a slow viewer rather than ever blocking other viewers.
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- f:
			default:
			}
		}
	}
}

func (b *publicProjectBroadcaster) loadBoards(ctx context.Context) (active bool, level string, ids []string, meta map[string]boardMeta) {
	var isPub, live bool
	err := b.db.QueryRowContext(ctx, `SELECT COALESCE(is_public,0),COALESCE(public_live_activity,1),COALESCE(public_level,'summary') FROM projects WHERE id=?`, b.projectID).
		Scan(&isPub, &live, &level)
	if err != nil || !isPub || !live {
		return false, "", nil, nil
	}
	rows, err := b.db.QueryContext(ctx, `SELECT id, name, COALESCE(color,'') FROM boards WHERE project_id=? AND is_template=0 AND COALESCE(public_excluded,0)=0`, b.projectID)
	if err != nil {
		return true, level, nil, map[string]boardMeta{}
	}
	defer rows.Close()
	meta = map[string]boardMeta{}
	for rows.Next() {
		var bm boardMeta
		var rawCol string
		if rows.Scan(&bm.ID, &bm.Name, &rawCol) == nil {
			bm.Color = normalizeBoardColor(rawCol)
			ids = append(ids, bm.ID)
			meta[bm.ID] = bm
		}
	}
	return true, level, ids, meta
}

func (b *publicProjectBroadcaster) resolvePublicActors(ctx context.Context, ids []string) map[string]projectActivityActor {
	out := make(map[string]projectActivityActor, len(ids))
	if len(ids) == 0 {
		return out
	}
	args := make([]any, 0, len(ids))
	ph := make([]string, 0, len(ids))
	for _, id := range ids {
		ph = append(ph, "?")
		args = append(args, id)
	}
	rows, err := b.db.QueryContext(ctx, `SELECT id, name, is_agent, COALESCE(public_name_mode,'default'), COALESCE(public_display_name,'') FROM users WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, mode, alias string
		var isAgent bool
		if rows.Scan(&id, &name, &isAgent, &mode, &alias) != nil {
			continue
		}
		if isAgent {
			out[id] = projectActivityActor{Name: name, IsAgent: true}
			continue
		}
		switch mode {
		case "anonymous":
			out[id] = projectActivityActor{Name: "Anonymous", Anon: true}
		case "alias":
			shown := strings.TrimSpace(alias)
			if shown == "" {
				shown = name
			}
			out[id] = projectActivityActor{ID: id, Name: shown}
		default:
			out[id] = projectActivityActor{ID: id, Name: name}
		}
	}
	return out
}

func (b *publicProjectBroadcaster) run(ctx context.Context, reg *publicProjectRegistry) {
	ticks, cancelTicks := b.hub.SubscribeTicks()
	defer cancelTicks()

	active, level, boardIDs, meta := b.loadBoards(ctx)
	if !active {
		reg.Revoke(b.projectID)
		return
	}
	prof := feedPublicSummary
	if level == "full" {
		prof = feedPublicFull
	}
	projector := newProjectFeedProjector(b.db, prof, meta)
	projector.actorResolver = b.resolvePublicActors

	// Live-only: public SSE never replays historical actions.
	last := events.LastSeq(ctx, b.db)

	drain := func() bool {
		if len(boardIDs) == 0 {
			if cur := events.LastSeq(ctx, b.db); cur > last {
				last = cur
			}
			return true
		}
		for {
			rows, err := events.Query(ctx, b.db, events.Filter{Since: last, Boards: boardIDs})
			if err != nil {
				return false
			}
			boardChanged := false
			for _, row := range rows {
				last = row.Seq
				if strings.HasPrefix(row.Type, "board.") {
					boardChanged = true
				}
			}
			if boardChanged {
				var ok bool
				ok, level, boardIDs, meta = b.loadBoards(ctx)
				if !ok {
					reg.Revoke(b.projectID)
					return false
				}
				if level == "full" {
					projector.profile = feedPublicFull
				} else {
					projector.profile = feedPublicSummary
				}
				projector.SetBoards(meta)
			}
			items := projector.Project(ctx, rows)
			for _, item := range items {
				data, err := json.Marshal(item)
				if err != nil {
					continue
				}
				b.broadcast(pubFrame{seq: item.Seq, event: "project.activity", data: data})
			}
			if len(rows) < 500 {
				return true
			}
		}
	}

	poll := time.NewTicker(2 * time.Second)
	defer poll.Stop()
	refresh := time.NewTicker(5 * time.Second)
	defer refresh.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			if !drain() {
				return
			}
		case <-poll.C:
			if !drain() {
				return
			}
		case <-refresh.C:
			ok, lv, ids, m := b.loadBoards(ctx)
			if !ok {
				reg.Revoke(b.projectID)
				return
			}
			boardIDs, meta = ids, m
			if lv == "full" {
				projector.profile = feedPublicFull
			} else {
				projector.profile = feedPublicSummary
			}
			projector.SetBoards(meta)
		}
	}
}

func (s *Server) pubReg() *publicProjectRegistry {
	s.pubOnce.Do(func() { s.pubStreams = newPublicProjectRegistry(s.DB, s.Hub) })
	return s.pubStreams
}

// ssePublicProject serves GET /public/projects/{token}/events and GET /p/{slug}/events.
func (s *Server) ssePublicProject(w http.ResponseWriter, r *http.Request, bySlug bool) {
	ref := strings.TrimSpace(r.PathValue("token"))
	col := "public_token"
	if bySlug {
		ref = strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		col = "public_slug"
	}
	if ref == "" {
		apiErr(w, ops.NotFound("project"))
		return
	}

	var projectID, level string
	var live bool
	err := s.DB.QueryRowContext(r.Context(), `SELECT id, COALESCE(public_level,'summary'), COALESCE(public_live_activity,1) FROM projects WHERE is_public=1 AND `+col+`=?`, ref).
		Scan(&projectID, &level, &live)
	if err != nil || !live {
		apiErr(w, ops.NotFound("project"))
		return
	}

	lim := s.lim()
	ip := lim.clientIP(r)
	release, ok := lim.acquirePublicStream(ip)
	if !ok {
		w.Header().Set("Retry-After", "10")
		apiErr(w, &ops.Error{Status: http.StatusTooManyRequests, Code: "too_many_streams",
			Msg: "too many public live streams open right now; try again shortly"})
		return
	}
	defer release()

	fl, ok := w.(http.Flusher)
	if !ok {
		apiErr(w, fmt.Errorf("streaming unsupported"))
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	sub, unsub := s.pubReg().Subscribe(projectID, level)
	defer unsub()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Robots-Tag", "noindex, nofollow")

	if _, err := fmt.Fprintf(w, "event: ready\ndata: {\"serverTime\":%q}\n\n", time.Now().UTC().Format(time.RFC3339)); err != nil {
		return
	}
	fl.Flush()

	beat := time.NewTicker(20 * time.Second)
	defer beat.Stop()

	var maxLife <-chan time.Time
	if lim.pubMaxMins > 0 {
		// Add small jitter so streams opened together don't all reconnect in lockstep.
		d := time.Duration(lim.pubMaxMins)*time.Minute + time.Duration(rand.Intn(120))*time.Second
		t := time.NewTimer(d)
		defer t.Stop()
		maxLife = t.C
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-maxLife:
			return
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		case f, open := <-sub.ch:
			if !open {
				return
			}
			var werr error
			if f.seq != "" {
				_, werr = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", f.seq, f.event, f.data)
			} else {
				_, werr = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", f.event, f.data)
			}
			if werr != nil {
				return
			}
			fl.Flush()
			if f.event == "revoked" {
				return
			}
		}
	}
}
