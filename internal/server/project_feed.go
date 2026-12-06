package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/events"
)

var (
	feedHexColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	feedMentionRe  = regexp.MustCompile(`@\[([^\]]+)\]\([^)]+\)`)
)

// feedProfile controls how much detail project_feed.go projects into live activity frames.
// feedAuth is used for signed-in project pages; feedPublicSummary and feedPublicFull are
// used by the public project live broadcaster.
type feedProfile int

const (
	feedAuth feedProfile = iota
	feedPublicSummary
	feedPublicFull
)

type boardMeta struct {
	ID    string
	Name  string
	Color string
}

type projectActivityActor struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	IsAgent bool   `json:"isAgent,omitempty"`
	Anon    bool   `json:"anon,omitempty"`
}

type projectActivityTarget struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type projectActivityItem struct {
	Seq        string                 `json:"seq"`
	Origin     string                 `json:"origin,omitempty"`
	At         string                 `json:"at"`
	Type       string                 `json:"type"`
	Category   string                 `json:"category"`
	BoardID    string                 `json:"boardId"`
	BoardName  string                 `json:"boardName"`
	BoardColor string                 `json:"boardColor,omitempty"`
	AlsoBoards int                    `json:"alsoBoards,omitempty"`
	CardID     string                 `json:"cardId,omitempty"`
	CardName   string                 `json:"cardName,omitempty"`
	Actor      projectActivityActor   `json:"actor"`
	Verb       string                 `json:"verb"`
	Detail     string                 `json:"detail,omitempty"`
	Snippet    string                 `json:"snippet,omitempty"`
	Target     *projectActivityTarget `json:"target,omitempty"`
}

// originRing keeps a bounded set of recently emitted event origins so multi-board
// fan-out copies never duplicate even if split across two drain() batches.
type originRing struct {
	seen map[string]struct{}
	buf  []string
	pos  int
}

func newOriginRing(size int) *originRing {
	if size <= 0 {
		size = 512
	}
	return &originRing{seen: make(map[string]struct{}, size), buf: make([]string, size)}
}

func (r *originRing) has(origin string) bool {
	if origin == "" {
		return false
	}
	_, ok := r.seen[origin]
	return ok
}

func (r *originRing) add(origin string) {
	if origin == "" {
		return
	}
	if _, ok := r.seen[origin]; ok {
		return
	}
	if old := r.buf[r.pos]; old != "" {
		delete(r.seen, old)
	}
	r.buf[r.pos] = origin
	r.seen[origin] = struct{}{}
	r.pos = (r.pos + 1) % len(r.buf)
}

type projectFeedProjector struct {
	db            *db.DB
	profile       feedProfile
	boards        map[string]boardMeta
	origins       *originRing
	actorResolver func(ctx context.Context, ids []string) map[string]projectActivityActor
}

func newProjectFeedProjector(d *db.DB, profile feedProfile, meta map[string]boardMeta) *projectFeedProjector {
	p := &projectFeedProjector{
		db:      d,
		profile: profile,
		boards:  map[string]boardMeta{},
		origins: newOriginRing(512),
	}
	p.SetBoards(meta)
	return p
}

func (p *projectFeedProjector) SetBoards(meta map[string]boardMeta) {
	next := make(map[string]boardMeta, len(meta))
	for k, v := range meta {
		next[k] = v
	}
	p.boards = next
}

type parsedRow struct {
	row        events.Row
	env        events.Envelope
	alsoBoards int
}

type listInfo struct {
	Name string
	Type string
}

