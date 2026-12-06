package cards

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func TestStartDateCRUDAndValidation(t *testing.T) {
	f := seed(t)

	// Date-only startDate stays floating YYYY-MM-DD; same day as timestamped dueDate succeeds.
	c := call[Card](t, f.e, "card.create", CreateIn{
		ListID:    f.todo,
		Name:      "Sprint kickoff",
		StartDate: "2026-11-12",
		DueDate:   "2026-11-12T17:00:00Z",
	})
	if c.StartDate == nil || *c.StartDate != "2026-11-12" {
		t.Fatalf("startDate = %v, want 2026-11-12", c.StartDate)
	}
	if c.DueDate == nil || *c.DueDate != "2026-11-12T17:00:00Z" {
		t.Fatalf("dueDate = %v", c.DueDate)
	}

	// Start date strictly after due date fails at create.
	if _, err := ops.Typed[Card](f.e, "card.create", CreateIn{
		ListID:    f.todo,
		Name:      "Invalid order",
		StartDate: "2026-11-13",
		DueDate:   "2026-11-12T17:00:00Z",
	}); err == nil || err.(*ops.Error).Code != "validation" {
		t.Fatalf("expected validation error on create start > due, got %v", err)
	}

	// Timestamped startDate normalizes to RFC3339 UTC; timestamp after dueDate fails.
	if _, err := ops.Typed[Card](f.e, "card.start.set", StartIn{ID: c.ID, StartDate: "2026-11-12T18:00"}); err == nil || err.(*ops.Error).Code != "validation" {
		t.Fatalf("expected validation error on timestamp start > due, got %v", err)
	}
	c = call[Card](t, f.e, "card.start.set", StartIn{ID: c.ID, StartDate: "2026-11-10T09:30"})
	if c.StartDate == nil || *c.StartDate != "2026-11-10T09:30:00Z" {
		t.Fatalf("normalized startDate = %v", c.StartDate)
	}

	// Moving dueDate before existing startDate fails.
	badDue := "2026-11-09"
	if _, err := ops.Typed[Card](f.e, "card.update", UpdateIn{ID: c.ID, DueDate: &badDue}); err == nil || err.(*ops.Error).Code != "validation" {
		t.Fatalf("expected validation error when moving dueDate before startDate, got %v", err)
	}

	// Clearing startDate via card.start.set works and records changed=["startDate"] in actions.
	c = call[Card](t, f.e, "card.start.set", StartIn{ID: c.ID, StartDate: ""})
	if c.StartDate != nil {
		t.Fatalf("cleared startDate = %v, want nil", *c.StartDate)
	}
	var data string
	if err := f.e.DB.QueryRow(`SELECT data FROM actions WHERE card_id=? AND type='cardUpdate' ORDER BY id DESC LIMIT 1`, c.ID).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data, `"startDate"`) {
		t.Fatalf("expected startDate in cardUpdate changed data, got %s", data)
	}

	// Setting startDate via card.update on a card without dueDate.
	sd := "2026-11-05"
	c = call[Card](t, f.e, "card.update", UpdateIn{ID: c.ID, StartDate: &sd})
	if c.StartDate == nil || *c.StartDate != "2026-11-05" {
		t.Fatalf("updated startDate = %v", c.StartDate)
	}

	// Duplicate preserves startDate.
	dup := call[Card](t, f.e, "card.duplicate", DuplicateIn{ID: c.ID})
	if dup.StartDate == nil || *dup.StartDate != "2026-11-05" {
		t.Fatalf("duplicated startDate = %v", dup.StartDate)
	}

	// snapshotsOn includes startDate.
	snaps := snapshotsOn(f.e, f.board, []string{c.ID})
	if len(snaps) != 1 || snaps[0].StartDate == nil || *snaps[0].StartDate != "2026-11-05" {
		t.Fatalf("snapshot startDate = %+v", snaps)
	}

	// Viewer cannot set startDate.
	if _, err := ops.Typed[Card](f.viewer, "card.start.set", StartIn{ID: c.ID, StartDate: "2026-11-01"}); err == nil || err.(*ops.Error).Status != 403 {
		t.Fatalf("viewer start.set = %v", err)
	}
}

