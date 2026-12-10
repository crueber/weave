package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crueber/weave/internal/domain/auth"
)

type sseFrame struct {
	ID    string
	Event string
	Data  string
}

func openSSE(t *testing.T, url, key string) (*http.Response, <-chan sseFrame, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	ch := make(chan sseFrame, 64)
	go func() {
		defer close(ch)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 64*1024), 512*1024)
		var cur sseFrame
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if cur.Event != "" || cur.Data != "" {
					ch <- cur
					cur = sseFrame{}
				}
				continue
			}
			switch {
			case strings.HasPrefix(line, "id:"):
				cur.ID = strings.TrimSpace(line[3:])
			case strings.HasPrefix(line, "event:"):
				cur.Event = strings.TrimSpace(line[6:])
			case strings.HasPrefix(line, "data:"):
				if cur.Data != "" {
					cur.Data += "\n"
				}
				cur.Data += strings.TrimSpace(line[5:])
			}
		}
	}()
	return res, ch, cancel
}

func waitFrame(t *testing.T, ch <-chan sseFrame, wantEvent string, timeout time.Duration) sseFrame {
	t.Helper()
	dead := time.After(timeout)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("SSE stream closed while waiting for %q", wantEvent)
			}
			if wantEvent == "" || f.Event == wantEvent {
				return f
			}
		case <-dead:
			t.Fatalf("timed out waiting for SSE event %q", wantEvent)
		}
	}
}

