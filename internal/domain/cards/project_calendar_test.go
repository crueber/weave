package cards

import (
	"database/sql"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

// Unified project calendar + completed agenda view: combines viewable boards, deduplicates multi-board cards,
// filters by board, plots closed cards by closed_at (including archived), excludes trash, and enforces authz.
func TestProjectCalendarAndAgenda(t *testing.T) {
	f := seed(t)
	mux := mount(f, f.e)

	// f.board ("b1") and "b2" both belong to project "p1". Add a closed column to b2 as well.
	closed2 := call[boards.List](t, f.admin, "list.create", boards.ListCreateIn{BoardID: "b2", Name: "Shipped", Type: "closed"})
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l-b2-arch','b2','archive',NULL,NULL,'2024-01-01T00:00:00Z')`)
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l-b2-trash','b2','trash',NULL,NULL,'2024-01-01T00:00:00Z')`)

	// Board 1 cards
	c1Open := f.card(t, f.todo, "B1 Open Due")
	call[Card](t, f.e, "card.due.set", DueIn{ID: c1Open.ID, DueDate: "2026-08-10"})
	c1Closed := f.card(t, f.closed, "B1 Closed")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-08-12T10:30:00Z' WHERE id=?`, c1Closed.ID)
	c1Unsched := f.card(t, f.todo, "B1 Unscheduled")

	// Board 2 cards (one closed & archived, one trashed, one placed on BOTH b1 and b2)
	c2Arch := f.card(t, closed2.ID, "B2 Archived Done")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-08-14T16:45:00Z' WHERE id=?`, c2Arch.ID)
	call[Card](t, f.e, "card.archive", ArchiveIn{ID: c2Arch.ID})

	c2Trash := f.card(t, closed2.ID, "B2 Trashed")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-08-15T12:00:00Z' WHERE id=?`, c2Trash.ID)
	call[Card](t, f.e, "card.archive", ArchiveIn{ID: c2Trash.ID, Trash: true})

	cMulti := f.card(t, f.closed, "Shared Card")
	call[Card](t, f.e, "card.place", PlaceIn{ID: cMulti.ID, BoardID: "b2", ListID: closed2.ID})
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-08-13T09:00:00Z' WHERE id=?`, cMulti.ID)

	// 1. project.calendar across all boards of p1 (default show=active excludes archived; default state=open)
	defaultCal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08"})
	if len(defaultCal.Cards) != 1 || defaultCal.Cards[0].ID != c1Open.ID {
		t.Fatalf("default state=open cards = %+v, want only c1Open", defaultCal.Cards)
	}
	if len(defaultCal.Unscheduled) != 1 || defaultCal.Unscheduled[0].ID != c1Unsched.ID {
		t.Fatalf("default unscheduled=%+v want only c1Unsched", defaultCal.Unscheduled)
	}
	cal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", State: "all"})
	if len(cal.Boards) != 2 {
		t.Fatalf("expected 2 boards, got %d: %+v", len(cal.Boards), cal.Boards)
	}
	byID := map[string]ProjectCalCard{}
	for _, c := range cal.Cards {
		if _, dup := byID[c.ID]; dup {
			t.Fatalf("duplicate card in project calendar: %s", c.ID)
		}
		byID[c.ID] = c
	}
	if len(byID) != 3 {
		t.Fatalf("expected 3 deduplicated active cards in Aug, got %d: %+v", len(byID), cal.Cards)
	}
	if byID[cMulti.ID].BoardID != f.board {
		t.Errorf("multi-board card should prefer home board %s, got %s", f.board, byID[cMulti.ID].BoardID)
	}
	if _, ok := byID[c2Arch.ID]; ok {
		t.Error("archived card should not appear in default active project calendar")
	}
	if _, ok := byID[c2Trash.ID]; ok {
		t.Error("trashed card leaked into project calendar")
	}
	if len(cal.Unscheduled) != 1 || cal.Unscheduled[0].ID != c1Unsched.ID {
		t.Fatalf("unscheduled=%+v want only c1Unsched", cal.Unscheduled)
	}

	// show=all includes archived card with IsArchived=true
	calAll := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", Show: "all", State: "all"})
	allByID := map[string]ProjectCalCard{}
	for _, c := range calAll.Cards {
		allByID[c.ID] = c
	}
	if len(allByID) != 4 {
		t.Fatalf("expected 4 deduplicated cards with show=all in Aug, got %d: %+v", len(allByID), calAll.Cards)
	}
	if !allByID[c2Arch.ID].IsArchived || !allByID[c2Arch.ID].IsClosed {
		t.Errorf("archived done card flags wrong: %+v", allByID[c2Arch.ID])
	}

	// Board filter on project.calendar
	calB2 := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b2", State: "all"})
	if len(calB2.Cards) != 1 { // cMulti only under default active
		t.Fatalf("b2 filtered active calendar: got %d cards: %+v", len(calB2.Cards), calB2.Cards)
	}
	calB2All := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b2", Show: "all", State: "all"})
	if len(calB2All.Cards) != 2 { // c2Arch + cMulti
		t.Fatalf("b2 filtered all calendar: got %d cards: %+v", len(calB2All.Cards), calB2All.Cards)
	}

	// 2. project.agenda date-range query (Aug 12..Aug 14 inclusive)
	ag := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-08-12", To: "2026-08-14"})
	if ag.Total != 2 || len(ag.Items) != 2 {
		t.Fatalf("active agenda total=%d items=%+v want 2", ag.Total, ag.Items)
	}
	if ag.Items[0].ID != cMulti.ID || ag.Items[1].ID != c1Closed.ID {
		t.Fatalf("active agenda order wrong: %+v", ag.Items)
	}
	agAll := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-08-12", To: "2026-08-14", Show: "all"})
	if agAll.Total != 3 || len(agAll.Items) != 3 {
		t.Fatalf("all agenda total=%d items=%+v want 3", agAll.Total, agAll.Items)
	}
	// Newest first: B2 Archived Done (Aug 14), Shared Card (Aug 13), B1 Closed (Aug 12)
	if agAll.Items[0].ID != c2Arch.ID || agAll.Items[1].ID != cMulti.ID || agAll.Items[2].ID != c1Closed.ID {
		t.Fatalf("all agenda order wrong: %+v", agAll.Items)
	}
	// Narrow range excludes Aug 14
	agNarrow := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-08-12", To: "2026-08-13", Show: "all"})
	if agNarrow.Total != 2 {
		t.Fatalf("narrow agenda total=%d want 2", agNarrow.Total)
	}

	// 3. HTML routes for both calendar and agenda views
	w := do(mux, "GET", "/projects/p1/calendar?month=2026-08&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("project calendar HTML %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"B1 Open Due", "B1 Closed", "Shared Card", "B1 Unscheduled", "All boards"} {
		if !strings.Contains(body, want) {
			t.Errorf("calendar HTML missing %q", want)
		}
	}
	if strings.Contains(body, "B2 Archived Done") || strings.Contains(body, "B2 Trashed") {
		t.Error("archived or trashed card leaked into default active project calendar HTML")
	}
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-08&show=all&state=all", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "B2 Archived Done") {
		t.Fatalf("project calendar show=all HTML %d missing B2 Archived Done", w.Code)
	}

	w = do(mux, "GET", "/projects/p1/calendar?view=agenda&from=2026-08-12&to=2026-08-14&show=all", nil)
	if w.Code != 200 {
		t.Fatalf("project agenda HTML %d: %s", w.Code, w.Body.String())
	}
	abody := w.Body.String()
	for _, want := range []string{"Completed agenda", "B2 Archived Done", "Shared Card", "B1 Closed", "Archived"} {
		if !strings.Contains(abody, want) {
			t.Errorf("agenda HTML missing %q", want)
		}
	}
	if strings.Contains(abody, "B1 Open Due") || strings.Contains(abody, "B2 Trashed") {
		t.Error("open or trashed card leaked into agenda HTML")
	}

	// Day view on both project calendar and board calendar shows cards matching show filter for that day
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-08-14", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "B2 Archived Done") {
		t.Fatalf("default active project day view should exclude archived card: %d", w.Code)
	}
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-08-14&show=all&state=all", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "B2 Archived Done") || !strings.Contains(w.Body.String(), "1 card on 2026-08-14") {
		t.Fatalf("project day view show=all %d: %s", w.Code, w.Body.String())
	}
	w = do(mux, "GET", "/boards/"+f.board+"/calendar?view=day&date=2026-08-10", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "B1 Open Due") || !strings.Contains(w.Body.String(), "1 card on 2026-08-10") {
		t.Fatalf("board day view %d: %s", w.Code, w.Body.String())
	}

	// 4. Authz: outsider gets 404; member of b1 only sees b1 (not b2)
	if _, err := projectCalendarOp(f.stranger, ProjectCalendarIn{ProjectID: "p1", Month: "2026-08"}); err == nil {
		t.Fatal("outsider should be refused project.calendar")
	}
	if _, err := projectAgendaOp(f.stranger, ProjectAgendaIn{ProjectID: "p1", From: "2026-08-01", To: "2026-08-31"}); err == nil {
		t.Fatal("outsider should be refused project.agenda")
	}
	// f.viewer is a viewer on b1 only (not b2)
	vcal := call[ProjectCalendarOut](t, f.viewer, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08"})
	if len(vcal.Boards) != 1 || vcal.Boards[0].ID != f.board {
		t.Fatalf("viewer should only see b1, got %+v", vcal.Boards)
	}
	for _, c := range vcal.Cards {
		if c.ID == c2Arch.ID {
			t.Fatal("viewer saw card from hidden board b2")
		}
	}
	if _, err := projectCalendarOp(f.viewer, ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b2"}); err == nil {
		t.Fatal("viewer filtering by hidden board b2 must fail")
	}
}

