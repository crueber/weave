package server_test

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"
)

func getAnon(t *testing.T, url string, htmx bool) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	res, err := sweepClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(b)
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{62, 79, 214, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func uploadCardAttachment(t *testing.T, baseURL, key, cardID, filename string, data []byte) string {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(data)
	_ = mw.Close()
	req, _ := http.NewRequest("POST", baseURL+"/api/v1/cards/"+cardID+"/attachments", &body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := sweepClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("upload attachment %d: %s", res.StatusCode, b)
	}
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return id(out["item"].(map[string]any))
}

func TestPublicProjectSharingEndToEnd(t *testing.T) {
	t.Setenv("WEAVE_MAX_PUBLIC_STREAMS_PER_IP", "2")
	e := newEnv(t)

	ownerKey := e.newUser("alice@example.com", "boardUser")
	aliasKey := e.newUser("bob@example.com", "boardUser")
	anonKey := e.newUser("carol@example.com", "boardUser")
	outsiderKey := e.newUser("eve@example.com", "boardUser")

	var ownerID, aliasID, anonID, outsiderID string
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='alice@example.com'`).Scan(&ownerID)
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='bob@example.com'`).Scan(&aliasID)
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='carol@example.com'`).Scan(&anonID)
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='eve@example.com'`).Scan(&outsiderID)
	_, _ = e.d.Exec(`UPDATE users SET name='Alice Smith' WHERE id=?`, ownerID)
	_, _ = e.d.Exec(`UPDATE users SET name='Bob SecretRealName' WHERE id=?`, aliasID)
	_, _ = e.d.Exec(`UPDATE users SET name='Carol HiddenRealName' WHERE id=?`, anonID)

	// Set per-user public privacy preferences via user.update!
	e.must(aliasKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "alias", "publicDisplayName": "Builder Bob"})
	e.must(anonKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "anonymous"})

	// Create project with 2 boards (PubBoard included, OptOutBoard excluded) + 1 template board.
	proj := e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Public Roadmap", "description": "Open roadmap for everyone"})
	pid := id(proj)

	pubBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "PubBoard", "color": "#3e4fd6"}))
	optOutBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "OptOutBoard"}))
	e.must(ownerKey, "PATCH", "/boards/"+optOutBoard, map[string]any{"publicExcluded": true})

	e.must(ownerKey, "POST", "/boards/"+pubBoard+"/members", map[string]any{"userId": aliasID, "role": "editor"})
	e.must(ownerKey, "POST", "/boards/"+pubBoard+"/members", map[string]any{"userId": anonID, "role": "editor"})

	lTodo := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/lists", map[string]any{"name": "Todo"}))
	lDone := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/lists", map[string]any{"name": "Done", "type": "closed"}))
	lHidden := id(e.must(ownerKey, "POST", "/boards/"+optOutBoard+"/lists", map[string]any{"name": "Private List"}))

	// Seed cards, description, checklist, comment, cover image, attachment, draft, and excluded-board card.
	cardID := id(e.must(ownerKey, "POST", "/lists/"+lTodo+"/cards", map[string]any{
		"name":        "Launch v1.0",
		"description": "SUPER_SECRET_DESCRIPTION_TEXT",
		"dueDate":     "2026-12-15T12:00:00Z",
	}))
	e.must(ownerKey, "POST", "/cards/"+cardID+"/members", map[string]any{"userId": aliasID})
	e.must(ownerKey, "POST", "/cards/"+cardID+"/members", map[string]any{"userId": anonID})
	tlID := id(e.must(ownerKey, "POST", "/cards/"+cardID+"/task-lists", map[string]any{"name": "Release checklist"}))
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "SECRET_TASK_ITEM"})
	e.must(aliasKey, "POST", "/cards/"+cardID+"/comments", map[string]any{"text": "SECRET_COMMENT_FROM_ALIAS"})
	e.must(anonKey, "POST", "/cards/"+cardID+"/comments", map[string]any{"text": "SECRET_COMMENT_FROM_ANON"})

	coverAttID := uploadCardAttachment(t, e.ts.URL, ownerKey, cardID, "cover.png", tinyPNG(t))
	e.must(ownerKey, "POST", "/attachments/"+coverAttID+"/cover", map[string]any{})
	docAttID := uploadCardAttachment(t, e.ts.URL, ownerKey, cardID, "notes.txt", []byte("SECRET_DOC_ATTACHMENT_BYTES"))

	// Excluded board card
	e.must(ownerKey, "POST", "/lists/"+lHidden+"/cards", map[string]any{"name": "EXCLUDED_BOARD_CARD"})
	// Draft card on public board
	e.must(ownerKey, "PATCH", "/boards/"+pubBoard, map[string]any{"hasInbox": true})
	draftCard := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/drafts", map[string]any{"name": "SECRET_INBOX_DRAFT"}))
	_ = draftCard

	// Outsider / non-manager cannot call project.setPublic
	if code, _ := e.api(outsiderKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true}); code != 404 {
		t.Fatalf("outsider setPublic got %d, want 404", code)
	}
	if code, _ := e.api(aliasKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true}); code != 403 {
		t.Fatalf("board editor setPublic got %d, want 403", code)
	}

	// Reserved vanity slug rejected
	if code, _ := e.api(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true, "publicSlug": "admin"}); code != 422 {
		t.Fatalf("reserved slug got %d, want 422", code)
	}

	// Enable public sharing in SUMMARY mode with vanity slug + live activity ON (default)
	resPub := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{
		"isPublic":   true,
		"publicSlug": "my-roadmap",
	})
	token, _ := resPub["publicToken"].(string)
	if len(token) != 64 {
		t.Fatalf("expected 64-char 256-bit token, got %q (len %d)", token, len(token))
	}
	if resPub["publicLevel"] != "summary" || resPub["publicLiveActivity"] != true || resPub["publicSlug"] != "my-roadmap" {
		t.Fatalf("unexpected public fields: %v", resPub)
	}

	// Non-manager board member MUST NOT receive publicToken in project.get
	gotMemberProj := e.must(aliasKey, "GET", "/projects/"+pid, nil)
	if tok, _ := gotMemberProj["publicToken"].(string); tok != "" {
		t.Fatalf("non-manager saw publicToken: %q", tok)
	}

	// Zero authz widening: anonymous caller WITHOUT token still gets 404 on normal REST/UI routes
	if code, _ := e.api("", "GET", "/boards/"+pubBoard, nil); code != 401 && code != 404 {
		t.Fatalf("anon GET /api/v1/boards/{id} got %d, want 401/404", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/avatars/"+ownerID, false); code == 200 {
		t.Fatalf("anon GET /avatars/{id} must not return 200")
	}

	// Both /public/projects/{token} and /p/{slug} work with strict security headers!
	for _, prefix := range []string{"/public/projects/" + token, "/p/my-roadmap"} {
		code, hdr, body := getAnon(t, e.ts.URL+prefix, false)
		if code != 200 {
			t.Fatalf("GET %s -> %d", prefix, code)
		}
		if hdr.Get("X-Robots-Tag") != "noindex, nofollow" || hdr.Get("Referrer-Policy") != "no-referrer" || hdr.Get("Cache-Control") != "no-store" {
			t.Fatalf("missing security headers on %s: robots=%q ref=%q cc=%q", prefix, hdr.Get("X-Robots-Tag"), hdr.Get("Referrer-Policy"), hdr.Get("Cache-Control"))
		}
		if !strings.Contains(body, "Public Roadmap") || !strings.Contains(body, "PubBoard") {
			t.Fatalf("overview %s missing project or board", prefix)
		}
		if strings.Contains(body, "OptOutBoard") || strings.Contains(body, "EXCLUDED_BOARD_CARD") || strings.Contains(body, "SECRET_INBOX_DRAFT") {
			t.Fatalf("overview %s leaked excluded board or draft", prefix)
		}
		if strings.Contains(body, "alice@example.com") || strings.Contains(body, "bob@example.com") || strings.Contains(body, "Bob SecretRealName") || strings.Contains(body, "Carol HiddenRealName") {
			t.Fatalf("overview %s leaked email or private user name", prefix)
		}
	}

	// Excluded board returns 404 under public project!
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/boards/"+optOutBoard, false); code != 404 {
		t.Fatalf("excluded board returned %d, want 404", code)
	}

	// SUMMARY MODE: board view + card sheet show title, labels, cover, privacy-respecting members,
	// and HIDE description, comments, tasks, and non-cover attachments!
	code, _, bBody := getAnon(t, e.ts.URL+"/p/my-roadmap/boards/"+pubBoard, false)
	if code != 200 || !strings.Contains(bBody, "Launch v1.0") || !strings.Contains(bBody, "Builder Bob") || strings.Contains(bBody, "Bob SecretRealName") || strings.Contains(bBody, "Carol HiddenRealName") || strings.Contains(bBody, "SECRET_INBOX_DRAFT") {
		t.Fatalf("summary board view unexpected (code %d)", code)
	}
	code, _, cSum := getAnon(t, e.ts.URL+"/p/my-roadmap/boards/"+pubBoard+"/cards/"+cardID, true)
	if code != 200 || !strings.Contains(cSum, "Launch v1.0") || !strings.Contains(cSum, "Summary only") {
		t.Fatalf("summary card sheet failed (code %d)", code)
	}
	for _, secret := range []string{"SUPER_SECRET_DESCRIPTION_TEXT", "SECRET_TASK_ITEM", "SECRET_COMMENT_FROM_ALIAS", "SECRET_COMMENT_FROM_ANON", "notes.txt", "Bob SecretRealName", "Carol HiddenRealName", "alice@example.com"} {
		if strings.Contains(cSum, secret) {
			t.Fatalf("summary card sheet leaked %q", secret)
		}
	}
	// Cover image works in summary mode; non-cover attachment returns 404 in summary mode!
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/boards/"+pubBoard+"/cards/"+cardID+"/cover", false); code != 200 {
		t.Fatalf("summary cover image got %d, want 200", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/boards/"+pubBoard+"/cards/"+cardID+"/attachments/"+docAttID+"/download", false); code != 404 {
		t.Fatalf("summary attachment download got %d, want 404", code)
	}

	// Public avatar scoping:
	// - Alice (default) & Bob (alias) in project -> 200
	// - Carol (anonymous) in project -> 404!
	// - Eve (not in project) -> 404!
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/avatars/"+ownerID, false); code != 200 {
		t.Fatalf("project member avatar got %d, want 200", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/avatars/"+aliasID, false); code != 200 {
		t.Fatalf("alias member avatar got %d, want 200", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/avatars/"+anonID, false); code != 404 {
		t.Fatalf("anonymous member avatar got %d, want 404", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/avatars/"+outsiderID, false); code != 404 {
		t.Fatalf("outsider avatar got %d, want 404", code)
	}

	// Switch to FULL mode!
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"publicLevel": "full"})
	code, _, cFull := getAnon(t, e.ts.URL+"/p/my-roadmap/boards/"+pubBoard+"/cards/"+cardID, false)
	if code != 200 {
		t.Fatalf("full card page got %d", code)
	}
	for _, want := range []string{"Launch v1.0", "SUPER_SECRET_DESCRIPTION_TEXT", "SECRET_TASK_ITEM", "SECRET_COMMENT_FROM_ALIAS", "SECRET_COMMENT_FROM_ANON", "Builder Bob", "Anonymous", "notes.txt"} {
		if !strings.Contains(cFull, want) {
			t.Fatalf("full card page missing %q", want)
		}
	}
	for _, never := range []string{"Bob SecretRealName", "Carol HiddenRealName", "alice@example.com", "bob@example.com", "carol@example.com"} {
		if strings.Contains(cFull, never) {
			t.Fatalf("full card page leaked %q", never)
		}
	}
	// Attachment download works in full mode with safe headers!
	code, hdr, attBody := getAnon(t, e.ts.URL+"/p/my-roadmap/boards/"+pubBoard+"/cards/"+cardID+"/attachments/"+docAttID+"/download", false)
	if code != 200 || attBody != "SECRET_DOC_ATTACHMENT_BYTES" || !strings.Contains(hdr.Get("Content-Disposition"), "attachment") || hdr.Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("full attachment download unexpected: code=%d cd=%q csp=%q", code, hdr.Get("Content-Disposition"), hdr.Get("Content-Security-Policy"))
	}

	// Public Calendar, Day, and Agenda work read-only and respect privacy!
	for _, u := range []string{"/p/my-roadmap/calendar?month=2026-12", "/p/my-roadmap/calendar?view=day&date=2026-12-15", "/p/my-roadmap/calendar?view=agenda"} {
		code, _, body := getAnon(t, e.ts.URL+u, false)
		if code != 200 {
			t.Fatalf("GET %s -> %d", u, code)
		}
		if strings.Contains(body, "EXCLUDED_BOARD_CARD") || strings.Contains(body, "Bob SecretRealName") || strings.Contains(body, "Carol HiddenRealName") {
			t.Fatalf("calendar route %s leaked private data", u)
		}
	}

	// Shared PublicProjectBroadcaster SSE: 2 anonymous viewers share 1 broadcaster, 3rd hits per-IP limit (2 -> 429)!
	r1, ch1, cancel1 := openSSE(t, e.ts.URL+"/public/projects/"+token+"/events", "")
	defer cancel1()
	if r1.StatusCode != 200 {
		t.Fatalf("pub SSE #1 status %d", r1.StatusCode)
	}
	waitFrame(t, ch1, "ready", 3*time.Second)

	r2, ch2, cancel2 := openSSE(t, e.ts.URL+"/p/my-roadmap/events", "")
	defer cancel2()
	if r2.StatusCode != 200 {
		t.Fatalf("pub SSE #2 status %d", r2.StatusCode)
	}
	waitFrame(t, ch2, "ready", 3*time.Second)

	// 3rd stream from same IP exceeds WEAVE_MAX_PUBLIC_STREAMS_PER_IP=2 -> 429
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap/events", false); code != 429 {
		t.Fatalf("3rd public SSE from same IP got %d, want 429", code)
	}

	// Trigger live activity by Carol (anonymous user) -> both viewers receive it with actor "Anonymous" & anon:true!
	e.must(anonKey, "POST", "/cards/"+cardID+"/move", map[string]any{"listId": lDone})
	for i, ch := range []<-chan sseFrame{ch1, ch2} {
		f := waitFrame(t, ch, "project.activity", 4*time.Second)
		var m map[string]any
		_ = json.Unmarshal([]byte(f.Data), &m)
		act, _ := m["actor"].(map[string]any)
		if act["name"] != "Anonymous" || act["anon"] != true || act["id"] != nil {
			t.Fatalf("viewer %d saw non-anonymous actor: %v", i+1, act)
		}
		if m["verb"] != "closed in Done" {
			t.Fatalf("viewer %d unexpected verb: %v", i+1, m["verb"])
		}
	}

	// Rotate token -> instant `event: revoked` on open streams, old token 404, new token 200!
	rot := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true, "rotate": true})
	newToken, _ := rot["publicToken"].(string)
	if newToken == "" || newToken == token {
		t.Fatalf("rotate did not mint a new token")
	}
	waitFrame(t, ch1, "revoked", 3*time.Second)
	waitFrame(t, ch2, "revoked", 3*time.Second)
	cancel1()
	cancel2()

	if code, _, _ := getAnon(t, e.ts.URL+"/public/projects/"+token, false); code != 404 {
		t.Fatalf("old token after rotate got %d, want 404", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap", false); code != 404 {
		t.Fatalf("old vanity slug after rotate got %d, want 404", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/public/projects/"+newToken, false); code != 200 {
		t.Fatalf("new token after rotate got %d, want 200", code)
	}

	// Disable public sharing -> BOTH token AND vanity slug return 404; re-enabling mints a brand-new token!
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": false})
	if code, _, _ := getAnon(t, e.ts.URL+"/public/projects/"+newToken, false); code != 404 {
		t.Fatalf("disabled token got %d, want 404", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap", false); code != 404 {
		t.Fatalf("disabled vanity slug got %d, want 404", code)
	}
	re := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true})
	if reTok, _ := re["publicToken"].(string); reTok == "" || reTok == newToken || reTok == token {
		t.Fatalf("re-enabling resurrected an old token: %q", reTok)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/my-roadmap", false); code != 404 {
		t.Fatalf("re-enabling resurrected old vanity slug: got %d, want 404", code)
	}
}