func TestProjectStreamAuthzAndProjection(t *testing.T) {
	e := newEnv(t)

	// Project owner creates a project with two boards: A (visible to member) and B (hidden from member).
	ownerKey := e.newUser("owner@x.io", "boardUser")
	memberKey := e.newUser("member@x.io", "boardUser")
	var memberID string
	if err := e.d.QueryRow(`SELECT id FROM users WHERE email=?`, "member@x.io").Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	outsiderKey := e.newUser("outsider@x.io", "boardUser")
	otherAdminKey := e.newUser("otheradmin@x.io", "admin")

	proj := e.must(ownerKey, "POST", "/projects", map[string]any{"name": "LiveProj"})
	pid := id(proj)
	bA := e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Alpha", "color": "#3e4fd6"})
	bB := e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Secret", "color": "#cc3344"})
	bAID, bBID := id(bA), id(bB)

	lA1 := id(e.must(ownerKey, "POST", "/boards/"+bAID+"/lists", map[string]any{"name": "Todo"}))
	lA2 := id(e.must(ownerKey, "POST", "/boards/"+bAID+"/lists", map[string]any{"name": "Done", "type": "closed"}))
	lB1 := id(e.must(ownerKey, "POST", "/boards/"+bBID+"/lists", map[string]any{"name": "Private"}))

	// Add member to Board A only.
	e.must(ownerKey, "POST", "/boards/"+bAID+"/members", map[string]any{"userId": memberID, "role": "editor"})

	// Outsider AND non-member admin both get 404 (no admin content bypass).
	for name, k := range map[string]string{"outsider": outsiderKey, "non-member admin": otherAdminKey} {
		req, _ := http.NewRequest("GET", e.ts.URL+"/events?project="+pid+"&notify=1&view=project", nil)
		req.Header.Set("Authorization", "Bearer "+k)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Fatalf("%s got %d, want 404", name, res.StatusCode)
		}
	}

	// Open stream as member (sees Alpha only) and as owner (sees both Alpha and Secret).
	resM, chM, cancelM := openSSE(t, e.ts.URL+"/events?project="+pid+"&notify=1&view=project", memberKey)
	defer cancelM()
	if resM.StatusCode != 200 {
		t.Fatalf("member stream status %d", resM.StatusCode)
	}
	waitFrame(t, chM, "ready", 3*time.Second)

	resO, chO, cancelO := openSSE(t, e.ts.URL+"/events?project="+pid+"&notify=1&view=project", ownerKey)
	defer cancelO()
	if resO.StatusCode != 200 {
		t.Fatalf("owner stream status %d", resO.StatusCode)
	}
	waitFrame(t, chO, "ready", 3*time.Second)

	// 1. Secret board card: owner sees it, member MUST NOT.
	e.must(ownerKey, "POST", "/lists/"+lB1+"/cards", map[string]any{"name": "Top Secret Card"})
	fO := waitFrame(t, chO, "project.activity", 4*time.Second)
	var item map[string]any
	if err := json.Unmarshal([]byte(fO.Data), &item); err != nil {
		t.Fatal(err)
	}
	if item["boardName"] != "Secret" || item["cardName"] != "Top Secret Card" {
		t.Fatalf("unexpected owner secret event: %v", item)
	}

	// 2. Member creates a card on Alpha (self-authored event MUST be shown).
	cardA := id(e.must(memberKey, "POST", "/lists/"+lA1+"/cards", map[string]any{"name": "Build SSE"}))
	fM := waitFrame(t, chM, "project.activity", 4*time.Second)
	item = map[string]any{}
	_ = json.Unmarshal([]byte(fM.Data), &item)
	if item["boardName"] != "Alpha" || item["cardName"] != "Build SSE" || item["verb"] != "added to Todo" {
		t.Fatalf("unexpected member create event: %v", item)
	}
	// Drain matching owner event
	waitFrame(t, chO, "project.activity", 4*time.Second)

	// 3. Move card to closed list -> "closed in Done".
	e.must(ownerKey, "POST", "/cards/"+cardA+"/move", map[string]any{"listId": lA2})
	fM = waitFrame(t, chM, "project.activity", 4*time.Second)
	item = map[string]any{}
	_ = json.Unmarshal([]byte(fM.Data), &item)
	if item["verb"] != "closed in Done" {
		t.Fatalf("move to closed list verb=%q, want 'closed in Done'", item["verb"])
	}
	waitFrame(t, chO, "project.activity", 4*time.Second)

	// 4. Claim + renew: claim arrives, renew is suppressed!
	e.must(memberKey, "POST", "/cards/"+cardA+"/claim", map[string]any{"ttlSeconds": 300})
	// claim emits member.added + card.claimed; read until card.claimed
	gotClaim := false
	for i := 0; i < 3 && !gotClaim; i++ {
		f := waitFrame(t, chM, "project.activity", 4*time.Second)
		var m map[string]any
		_ = json.Unmarshal([]byte(f.Data), &m)
		if m["type"] == "card.claimed" {
			gotClaim = true
		}
	}
	if !gotClaim {
		t.Fatal("expected card.claimed event")
	}
	// Renew lease (must NOT emit project.activity)
	e.must(memberKey, "POST", "/cards/"+cardA+"/renew", map[string]any{"ttlSeconds": 600})

	// 5. Place card on Secret board too, then comment mentioning member:
	// - Owner sees ONE deduplicated comment event with alsoBoards == 1 and sanitized snippet!
	// - Member sees comment event with alsoBoards == 0 (never counts hidden Secret board!) AND receives a live `notification` event on the same stream!
	e.must(ownerKey, "POST", "/cards/"+cardA+"/placements", map[string]any{"listId": lB1})
	// Drain owner's card.placed + member's claim/member events on owner stream
	for {
		select {
		case <-chO:
		case <-time.After(150 * time.Millisecond):
			goto postComment
		}
	}