func TestStartDateRecurrenceAndShareAndPublic(t *testing.T) {
	f := seed(t)

	// Recurrence shifts date-only startDate by the same interval, keeping YYYY-MM-DD format.
	c1 := call[Card](t, f.e, "card.create", CreateIn{
		ListID:    f.todo,
		Name:      "Weekly report",
		StartDate: "2026-11-02",
		DueDate:   "2026-11-05T17:00:00Z",
	})
	call[Card](t, f.e, "card.recurrence.set", RecurrenceIn{ID: c1.ID, Recurrence: `{"freq":"weekly","interval":1}`})
	nextID, err := spawnNextAt(f.e, c1.ID, time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("spawnNextAt: %v", err)
	}
	nextCard := call[Card](t, f.e, "card.get", GetIn{ID: nextID})
	if nextCard.StartDate == nil || *nextCard.StartDate != "2026-11-09" {
		t.Fatalf("recurrence date-only startDate = %v, want 2026-11-09", nextCard.StartDate)
	}
	if nextCard.DueDate == nil || *nextCard.DueDate != "2026-11-12T17:00:00Z" {
		t.Fatalf("recurrence dueDate = %v, want 2026-11-12T17:00:00Z", nextCard.DueDate)
	}

	// Timestamped startDate preserves RFC3339 format when recurring.
	c2 := call[Card](t, f.e, "card.create", CreateIn{
		ListID:    f.todo,
		Name:      "Daily sync",
		StartDate: "2026-11-02T09:00:00Z",
		DueDate:   "2026-11-02T10:00:00Z",
	})
	call[Card](t, f.e, "card.recurrence.set", RecurrenceIn{ID: c2.ID, Recurrence: `{"freq":"daily","interval":2}`})
	next2ID, err := spawnNextAt(f.e, c2.ID, time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("spawnNextAt c2: %v", err)
	}
	next2 := call[Card](t, f.e, "card.get", GetIn{ID: next2ID})
	if next2.StartDate == nil || *next2.StartDate != "2026-11-04T09:00:00Z" {
		t.Fatalf("recurrence timestamp startDate = %v, want 2026-11-04T09:00:00Z", next2.StartDate)
	}

	// Share view includes startDate and renders Starts label.
	sh := call[ShareOut](t, f.e, "card.share.create", IDIn{ID: c1.ID})
	anon := testutil.As(f.e, nil)
	sv := call[SharedCard](t, anon, "card.share.view", ShareViewIn{Token: sh.Token})
	if sv.StartDate == nil || *sv.StartDate != "2026-11-02" {
		t.Fatalf("shared card startDate = %v", sv.StartDate)
	}
	mux := mount(f, f.e)
	w := do(mux, "GET", "/share/"+sh.Token, nil, "X-Anon", "1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Starts Nov 2, 2026") {
		t.Fatalf("share HTML (%d): %s", w.Code, w.Body.String())
	}

	// Public project card sheet renders Starts label.
	mustExec(t, f.e, `UPDATE projects SET is_public=1, public_token='pubtok1', public_level='full' WHERE id=?`, f.proj)
	w = do(mux, "GET", "/public/projects/pubtok1/boards/"+f.board+"/cards/"+c1.ID, nil, "X-Anon", "1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `<span class="pub-meta-lbl">Starts</span><span class="pub-meta-val">Nov 2, 2026</span>`) {
		t.Fatalf("public card sheet (%d): %s", w.Code, w.Body.String())
	}
}

