// Package realtime is an in-process pub/sub hub feeding SSE. Weave runs as a single replica.
package realtime

import "sync"

// Event is pushed to browsers (and `weave watch`). Name examples: card.updated, list.created.
type Event struct {
	Name string `json:"name"`
	Data any    `json:"data"`
	// Room: "board:<id>", "project:<id>", "user:<id>", "global".
	Room string `json:"room"`
}

type Hub struct {
	mu       sync.RWMutex
	predSubs map[chan Event]func(room string) bool
	roomSubs map[string]map[chan Event]struct{}
	subRooms map[chan Event][]string
	// Tap receives every event (webhook dispatcher). Set once at startup.
	Tap        func(Event)
	ticks      map[chan struct{}]struct{}
	boardTicks map[string]map[chan struct{}]struct{}
	// Listeners is the in-memory registry of event-stream listeners (agents on lists).
	Listeners *Listeners
}

func New() *Hub {
	h := &Hub{
		predSubs:   map[chan Event]func(string) bool{},
		roomSubs:   map[string]map[chan Event]struct{}{},
		subRooms:   map[chan Event][]string{},
		ticks:      map[chan struct{}]struct{}{},
		boardTicks: map[string]map[chan struct{}]struct{}{},
	}
	h.Listeners = NewListeners(h)
	return h
}

