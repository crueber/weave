package notify_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

type world struct {
	admin, alice, bob, carol, dave *ops.Env
	proj, board, board2, list      string
	card                           string
}

func x(t *testing.T, e *ops.Env, q string, args ...any) {
	t.Helper()
	if _, err := e.DB.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func seed(t *testing.T) *world {
	t.Helper()
	root := testutil.Env(t, nil)
	w := &world{proj: "p1", board: "b1", board2: "b2", list: "l1", card: "c1"}
	mk := func(id, role string) *ops.Env {
		x(t, root, `INSERT INTO users(id,email,name,role,created_at) VALUES(?,?,?,?,?)`, id, id+"@x.io", strings.ToUpper(id[:1])+id[1:], role, db.Now())
		return testutil.As(root, &ops.Principal{UserID: id, Role: role, Name: strings.ToUpper(id[:1]) + id[1:]})
	}
	w.admin, w.alice, w.bob, w.carol, w.dave = mk("admin", "admin"), mk("alice", "boardUser"), mk("bob", "boardUser"), mk("carol", "boardUser"), mk("dave", "boardUser")
	x(t, root, `INSERT INTO projects(id,name,created_at) VALUES('p1','Apollo',?)`, db.Now())
	// the admin persona manages p1 as a real project manager (the admin role alone gives no content access)
	x(t, root, `INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES('pm-admin','p1','admin',?)`, db.Now())
	x(t, root, `INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b1','p1',1,'Launch board',?),('b2','p1',2,'Secret board',?)`, db.Now(), db.Now())
	x(t, root, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l1','b1','active',1,'Todo',?),('l2','b1','active',2,'Done',?),('l3','b2','active',1,'Hidden',?)`, db.Now(), db.Now(), db.Now())
	for _, u := range []string{"alice", "bob", "carol"} {
		x(t, root, `INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES(?,?,?,?,?)`, db.NewID(), "b1", u, "editor", db.Now())
	}
	x(t, root, `INSERT INTO cards(id,board_id,list_id,position,name,description,list_changed_at,created_at) VALUES('c1','b1','l1',1,'Fuel the rocket','Use liquid oxygen',?,?)`, db.Now(), db.Now())
	x(t, root, `INSERT INTO cards(id,board_id,list_id,position,name,description,list_changed_at,created_at) VALUES('c2','b2','l3',1,'Classified plan','Zebra protocol',?,?)`, db.Now(), db.Now())
	x(t, root, `INSERT INTO card_subscriptions(card_id,user_id) VALUES('c1','bob'),('c1','alice')`)
	return w
}

func rows(t *testing.T, e *ops.Env, q string, args ...any) map[string]string {
	t.Helper()
	r, err := e.DB.Query(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := map[string]string{}
	for r.Next() {
		var k, v string
		_ = r.Scan(&k, &v)
		out[k] = v
	}
	return out
}

func TestCommentNotificationsAndActions(t *testing.T) {
	w := seed(t)
	hub := w.alice.Hub
	ch, cancel := hub.Subscribe(func(room string) bool { return room == "user:bob" || room == "board:b1" })
	defer cancel()

	ops.Emit(w.alice, ops.Event{Type: "commentCreate", BoardID: "b1", CardID: "c1", Name: "comment.created",
		Data: map[string]any{"commentId": "m1", "text": "hi @[Carol](carol) and @[Dave](dave) and @[Alice](alice)"}})
	notify.Wait()

	got := rows(t, w.alice, `SELECT user_id,type FROM notifications`)
	want := map[string]string{"carol": "mentionInComment", "bob": "commentCard"}
	if len(got) != 2 || got["carol"] != want["carol"] || got["bob"] != want["bob"] {
		t.Fatalf("notifications = %v, want %v (dave has no access, alice is the author)", got, want)
	}
	if a := rows(t, w.alice, `SELECT type,board_id FROM actions`); a["commentCreate"] != "b1" {
		t.Fatalf("action not written: %v", a)
	}
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case ev := <-ch:
			seen[ev.Name+"@"+ev.Room] = true
		case <-time.After(time.Second):
			t.Fatalf("missing realtime events, got %v", seen)
		}
	}
	if !seen["comment.created@board:b1"] || !seen["notification@user:bob"] {
		t.Fatalf("realtime = %v", seen)
	}

	list, err := ops.Typed[notify.ListOut](w.bob, "notification.list", notify.ListIn{})
	if err != nil || len(list.Items) != 1 || list.UnreadCount != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}
	n := list.Items[0]
	if !strings.Contains(n.Summary, "Alice left a new comment to Fuel the rocket on Launch board") {
		t.Fatalf("summary = %q", n.Summary)
	}
	cnt, _ := ops.Typed[notify.CountOut](w.bob, "notification.unread_count", notify.NoInput{})
	if cnt.Count != 1 {
		t.Fatal("badge count")
	}
	// someone else's notification is not found
	if _, err := ops.Call(w.carol, "notification.read", &notify.IDIn{ID: n.ID}); err == nil {
		t.Fatal("carol must not read bob's notification")
	}
	if _, err := ops.Call(w.bob, "notification.read", &notify.IDIn{ID: n.ID}); err != nil {
		t.Fatal(err)
	}
	cnt, _ = ops.Typed[notify.CountOut](w.bob, "notification.unread_count", notify.NoInput{})
	if cnt.Count != 0 {
		t.Fatal("read did not clear badge")
	}
	if c, _ := ops.Typed[notify.CountOut](w.carol, "notification.read_all", notify.NoInput{}); c.Count != 1 {
		t.Fatalf("read_all = %+v", c)
	}
}