func setCalNowForTest(t *testing.T, fixed time.Time) {
	t.Helper()
	calNowMu.Lock()
	prev := calNowFn
	calNowFn = func() time.Time { return fixed }
	calNowMu.Unlock()
	t.Cleanup(func() {
		calNowMu.Lock()
		calNowFn = prev
		calNowMu.Unlock()
	})
}

// extractCalCell returns the HTML slice for a single calendar grid cell with data-date="YYYY-MM-DD".
func extractCalCell(body, date string) string {
	needle := `data-date="` + date + `"`
	idx := strings.Index(body, needle)
	if idx < 0 {
		return ""
	}
	rest := body[idx:]
	if next := strings.Index(rest[len(needle):], `data-date="`); next >= 0 {
		return rest[:len(needle)+next]
	}
	return rest
}

func TestCalendarTimezoneBoundaries(t *testing.T) {
	f := seed(t)

	// Card closed at 2026-11-28 23:30 America/Chicago (UTC-6 -> 2026-11-29T05:30:00Z)
	cChicago := f.card(t, f.closed, "Chicago Late Night")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-11-29T05:30:00Z' WHERE id=?`, cChicago.ID)

	// Card closed at 2026-11-29 00:30 Asia/Tokyo (UTC+9 -> 2026-11-28T15:30:00Z)
	cTokyo := f.card(t, f.closed, "Tokyo Early Morning")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-11-28T15:30:00Z' WHERE id=?`, cTokyo.ID)

	// Date-only due dates (must never shift across timezones) + timestamped due date
	cDueToday := f.card(t, f.todo, "Date Only Nov 28")
	mustExec(t, f.e, `UPDATE cards SET due_date='2026-11-28' WHERE id=?`, cDueToday.ID)
	cDueOther := f.card(t, f.todo, "Date Only Nov 25")
	mustExec(t, f.e, `UPDATE cards SET due_date='2026-11-25' WHERE id=?`, cDueOther.ID)
	cDueTimed := f.card(t, f.todo, "Timed Due 1600 CST")
	mustExec(t, f.e, `UPDATE cards SET due_date='2026-11-28T22:00:00Z' WHERE id=?`, cDueTimed.ID)

	// Fix "now" to 2026-11-29T05:30:00Z:
	//   America/Chicago = 2026-11-28 23:30 CST (today = 2026-11-28)
	//   UTC             = 2026-11-29 05:30 UTC (today = 2026-11-29)
	//   Asia/Tokyo      = 2026-11-29 14:30 JST (today = 2026-11-29)
	setCalNowForTest(t, time.Date(2026, 11, 29, 5, 30, 0, 0, time.UTC))

	// ---- 1. America/Chicago viewer ----
	mustExec(t, f.e, `UPDATE users SET timezone='America/Chicago' WHERE id=?`, f.e.User.UserID)
	muxChi := mount(f, f.e)

	// Project Month view: cChicago lands on 2026-11-28 (and 2026-11-28 is highlighted as Today)
	w := do(muxChi, "GET", "/projects/p1/calendar?month=2026-11&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("chicago month %d: %s", w.Code, w.Body.String())
	}
	cell28 := extractCalCell(w.Body.String(), "2026-11-28")
	cell29 := extractCalCell(w.Body.String(), "2026-11-29")
	if !strings.Contains(cell28, "Chicago Late Night") {
		t.Errorf("chicago month: expected Chicago Late Night in 2026-11-28 cell, got: %s", cell28)
	}
	if strings.Contains(cell29, "Chicago Late Night") {
		t.Errorf("chicago month: Chicago Late Night must NOT appear in 2026-11-29 cell")
	}
	if !strings.Contains(w.Body.String(), `cards-cal-today" data-date="2026-11-28"`) {
		t.Errorf("chicago month: expected 2026-11-28 to have cards-cal-today")
	}

	// Board Month view: cChicago lands on 2026-11-28
	w = do(muxChi, "GET", "/boards/"+f.board+"/calendar?month=2026-11", nil)
	if w.Code != 200 {
		t.Fatalf("chicago board month %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(extractCalCell(w.Body.String(), "2026-11-28"), "Chicago Late Night") {
		t.Errorf("chicago board month: expected Chicago Late Night in 2026-11-28 cell")
	}

	// Project Day view on 2026-11-28: contains Chicago Late Night ("Closed 23:30 CST"), Date Only ("Due today"), Timed ("Due 16:00 CST")
	w = do(muxChi, "GET", "/projects/p1/calendar?view=day&date=2026-11-28&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("chicago day 28 %d: %s", w.Code, w.Body.String())
	}
	day28 := w.Body.String()
	for _, want := range []string{"Chicago Late Night", "Closed 23:30 CST", "Date Only Nov 28", "Due today", "Timed Due 1600 CST", "Due 16:00 CST"} {
		if !strings.Contains(day28, want) {
			t.Errorf("chicago day 2026-11-28 missing %q", want)
		}
	}
	// Project Day view on 2026-11-29 must NOT contain Chicago Late Night
	w = do(muxChi, "GET", "/projects/p1/calendar?view=day&date=2026-11-29&state=all", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "Chicago Late Night") {
		t.Errorf("chicago day 2026-11-29 must not contain Chicago Late Night")
	}
	// Non-today date-only label ("Due Nov 25")
	w = do(muxChi, "GET", "/projects/p1/calendar?view=day&date=2026-11-25", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Due Nov 25") {
		t.Errorf("chicago day 2026-11-25 missing 'Due Nov 25': %s", w.Body.String())
	}

	// Project Agenda view on 2026-11-28: contains Chicago Late Night (23:30 CST), NOT on 2026-11-29
	agChi28 := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-11-28", To: "2026-11-28"})
	foundChi := false
	for _, it := range agChi28.Items {
		if it.ID == cChicago.ID {
			foundChi = true
		}
	}
	if !foundChi {
		t.Fatalf("chicago agenda 2026-11-28 missing Chicago Late Night: %+v", agChi28.Items)
	}
	agChi29 := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-11-29", To: "2026-11-29"})
	for _, it := range agChi29.Items {
		if it.ID == cChicago.ID {
			t.Fatalf("chicago agenda 2026-11-29 must not contain Chicago Late Night")
		}
	}
	w = do(muxChi, "GET", "/projects/p1/calendar?view=agenda&from=2026-11-28&to=2026-11-28", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "23:30 CST") {
		t.Errorf("chicago agenda HTML missing '23:30 CST'")
	}

	// ---- 2. UTC viewer ----
	mustExec(t, f.e, `UPDATE users SET timezone='UTC' WHERE id=?`, f.e.User.UserID)
	muxUTC := mount(f, f.e)

	// Month view: cChicago on 2026-11-29, cTokyo on 2026-11-28
	w = do(muxUTC, "GET", "/projects/p1/calendar?month=2026-11&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("utc month %d", w.Code)
	}
	if !strings.Contains(extractCalCell(w.Body.String(), "2026-11-29"), "Chicago Late Night") {
		t.Errorf("utc month: expected Chicago Late Night in 2026-11-29 cell")
	}
	if !strings.Contains(extractCalCell(w.Body.String(), "2026-11-28"), "Tokyo Early Morning") {
		t.Errorf("utc month: expected Tokyo Early Morning in 2026-11-28 cell")
	}

	// Agenda view for UTC: cChicago on 2026-11-29, cTokyo on 2026-11-28
	agUTC29 := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-11-29", To: "2026-11-29"})
	if agUTC29.Total != 1 || agUTC29.Items[0].ID != cChicago.ID {
		t.Fatalf("utc agenda 2026-11-29 got %+v, want only Chicago Late Night", agUTC29.Items)
	}
	agUTC28 := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-11-28", To: "2026-11-28"})
	if agUTC28.Total != 1 || agUTC28.Items[0].ID != cTokyo.ID {
		t.Fatalf("utc agenda 2026-11-28 got %+v, want only Tokyo Early Morning", agUTC28.Items)
	}

	// ---- 3. Asia/Tokyo viewer ----
	mustExec(t, f.e, `UPDATE users SET timezone='Asia/Tokyo' WHERE id=?`, f.e.User.UserID)
	muxTyo := mount(f, f.e)

	// Month view: cTokyo (2026-11-28T15:30:00Z = 2026-11-29 00:30 JST) lands on 2026-11-29; date-only Nov 28 stays on 2026-11-28
	w = do(muxTyo, "GET", "/projects/p1/calendar?month=2026-11&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("tokyo month %d", w.Code)
	}
	if !strings.Contains(extractCalCell(w.Body.String(), "2026-11-29"), "Tokyo Early Morning") {
		t.Errorf("tokyo month: expected Tokyo Early Morning in 2026-11-29 cell")
	}
	if strings.Contains(extractCalCell(w.Body.String(), "2026-11-28"), "Tokyo Early Morning") {
		t.Errorf("tokyo month: Tokyo Early Morning must NOT appear in 2026-11-28 cell")
	}
	if !strings.Contains(extractCalCell(w.Body.String(), "2026-11-28"), "Date Only Nov 28") {
		t.Errorf("tokyo month: date-only due date must remain on 2026-11-28")
	}

	// Day view on 2026-11-29: Tokyo Early Morning shows "Closed 00:30 JST"
	w = do(muxTyo, "GET", "/projects/p1/calendar?view=day&date=2026-11-29&state=all", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Tokyo Early Morning") || !strings.Contains(w.Body.String(), "Closed 00:30 JST") {
		t.Errorf("tokyo day 2026-11-29 missing Tokyo Early Morning / Closed 00:30 JST")
	}

	// Agenda view for Asia/Tokyo: cTokyo is on 2026-11-29, NOT 2026-11-28
	agTyo29 := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-11-29", To: "2026-11-29"})
	foundTyo := false
	for _, it := range agTyo29.Items {
		if it.ID == cTokyo.ID {
			foundTyo = true
		}
	}
	if !foundTyo {
		t.Fatalf("tokyo agenda 2026-11-29 missing Tokyo Early Morning: %+v", agTyo29.Items)
	}
	agTyo28 := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-11-28", To: "2026-11-28"})
	if agTyo28.Total != 0 {
		t.Fatalf("tokyo agenda 2026-11-28 expected 0, got %d: %+v", agTyo28.Total, agTyo28.Items)
	}

	// ---- 4. Default month across month boundary (2026-12-01T05:30:00Z == Nov 30 23:30 CST) ----
	setCalNowForTest(t, time.Date(2026, 12, 1, 5, 30, 0, 0, time.UTC))
	mustExec(t, f.e, `UPDATE users SET timezone='America/Chicago' WHERE id=?`, f.e.User.UserID)
	if cal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1"}); cal.Month != "2026-11" {
		t.Errorf("chicago default month at Dec 1 05:30Z = %q, want 2026-11", cal.Month)
	}
	mustExec(t, f.e, `UPDATE users SET timezone='UTC' WHERE id=?`, f.e.User.UserID)
	if cal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1"}); cal.Month != "2026-12" {
		t.Errorf("utc default month at Dec 1 05:30Z = %q, want 2026-12", cal.Month)
	}
}

