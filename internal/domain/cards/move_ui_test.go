package cards

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

func TestCardOptionsListColors(t *testing.T) {
	f := seed(t)
	mustExec(t, f.e, `UPDATE lists SET color='#3a9bdc' WHERE id=?`, f.todo)
	mustExec(t, f.e, `UPDATE lists SET color='#2f9e6a' WHERE id=?`, f.closed)
	c := f.card(t, f.todo, "Colored column card")

	opts := call[Options](t, f.e, "card.options", OptionsIn{ID: c.ID})
	if opts.ListColor != "#3a9bdc" {
		t.Fatalf("ListColor = %q, want #3a9bdc", opts.ListColor)
	}
	seen := map[string]string{}
	for _, l := range opts.Lists {
		seen[l.ID] = l.Color
	}
	if seen[f.todo] != "#3a9bdc" || seen[f.closed] != "#2f9e6a" || seen[f.doing] != "" {
		t.Fatalf("unexpected list colors: %+v", seen)
	}
}

func TestCardModalMoveControlsAndStates(t *testing.T) {
	f := seed(t)
	mustExec(t, f.e, `UPDATE lists SET color='#3a9bdc' WHERE id=?`, f.todo)
	mustExec(t, f.e, `UPDATE lists SET color='#2f9e6a' WHERE id=?`, f.closed)
	c := f.card(t, f.todo, "Move UX card")
	m := mount(f, f.e)

	// First column (todo): header data-open-pop="list", single data-pop="list", rail data-prop="list",
	// prev disabled, next targets doing, closed column carries closes tag, no filter (<=6 lists).
	w := do(m, "GET", "/ui/cards/"+c.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("modal GET %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if got := strings.Count(body, `data-pop="list"`); got != 1 {
		t.Fatalf("expected exactly 1 data-pop=\"list\", got %d", got)
	}
	for _, want := range []string{
		`class="cm-list-btn" data-open-pop="list"`,
		`data-prop="list"`,
		`style="--list-color:#3a9bdc"`,
		`class="cm-opt-closed">closes</span>`,
		`class="cm-other-boards"`,
		`data-move-prev disabled`,
		`data-move-next hx-post="/ui/cards/` + c.ID + `/move" hx-vals='{"listId":"` + f.doing + `","_part":"modal"}'`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("first-column modal missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, `placeholder="Find a column"`) {
		t.Error("filter input should not render when <=6 lists")
	}

	// Middle column (doing): both prev (todo) and next (closed) enabled.
	w = do(m, "POST", "/ui/cards/"+c.ID+"/move", url.Values{"listId": {f.doing}, "_part": {"modal"}, "board": {f.board}})
	if w.Code != http.StatusOK {
		t.Fatalf("move to doing %d: %s", w.Code, w.Body.String())
	}
	body = w.Body.String()
	if !strings.Contains(body, `data-move-prev hx-post="/ui/cards/`+c.ID+`/move" hx-vals='{"listId":"`+f.todo+`","_part":"modal"}'`) {
		t.Errorf("middle-column prev button missing or wrong target: %s", body)
	}
	if !strings.Contains(body, `data-move-next hx-post="/ui/cards/`+c.ID+`/move" hx-vals='{"listId":"`+f.closed+`","_part":"modal"}'`) {
		t.Errorf("middle-column next button missing or wrong target: %s", body)
	}

	// Last column (closed): prev enabled (doing), next disabled.
	w = do(m, "POST", "/ui/cards/"+c.ID+"/move", url.Values{"listId": {f.closed}, "_part": {"modal"}, "board": {f.board}})
	if w.Code != http.StatusOK {
		t.Fatalf("move to closed %d: %s", w.Code, w.Body.String())
	}
	body = w.Body.String()
	if !strings.Contains(body, `data-move-prev hx-post="/ui/cards/`+c.ID+`/move" hx-vals='{"listId":"`+f.doing+`","_part":"modal"}'`) {
		t.Errorf("last-column prev button missing: %s", body)
	}
	if !strings.Contains(body, `data-move-next disabled`) {
		t.Errorf("last-column next button should be disabled: %s", body)
	}

	// Archive column: card can still move via popover, both prev and next are disabled.
	w = do(m, "POST", "/ui/cards/"+c.ID+"/move", url.Values{"listId": {f.arch}, "_part": {"modal"}, "board": {f.board}})
	if w.Code != http.StatusOK {
		t.Fatalf("move to archive %d: %s", w.Code, w.Body.String())
	}
	body = w.Body.String()
	if !strings.Contains(body, `data-move-prev disabled`) || !strings.Contains(body, `data-move-next disabled`) {
		t.Errorf("archive-column step buttons should both be disabled: %s", body)
	}

	// More than 6 lists triggers filter input inside [data-pop="list"].
	for i, id := range []string{"l-extra1", "l-extra2", "l-extra3"} {
		mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES(?,?,'active',?,?,?)`, id, f.board, float64(10+i), id, db.Now())
	}
	w = do(m, "GET", "/ui/cards/"+c.ID, nil)
	if !strings.Contains(w.Body.String(), `placeholder="Find a column"`) {
		t.Error("expected column filter input when >6 lists")
	}
}

func TestCardModalCrossBoardMoveRerendersDestinationBoard(t *testing.T) {
	f := seed(t)
	now := db.Now()
	// Add a 3rd board b3 where the card is homed, and also place the card on b1 so b3 is home while moving b1 -> b2.
	mustExec(t, f.e, `INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b3',?,3,'Board Three',?)`, f.proj, now)
	mustExec(t, f.e, `INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES('m-ed-b3','b3',?,'editor',?)`, f.ed, now)
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l-b3','b3','active',1,'Three Col',?)`, now)

	c := f.card(t, "l-b3", "Cross-board card")
	_, err := ops.CallMap(f.e, "card.place", map[string]any{"id": c.ID, "boardId": f.board, "listId": f.todo})
	if err != nil {
		t.Fatalf("place on b1: %v", err)
	}

	m := mount(f, f.e)
	// Move the b1 placement onto b2 while the sheet's form sends board=b1.
	w := do(m, "POST", "/ui/cards/"+c.ID+"/move", url.Values{
		"listId": {f.list2},
		"_part":  {"modal"},
		"board":  {f.board},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("cross-board modal move %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `data-board="`+f.board2+`"`) {
		t.Fatalf("cross-board move must re-render on destination board %q, got:\n%.500s", f.board2, body)
	}
	if !strings.Contains(body, f.list2) {
		t.Errorf("re-rendered modal missing destination list %q", f.list2)
	}
	// On b2 (which has only 1 column l-b2), step prev/next buttons must not be rendered.
	if strings.Contains(body, `data-move-prev`) || strings.Contains(body, `data-move-next`) {
		t.Error("single-column board should not render step prev/next buttons")
	}
}

func TestCardModalMoveControlsOmittedWhenNotMovable(t *testing.T) {
	f := seed(t)
	now := db.Now()
	c := f.card(t, f.todo, "Normal card")

	assertNoMove := func(name, body string) {
		t.Helper()
		for _, bad := range []string{`data-pop="list"`, `data-open-pop="list"`, `data-move-prev`, `data-move-next`} {
			if strings.Contains(body, bad) {
				t.Errorf("%s should not render %s", name, bad)
			}
		}
	}

	// Viewer on b1: sees read-only .cm-list-ro and .cm-val-ro.
	w := do(mount(f, f.viewer), "GET", "/ui/cards/"+c.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("viewer GET %d", w.Code)
	}
	assertNoMove("viewer", w.Body.String())
	if !strings.Contains(w.Body.String(), `class="cm-list-ro"`) || !strings.Contains(w.Body.String(), `class="cm-val-ro"`) {
		t.Error("viewer missing read-only list indicators")
	}

	// Draft card: no rail Column row, shows Inbox.
	mustExec(t, f.e, `UPDATE boards SET has_inbox=1 WHERE id=?`, f.board)
	draft, err := ops.Typed[Card](f.e, "card.draft.create", DraftCreateIn{BoardID: f.board, Name: "Draft card"})
	if err != nil {
		t.Fatal(err)
	}
	mEd := mount(f, f.e)
	w = do(mEd, "GET", "/ui/cards/"+draft.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("draft GET %d", w.Code)
	}
	assertNoMove("draft", w.Body.String())
	if strings.Contains(w.Body.String(), `data-prop="list"`) {
		t.Error("draft should not render data-prop=\"list\"")
	}
	if !strings.Contains(w.Body.String(), `<span class="cm-list-ro">Inbox</span>`) {
		t.Error("draft should render Inbox crumb")
	}

	// Template card: no rail Column row, no move controls.
	tmpl, err := ops.Typed[Card](f.e, "card.template.save", TemplateSaveIn{ID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	w = do(mEd, "GET", "/ui/cards/"+tmpl.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("template GET %d", w.Code)
	}
	assertNoMove("template", w.Body.String())
	if strings.Contains(w.Body.String(), `data-prop="list"`) {
		t.Error("template should not render data-prop=\"list\"")
	}

	// Read-only placement on b2 while editor on b1.
	_, err = ops.CallMap(f.e, "card.place", map[string]any{"id": c.ID, "boardId": f.board2, "listId": f.list2})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.e, `INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES('m-vw-b2','b2',?,'viewer',?)`, f.vw, now)
	mustExec(t, f.e, `UPDATE board_memberships SET role='editor' WHERE id='m-vw'`) // viewer on b2, editor on b1
	w = do(mount(f, f.viewer), "GET", "/ui/cards/"+c.ID+"?board="+f.board2, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("read-only board GET %d", w.Code)
	}
	assertNoMove("read-only board", w.Body.String())
	if !strings.Contains(w.Body.String(), `data-board="`+f.board2+`"`) || !strings.Contains(w.Body.String(), `class="cm-val-ro"`) {
		t.Error("read-only board context missing expected read-only state")
	}
}