// Project converts a drained batch of durable event rows into compact, board-scoped,
// origin-deduplicated project.activity items.
func (p *projectFeedProjector) Project(ctx context.Context, rows []events.Row) []projectActivityItem {
	if len(rows) == 0 || len(p.boards) == 0 {
		return nil
	}

	// Step 1: Parse envelopes for viewable boards and dedupe multi-board placements by origin.
	var selected []parsedRow
	originIdx := map[string]int{}
	originBoards := map[string]map[string]struct{}{}

	for _, row := range rows {
		if _, ok := p.boards[row.BoardID]; !ok {
			continue
		}
		var env events.Envelope
		if err := json.Unmarshal([]byte(row.Raw), &env); err != nil {
			continue
		}
		if env.Type == "" {
			env.Type = row.Type
		}
		if env.BoardID == "" {
			env.BoardID = row.BoardID
		}
		// A board inbox draft or card template never appears in a project feed, and its events must not name it (a
		// deleted draft's comment/task/delete rows carry the tag because the card row is gone by then).
		if projectFeedHidden(row.Raw, env) {
			continue
		}
		if env.Origin != "" {
			if p.origins.has(env.Origin) {
				continue
			}
			if idx, exists := originIdx[env.Origin]; exists {
				ob := originBoards[env.Origin]
				if _, seenB := ob[row.BoardID]; !seenB {
					ob[row.BoardID] = struct{}{}
					selected[idx].alsoBoards = len(ob) - 1
				}
				// Prefer a copy that carries a card snapshot matching its board.
				if selected[idx].env.Card == nil && env.Card != nil {
					selected[idx].row = row
					selected[idx].env = env
				}
				continue
			}
			originIdx[env.Origin] = len(selected)
			originBoards[env.Origin] = map[string]struct{}{row.BoardID: {}}
		}
		selected = append(selected, parsedRow{row: row, env: env})
	}
	for origin := range originIdx {
		p.origins.add(origin)
	}
	if len(selected) == 0 {
		return nil
	}

	// Step 2: Batched board-scoped metadata lookups (zero client N+1, zero foreign-board leaks),
	// backed by a short-TTL per-DB shared cache so concurrent viewers watching the same project
	// reuse the same lookup instead of running N× queries.
	cache := feedCacheFor(p.db)
	for _, pr := range selected {
		switch pr.env.Type {
		case "list.updated", "list.deleted":
			if pr.env.ListID != "" {
				cache.invalidateList(pr.row.BoardID, pr.env.ListID)
			}
		case "label.updated", "label.deleted":
			cache.invalidateLabels()
		case "card.updated", "card.deleted":
			if pr.env.CardID != "" {
				cache.invalidateCard(pr.env.CardID)
			}
		}
	}

	listsByBoard := map[string]map[string]struct{}{}
	removedUsers := map[string]struct{}{}
	removedLabelsByBoard := map[string]map[string]struct{}{}
	unplacedCards := map[string]struct{}{}
	alsoCheckCards := map[string]struct{}{}
	actorIDs := map[string]struct{}{}

	addListLookup := func(boardID, listID string) {
		if boardID == "" || listID == "" {
			return
		}
		if listsByBoard[boardID] == nil {
			listsByBoard[boardID] = map[string]struct{}{}
		}
		listsByBoard[boardID][listID] = struct{}{}
	}

	for _, pr := range selected {
		env := pr.env
		if env.Actor.ID != "" {
			actorIDs[env.Actor.ID] = struct{}{}
		}
		if env.CardID != "" && len(p.boards) > 1 && isCardLevelFeedType(env.Type) {
			alsoCheckCards[env.CardID] = struct{}{}
		}
		switch env.Type {
		case "card.created", "card.placed", "list.updated":
			addListLookup(pr.row.BoardID, env.ListID)
		case "card.moved", "card.restored":
			addListLookup(pr.row.BoardID, env.ToListID)
			addListLookup(pr.row.BoardID, env.ListID)
		case "member.removed":
			if uid := strVal(env.Data, "userId"); uid != "" {
				removedUsers[uid] = struct{}{}
				actorIDs[uid] = struct{}{}
			}
		case "member.added":
			if uid := strVal(env.Data, "userId"); uid != "" {
				actorIDs[uid] = struct{}{}
			}
		case "label.removed":
			if lid := strVal(env.Data, "labelId"); lid != "" {
				if removedLabelsByBoard[pr.row.BoardID] == nil {
					removedLabelsByBoard[pr.row.BoardID] = map[string]struct{}{}
				}
				removedLabelsByBoard[pr.row.BoardID][lid] = struct{}{}
			}
		case "card.unplaced":
			if env.Card == nil && strVal(env.Data, "name") == "" && env.CardID != "" {
				unplacedCards[env.CardID] = struct{}{}
			}
		}
	}

	lists := p.lookupLists(ctx, listsByBoard)
	users := p.lookupUsers(ctx, removedUsers)
	labels := p.lookupLabels(ctx, removedLabelsByBoard)
	cards := p.lookupCardNames(ctx, unplacedCards)
	alsoCounts := p.lookupAlsoBoards(ctx, alsoCheckCards)

	var actorOverrides map[string]projectActivityActor
	if p.actorResolver != nil && len(actorIDs) > 0 {
		ids := make([]string, 0, len(actorIDs))
		for id := range actorIDs {
			ids = append(ids, id)
		}
		actorOverrides = p.actorResolver(ctx, ids)
	}

	// Step 3: Project each selected row into a compact project.activity item.
	out := make([]projectActivityItem, 0, len(selected))
	for _, pr := range selected {
		if pr.env.CardID != "" {
			if c := alsoCounts[pr.env.CardID]; c > 1 && c-1 > pr.alsoBoards {
				pr.alsoBoards = c - 1
			}
		}
		item, ok := p.projectOne(pr, lists, users, labels, cards, actorOverrides)
		if !ok {
			continue
		}
		out = append(out, item)
	}
	return out
}