func uploadProjectBackground(t *testing.T, baseURL, key, projectID string, data []byte) string {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "bg.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(data)
	_ = mw.WriteField("apply", "true")
	_ = mw.Close()
	req, _ := http.NewRequest("POST", baseURL+"/api/v1/projects/"+projectID+"/background-images", &body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := sweepClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("upload background %d: %s", res.StatusCode, b)
	}
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return id(out["item"].(map[string]any))
}

// Regression test for Finding 1: ?q= and ?member= must not oracle hidden descriptions or anonymous/aliased real identities.
func TestPublicProjectFilterOracle(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("f1-owner@example.com", "boardUser")
	aliasKey := e.newUser("f1-alias@example.com", "boardUser")
	anonKey := e.newUser("f1-anon@example.com", "boardUser")

	aliasID := e.userID(aliasKey)
	anonID := e.userID(anonKey)
	_, _ = e.d.Exec(`UPDATE users SET name='Bob SecretRealName' WHERE id=?`, aliasID)
	_, _ = e.d.Exec(`UPDATE users SET name='Carol HiddenRealName' WHERE id=?`, anonID)
	e.must(aliasKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "alias", "publicDisplayName": "Builder Bob"})
	e.must(anonKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "anonymous"})

	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Oracle Project"}))
	bid := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Oracle Board"}))
	e.must(ownerKey, "POST", "/boards/"+bid+"/members", map[string]any{"userId": aliasID, "role": "editor"})
	e.must(ownerKey, "POST", "/boards/"+bid+"/members", map[string]any{"userId": anonID, "role": "editor"})
	lid := id(e.must(ownerKey, "POST", "/boards/"+bid+"/lists", map[string]any{"name": "Todo"}))
	cid := id(e.must(ownerKey, "POST", "/lists/"+lid+"/cards", map[string]any{
		"name":        "Visible Card Title",
		"description": "UNIQUE_SECRET_DESC_NEEDLE",
	}))
	e.must(ownerKey, "POST", "/cards/"+cid+"/members", map[string]any{"userId": aliasID})
	e.must(ownerKey, "POST", "/cards/"+cid+"/members", map[string]any{"userId": anonID})

	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{
		"isPublic":    true,
		"publicSlug":  "oracle-proj",
		"publicLevel": "summary",
	})

	base := e.ts.URL + "/p/oracle-proj/boards/" + bid
	// Summary mode: description-only ?q= needle must return NO card.
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{"summary desc needle hidden", "?q=UNIQUE_SECRET_DESC_NEEDLE", false},
		{"summary anon real name via q", "?q=Carol+HiddenRealName", false},
		{"summary alias real name via q", "?q=Bob+SecretRealName", false},
		{"summary alias display name via q", "?q=Builder+Bob", true},
		{"summary anon member id", "?member=" + anonID, false},
		{"summary anon real name via member", "?member=Carol+HiddenRealName", false},
		{"summary member=me on public board", "?member=me", false},
		{"summary title match", "?q=Visible+Card", true},
	} {
		code, _, body := getAnon(t, base+tc.query, false)
		if code != 200 {
			t.Fatalf("%s: status %d", tc.name, code)
		}
		got := strings.Contains(body, "Visible Card Title")
		if got != tc.want {
			t.Errorf("%s (%s): card present=%v, want %v", tc.name, tc.query, got, tc.want)
		}
	}

	// Full mode: description-only ?q= needle works, but anonymous/aliased real identities stay protected.
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"publicLevel": "full"})
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{"full desc needle matches", "?q=UNIQUE_SECRET_DESC_NEEDLE", true},
		{"full anon real name via q", "?q=Carol+HiddenRealName", false},
		{"full alias real name via q", "?q=Bob+SecretRealName", false},
		{"full anon member id", "?member=" + anonID, false},
		{"full anon real name via member", "?member=Carol+HiddenRealName", false},
	} {
		code, _, body := getAnon(t, base+tc.query, false)
		if code != 200 {
			t.Fatalf("%s: status %d", tc.name, code)
		}
		got := strings.Contains(body, "Visible Card Title")
		if got != tc.want {
			t.Errorf("%s (%s): card present=%v, want %v", tc.name, tc.query, got, tc.want)
		}
	}

	// Standalone /public/{boardToken}: descriptions are never displayed on tiles, so ?q= must not oracle them or real names.
	pubB := e.must(ownerKey, "POST", "/boards/"+bid+"/public", map[string]any{"isPublic": true})
	bTok, _ := pubB["publicToken"].(string)
	for _, q := range []string{"?q=UNIQUE_SECRET_DESC_NEEDLE", "?q=Carol+HiddenRealName", "?q=Bob+SecretRealName", "?member=" + anonID} {
		code, _, body := getAnon(t, e.ts.URL+"/public/"+bTok+q, false)
		if code != 200 {
			t.Fatalf("standalone /public %s: status %d", q, code)
		}
		if strings.Contains(body, "Visible Card Title") {
			t.Errorf("standalone /public %s leaked card via oracle", q)
		}
	}
}