postComment:
	e.must(ownerKey, "POST", "/cards/"+cardA+"/comments", map[string]any{
		"text": "Hey @[member@x.io](" + memberID + ")\nplease review this carefully!",
	})

	// Owner receives 1 comment event with alsoBoards: 1 and clean 1-line snippet.
	fO = waitFrame(t, chO, "project.activity", 4*time.Second)
	item = map[string]any{}
	_ = json.Unmarshal([]byte(fO.Data), &item)
	if item["type"] != "comment.created" {
		t.Fatalf("owner got type=%v, want comment.created (%v)", item["type"], item)
	}
	if int(item["alsoBoards"].(float64)) != 1 {
		t.Fatalf("owner alsoBoards=%v, want 1", item["alsoBoards"])
	}
	if snip, _ := item["snippet"].(string); !strings.Contains(snip, "@member@x.io please review") || strings.Contains(snip, memberID) {
		t.Fatalf("unexpected sanitized snippet: %q", snip)
	}
	// Ensure no second duplicate comment arrived for owner
	select {
	case dup := <-chO:
		if dup.Event == "project.activity" && strings.Contains(dup.Data, "comment.created") {
			t.Fatalf("duplicate multi-board comment event: %s", dup.Data)
		}
	case <-time.After(250 * time.Millisecond):
	}

	// Member receives comment (with alsoBoards omitted/0) AND notification bell event on same stream!
	gotComment, gotNotif := false, false
	deadline := time.After(4 * time.Second)
	for !gotComment || !gotNotif {
		select {
		case f := <-chM:
			switch f.Event {
			case "project.activity":
				var m map[string]any
				_ = json.Unmarshal([]byte(f.Data), &m)
				if m["type"] == "card.claimed" {
					t.Fatalf("card.renew should have been suppressed, got %v", m)
				}
				if m["type"] == "comment.created" {
					if m["alsoBoards"] != nil && int(m["alsoBoards"].(float64)) != 0 {
						t.Fatalf("member saw hidden placement count: %v", m["alsoBoards"])
					}
					gotComment = true
				}
			case "notification":
				gotNotif = true
			}
		case <-deadline:
			t.Fatalf("member missing events: gotComment=%v gotNotif=%v", gotComment, gotNotif)
		}
	}
}

func TestProjectTilesRefreshPreservesOrder(t *testing.T) {
	e := newEnv(t)
	ownerKey, err := auth.MintKey(context.Background(), e.d, "tiles@x.io", "boardUser")
	if err != nil {
		t.Fatal(err)
	}
	proj := e.must(ownerKey.Key, "POST", "/projects", map[string]any{"name": "OrderProj"})
	pid := id(proj)
	b1 := id(e.must(ownerKey.Key, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "FirstBoard"}))
	b2 := id(e.must(ownerKey.Key, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "SecondBoard"}))

	// Request tiles in reversed explicit order -> response keeps b2 before b1 even though b2 was created second.
	req, _ := http.NewRequest("GET", e.ts.URL+"/ui/projects/"+pid+"/tiles?order="+b2+","+b1, nil)
	req.Header.Set("Authorization", "Bearer "+ownerKey.Key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("tiles status %d", res.StatusCode)
	}
	var buf strings.Builder
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		buf.WriteString(sc.Text())
	}
	body := buf.String()
	i2, i1 := strings.Index(body, "SecondBoard"), strings.Index(body, "FirstBoard")
	if i2 < 0 || i1 < 0 || i2 > i1 {
		t.Fatalf("order not preserved: SecondBoard=%d FirstBoard=%d", i2, i1)
	}
	if !strings.Contains(body, `id="projects-pulse-wrap"`) || !strings.Contains(body, `hx-swap-oob="outerHTML"`) {
		t.Fatalf("missing OOB pulse swap in tiles fragment: %s", body)
	}
}

func waitProjectSync(t *testing.T, ch <-chan sseFrame, wantScope string, timeout time.Duration) {
	t.Helper()
	f := waitFrame(t, ch, "project.sync", timeout)
	var m struct {
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal([]byte(f.Data), &m); err != nil {
		t.Fatalf("invalid project.sync JSON %q: %v", f.Data, err)
	}
	if m.Scope != wantScope {
		t.Fatalf("project.sync scope=%q, want %q (data=%s)", m.Scope, wantScope, f.Data)
	}
}

func assertNoProjectEvents(t *testing.T, ch <-chan sseFrame, wait time.Duration) {
	t.Helper()
	dead := time.After(wait)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				return
			}
			if f.Event == "project.sync" || f.Event == "project.activity" {
				t.Fatalf("unexpected leaked project event %q: %s", f.Event, f.Data)
			}
		case <-dead:
			return
		}
	}
}