func wakeChan(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Tick wakes every event-stream tailer: new durable events were written.
// Ticks coalesce (buffer 1); tailers re-read the database from their last seen
// id, so a coalesced tick never loses data.
func (h *Hub) Tick() {
	if h == nil {
		return
	}
	h.mu.RLock()
	for ch := range h.ticks {
		wakeChan(ch)
	}
	if len(h.boardTicks) > 0 {
		seen := make(map[chan struct{}]struct{})
		for _, m := range h.boardTicks {
			for ch := range m {
				if _, ok := seen[ch]; !ok {
					seen[ch] = struct{}{}
					wakeChan(ch)
				}
			}
		}
	}
	h.mu.RUnlock()
}

// TickBoard wakes event-stream tailers watching boardID (plus wildcard tick subscribers).
// If boardID is empty, it falls back to Tick().
func (h *Hub) TickBoard(boardID string) {
	if h == nil {
		return
	}
	if boardID == "" {
		h.Tick()
		return
	}
	h.mu.RLock()
	for ch := range h.ticks {
		wakeChan(ch)
	}
	for ch := range h.boardTicks[boardID] {
		wakeChan(ch)
	}
	h.mu.RUnlock()
}

// SubscribeTicks returns a coalescing wildcard wake-up channel.
func (h *Hub) SubscribeTicks() (<-chan struct{}, func()) {
	ts := h.SubscribeBoardTicks()
	return ts.C(), ts.Close
}

// TickSub is a dynamically updateable board-scoped (or wildcard) tick subscription.
type TickSub struct {
	hub    *Hub
	ch     chan struct{}
	mu     sync.Mutex
	wild   bool
	boards []string
	closed bool
}

// C returns the coalescing wake-up channel.
func (ts *TickSub) C() <-chan struct{} { return ts.ch }

// SubscribeBoardTicks returns a coalescing wake-up subscription scoped to boardIDs.
// Empty boardIDs registers a wildcard subscription woken by any Tick or TickBoard.
func (h *Hub) SubscribeBoardTicks(boardIDs ...string) *TickSub {
	ts := &TickSub{hub: h, ch: make(chan struct{}, 1)}
	if h == nil {
		return ts
	}
	ts.SetBoards(boardIDs)
	return ts
}

// SetBoards updates the set of boards this subscription listens to (empty = wildcard).
func (ts *TickSub) SetBoards(boardIDs []string) {
	if ts == nil || ts.hub == nil {
		return
	}
	clean := dedupeNonEmpty(boardIDs)
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.closed {
		return
	}
	h := ts.hub
	h.mu.Lock()
	ts.removeLocked()
	if len(clean) == 0 {
		if h.ticks == nil {
			h.ticks = map[chan struct{}]struct{}{}
		}
		h.ticks[ts.ch] = struct{}{}
		ts.wild = true
		ts.boards = nil
	} else {
		if h.boardTicks == nil {
			h.boardTicks = map[string]map[chan struct{}]struct{}{}
		}
		for _, b := range clean {
			m := h.boardTicks[b]
			if m == nil {
				m = map[chan struct{}]struct{}{}
				h.boardTicks[b] = m
			}
			m[ts.ch] = struct{}{}
		}
		ts.wild = false
		ts.boards = clean
	}
	h.mu.Unlock()
}

// Close unsubscribes from the Hub.
func (ts *TickSub) Close() {
	if ts == nil || ts.hub == nil {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.closed {
		return
	}
	ts.closed = true
	ts.hub.mu.Lock()
	ts.removeLocked()
	ts.hub.mu.Unlock()
}

func (ts *TickSub) removeLocked() {
	h := ts.hub
	if ts.wild {
		delete(h.ticks, ts.ch)
		ts.wild = false
	}
	for _, b := range ts.boards {
		if m := h.boardTicks[b]; m != nil {
			delete(m, ts.ch)
			if len(m) == 0 {
				delete(h.boardTicks, b)
			}
		}
	}
	ts.boards = nil
}

func dedupeNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

// SubscribeRooms registers a listener indexed directly by exact room names for O(1) lookup.
func (h *Hub) SubscribeRooms(rooms ...string) (<-chan Event, func()) {
	ch := make(chan Event, 64)
	clean := dedupeNonEmpty(rooms)
	h.mu.Lock()
	if h.roomSubs == nil {
		h.roomSubs = map[string]map[chan Event]struct{}{}
	}
	if h.subRooms == nil {
		h.subRooms = map[chan Event][]string{}
	}
	h.subRooms[ch] = clean
	for _, rm := range clean {
		m := h.roomSubs[rm]
		if m == nil {
			m = map[chan Event]struct{}{}
			h.roomSubs[rm] = m
		}
		m[ch] = struct{}{}
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		rms := h.subRooms[ch]
		delete(h.subRooms, ch)
		for _, rm := range rms {
			if m := h.roomSubs[rm]; m != nil {
				delete(m, ch)
				if len(m) == 0 {
					delete(h.roomSubs, rm)
				}
			}
		}
		h.mu.Unlock()
	}
}

// Subscribe registers a listener filtered by allow(room). Prefer SubscribeRooms when rooms are known.
func (h *Hub) Subscribe(allow func(room string) bool) (<-chan Event, func()) {
	ch := make(chan Event, 64)
	h.mu.Lock()
	if h.predSubs == nil {
		h.predSubs = map[chan Event]func(string) bool{}
	}
	h.predSubs[ch] = allow
	h.mu.Unlock()
	return ch, func() { h.mu.Lock(); delete(h.predSubs, ch); h.mu.Unlock() }
}

// HasAnySubscribers reports whether at least one subscriber is currently attached to the hub.
func (h *Hub) HasAnySubscribers() bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	n := len(h.subRooms) + len(h.predSubs)
	h.mu.RUnlock()
	return n > 0
}

// HasSubscribers reports whether at least one active subscriber accepts room.
func (h *Hub) HasSubscribers(room string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.roomSubs[room]) > 0 {
		return true
	}
	for _, allow := range h.predSubs {
		if allow(room) {
			return true
		}
	}
	return false
}

func (h *Hub) Publish(e Event) {
	if h == nil {
		return
	}
	h.mu.RLock()
	for ch := range h.roomSubs[e.Room] {
		select {
		case ch <- e:
		default: // slow consumer: drop; client refetches on reconnect
		}
	}
	for ch, allow := range h.predSubs {
		if allow(e.Room) {
			select {
			case ch <- e:
			default: // slow consumer: drop; client refetches on reconnect
			}
		}
	}
	h.mu.RUnlock()
	if h.Tap != nil {
		h.Tap(e)
	}
}