func (p *projectFeedProjector) projectOne(
	pr parsedRow,
	lists map[string]listInfo,
	users map[string]string,
	labels map[string]string,
	cards map[string]string,
	actorOverrides map[string]projectActivityActor,
) (projectActivityItem, bool) {
	env := pr.env
	bm := p.boards[pr.row.BoardID]
	d := env.Data

	// Quiet bulk side-effects are suppressed; their single summary event is projected below.
	if boolVal(d, "quiet") {
		return projectActivityItem{}, false
	}

	actor := p.resolveActor(env.Actor, actorOverrides)
	cardName := ""
	if env.Card != nil && env.Card.Name != "" {
		cardName = env.Card.Name
	} else if n := strVal(d, "name"); n != "" && strings.HasPrefix(env.Type, "card.") {
		cardName = n
	} else if env.CardID != "" {
		cardName = cards[env.CardID]
	}

	item := projectActivityItem{
		Seq:        events.FormatID(pr.row.Seq),
		Origin:     env.Origin,
		At:         env.At,
		Type:       env.Type,
		BoardID:    bm.ID,
		BoardName:  bm.Name,
		BoardColor: bm.Color,
		AlsoBoards: pr.alsoBoards,
		CardID:     env.CardID,
		CardName:   cardName,
		Actor:      actor,
	}

	listOf := func(id string) listInfo {
		if id == "" {
			return listInfo{}
		}
		return lists[bm.ID+":"+id]
	}

	switch env.Type {
	case "card.created":
		if boolVal(d, "draft") {
			return projectActivityItem{}, false
		}
		li := listOf(env.ListID)
		item.Category = "create"
		if boolVal(d, "published") {
			item.Verb = verbWithList("published to", li.Name, "published")
		} else if strVal(d, "duplicatedFrom") != "" {
			item.Verb = verbWithList("duplicated into", li.Name, "duplicated")
		} else {
			item.Verb = verbWithList("added to", li.Name, "created")
		}
		if env.ListID != "" {
			item.Target = &projectActivityTarget{Kind: "list", ID: env.ListID, Name: li.Name}
		}
		return item, true

	case "card.archived":
		item.Category = "archive"
		if boolVal(d, "trash") {
			item.Verb = "moved to Trash"
		} else {
			item.Verb = "archived"
		}
		return item, true

	case "card.restored":
		item.Category = "move"
		toID := env.ToListID
		if toID == "" {
			toID = env.ListID
		}
		li := listOf(toID)
		item.Verb = verbWithList("restored to", li.Name, "restored")
		if toID != "" {
			item.Target = &projectActivityTarget{Kind: "list", ID: toID, Name: li.Name}
		}
		return item, true

	case "card.moved":
		toID := env.ToListID
		if toID == "" {
			toID = env.ListID
		}
		// Suppress same-column position reorders.
		if toID == "" || (env.FromListID != "" && env.FromListID == toID && strVal(d, "fromBoardId") == "") {
			return projectActivityItem{}, false
		}
		li := listOf(toID)
		item.Category = "move"
		if li.Type == "closed" {
			item.Verb = verbWithList("closed in", li.Name, "closed")
		} else {
			item.Verb = verbWithList("moved to", li.Name, "moved")
		}
		item.Target = &projectActivityTarget{Kind: "list", ID: toID, Name: li.Name}
		return item, true

	case "card.placed":
		li := listOf(env.ListID)
		item.Category = "move"
		item.Verb = "added to board"
		if li.Name != "" {
			item.Detail = li.Name
			item.Target = &projectActivityTarget{Kind: "list", ID: env.ListID, Name: li.Name}
		}
		return item, true

	case "card.unplaced":
		if boolVal(d, "cleared") {
			return projectActivityItem{}, false
		}
		item.Category = "move"
		item.Verb = "removed from board"
		return item, true

	case "member.added":
		uid := strVal(d, "userId")
		name := ""
		if env.Card != nil {
			for _, m := range env.Card.Members {
				if m.ID == uid {
					name = m.Name
					break
				}
			}
		}
		name = p.resolveMemberName(uid, name, actorOverrides)
		item.Category = "member"
		if name != "" {
			item.Verb = "assigned to " + name
			item.Target = &projectActivityTarget{Kind: "user", ID: uid, Name: name}
		} else {
			item.Verb = "assigned a member"
		}
		return item, true

	case "member.removed":
		uid := strVal(d, "userId")
		name := p.resolveMemberName(uid, users[uid], actorOverrides)
		item.Category = "member"
		if name != "" {
			item.Verb = "unassigned " + name
			item.Target = &projectActivityTarget{Kind: "user", ID: uid, Name: name}
		} else {
			item.Verb = "unassigned a member"
		}
		return item, true

	case "card.claimed":
		if boolVal(d, "renewed") {
			return projectActivityItem{}, false
		}
		item.Category = "claim"
		if actor.IsAgent {
			item.Verb = "agent claimed"
		} else {
			item.Verb = "claimed"
		}
		if p.profile != feedPublicSummary {
			if note := singleLineSnippet(strVal(d, "note"), 72); note != "" {
				item.Detail = note
			}
		}
		return item, true

	case "card.released":
		item.Category = "claim"
		switch strVal(d, "reason") {
		case "lease_expired":
			item.Verb = "claim expired"
			item.Actor = projectActivityActor{Name: "Weave"}
		case "forced":
			item.Verb = "claim released"
		default:
			item.Verb = "released claim"
		}
		return item, true

	case "label.added":
		lid := strVal(d, "labelId")
		lname := ""
		if env.Card != nil {
			for _, l := range env.Card.Labels {
				if l.ID == lid {
					lname = l.Name
					break
				}
			}
		}
		item.Category = "label"
		if lname != "" {
			item.Verb = "labeled " + lname
			item.Target = &projectActivityTarget{Kind: "label", ID: lid, Name: lname}
		} else {
			item.Verb = "labeled"
		}
		return item, true

	case "label.removed":
		lid := strVal(d, "labelId")
		lname := labels[bm.ID+":"+lid]
		item.Category = "label"
		if lname != "" {
			item.Verb = "removed label " + lname
			item.Target = &projectActivityTarget{Kind: "label", ID: lid, Name: lname}
		} else {
			item.Verb = "removed a label"
		}
		return item, true

	case "comment.created":
		if p.profile == feedPublicSummary {
			return projectActivityItem{}, false
		}
		item.Category = "comment"
		item.Verb = "commented"
		if raw := strVal(d, "text"); raw != "" {
			item.Snippet = singleLineSnippet(feedMentionRe.ReplaceAllString(raw, "@$1"), 96)
		}
		return item, true

	case "card.updated":
		changed := stringSlice(d["changed"])
		if len(changed) == 0 {
			// Check for cover update (attachmentCover emits card.updated with coverAttachmentId)
			if _, hasCover := d["coverAttachmentId"]; hasCover {
				item.Category = "update"
				if strVal(d, "coverAttachmentId") != "" {
					item.Verb = "cover image updated"
				} else {
					item.Verb = "cover image removed"
				}
				return item, true
			}
			return projectActivityItem{}, false
		}
		// Filter out internal-only fields and summary-restricted fields.
		var meaningful []string
		for _, c := range changed {
			switch c {
			case "home", "placements":
				continue
			case "description":
				if p.profile == feedPublicSummary {
					continue
				}
			}
			meaningful = append(meaningful, c)
		}
		if len(meaningful) == 0 {
			return projectActivityItem{}, false
		}
		item.Category = "update"
		item.Verb = describeCardChanges(meaningful, env.Card)
		return item, true

	case "attachment.created":
		if p.profile == feedPublicSummary {
			return projectActivityItem{}, false
		}
		item.Category = "attachment"
		if name := singleLineSnippet(strVal(d, "name"), 48); name != "" {
			item.Verb = "attached " + name
		} else {
			item.Verb = "added attachment"
		}
		return item, true

	case "attachment.deleted":
		if p.profile == feedPublicSummary {
			return projectActivityItem{}, false
		}
		item.Category = "attachment"
		item.Verb = "removed attachment"
		return item, true

	case "task.created":
		if p.profile == feedPublicSummary {
			return projectActivityItem{}, false
		}
		item.Category = "task"
		if name := singleLineSnippet(strVal(d, "name"), 56); name != "" {
			item.Verb = fmt.Sprintf("added task “%s”", name)
		} else {
			item.Verb = "added a task"
		}
		return item, true

	case "task.updated":
		if p.profile == feedPublicSummary {
			return projectActivityItem{}, false
		}
		if _, ok := d["isCompleted"]; !ok {
			return projectActivityItem{}, false
		}
		item.Category = "task"
		name := singleLineSnippet(strVal(d, "name"), 56)
		if boolVal(d, "isCompleted") {
			if name != "" {
				item.Verb = fmt.Sprintf("completed task “%s”", name)
			} else {
				item.Verb = "completed a task"
			}
		} else {
			if name != "" {
				item.Verb = fmt.Sprintf("re-opened task “%s”", name)
			} else {
				item.Verb = "re-opened a task"
			}
		}
		return item, true

	case "card.deleted":
		if boolVal(d, "cleared") || boolVal(d, "relocated") {
			return projectActivityItem{}, false
		}
		item.Category = "delete"
		item.Verb = "deleted"
		return item, true

	case "list.updated":
		item.CardID = ""
		item.CardName = ""
		item.Category = "board"
		li := listOf(env.ListID)
		if n := intVal(d, "autoArchived"); n > 0 {
			item.Actor = projectActivityActor{Name: "Weave"}
			item.Verb = fmt.Sprintf("auto-archived %d %s", n, plural(n, "card", "cards"))
			if li.Name != "" {
				item.Detail = li.Name
			}
			return item, true
		}
		if boolVal(d, "cleared") {
			item.Verb = "emptied Trash"
			return item, true
		}
		if _, hasCloses := d["closes"]; hasCloses {
			n := intVal(d, "cards")
			if n <= 0 {
				return projectActivityItem{}, false
			}
			if boolVal(d, "closes") {
				item.Verb = fmt.Sprintf("closed %d %s", n, plural(n, "card", "cards"))
			} else {
				item.Verb = fmt.Sprintf("re-opened %d %s", n, plural(n, "card", "cards"))
			}
			if li.Name != "" {
				item.Detail = li.Name
			}
			return item, true
		}
		return projectActivityItem{}, false

	case "board.updated":
		item.CardID = ""
		item.CardName = ""
		item.Category = "board"
		if tpl := strVal(d, "appliedTemplate"); tpl != "" {
			item.Verb = fmt.Sprintf("applied template “%s”", singleLineSnippet(tpl, 48))
			return item, true
		}
		switch strVal(d, "auto") {
		case "bulkRestore":
			n := intVal(d, "cards")
			if n > 0 {
				item.Verb = fmt.Sprintf("restored %d %s", n, plural(n, "card", "cards"))
				return item, true
			}
		case "bulkDelete":
			n := intVal(d, "cards")
			if n > 0 {
				item.Verb = fmt.Sprintf("deleted %d %s", n, plural(n, "card", "cards"))
				return item, true
			}
		}
		return projectActivityItem{}, false

	case "board.created":
		item.CardID = ""
		item.CardName = ""
		item.Category = "board"
		item.Verb = "created board"
		return item, true
	}

	return projectActivityItem{}, false
}