func drainProjectFrames(ch <-chan sseFrame, wait time.Duration) {
	dead := time.After(wait)
	for {
		select {
		case <-ch:
		case <-dead:
			return
		}
	}
}

func TestProjectStreamZeroBoardCreate(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("zero-owner@x.io", "boardUser")
	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "EmptyProj"}))

	res, ch, cancel := openSSE(t, e.ts.URL+"/events?project="+pid+"&notify=1&view=project", ownerKey)
	defer cancel()
	if res.StatusCode != 200 {
		t.Fatalf("stream status %d", res.StatusCode)
	}
	waitFrame(t, ch, "ready", 3*time.Second)

	// 0 -> 1 board creation must promptly emit BOTH project.sync and project.activity (no last-seq skip race).
	e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "First Board", "color": "#3e4fd6"})
	gotSync, gotActivity := false, false
	dead := time.After(1500 * time.Millisecond)
	for !gotSync || !gotActivity {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("stream closed waiting for 0->1 events")
			}
			switch f.Event {
			case "project.sync":
				var m map[string]string
				_ = json.Unmarshal([]byte(f.Data), &m)
				if m["scope"] != "boards" {
					t.Fatalf("sync scope=%q, want boards", m["scope"])
				}
				gotSync = true
			case "project.activity":
				var m map[string]any
				_ = json.Unmarshal([]byte(f.Data), &m)
				if m["type"] == "board.created" && m["boardName"] == "First Board" {
					gotActivity = true
				}
			}
		case <-dead:
			t.Fatalf("timed out on 0->1 board.create: gotSync=%v gotActivity=%v", gotSync, gotActivity)
		}
	}
}

