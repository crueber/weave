package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/events"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

var (
	ssePollInterval    = 15 * time.Second
	sseRecheckInterval = 15 * time.Second
)

func csv(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func sanitizeAgentLabel(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	runes := []rune(s)
	if len(runes) > 80 {
		return string(runes[:80])
	}
	return s
}

// envelopeMode reports whether the request asks for the durable envelope stream.
func envelopeMode(r *http.Request) bool {
	q := r.URL.Query()
	for _, k := range []string{"boards", "lists", "types", "since", "heartbeat", "agent", "project"} {
		if q.Has(k) {
			return true
		}
	}
	return r.Header.Get("Last-Event-ID") != ""
}

type accessEntry struct {
	ok     bool
	member bool
	at     time.Time
}

// accessCache memoises board view and membership checks for a short time, so permission
// changes reach open streams quickly without a query per event.
type accessCache struct {
	e   *ops.Env
	ttl time.Duration
	m   map[string]accessEntry
}

func (a *accessCache) check(board string) accessEntry {
	if v, ok := a.m[board]; ok && time.Since(v.at) < a.ttl {
		return v
	}
	ok := authz.BoardLevel(a.e, board) >= authz.View
	member := false
	if ok {
		member = authz.IsBoardMember(a.e, board)
	}
	v := accessEntry{ok: ok, member: member, at: time.Now()}
	a.m[board] = v
	return v
}

func (a *accessCache) can(board string) bool {
	return a.check(board).ok
}

func (a *accessCache) isMember(board string) bool {
	return a.check(board).member
}

// projectBoards loads the caller's viewable non-template boards in projectID, refreshing ac.m. With rollup (the
// project page activity feed only) it also covers the sub-projects the caller can open: ProjectLevels filters the
// subtree first, so a board of a sub-project the caller cannot open is never even read, and BoardLevels still gates
// each board. A sub-project's board shows up as "Sub-project / Board" so the feed says where an event happened. The
// notification bell is unaffected: it is planned per watcher in planNotifications.
func (s *Server) projectBoards(e *ops.Env, projectID string, ac *accessCache, rollup bool) ([]string, map[string]boardMeta) {
	ids, meta, _, _ := s.projectBoardsDetail(e, projectID, ac, rollup)
	return ids, meta
}

func boardsSignature(meta map[string]boardMeta) string {
	if len(meta) == 0 {
		return ""
	}
	parts := make([]string, 0, len(meta))
	for _, bm := range meta {
		parts = append(parts, bm.ID+"\x00"+bm.Name+"\x00"+bm.Color)
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x01")
}

func childrenSignature(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	cp := append([]string(nil), ids...)
	sort.Strings(cp)
	return strings.Join(cp, ",")
}

func mergeSyncScope(a, b string) string {
	if a == "all" || b == "all" {
		return "all"
	}
	if a != "" {
		return a
	}
	return b
}

func projectSyncScope(prevBoardsSig, nextBoardsSig, prevChildrenSig, nextChildrenSig string, prevMeta, nextMeta map[string]boardMeta, prevSub, nextSub map[string]bool) string {
	if prevChildrenSig != nextChildrenSig {
		return "all"
	}
	if prevBoardsSig == nextBoardsSig {
		return ""
	}
	for id, prev := range prevMeta {
		next, ok := nextMeta[id]
		if !ok || next != prev || prevSub[id] != nextSub[id] {
			if prevSub[id] || nextSub[id] {
				return "all"
			}
		}
	}
	for id := range nextMeta {
		if _, ok := prevMeta[id]; !ok && nextSub[id] {
			return "all"
		}
	}
	return "boards"
}

func (s *Server) projectBoardsDetail(e *ops.Env, projectID string, ac *accessCache, rollup bool) ([]string, map[string]boardMeta, map[string]bool, []string) {
	var pids []string
	if authz.ProjectLevel(e, projectID) >= authz.View {
		pids = append(pids, projectID)
	}
	names := map[string]string{}
	var subProjects []string
	if rollup {
		subProjects = authz.VisibleSubtree(e, projectID)
		pids = append(pids, subProjects...)
		if len(subProjects) > 0 {
			ph := strings.TrimSuffix(strings.Repeat("?,", len(subProjects)), ",")
			args := make([]any, 0, len(subProjects))
			for _, id := range subProjects {
				args = append(args, id)
			}
			if nr, err := s.DB.QueryContext(e.Ctx, `SELECT id,name FROM projects WHERE id IN (`+ph+`)`, args...); err == nil {
				for nr.Next() {
					var id, n string
					if nr.Scan(&id, &n) == nil {
						names[id] = n
					}
				}
				nr.Close()
			}
		}
	}
	if len(pids) == 0 {
		return nil, map[string]boardMeta{}, map[string]bool{}, subProjects
	}
	var all []boardMeta
	var allIDs []string
	isSub := map[string]bool{}
	for i := 0; i < len(pids); i += 500 {
		chunk := pids[i:min(i+500, len(pids))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}
		rows, err := s.DB.QueryContext(e.Ctx, `SELECT id, name, COALESCE(color,''), project_id FROM boards WHERE project_id IN (`+ph+`) AND is_template=0`, args...)
		if err != nil {
			return nil, map[string]boardMeta{}, map[string]bool{}, subProjects
		}
		for rows.Next() {
			var bm boardMeta
			var rawColor, pid string
			if rows.Scan(&bm.ID, &bm.Name, &rawColor, &pid) == nil {
				bm.Color = normalizeBoardColor(rawColor)
				if pid != projectID {
					bm.Name = names[pid] + " / " + bm.Name
					isSub[bm.ID] = true
				}
				all = append(all, bm)
				allIDs = append(allIDs, bm.ID)
			}
		}
		rows.Close()
	}
	lv := authz.BoardLevels(e, allIDs)
	now := time.Now()
	ids := make([]string, 0, len(all))
	meta := make(map[string]boardMeta, len(all))
	subBoards := make(map[string]bool)
	var viewableIDs []string
	if ac != nil {
		for _, bm := range all {
			if lv[bm.ID] >= authz.View {
				viewableIDs = append(viewableIDs, bm.ID)
			}
		}
	}
	members := authz.IsBoardMembers(e, viewableIDs)
	var nextM map[string]accessEntry
	if ac != nil {
		nextM = make(map[string]accessEntry, len(all))
	}
	for _, bm := range all {
		ok := lv[bm.ID] >= authz.View
		if ac != nil {
			nextM[bm.ID] = accessEntry{ok: ok, member: ok && members[bm.ID], at: now}
		}
		if ok {
			ids = append(ids, bm.ID)
			meta[bm.ID] = bm
			if isSub[bm.ID] {
				subBoards[bm.ID] = true
			}
		}
	}
	if ac != nil {
		ac.m = nextM
	}
	return ids, meta, subBoards, subProjects
}

// sseEvents serves the envelope stream: replay from the durable store, then live
// tailing of the same store. See package events.
func (s *Server) sseEvents(w http.ResponseWriter, r *http.Request, e *ops.Env) {
	q := r.URL.Query()
	f := events.Filter{Types: csv(q.Get("types"))}
	ac := &accessCache{e: e, ttl: 10 * time.Second, m: map[string]accessEntry{}}

	// since: query param wins over the Last-Event-ID header; none = live only.
	sinceRaw := q.Get("since")
	if sinceRaw == "" {
		sinceRaw = r.Header.Get("Last-Event-ID")
	}
	last := int64(-1)
	if sinceRaw != "" {
		n, err := events.ParseID(sinceRaw)
		if err != nil {
			apiErr(w, ops.Invalid("since must be an event id"))
			return
		}
		last = n
	}
	hb := 15
	if v := q.Get("heartbeat"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 3600 {
			apiErr(w, ops.Invalid("heartbeat must be 1..3600 seconds"))
			return
		}
		hb = n
	}

	projectID := strings.TrimSpace(q.Get("project"))
	notifyBell := q.Get("notify") == "1"
	projectView := projectID != "" && q.Get("view") == "project"

	var okLists, okListBoards, okBoards []string
	var projector *projectFeedProjector
	var curMeta map[string]boardMeta
	var curSub map[string]bool
	var curBoardsSig, curChildrenSig string

	if projectID != "" {
		if !authz.CanOpenProject(e, projectID) {
			apiErr(w, ops.NotFound("project"))
			return
		}
		var subProjects []string
		okBoards, curMeta, curSub, subProjects = s.projectBoardsDetail(e, projectID, ac, projectView)
		f.Boards = okBoards
		if projectView {
			projector = newProjectFeedProjector(s.DB, feedAuth, curMeta)
			curBoardsSig = boardsSignature(curMeta)
			curChildrenSig = childrenSignature(subProjects)
		}
	} else {
		// Scope: boards= and lists= are intersected with what the caller may view.
		// Unviewable ids behave exactly like unknown ones.
		listIDs := csv(q.Get("lists"))
		boardIDs := csv(q.Get("boards"))
		listBoard := events.ListBoards(r.Context(), s.DB, listIDs)
		for _, l := range listIDs {
			if b, ok := listBoard[l]; ok && ac.can(b) {
				okLists = append(okLists, l)
				okListBoards = append(okListBoards, b)
			}
		}
		for _, b := range boardIDs {
			if ac.can(b) {
				okBoards = append(okBoards, b)
			}
		}
		if (len(listIDs) > 0 && len(okLists) == 0) || (len(boardIDs) > 0 && len(okBoards) == 0) {
			apiErr(w, ops.NotFound("list or board"))
			return
		}
		f.Lists, f.Boards = okLists, okBoards
	}

	fl, ok := w.(http.Flusher)
	if !ok {
		apiErr(w, fmt.Errorf("streaming unsupported"))
		return
	}
	// SSE must outlive any server-wide write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	var scope []string
	seenScope := map[string]bool{}
	for _, b := range okBoards {
		if !seenScope[b] {
			seenScope[b] = true
			scope = append(scope, b)
		}
	}
	for _, b := range okListBoards {
		if !seenScope[b] {
			seenScope[b] = true
			scope = append(scope, b)
		}
	}

	// Wake-ups first, so nothing written after the cursor read below is missed.
	initTickBoards := f.Boards
	if projectID == "" {
		initTickBoards = scope
	}
	tickSub := s.Hub.SubscribeBoardTicks(initTickBoards...)
	defer tickSub.Close()
	ticks := tickSub.C()

	var hubCh <-chan realtime.Event
	hubRooms := map[string]bool{}
	explicitRooms := map[string]bool{}
	for _, rm := range csv(q.Get("rooms")) {
		if authz.RoomAllowed(e, rm) {
			hubRooms[rm] = true
			explicitRooms[rm] = true
		}
	}
	userRoom := "user:" + e.User.UserID
	if notifyBell {
		hubRooms[userRoom] = true
	}
	projectRoom := ""
	if projectView {
		projectRoom = "project:" + projectID
		hubRooms[projectRoom] = true
	}
	if len(hubRooms) > 0 {
		roomSlice := make([]string, 0, len(hubRooms))
		for rm := range hubRooms {
			roomSlice = append(roomSlice, rm)
		}
		ch, cancelHub := s.Hub.SubscribeRooms(roomSlice...)
		defer cancelHub()
		hubCh = ch
	}

	if last < 0 {
		last = events.LastSeq(r.Context(), s.DB)
	}
	if len(okLists) > 0 {
		label := sanitizeAgentLabel(q.Get("agent"))
		if label == "" {
			label = e.User.Name
		}
		unreg := s.Hub.Listeners.Register(realtime.Listener{UserID: e.User.UserID, Name: e.User.Name, IsAgent: e.User.IsAgent,
			Label: label, Lists: okLists, Boards: okListBoards})
		defer unreg()
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	ready, _ := json.Marshal(map[string]any{"serverTime": time.Now().UTC().Format(time.RFC3339), "resumeFrom": events.FormatID(last)})
	if _, err := fmt.Fprintf(w, "event: ready\ndata: %s\n\n", ready); err != nil {
		return
	}
	fl.Flush()

	// Credentials and board access are re-checked while the stream is open: rotating or
	// deactivating a key, deleting an agent or revoking access must end the stream
	// (and with it the listener registration).
	recheck := time.NewTicker(sseRecheckInterval)
	defer recheck.Stop()
	refreshProject := func() (bool, string) {
		if !authz.CanOpenProject(e, projectID) {
			return false, ""
		}
		boardsIDs, meta, subBoards, subProjects := s.projectBoardsDetail(e, projectID, ac, projectView)
		f.Boards = boardsIDs
		tickSub.SetBoards(boardsIDs)
		var syncScope string
		if projectView {
			if projector != nil {
				projector.SetBoards(meta)
			}
			nextBoardsSig := boardsSignature(meta)
			nextChildrenSig := childrenSignature(subProjects)
			syncScope = projectSyncScope(curBoardsSig, nextBoardsSig, curChildrenSig, nextChildrenSig, curMeta, meta, curSub, subBoards)
			curMeta = meta
			curSub = subBoards
			curBoardsSig = nextBoardsSig
			curChildrenSig = nextChildrenSig
		}
		return true, syncScope
	}
	stillAllowed := func() (bool, string) {
		if !s.reauth(r, e.User.UserID) {
			return false, ""
		}
		if projectID != "" {
			return refreshProject()
		}
		if len(scope) == 0 {
			return true, ""
		}
		now := time.Now()
		if len(scope) == 1 {
			ok := authz.BoardLevel(e, scope[0]) >= authz.View
			member := false
			if ok {
				member = authz.IsBoardMember(e, scope[0])
			}
			ac.m[scope[0]] = accessEntry{ok: ok, member: member, at: now}
			return ok, ""
		}
		lv := authz.BoardLevels(e, scope)
		members := authz.IsBoardMembers(e, scope)
		anyOK := false
		for _, b := range scope {
			ok := lv[b] >= authz.View
			ac.m[b] = accessEntry{ok: ok, member: ok && members[b], at: now}
			if ok {
				anyOK = true
			}
		}
		return anyOK, ""
	}
	emitProjectSync := func(scope string) bool {
		if scope == "" {
			return true
		}
		payload, _ := json.Marshal(map[string]string{"scope": scope})
		if _, err := fmt.Fprintf(w, "event: project.sync\ndata: %s\n\n", payload); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	drain := func(pendingSync string) bool {
		for {
			// In project mode with zero viewable boards, never query with an empty f.Boards
			// (events.Query treats empty Boards as "all boards on the server").
			// Do not advance `last` here: a concurrent 0 -> 1 board creation may write its
			// actions row and tick before hubCh runs refreshProject().
			if projectID != "" && len(f.Boards) == 0 {
				if projectView && pendingSync != "" {
					if !emitProjectSync(pendingSync) {
						return false
					}
				}
				return true
			}
			f.Since = last
			rows, err := events.Query(r.Context(), s.DB, f)
			if err != nil {
				return false
			}
			if projectView {
				var allowed []events.Row
				membershipChanged := false
				sawStructural := false
				sawSub := false
				for _, row := range rows {
					last = row.Seq
					if strings.HasPrefix(row.Type, "board.") || strings.HasPrefix(row.Type, "boardMembership.") {
						membershipChanged = true
						if curSub[row.BoardID] {
							sawSub = true
						}
					}
					if !ac.can(row.BoardID) {
						continue
					}
					allowed = append(allowed, row)
				}
				if membershipChanged {
					// Refresh board names/colors and access immediately on board/membership edits.
					ok, sc := refreshProject()
					if !ok {
						return false
					}
					pendingSync = mergeSyncScope(pendingSync, sc)
					// Filter again in case this batch contained a revocation or move out for the caller.
					kept := allowed[:0]
					for _, row := range allowed {
						if _, inMeta := curMeta[row.BoardID]; inMeta && ac.can(row.BoardID) {
							kept = append(kept, row)
						}
					}
					allowed = kept
				}
				items := projector.Project(r.Context(), allowed)
				emittedSeq := make(map[string]bool, len(items))
				emittedOrigin := make(map[string]bool, len(items))
				for _, item := range items {
					emittedSeq[item.Seq] = true
					if item.Origin != "" {
						emittedOrigin[item.Origin] = true
					}
					b, err := json.Marshal(item)
					if err != nil {
						continue
					}
					if _, err := fmt.Fprintf(w, "id: %s\nevent: project.activity\ndata: %s\n\n", item.Seq, b); err != nil {
						return false
					}
				}
				for _, row := range allowed {
					if emittedSeq[events.FormatID(row.Seq)] {
						continue
					}
					var env events.Envelope
					if json.Unmarshal([]byte(row.Raw), &env) == nil {
						if env.Origin != "" && emittedOrigin[env.Origin] {
							continue
						}
						if projectFeedHidden(row.Raw, env) {
							continue
						}
						typ := env.Type
						if typ == "" {
							typ = row.Type
						}
						if typ == "card.claimed" && boolVal(env.Data, "renewed") {
							continue
						}
					}
					sawStructural = true
					if curSub[row.BoardID] {
						sawSub = true
					}
				}
				if sawStructural {
					if sawSub {
						pendingSync = mergeSyncScope(pendingSync, "all")
					} else {
						pendingSync = mergeSyncScope(pendingSync, "boards")
					}
				}
				if len(items) > 0 {
					fl.Flush()
				}
			} else {
				type pendingRow struct {
					row    events.Row
					redact bool
					raw    string
				}
				pending := make([]pendingRow, 0, len(rows))
				var redactIdx []int
				var redactRaw []string
				for _, row := range rows {
					last = row.Seq
					if !ac.can(row.BoardID) {
						continue
					}
					raw := row.JSON()
					redact := !ac.isMember(row.BoardID)
					if redact {
						if s.isPublicHiddenDraftEvent(r.Context(), row, raw) {
							continue
						}
						redactIdx = append(redactIdx, len(pending))
						redactRaw = append(redactRaw, raw)
					}
					pending = append(pending, pendingRow{row: row, redact: redact, raw: raw})
				}
				if len(redactRaw) > 0 {
					redacted := s.redactPublicSSEBatch(r.Context(), redactRaw)
					for j, idx := range redactIdx {
						pending[idx].raw = redacted[j]
					}
				}
				for _, p := range pending {
					if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", events.FormatID(p.row.Seq), p.row.Type, p.raw); err != nil {
						return false
					}
				}
				if len(pending) > 0 {
					fl.Flush()
				}
			}
			if len(rows) < 500 {
				if projectView && pendingSync != "" {
					if !emitProjectSync(pendingSync) {
						return false
					}
				}
				return true
			}
		}
	}
	if !drain("") {
		return
	}
	beat := time.NewTicker(time.Duration(hb) * time.Second)
	defer beat.Stop()
	poll := time.NewTicker(ssePollInterval) // safety net if a tick is ever missed
	defer poll.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-hubCh:
			if projectView && ev.Room == projectRoom {
				ok, sc := refreshProject()
				if !ok {
					return
				}
				if !drain(sc) {
					return
				}
				continue
			}
			if ev.Room == userRoom && !explicitRooms[userRoom] && ev.Name != "notification" {
				continue
			}
			if ev.Room != userRoom && !authz.RoomAllowed(e, ev.Room) {
				continue
			}
			b, _ := json.Marshal(ev)
			payload := string(b)
			if strings.HasPrefix(ev.Room, "board:") && !ac.isMember(strings.TrimPrefix(ev.Room, "board:")) {
				if s.isPublicHiddenDraftEvent(r.Context(), events.Row{}, payload) {
					continue
				}
				payload = s.redactPublicSSEBatch(r.Context(), []string{payload})[0]
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Name, payload); err != nil {
				return
			}
			fl.Flush()
		case <-ticks:
			if !drain("") {
				return
			}
		case <-poll.C:
			if !drain("") {
				return
			}
		case <-recheck.C:
			ok, sc := stillAllowed()
			if !ok {
				return
			}
			if projectView && sc != "" {
				if !drain(sc) {
					return
				}
			}
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

type sseUserPriv struct {
	shown   string
	anon    bool
	isAgent bool
}

func ssePublicIdentity(name, mode, displayName string) (shown string, anonymous bool) {
	switch mode {
	case "anonymous":
		return "Anonymous", true
	case "alias":
		if s := strings.TrimSpace(displayName); s != "" {
			return s, false
		}
	}
	if strings.TrimSpace(name) == "" {
		return "Member", false
	}
	return name, false
}

// redactPublicSSEBatch redacts user identities inside serialized SSE event JSON payloads
// for signed-in non-members viewing a public board, applying each user's public_name_mode
// and public_display_name in one batched DB lookup.
// isPublicHiddenDraftEvent reports whether an SSE envelope concerns a board inbox draft or template
// card that public non-members must never see.
func (s *Server) isPublicHiddenDraftEvent(ctx context.Context, _ events.Row, raw string) bool {
	if strings.Contains(raw, `"draft":true`) || strings.Contains(raw, `"isDraft":true`) || strings.Contains(raw, `"isTemplate":true`) {
		return true
	}
	var env struct {
		CardID string `json:"cardId"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil || env.CardID == "" {
		return false
	}
	var hidden int
	_ = s.DB.QueryRowContext(ctx, `SELECT (is_draft OR is_template) FROM cards WHERE id=?`, env.CardID).Scan(&hidden)
	return hidden != 0
}

func (s *Server) redactPublicSSEBatch(ctx context.Context, raws []string) []string {
	if len(raws) == 0 {
		return raws
	}
	parsed := make([]map[string]any, len(raws))
	idSet := map[string]struct{}{}
	for i, raw := range raws {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
			continue
		}
		collectSSEUserIDs(m, idSet)
		parsed[i] = m
	}
	if len(idSet) == 0 {
		return raws
	}
	priv := s.loadSSEUserPriv(ctx, idSet)
	if len(priv) == 0 {
		return raws
	}
	out := make([]string, len(raws))
	for i, raw := range raws {
		if parsed[i] == nil {
			out[i] = raw
			continue
		}
		redactSSEMap(parsed[i], priv)
		if b, err := json.Marshal(parsed[i]); err == nil {
			out[i] = string(b)
		} else {
			out[i] = raw
		}
	}
	return out
}

func (s *Server) loadSSEUserPriv(ctx context.Context, idSet map[string]struct{}) map[string]sseUserPriv {
	out := make(map[string]sseUserPriv, len(idSet))
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	const chunkSize = 400
	for start := 0; start < len(ids); start += chunkSize {
		chunk := ids[start:min(start+chunkSize, len(ids))]
		args := make([]any, len(chunk))
		ph := make([]string, len(chunk))
		for i, id := range chunk {
			args[i] = id
			ph[i] = "?"
		}
		rows, err := s.DB.QueryContext(ctx, `SELECT id, COALESCE(name,''), COALESCE(is_agent,0), COALESCE(public_name_mode,'default'), COALESCE(public_display_name,'') FROM users WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id, name, mode, alias string
			var isAgent int
			if rows.Scan(&id, &name, &isAgent, &mode, &alias) == nil {
				if isAgent != 0 {
					out[id] = sseUserPriv{shown: name, isAgent: true}
				} else {
					shown, anon := ssePublicIdentity(name, mode, alias)
					out[id] = sseUserPriv{shown: shown, anon: anon}
				}
			}
		}
		rows.Close()
	}
	return out
}

func addSSEID(v any, out map[string]struct{}) {
	if s, ok := v.(string); ok && s != "" {
		out[s] = struct{}{}
	}
}

func collectSSEUserObjIDs(m map[string]any, out map[string]struct{}) {
	if isAgent, _ := m["isAgent"].(bool); isAgent {
		return
	}
	addSSEID(m["id"], out)
	addSSEID(m["userId"], out)
}

func collectSSEUserIDs(m map[string]any, out map[string]struct{}) {
	for _, k := range []string{"userId", "creatorUserId", "assigneeUserId", "claimedBy", "previousClaimedBy"} {
		addSSEID(m[k], out)
	}
	if mids, ok := m["memberIds"].([]any); ok {
		for _, v := range mids {
			addSSEID(v, out)
		}
	}
	for _, k := range []string{"actor", "member"} {
		if sub, ok := m[k].(map[string]any); ok {
			collectSSEUserObjIDs(sub, out)
		}
	}
	for _, k := range []string{"members", "editors"} {
		if arr, ok := m[k].([]any); ok {
			for _, el := range arr {
				if sub, ok := el.(map[string]any); ok {
					collectSSEUserObjIDs(sub, out)
				}
			}
		}
	}
	for k, v := range m {
		if k == "actor" || k == "member" || k == "members" || k == "editors" || k == "memberIds" {
			continue
		}
		switch x := v.(type) {
		case map[string]any:
			collectSSEUserIDs(x, out)
		case []any:
			for _, el := range x {
				if sub, ok := el.(map[string]any); ok {
					collectSSEUserIDs(sub, out)
				}
			}
		}
	}
}

func redactSSEUserObj(m map[string]any, priv map[string]sseUserPriv) {
	if isAgent, _ := m["isAgent"].(bool); isAgent {
		return
	}
	idKey := ""
	id := ""
	if s, ok := m["id"].(string); ok && s != "" {
		idKey, id = "id", s
	} else if s, ok := m["userId"].(string); ok && s != "" {
		idKey, id = "userId", s
	}
	if id == "" {
		return
	}
	u, ok := priv[id]
	if !ok || u.isAgent {
		return
	}
	if _, hasName := m["name"]; hasName {
		m["name"] = u.shown
	}
	if u.anon {
		m[idKey] = ""
		if _, hasUsername := m["username"]; hasUsername {
			m["username"] = ""
		}
	}
}

func redactSSEMap(m map[string]any, priv map[string]sseUserPriv) {
	paired := []struct{ idKey, nameKey string }{
		{"userId", "userName"},
		{"creatorUserId", "creatorName"},
		{"assigneeUserId", "assigneeName"},
		{"claimedBy", "claimedByName"},
	}
	for _, p := range paired {
		id, ok := m[p.idKey].(string)
		if !ok || id == "" {
			continue
		}
		u, found := priv[id]
		if !found || u.isAgent {
			continue
		}
		if _, hasName := m[p.nameKey]; hasName || p.idKey == "claimedBy" {
			m[p.nameKey] = u.shown
		}
		if p.idKey == "userId" {
			if _, hasName := m["name"]; hasName {
				m["name"] = u.shown
			}
			if _, hasLabel := m["label"]; hasLabel {
				m["label"] = u.shown
			}
		}
		if u.anon {
			delete(m, p.idKey)
		}
	}
	if prev, ok := m["previousClaimedBy"].(string); ok && prev != "" {
		if u, found := priv[prev]; found && !u.isAgent && u.anon {
			delete(m, "previousClaimedBy")
		}
	}
	if mids, ok := m["memberIds"].([]any); ok {
		filtered := make([]any, 0, len(mids))
		for _, v := range mids {
			if id, ok := v.(string); ok {
				if u, found := priv[id]; found && !u.isAgent && u.anon {
					continue
				}
			}
			filtered = append(filtered, v)
		}
		m["memberIds"] = filtered
	}
	for _, k := range []string{"actor", "member"} {
		if sub, ok := m[k].(map[string]any); ok {
			redactSSEUserObj(sub, priv)
		}
	}
	for _, k := range []string{"members", "editors"} {
		if arr, ok := m[k].([]any); ok {
			for _, el := range arr {
				if sub, ok := el.(map[string]any); ok {
					redactSSEUserObj(sub, priv)
				}
			}
		}
	}
	for k, v := range m {
		if k == "actor" || k == "member" || k == "members" || k == "editors" || k == "memberIds" {
			continue
		}
		switch x := v.(type) {
		case map[string]any:
			redactSSEMap(x, priv)
		case []any:
			for _, el := range x {
				if sub, ok := el.(map[string]any); ok {
					redactSSEMap(sub, priv)
				}
			}
		}
	}
}