func (p *projectFeedProjector) resolveActor(a events.Actor, overrides map[string]projectActivityActor) projectActivityActor {
	if overrides != nil && a.ID != "" {
		if ov, ok := overrides[a.ID]; ok {
			return ov
		}
	}
	name := a.Name
	if name == "" {
		name = "Weave"
	}
	return projectActivityActor{ID: a.ID, Name: name, IsAgent: a.IsAgent}
}

func (p *projectFeedProjector) resolveMemberName(uid, fallback string, overrides map[string]projectActivityActor) string {
	if overrides != nil && uid != "" {
		if ov, ok := overrides[uid]; ok {
			return ov.Name
		}
	}
	return fallback
}

// feedMetaTTL bounds how long shared project-feed metadata (list names/types, label names,
// user names, card names) is reused across viewers watching the same project. Short enough
// that rare out-of-band updates settle quickly, while coalescing concurrent viewer drains into
// a single SQLite read.
var feedMetaTTL = 2 * time.Second

const (
	feedCacheMaxEntries = 4096
	feedCacheMaxDBs     = 16
	feedCacheIdleDBTTL  = 30 * time.Second
)

type cachedList struct {
	info  listInfo
	found bool
	exp   time.Time
}

type cachedStr struct {
	val   string
	found bool
	exp   time.Time
}