// Regression test for Finding 2: rotate clears vanity slug (unless a different non-empty slug is given),
// disable clears vanity slug so re-enabling does not resurrect it, and project update/background events never leak publicToken.
func TestPublicProjectRevokeRotateAndEventRedaction(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("f2-owner@example.com", "boardUser")
	memberKey := e.newUser("f2-member@example.com", "boardUser")
	memberID := e.userID(memberKey)

	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Rotate Project"}))
	bid := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Board"}))
	e.must(ownerKey, "POST", "/boards/"+bid+"/members", map[string]any{"userId": memberID, "role": "viewer"})

	// Enable with slug-one
	pub1 := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true, "publicSlug": "slug-one"})
	tok1, _ := pub1["publicToken"].(string)
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-one", false); code != 200 {
		t.Fatalf("initial /p/slug-one got %d, want 200", code)
	}

	// Rotate without slug -> old slug returns 404
	pub2 := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"rotate": true})
	tok2, _ := pub2["publicToken"].(string)
	if tok2 == "" || tok2 == tok1 {
		t.Fatalf("rotate did not mint a new token")
	}
	if slug, _ := pub2["publicSlug"].(string); slug != "" {
		t.Fatalf("rotate without slug preserved publicSlug=%q", slug)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-one", false); code != 404 {
		t.Fatalf("old /p/slug-one after rotate got %d, want 404", code)
	}

	// Set slug-two, then rotate WITH a different non-empty slug-three -> slug-two 404, slug-three 200
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"publicSlug": "slug-two"})
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-two", false); code != 200 {
		t.Fatalf("/p/slug-two got %d, want 200", code)
	}
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"rotate": true, "publicSlug": "slug-three"})
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-two", false); code != 404 {
		t.Fatalf("/p/slug-two after rotate got %d, want 404", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-three", false); code != 200 {
		t.Fatalf("/p/slug-three after rotate got %d, want 200", code)
	}

	// Rotate passing the SAME slug-three -> cleared, returns 404
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"rotate": true, "publicSlug": "slug-three"})
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-three", false); code != 404 {
		t.Fatalf("/p/slug-three after rotate with same slug got %d, want 404", code)
	}

	// Set slug-four, disable, then re-enable without slug -> slug-four stays 404 (not resurrected)
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"publicSlug": "slug-four"})
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-four", false); code != 200 {
		t.Fatalf("/p/slug-four got %d, want 200", code)
	}
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": false})
	pubFinal := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true})
	finalTok, _ := pubFinal["publicToken"].(string)
	if slug, _ := pubFinal["publicSlug"].(string); slug != "" {
		t.Fatalf("re-enable without slug resurrected publicSlug=%q", slug)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/slug-four", false); code != 404 {
		t.Fatalf("/p/slug-four after disable+reenable got %d, want 404", code)
	}

	// Event redaction: non-manager board member subscribed to project room must NOT receive publicToken on rename or background changes.
	res, ch, cancel := openSSE(t, e.ts.URL+"/events?rooms=project:"+pid, memberKey)
	defer cancel()
	if res.StatusCode != 200 {
		t.Fatalf("member SSE status %d", res.StatusCode)
	}

	e.must(ownerKey, "PATCH", "/projects/"+pid, map[string]any{"name": "Renamed Roadmap"})
	f := waitFrame(t, ch, "project.updated", 3*time.Second)
	if strings.Contains(f.Data, finalTok) || strings.Contains(f.Data, "publicToken") {
		t.Fatalf("project.updated on rename leaked publicToken: %s", f.Data)
	}

	// Background upload (apply=true) + delete -> neither project.updated event leaks publicToken
	bgID := uploadProjectBackground(t, e.ts.URL, ownerKey, pid, tinyPNG(t))
	f2 := waitFrame(t, ch, "project.updated", 3*time.Second)
	if strings.Contains(f2.Data, finalTok) || strings.Contains(f2.Data, "publicToken") {
		t.Fatalf("project.updated on background apply leaked publicToken: %s", f2.Data)
	}
	e.must(ownerKey, "DELETE", "/projects/"+pid+"/background-images/"+bgID, nil)
	f3 := waitFrame(t, ch, "project.updated", 3*time.Second)
	if strings.Contains(f3.Data, finalTok) || strings.Contains(f3.Data, "publicToken") {
		t.Fatalf("project.updated on background delete leaked publicToken: %s", f3.Data)
	}

	// Also verify no actions row carries the secret publicToken.
	var leaked int
	if err := e.d.QueryRow(`SELECT COUNT(*) FROM actions WHERE data LIKE ?`, "%"+finalTok+"%").Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("actions table leaked publicToken in %d row(s)", leaked)
	}
}