func TestCalendarTruncationNotice(t *testing.T) {
	f := seed(t)
	mustExec(t, f.e, `UPDATE users SET timezone='UTC' WHERE id=?`, f.e.User.UserID)

	const totalCards = 505
	if err := f.e.DB.Tx(f.e.Ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(f.e.Ctx, `INSERT INTO cards(id,board_id,list_id,position,name,is_closed,closed_at,list_changed_at,created_at) VALUES(?,?,?,?,?,1,'2026-09-15T12:00:00Z','2026-09-15T12:00:00Z','2026-09-15T12:00:00Z')`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < totalCards; i++ {
			if _, err := stmt.ExecContext(f.e.Ctx, db.NewID(), f.board, f.closed, float64(i+1)*db.PositionGap, fmt.Sprintf("Bulk Card %03d", i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Agenda op tracks exact Total (505), Shown (500), and Truncated (true), matching board pill count.
	ag := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-09-15", To: "2026-09-15"})
	if ag.Total != totalCards || ag.Shown != calDisplayLimit || !ag.Truncated || len(ag.Items) != calDisplayLimit {
		t.Fatalf("agenda truncation: total=%d shown=%d truncated=%v len=%d", ag.Total, ag.Shown, ag.Truncated, len(ag.Items))
	}
	pillSum := 0
	for _, b := range ag.Boards {
		pillSum += b.Completed
	}
	if pillSum != totalCards {
		t.Fatalf("agenda board pills sum=%d, want %d", pillSum, totalCards)
	}

	mux := mount(f, testutil.As(f.e, &ops.Principal{UserID: f.e.User.UserID, Name: f.e.User.Name, Role: f.e.User.Role}))

	// Agenda HTML shows accurate total and truncation banner.
	w := do(mux, "GET", "/projects/p1/calendar?view=agenda&from=2026-09-15&to=2026-09-15", nil)
	if w.Code != 200 {
		t.Fatalf("agenda HTML %d: %s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, "Showing first 500 of 505 cards") || !strings.Contains(body, "<b>505</b> cards completed") {
		t.Errorf("agenda HTML missing truncation notice or true total")
	}

	// Project Day view HTML shows accurate total and truncation banner.
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-09-15&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("project day HTML %d: %s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, "505 cards on 2026-09-15") || !strings.Contains(body, "Showing first 500 of 505 cards") {
		t.Errorf("project day HTML missing truncation notice or true total")
	}

	// Board Day view HTML shows accurate total and truncation banner.
	w = do(mux, "GET", "/boards/"+f.board+"/calendar?view=day&date=2026-09-15", nil)
	if w.Code != 200 {
		t.Fatalf("board day HTML %d: %s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, "505 cards on 2026-09-15") || !strings.Contains(body, "Showing first 500 of 505 cards") {
		t.Errorf("board day HTML missing truncation notice or true total")
	}
}

func TestCalendarHoverCardAndDueVsClosedDelta(t *testing.T) {
	f := seed(t)
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	// Pin clock to Fri Nov 27, 2026 18:00 UTC (12:00 CST)
	origNow := calNowFn
	calNowFn = func() time.Time { return time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { calNowFn = origNow })
	mustExec(t, f.e, `UPDATE users SET timezone='America/Chicago' WHERE id=?`, f.e.User.UserID)

	// Pure unit cases for buildCalTiming
	late := buildCalTiming(true, true, "", "2026-11-24", "2026-11-26T20:30:00Z", "2026-11-27", loc, "Weave", "Retro late card")
	if late.Status != "Archived" || late.DueLabel != "Tue, Nov 24" || late.DueShort != "Due Nov 24" ||
		late.ClosedLabel != "Thu, Nov 26 · 14:30 CST" || late.DeltaLabel != "2d late" || late.DeltaTone != "late" {
		t.Fatalf("late timing mismatch: %+v", late)
	}
	early := buildCalTiming(true, false, "", "2026-11-26", "2026-11-24T19:00:00Z", "2026-11-27", loc, "", "Early ship")
	if early.Status != "Closed" || early.DeltaLabel != "2d early" || early.DeltaTone != "early" {
		t.Fatalf("early timing mismatch: %+v", early)
	}
	ontime := buildCalTiming(true, false, "", "2026-11-26", "2026-11-26T22:00:00Z", "2026-11-27", loc, "", "On time ship")
	if ontime.DeltaLabel != "On time" || ontime.DeltaTone != "ontime" {
		t.Fatalf("ontime timing mismatch: %+v", ontime)
	}
	// Timezone boundary: closed at 2026-11-27T02:00:00Z = Thu Nov 26 20:00 CST -> still On time for Due 2026-11-26!
	tzOnTime := buildCalTiming(true, false, "", "2026-11-26", "2026-11-27T02:00:00Z", "2026-11-27", loc, "", "TZ boundary")
	if tzOnTime.DeltaLabel != "On time" || tzOnTime.DeltaTone != "ontime" {
		t.Fatalf("tz boundary timing mismatch: %+v", tzOnTime)
	}
	noDue := buildCalTiming(true, false, "", "", "2026-11-26T18:00:00Z", "2026-11-27", loc, "", "Ad hoc")
	if noDue.DueLabel != "" || noDue.DueShort != "" || noDue.DeltaLabel != "No due date" || noDue.DeltaTone != "none" {
		t.Fatalf("no-due timing mismatch: %+v", noDue)
	}
	overdue := buildCalTiming(false, false, "", "2026-11-25", "", "2026-11-27", loc, "", "Open overdue")
	if overdue.Status != "Open" || overdue.DeltaLabel != "2d overdue" || overdue.DeltaTone != "late" {
		t.Fatalf("overdue timing mismatch: %+v", overdue)
	}

	// End-to-end HTML rendering on Board Calendar (Month + Day) and Project Calendar (Month + Day + Agenda)
	archList := db.NewID()
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES(?,?,'archive',999,'Archive','2026-11-01T00:00:00Z')`, archList, f.board)
	mustExec(t, f.e, `INSERT INTO cards(id,board_id,list_id,position,name,due_date,is_closed,closed_at,list_changed_at,created_at) VALUES
		('c-late',?,?,1,'Archived Late Card','2026-11-24',1,'2026-11-26T20:30:00Z','2026-11-26T20:30:00Z','2026-11-20T00:00:00Z'),
		('c-early',?,?,2,'Closed Early Card','2026-11-28',1,'2026-11-26T18:00:00Z','2026-11-26T18:00:00Z','2026-11-20T00:00:00Z'),
		('c-nodue',?,?,3,'Closed No Due Card',NULL,1,'2026-11-26T16:00:00Z','2026-11-26T16:00:00Z','2026-11-20T00:00:00Z'),
		('c-over',?,?,4,'Open Overdue Card','2026-11-26',0,NULL,'2026-11-20T00:00:00Z','2026-11-20T00:00:00Z')`,
		f.board, archList, f.board, f.closed, f.board, f.closed, f.board, f.todo)

	mux := mount(f, testutil.As(f.e, &ops.Principal{UserID: f.e.User.UserID, Name: f.e.User.Name, Role: f.e.User.Role}))

	// Default active view excludes Archived Late Card
	for _, path := range []string{
		"/boards/" + f.board + "/calendar?month=2026-11",
		"/projects/p1/calendar?month=2026-11&state=all",
		"/boards/" + f.board + "/calendar?view=day&date=2026-11-26",
		"/projects/p1/calendar?view=day&date=2026-11-26&state=all",
		"/projects/p1/calendar?view=agenda&from=2026-11-26&to=2026-11-26",
	} {
		w := do(mux, "GET", path, nil)
		if w.Code != 200 {
			t.Fatalf("GET %s -> %d: %s", path, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "Archived Late Card") {
			t.Errorf("GET %s should exclude archived card under default show=active", path)
		}
	}

	for _, path := range []string{
		"/boards/" + f.board + "/calendar?month=2026-11&show=all",
		"/projects/p1/calendar?month=2026-11&show=all&state=all",
	} {
		w := do(mux, "GET", path, nil)
		if w.Code != 200 {
			t.Fatalf("GET %s -> %d: %s", path, w.Code, w.Body.String())
		}
		body := w.Body.String()
		for _, want := range []string{
			`/static/cards_cal_tip.js`,
			`data-cal-tip="1"`,
			`data-tip-status="Archived"`,
			`data-tip-due="Tue, Nov 24"`,
			`data-tip-closed="Thu, Nov 26 · 14:30 CST"`,
			`data-tip-delta="2d late"`,
			`data-tip-tone="late"`,
			`data-tip-delta="2d early"`,
			`data-tip-delta="No due date"`,
			`data-tip-delta="1d overdue"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s missing %q", path, want)
			}
		}
	}

	// Day view (Board + Project) and Completed Agenda render inline Due + delta pills.
	for _, path := range []string{
		"/boards/" + f.board + "/calendar?view=day&date=2026-11-26&show=all",
		"/projects/p1/calendar?view=day&date=2026-11-26&show=all&state=all",
		"/projects/p1/calendar?view=agenda&from=2026-11-26&to=2026-11-26&show=all",
	} {
		w := do(mux, "GET", path, nil)
		if w.Code != 200 {
			t.Fatalf("GET %s -> %d: %s", path, w.Code, w.Body.String())
		}
		body := w.Body.String()
		for _, want := range []string{
			`<span class="pcal-due-ref">Due Nov 24</span>`,
			`<span class="cal-delta is-late">2d late</span>`,
			`<span class="pcal-due-ref">Due Nov 28</span>`,
			`<span class="cal-delta is-early">2d early</span>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s missing inline retro pill %q", path, want)
			}
		}
	}
}

func TestProjectCalendarShowFilterAndHooks(t *testing.T) {
	f := seed(t)
	mustExec(t, f.e, `UPDATE users SET timezone='UTC' WHERE id=?`, f.e.User.UserID)
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l-b2-closed','b2','closed',2,'Done','2024-01-01T00:00:00Z')`)
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l-b2-arch','b2','archive',NULL,NULL,'2024-01-01T00:00:00Z')`)
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l-b2-trash','b2','trash',NULL,NULL,'2024-01-01T00:00:00Z')`)

	// Active cards
	openDue := f.card(t, f.todo, "Active Open Due")
	call[Card](t, f.e, "card.due.set", DueIn{ID: openDue.ID, DueDate: "2026-10-10"})
	closedActive := f.card(t, f.closed, "Active Closed")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-10-10T10:00:00Z' WHERE id=?`, closedActive.ID)
	openUnsched := f.card(t, f.todo, "Active Unscheduled")

	// Archived cards (dated closed, dated open, undated open, undated closed-without-closed_at)
	archClosed := f.card(t, "l-b2-closed", "Archived Closed")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-10-10T14:00:00Z' WHERE id=?`, archClosed.ID)
	call[Card](t, f.e, "card.archive", ArchiveIn{ID: archClosed.ID})

	archDue := f.card(t, f.todo, "Archived Open Due")
	call[Card](t, f.e, "card.due.set", DueIn{ID: archDue.ID, DueDate: "2026-10-12"})
	call[Card](t, f.e, "card.archive", ArchiveIn{ID: archDue.ID})

	archUnschedOpen := f.card(t, f.todo, "Archived Undated Open")
	call[Card](t, f.e, "card.archive", ArchiveIn{ID: archUnschedOpen.ID})

	archUnschedClosedNull := f.card(t, "l-b2-closed", "Archived Undated ClosedNull")
	mustExec(t, f.e, `UPDATE cards SET closed_at=NULL WHERE id=?`, archUnschedClosedNull.ID)
	call[Card](t, f.e, "card.archive", ArchiveIn{ID: archUnschedClosedNull.ID})

	// Trashed card (never shown)
	trashed := f.card(t, "l-b2-closed", "Trashed Card")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-10-10T16:00:00Z' WHERE id=?`, trashed.ID)
	call[Card](t, f.e, "card.archive", ArchiveIn{ID: trashed.ID, Trash: true})

	// API validation: invalid show returns error
	if _, err := projectCalendarOp(f.e, ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", Show: "bogus"}); err == nil {
		t.Fatal("project.calendar should reject invalid show")
	}
	if _, err := projectAgendaOp(f.e, ProjectAgendaIn{ProjectID: "p1", From: "2026-10-10", To: "2026-10-10", Show: "bogus"}); err == nil {
		t.Fatal("project.agenda should reject invalid show")
	}

	idSet := func(cards []ProjectCalCard) map[string]ProjectCalCard {
		m := make(map[string]ProjectCalCard, len(cards))
		for _, c := range cards {
			m[c.ID] = c
		}
		return m
	}

	// show=active (default) with state=all (this test is about the show/archive filter across open+closed cards)
	calActive := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", State: "all"})
	gotC, gotU := idSet(calActive.Cards), idSet(calActive.Unscheduled)
	if len(gotC) != 2 || gotC[openDue.ID].ID == "" || gotC[closedActive.ID].ID == "" {
		t.Fatalf("active cards=%+v", calActive.Cards)
	}
	if len(gotU) != 1 || gotU[openUnsched.ID].ID == "" {
		t.Fatalf("active unscheduled=%+v", calActive.Unscheduled)
	}

	// show=archived (whitespace + mixed case normalized)
	calArch := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", Show: " ARCHIVED ", State: "all"})
	gotC, gotU = idSet(calArch.Cards), idSet(calArch.Unscheduled)
	if len(gotC) != 2 || !gotC[archClosed.ID].IsArchived || !gotC[archDue.ID].IsArchived {
		t.Fatalf("archived cards=%+v", calArch.Cards)
	}
	if len(gotU) != 2 || !gotU[archUnschedOpen.ID].IsArchived || !gotU[archUnschedClosedNull.ID].IsArchived {
		t.Fatalf("archived unscheduled=%+v", calArch.Unscheduled)
	}

	// show=all
	calAll := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", Show: "all", State: "all"})
	gotC, gotU = idSet(calAll.Cards), idSet(calAll.Unscheduled)
	if len(gotC) != 4 || len(gotU) != 3 {
		t.Fatalf("all cards=%d unscheduled=%d", len(gotC), len(gotU))
	}
	if gotU[openUnsched.ID].IsArchived || !gotU[archUnschedOpen.ID].IsArchived {
		t.Fatalf("unscheduled IsArchived flags wrong: %+v", calAll.Unscheduled)
	}

	// project.agenda respects show
	agActive := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-10-10", To: "2026-10-10"})
	if agActive.Total != 1 || agActive.Items[0].ID != closedActive.ID {
		t.Fatalf("agenda active=%+v", agActive)
	}
	agArch := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-10-10", To: "2026-10-10", Show: "archived"})
	if agArch.Total != 1 || agArch.Items[0].ID != archClosed.ID || !agArch.Items[0].IsArchived {
		t.Fatalf("agenda archived=%+v", agArch)
	}
	agAll := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-10-10", To: "2026-10-10", Show: "all"})
	if agAll.Total != 2 {
		t.Fatalf("agenda all=%+v", agAll)
	}

	mux := mount(f, f.e)

	// HTML Month view: template hooks, filter pills, URL preservation, unscheduled drag/classes
	w := do(mux, "GET", "/projects/p1/calendar?month=2026-10&board=b1&show=archived&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("project month archived %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		`id="cards-cal" class="cards-cal pcal cards-cal-month" data-project="p1"`,
		`<div class="cards-cal-grid" data-weeks="5" role="grid">`,
		`<aside class="cards-cal-unsched" data-unsched="1">`,
		`<nav class="cal-filter pcal-mode" aria-label="Card status">`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=archived&amp;state=all" aria-current="page">Archived</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;state=all">Active</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=all&amp;state=all">All</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-09&amp;show=archived&amp;state=all"`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-11&amp;show=archived&amp;state=all"`,
		`href="/projects/p1/calendar?view=day&amp;date=2026-10-12&amp;board=b1&amp;show=archived&amp;state=all"`,
		`Archived Open Due`,
		`Archived Undated Open`,
		`<span class="sr-only">Archived: </span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("project month archived HTML missing %q", want)
		}
	}
	for _, forbid := range []string{"Active Open Due", "Active Unscheduled", "Trashed Card"} {
		if strings.Contains(body, forbid) {
			t.Errorf("project month archived HTML should not contain %q", forbid)
		}
	}

	// show=all unscheduled: active card draggable="true", archived card draggable="false"
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-10&show=all&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("project month all %d", w.Code)
	}
	body = w.Body.String()
	unschedIdx := strings.Index(body, `data-unsched="1"`)
	if unschedIdx < 0 {
		t.Fatal("missing data-unsched=1")
	}
	unschedHTML := body[unschedIdx:]
	if !strings.Contains(unschedHTML, `draggable="true" data-card="`+openUnsched.ID+`"`) {
		t.Errorf("active unscheduled card should be draggable=true: %s", unschedHTML)
	}
	if !strings.Contains(unschedHTML, `is-archived"`) || !strings.Contains(unschedHTML, `draggable="false" data-card="`+archUnschedOpen.ID+`"`) {
		t.Errorf("archived unscheduled card should be is-archived and draggable=false: %s", unschedHTML)
	}

	// Day view board pill counts & hidden input obey show
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-10-10&show=archived&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("project day archived %d", w.Code)
	}
	dayArch := w.Body.String()
	for _, want := range []string{
		`All boards <span class="pcal-cnt">1</span>`,
		`<input type="hidden" name="show" value="archived">`,
		`Archived Closed`,
	} {
		if !strings.Contains(dayArch, want) {
			t.Errorf("project day archived missing %q", want)
		}
	}
	if strings.Contains(dayArch, "Active Open Due") || strings.Contains(dayArch, "Active Closed") {
		t.Error("project day archived leaked active cards")
	}

	// Agenda view hidden input & presets preserve show
	w = do(mux, "GET", "/projects/p1/calendar?view=agenda&from=2026-10-10&to=2026-10-10&show=all", nil)
	if w.Code != 200 {
		t.Fatalf("project agenda all %d", w.Code)
	}
	agHTML := w.Body.String()
	for _, want := range []string{
		`<input type="hidden" name="show" value="all">`,
		`<b>2</b> cards completed`,
		`Active Closed`,
		`Archived Closed`,
	} {
		if !strings.Contains(agHTML, want) {
			t.Errorf("project agenda all missing %q", want)
		}
	}

	// Invalid ?show=bogus on UI silently falls back to active (no hidden input, Active selected)
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-10-10&show=bogus&state=all", nil)
	if w.Code != 200 {
		t.Fatalf("project day bogus %d", w.Code)
	}
	bogusHTML := w.Body.String()
	if strings.Contains(bogusHTML, `Archived Closed`) || strings.Contains(bogusHTML, `name="show"`) {
		t.Error("invalid UI show must fall back silently to active")
	}
	if !strings.Contains(bogusHTML, `All boards <span class="pcal-cnt">2</span>`) || !strings.Contains(bogusHTML, `Active Open Due`) {
		t.Error("invalid UI show did not render active cards")
	}

	// Public project calendar (/p/{slug}/calendar) respects show, sets data-public="1" and omits data-unsched="1"
	mustExec(t, f.e, `UPDATE projects SET is_public=1, public_slug='p1-cal', public_token='tok-p1-cal' WHERE id='p1'`)
	for _, tc := range []struct {
		url    string
		want   []string
		forbid []string
	}{
		{
			url:    "/p/p1-cal/calendar?month=2026-10",
			want:   []string{`data-project="p1" data-public="1"`, `data-weeks="5"`, `Active Open Due`, `Active Unscheduled`},
			forbid: []string{`data-unsched="1"`, `Archived Open Due`, `Archived Undated Open`, `draggable="true"`},
		},
		{
			url:    "/p/p1-cal/calendar?month=2026-10&show=archived",
			want:   []string{`data-project="p1" data-public="1"`, `Archived Open Due`, `Archived Undated Open`, `show=archived`},
			forbid: []string{`data-unsched="1"`, `Active Open Due`, `Active Unscheduled`},
		},
		{
			url:    "/p/p1-cal/calendar?view=day&date=2026-10-10&show=all",
			want:   []string{`data-project="p1" data-public="1"`, `Active Open Due`, `Active Closed`, `Archived Closed`, `<input type="hidden" name="show" value="all">`},
			forbid: []string{`Trashed Card`},
		},
		{
			url:    "/p/p1-cal/calendar?view=agenda&from=2026-10-10&to=2026-10-10&show=bogus",
			want:   []string{`Active Closed`, `<b>1</b> card completed`},
			forbid: []string{`Archived Closed`, `name="show"`},
		},
	} {
		pw := do(mux, "GET", tc.url, nil, "X-Anon", "1")
		if pw.Code != 200 {
			t.Fatalf("GET %s -> %d: %s", tc.url, pw.Code, pw.Body.String())
		}
		pb := pw.Body.String()
		for _, s := range tc.want {
			if !strings.Contains(pb, s) {
				t.Errorf("GET %s missing %q", tc.url, s)
			}
		}
		for _, s := range tc.forbid {
			if strings.Contains(pb, s) {
				t.Errorf("GET %s should not contain %q", tc.url, s)
			}
		}
	}
}

// Sub-project boards: the project calendar/agenda can widen their board set to every descendant project the caller
// can open (includeSubprojects / ?subprojects=1), while authz.BoardLevels still hides boards the caller cannot see.
func TestProjectCalendarSubprojects(t *testing.T) {
	f := seed(t)
	mustExec(t, f.e, `INSERT INTO projects(id,parent_id,name,created_at) VALUES
		('p-child','p1','Child Project','2026-01-01T00:00:00Z'),
		('p-grand','p-child','Grandchild Project','2026-01-01T00:00:00Z'),
		('p-hidden','p1','Hidden Project','2026-01-01T00:00:00Z')`)
	mustExec(t, f.e, `INSERT INTO boards(id,project_id,position,name,created_at) VALUES
		('b-child','p-child',1,'Child Board','2026-01-01T00:00:00Z'),
		('b-grand','p-grand',1,'Grand Board','2026-01-01T00:00:00Z'),
		('b-hidden','p-hidden',1,'Hidden Board','2026-01-01T00:00:00Z')`)
	// The editor can open the child and grandchild boards; nobody but the (unused) owner can open b-hidden.
	mustExec(t, f.e, `INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES
		('m-ed-bchild','b-child',?,'editor','2026-01-01T00:00:00Z'),
		('m-ed-bgrand','b-grand',?,'editor','2026-01-01T00:00:00Z')`, f.ed, f.ed)
	mustExec(t, f.e, `INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES
		('l-child','b-child','active',1,'Doing','2026-01-01T00:00:00Z'),
		('l-grand','b-grand','closed',1,'Done','2026-01-01T00:00:00Z')`)

	childCard := f.card(t, "l-child", "Child Due")
	call[Card](t, f.e, "card.due.set", DueIn{ID: childCard.ID, DueDate: "2026-08-20"})
	grandCard := f.card(t, "l-grand", "Grandchild Closed")
	mustExec(t, f.e, `UPDATE cards SET closed_at='2026-08-21T10:00:00Z' WHERE id=?`, grandCard.ID)

	// Default: only the root project's boards and cards.
	cal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08"})
	if len(cal.Boards) != 2 {
		t.Fatalf("default calendar boards = %+v, want the 2 root boards", cal.Boards)
	}
	ids := map[string]bool{}
	for _, c := range cal.Cards {
		ids[c.ID] = true
	}
	if ids[childCard.ID] || ids[grandCard.ID] {
		t.Fatalf("default calendar leaked a sub-project card: %+v", cal.Cards)
	}

	// Toggle on: root boards first, then descendant projects by name; cards and board metadata come along.
	calSub := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", State: "all", IncludeSubprojects: true})
	if len(calSub.Boards) != 4 {
		t.Fatalf("sub-project calendar boards = %+v, want b1,b2 + child + grand", calSub.Boards)
	}
	if calSub.Boards[0].ID != f.board || calSub.Boards[1].ID != f.board2 {
		t.Errorf("root boards should come first, got %+v", calSub.Boards[:2])
	}
	if calSub.Boards[2].ID != "b-child" || calSub.Boards[2].ProjectID != "p-child" || calSub.Boards[2].ProjectName != "Child Project" {
		t.Errorf("child board metadata wrong: %+v", calSub.Boards[2])
	}
	if calSub.Boards[3].ID != "b-grand" || calSub.Boards[3].ProjectName != "Grandchild Project" {
		t.Errorf("grandchild board metadata wrong: %+v", calSub.Boards[3])
	}
	for _, b := range calSub.Boards {
		if b.ID == "b-hidden" {
			t.Error("calendar exposed a board the caller cannot see")
		}
	}
	byID := map[string]ProjectCalCard{}
	for _, c := range calSub.Cards {
		byID[c.ID] = c
	}
	if byID[childCard.ID].BoardName != "Child Board" || byID[childCard.ID].BoardID != "b-child" {
		t.Errorf("child card board metadata wrong: %+v", byID[childCard.ID])
	}
	if byID[grandCard.ID].BoardName != "Grand Board" || !byID[grandCard.ID].IsClosed {
		t.Errorf("grandchild card wrong: %+v", byID[grandCard.ID])
	}

	// Board filter: a sub-project board id is only accepted with the toggle (and never a hidden board).
	if _, err := projectCalendarOp(f.e, ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b-child"}); err == nil {
		t.Fatal("child board filter must be not_found without includeSubprojects")
	}
	calChild := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b-child", IncludeSubprojects: true})
	if len(calChild.Boards) != 4 || len(calChild.Cards) != 1 || calChild.Cards[0].ID != childCard.ID {
		t.Fatalf("child-filtered calendar = %+v / %+v", calChild.Boards, calChild.Cards)
	}
	selected := 0
	for _, b := range calChild.Boards {
		if b.Selected {
			selected++
			if b.ID != "b-child" {
				t.Errorf("selected board = %s, want b-child", b.ID)
			}
		}
	}
	if selected != 1 {
		t.Errorf("selected boards = %d, want only b-child", selected)
	}
	if _, err := projectCalendarOp(f.e, ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b-hidden", IncludeSubprojects: true}); err == nil {
		t.Fatal("hidden board filter must stay not_found")
	}

	// Agenda: same toggle, same board set.
	ag := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-08-21", To: "2026-08-21"})
	if ag.Total != 0 {
		t.Fatalf("default agenda leaked sub-project completions: %+v", ag.Items)
	}
	agSub := call[ProjectAgendaOut](t, f.e, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-08-21", To: "2026-08-21", IncludeSubprojects: true})
	if agSub.Total != 1 || len(agSub.Items) != 1 || agSub.Items[0].ID != grandCard.ID || agSub.Items[0].BoardName != "Grand Board" {
		t.Fatalf("sub-project agenda = %+v", agSub.Items)
	}

	// A viewer on the parent only still sees only that board with the toggle on.
	vcal := call[ProjectCalendarOut](t, f.viewer, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", IncludeSubprojects: true})
	if len(vcal.Boards) != 1 || vcal.Boards[0].ID != f.board {
		t.Fatalf("viewer sub-project calendar boards = %+v", vcal.Boards)
	}
	for _, c := range vcal.Cards {
		if c.ID == childCard.ID || c.ID == grandCard.ID {
			t.Fatalf("viewer saw a sub-project card: %+v", c)
		}
	}
	if _, err := projectCalendarOp(f.viewer, ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b-child", IncludeSubprojects: true}); err == nil {
		t.Fatal("viewer must not filter by a sub-project board they cannot see")
	}
	vag := call[ProjectAgendaOut](t, f.viewer, "project.agenda", ProjectAgendaIn{ProjectID: "p1", From: "2026-08-21", To: "2026-08-21", IncludeSubprojects: true})
	for _, it := range vag.Items {
		if it.ID == grandCard.ID {
			t.Fatalf("viewer saw a sub-project agenda item: %+v", it)
		}
	}
	if _, err := projectAgendaOp(f.viewer, ProjectAgendaIn{ProjectID: "p1", BoardID: "b-grand", IncludeSubprojects: true}); err == nil {
		t.Fatal("viewer must not filter the agenda by a sub-project board they cannot see")
	}

	// UI: the toggle, its state and the sub-project cards/board names.
	mux := mount(f, f.e)
	w := do(mux, "GET", "/projects/p1/calendar?month=2026-08", nil)
	if w.Code != 200 {
		t.Fatalf("calendar HTML %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "Include sub-projects") || strings.Contains(body, "Child Due") || strings.Contains(body, "Child Board") {
		t.Errorf("default calendar HTML should show the toggle but no sub-project content")
	}
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-08&state=all&subprojects=1", nil)
	if w.Code != 200 {
		t.Fatalf("calendar subprojects HTML %d: %s", w.Code, w.Body.String())
	}
	body = w.Body.String()
	for _, want := range []string{
		`class="pcal-bfilter"`,
		"Include sub-projects",
		`name="subprojects" value="1" checked`,
		"Child Due",
		"Grandchild Closed",
		"Child Board",
		"Grand Board",
		"Child Project",
		`subprojects=1`,
		`href="/projects/p1/calendar?month=2026-09&amp;state=all&amp;subprojects=1"`,
		`href="/projects/p1/calendar?month=2026-08&amp;show=all&amp;state=all&amp;subprojects=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sub-project calendar HTML missing %q", want)
		}
	}
	// The board filter is a dropdown: one board shows its name, several show the count; a sub-project board
	// submitted without the toggle is dropped instead of 404ing.
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-08&subprojects=1&board=b-child", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `<summary class="pcal-bfilter-btn" title="Filter by board">Child Board<`) || !strings.Contains(w.Body.String(), `value="b-child" checked`) {
		t.Errorf("single-board summary/checkbox: %d %s", w.Code, w.Body.String())
	}
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-08&subprojects=1&board="+f.board+"&board=b-child", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Selected boards (2)") || !strings.Contains(w.Body.String(), `value="`+f.board+`" checked`) || !strings.Contains(w.Body.String(), `value="b-child" checked`) {
		t.Errorf("multi-board summary/checkboxes: %d %s", w.Code, w.Body.String())
	}
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-08&subprojects=1&board="+f.board+"&board="+f.board2+"&board=b-child&board=b-grand", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Selected boards (4)") {
		t.Errorf("selecting every board must still read as a selection, not all boards: %d", w.Code)
	}
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-08&board=b-child", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "Child Due") {
		t.Errorf("a sub-project board submitted without the toggle should be dropped: %d", w.Code)
	}
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-08-20&subprojects=1", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Child Due") || !strings.Contains(w.Body.String(), `<input type="hidden" name="subprojects" value="1">`) {
		t.Errorf("sub-project day view %d missing child card or hidden subprojects input", w.Code)
	}
	w = do(mux, "GET", "/projects/p1/calendar?view=agenda&from=2026-08-21&to=2026-08-21&subprojects=1", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Grandchild Closed") || !strings.Contains(w.Body.String(), `<input type="hidden" name="subprojects" value="1">`) {
		t.Errorf("sub-project agenda view %d missing grandchild card or hidden subprojects input", w.Code)
	}

	// Public project calendar never widens: no sub-project boards and no toggle.
	mustExec(t, f.e, `UPDATE projects SET is_public=1, public_slug='p1-subs', public_token='tok-p1-subs' WHERE id='p1'`)
	pw := do(mux, "GET", "/p/p1-subs/calendar?month=2026-08&subprojects=1", nil, "X-Anon", "1")
	if pw.Code != 200 {
		t.Fatalf("public calendar %d: %s", pw.Code, pw.Body.String())
	}
	pbody := pw.Body.String()
	if strings.Contains(pbody, "Child Due") || strings.Contains(pbody, "Child Board") || strings.Contains(pbody, "Include sub-projects") || strings.Contains(pbody, "subprojects=1") {
		t.Errorf("public calendar must not include sub-project boards or the toggle")
	}
}

// The card-state filter (Open/Closed/All) is separate from the list-status filter (Active/Archived/All):
// it defaults to open, drives the month grid, day view, counts and no-due-date rail, and survives in-page
// navigation. The completed agenda stays a closed-card list with no state selector, and public calendars
// keep showing both.
func TestProjectCalendarStateFilter(t *testing.T) {
	f := seed(t)
	mustExec(t, f.e, `UPDATE users SET timezone='UTC' WHERE id=?`, f.e.User.UserID)
	setCalNowForTest(t, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))

	openDue := f.card(t, f.todo, "Open Due Oct 10")
	call[Card](t, f.e, "card.due.set", DueIn{ID: openDue.ID, DueDate: "2026-10-10"})
	openUnsched := f.card(t, f.todo, "Open Unscheduled")
	closedCard := f.card(t, f.closed, "Closed Oct 11")
	mustExec(t, f.e, `UPDATE cards SET due_date='2026-10-01', closed_at='2026-10-11T12:00:00Z' WHERE id=?`, closedCard.ID)

	ids := func(cards []ProjectCalCard) map[string]ProjectCalCard {
		m := make(map[string]ProjectCalCard, len(cards))
		for _, c := range cards {
			m[c.ID] = c
		}
		return m
	}

	// API: default is open; closed shows closed cards plotted by closed_at; all shows both.
	openCal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10"})
	if got := ids(openCal.Cards); len(got) != 1 || got[openDue.ID].ID == "" {
		t.Fatalf("default state cards = %+v, want only open due card", openCal.Cards)
	}
	if len(openCal.Unscheduled) != 1 || openCal.Unscheduled[0].ID != openUnsched.ID {
		t.Fatalf("default unscheduled = %+v, want open unscheduled card", openCal.Unscheduled)
	}

	closedCal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", State: " CLOSED "})
	if got := ids(closedCal.Cards); len(got) != 1 || !got[closedCard.ID].IsClosed {
		t.Fatalf("state=closed cards = %+v, want only the closed card", closedCal.Cards)
	}
	if day := localDayOf(closedCal.Cards[0].CalendarDate, time.UTC); day != "2026-10-11" {
		t.Errorf("closed card plotted on %q, want its closed_at day 2026-10-11", day)
	}
	if len(closedCal.Unscheduled) != 0 {
		t.Errorf("state=closed unscheduled rail should be empty, got %+v", closedCal.Unscheduled)
	}

	allCal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", State: "all"})
	if got := ids(allCal.Cards); len(got) != 2 || got[openDue.ID].ID == "" || got[closedCard.ID].ID == "" {
		t.Fatalf("state=all cards = %+v, want open and closed", allCal.Cards)
	}
	if len(allCal.Unscheduled) != 1 || allCal.Unscheduled[0].ID != openUnsched.ID {
		t.Fatalf("state=all unscheduled = %+v, want the open rail", allCal.Unscheduled)
	}

	if _, err := projectCalendarOp(f.e, ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", State: "bogus"}); err == nil || !strings.Contains(err.Error(), "state must be open, closed, or all") {
		t.Fatalf("project.calendar should reject an invalid state, got %v", err)
	}

	mux := mount(f, f.e)

	// Month view with state=closed: selector order, selection and URL preservation.
	w := do(mux, "GET", "/projects/p1/calendar?month=2026-10&board=b1&show=all&state=closed&subprojects=1", nil)
	if w.Code != 200 {
		t.Fatalf("project month state=closed %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		`<nav class="cal-filter pcal-mode pcal-state" aria-label="Card state">`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=all&amp;subprojects=1">Open</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=all&amp;state=closed&amp;subprojects=1" aria-current="page">Closed</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=all&amp;state=all&amp;subprojects=1">All</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-09&amp;show=all&amp;state=closed&amp;subprojects=1"`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-11&amp;show=all&amp;state=closed&amp;subprojects=1"`,
		`href="/projects/p1/calendar?board=b1&amp;show=all&amp;state=closed&amp;subprojects=1"`,
		`href="/projects/p1/calendar?view=day&amp;date=2026-10-11&amp;board=b1&amp;show=all&amp;state=closed&amp;subprojects=1"`,
		`<input type="hidden" name="state" value="closed">`,
		`Closed Oct 11`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("state=closed month HTML missing %q", want)
		}
	}
	// Show (list status) pills keep state in their links.
	for _, want := range []string{
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;state=closed&amp;subprojects=1">Active</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=archived&amp;state=closed&amp;subprojects=1">Archived</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=all&amp;state=closed&amp;subprojects=1" aria-current="page">All</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("state=closed month HTML missing status href %q", want)
		}
	}
	// Header order: board filter, card state, card status, view switch; the topbar has no duplicate view switch.
	bf := strings.Index(body, "pcal-bfilter-btn")
	st := strings.Index(body, `aria-label="Card state"`)
	sh := strings.Index(body, `aria-label="Card status"`)
	vw := strings.Index(body, `aria-label="Switch view"`)
	if bf < 0 || st < 0 || sh < 0 || vw < 0 || !(bf < st && st < sh && sh < vw) {
		t.Errorf("header order is not board filter < state < status < view (bf=%d st=%d sh=%d vw=%d)", bf, st, sh, vw)
	}
	if strings.Contains(body, "pcal-switch") || strings.Contains(body, `aria-label="Project calendar views"`) {
		t.Error("project calendar topbar should not repeat the month/day/agenda switch")
	}
	if !strings.Contains(body, `aria-label="Switch view"`) {
		t.Error("the lower Month/Day/Agenda switch should remain")
	}
	// The topbar (rendered only on a full page, not an HX fragment) keeps its breadcrumb and no view switch.
	r := httptest.NewRequest("GET", "/projects/p1/calendar?month=2026-10&state=closed", nil)
	full := httptest.NewRecorder()
	mux.ServeHTTP(full, r)
	if full.Code != 200 {
		t.Fatalf("full project calendar page %d: %s", full.Code, full.Body.String())
	}
	fullBody := full.Body.String()
	if !strings.Contains(fullBody, `aria-label="Breadcrumb"`) {
		t.Error("project calendar topbar should keep its breadcrumb")
	}
	if strings.Contains(fullBody, "pcal-switch") || strings.Contains(fullBody, `aria-label="Project calendar views"`) {
		t.Error("full project calendar page should not have the duplicate topbar view switch")
	}

	// Default month view: open only, Open pill selected, closed card hidden, rail still open.
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-10", nil)
	body = w.Body.String()
	if !strings.Contains(body, "Open Due Oct 10") || !strings.Contains(body, "Open Unscheduled") || strings.Contains(body, "Closed Oct 11") {
		t.Errorf("default month view should show open cards only")
	}
	if !strings.Contains(body, `aria-current="page">Open</a>`) {
		t.Error("default month view should mark the Open state pill selected")
	}

	// state=closed month view: empty no-due-date rail (open cards are not "closed unscheduled").
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-10&state=closed", nil)
	body = w.Body.String()
	if !strings.Contains(body, "Nothing unscheduled.") || strings.Contains(body, "Open Unscheduled") {
		t.Error("state=closed month view should leave the no-due-date rail empty")
	}

	// Day view: state survives, open cards are filtered out of both the list and the counts.
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-10-11&show=all&state=closed", nil)
	if w.Code != 200 {
		t.Fatalf("project day state=closed %d: %s", w.Code, w.Body.String())
	}
	day := w.Body.String()
	for _, want := range []string{
		`aria-label="Card state"`,
		`<input type="hidden" name="state" value="closed">`,
		`1 card on 2026-10-11`,
		`Closed Oct 11`,
		`href="/projects/p1/calendar?date=2026-10-10&amp;show=all&amp;state=closed&amp;view=day"`,
		`href="/projects/p1/calendar?date=2026-10-12&amp;show=all&amp;state=closed&amp;view=day"`,
		`All boards <span class="pcal-cnt">1</span>`,
	} {
		if !strings.Contains(day, want) {
			t.Errorf("day state=closed missing %q", want)
		}
	}
	if strings.Contains(day, "Open Due Oct 10") {
		t.Error("day state=closed leaked an open card")
	}
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-10-10", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "Closed Oct 11") || !strings.Contains(w.Body.String(), "Open Due Oct 10") {
		t.Error("default day view should show open cards only")
	}

	// Invalid UI state falls back to open instead of breaking the page.
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-10&state=bogus", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "Closed Oct 11") || !strings.Contains(w.Body.String(), `aria-current="page">Open</a>`) {
		t.Errorf("invalid UI state should fall back to open: %d", w.Code)
	}

	// Agenda is still the completed list: it shows the closed card and has no state selector or hidden state.
	w = do(mux, "GET", "/projects/p1/calendar?view=agenda&from=2026-10-10&to=2026-10-11", nil)
	if w.Code != 200 {
		t.Fatalf("project agenda %d: %s", w.Code, w.Body.String())
	}
	ag := w.Body.String()
	if !strings.Contains(ag, "Closed Oct 11") || !strings.Contains(ag, "Completed agenda") {
		t.Error("agenda should still list completed cards")
	}
	if strings.Contains(ag, `aria-label="Card state"`) || strings.Contains(ag, `name="state"`) {
		t.Error("agenda must not gain a card-state selector or hidden state input")
	}

	// Public calendar keeps today's behaviour (both states) and has no state selector.
	mustExec(t, f.e, `UPDATE projects SET is_public=1, public_slug='p1-state', public_token='tok-p1-state' WHERE id='p1'`)
	pw := do(mux, "GET", "/p/p1-state/calendar?month=2026-10", nil, "X-Anon", "1")
	if pw.Code != 200 {
		t.Fatalf("public calendar %d: %s", pw.Code, pw.Body.String())
	}
	pbody := pw.Body.String()
	if !strings.Contains(pbody, "Open Due Oct 10") || !strings.Contains(pbody, "Closed Oct 11") {
		t.Error("public calendar should still show open and closed cards")
	}
	if strings.Contains(pbody, `aria-label="Card state"`) || strings.Contains(pbody, "pcal-switch") {
		t.Error("public calendar must not gain a state selector or the old topbar switch")
	}
}

func TestProjectCalendarAuditRegressions(t *testing.T) {
	t.Run("hidden board filter matches unknown board 404 while viewable subproject drops to 200", func(t *testing.T) {
		f := seed(t)
		mustExec(t, f.e, `INSERT INTO projects(id,parent_id,name,created_at) VALUES('p-child','p1','Child Project','2026-01-01T00:00:00Z')`)
		mustExec(t, f.e, `INSERT INTO boards(id,project_id,position,name,created_at) VALUES
			('b-hidden','p1',3,'Hidden Root Board','2026-01-01T00:00:00Z'),
			('b-child','p-child',1,'Child Board','2026-01-01T00:00:00Z'),
			('b-child-hidden','p-child',2,'Hidden Child Board','2026-01-01T00:00:00Z')`)
		mustExec(t, f.e, `INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES
			('m-vw-bchild','b-child',?,'viewer','2026-01-01T00:00:00Z')`, f.vw)

		mux := mount(f, f.viewer)
		for _, path := range []string{
			"/projects/p1/calendar?board=b-hidden",
			"/projects/p1/calendar?board=b-child-hidden",
			"/projects/p1/calendar?board=does-not-exist",
		} {
			w := do(mux, "GET", path, nil)
			if w.Code != 404 {
				t.Errorf("GET %s = %d, want 404", path, w.Code)
			}
		}

		w := do(mux, "GET", "/projects/p1/calendar?board=b-child", nil)
		if w.Code != 200 {
			t.Fatalf("GET /projects/p1/calendar?board=b-child = %d: %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "Child Board") {
			t.Errorf("dropped viewable sub-project board should not render when subprojects is unchecked")
		}
	})

	t.Run("state=open excludes archived closed card with null closed_at from unscheduled", func(t *testing.T) {
		f := seed(t)
		archClosed := f.card(t, f.closed, "Archived Closed Null ClosedAt")
		call[Card](t, f.e, "card.archive", ArchiveIn{ID: archClosed.ID})
		mustExec(t, f.e, `UPDATE cards SET closed_at=NULL WHERE id=?`, archClosed.ID)

		archOpen := f.card(t, f.todo, "Archived Open Unscheduled")
		call[Card](t, f.e, "card.archive", ArchiveIn{ID: archOpen.ID})

		openArch := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{
			ProjectID: "p1", Month: "2026-10", Show: "archived", State: "open",
		})
		for _, c := range openArch.Unscheduled {
			if c.ID == archClosed.ID {
				t.Fatalf("closed archived card with closed_at=NULL leaked into state=open unscheduled: %+v", openArch.Unscheduled)
			}
		}
		if len(openArch.Unscheduled) != 1 || openArch.Unscheduled[0].ID != archOpen.ID {
			t.Fatalf("state=open archived unscheduled = %+v, want only %s", openArch.Unscheduled, archOpen.ID)
		}

		mux := mount(f, f.e)
		w := do(mux, "GET", "/projects/p1/calendar?month=2026-10&show=archived&state=open", nil)
		if w.Code != 200 {
			t.Fatalf("GET archived state=open = %d: %s", w.Code, w.Body.String())
		}
		body := w.Body.String()
		if strings.Contains(body, "Archived Closed Null ClosedAt") || !strings.Contains(body, "Archived Open Unscheduled") {
			t.Errorf("archived state=open HTML mismatch: hasClosed=%v hasOpen=%v",
				strings.Contains(body, "Archived Closed Null ClosedAt"),
				strings.Contains(body, "Archived Open Unscheduled"))
		}

		allArch := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{
			ProjectID: "p1", Month: "2026-10", Show: "archived", State: "all",
		})
		if len(allArch.Unscheduled) != 2 {
			t.Fatalf("state=all archived unscheduled = %+v, want both archived cards", allArch.Unscheduled)
		}
	})

	t.Run("public project calendar links and day form omit state=all", func(t *testing.T) {
		f := seed(t)
		mustExec(t, f.e, `UPDATE users SET timezone='UTC' WHERE id=?`, f.e.User.UserID)
		setCalNowForTest(t, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))
		for i := 1; i <= 5; i++ {
			c := f.card(t, f.todo, fmt.Sprintf("Pub Card %d", i))
			call[Card](t, f.e, "card.due.set", DueIn{ID: c.ID, DueDate: "2026-10-10"})
		}
		mustExec(t, f.e, `UPDATE projects SET is_public=1, public_slug='p1-pub-clean', public_token='tok-p1-pub-clean' WHERE id='p1'`)

		mux := mount(f, f.e)
		for _, url := range []string{
			"/p/p1-pub-clean/calendar?month=2026-10",
			"/p/p1-pub-clean/calendar?month=2026-10&state=closed",
			"/p/p1-pub-clean/calendar?view=day&date=2026-10-10",
			"/p/p1-pub-clean/calendar?view=day&date=2026-10-10&state=all",
		} {
			pw := do(mux, "GET", url, nil, "X-Anon", "1")
			if pw.Code != 200 {
				t.Fatalf("GET %s -> %d: %s", url, pw.Code, pw.Body.String())
			}
			pb := pw.Body.String()
			for _, bad := range []string{"state=all", "state=closed", `name="state"`} {
				if strings.Contains(pb, bad) {
					t.Errorf("GET %s should not contain %q", url, bad)
				}
			}
		}
	})
}