func TestStartDateCalendarsAndUI(t *testing.T) {
	f := seed(t)
	loc, _ := time.LoadLocation("America/Chicago")

	// buildCalTiming populates StartLabel and TitleTip when startDate is set.
	tip := buildCalTiming(false, false, "2026-11-10", "2026-11-15", "", "2026-11-12", loc, "Board", "Launch")
	if tip.StartLabel != "Tue, Nov 10" || !strings.Contains(tip.TitleTip, "Starts Tue, Nov 10") {
		t.Fatalf("buildCalTiming = %+v", tip)
	}

	// Card with only startDate plots on startDate in board & project calendars and is NOT in Unscheduled.
	cStartOnly := call[Card](t, f.e, "card.create", CreateIn{
		ListID:    f.todo,
		Name:      "Start Only",
		StartDate: "2026-11-10",
	})
	cBoth := call[Card](t, f.e, "card.create", CreateIn{
		ListID:    f.todo,
		Name:      "Start And Due",
		StartDate: "2026-11-08",
		DueDate:   "2026-11-14",
	})
	cNone := call[Card](t, f.e, "card.create", CreateIn{
		ListID: f.todo,
		Name:   "No Dates",
	})

	bcal := call[CalendarOut](t, f.e, "card.calendar", CalendarIn{BoardID: f.board, Month: "2026-11"})
	byID := map[string]CalendarCard{}
	for _, c := range bcal.Cards {
		byID[c.ID] = c
	}
	if byID[cStartOnly.ID].CalendarDate != "2026-11-10" || byID[cStartOnly.ID].StartDate != "2026-11-10" {
		t.Fatalf("board cal start-only = %+v", byID[cStartOnly.ID])
	}
	if byID[cBoth.ID].CalendarDate != "2026-11-14T00:00:00Z" || byID[cBoth.ID].StartDate != "2026-11-08" {
		t.Fatalf("board cal both = %+v", byID[cBoth.ID])
	}
	if len(bcal.Unscheduled) != 1 || bcal.Unscheduled[0].ID != cNone.ID {
		t.Fatalf("board cal unscheduled = %+v, want only %s", bcal.Unscheduled, cNone.ID)
	}

	pcal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: f.proj, Month: "2026-11"})
	pByID := map[string]ProjectCalCard{}
	for _, c := range pcal.Cards {
		pByID[c.ID] = c
	}
	if pByID[cStartOnly.ID].CalendarDate != "2026-11-10" || pByID[cStartOnly.ID].StartDate != "2026-11-10" {
		t.Fatalf("project cal start-only = %+v", pByID[cStartOnly.ID])
	}
	if len(pcal.Unscheduled) != 1 || pcal.Unscheduled[0].ID != cNone.ID {
		t.Fatalf("project cal unscheduled = %+v, want only %s", pcal.Unscheduled, cNone.ID)
	}

	// Board & project calendar HTML include data-tip-start and Day view Shows Starts label.
	mux := mount(f, f.e)
	for _, path := range []string{
		"/boards/" + f.board + "/calendar?month=2026-11",
		"/projects/" + f.proj + "/calendar?month=2026-11",
	} {
		w := do(mux, "GET", path, nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `data-tip-start="Tue, Nov 10"`) {
			t.Fatalf("GET %s missing data-tip-start (%d)", path, w.Code)
		}
	}
	w := do(mux, "GET", "/boards/"+f.board+"/calendar?view=day&date=2026-11-10", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Starts Tue, Nov 10") {
		t.Fatalf("board day view missing Starts label (%d): %s", w.Code, w.Body.String())
	}

	// Card modal renders start chip, start property, and presets; POST /ui/cards/{id}/start updates and clears.
	w = do(mux, "GET", "/ui/cards/"+cStartOnly.ID, nil)
	body := w.Body.String()
	for _, want := range []string{
		`cm-start-chip`,
		`Starts Nov 10, 2026`,
		`data-prop="start"`,
		`data-start-preset="0"`,
		`action` + ``, // form uses hx-post
		`/ui/cards/` + cStartOnly.ID + `/start`,
	} {
		if want == "action" {
			continue
		}
		if !strings.Contains(body, want) {
			t.Errorf("modal missing %q", want)
		}
	}
	w = do(mux, "POST", "/ui/cards/"+cNone.ID+"/start", url.Values{"startDate": {"2026-11-20"}})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Starts Nov 20, 2026") {
		t.Fatalf("POST /ui/cards/{id}/start set (%d): %s", w.Code, w.Body.String())
	}
	w = do(mux, "POST", "/ui/cards/"+cNone.ID+"/start", url.Values{"startDate": {""}, "_part": {"none"}})
	if w.Code != 204 {
		t.Fatalf("POST /ui/cards/{id}/start clear = %d, want 204", w.Code)
	}
	// Avoid unused import warning if boards wasn't used elsewhere in this file.
	_ = boards.Board{}
	_ = db.Now()
}