// Regression test for Finding 3: public card sheet custom fields work with real column names and never leak another board's fields.
func TestPublicProjectCardCustomFieldsScopedToBoard(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("f3-owner@example.com", "boardUser")

	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "CF Project"}))
	boardA := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Board A"}))
	boardB := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Board B"}))
	listA := id(e.must(ownerKey, "POST", "/boards/"+boardA+"/lists", map[string]any{"name": "Col A"}))
	listB := id(e.must(ownerKey, "POST", "/boards/"+boardB+"/lists", map[string]any{"name": "Col B"}))

	cardID := id(e.must(ownerKey, "POST", "/lists/"+listA+"/cards", map[string]any{"name": "Shared Multi-Board Card"}))
	e.must(ownerKey, "POST", "/cards/"+cardID+"/placements", map[string]any{"listId": listB})

	// Board A board-wide custom field
	grpA := id(e.must(ownerKey, "POST", "/custom-field-groups", map[string]any{"boardId": boardA, "name": "BoardAGroup"}))
	fldA := id(e.must(ownerKey, "POST", "/custom-fields", map[string]any{"groupId": grpA, "name": "FieldA", "type": "text"}))
	e.must(ownerKey, "PUT", "/cards/"+cardID+"/custom-field-values", map[string]any{"groupId": grpA, "fieldId": fldA, "content": "BOARD_A_ONLY_VALUE"})

	// Board B board-wide custom field
	grpB := id(e.must(ownerKey, "POST", "/custom-field-groups", map[string]any{"boardId": boardB, "name": "BoardBGroup"}))
	fldB := id(e.must(ownerKey, "POST", "/custom-fields", map[string]any{"groupId": grpB, "name": "FieldB", "type": "text"}))
	e.must(ownerKey, "PUT", "/cards/"+cardID+"/custom-field-values", map[string]any{"groupId": grpB, "fieldId": fldB, "content": "BOARD_B_ONLY_VALUE"})

	// Board A standalone custom field
	fldS := id(e.must(ownerKey, "POST", "/custom-fields", map[string]any{"boardId": boardA, "name": "StandaloneA", "type": "text"}))
	e.must(ownerKey, "PUT", "/cards/"+cardID+"/custom-field-values", map[string]any{"fieldId": fldS, "content": "STANDALONE_A_VALUE"})

	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{
		"isPublic":    true,
		"publicSlug":  "cf-proj",
		"publicLevel": "full",
	})

	// Multi-board public project board page (>= 2 non-excluded boards) renders 200 with sibling board tabs!
	code, _, boardAPage := getAnon(t, e.ts.URL+"/p/cf-proj/boards/"+boardA, false)
	if code != 200 {
		t.Fatalf("multi-board public project page Board A got %d, want 200", code)
	}
	if !strings.Contains(boardAPage, `class="pub-board-tabs"`) || !strings.Contains(boardAPage, `href="/p/cf-proj/boards/`+boardB+`"`) {
		t.Fatalf("multi-board public project page missing sibling board tab link")
	}

	// Board A card sheet shows Board A grouped + standalone fields, NEVER Board B's field.
	code, _, bodyA := getAnon(t, e.ts.URL+"/p/cf-proj/boards/"+boardA+"/cards/"+cardID, false)
	if code != 200 {
		t.Fatalf("Board A card sheet got %d", code)
	}
	if !strings.Contains(bodyA, "BOARD_A_ONLY_VALUE") || !strings.Contains(bodyA, "STANDALONE_A_VALUE") {
		t.Fatalf("Board A card sheet missing expected custom fields: %s", bodyA)
	}
	if strings.Contains(bodyA, "<dt> &middot; StandaloneA</dt>") {
		t.Fatalf("Board A card sheet rendered empty group separator for standalone field: %s", bodyA)
	}
	if strings.Contains(bodyA, "BOARD_B_ONLY_VALUE") || strings.Contains(bodyA, "BoardBGroup") {
		t.Fatalf("Board A card sheet leaked Board B's custom field")
	}

	// Board B card sheet shows Board B fields, NEVER Board A's grouped or standalone fields.
	code, _, bodyB := getAnon(t, e.ts.URL+"/p/cf-proj/boards/"+boardB+"/cards/"+cardID, false)
	if code != 200 {
		t.Fatalf("Board B card sheet got %d", code)
	}
	if !strings.Contains(bodyB, "BOARD_B_ONLY_VALUE") {
		t.Fatalf("Board B card sheet missing expected custom fields: %s", bodyB)
	}
	if strings.Contains(bodyB, "BOARD_A_ONLY_VALUE") || strings.Contains(bodyB, "STANDALONE_A_VALUE") || strings.Contains(bodyB, "BoardAGroup") {
		t.Fatalf("Board B card sheet leaked Board A's custom field")
	}

	// Exclude Board B: Board A still never leaks Board B's field, and Board B returns 404.
	e.must(ownerKey, "PATCH", "/boards/"+boardB, map[string]any{"publicExcluded": true})
	if code, _, _ := getAnon(t, e.ts.URL+"/p/cf-proj/boards/"+boardB+"/cards/"+cardID, false); code != 404 {
		t.Fatalf("excluded Board B card sheet got %d, want 404", code)
	}
	code, _, bodyA2 := getAnon(t, e.ts.URL+"/p/cf-proj/boards/"+boardA+"/cards/"+cardID, false)
	if code != 200 || strings.Contains(bodyA2, "BOARD_B_ONLY_VALUE") {
		t.Fatalf("Board A leaked excluded Board B field (code %d)", code)
	}
}

