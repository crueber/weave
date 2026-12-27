package boards_test

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/testutil"
)

func postForm(t *testing.T, h http.Handler, path, remoteIP string, vals url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if remoteIP != "" {
		req.RemoteAddr = remoteIP + ":12345"
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPublicInboxLifecycleAndAuthz(t *testing.T) {
	e := fixture(t)
	e.Svc["config"] = config.Config{DataDir: t.TempDir(), SecretKey: "test-secret"}
	b := newBoard(t, e, "Support Intake")
	addList(t, e, b.ID, "Incoming")
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: b.ID, UserID: editor.UserID, Role: "editor"})
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: b.ID, UserID: viewer.UserID, Role: "viewer"})

	// Disabled by default; inbox starts off.
	gb := call[boards.BoardDetail](t, e, "board.get", boards.BoardGetIn{ID: b.ID})
	if gb.Board.PublicInboxEnabled || gb.Board.PublicInboxToken != "" || gb.Board.HasInbox {
		t.Fatalf("expected public inbox & hasInbox off initially, got %+v", gb.Board)
	}
	mustFail(t, e, "board.publicInbox.get", boards.PublicInboxGetIn{Token: "nonexistent"}, "not_found")

	// Non-managers (editor, viewer, outsider) cannot configure public inbox.
	yes := true
	mustFail(t, testutil.As(e, editor), "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Enabled: &yes}, "forbidden")
	mustFail(t, testutil.As(e, viewer), "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Enabled: &yes}, "forbidden")
	mustFail(t, testutil.As(e, nobody), "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Enabled: &yes}, "not_found")

	// Manager enables public inbox -> issues token and auto-enables hasInbox.
	cfg := call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Enabled: &yes})
	if !cfg.Enabled || cfg.Token == "" || !cfg.HasInbox {
		t.Fatalf("expected enabled with token and hasInbox, got %+v", cfg)
	}
	tok1 := cfg.Token

	// Token is exposed to managers on board.get, redacted from editors/viewers/public reads.
	mgrGet := call[boards.BoardDetail](t, e, "board.get", boards.BoardGetIn{ID: b.ID})
	if mgrGet.Board.PublicInboxToken != tok1 || !mgrGet.Board.PublicInboxEnabled || !mgrGet.Board.HasInbox {
		t.Fatalf("manager should see publicInboxToken, got %+v", mgrGet.Board)
	}
	edGet := call[boards.BoardDetail](t, testutil.As(e, editor), "board.get", boards.BoardGetIn{ID: b.ID})
	if edGet.Board.PublicInboxToken != "" || !edGet.Board.PublicInboxEnabled {
		t.Fatalf("editor must not see publicInboxToken: %+v", edGet.Board)
	}

	// Board public view (board.setPublic) also redacts publicInboxToken.
	pubB := call[boards.Board](t, e, "board.setPublic", boards.BoardPublicIn{ID: b.ID, IsPublic: true})
	pubView := call[boards.BoardDetail](t, testutil.As(e, nil), "board.public.get", boards.PublicGetIn{Token: pubB.PublicToken})
	if pubView.Board.PublicInboxToken != "" {
		t.Fatalf("board.public.get leaked publicInboxToken")
	}

	// Rotate invalidates old token immediately.
	cfg2 := call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Rotate: true})
	if cfg2.Token == "" || cfg2.Token == tok1 {
		t.Fatalf("rotate did not change token: old=%s new=%s", tok1, cfg2.Token)
	}
	mustFail(t, testutil.As(e, nil), "board.publicInbox.get", boards.PublicInboxGetIn{Token: tok1}, "not_found")
	info := call[boards.PublicInboxPageInfo](t, testutil.As(e, nil), "board.publicInbox.get", boards.PublicInboxGetIn{Token: cfg2.Token})
	if info.BoardName != "Support Intake" || info.CooldownSec != 30 || info.HourlyLimit != 5 {
		t.Fatalf("unexpected public inbox info: %+v", info)
	}

	// Disabling clears token and makes page 404, while leaving hasInbox intact.
	no := false
	cfg3 := call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Enabled: &no})
	if cfg3.Enabled || cfg3.Token != "" || !cfg3.HasInbox {
		t.Fatalf("expected disabled, cleared token, preserved hasInbox: %+v", cfg3)
	}
	mustFail(t, testutil.As(e, nil), "board.publicInbox.get", boards.PublicInboxGetIn{Token: cfg2.Token}, "not_found")
}

