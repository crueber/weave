package cards

import (
	"database/sql"
	"fmt"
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

	// 1. project.calendar across all boards of p1 (default show=active excludes archived)
	cal := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08"})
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
	calAll := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", Show: "all"})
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
	calB2 := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b2"})
	if len(calB2.Cards) != 1 { // cMulti only under default active
		t.Fatalf("b2 filtered active calendar: got %d cards: %+v", len(calB2.Cards), calB2.Cards)
	}
	calB2All := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-08", BoardID: "b2", Show: "all"})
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
	w := do(mux, "GET", "/projects/p1/calendar?month=2026-08", nil)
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
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-08&show=all", nil)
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
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-08-14&show=all", nil)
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
	w := do(muxChi, "GET", "/projects/p1/calendar?month=2026-11", nil)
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
	w = do(muxChi, "GET", "/projects/p1/calendar?view=day&date=2026-11-28", nil)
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
	w = do(muxChi, "GET", "/projects/p1/calendar?view=day&date=2026-11-29", nil)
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
	w = do(muxUTC, "GET", "/projects/p1/calendar?month=2026-11", nil)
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
	w = do(muxTyo, "GET", "/projects/p1/calendar?month=2026-11", nil)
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
	w = do(muxTyo, "GET", "/projects/p1/calendar?view=day&date=2026-11-29", nil)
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
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-09-15", nil)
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
	late := buildCalTiming(true, true, "2026-11-24", "2026-11-26T20:30:00Z", "2026-11-27", loc, "Weave", "Retro late card")
	if late.Status != "Archived" || late.DueLabel != "Tue, Nov 24" || late.DueShort != "Due Nov 24" ||
		late.ClosedLabel != "Thu, Nov 26 · 14:30 CST" || late.DeltaLabel != "2d late" || late.DeltaTone != "late" {
		t.Fatalf("late timing mismatch: %+v", late)
	}
	early := buildCalTiming(true, false, "2026-11-26", "2026-11-24T19:00:00Z", "2026-11-27", loc, "", "Early ship")
	if early.Status != "Closed" || early.DeltaLabel != "2d early" || early.DeltaTone != "early" {
		t.Fatalf("early timing mismatch: %+v", early)
	}
	ontime := buildCalTiming(true, false, "2026-11-26", "2026-11-26T22:00:00Z", "2026-11-27", loc, "", "On time ship")
	if ontime.DeltaLabel != "On time" || ontime.DeltaTone != "ontime" {
		t.Fatalf("ontime timing mismatch: %+v", ontime)
	}
	// Timezone boundary: closed at 2026-11-27T02:00:00Z = Thu Nov 26 20:00 CST -> still On time for Due 2026-11-26!
	tzOnTime := buildCalTiming(true, false, "2026-11-26", "2026-11-27T02:00:00Z", "2026-11-27", loc, "", "TZ boundary")
	if tzOnTime.DeltaLabel != "On time" || tzOnTime.DeltaTone != "ontime" {
		t.Fatalf("tz boundary timing mismatch: %+v", tzOnTime)
	}
	noDue := buildCalTiming(true, false, "", "2026-11-26T18:00:00Z", "2026-11-27", loc, "", "Ad hoc")
	if noDue.DueLabel != "" || noDue.DueShort != "" || noDue.DeltaLabel != "No due date" || noDue.DeltaTone != "none" {
		t.Fatalf("no-due timing mismatch: %+v", noDue)
	}
	overdue := buildCalTiming(false, false, "2026-11-25", "", "2026-11-27", loc, "", "Open overdue")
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
		"/projects/p1/calendar?month=2026-11",
		"/boards/" + f.board + "/calendar?view=day&date=2026-11-26",
		"/projects/p1/calendar?view=day&date=2026-11-26",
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
		"/projects/p1/calendar?month=2026-11&show=all",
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
		"/projects/p1/calendar?view=day&date=2026-11-26&show=all",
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

	// show=active (default)
	calActive := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10"})
	gotC, gotU := idSet(calActive.Cards), idSet(calActive.Unscheduled)
	if len(gotC) != 2 || gotC[openDue.ID].ID == "" || gotC[closedActive.ID].ID == "" {
		t.Fatalf("active cards=%+v", calActive.Cards)
	}
	if len(gotU) != 1 || gotU[openUnsched.ID].ID == "" {
		t.Fatalf("active unscheduled=%+v", calActive.Unscheduled)
	}

	// show=archived (whitespace + mixed case normalized)
	calArch := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", Show: " ARCHIVED "})
	gotC, gotU = idSet(calArch.Cards), idSet(calArch.Unscheduled)
	if len(gotC) != 2 || !gotC[archClosed.ID].IsArchived || !gotC[archDue.ID].IsArchived {
		t.Fatalf("archived cards=%+v", calArch.Cards)
	}
	if len(gotU) != 2 || !gotU[archUnschedOpen.ID].IsArchived || !gotU[archUnschedClosedNull.ID].IsArchived {
		t.Fatalf("archived unscheduled=%+v", calArch.Unscheduled)
	}

	// show=all
	calAll := call[ProjectCalendarOut](t, f.e, "project.calendar", ProjectCalendarIn{ProjectID: "p1", Month: "2026-10", Show: "all"})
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
	w := do(mux, "GET", "/projects/p1/calendar?month=2026-10&board=b1&show=archived", nil)
	if w.Code != 200 {
		t.Fatalf("project month archived %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		`id="cards-cal" class="cards-cal pcal cards-cal-month" data-project="p1"`,
		`<div class="cards-cal-grid" data-weeks="5" role="grid">`,
		`<aside class="cards-cal-unsched" data-unsched="1">`,
		`<nav class="cal-filter pcal-mode" aria-label="Card status">`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=archived" aria-current="page">Archived</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10">Active</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-10&amp;show=all">All</a>`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-09&amp;show=archived"`,
		`href="/projects/p1/calendar?board=b1&amp;month=2026-11&amp;show=archived"`,
		`href="/projects/p1/calendar?view=day&amp;date=2026-10-12&amp;board=b1&amp;show=archived"`,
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
	w = do(mux, "GET", "/projects/p1/calendar?month=2026-10&show=all", nil)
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
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-10-10&show=archived", nil)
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
	w = do(mux, "GET", "/projects/p1/calendar?view=day&date=2026-10-10&show=bogus", nil)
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