// Regression test for Finding 4: non-project-manager board owner cannot change publicExcluded.
func TestPublicProjectBoardExcludeRequiresProjectManage(t *testing.T) {
	e := newEnv(t)
	pmKey := e.newUser("f4-pm@example.com", "boardUser")
	boardOwnerKey := e.newUser("f4-owner@example.com", "boardUser")
	boardOwnerID := e.userID(boardOwnerKey)

	pid := id(e.must(pmKey, "POST", "/projects", map[string]any{"name": "Exclude Authz"}))
	bid := id(e.must(pmKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Protected Board"}))
	e.must(pmKey, "POST", "/boards/"+bid+"/members", map[string]any{"userId": boardOwnerID, "role": "owner"})
	e.must(pmKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true, "publicSlug": "excl-authz"})

	// Project manager excludes the board -> 200, public board becomes 404.
	e.must(pmKey, "PATCH", "/boards/"+bid, map[string]any{"publicExcluded": true})
	if code, _, _ := getAnon(t, e.ts.URL+"/p/excl-authz/boards/"+bid, false); code != 404 {
		t.Fatalf("excluded board returned %d, want 404", code)
	}

	// Board owner (not a project manager) cannot un-exclude or exclude it -> 403.
	if code, _ := e.api(boardOwnerKey, "PATCH", "/boards/"+bid, map[string]any{"publicExcluded": false}); code != 403 {
		t.Fatalf("board owner un-excluding got %d, want 403", code)
	}
	if code, _, _ := getAnon(t, e.ts.URL+"/p/excl-authz/boards/"+bid, false); code != 404 {
		t.Fatalf("board was re-published by board owner: got %d, want 404", code)
	}

	// Board owner can still update other board settings (e.g. name).
	e.must(boardOwnerKey, "PATCH", "/boards/"+bid, map[string]any{"name": "Renamed By Owner"})

	// Project manager can un-exclude -> 200, public board returns 200.
	e.must(pmKey, "PATCH", "/boards/"+bid, map[string]any{"publicExcluded": false})
	if code, _, _ := getAnon(t, e.ts.URL+"/p/excl-authz/boards/"+bid, false); code != 200 {
		t.Fatalf("re-included board returned %d, want 200", code)
	}
}

// Regression test for Finding 5: public_name_mode (anonymous/alias) applies to claim chips, listener popovers, and /share/{token}.
func TestPublicAnonymityClaimsListenersAndShare(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("f5-owner@example.com", "boardUser")
	anonKey := e.newUser("f5-anon@example.com", "boardUser")
	aliasKey := e.newUser("f5-alias@example.com", "boardUser")

	anonID := e.userID(anonKey)
	aliasID := e.userID(aliasKey)
	_, _ = e.d.Exec(`UPDATE users SET name='Carol HiddenRealName' WHERE id=?`, anonID)
	_, _ = e.d.Exec(`UPDATE users SET name='Bob SecretRealName' WHERE id=?`, aliasID)
	e.must(anonKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "anonymous"})
	e.must(aliasKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "alias", "publicDisplayName": "Builder Bob"})

	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Anon Surface Project"}))
	bid := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Anon Board"}))
	e.must(ownerKey, "POST", "/boards/"+bid+"/members", map[string]any{"userId": anonID, "role": "editor"})
	e.must(ownerKey, "POST", "/boards/"+bid+"/members", map[string]any{"userId": aliasID, "role": "editor"})
	lid := id(e.must(ownerKey, "POST", "/boards/"+bid+"/lists", map[string]any{"name": "Working"}))

	cardAnon := id(e.must(ownerKey, "POST", "/lists/"+lid+"/cards", map[string]any{"name": "Claimed By Anon"}))
	cardAlias := id(e.must(ownerKey, "POST", "/lists/"+lid+"/cards", map[string]any{"name": "Claimed By Alias"}))
	e.must(ownerKey, "POST", "/cards/"+cardAnon+"/members", map[string]any{"userId": anonID})
	e.must(ownerKey, "POST", "/cards/"+cardAnon+"/members", map[string]any{"userId": aliasID})

	// Claim cards as anonymous user and aliased user.
	e.must(anonKey, "POST", "/cards/"+cardAnon+"/claim", map[string]any{"ttlSeconds": 600})
	e.must(aliasKey, "POST", "/cards/"+cardAlias+"/claim", map[string]any{"ttlSeconds": 600})

	// Enable both public project and standalone public board.
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true, "publicSlug": "anon-surf", "publicLevel": "full"})
	pubB := e.must(ownerKey, "POST", "/boards/"+bid+"/public", map[string]any{"isPublic": true})
	bTok, _ := pubB["publicToken"].(string)

	// Open live list listeners as Carol (anonymous) and Bob (alias).
	rAnon, chAnon, cancelAnon := openSSE(t, e.ts.URL+"/events?lists="+lid, anonKey)
	defer cancelAnon()
	if rAnon.StatusCode != 200 {
		t.Fatalf("anon listener SSE status %d", rAnon.StatusCode)
	}
	waitFrame(t, chAnon, "ready", 3*time.Second)

	rAlias, chAlias, cancelAlias := openSSE(t, e.ts.URL+"/events?lists="+lid, aliasKey)
	defer cancelAlias()
	if rAlias.StatusCode != 200 {
		t.Fatalf("alias listener SSE status %d", rAlias.StatusCode)
	}
	waitFrame(t, chAlias, "ready", 3*time.Second)

	// Check BOTH public project board and standalone /public/{boardToken} for claim chips and listener popover.
	for _, path := range []string{"/p/anon-surf/boards/" + bid, "/public/" + bTok} {
		code, _, body := getAnon(t, e.ts.URL+path, false)
		if code != 200 {
			t.Fatalf("GET %s -> %d", path, code)
		}
		if strings.Contains(body, "Carol HiddenRealName") {
			t.Fatalf("GET %s leaked anonymous user's real name", path)
		}
		if strings.Contains(body, "Bob SecretRealName") {
			t.Fatalf("GET %s leaked aliased user's real name", path)
		}
		if !strings.Contains(body, "Claimed by Anonymous") {
			t.Fatalf("GET %s missing anonymized claim chip", path)
		}
		if !strings.Contains(body, "Claimed by Builder Bob") {
			t.Fatalf("GET %s missing aliased claim chip", path)
		}
		if !strings.Contains(body, "Listening to Working:") || !strings.Contains(body, "boards-listeners-pop") {
			t.Fatalf("GET %s missing listener popover", path)
		}
		if !strings.Contains(body, "<span>Anonymous</span>") {
			t.Fatalf("GET %s listener popover missing Anonymous entry", path)
		}
		if !strings.Contains(body, "<span>Builder Bob</span>") {
			t.Fatalf("GET %s listener popover missing Builder Bob entry", path)
		}
	}

	// Check /share/{token} (both HTML page and JSON API).
	sh := e.must(ownerKey, "POST", "/cards/"+cardAnon+"/share", map[string]any{})
	shareTok, _ := sh["token"].(string)
	if shareTok == "" {
		t.Fatalf("missing share token: %v", sh)
	}

	code, _, htmlBody := getAnon(t, e.ts.URL+"/share/"+shareTok, false)
	if code != 200 {
		t.Fatalf("GET /share/%s -> %d", shareTok, code)
	}
	if strings.Contains(htmlBody, "Carol HiddenRealName") || strings.Contains(htmlBody, "Bob SecretRealName") {
		t.Fatalf("HTML /share/{token} leaked real names")
	}
	if !strings.Contains(htmlBody, "Anonymous") || !strings.Contains(htmlBody, "Builder Bob") {
		t.Fatalf("HTML /share/{token} missing Anonymous or Builder Bob")
	}

	code, _, apiBody := getAnon(t, e.ts.URL+"/api/v1/share/"+shareTok, false)
	if code != 200 {
		t.Fatalf("GET /api/v1/share/%s -> %d", shareTok, code)
	}
	if strings.Contains(apiBody, "Carol HiddenRealName") || strings.Contains(apiBody, "Bob SecretRealName") {
		t.Fatalf("API /share/{token} leaked real names: %s", apiBody)
	}
	if !strings.Contains(apiBody, `"Anonymous"`) || !strings.Contains(apiBody, `"Builder Bob"`) {
		t.Fatalf("API /share/{token} missing Anonymous or Builder Bob: %s", apiBody)
	}
}