type feedDBCache struct {
	lastUsed atomic.Int64 // unix nanos

	listsMu sync.Mutex
	lists   map[string]cachedList // "boardID:listID" -> cachedList

	labelsMu sync.Mutex
	labels   map[string]cachedStr // "boardID:labelID" -> cachedStr

	usersMu sync.Mutex
	users   map[string]cachedStr // userID -> cachedStr

	cardsMu sync.Mutex
	cards   map[string]cachedStr // cardID -> cachedStr

	// Atomic query counters for tests verifying batching & multi-viewer cache reuse.
	listQueries  atomic.Int64
	labelQueries atomic.Int64
	userQueries  atomic.Int64
	cardQueries  atomic.Int64
}

var (
	feedCachesMu sync.Mutex
	feedCaches   = map[*db.DB]*feedDBCache{}
)

func feedCacheFor(d *db.DB) *feedDBCache {
	now := time.Now().UnixNano()
	feedCachesMu.Lock()
	defer feedCachesMu.Unlock()
	if c, ok := feedCaches[d]; ok {
		c.lastUsed.Store(now)
		return c
	}
	// Evict stale test DBs so closed *db.DB instances are never pinned in memory.
	cutoff := now - int64(feedCacheIdleDBTTL)
	for k, v := range feedCaches {
		if v.lastUsed.Load() < cutoff {
			delete(feedCaches, k)
		}
	}
	if len(feedCaches) >= feedCacheMaxDBs {
		var oldestKey *db.DB
		var oldestTS int64
		for k, v := range feedCaches {
			ts := v.lastUsed.Load()
			if oldestKey == nil || ts < oldestTS {
				oldestKey, oldestTS = k, ts
			}
		}
		if oldestKey != nil {
			delete(feedCaches, oldestKey)
		}
	}
	c := &feedDBCache{
		lists:  map[string]cachedList{},
		labels: map[string]cachedStr{},
		users:  map[string]cachedStr{},
		cards:  map[string]cachedStr{},
	}
	c.lastUsed.Store(now)
	feedCaches[d] = c
	return c
}

func (c *feedDBCache) invalidateList(boardID, listID string) {
	c.listsMu.Lock()
	delete(c.lists, boardID+":"+listID)
	c.listsMu.Unlock()
}

func (c *feedDBCache) invalidateLabels() {
	c.labelsMu.Lock()
	clear(c.labels)
	c.labelsMu.Unlock()
}