func TestProjectStreamSyncAndPrivacy(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("sync-owner@x.io", "boardUser")
	memberKey := e.newUser("sync-member@x.io", "boardUser")
	memberID := e.userID(memberKey)

	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "SyncProj"}))
	otherPID := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "OtherProj"}))

	bVis := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "VisibleBoard", "color": "#3e4fd6"}))
	bVis2 := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "VisibleBoard2"}))
	e.must(ownerKey, "POST", "/boards/"+bVis+"/members", map[string]any{"userId": memberID, "role": "editor"})
	e.must(ownerKey, "POST", "/boards/"+bVis2+"/members", map[string]any{"userId": memberID, "role": "editor"})

	resO, chO, cancelO := openSSE(t, e.ts.URL+"/events?project="+pid+"&notify=1&view=project", ownerKey)
	defer cancelO()
	if resO.StatusCode != 200 {
		t.Fatalf("owner stream status %d", resO.StatusCode)
	}
	waitFrame(t, chO, "ready", 3*time.Second)

	resM, chM, cancelM := openSSE(t, e.ts.URL+"/events?project="+pid+"&notify=1&view=project", memberKey)
	defer cancelM()
	if resM.StatusCode != 200 {
		t.Fatalf("member stream status %d", resM.StatusCode)
	}
	waitFrame(t, chM, "ready", 3*time.Second)

	// 1. Hidden board create, update (rename/color), list create, and delete:
	// Owner receives project.sync, member receives ZERO project.sync or project.activity.
	bHidden := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "HiddenBoard"}))
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	assertNoProjectEvents(t, chM, 250*time.Millisecond)

	e.must(ownerKey, "PATCH", "/boards/"+bHidden, map[string]any{"name": "HiddenRenamed", "color": "#cc3344"})
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	assertNoProjectEvents(t, chM, 250*time.Millisecond)

	e.must(ownerKey, "POST", "/boards/"+bHidden+"/lists", map[string]any{"name": "HiddenList"})
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	assertNoProjectEvents(t, chM, 250*time.Millisecond)

	e.must(ownerKey, "DELETE", "/boards/"+bHidden, nil)
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	assertNoProjectEvents(t, chM, 250*time.Millisecond)

	// 2. Viewable board update (rename + color) -> both owner and member get project.sync.
	e.must(ownerKey, "PATCH", "/boards/"+bVis, map[string]any{"name": "VisibleRenamed", "color": "#16a34a"})
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	// 3. Viewable list create + update -> both get project.sync.
	lID := id(e.must(ownerKey, "POST", "/boards/"+bVis+"/lists", map[string]any{"name": "Backlog"}))
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	e.must(ownerKey, "PATCH", "/lists/"+lID, map[string]any{"name": "Ready"})
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	// 4. board.member.add & board.member.remove on an existing board in P.
	bGrant := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "GrantedBoard"}))
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	assertNoProjectEvents(t, chM, 250*time.Millisecond)

	bmID := id(e.must(ownerKey, "POST", "/boards/"+bGrant+"/members", map[string]any{"userId": memberID, "role": "editor"}))
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	e.must(ownerKey, "DELETE", "/board-members/"+bmID, nil)
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	// 5. Cross-project board.move INTO P and OUT OF P.
	bMove := id(e.must(ownerKey, "POST", "/projects/"+otherPID+"/boards", map[string]any{"name": "Traveler"}))
	e.must(ownerKey, "POST", "/boards/"+bMove+"/members", map[string]any{"userId": memberID, "role": "editor"})
	drainProjectFrames(chO, 50*time.Millisecond)
	drainProjectFrames(chM, 50*time.Millisecond)

	e.must(ownerKey, "POST", "/boards/"+bMove+"/move", map[string]any{"projectId": pid})
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	e.must(ownerKey, "POST", "/boards/"+bMove+"/move", map[string]any{"projectId": otherPID})
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	// 6. Viewable board.delete -> both owner and member receive project.sync.
	e.must(ownerKey, "DELETE", "/boards/"+bVis2, nil)
	waitProjectSync(t, chO, "boards", 1500*time.Millisecond)
	waitProjectSync(t, chM, "boards", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	// 7. Sub-project creation/move/delete: visible -> scope "all", hidden -> ZERO events.
	subHidden := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "HiddenSub", "parentId": pid}))
	waitProjectSync(t, chO, "all", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	assertNoProjectEvents(t, chM, 250*time.Millisecond)

	e.must(ownerKey, "DELETE", "/projects/"+subHidden, nil)
	waitProjectSync(t, chO, "all", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	assertNoProjectEvents(t, chM, 250*time.Millisecond)

	// Sub-project visible to member (member owns a board in it) moved into and out of P -> scope "all" for both.
	subVis := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "VisibleSub"}))
	subBoard := id(e.must(ownerKey, "POST", "/projects/"+subVis+"/boards", map[string]any{"name": "SubBoard"}))
	e.must(ownerKey, "POST", "/boards/"+subBoard+"/members", map[string]any{"userId": memberID, "role": "editor"})
	drainProjectFrames(chO, 50*time.Millisecond)
	drainProjectFrames(chM, 50*time.Millisecond)

	e.must(ownerKey, "POST", "/projects/"+subVis+"/move", map[string]any{"parentId": pid})
	waitProjectSync(t, chO, "all", 1500*time.Millisecond)
	waitProjectSync(t, chM, "all", 1500*time.Millisecond)
	drainProjectFrames(chO, 80*time.Millisecond)
	drainProjectFrames(chM, 80*time.Millisecond)

	e.must(ownerKey, "POST", "/projects/"+subVis+"/move", map[string]any{"parentId": ""})
	waitProjectSync(t, chO, "all", 1500*time.Millisecond)
	waitProjectSync(t, chM, "all", 1500*time.Millisecond)
}