// Regression test: public card sheet must redact titles of tasks linked to cards not visible in this public project,
// including cards on public_excluded boards, cards in other projects, and unplaced+renamed stale title snapshots.
func TestPublicProjectCardRedactsPrivateLinkedTasks(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("linked-owner@example.com", "boardUser")

	// Public project with a visible board and a public_excluded board.
	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Linked Public Project"}))
	pubBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Public Board"}))
	privBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Private Excluded Board"}))
	e.must(ownerKey, "PATCH", "/boards/"+privBoard, map[string]any{"publicExcluded": true})

	lPub := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/lists", map[string]any{"name": "Open"}))
	lPriv := id(e.must(ownerKey, "POST", "/boards/"+privBoard+"/lists", map[string]any{"name": "Secret"}))

	// Separate private project.
	otherProj := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Other Private Project"}))
	otherBoard := id(e.must(ownerKey, "POST", "/projects/"+otherProj+"/boards", map[string]any{"name": "Other Board"}))
	lOther := id(e.must(ownerKey, "POST", "/boards/"+otherBoard+"/lists", map[string]any{"name": "Hidden"}))

	pubCard := id(e.must(ownerKey, "POST", "/lists/"+lPub+"/cards", map[string]any{"name": "Public Host Card"}))
	pubSibling := id(e.must(ownerKey, "POST", "/lists/"+lPub+"/cards", map[string]any{"name": "Visible Public Sibling"}))
	exclCard := id(e.must(ownerKey, "POST", "/lists/"+lPriv+"/cards", map[string]any{"name": "SECRET_EXCLUDED_CARD_TITLE"}))
	otherCard := id(e.must(ownerKey, "POST", "/lists/"+lOther+"/cards", map[string]any{"name": "SECRET_OTHER_PROJECT_TITLE"}))

	// Stale snapshot scenario: card starts on pubBoard (linked into task with old name), is placed on privBoard,
	// unplaced from pubBoard, and renamed so tasks.name holds the old title while cards.name holds the new title.
	movedCard := id(e.must(ownerKey, "POST", "/lists/"+lPub+"/cards", map[string]any{"name": "STALE_SECRET_OLD_TITLE"}))
	e.must(ownerKey, "POST", "/cards/"+movedCard+"/placements", map[string]any{"listId": lPriv})

	tlID := id(e.must(ownerKey, "POST", "/cards/"+pubCard+"/task-lists", map[string]any{"name": "Linked items"}))
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Plain checklist item"})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Visible Public Sibling", "linkedCardId": pubSibling})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "SECRET_EXCLUDED_CARD_TITLE", "linkedCardId": exclCard})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "SECRET_OTHER_PROJECT_TITLE", "linkedCardId": otherCard})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "STALE_SECRET_OLD_TITLE", "linkedCardId": movedCard})

	// Unplace movedCard from pubBoard (leaving it only on privBoard) and rename it.
	e.must(ownerKey, "DELETE", "/cards/"+movedCard+"/placements/"+pubBoard, nil)
	e.must(ownerKey, "PATCH", "/cards/"+movedCard, map[string]any{"name": "STALE_SECRET_NEW_TITLE"})
	// Also rename exclCard to confirm neither old snapshot nor new title leaks.
	e.must(ownerKey, "PATCH", "/cards/"+exclCard, map[string]any{"name": "SECRET_EXCLUDED_RENAMED"})

	pubRes := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{
		"isPublic":    true,
		"publicLevel": "full",
	})
	tok, _ := pubRes["publicToken"].(string)

	code, _, body := getAnon(t, e.ts.URL+"/public/projects/"+tok+"/boards/"+pubBoard+"/cards/"+pubCard, false)
	if code != 200 {
		t.Fatalf("public card sheet got %d, want 200", code)
	}
	for _, want := range []string{"Plain checklist item", "Visible Public Sibling", "Linked card"} {
		if !strings.Contains(body, want) {
			t.Fatalf("public card sheet missing expected text %q", want)
		}
	}
	for _, secret := range []string{
		"SECRET_EXCLUDED_CARD_TITLE",
		"SECRET_EXCLUDED_RENAMED",
		"SECRET_OTHER_PROJECT_TITLE",
		"STALE_SECRET_OLD_TITLE",
		"STALE_SECRET_NEW_TITLE",
	} {
		if strings.Contains(body, secret) {
			t.Fatalf("public card sheet leaked private linked card title %q", secret)
		}
	}
}

