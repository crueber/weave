package auth

import (
	"sync"
	"testing"
	"time"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/realtime"
	"github.com/crueber/weave/internal/testutil"
)

// presence.set must only publish on real state transitions (not no-op heartbeats) and only
// to viewer rooms that currently have an active subscriber (skipping offline viewers while
// still delivering to online allowed viewers and preserving directory visibility).
func TestPresenceFanoutOptimization(t *testing.T) {
	e := newEnv(t)
	alice := mkUser(t, e, "alice@x.io", "boardUser")
	onlineMate := mkUser(t, e, "mate-on@x.io", "guest")
	offlineMate := mkUser(t, e, "mate-off@x.io", "boardUser")
	onlineHuman := mkUser(t, e, "human-on@x.io", "boardUser")
	offlineHuman := mkUser(t, e, "human-off@x.io", "boardUser")
	onlineOutsiderGuest := mkUser(t, e, "out-on@x.io", "guest")

	now := db.Now()
	sx(t, e, `INSERT INTO projects(id,name,created_at) VALUES('p1','P',?)`, now)
	sx(t, e, `INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b1','p1',1,'Shared',?)`, now)
	for _, uid := range []string{alice.UserID, onlineMate.UserID, offlineMate.UserID} {
		sx(t, e, `INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES(?,?,?,'editor',?)`, db.NewID(), "b1", uid, now)
	}

	var mu sync.Mutex
	var published []realtime.Event
	e.Hub.Tap = func(ev realtime.Event) {
		if ev.Name == "presence.updated" {
			mu.Lock()
			published = append(published, ev)
			mu.Unlock()
		}
	}
	drainPublished := func() []realtime.Event {
		mu.Lock()
		defer mu.Unlock()
		out := append([]realtime.Event(nil), published...)
		published = nil
		return out
	}

	asAlice := testutil.As(e, alice)

	// 1. No subscribers at all: state transition updates DB but publishes 0 events.
	call[OKOut](t, asAlice, "presence.set", PresenceIn{State: "online"})
	if got := drainPublished(); len(got) != 0 {
		t.Fatalf("no subscribers: expected 0 publishes, got %d: %+v", len(got), got)
	}

	// Reset alice back to offline before subscribing online viewers.
	sx(t, e, `UPDATE users SET presence='offline', last_seen_at=NULL WHERE id=?`, alice.UserID)

	// Subscribe only onlineMate, onlineHuman, and onlineOutsiderGuest (offlineMate and offlineHuman have NO subscribers).
	chMate, cancelMate := e.Hub.Subscribe(func(room string) bool { return room == "user:"+onlineMate.UserID })
	defer cancelMate()
	chHuman, cancelHuman := e.Hub.Subscribe(func(room string) bool { return room == "user:"+onlineHuman.UserID })
	defer cancelHuman()
	chOut, cancelOut := e.Hub.Subscribe(func(room string) bool { return room == "user:"+onlineOutsiderGuest.UserID })
	defer cancelOut()

	// 2. Transition offline -> online: publishes ONLY to subscribed allowed viewers (onlineMate, onlineHuman),
	// NOT to offlineMate, offlineHuman, alice (unsubscribed), or onlineOutsiderGuest (restricted outsider).
	call[OKOut](t, asAlice, "presence.set", PresenceIn{State: "online"})
	got := drainPublished()
	rooms := map[string]int{}
	for _, ev := range got {
		rooms[ev.Room]++
	}
	if len(got) != 2 || rooms["user:"+onlineMate.UserID] != 1 || rooms["user:"+onlineHuman.UserID] != 1 ||
		rooms["user:"+offlineMate.UserID] != 0 || rooms["user:"+offlineHuman.UserID] != 0 {
		t.Fatalf("offline->online published to %+v, want only onlineMate and onlineHuman", rooms)
	}
	for name, ch := range map[string]<-chan realtime.Event{"onlineMate": chMate, "onlineHuman": chHuman} {
		select {
		case ev := <-ch:
			if ev.Name != "presence.updated" || ev.Data.(map[string]any)["state"] != "online" {
				t.Fatalf("%s unexpected event: %+v", name, ev)
			}
		default:
			t.Fatalf("%s did not receive presence.updated", name)
		}
	}
	select {
	case ev := <-chOut:
		t.Fatalf("restricted outsider must not receive presence.updated: %+v", ev)
	default:
	}

	// 3. No-op heartbeats (online -> online while fresh): 0 publishes!
	for i := 0; i < 3; i++ {
		call[OKOut](t, asAlice, "presence.set", PresenceIn{State: "online"})
	}
	if got := drainPublished(); len(got) != 0 {
		t.Fatalf("no-op online heartbeats published %d events, want 0", len(got))
	}

	// 4. Real state transition online -> idle: publishes once per active allowed viewer.
	call[OKOut](t, asAlice, "presence.set", PresenceIn{State: "idle"})
	if got := drainPublished(); len(got) != 2 {
		t.Fatalf("online->idle published %d events, want 2: %+v", len(got), got)
	}
	<-chMate
	<-chHuman

	// 5. No-op heartbeat idle -> idle: 0 publishes.
	call[OKOut](t, asAlice, "presence.set", PresenceIn{State: "idle"})
	if got := drainPublished(); len(got) != 0 {
		t.Fatalf("no-op idle heartbeat published %d events, want 0", len(got))
	}

	// 6. Stale heartbeat (> presenceTTL ago): effectivePresence was offline, so online publishes again.
	stale := time.Now().UTC().Add(-(presenceTTL + time.Minute)).Format(time.RFC3339)
	sx(t, e, `UPDATE users SET presence='online', last_seen_at=? WHERE id=?`, stale, alice.UserID)
	call[OKOut](t, asAlice, "presence.set", PresenceIn{State: "online"})
	if got := drainPublished(); len(got) != 2 {
		t.Fatalf("stale->online published %d events, want 2: %+v", len(got), got)
	}

	// 7. Steady-state heartbeat within 60s skips DB write (last_seen_at stays unchanged).
	var beforeSeen string
	if err := e.DB.QueryRow(`SELECT last_seen_at FROM users WHERE id=?`, alice.UserID).Scan(&beforeSeen); err != nil {
		t.Fatal(err)
	}
	recent := time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339)
	sx(t, e, `UPDATE users SET presence='online', last_seen_at=? WHERE id=?`, recent, alice.UserID)
	call[OKOut](t, asAlice, "presence.set", PresenceIn{State: "online"})
	var afterSeen string
	if err := e.DB.QueryRow(`SELECT last_seen_at FROM users WHERE id=?`, alice.UserID).Scan(&afterSeen); err != nil {
		t.Fatal(err)
	}
	if afterSeen != recent {
		t.Fatalf("expected steady-state presence heartbeat <60s to skip DB write; got %s want %s", afterSeen, recent)
	}
	_ = beforeSeen
}