func (c *feedDBCache) invalidateCard(cardID string) {
	c.cardsMu.Lock()
	delete(c.cards, cardID)
	c.cardsMu.Unlock()
}

func (p *projectFeedProjector) lookupLists(ctx context.Context, byBoard map[string]map[string]struct{}) map[string]listInfo {
	out := map[string]listInfo{}
	if len(byBoard) == 0 {
		return out
	}
	cache := feedCacheFor(p.db)
	cache.listsMu.Lock()
	defer cache.listsMu.Unlock()

	now := time.Now()
	missBoards := map[string]struct{}{}
	missIDs := map[string]struct{}{}
	missPairs := map[string]struct{}{}
	for boardID, idsMap := range byBoard {
		for id := range idsMap {
			key := boardID + ":" + id
			if ent, ok := cache.lists[key]; ok && now.Before(ent.exp) {
				if ent.found {
					out[key] = ent.info
				}
				continue
			}
			missBoards[boardID] = struct{}{}
			missIDs[id] = struct{}{}
			missPairs[key] = struct{}{}
		}
	}
	if len(missPairs) == 0 {
		return out
	}

	bph := make([]string, 0, len(missBoards))
	lph := make([]string, 0, len(missIDs))
	args := make([]any, 0, len(missBoards)+len(missIDs))
	for bid := range missBoards {
		bph = append(bph, "?")
		args = append(args, bid)
	}
	for lid := range missIDs {
		lph = append(lph, "?")
		args = append(args, lid)
	}
	q := `SELECT board_id, id, name, COALESCE(type,'active') FROM lists WHERE board_id IN (` + strings.Join(bph, ",") + `) AND id IN (` + strings.Join(lph, ",") + `)`
	cache.listQueries.Add(1)
	rows, err := p.db.QueryContext(ctx, q, args...)
	if err != nil {
		log.Printf("project feed: lookupLists: %v", err)
		return out
	}
	exp := now.Add(feedMetaTTL)
	for rows.Next() {
		var boardID, id, name, typ string
		if err := rows.Scan(&boardID, &id, &name, &typ); err != nil {
			log.Printf("project feed: lookupLists scan: %v", err)
			continue
		}
		key := boardID + ":" + id
		if _, want := missPairs[key]; !want {
			continue
		}
		info := listInfo{Name: name, Type: typ}
		out[key] = info
		cache.lists[key] = cachedList{info: info, found: true, exp: exp}
		delete(missPairs, key)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		log.Printf("project feed: lookupLists rows: %v", rerr)
	} else {
		for key := range missPairs {
			cache.lists[key] = cachedList{found: false, exp: exp}
		}
	}
	if len(cache.lists) > feedCacheMaxEntries {
		for k, v := range cache.lists {
			if !now.Before(v.exp) {
				delete(cache.lists, k)
			}
		}
		if len(cache.lists) > feedCacheMaxEntries {
			clear(cache.lists)
		}
	}
	return out
}

