package boards_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func post(m http.Handler, path string, vals url.Values, htmx bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(vals.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if htmx {
		r.Header.Set("HX-Request", "true")
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	return w
}

func TestQuickAddCards(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "Quick")
	l := addList(t, e, b.ID, "Todo")
	m := mux(e)
	path := "/ui/lists/" + l.ID + "/cards/quick"

	// several pasted lines create several cards, in order, and return only tiles
	w := post(m, path, url.Values{"name": {"alpha\nbeta\r\n\n- gamma  "}}, true)
	if w.Code != 200 {
		t.Fatalf("quick add: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Count(body, `<article class="boards-tile`) != 3 {
		t.Errorf("want 3 tiles, got body %s", body)
	}
	if w.Header().Get("HX-Retarget") != "" || strings.Contains(body, "card-modal") {
		t.Error("quick add must never retarget to or render the card modal")
	}
	if !strings.Contains(w.Header().Get("HX-Trigger"), "boards:added") {
		t.Errorf("missing boards:added trigger: %q", w.Header().Get("HX-Trigger"))
	}
	if strings.Contains(body, "<html") || strings.Contains(body, "boards-shell") {
		t.Error("response must be a fragment")
	}
	if got := strings.Join(cardNames(t, e, l.ID), ","); got != "alpha,beta,gamma" {
		t.Fatalf("order: %s", got)
	}

	// add to top keeps the pasted order above the existing cards
	w = post(m, path, url.Values{"name": {"top1\ntop2"}, "top": {"1"}}, true)
	if w.Code != 200 {
		t.Fatalf("top add: %d %s", w.Code, w.Body.String())
	}
	if got := strings.Join(cardNames(t, e, l.ID), ","); got != "top1,top2,alpha,beta,gamma" {
		t.Fatalf("top order: %s", got)
	}

	// empty input does nothing; plain form posts bounce back to the board
	if w = post(m, path, url.Values{"name": {"  \n "}}, true); w.Code != 204 {
		t.Errorf("empty: %d", w.Code)
	}
	if w = post(m, path, url.Values{"name": {"plain"}}, false); w.Code != 303 || w.Header().Get("Location") != "/boards/"+b.ID {
		t.Errorf("no-js post: %d %s", w.Code, w.Header().Get("Location"))
	}

	// viewers cannot add; unknown lists 404
	if w = post(mux(testutil.As(e, viewer)), path, url.Values{"name": {"x"}}, true); w.Code != 404 && w.Code != 403 {
		t.Errorf("viewer add: %d", w.Code)
	}
	if w = post(m, "/ui/lists/nope/cards/quick", url.Values{"name": {"x"}}, true); w.Code != 404 {
		t.Errorf("unknown list: %d", w.Code)
	}
}

func TestQuickAddLists(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "QuickLists")
	m := mux(e)
	path := "/ui/boards/" + b.ID + "/lists/quick"
	w := post(m, path, url.Values{"name": {"One\nTwo"}}, true)
	if w.Code != 200 {
		t.Fatalf("quick lists: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Count(body, `class="boards-col"`) != 2 || strings.Index(body, "One") > strings.Index(body, "Two") {
		t.Errorf("columns: %s", body)
	}
	if !strings.Contains(body, `data-composer="card"`) || !strings.Contains(body, "This list is empty") {
		t.Error("new columns should carry their add-card composer and empty hint")
	}
	if strings.Contains(body, "boards-shell") || strings.Contains(body, `data-composer="list"`) {
		t.Error("response must only contain the new columns")
	}
	if w = post(m, path, url.Values{"name": {""}}, true); w.Code != 204 {
		t.Errorf("empty: %d", w.Code)
	}
	if w = post(m, path, url.Values{"name": {"Three"}}, false); w.Code != 303 {
		t.Errorf("no-js: %d", w.Code)
	}
}

func TestQuickTileEdit(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "QuickEdit")
	l := addList(t, e, b.ID, "Todo")
	lab := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Bug", Color: "berry-red"})
	addCard(t, e, b.ID, l.ID, "q1", "Old name", 1, "")
	m := mux(e)

	if _, body := get(t, m, "/ui/cards/q1/tile", true); !strings.Contains(body, `id="tile-q1"`) || !strings.Contains(body, "Old name") {
		t.Errorf("tile fragment: %s", body)
	}
	if _, body := get(t, m, "/ui/cards/q1/quick", true); !strings.Contains(body, "boards-quick") || !strings.Contains(body, "Bug") {
		t.Errorf("quick popover: %s", body)
	}
	// the popover must not carry data-quick: the board's click handler treats that as the pencil trigger and would
	// preventDefault every Save/Open-card click inside it.
	if _, body := get(t, m, "/ui/cards/q1/quick", true); !strings.Contains(body, `data-quick-card="q1"`) || strings.Contains(body, `data-quick="`) {
		t.Errorf("quick popover must not reuse the trigger attribute: %s", body)
	}
	// rename returns the refreshed tile out-of-band and asks to close the popover
	w := post(m, "/ui/cards/q1/quick", url.Values{"name": {"New name"}}, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "New name") || !strings.Contains(w.Body.String(), `hx-swap-oob`) || !strings.Contains(w.Header().Get("HX-Trigger"), "boards:closepop") {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}
	if w = post(m, "/ui/cards/q1/quick", url.Values{"name": {" "}}, true); w.Code != 400 && w.Code != 422 {
		t.Errorf("blank rename: %d", w.Code)
	}
	// label toggle
	w = post(m, "/ui/cards/q1/quick/label", url.Values{"labelId": {lab.ID}, "on": {"1"}}, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "is-on") {
		t.Fatalf("label on: %d %s", w.Code, w.Body.String())
	}
	var n int
	_ = e.DB.QueryRow(`SELECT COUNT(*) FROM card_labels WHERE card_id='q1'`).Scan(&n)
	if n != 1 {
		t.Errorf("label not applied")
	}
	w = post(m, "/ui/cards/q1/quick/label", url.Values{"labelId": {lab.ID}, "on": {"0"}}, true)
	_ = e.DB.QueryRow(`SELECT COUNT(*) FROM card_labels WHERE card_id='q1'`).Scan(&n)
	if w.Code != 200 || n != 0 {
		t.Errorf("label off: %d %d", w.Code, n)
	}
	// archive offers an undo that restores the card to its list
	w = post(m, "/ui/cards/q1/quick/archive", url.Values{}, true)
	if w.Code != 204 || !strings.Contains(w.Header().Get("HX-Trigger"), "boards:undo") {
		t.Fatalf("archive: %d %q", w.Code, w.Header().Get("HX-Trigger"))
	}
	if got := cardNames(t, e, l.ID); len(got) != 0 {
		t.Fatalf("card still in list: %v", got)
	}
	if w = post(m, "/ui/cards/q1/quick/restore", url.Values{}, true); w.Code != 204 {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if got := cardNames(t, e, l.ID); len(got) != 1 {
		t.Fatalf("card not restored: %v", got)
	}
}

func TestQuickAndKPickLabelGroupsCollapse(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "GroupedQuick")
	l := addList(t, e, b.ID, "Todo")
	gTypes := call[boards.LabelGroup](t, e, "labelgroup.create", boards.GroupCreateIn{BoardID: b.ID, Name: "Types", SingleSelect: true})
	lBug := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Bug", Color: "berry-red", Icon: "bug", GroupID: gTypes.ID})
	call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Feature", Color: "blue", Icon: "sparkle", GroupID: gTypes.ID})
	addCard(t, e, b.ID, l.ID, "c-grp", "Card", 1, "")
	m := mux(e)

	// Initially unset: quick edit shows both options and is NOT collapsed.
	_, qOpen := get(t, m, "/ui/cards/c-grp/quick", true)
	if !strings.Contains(qOpen, "Bug") || !strings.Contains(qOpen, "Feature") || strings.Contains(qOpen, "is-collapsed") {
		t.Fatalf("expected expanded quick edit options before select: %s", qOpen)
	}

	// Select Bug -> quick edit collapses Types down to Bug only, with deselection affordance.
	w := post(m, "/ui/cards/c-grp/quick/label", url.Values{"labelId": {lBug.ID}, "on": {"1"}}, true)
	if w.Code != 200 {
		t.Fatalf("quick select failed: %d", w.Code)
	}
	qCollapsed := w.Body.String()
	if !strings.Contains(qCollapsed, "is-collapsed") || !strings.Contains(qCollapsed, "Bug") || strings.Contains(qCollapsed, "Feature") {
		t.Fatalf("expected collapsed single-select group hiding Feature: %s", qCollapsed)
	}

	// Keyboard L picker also marks group collapsed, keeping unselected siblings hidden with data-collapsed-opt="1" for filter search.
	_, kCollapsed := get(t, m, "/ui/cards/c-grp/quick/labels", true)
	if !strings.Contains(kCollapsed, "is-collapsed") || !strings.Contains(kCollapsed, `data-collapsed-opt="1" hidden`) {
		t.Fatalf("expected collapsed sibling in kpick DOM for filtering: %s", kCollapsed)
	}

	// Deselect Bug -> re-opens all options in Types.
	w = post(m, "/ui/cards/c-grp/quick/label", url.Values{"labelId": {lBug.ID}, "on": {"0"}}, true)
	qReopened := w.Body.String()
	if strings.Contains(qReopened, "is-collapsed") || !strings.Contains(qReopened, "Bug") || !strings.Contains(qReopened, "Feature") {
		t.Fatalf("expected deselect to re-open group options: %s", qReopened)
	}
}

func TestTileFragmentMetadataAndPrivacy(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "TileMeta")
	l := addList(t, e, b.ID, "Todo")
	lab1 := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Bug", Color: "berry-red"})
	lab2 := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Ops", Color: "blue"})
	addCard(t, e, b.ID, l.ID, "blocker", "Blocker", 100, "")
	addCard(t, e, b.ID, l.ID, "target", "Target", 65536.5, "")

	if _, err := e.DB.Exec(`INSERT INTO card_labels(card_id,label_id) VALUES('target',?),('target',?)`, lab1.ID, lab2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`INSERT INTO card_links(id,src_card_id,dst_card_id,type,created_at) VALUES('cl1','target','blocker','depends_on','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`INSERT INTO users(id,email,name,role,public_name_mode,created_at) VALUES('alice','alice@x.io','Alice','boardUser','anonymous','2026-01-01T00:00:00Z'),('outsider','out@x.io','Outsider','boardUser','default','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES('bm-a',?,'alice','editor','2026-01-01T00:00:00Z')`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`INSERT INTO card_memberships(card_id,user_id) VALUES('target','alice')`); err != nil {
		t.Fatal(err)
	}

	m := mux(e)
	code, body := get(t, m, "/ui/cards/target/tile", true)
	if code != 200 {
		t.Fatalf("member tile status = %d", code)
	}
	for _, want := range []string{
		`data-list="` + l.ID + `"`,
		`data-pos="65536.5"`,
		`data-blocked="1"`,
		`data-labels="` + lab1.ID + ` ` + lab2.ID + `"`,
		`Alice`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("member tile missing %s:\n%s", want, body)
		}
	}

	// Signed-in non-member viewing a public board must get applyPublicPrivacy redaction on /tile.
	call[boards.Board](t, e, "board.setPublic", boards.BoardPublicIn{ID: b.ID, IsPublic: true})
	outEnv := testutil.As(e, &ops.Principal{UserID: "outsider", Role: "boardUser", Name: "Outsider"})
	om := mux(outEnv)
	ocode, obody := get(t, om, "/ui/cards/target/tile", true)
	if ocode != 200 {
		t.Fatalf("public outsider tile status = %d", ocode)
	}
	if strings.Contains(obody, "Alice") || !strings.Contains(obody, "Anonymous") {
		t.Errorf("outsider tile leaked non-redacted member name:\n%s", obody)
	}
	if strings.Contains(obody, `data-blocked="1"`) {
		t.Errorf("outsider tile leaked data-blocked:\n%s", obody)
	}

	// Archived cards return 404 from /tile so client patcher removes them cleanly.
	var archID string
	if err := e.DB.QueryRow(`SELECT id FROM lists WHERE board_id=? AND type='archive'`, b.ID).Scan(&archID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`UPDATE card_placements SET list_id=?,is_home=1 WHERE card_id='target' AND board_id=?`, archID, b.ID); err != nil {
		t.Fatal(err)
	}
	acode, _ := get(t, m, "/ui/cards/target/tile", true)
	if acode != 404 {
		t.Errorf("archived tile status = %d, want 404", acode)
	}
}