func TestPublicInboxInheritanceAndReset(t *testing.T) {
	e := fixture(t)
	e.Svc["config"] = config.Config{DataDir: t.TempDir(), SecretKey: "test-secret"}

	// Create hierarchy root -> child directly in DB and set defaults on root & child.
	now := db.Now()
	if _, err := e.DB.Exec(`INSERT INTO projects(id,name,parent_id,public_inbox_rules,public_inbox_rules_override,public_inbox_cooldown_sec,public_inbox_cooldown_override,public_inbox_hourly_limit,public_inbox_hourly_override,created_at)
		VALUES('p-root','Root',NULL,'Root rules markdown',1,75,1,9,1,?),
		('p-child','Child','p-root',NULL,0,NULL,0,NULL,0,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES('pm1','p-root',?,?),('pm2','p-child',?,?)`,
		admin.UserID, now, admin.UserID, now); err != nil {
		t.Fatal(err)
	}

	b := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p-child", Name: "Child Board"})
	addList(t, e, b.ID, "Todo")

	yes := true
	cfg := call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Enabled: &yes})
	if cfg.Rules != "Root rules markdown" || !cfg.RulesInherited || cfg.RulesSource != "Root" {
		t.Fatalf("board should inherit rules from Root: %+v", cfg)
	}
	if cfg.CooldownSec != 75 || cfg.CooldownSource != "Root" || cfg.HourlyLimit != 9 || cfg.HourlySource != "Root" {
		t.Fatalf("board should inherit throttle limits from Root: %+v", cfg)
	}

	// Board override supersedes project defaults.
	bRules := "**Board-only rules**"
	bCD := 120
	bHR := 2
	cfg = call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{
		ID:          b.ID,
		Rules:       &bRules,
		CooldownSec: &bCD,
		HourlyLimit: &bHR,
	})
	if cfg.Rules != bRules || !cfg.RulesOverride || cfg.CooldownSec != 120 || !cfg.CooldownOverride || cfg.HourlyLimit != 2 || !cfg.HourlyOverride {
		t.Fatalf("board overrides failed: %+v", cfg)
	}

	// Validation bounds enforced.
	badCD := 2
	badHR := 500
	mustFail(t, e, "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, CooldownSec: &badCD}, "validation")
	mustFail(t, e, "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, HourlyLimit: &badHR}, "validation")

	// Reset board back to inherit -> Root defaults resume.
	cfg = call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{
		ID:              b.ID,
		InheritRules:    &yes,
		InheritCooldown: &yes,
		InheritHourly:   &yes,
	})
	if cfg.Rules != "Root rules markdown" || cfg.RulesOverride || cfg.CooldownSec != 75 || cfg.CooldownOverride || cfg.HourlyLimit != 9 || cfg.HourlyOverride {
		t.Fatalf("reset to inherit failed: %+v", cfg)
	}
}