func TestMoveAndMembershipNotifications(t *testing.T) {
	w := seed(t)
	// the real card.move shape: the card already sits in l2, the event names both list ids
	x(t, w.alice, `UPDATE card_placements SET list_id='l2' WHERE card_id='c1' AND is_home=1`)
	ops.Emit(w.alice, ops.Event{Type: "cardMove", BoardID: "b1", CardID: "c1", Data: map[string]any{"fromListId": "l1", "toListId": "l2"}})
	ops.Emit(w.alice, ops.Event{Type: "cardMembershipCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"userId": "carol"}})
	notify.Wait()
	got := rows(t, w.alice, `SELECT user_id||':'||type,'x' FROM notifications`)
	for _, k := range []string{"bob:moveCard", "carol:addMemberToCard"} {
		if got[k] == "" {
			t.Errorf("missing %s in %v", k, got)
		}
	}
	if len(got) != 2 {
		t.Errorf("alice acted; expected 2 notifications, got %v", got)
	}
	n := notify.NotificationOut{Type: "moveCard", CreatorName: "A*", CardName: "C", BoardName: "B", CardID: "c1",
		Data: map[string]any{"fromList": map[string]any{"name": "X"}, "toList": map[string]any{"type": "archive"}}}
	if _, b := notify.Message(n, "markdown"); !strings.Contains(b, `A\*`) || !strings.Contains(b, "**Archive**") {
		t.Errorf("markdown = %q", b)
	}
	if _, b := notify.Message(n, "html"); !strings.Contains(b, "<a href=") || !strings.Contains(b, "<b>X</b>") {
		t.Errorf("html = %q", b)
	}
}

func TestWebhookDeliveryFlow(t *testing.T) {
	w := seed(t)
	var mu sync.Mutex
	type hit struct {
		path, sig, auth, event, body string
	}
	var hits []hit
	failFirst := true
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		hits = append(hits, hit{r.URL.Path, r.Header.Get("X-Weave-Signature"), r.Header.Get("Authorization"), r.Header.Get("X-Weave-Event"), string(b)})
		if failFirst && r.URL.Path == "/flaky" {
			failFirst = false
			rw.WriteHeader(500)
			return
		}
		rw.WriteHeader(204)
	}))
	defer srv.Close()
	old := notify.RetryBackoff
	notify.RetryBackoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	defer func() { notify.RetryBackoff = old }()
	mk := func(in notify.WebhookCreateIn) notify.WebhookOut {
		t.Helper()
		o, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", in)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	signed := mk(notify.WebhookCreateIn{Name: "signed", URL: srv.URL + "/a", AccessToken: "tok", Secret: "s3cret", Events: &notify.StringList{"cardCreate", "cardUpdate"}, ExcludedEvents: &notify.StringList{"cardUpdate"}})
	mk(notify.WebhookCreateIn{Name: "other-board", URL: srv.URL + "/other", BoardID: "b2"})
	mk(notify.WebhookCreateIn{Name: "flaky", URL: srv.URL + "/flaky", Events: &notify.StringList{"commentCreate"}})
	mk(notify.WebhookCreateIn{Name: "proj", URL: srv.URL + "/proj", ProjectID: "p1", Events: &notify.StringList{"cardCreate"}})
	notify.Wait()
	mu.Lock()
	hits = nil // ignore webhookCreate events fired while setting up
	mu.Unlock()

	ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"item": map[string]any{"id": "c1", "name": "Fuel the rocket"}, "prevData": map[string]any{"x": 1}}})
	ops.Emit(w.alice, ops.Event{Type: "cardUpdate", BoardID: "b1", CardID: "c1", Data: map[string]any{"item": map[string]any{"id": "c1"}}})
	ops.Emit(w.alice, ops.Event{Type: "commentCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"commentId": "m1", "text": "hello"}})
	notify.Wait()

	mu.Lock()
	defer mu.Unlock()
	byPath := map[string][]hit{}
	for _, h := range hits {
		byPath[h.path] = append(byPath[h.path], h)
	}
	if len(byPath["/a"]) != 1 {
		t.Fatalf("signed hook should get only cardCreate (cardUpdate excluded): %v", byPath["/a"])
	}
	h := byPath["/a"][0]
	if h.event != "cardCreate" || h.auth != "Bearer tok" || h.sig != notify.Sign("s3cret", h.body) || !strings.HasPrefix(h.sig, "sha256=") {
		t.Fatalf("bad headers: %+v", h)
	}
	var p map[string]any
	_ = json.Unmarshal([]byte(h.body), &p)
	if p["event"] != "cardCreate" || p["prevData"] == nil || p["user"].(map[string]any)["id"] != "alice" {
		t.Fatalf("payload = %s", h.body)
	}
	if strings.Contains(h.body, "actionId") {
		t.Fatal("actionId leaked into payload")
	}
	if len(byPath["/other"]) != 0 {
		t.Fatal("board-scoped webhook fired for another board")
	}
	if len(byPath["/proj"]) != 1 {
		t.Fatalf("project-scoped hook: %v", byPath["/proj"])
	}
	if len(byPath["/flaky"]) != 2 {
		t.Fatalf("flaky hook should be retried once: %v", byPath["/flaky"])
	}
	// delivery log
	flaky := rows(t, w.admin, `SELECT w.name, d.attempts||'/'||COALESCE(d.delivered_at IS NOT NULL,0) FROM webhook_deliveries d JOIN webhooks w ON w.id=d.webhook_id WHERE w.name='flaky'`)
	if flaky["flaky"] != "2/1" {
		t.Fatalf("flaky delivery row = %v", flaky)
	}
	dl, err := ops.Typed[notify.DeliveriesOut](w.admin, "webhook.deliveries", notify.DeliveriesIn{ID: signed.ID})
	if err != nil || len(dl.Items) == 0 || dl.Items[0].State != "delivered" {
		t.Fatalf("deliveries = %+v %v", dl, err)
	}
	mu.Unlock()
	// ping + redelivery ops
	ping, err := ops.Typed[notify.DeliveryOut](w.admin, "webhook.test", notify.IDIn{ID: signed.ID})
	mu.Lock()
	if err != nil || ping.State != "delivered" || ping.Event != "ping" {
		t.Fatalf("ping = %+v %v", ping, err)
	}
	mu.Unlock()
	if _, err := ops.Call(w.admin, "webhook.retry", &notify.IDIn{ID: ping.ID}); err != nil {
		t.Fatal(err)
	}
	notify.Wait()
	mu.Lock()
	// delete cascades the log
	if _, err := ops.Call(w.admin, "webhook.delete", &notify.IDIn{ID: signed.ID}); err != nil {
		t.Fatal(err)
	}
	if n := rows(t, w.admin, `SELECT webhook_id,'x' FROM webhook_deliveries WHERE webhook_id=?`, signed.ID); len(n) != 0 {
		t.Fatal("delivery log not cascaded")
	}
}

func TestNotificationServices(t *testing.T) {
	t.Setenv("WEAVE_NOTIFY_ALLOW_HOSTS", "127.0.0.1") // the receiving test server is on loopback
	w := seed(t)
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
	}))
	defer srv.Close()
	url := "generic://" + strings.TrimPrefix(srv.URL, "http://") + "/hook?disabletls=yes"

	if _, err := ops.Call(w.bob, "notification_service.create", &notify.ServiceCreateIn{URL: "not a url"}); err == nil {
		t.Fatal("invalid URL accepted")
	}
	if _, err := ops.Call(w.bob, "notification_service.create", &notify.ServiceCreateIn{URL: url, Format: "rtf"}); err == nil {
		t.Fatal("invalid format accepted")
	}
	svc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{URL: url, Format: "markdown"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(w.carol, "notification_service.update", &notify.ServiceUpdateIn{ID: svc.ID}); err == nil {
		t.Fatal("other user could update a service")
	}
	if _, err := ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: svc.ID}); err != nil {
		t.Fatal("test send:", err)
	}
	// board service needs manage rights
	if _, err := ops.Call(w.alice, "notification_service.create", &notify.ServiceCreateIn{URL: url, BoardID: "b1"}); err == nil {
		t.Fatal("board editor must not add board services")
	}
	if _, err := ops.Call(w.admin, "notification_service.create", &notify.ServiceCreateIn{URL: url, BoardID: "b1"}); err != nil {
		t.Fatal(err)
	}
	ops.Emit(w.alice, ops.Event{Type: "commentCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"commentId": "m1", "text": "ship it"}})
	notify.Wait()
	mu.Lock()
	defer mu.Unlock()
	// test send + bob's own service (comment notification) + board service
	if len(bodies) != 3 {
		t.Fatalf("expected 3 service deliveries, got %d: %v", len(bodies), bodies)
	}
	joined := strings.Join(bodies, "\n")
	if !strings.Contains(joined, "ship it") || !strings.Contains(joined, "Fuel the rocket") {
		t.Fatalf("bodies = %s", joined)
	}
	l, _ := ops.Typed[notify.ServiceListOut](w.bob, "notification_service.list", notify.ServiceListIn{})
	if len(l.Items) != 1 {
		t.Fatal("list should only show my services")
	}
	if _, err := ops.Call(w.bob, "notification_service.delete", &notify.IDIn{ID: svc.ID}); err != nil {
		t.Fatal(err)
	}
}

func TestBoardNotificationServiceURLMasking(t *testing.T) {
	stubDNS(t, map[string][]string{"host": {"93.184.216.34"}, "gotify.example.com": {"93.184.216.34"}})
	w := seed(t)
	// Make alice a board owner so a second board manager (non-creator) can list/update board services too.
	x(t, w.admin, `UPDATE board_memberships SET role='owner' WHERE board_id='b1' AND user_id='alice'`)

	cases := []struct {
		raw      string
		want     string
		hasCreds bool
		leaks    []string
	}{
		{
			raw:      "discord://secret@123456789",
			want:     "discord://***@123456789",
			hasCreds: true,
			leaks:    []string{"secret"},
		},
		{
			raw:      "generic://u:p@host/?token=xyz&disabletls=yes",
			want:     "generic://***@host/?token=***&disabletls=yes",
			hasCreds: true,
			leaks:    []string{"u:p", "xyz"},
		},
		{
			raw:      "telegram://123456:BOTSECRET@telegram?chats=@room",
			want:     "telegram://***@telegram?chats=@room",
			hasCreds: true,
			leaks:    []string{"123456", "BOTSECRET"},
		},
		{
			raw:      "gotify://gotify.example.com/myAppToken?disabletls=yes",
			want:     "gotify://gotify.example.com/***?disabletls=yes",
			hasCreds: true,
			leaks:    []string{"myAppToken"},
		},
		{
			raw:      "slack://AAAAAAAAA/BBBBBBBBB/cccccccccccccccccccccccc",
			want:     "slack://***/***/***",
			hasCreds: true,
			leaks:    []string{"AAAAAAAAA", "BBBBBBBBB", "cccccccccccccccccccccccc"},
		},
		{
			raw:      "generic://host/plain?disabletls=yes",
			want:     "generic://host/plain?disabletls=yes",
			hasCreds: false,
		},
	}

	var ids []string
	for i, tc := range cases {
		svc, err := ops.Typed[notify.ServiceOut](w.admin, "notification_service.create", notify.ServiceCreateIn{
			URL: tc.raw, BoardID: "b1", Format: "text",
		})
		if err != nil {
			t.Fatalf("create board service %q: %v", tc.raw, err)
		}
		if svc.URL != tc.raw || svc.CreatedBy != "admin" || svc.HasCredentials != tc.hasCreds || svc.URLMasked {
			t.Fatalf("create[%d] = %+v, want raw URL, createdBy=admin, hasCredentials=%v, urlMasked=false", i, svc, tc.hasCreds)
		}
		ids = append(ids, svc.ID)
	}

	// Personal service for bob stays unmasked when bob lists his own services.
	personalURL := "discord://myownsecret@987654321"
	if _, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
		URL: personalURL, Format: "text",
	}); err != nil {
		t.Fatal(err)
	}
	bobPersonal, err := ops.Typed[notify.ServiceListOut](w.bob, "notification_service.list", notify.ServiceListIn{})
	if err != nil || len(bobPersonal.Items) != 1 || bobPersonal.Items[0].URL != personalURL || !bobPersonal.Items[0].HasCredentials || bobPersonal.Items[0].URLMasked {
		t.Fatalf("personal service list = %+v %v, want unmasked %q with hasCredentials=true", bobPersonal, err, personalURL)
	}

	// Creator (admin) sees real URLs + HasCredentials + URLMasked=false.
	creatorList, err := ops.Typed[notify.ServiceListOut](w.admin, "notification_service.list", notify.ServiceListIn{BoardID: "b1"})
	if err != nil || len(creatorList.Items) != len(cases) {
		t.Fatalf("creator board service list = %+v %v", creatorList, err)
	}
	for i, tc := range cases {
		it := creatorList.Items[i]
		if it.URL != tc.raw || it.HasCredentials != tc.hasCreds || it.URLMasked || it.CreatedBy != "admin" {
			t.Errorf("creator board service[%d] = %+v, want raw=%q hasCredentials=%v urlMasked=false createdBy=admin", i, it, tc.raw, tc.hasCreds)
		}
	}

	// Second board manager (alice, non-creator) sees masked URLs + HasCredentials + URLMasked=true for credential-bearing URLs.
	aliceList, err := ops.Typed[notify.ServiceListOut](w.alice, "notification_service.list", notify.ServiceListIn{BoardID: "b1"})
	if err != nil || len(aliceList.Items) != len(cases) {
		t.Fatalf("alice board service list = %+v %v", aliceList, err)
	}
	for i, tc := range cases {
		it := aliceList.Items[i]
		if it.URL != tc.want || it.HasCredentials != tc.hasCreds || it.URLMasked != tc.hasCreds {
			t.Errorf("alice board service[%d] = %+v, want masked=%q hasCredentials=%v urlMasked=%v", i, it, tc.want, tc.hasCreds, tc.hasCreds)
		}
		for _, leak := range tc.leaks {
			if strings.Contains(it.URL, leak) {
				t.Errorf("alice board service[%d] URL leaked %q: %q", i, leak, it.URL)
			}
		}
	}

	checkStored := func(id, wantURL, wantOwner, wantFmt string) {
		t.Helper()
		var storedURL, storedOwner, storedFmt string
		if err := w.admin.DB.QueryRow(`SELECT url, COALESCE(created_by,''), format FROM notification_services WHERE id=?`, id).Scan(&storedURL, &storedOwner, &storedFmt); err != nil {
			t.Fatal(err)
		}
		if storedURL != wantURL || storedOwner != wantOwner || storedFmt != wantFmt {
			t.Fatalf("stored(%s) = (url=%q, created_by=%q, format=%q), want (%q, %q, %q)", id, storedURL, storedOwner, storedFmt, wantURL, wantOwner, wantFmt)
		}
	}

	// Submitting a masked URL (either exact or edited host/path keeping '***') is rejected with validation error
	// and leaves the stored credential completely untouched.
	for _, attempt := range []struct {
		who *ops.Env
		id  string
		url string
		raw string
	}{
		{w.alice, ids[0], cases[0].want, cases[0].raw},
		{w.alice, ids[0], "discord://***@999999999", cases[0].raw},
		{w.alice, ids[1], "generic://***@host/other?token=***&disabletls=yes", cases[1].raw},
		{w.admin, ids[0], cases[0].want, cases[0].raw},
	} {
		u := attempt.url
		_, err := ops.Call(attempt.who, "notification_service.update", &notify.ServiceUpdateIn{ID: attempt.id, URL: &u})
		oe, ok := err.(*ops.Error)
		if !ok || oe.Code != "validation" {
			t.Fatalf("update with masked URL %q by %s: err=%v, want validation error", attempt.url, attempt.who.User.UserID, err)
		}
		checkStored(attempt.id, attempt.raw, "admin", "text")
	}

	// Updating format with URL: nil or URL: "" or whitespace succeeds and leaves the stored credential unchanged.
	fmtMD := "markdown"
	updNil, err := ops.Typed[notify.ServiceOut](w.alice, "notification_service.update", notify.ServiceUpdateIn{
		ID: ids[0], Format: &fmtMD,
	})
	if err != nil {
		t.Fatalf("update format with nil URL: %v", err)
	}
	if updNil.URL != cases[0].want || !updNil.HasCredentials || !updNil.URLMasked || updNil.Format != "markdown" {
		t.Fatalf("update with nil URL = %+v", updNil)
	}
	checkStored(ids[0], cases[0].raw, "admin", "markdown")

	emptyURL := "   "
	fmtHTML := "html"
	updEmpty, err := ops.Typed[notify.ServiceOut](w.alice, "notification_service.update", notify.ServiceUpdateIn{
		ID: ids[0], URL: &emptyURL, Format: &fmtHTML,
	})
	if err != nil {
		t.Fatalf("update format with blank URL: %v", err)
	}
	if updEmpty.URL != cases[0].want || !updEmpty.HasCredentials || !updEmpty.URLMasked || updEmpty.Format != "html" {
		t.Fatalf("update with blank URL = %+v", updEmpty)
	}
	checkStored(ids[0], cases[0].raw, "admin", "html")

	// Supplying a new full URL (without '***') updates the URL and transfers created_by to the manager who supplied it.
	newDiscord := "discord://newsecret@555555555"
	updNew, err := ops.Typed[notify.ServiceOut](w.alice, "notification_service.update", notify.ServiceUpdateIn{
		ID: ids[0], URL: &newDiscord,
	})
	if err != nil {
		t.Fatalf("update with new full URL: %v", err)
	}
	if updNew.URL != newDiscord || !updNew.HasCredentials || updNew.URLMasked || updNew.CreatedBy != "alice" {
		t.Fatalf("update with new full URL = %+v", updNew)
	}
	checkStored(ids[0], newDiscord, "alice", "html")

	// Admin (now non-creator of ids[0]) now sees alice's new URL masked.
	adminAfter, err := ops.Typed[notify.ServiceListOut](w.admin, "notification_service.list", notify.ServiceListIn{BoardID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	if adminAfter.Items[0].URL != "discord://***@555555555" || !adminAfter.Items[0].URLMasked || !adminAfter.Items[0].HasCredentials {
		t.Fatalf("admin should now see alice's updated URL masked: %+v", adminAfter.Items[0])
	}

	// UI check: creator sees real URL in required input; second manager sees display-only masked URL + empty optional input.
	serveAs := func(env *ops.Env) *http.ServeMux {
		mux := http.NewServeMux()
		web.Mount(mux, func(r *http.Request) *ops.Env { c := *env; c.Ctx = r.Context(); c.Req = r; return &c })
		return mux
	}
	recAdmin := httptest.NewRecorder()
	serveAs(w.admin).ServeHTTP(recAdmin, httptest.NewRequest("GET", "/ui/boards/b1/notification-services", nil))
	if recAdmin.Code != 200 || !strings.Contains(recAdmin.Body.String(), `value="`+cases[2].raw+`" required`) {
		t.Fatalf("creator UI should render editable real URL: code=%d body=%s", recAdmin.Code, recAdmin.Body.String())
	}
	recAlice := httptest.NewRecorder()
	serveAs(w.alice).ServeHTTP(recAlice, httptest.NewRequest("GET", "/ui/boards/b1/notification-services", nil))
	aliceHTML := recAlice.Body.String()
	if recAlice.Code != 200 || !strings.Contains(aliceHTML, `<code>`+cases[2].want+`</code>`) ||
		!strings.Contains(aliceHTML, `placeholder="Enter full URL to replace (leave blank to keep current)"`) ||
		strings.Contains(aliceHTML, "BOTSECRET") {
		t.Fatalf("non-creator UI mismatch: code=%d body=%s", recAlice.Code, aliceHTML)
	}
	// Non-creator submits the UI form with blank url and changed format: preserves stored credential.
	form := url.Values{"boardId": {"b1"}, "url": {""}, "format": {"markdown"}}
	postReq := httptest.NewRequest("POST", "/ui/notification-services/"+ids[2], strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("HX-Request", "true")
	recPost := httptest.NewRecorder()
	serveAs(w.alice).ServeHTTP(recPost, postReq)
	if recPost.Code != 200 {
		t.Fatalf("UI format update with empty URL failed: code=%d body=%s", recPost.Code, recPost.Body.String())
	}
	checkStored(ids[2], cases[2].raw, "admin", "markdown")

	// Non-creator submitting a masked URL through the UI form is rejected (422) and leaves DB untouched.
	badForm := url.Values{"boardId": {"b1"}, "url": {"telegram://***@telegram?chats=@evil"}, "format": {"html"}}
	badReq := httptest.NewRequest("POST", "/ui/notification-services/"+ids[2], strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.Header.Set("HX-Request", "true")
	recBad := httptest.NewRecorder()
	serveAs(w.alice).ServeHTTP(recBad, badReq)
	if recBad.Code != 422 {
		t.Fatalf("UI masked URL edit should fail with 422, got %d: %s", recBad.Code, recBad.Body.String())
	}
	checkStored(ids[2], cases[2].raw, "admin", "markdown")

	// Re-saving an unchanged URL must NOT transfer created_by to another board manager.
	sameURL := cases[1].raw
	if _, err := ops.Typed[notify.ServiceOut](w.alice, "notification_service.update", notify.ServiceUpdateIn{
		ID: ids[1], URL: &sameURL,
	}); err != nil {
		t.Fatalf("unchanged URL save failed: %v", err)
	}
	checkStored(ids[1], cases[1].raw, "admin", "text")

	// Legacy board service (created_by = NULL, pre-0611): masked for everyone, UI offers explicit Replace URL path,
	// blank save preserves credentials, and replacing the URL assigns created_by.
	if _, err := w.admin.DB.Exec(`UPDATE notification_services SET created_by=NULL WHERE id=?`, ids[1]); err != nil {
		t.Fatal(err)
	}
	legList, err := ops.Typed[notify.ServiceListOut](w.admin, "notification_service.list", notify.ServiceListIn{BoardID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	var legSvc notify.ServiceOut
	for _, it := range legList.Items {
		if it.ID == ids[1] {
			legSvc = it
		}
	}
	if !legSvc.URLMasked || legSvc.CreatedBy != "" || legSvc.URL != cases[1].want {
		t.Fatalf("legacy board service should be masked for everyone: %+v", legSvc)
	}
	recLeg := httptest.NewRecorder()
	serveAs(w.admin).ServeHTTP(recLeg, httptest.NewRequest("GET", "/ui/boards/b1/notification-services", nil))
	if !strings.Contains(recLeg.Body.String(), "Legacy service") || !strings.Contains(recLeg.Body.String(), "Replace URL") {
		t.Fatalf("legacy service UI missing replace-URL guidance: %s", recLeg.Body.String())
	}
	repURL := "gotify://gotify.example.com/NEWTOK999"
	repOut, err := ops.Typed[notify.ServiceOut](w.admin, "notification_service.update", notify.ServiceUpdateIn{
		ID: ids[1], URL: &repURL,
	})
	if err != nil {
		t.Fatalf("replacing legacy service URL failed: %v", err)
	}
	if repOut.URL != repURL || repOut.URLMasked || repOut.CreatedBy != "admin" {
		t.Fatalf("replaced legacy service = %+v", repOut)
	}
	checkStored(ids[1], repURL, "admin", "text")

	// Deleting a board service returns masked URL to non-creator and real URL to creator.
	delNonCreator, err := ops.Typed[notify.ServiceOut](w.admin, "notification_service.delete", notify.IDIn{ID: ids[0]})
	if err != nil {
		t.Fatal(err)
	}
	if delNonCreator.URL != "discord://***@555555555" || !delNonCreator.URLMasked {
		t.Fatalf("delete by non-creator returned = %+v", delNonCreator)
	}
	delCreator, err := ops.Typed[notify.ServiceOut](w.admin, "notification_service.delete", notify.IDIn{ID: ids[1]})
	if err != nil {
		t.Fatal(err)
	}
	if delCreator.URL != repURL || delCreator.URLMasked {
		t.Fatalf("delete by creator returned = %+v", delCreator)
	}
}

func TestWebhookUpdateRejectsModifiedMaskedURL(t *testing.T) {
	stubDNS(t, map[string][]string{"host": {"93.184.216.34"}})
	w := seed(t)
	x(t, w.admin, `UPDATE board_memberships SET role='owner' WHERE board_id='b1' AND user_id='alice'`)

	rawURL := "https://u:p@host/hook?token=tok1"
	exactMasked := "https://***@host/hook?token=***"
	wh, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{
		Name: "h", URL: rawURL, BoardID: "b1",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Both exact masked URL and modified masked URL containing '***' are rejected with validation error (unified rule).
	for _, bad := range []string{exactMasked, "https://***@host/other?token=***"} {
		for _, env := range []*ops.Env{w.alice, w.admin} {
			_, err = ops.Call(env, "webhook.update", &notify.WebhookUpdateIn{ID: wh.ID, URL: &bad})
			if oe, ok := err.(*ops.Error); !ok || oe.Code != "validation" {
				t.Fatalf("webhook.update(%q) as %s: err=%v, want validation error", bad, env.User.UserID, err)
			}
		}
	}
	// Re-saving unchanged full URL does NOT transfer created_by.
	if _, err := ops.Typed[notify.WebhookOut](w.alice, "webhook.update", notify.WebhookUpdateIn{
		ID: wh.ID, URL: &rawURL,
	}); err != nil {
		t.Fatalf("webhook.update unchanged URL: %v", err)
	}
	var storedCreator string
	_ = w.admin.DB.QueryRow(`SELECT COALESCE(created_by,'') FROM webhooks WHERE id=?`, wh.ID).Scan(&storedCreator)
	if storedCreator != "admin" {
		t.Fatalf("unchanged URL save transferred webhook created_by to %q", storedCreator)
	}
	// Empty URL keeps existing URL unchanged.
	empty := ""
	renamed := "h2"
	if _, err := ops.Typed[notify.WebhookOut](w.alice, "webhook.update", notify.WebhookUpdateIn{
		ID: wh.ID, Name: &renamed, URL: &empty,
	}); err != nil {
		t.Fatalf("webhook.update with empty URL: %v", err)
	}
	var stored string
	if err := w.admin.DB.QueryRow(`SELECT url FROM webhooks WHERE id=?`, wh.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != rawURL {
		t.Fatalf("stored webhook URL = %q, want %q", stored, rawURL)
	}
}

func TestConfigAndMail(t *testing.T) {
	w := seed(t)
	s := func(v string) *string { return &v }
	if _, err := ops.Call(w.alice, "config.get", &notify.NoInput{}); err == nil {
		t.Fatal("config.get must be admin only")
	}
	_, err := ops.Call(w.admin, "config.update", &notify.Settings{AppName: s("Acme Tasks"), SMTPHost: s("smtp.invalid"), SMTPPassword: s("hunter2"), OIDCIssuer: s("https://id.example"), OIDCClientSecret: s("shh")})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := ops.Typed[notify.SettingsView](w.admin, "config.get", notify.NoInput{})
	if v.Values["branding.appName"] != "Acme Tasks" || v.Values["smtp.password"] != "" || v.Values["oidc.clientSecret"] != "" || len(v.SecretsSet) != 2 {
		t.Fatalf("view = %+v", v)
	}
	if notify.Config(w.admin, "smtp.password") != "hunter2" {
		t.Fatal("secret must be stored")
	}
	// blank secret keeps the stored one
	_, _ = ops.Call(w.admin, "config.update", &notify.Settings{SMTPPassword: s("")})
	if notify.Config(w.admin, "smtp.password") != "hunter2" {
		t.Fatal("blank secret erased the stored one")
	}
	if _, err := ops.Call(w.admin, "config.update", &notify.Settings{SMTPSecure: s("ssl3")}); err == nil {
		t.Fatal("bad smtp.secure accepted")
	}
	for _, badPort := range []string{"0", "65536", "99999", "-1", "abc"} {
		if _, err := ops.Call(w.admin, "config.update", &notify.Settings{SMTPPort: s(badPort)}); err == nil {
			t.Fatalf("bad smtp.port %q accepted", badPort)
		}
	}
	pub, _ := ops.Typed[notify.PublicConfig](testutil.As(w.admin, nil), "config.public", notify.NoInput{})
	if pub.AppName != "Acme Tasks" {
		t.Fatalf("public = %+v", pub)
	}
	t.Setenv("WEAVE_BRANDING_APPNAME", "FromEnv")
	if notify.Config(w.admin, "branding.appName") != "FromEnv" {
		t.Fatal("env override ignored")
	}
	v, _ = ops.Typed[notify.SettingsView](w.admin, "config.get", notify.NoInput{})
	if len(v.EnvLocked) != 1 || v.EnvLocked[0] != "branding.appName" {
		t.Fatalf("envLocked = %v", v.EnvLocked)
	}
	if all := notify.ConfigAll(w.admin, "oidc."); all["oidc.issuer"] != "https://id.example" {
		t.Fatalf("ConfigAll = %v", all)
	}

	// logo
	png := []byte("\x89PNG\r\n\x1a\n0000000000")
	if _, err := ops.Call(w.admin, "config.logo.upload", &notify.LogoIn{Logo: &ops.File{Name: "l.png", ContentType: "application/octet-stream", Data: png}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(w.admin, "config.logo.upload", &notify.LogoIn{Logo: &ops.File{Name: "l.exe", Data: []byte("MZ....")}}); err == nil {
		t.Fatal("non-image accepted as logo")
	}
	st, err := ops.Typed[*ops.Stream](testutil.As(w.admin, nil), "config.logo.get", notify.NoInput{})
	if err != nil || st.ContentType != "image/png" || string(st.Data) != string(png) {
		t.Fatalf("logo = %+v %v", st, err)
	}

	// mail: unconfigured then stubbed then real go-mail against a fake SMTP server
	root := testutil.Env(t, nil)
	if err := notify.SendMail(root, []string{"a@b.c"}, "s", "t", ""); err == nil {
		t.Fatal("SendMail without config must fail")
	}
	got := fakeSMTP(t)
	_, err = ops.Call(w.admin, "config.update", &notify.Settings{SMTPHost: s("127.0.0.1"), SMTPPort: s(got.port), SMTPSecure: s("none"), SMTPFrom: s("Weave <w@example.com>")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(w.admin, "smtp.test", &notify.SMTPTestIn{To: "admin@x.io"}); err != nil {
		t.Fatal("smtp.test:", err)
	}
	if m := got.wait(); !strings.Contains(m, "RCPT TO:<admin@x.io>") || !strings.Contains(m, "Subject: Weave SMTP test") {
		t.Fatalf("smtp transcript = %q", m)
	}
}

type smtpCapture struct {
	port string
	ch   chan string
}

func (s *smtpCapture) wait() string {
	select {
	case m := <-s.ch:
		return m
	case <-time.After(3 * time.Second):
		return ""
	}
}

func fakeSMTP(t *testing.T) *smtpCapture {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	c := &smtpCapture{port: port, ch: make(chan string, 4)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				var tr strings.Builder
				write := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
				write("220 fake ESMTP")
				data := false
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if data {
						tr.WriteString(line)
						if line == ".\r\n" {
							data = false
							write("250 queued")
						}
						continue
					}
					tr.WriteString(line)
					up := strings.ToUpper(line)
					switch {
					case strings.HasPrefix(up, "EHLO"), strings.HasPrefix(up, "HELO"):
						write("250 fake")
					case strings.HasPrefix(up, "DATA"):
						data = true
						write("354 go")
					case strings.HasPrefix(up, "QUIT"):
						write("221 bye")
						c.ch <- tr.String()
						return
					default:
						write("250 ok")
					}
				}
			}()
		}
	}()
	return c
}

func TestSearchRespectsAccess(t *testing.T) {
	w := seed(t)
	x(t, w.admin, `INSERT INTO comments(id,card_id,user_id,text,created_at) VALUES('m1','c1','alice','The oxygen tank leaks',?)`, db.Now())
	res, err := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: "oxyg"})
	if err != nil || len(res.Items) != 2 {
		t.Fatalf("carol oxygen = %+v %v", res, err)
	}
	for _, h := range res.Items {
		if h.CardID != "c1" || h.BoardName != "Launch board" || h.ProjectName != "Apollo" {
			t.Fatalf("hit = %+v", h)
		}
	}
	if !strings.Contains(res.Items[0].SnippetHTML, "<mark>") && !strings.Contains(res.Items[1].SnippetHTML, "<mark>") {
		t.Fatal("no highlighted snippet")
	}
	// zebra is only on the secret board: dave and carol must not see it, admin (a manager of the project) must
	for _, e := range []*ops.Env{w.carol, w.dave} {
		r, _ := ops.Typed[notify.SearchOut](e, "search.query", notify.SearchIn{Q: "zebra"})
		if len(r.Items) != 0 {
			t.Fatalf("%s sees hidden card: %+v", e.User.UserID, r.Items)
		}
		r, _ = ops.Typed[notify.SearchOut](e, "search.query", notify.SearchIn{Q: "secret"})
		if len(r.Items) != 0 {
			t.Fatalf("%s sees hidden board", e.User.UserID)
		}
	}
	if r, _ := ops.Typed[notify.SearchOut](w.admin, "search.query", notify.SearchIn{Q: "zebra"}); len(r.Items) != 1 {
		t.Fatal("the project manager (admin persona) should see the secret card")
	}
	// project search + hostile input does not blow up
	if r, _ := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: "apollo"}); len(r.Items) != 1 || r.Items[0].Kind != "project" {
		t.Fatalf("project search = %+v", r.Items)
	}
	for _, q := range []string{`"`, `a:b -c`, `foo*"bar`, `AND OR NOT`, `(((`} {
		if _, err := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: q}); err != nil {
			if e, ok := err.(*ops.Error); !ok || e.Code != "validation" {
				t.Fatalf("query %q: %v", q, err)
			}
		}
	}
	// triggers follow edits and deletes
	x(t, w.admin, `UPDATE cards SET name='Renamed capsule' WHERE id='c1'`)
	if r, _ := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: "capsule", Kind: "card"}); len(r.Items) != 1 {
		t.Fatal("update not indexed")
	}
	if r, _ := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: "rocket", Kind: "card"}); len(r.Items) != 0 {
		t.Fatal("old name still indexed")
	}
	x(t, w.admin, `DELETE FROM comments WHERE id='m1'`)
	if r, _ := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: "leaks"}); len(r.Items) != 0 {
		t.Fatal("deleted comment still indexed")
	}
	// reindex rebuilds from scratch and is admin only
	if _, err := ops.Call(w.carol, "search.reindex", &notify.NoInput{}); err == nil {
		t.Fatal("reindex must be admin only")
	}
	x(t, w.admin, `DELETE FROM search_idx`)
	o, err := ops.Typed[notify.ReindexOut](w.admin, "search.reindex", notify.NoInput{})
	if err != nil || o.Indexed < 5 {
		t.Fatalf("reindex = %+v %v", o, err)
	}
	if r, _ := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: "capsule"}); len(r.Items) != 1 {
		t.Fatal("reindex lost cards")
	}
	if err := notify.IndexCard(w.admin, "c1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := ops.Typed[notify.SearchOut](w.carol, "search.query", notify.SearchIn{Q: "capsule", Kind: "card"}); len(r.Items) != 1 {
		t.Fatalf("IndexCard duplicated or lost the card: %+v", r.Items)
	}
}