func TestPublicProjectStreamSync(t *testing.T) {
	e := newEnv(t)
	ownerKey := e.newUser("pubsync-owner@example.com", "boardUser")

	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Public Sync Project"}))
	e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{
		"isPublic":   true,
		"publicSlug": "pub-sync",
	})

	// Open stream while project has 0 public boards.
	res, ch, cancel := openSSE(t, e.ts.URL+"/p/pub-sync/events", "")
	defer cancel()
	if res.StatusCode != 200 {
		t.Fatalf("public SSE status %d", res.StatusCode)
	}
	waitFrame(t, ch, "ready", 3*time.Second)

	// 1. Create public board (0 -> 1 transition): emits both project.sync and project.activity.
	pubB := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "PubOne", "color": "#3e4fd6"}))
	gotSync, gotActivity := false, false
	dead := time.After(1500 * time.Millisecond)
	for !gotSync || !gotActivity {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("public stream closed on 0->1 board.create")
			}
			switch f.Event {
			case "project.sync":
				var m map[string]string
				_ = json.Unmarshal([]byte(f.Data), &m)
				if m["scope"] != "boards" {
					t.Fatalf("public sync scope=%q, want boards", m["scope"])
				}
				gotSync = true
			case "project.activity":
				var m map[string]any
				_ = json.Unmarshal([]byte(f.Data), &m)
				if m["type"] == "board.created" && m["boardName"] == "PubOne" {
					gotActivity = true
				}
			}
		case <-dead:
			t.Fatalf("timed out on public 0->1 board.create: gotSync=%v gotActivity=%v", gotSync, gotActivity)
		}
	}
	drainProjectFrames(ch, 80*time.Millisecond)

	// 2. Rename and recolor public board -> emits project.sync.
	e.must(ownerKey, "PATCH", "/boards/"+pubB, map[string]any{"name": "PubOne Renamed", "color": "#16a34a"})
	waitProjectSync(t, ch, "boards", 1500*time.Millisecond)
	drainProjectFrames(ch, 80*time.Millisecond)

	// 3. Structural non-toasted action (list create) on public board -> emits project.sync.
	lID := id(e.must(ownerKey, "POST", "/boards/"+pubB+"/lists", map[string]any{"name": "Todo"}))
	waitProjectSync(t, ch, "boards", 1500*time.Millisecond)
	drainProjectFrames(ch, 80*time.Millisecond)

	// 4. Exclude board from public link -> emits project.sync; activity while excluded emits ZERO events.
	e.must(ownerKey, "PATCH", "/boards/"+pubB, map[string]any{"publicExcluded": true})
	waitProjectSync(t, ch, "boards", 1500*time.Millisecond)
	drainProjectFrames(ch, 80*time.Millisecond)

	e.must(ownerKey, "POST", "/lists/"+lID+"/cards", map[string]any{"name": "Hidden While Excluded"})
	assertNoProjectEvents(t, ch, 250*time.Millisecond)

	// Re-include board -> emits project.sync.
	e.must(ownerKey, "PATCH", "/boards/"+pubB, map[string]any{"publicExcluded": false})
	waitProjectSync(t, ch, "boards", 1500*time.Millisecond)
	drainProjectFrames(ch, 80*time.Millisecond)

	// 5. Delete public board -> emits project.sync.
	e.must(ownerKey, "DELETE", "/boards/"+pubB, nil)
	waitProjectSync(t, ch, "boards", 1500*time.Millisecond)
}