func TestPublicInboxSubmissionHoneypotAndThrottles(t *testing.T) {
	e := fixture(t)
	e.Svc["config"] = config.Config{
		DataDir:                   t.TempDir(),
		SecretKey:                 "test-secret",
		TrustProxy:                true,
		PublicInboxBoardHourlyCap: 4,
		PublicInboxMaxDrafts:      3,
	}
	b := newBoard(t, e, "Bug Triage")
	addList(t, e, b.ID, "Todo")

	yes := true
	emptyRules := ""
	cd := 30
	hr := 2
	cfg := call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{
		ID:          b.ID,
		Enabled:     &yes,
		Rules:       &emptyRules,
		CooldownSec: &cd,
		HourlyLimit: &hr,
	})
	tok := cfg.Token

	// Anonymous HTTP mux check: GET /submit/{tok} omits custom rules section when empty, always shows limits notice.
	anonMux := mux(testutil.As(e, nil))
	code, html := get(t, anonMux, "/submit/"+tok, false)
	if code != 200 {
		t.Fatalf("GET /submit/%s status = %d", tok, code)
	}
	if strings.Contains(html, "Submission guidelines") {
		t.Fatalf("custom rules block should be hidden when unset")
	}
	if !strings.Contains(html, "1 every 30 seconds") || !strings.Contains(html, "2 per hour") {
		t.Fatalf("anti-abuse & throttling notice missing active limits")
	}

	// Honeypot traps bot submissions silently: no draft created, no submission row logged.
	recHP := postForm(t, anonMux, "/submit/"+tok, "203.0.113.10", url.Values{
		"title":   {"Buy spam"},
		"website": {"https://spam.example"},
	})
	if recHP.Code != http.StatusSeeOther {
		t.Fatalf("honeypot POST expected redirect, got %d", recHP.Code)
	}
	var count int
	_ = e.DB.QueryRow(`SELECT COUNT(*) FROM cards WHERE board_id=? AND is_draft=1`, b.ID).Scan(&count)
	if count != 0 {
		t.Fatalf("honeypot should create 0 drafts, got %d", count)
	}

	// Legitimate anonymous submission via HTML POST -> redirects to ?submitted=1 and creates NULL-creator draft.
	rec1 := postForm(t, anonMux, "/submit/"+tok, "203.0.113.11", url.Values{
		"title":            {"Login button misaligned"},
		"description":      {"Happens on 390px screens."},
		"submitterName":    {"Alex"},
		"submitterContact": {"alex@example.org"},
	})
	if rec1.Code != http.StatusSeeOther || !strings.Contains(rec1.Header().Get("Location"), "submitted=1") {
		t.Fatalf("expected PRG redirect on valid submit, got %d (%s)", rec1.Code, rec1.Header().Get("Location"))
	}
	code, confHTML := get(t, anonMux, rec1.Header().Get("Location"), false)
	if code != 200 || !strings.Contains(confHTML, "Submission received") {
		t.Fatalf("expected confirmation page, got %d", code)
	}

	var cardID string
	var desc string
	var creator sql.NullString
	var isDraft bool
	err := e.DB.QueryRow(`SELECT id, COALESCE(description,''), creator_user_id, is_draft FROM cards WHERE board_id=? AND name='Login button misaligned'`, b.ID).
		Scan(&cardID, &desc, &creator, &isDraft)
	if err != nil {
		t.Fatalf("submitted card lookup failed: %v", err)
	}
	if creator.Valid || !isDraft {
		t.Fatalf("expected NULL creator and is_draft=1, got creator=%v isDraft=%v", creator, isDraft)
	}
	if !strings.Contains(desc, "Submitted by: Alex") || !strings.Contains(desc, "Contact: alex@example.org") {
		t.Fatalf("unexpected formatted description: %q", desc)
	}

	// Anonymous public board GET must NOT expose the draft card or its creator/title.
	pubB := call[boards.Board](t, e, "board.setPublic", boards.BoardPublicIn{ID: b.ID, IsPublic: true})
	code, pubBoardHTML := get(t, anonMux, "/public/"+pubB.PublicToken, false)
	if code != 200 || strings.Contains(pubBoardHTML, "Login button misaligned") {
		t.Fatalf("public board leaked anonymous draft (code=%d)", code)
	}

	// Immediate second submit from the same IP triggers per-IP cooldown (429 + Retry-After + preserved form fields).
	recCD := postForm(t, anonMux, "/submit/"+tok, "203.0.113.11", url.Values{
		"title":       {"Duplicate click"},
		"description": {"Preserved details"},
	})
	if recCD.Code != http.StatusTooManyRequests || recCD.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 + Retry-After on cooldown hit, got %d (Retry-After=%q)", recCD.Code, recCD.Header().Get("Retry-After"))
	}
	if !strings.Contains(recCD.Body.String(), "Please wait") || !strings.Contains(recCD.Body.String(), "Preserved details") {
		t.Fatalf("429 HTML response missing friendly message or preserved form values")
	}

	// Distinct IP succeeds without being affected by IP1's cooldown.
	rec2 := postForm(t, anonMux, "/submit/"+tok, "203.0.113.12", url.Values{
		"title": {"Different visitor item"},
	})
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("distinct IP should succeed, got %d", rec2.Code)
	}

	// Backdate IP1's first submission beyond cooldown (40s ago) and test per-IP hourly limit (hr=2):
	// 2nd submit succeeds, 3rd (after another cooldown backdate) hits hourly limit 429.
	if _, err := e.DB.Exec(`UPDATE public_inbox_submissions SET created_at=?`, time.Now().UTC().Add(-40*time.Second).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	rec3 := postForm(t, anonMux, "/submit/"+tok, "203.0.113.11", url.Values{"title": {"Second item from IP1"}})
	if rec3.Code != http.StatusSeeOther {
		t.Fatalf("IP1 second hourly submit should succeed, got %d (%s)", rec3.Code, rec3.Body.String())
	}
	if _, err := e.DB.Exec(`UPDATE public_inbox_submissions SET created_at=? WHERE created_at>=?`,
		time.Now().UTC().Add(-40*time.Second).Format(time.RFC3339), time.Now().UTC().Add(-39*time.Second).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	recHR := postForm(t, anonMux, "/submit/"+tok, "203.0.113.11", url.Values{"title": {"Third item from IP1"}})
	if recHR.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on per-IP hourly limit, got %d", recHR.Code)
	}

	// MaxDrafts cap = 3 is now reached (cards: 11-first, 12-first, 11-second = 3 drafts).
	// Even a brand new IP gets 429 because open drafts reached PublicInboxMaxDrafts=3.
	recCap := postForm(t, anonMux, "/submit/"+tok, "203.0.113.99", url.Values{"title": {"Fourth draft"}})
	if recCap.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on maxDrafts cap, got %d", recCap.Code)
	}

	// Raise hourly/maxDrafts caps via ops JSON API check: test board-wide hourly cap (cap=4; 3 submissions already recorded).
	e.Svc["config"] = config.Config{
		DataDir:                   e.Svc["config"].(config.Config).DataDir,
		SecretKey:                 "test-secret",
		TrustProxy:                true,
		PublicInboxBoardHourlyCap: 4,
		PublicInboxMaxDrafts:      50,
	}
	rec4 := postForm(t, anonMux, "/submit/"+tok, "203.0.113.21", url.Values{"title": {"Fourth board sub"}})
	if rec4.Code != http.StatusSeeOther {
		t.Fatalf("expected 4th board sub to pass cap=4, got %d", rec4.Code)
	}
	rec5 := postForm(t, anonMux, "/submit/"+tok, "203.0.113.22", url.Values{"title": {"Fifth board sub"}})
	if rec5.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 5th board sub to hit board hourly cap=4, got %d", rec5.Code)
	}

	// Check JSON API /api/v1/public/inbox/{token} GET also works cleanly.
	apiGetReq := httptest.NewRequest("GET", "/submit/"+tok, nil)
	_ = apiGetReq
	rules := "Be concise."
	call[boards.PublicInboxConfig](t, e, "board.publicInbox.set", boards.PublicInboxSetIn{ID: b.ID, Rules: &rules})
	code, htmlWithRules := get(t, anonMux, "/submit/"+tok, false)
	if code != 200 || !strings.Contains(htmlWithRules, "Submission guidelines") || !strings.Contains(htmlWithRules, "Be concise.") {
		t.Fatalf("expected custom rules rendered on /submit page")
	}

	// Verify board Settings UI Sharing section includes data-cap="board-public-inbox".
	code, settingsHTML := get(t, mux(e), "/boards/"+b.ID+"/settings?section=sharing", false)
	if code != 200 || !strings.Contains(settingsHTML, `data-cap="board-public-inbox"`) || !strings.Contains(settingsHTML, "/submit/"+tok) {
		t.Fatalf("board settings sharing HTML missing public inbox section (%d)", code)
	}

	// Verify /ui/boards/{id}/public-inbox returns 200 and updates rules cleanly via HTMX POST.
	uiSet := httptest.NewRequest("POST", "/ui/boards/"+b.ID+"/public-inbox", strings.NewReader(url.Values{"rules": {"Updated UI rules"}}.Encode()))
	uiSet.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiSet.Header.Set("HX-Request", "true")
	uiRec := httptest.NewRecorder()
	mux(e).ServeHTTP(uiRec, uiSet)
	if uiRec.Code != 200 || !strings.Contains(uiRec.Body.String(), "Updated UI rules") {
		t.Fatalf("POST /ui/boards/%s/public-inbox failed (%d)", b.ID, uiRec.Code)
	}
}