func TestDashboard(t *testing.T) {
	w := seed(t)
	soon := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)
	late := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	x(t, w.admin, `UPDATE cards SET due_date=? WHERE id='c1'`, soon)
	x(t, w.admin, `INSERT INTO cards(id,board_id,list_id,position,name,due_date,list_changed_at,created_at) VALUES('c3','b1','l1',2,'Late card',?,?,?)`, late, db.Now(), db.Now())
	x(t, w.admin, `INSERT INTO card_memberships(card_id,user_id) VALUES('c1','carol'),('c3','carol'),('c2','carol')`)
	ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1"})
	ops.Emit(w.admin, ops.Event{Type: "cardCreate", BoardID: "b2", CardID: "c2"})

	d, err := ops.Typed[notify.DashboardOut](w.carol, "dashboard.get", notify.NoInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.MyCards) != 2 { // c2 is on a board carol cannot see
		t.Fatalf("myCards = %+v", d.MyCards)
	}
	if len(d.DueSoon) != 1 || d.DueSoon[0].ID != "c1" || len(d.Overdue) != 1 || d.Overdue[0].ID != "c3" {
		t.Fatalf("due = %+v overdue = %+v", d.DueSoon, d.Overdue)
	}
	if len(d.Activity) != 1 || !strings.Contains(d.Activity[0].Summary, "Alice created Fuel the rocket") {
		t.Fatalf("activity = %+v", d.Activity)
	}
	d, err = ops.Typed[notify.DashboardOut](w.carol, "dashboard.update", notify.DashboardUpdateIn{Panels: "overdue,myCards", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if d.Panels[0].ID != "overdue" || !d.Panels[1].Enabled || d.Panels[2].Enabled || len(d.MyCards) != 1 || len(d.DueSoon) != 0 {
		t.Fatalf("customised dashboard = %+v", d)
	}
	if _, err := ops.Call(w.carol, "dashboard.update", &notify.DashboardUpdateIn{Panels: "bogus"}); err == nil {
		t.Fatal("unknown panel accepted")
	}
	var saved string
	_ = w.carol.DB.QueryRow(`SELECT dashboard FROM users WHERE id='carol'`).Scan(&saved)
	if !strings.Contains(saved, "overdue") {
		t.Fatalf("not persisted in users.dashboard: %s", saved)
	}
}

func TestExport(t *testing.T) {
	w := seed(t)
	x(t, w.admin, `INSERT INTO comments(id,card_id,user_id,text,created_at) VALUES('m1','c1','alice','<script>alert(1)</script> nice',?)`, db.Now())
	x(t, w.admin, `INSERT INTO task_lists(id,card_id,position,name,created_at) VALUES('tl1','c1',1,'Checklist',?)`, db.Now())
	x(t, w.admin, `INSERT INTO tasks(id,task_list_id,position,name,is_completed,created_at) VALUES('t1','tl1',1,'Buy fuel',1,?),('t2','tl1',2,'Light fuse',0,?)`, db.Now(), db.Now())
	x(t, w.admin, `INSERT INTO card_memberships(card_id,user_id) VALUES('c1','bob')`)

	st, err := ops.Typed[*ops.Stream](w.carol, "export.board", notify.ExportBoardIn{ID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	h := string(st.Data)
	for _, want := range []string{"Launch board", "Apollo", "Fuel the rocket", "Use liquid oxygen", "Buy fuel", "Light fuse", "Bob", "&lt;script&gt;"} {
		if !strings.Contains(h, want) {
			t.Errorf("export missing %q", want)
		}
	}
	if strings.Contains(h, "<script>") || strings.Contains(h, "Classified") || st.ContentType != "text/html; charset=utf-8" || !strings.HasSuffix(st.Name, ".html") || strings.Contains(st.Name, ".print.") {
		t.Fatalf("bad export: ct=%s name=%s", st.ContentType, st.Name)
	}
	pdf, err := ops.Typed[*ops.Stream](w.carol, "export.board", notify.ExportBoardIn{ID: "b1", Format: "pdf"})
	if err != nil || !strings.HasSuffix(pdf.Name, ".print.html") || !strings.Contains(string(pdf.Data), "window.print()") || !strings.Contains(string(pdf.Data), "@page") {
		t.Fatalf("pdf fallback = %+v %v", pdf, err)
	}
	if _, err := ops.Call(w.dave, "export.board", &notify.ExportBoardIn{ID: "b1"}); err == nil {
		t.Fatal("dave exported a board he cannot see")
	}
	if _, err := ops.Call(w.carol, "export.card", &notify.ExportCardIn{ID: "c2"}); err == nil {
		t.Fatal("card on hidden board exported")
	}
	if _, err := ops.Call(w.carol, "export.board", &notify.ExportBoardIn{ID: "b1", Format: "docx"}); err == nil {
		t.Fatal("bad format accepted")
	}
	c, err := ops.Typed[*ops.Stream](w.carol, "export.card", notify.ExportCardIn{ID: "c1"})
	if err != nil || !strings.Contains(string(c.Data), "Light fuse") || c.Name != "Fuel-the-rocket.html" {
		t.Fatalf("card export = %+v %v", c, err)
	}

	// export: two identically named columns stay separate; base custom field group name resolves; another board's custom field group is filtered out
	x(t, w.admin, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l1dup','b1','active',3,'Todo',?)`, db.Now())
	x(t, w.admin, `INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES('c1dup','b1','l1dup',1,'Second todo card',?,?)`, db.Now(), db.Now())
	x(t, w.admin, `INSERT INTO base_custom_field_groups(id,project_id,name,created_at) VALUES('bg1','p1','BaseGroup',?)`, db.Now())
	x(t, w.admin, `INSERT INTO custom_field_groups(id,board_id,base_group_id,name,position,created_at) VALUES('g1','b1','bg1',NULL,1,?),('g2','b2',NULL,'SecretGroup',2,?)`, db.Now(), db.Now())
	x(t, w.admin, `INSERT INTO custom_fields(id,board_id,group_id,base_group_id,name,position) VALUES('f1','b1','g1','bg1','Stage',1),('f2','b2','g2',NULL,'SecretField',1),('f3','b1',NULL,NULL,'Standalone',2)`)
	x(t, w.admin, `INSERT INTO custom_field_values(id,card_id,group_id,field_id,content) VALUES('v1','c1','g1','f1','Ready'),('v2','c1','g2','f2','TopSecret'),('v3','c1',NULL,'f3','SoloVal')`)
	st2, err := ops.Typed[*ops.Stream](w.carol, "export.board", notify.ExportBoardIn{ID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	h2 := string(st2.Data)
	if strings.Count(h2, "<h2>Todo ") != 2 {
		t.Fatalf("identically named columns merged in export: %s", h2)
	}
	if !strings.Contains(h2, "BaseGroup / Stage:") || !strings.Contains(h2, "Ready") {
		t.Fatalf("base custom field group missing from export: %s", h2)
	}
	if !strings.Contains(h2, "<dt>Standalone:</dt><dd>SoloVal</dd>") {
		t.Fatalf("standalone custom field missing or malformed in export: %s", h2)
	}
	if strings.Contains(h2, "SecretGroup") || strings.Contains(h2, "TopSecret") {
		t.Fatalf("other board custom field leaked into export: %s", h2)
	}
}

func TestNotificationListPagesPastHiddenBoards(t *testing.T) {
	w := seed(t)
	now := db.Now()
	// oldest: 2 visible notifications on b1; newest: 60 hidden notifications on b2 (carol cannot view b2)
	for i := 0; i < 2; i++ {
		x(t, w.admin, `INSERT INTO notifications(id,user_id,board_id,card_id,type,data,is_read,created_at) VALUES(?,?, 'b1','c1','commentCard','{}',0,?)`, db.NewID(), "carol", now)
	}
	for i := 0; i < 60; i++ {
		x(t, w.admin, `INSERT INTO notifications(id,user_id,board_id,card_id,type,data,is_read,created_at) VALUES(?,?, 'b2','c2','commentCard','{}',0,?)`, db.NewID(), "carol", now)
	}
	l, err := ops.Typed[notify.ListOut](w.carol, "notification.list", notify.ListIn{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 2 || l.NextBefore != "" {
		t.Fatalf("paged past hidden boards = %d items next=%q, want 2 and empty", len(l.Items), l.NextBefore)
	}
}

func TestWebhookMutuallyExclusiveScopeAndRetryFencing(t *testing.T) {
	w := seed(t)
	// mutually exclusive projectId + boardId rejected
	if _, err := ops.Call(w.admin, "webhook.create", &notify.WebhookCreateIn{Name: "both", URL: "http://127.0.0.1:1/x", ProjectID: "p1", BoardID: "b1"}); err == nil {
		t.Fatal("mutually exclusive projectId and boardId accepted")
	}
	// retry cancels a sleeping backoff loop instead of double-delivering
	var mu sync.Mutex
	calls := 0
	fail := true
	firstFailed := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		f := fail
		mu.Unlock()
		if f {
			rw.WriteHeader(500)
			select {
			case firstFailed <- struct{}{}:
			default:
			}
			return
		}
		rw.WriteHeader(204)
	}))
	defer srv.Close()
	old := notify.RetryBackoff
	notify.RetryBackoff = []time.Duration{5 * time.Second}
	defer func() { notify.RetryBackoff = old }()
	wh, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{Name: "retry-race", URL: srv.URL, Events: &notify.StringList{"cardCreate"}})
	if err != nil {
		t.Fatal(err)
	}
	ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"item": map[string]any{"id": "c1"}}})
	select {
	case <-firstFailed:
	case <-time.After(3 * time.Second):
		t.Fatal("first attempt never fired")
	}
	// give runDelivery a moment to update DB and enter backoff sleep
	var delivID string
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		_ = w.admin.DB.QueryRow(`SELECT id FROM webhook_deliveries WHERE webhook_id=? AND attempts=1`, wh.ID).Scan(&delivID)
		if delivID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if delivID == "" {
		t.Fatal("delivery did not record attempt 1")
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	if _, err := ops.Call(w.admin, "webhook.retry", &notify.IDIn{ID: delivID}); err != nil {
		t.Fatal(err)
	}
	// notify.Wait() must return promptly (sleeping loop was cancelled, not waiting 5s)
	done := make(chan struct{})
	go func() { notify.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("notify.Wait blocked: old sleeping runDelivery was not cancelled on retry")
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("calls = %d, want 2 (1 failed + 1 retried)", gotCalls)
	}
}

func TestUIPagesRender(t *testing.T) {
	w := seed(t)
	old := notify.RetryBackoff
	notify.RetryBackoff = nil
	defer func() { notify.RetryBackoff = old }()
	x(t, w.admin, `INSERT INTO notification_services(id,user_id,url,format,created_at) VALUES('s1','admin','generic://example.com/x','text',?)`, db.Now())
	if _, err := ops.Call(w.admin, "webhook.create", &notify.WebhookCreateIn{Name: "hook", URL: "http://127.0.0.1:1/x"}); err != nil {
		t.Fatal(err)
	}
	notify.Wait()
	mux := http.NewServeMux()
	var cur *ops.Env = w.admin
	web.Mount(mux, func(r *http.Request) *ops.Env { c := *cur; c.Ctx = r.Context(); c.Req = r; return &c })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get := func(path string) (int, string) {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for path, want := range map[string]string{
		"/notifications":                         "Notifications",
		"/ui/notifications/badge":                "Inbox",
		"/notification-services":                 "Notification services",
		"/ui/boards/b1/notification-services":    "New service URL",
		"/admin/webhooks":                        "New webhook",
		"/admin/config":                          "SMTP",
		"/search?q=rocket":                       "Fuel the rocket",
		"/ui/search?q=rocket":                    "Fuel the rocket",
		"/search":                                "Search",
		"/dashboard":                             "Customize panels",
		"/export/boards/b1":                      "Launch board",
		"/export/cards/c1?format=pdf":            "Print / Save as PDF",
		"/branding/logo":                         "",
		"/admin/webhooks/nonexistent/deliveries": "",
	} {
		code, body := get(path)
		if path == "/branding/logo" || strings.Contains(path, "nonexistent") {
			if code != 404 {
				t.Errorf("%s: want 404, got %d", path, code)
			}
			continue
		}
		if code != 200 || !strings.Contains(body, want) {
			t.Errorf("%s: code %d, missing %q in %.200s", path, code, want, body)
		}
	}
	var whID string
	_ = w.admin.DB.QueryRow(`SELECT id FROM webhooks LIMIT 1`).Scan(&whID)
	if code, body := get("/admin/webhooks/" + whID + "/deliveries"); code != 200 || !strings.Contains(body, "Deliveries") {
		t.Errorf("deliveries page: %d", code)
	}
	// non-admins cannot open admin pages
	cur = w.bob
	if code, _ := get("/admin/config"); code != 403 {
		t.Errorf("bob on /admin/config: %d", code)
	}
}