func (p *projectFeedProjector) lookupUsers(ctx context.Context, idsMap map[string]struct{}) map[string]string {
	out := map[string]string{}
	if len(idsMap) == 0 {
		return out
	}
	cache := feedCacheFor(p.db)
	cache.usersMu.Lock()
	defer cache.usersMu.Unlock()

	now := time.Now()
	miss := map[string]struct{}{}
	for id := range idsMap {
		if ent, ok := cache.users[id]; ok && now.Before(ent.exp) {
			if ent.found {
				out[id] = ent.val
			}
			continue
		}
		miss[id] = struct{}{}
	}
	if len(miss) == 0 {
		return out
	}

	args := make([]any, 0, len(miss))
	ph := make([]string, 0, len(miss))
	for id := range miss {
		ph = append(ph, "?")
		args = append(args, id)
	}
	cache.userQueries.Add(1)
	rows, err := p.db.QueryContext(ctx, `SELECT id, name FROM users WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		log.Printf("project feed: lookupUsers: %v", err)
		return out
	}
	exp := now.Add(feedMetaTTL)
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			log.Printf("project feed: lookupUsers scan: %v", err)
			continue
		}
		out[id] = name
		cache.users[id] = cachedStr{val: name, found: true, exp: exp}
		delete(miss, id)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		log.Printf("project feed: lookupUsers rows: %v", rerr)
	} else {
		for id := range miss {
			cache.users[id] = cachedStr{found: false, exp: exp}
		}
	}
	if len(cache.users) > feedCacheMaxEntries {
		for k, v := range cache.users {
			if !now.Before(v.exp) {
				delete(cache.users, k)
			}
		}
		if len(cache.users) > feedCacheMaxEntries {
			clear(cache.users)
		}
	}
	return out
}

func (p *projectFeedProjector) lookupLabels(ctx context.Context, byBoard map[string]map[string]struct{}) map[string]string {
	out := map[string]string{}
	if len(byBoard) == 0 {
		return out
	}
	cache := feedCacheFor(p.db)
	cache.labelsMu.Lock()
	defer cache.labelsMu.Unlock()

	now := time.Now()
	missBoards := map[string]struct{}{}
	missIDs := map[string]struct{}{}
	missPairs := map[string]struct{}{}
	for boardID, idsMap := range byBoard {
		for id := range idsMap {
			key := boardID + ":" + id
			if ent, ok := cache.labels[key]; ok && now.Before(ent.exp) {
				if ent.found {
					out[key] = ent.val
				}
				continue
			}
			missBoards[boardID] = struct{}{}
			missIDs[id] = struct{}{}
			missPairs[key] = struct{}{}
		}
	}
	if len(missPairs) == 0 {
		return out
	}

	bph := make([]string, 0, len(missBoards))
	lph := make([]string, 0, len(missIDs))
	args := make([]any, 0, len(missBoards)+len(missIDs))
	for bid := range missBoards {
		bph = append(bph, "?")
		args = append(args, bid)
	}
	for lid := range missIDs {
		lph = append(lph, "?")
		args = append(args, lid)
	}
	q := `SELECT b.id, l.id, COALESCE(l.name,'') FROM boards b JOIN labels l ON ` + db.LabelOnBoard("l", "b.id") +
		` WHERE b.id IN (` + strings.Join(bph, ",") + `) AND l.id IN (` + strings.Join(lph, ",") + `)`
	cache.labelQueries.Add(1)
	rows, err := p.db.QueryContext(ctx, q, args...)
	if err != nil {
		log.Printf("project feed: lookupLabels: %v", err)
		return out
	}
	exp := now.Add(feedMetaTTL)
	for rows.Next() {
		var boardID, id, name string
		if err := rows.Scan(&boardID, &id, &name); err != nil {
			log.Printf("project feed: lookupLabels scan: %v", err)
			continue
		}
		key := boardID + ":" + id
		if _, want := missPairs[key]; !want {
			continue
		}
		out[key] = name
		cache.labels[key] = cachedStr{val: name, found: true, exp: exp}
		delete(missPairs, key)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		log.Printf("project feed: lookupLabels rows: %v", rerr)
	} else {
		for key := range missPairs {
			cache.labels[key] = cachedStr{found: false, exp: exp}
		}
	}
	if len(cache.labels) > feedCacheMaxEntries {
		for k, v := range cache.labels {
			if !now.Before(v.exp) {
				delete(cache.labels, k)
			}
		}
		if len(cache.labels) > feedCacheMaxEntries {
			clear(cache.labels)
		}
	}
	return out
}

func isCardLevelFeedType(t string) bool {
	switch t {
	case "comment.created", "card.updated", "card.archived", "card.restored",
		"card.claimed", "card.released", "member.added", "member.removed",
		"attachment.created", "attachment.deleted", "task.created", "task.updated":
		return true
	}
	return false
}

// lookupAlsoBoards counts how many viewable boards in p.boards each card is placed on.
// Never counts boards outside p.boards (no hidden-placement leakage).
func (p *projectFeedProjector) lookupAlsoBoards(ctx context.Context, cardIDs map[string]struct{}) map[string]int {
	out := map[string]int{}
	if len(cardIDs) == 0 || len(p.boards) <= 1 {
		return out
	}
	args := make([]any, 0, len(cardIDs)+len(p.boards))
	cph := make([]string, 0, len(cardIDs))
	for id := range cardIDs {
		cph = append(cph, "?")
		args = append(args, id)
	}
	bph := make([]string, 0, len(p.boards))
	for bid := range p.boards {
		bph = append(bph, "?")
		args = append(args, bid)
	}
	q := `SELECT card_id, COUNT(DISTINCT board_id) FROM card_placements WHERE card_id IN (` + strings.Join(cph, ",") + `) AND board_id IN (` + strings.Join(bph, ",") + `) GROUP BY card_id`
	rows, err := p.db.QueryContext(ctx, q, args...)
	if err != nil {
		log.Printf("project feed: lookupAlsoBoards: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var cid string
		var cnt int
		if err := rows.Scan(&cid, &cnt); err != nil {
			log.Printf("project feed: lookupAlsoBoards scan: %v", err)
			continue
		}
		out[cid] = cnt
	}
	if err := rows.Err(); err != nil {
		log.Printf("project feed: lookupAlsoBoards rows: %v", err)
	}
	return out
}

func (p *projectFeedProjector) lookupCardNames(ctx context.Context, idsMap map[string]struct{}) map[string]string {
	out := map[string]string{}
	if len(idsMap) == 0 {
		return out
	}
	cache := feedCacheFor(p.db)
	cache.cardsMu.Lock()
	defer cache.cardsMu.Unlock()

	now := time.Now()
	miss := map[string]struct{}{}
	for id := range idsMap {
		if ent, ok := cache.cards[id]; ok && now.Before(ent.exp) {
			if ent.found {
				out[id] = ent.val
			}
			continue
		}
		miss[id] = struct{}{}
	}
	if len(miss) == 0 {
		return out
	}

	args := make([]any, 0, len(miss))
	ph := make([]string, 0, len(miss))
	for id := range miss {
		ph = append(ph, "?")
		args = append(args, id)
	}
	cache.cardQueries.Add(1)
	rows, err := p.db.QueryContext(ctx, `SELECT id, name FROM cards WHERE id IN (`+strings.Join(ph, ",")+`) AND is_draft=0 AND is_template=0`, args...)
	if err != nil {
		log.Printf("project feed: lookupCardNames: %v", err)
		return out
	}
	exp := now.Add(feedMetaTTL)
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			log.Printf("project feed: lookupCardNames scan: %v", err)
			continue
		}
		out[id] = name
		cache.cards[id] = cachedStr{val: name, found: true, exp: exp}
		delete(miss, id)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		log.Printf("project feed: lookupCardNames rows: %v", rerr)
	} else {
		for id := range miss {
			cache.cards[id] = cachedStr{found: false, exp: exp}
		}
	}
	if len(cache.cards) > feedCacheMaxEntries {
		for k, v := range cache.cards {
			if !now.Before(v.exp) {
				delete(cache.cards, k)
			}
		}
		if len(cache.cards) > feedCacheMaxEntries {
			clear(cache.cards)
		}
	}
	return out
}

func verbWithList(prefix, listName, fallback string) string {
	if listName == "" {
		return fallback
	}
	return prefix + " " + listName
}

func describeCardChanges(changed []string, card *events.CardSnap) string {
	if len(changed) == 1 {
		switch changed[0] {
		case "isClosed":
			if card != nil && card.IsClosed {
				return "closed"
			}
			return "re-opened"
		case "startDate":
			if card != nil && card.StartDate != nil && *card.StartDate != "" {
				if lbl := formatShortDate(*card.StartDate); lbl != "" {
					return "start date set (" + lbl + ")"
				}
				return "start date set"
			}
			return "start date cleared"
		case "dueDate":
			if card != nil && card.DueDate != nil && *card.DueDate != "" {
				if lbl := formatShortDate(*card.DueDate); lbl != "" {
					return "due date set (" + lbl + ")"
				}
				return "due date set"
			}
			return "due date cleared"
		case "isDueCompleted":
			return "due date status updated"
		case "description":
			return "description updated"
		case "name":
			return "renamed"
		default:
			return "updated"
		}
	}
	var parts []string
	for _, c := range changed {
		switch c {
		case "isClosed":
			if card != nil && card.IsClosed {
				parts = append(parts, "closed")
			} else {
				parts = append(parts, "re-opened")
			}
		case "startDate":
			parts = append(parts, "start date")
		case "dueDate":
			parts = append(parts, "due date")
		case "description":
			parts = append(parts, "description")
		case "name":
			parts = append(parts, "title")
		}
	}
	if len(parts) == 0 {
		return "updated"
	}
	if len(parts) == 2 {
		return "updated " + parts[0] + " & " + parts[1]
	}
	if len(parts) > 2 {
		return "updated " + parts[0] + ", " + parts[1] + " & more"
	}
	return "updated " + parts[0]
}

func formatShortDate(raw string) string {
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format("Jan 2")
		}
	}
	return ""
}

func singleLineSnippet(raw string, maxRunes int) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	space := false
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		b.WriteRune(r)
		space = false
	}
	s := strings.TrimSpace(b.String())
	runes := []rune(s)
	if maxRunes > 0 && len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
	}
	return s
}

func strVal(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	s, _ := m[k].(string)
	return s
}

func boolVal(m map[string]any, k string) bool {
	if m == nil {
		return false
	}
	b, _ := m[k].(bool)
	return b
}

// projectFeedHidden reports an event about a board inbox draft or a card template. The stored event carries the marker
// itself (data.draft / data.isTemplate from the writers, or a card snapshot with isDraft / isTemplate): after a hard
// delete there is no cards row left to ask.
func projectFeedHidden(raw string, env events.Envelope) bool {
	if boolVal(env.Data, "draft") || boolVal(env.Data, "isTemplate") {
		return true
	}
	var marker struct {
		Card *struct {
			IsDraft    bool `json:"isDraft"`
			IsTemplate bool `json:"isTemplate"`
		} `json:"card"`
	}
	if err := json.Unmarshal([]byte(raw), &marker); err != nil || marker.Card == nil {
		return false
	}
	return marker.Card.IsDraft || marker.Card.IsTemplate
}

func intVal(m map[string]any, k string) int {
	if m == nil {
		return 0
	}
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func stringSlice(v any) []string {
	switch xs := v.(type) {
	case []any:
		out := make([]string, 0, len(xs))
		for _, x := range xs {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return xs
	}
	return nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func normalizeBoardColor(raw string) string {
	raw = strings.TrimSpace(raw)
	if !feedHexColorRe.MatchString(raw) {
		return ""
	}
	return strings.ToLower(raw)
}
