package cards

import (
	"fmt"
	"html/template"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/projects"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

const calDisplayLimit = 500

var (
	calNowMu sync.RWMutex
	calNowFn = time.Now
)

func calNow() time.Time {
	calNowMu.RLock()
	fn := calNowFn
	calNowMu.RUnlock()
	return fn()
}

// viewerLocation returns the viewer's configured timezone, falling back to the server default
// (and always using the server default for public/anonymous views).
func viewerLocation(e *ops.Env, isPublic bool) *time.Location {
	if isPublic || e == nil || e.User == nil {
		return auth.DefaultLocation()
	}
	return auth.UserLocation(e.Ctx, e.DB, e.User.UserID)
}

// localDayOf extracts the YYYY-MM-DD calendar date of ts in loc.
// Date-only values (YYYY-MM-DD, length 10) represent floating calendar dates and are kept as-is.
// RFC3339 timestamps (such as closed_at or timestamped due_date) are converted into loc first.
func localDayOf(ts string, loc *time.Location) string {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return ""
	}
	if len(ts) == 10 {
		return ts
	}
	if loc == nil {
		loc = time.UTC
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.In(loc).Format("2006-01-02")
	}
	if len(ts) >= 10 {
		return ts[:10]
	}
	return ts
}

// localToday returns today's YYYY-MM-DD date in loc.
func localToday(now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return now.In(loc).Format("2006-01-02")
}

// formatLocalTime formats an RFC3339 timestamp in loc as "15:04 MST".
// Returns "" for date-only or unparseable values.
func formatLocalTime(ts string, loc *time.Location) string {
	ts = strings.TrimSpace(ts)
	if len(ts) <= 10 {
		return ""
	}
	if loc == nil {
		loc = time.UTC
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.In(loc).Format("15:04 MST")
	}
	return ""
}

// formatDayCardTime builds the human-friendly label for a card row in Day view.
func formatDayCardTime(isClosed bool, closedAt, startDate, dueDate, today string, loc *time.Location) string {
	if isClosed {
		if tl := formatLocalTime(closedAt, loc); tl != "" {
			return "Closed " + tl
		}
		day := localDayOf(closedAt, loc)
		if day == "" {
			return ""
		}
		if day == today {
			return "Closed today"
		}
		if dt, err := time.Parse("2006-01-02", day); err == nil {
			return "Closed " + dt.Format("Jan 2")
		}
		return "Closed " + day
	}
	fmtDate := func(prefix, raw string) string {
		if len(strings.TrimSpace(raw)) == 10 {
			d := strings.TrimSpace(raw)
			if d == today {
				return prefix + " today"
			}
			if dt, err := time.Parse("2006-01-02", d); err == nil {
				return prefix + " " + dt.Format("Jan 2")
			}
			return prefix + " " + d
		}
		if tl := formatLocalTime(raw, loc); tl != "" {
			return prefix + " " + tl
		}
		day := localDayOf(raw, loc)
		if day == today {
			return prefix + " today"
		}
		if dt, err := time.Parse("2006-01-02", day); err == nil {
			return prefix + " " + dt.Format("Jan 2")
		}
		return prefix + " " + day
	}
	if dueDate != "" {
		return fmtDate("Due", dueDate)
	}
	if startDate != "" {
		return fmtDate("Starts", startDate)
	}
	return ""
}

// calTiming holds viewer-timezone-formatted start/due/closed labels and the calendar-day delta
// used by the Month hover card (data-* attributes) and inline Day/Agenda badges.
type calTiming struct {
	Status      string // "Archived" | "Closed" | "Open"
	StartLabel  string // e.g. "Mon, Nov 23" (or "Mon, Nov 23 · 09:00 CST" when timestamped)
	DueLabel    string // e.g. "Tue, Nov 24" (or "Tue, Nov 24 · 14:30 CST" when timestamped)
	DueShort    string // e.g. "Due Nov 24" (inline Day/Agenda reference)
	ClosedLabel string // e.g. "Thu, Nov 26 · 14:30 CST"
	DeltaLabel  string // e.g. "2d late" | "On time" | "2d early" | "No due date" | "1d overdue" | "Due today" | "Due in 3d"
	DeltaTone   string // "late" | "ontime" | "early" | "due" | "none"
	TitleTip    string // plain-text no-JS fallback for title=""
}

func formatCalDate(dayStr, todayStr string) string {
	dt, err := time.Parse("2006-01-02", dayStr)
	if err != nil {
		return dayStr
	}
	if len(todayStr) >= 4 && len(dayStr) >= 4 && todayStr[:4] == dayStr[:4] {
		return dt.Format("Mon, Jan 2")
	}
	return dt.Format("Mon, Jan 2, 2006")
}

func formatCalShortDate(dayStr, todayStr string) string {
	dt, err := time.Parse("2006-01-02", dayStr)
	if err != nil {
		return dayStr
	}
	if len(todayStr) >= 4 && len(dayStr) >= 4 && todayStr[:4] == dayStr[:4] {
		return dt.Format("Jan 2")
	}
	return dt.Format("Jan 2, 2006")
}

// diffCalDays returns the whole calendar-day delta (toDay - fromDay) independent of DST.
func diffCalDays(fromDay, toDay string) (int, bool) {
	f, err1 := time.Parse("2006-01-02", fromDay)
	t, err2 := time.Parse("2006-01-02", toDay)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return int(math.Round(t.Sub(f).Hours() / 24)), true
}

func buildCalTiming(isClosed, isArchived bool, startDate, dueDate, closedAt, todayStr string, loc *time.Location, boardName, cardName string) calTiming {
	var out calTiming
	switch {
	case isArchived:
		out.Status = "Archived"
	case isClosed:
		out.Status = "Closed"
	default:
		out.Status = "Open"
	}

	startDay := localDayOf(startDate, loc)
	dueDay := localDayOf(dueDate, loc)
	closedDay := localDayOf(closedAt, loc)

	if startDay != "" {
		out.StartLabel = formatCalDate(startDay, todayStr)
		if tl := formatLocalTime(startDate, loc); tl != "" {
			out.StartLabel += " · " + tl
		}
	}
	if dueDay != "" {
		out.DueLabel = formatCalDate(dueDay, todayStr)
		if tl := formatLocalTime(dueDate, loc); tl != "" {
			out.DueLabel += " · " + tl
		}
		out.DueShort = "Due " + formatCalShortDate(dueDay, todayStr)
	}
	if isClosed && closedDay != "" {
		out.ClosedLabel = formatCalDate(closedDay, todayStr)
		if tl := formatLocalTime(closedAt, loc); tl != "" {
			out.ClosedLabel += " · " + tl
		}
	}

	if isClosed {
		if dueDay == "" {
			out.DeltaLabel = "No due date"
			out.DeltaTone = "none"
		} else if d, ok := diffCalDays(dueDay, closedDay); ok {
			switch {
			case d > 0:
				out.DeltaLabel = fmt.Sprintf("%dd late", d)
				out.DeltaTone = "late"
			case d < 0:
				out.DeltaLabel = fmt.Sprintf("%dd early", -d)
				out.DeltaTone = "early"
			default:
				out.DeltaLabel = "On time"
				out.DeltaTone = "ontime"
			}
		}
	} else if dueDay != "" {
		if d, ok := diffCalDays(todayStr, dueDay); ok {
			switch {
			case d < 0:
				out.DeltaLabel = fmt.Sprintf("%dd overdue", -d)
				out.DeltaTone = "late"
			case d == 0:
				out.DeltaLabel = "Due today"
				out.DeltaTone = "due"
			default:
				out.DeltaLabel = fmt.Sprintf("Due in %dd", d)
				out.DeltaTone = "none"
			}
		}
	} else {
		out.DeltaLabel = "No due date"
		out.DeltaTone = "none"
	}

	// Plain-text fallback title for no-JS / assistive tools (suppressed by JS when hover card is shown).
	var b strings.Builder
	if boardName != "" {
		b.WriteString("[")
		b.WriteString(boardName)
		b.WriteString("] ")
	}
	if isArchived {
		b.WriteString("Archived · ")
	}
	b.WriteString(cardName)
	var parts []string
	if out.StartLabel != "" {
		parts = append(parts, "Starts "+out.StartLabel)
	}
	if out.DueLabel != "" {
		parts = append(parts, "Due "+out.DueLabel)
	}
	if out.ClosedLabel != "" {
		parts = append(parts, "Closed "+out.ClosedLabel)
	}
	if len(parts) > 0 {
		b.WriteString(" — ")
		b.WriteString(strings.Join(parts, " · "))
	}
	if out.DeltaLabel != "" {
		b.WriteString(" (")
		b.WriteString(out.DeltaLabel)
		b.WriteString(")")
	}
	out.TitleTip = b.String()
	return out
}

// ---- Project-wide unified calendar + completed agenda view ----

type ProjectCalendarIn struct {
	ProjectID          string `path:"projectId" desc:"project id"`
	Month              string `query:"month" desc:"YYYY-MM, default current month"`
	BoardID            string `query:"boardId" desc:"optional comma-separated board ids to filter"`
	Show               string `query:"show" desc:"which cards to include: active (default), archived, or all"`
	State              string `query:"state" desc:"which cards: open (default), closed, or all"`
	IncludeSubprojects bool   `query:"includeSubprojects" desc:"include boards from all sub-projects (every descendant project the caller can view)"`
}

type ProjectCalBoard struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color,omitempty"`
	ProjectID   string `json:"projectId,omitempty"`
	ProjectName string `json:"projectName,omitempty"`
	Selected    bool   `json:"selected"`
	CanEdit     bool   `json:"canEdit"`
}

type ProjectCalCard struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	BoardID        string   `json:"boardId"`
	BoardName      string   `json:"boardName"`
	BoardColor     string   `json:"boardColor,omitempty"`
	ListID         string   `json:"listId"`
	StartDate      string   `json:"startDate,omitempty"`
	DueDate        string   `json:"dueDate"`
	ClosedAt       string   `json:"closedAt,omitempty"`
	CalendarDate   string   `json:"calendarDate"`
	IsDueCompleted bool     `json:"isDueCompleted"`
	IsClosed       bool     `json:"isClosed"`
	IsArchived     bool     `json:"isArchived,omitempty"`
	CanEdit        bool     `json:"canEdit"`
	Colors         []string `json:"labelColors"`
}

type ProjectCalendarOut struct {
	ProjectID   string            `json:"projectId"`
	ProjectName string            `json:"projectName"`
	Month       string            `json:"month"`
	From        string            `json:"from" desc:"first grid day (Monday)"`
	To          string            `json:"to" desc:"last grid day (Sunday)"`
	Boards      []ProjectCalBoard `json:"boards"`
	Cards       []ProjectCalCard  `json:"cards"`
	Unscheduled []ProjectCalCard  `json:"unscheduled" desc:"open active cards without due date across filtered boards (up to 100)"`
}

type ProjectAgendaIn struct {
	ProjectID          string `path:"projectId" desc:"project id"`
	From               string `query:"from" desc:"start date YYYY-MM-DD (inclusive, default 7 days ago)"`
	To                 string `query:"to" desc:"end date YYYY-MM-DD (inclusive, default today)"`
	BoardID            string `query:"boardId" desc:"optional comma-separated board ids to filter"`
	Show               string `query:"show" desc:"which cards to include: active (default), archived, or all"`
	IncludeSubprojects bool   `query:"includeSubprojects" desc:"include boards from all sub-projects (every descendant project the caller can view)"`
}

type ProjectAgendaBoard struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color,omitempty"`
	ProjectID   string `json:"projectId,omitempty"`
	ProjectName string `json:"projectName,omitempty"`
	Selected    bool   `json:"selected"`
	Completed   int    `json:"completed"`
}

type AgendaLabel struct {
	Name    string `json:"name"`
	Color   string `json:"color"`
	Pattern string `json:"pattern,omitempty"`
	Icon    string `json:"icon,omitempty"`
}

type AgendaMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Anon bool   `json:"anon,omitempty"`
}

type AgendaItem struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	BoardID    string         `json:"boardId"`
	BoardName  string         `json:"boardName"`
	BoardColor string         `json:"boardColor,omitempty"`
	ListID     string         `json:"listId"`
	ListName   string         `json:"listName"`
	ClosedAt   string         `json:"closedAt"`
	StartDate  string         `json:"startDate,omitempty"`
	DueDate    string         `json:"dueDate,omitempty"`
	IsArchived bool           `json:"isArchived,omitempty"`
	Labels     []AgendaLabel  `json:"labels"`
	Members    []AgendaMember `json:"members"`
}

type ProjectAgendaOut struct {
	ProjectID   string               `json:"projectId"`
	ProjectName string               `json:"projectName"`
	From        string               `json:"from"`
	To          string               `json:"to"`
	Total       int                  `json:"total"`
	Shown       int                  `json:"shown,omitempty"`
	Truncated   bool                 `json:"truncated,omitempty"`
	Boards      []ProjectAgendaBoard `json:"boards"`
	Items       []AgendaItem         `json:"items"`
}

func init() {
	ops.Register(ops.Op{Name: "project.calendar", Summary: "Unified calendar of all viewable boards in a project (open cards by due date, closed cards by closed date; active by default, or archived/all via show; card state open by default, or closed/all via state)",
		Method: "GET", Path: "/projects/{projectId}/calendar",
		UI: "GET /projects/{id}/calendar"}, projectCalendarOp)
	ops.Register(ops.Op{Name: "project.agenda", Summary: "Completed cards across viewable boards of a project between two dates (YYYY-MM-DD inclusive), newest first (active by default, or archived/all via show)",
		Method: "GET", Path: "/projects/{projectId}/agenda",
		UI: "GET /projects/{id}/calendar"}, projectAgendaOp)

	web.Route("GET /projects/{id}/calendar", uiProjectCalendar)
	web.RoutePublic("GET /public/projects/{token}/calendar", func(c *web.Ctx) error { return uiPublicProjectCalendar(c, false) })
	web.RoutePublic("GET /p/{slug}/calendar", func(c *web.Ctx) error { return uiPublicProjectCalendar(c, true) })
}

func normalizeCalShow(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "active":
		return "active", nil
	case "archived":
		return "archived", nil
	case "all":
		return "all", nil
	default:
		return "", ops.Invalid("show must be active, archived, or all")
	}
}

func parseCalShowUI(raw string) string {
	s, err := normalizeCalShow(raw)
	if err != nil {
		return "active"
	}
	return s
}

// normalizeCalState maps the card-state filter (open/closed/all). The empty value means open.
func normalizeCalState(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "open":
		return "open", nil
	case "closed":
		return "closed", nil
	case "all":
		return "all", nil
	default:
		return "", ops.Invalid("state must be open, closed, or all")
	}
}

func parseCalStateUI(raw string) string {
	s, err := normalizeCalState(raw)
	if err != nil {
		return "open"
	}
	return s
}

// calStateWhere is the card-state (is_closed) predicate appended to calendar queries. "all" adds nothing.
func calStateWhere(state string) string {
	switch state {
	case "closed":
		return " AND c.is_closed=1"
	case "all":
		return ""
	default:
		return " AND c.is_closed=0"
	}
}

func calListTypePred(show string) string {
	switch show {
	case "archived":
		return "l.type='archive'"
	case "all":
		return "l.type IN ('active','closed','archive')"
	default:
		return "l.type IN ('active','closed')"
	}
}

const calExpr = `CASE WHEN c.is_closed=1 AND c.closed_at IS NOT NULL THEN c.closed_at ELSE COALESCE(c.due_date, c.start_date) END`

func calUnschedPred(show string) string {
	switch show {
	case "archived":
		return "l.type='archive' AND c.due_date IS NULL AND c.start_date IS NULL AND (c.is_closed=0 OR c.closed_at IS NULL)"
	case "all":
		return "((l.type='active' AND c.is_closed=0) OR (l.type='archive' AND (c.is_closed=0 OR c.closed_at IS NULL))) AND c.due_date IS NULL AND c.start_date IS NULL"
	default:
		return "l.type='active' AND c.is_closed=0 AND c.due_date IS NULL AND c.start_date IS NULL"
	}
}

type projBoardMeta struct {
	ID, Name, Color string
	ProjectID       string
	ProjectName     string
	CanEdit         bool
	Selected        bool
}

// projectBoardsViewable loads the project's name and every non-template board the caller can view, plus applies
// an optional comma-separated boardId filter (returning not_found if a requested board isn't viewable here).
// With includeSubprojects it widens the candidate set to the boards of every descendant project the caller can
// open (authz.VisibleSubtree); authz.BoardLevels still decides which boards are visible, so no board leaks.
// Boards are ordered root project first, then descendant projects by name/id, and by position/id within a board's
// project.
func projectBoardsViewable(e *ops.Env, projectID, boardFilter string, includeSubprojects bool) (string, []projBoardMeta, []string, error) {
	if !authz.CanOpenProject(e, projectID) {
		return "", nil, nil, ops.NotFound("project")
	}
	var projName string
	if err := e.DB.QueryRowContext(e.Ctx, `SELECT name FROM projects WHERE id=?`, projectID).Scan(&projName); err != nil {
		return "", nil, nil, ops.NotFound("project")
	}
	var projectIDs []string
	if authz.ProjectLevel(e, projectID) >= authz.View {
		projectIDs = append(projectIDs, projectID)
	}
	if includeSubprojects {
		projectIDs = append(projectIDs, authz.VisibleSubtree(e, projectID)...)
	}
	if len(projectIDs) == 0 {
		return projName, nil, nil, nil
	}
	qargs := make([]any, 0, len(projectIDs)+1)
	for _, id := range projectIDs {
		qargs = append(qargs, id)
	}
	qargs = append(qargs, projectID)
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT b.id,b.name,COALESCE(b.color,''),b.project_id,p.name
		FROM boards b JOIN projects p ON p.id=b.project_id
		WHERE b.project_id IN (`+inPlaceholders(len(projectIDs))+`) AND b.is_template=0
		ORDER BY (b.project_id=?) DESC, p.name, p.id, b.position, b.id`, qargs...)
	if err != nil {
		return "", nil, nil, err
	}
	type rawB struct{ id, name, color, projectID, projectName string }
	var raw []rawB
	var allIDs []string
	for rows.Next() {
		var r rawB
		if err := rows.Scan(&r.id, &r.name, &r.color, &r.projectID, &r.projectName); err != nil {
			rows.Close()
			return "", nil, nil, err
		}
		raw = append(raw, r)
		allIDs = append(allIDs, r.id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", nil, nil, err
	}
	rows.Close()

	lv := authz.BoardLevels(e, allIDs)
	var viewable []projBoardMeta
	byID := map[string]int{}
	for _, r := range raw {
		if lv[r.id] < authz.View {
			continue
		}
		col, _ := boards.NormalizeColor(r.color)
		byID[r.id] = len(viewable)
		viewable = append(viewable, projBoardMeta{ID: r.id, Name: r.name, Color: col, ProjectID: r.projectID, ProjectName: r.projectName, CanEdit: lv[r.id] >= authz.Edit})
	}

	want := map[string]bool{}
	if strings.TrimSpace(boardFilter) != "" {
		for _, part := range strings.Split(boardFilter, ",") {
			bid := strings.TrimSpace(part)
			if bid == "" {
				continue
			}
			if _, ok := byID[bid]; !ok {
				return "", nil, nil, ops.NotFound("board")
			}
			want[bid] = true
		}
	}

	var activeIDs []string
	for i := range viewable {
		if len(want) == 0 || want[viewable[i].ID] {
			if len(want) > 0 {
				viewable[i].Selected = true
			}
			activeIDs = append(activeIDs, viewable[i].ID)
		}
	}
	return projName, viewable, activeIDs, nil
}

func projectCalendarOp(e *ops.Env, in ProjectCalendarIn) (ProjectCalendarOut, error) {
	projName, viewable, activeIDs, err := projectBoardsViewable(e, in.ProjectID, in.BoardID, in.IncludeSubprojects)
	if err != nil {
		return ProjectCalendarOut{}, err
	}
	show, err := normalizeCalShow(in.Show)
	if err != nil {
		return ProjectCalendarOut{}, err
	}
	state, err := normalizeCalState(in.State)
	if err != nil {
		return ProjectCalendarOut{}, err
	}
	return loadProjectCalendar(e, in.ProjectID, projName, viewable, activeIDs, in.Month, show, state, viewerLocation(e, false))
}

func loadProjectCalendar(e *ops.Env, projectID, projName string, viewable []projBoardMeta, activeIDs []string, month, show, state string, loc *time.Location) (ProjectCalendarOut, error) {
	if state == "" {
		state = "open"
	}
	if loc == nil {
		loc = auth.DefaultLocation()
	}
	m := calNow().In(loc)
	if month != "" {
		t, err := time.Parse("2006-01", month)
		if err != nil {
			return ProjectCalendarOut{}, ops.Invalid("month must be YYYY-MM")
		}
		m = t
	}
	first := time.Date(m.Year(), m.Month(), 1, 0, 0, 0, 0, time.UTC)
	from := first.AddDate(0, 0, -((int(first.Weekday()) + 6) % 7))
	last := first.AddDate(0, 1, -1)
	to := last.AddDate(0, 0, (7-int(last.Weekday()))%7)
	fromDay := from.Format("2006-01-02")
	toDay := to.Format("2006-01-02")

	out := ProjectCalendarOut{
		ProjectID:   projectID,
		ProjectName: projName,
		Month:       first.Format("2006-01"),
		From:        fromDay,
		To:          toDay,
		Boards:      make([]ProjectCalBoard, 0, len(viewable)),
		Cards:       []ProjectCalCard{},
		Unscheduled: []ProjectCalCard{},
	}
	bmeta := make(map[string]projBoardMeta, len(viewable))
	for _, b := range viewable {
		out.Boards = append(out.Boards, ProjectCalBoard{ID: b.ID, Name: b.Name, Color: b.Color, ProjectID: b.ProjectID, ProjectName: b.ProjectName, Selected: b.Selected, CanEdit: b.CanEdit})
		bmeta[b.ID] = b
	}
	if len(activeIDs) == 0 {
		return out, nil
	}
	var err error

	bph := inPlaceholders(len(activeIDs))
	bargs := make([]any, len(activeIDs))
	for i, id := range activeIDs {
		bargs[i] = id
	}

	load := func(filterRange bool, q string, args ...any) ([]ProjectCalCard, error) {
		res := []ProjectCalCard{}
		seen := map[string]bool{}
		rows, err := e.DB.QueryContext(e.Ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c ProjectCalCard
			var start, due, closedAt, calDate *string
			var done *bool
			if err := rows.Scan(&c.ID, &c.Name, &c.BoardID, &start, &due, &closedAt, &calDate, &done, &c.IsClosed, &c.IsArchived, &c.ListID); err != nil {
				rows.Close()
				return nil, err
			}
			if seen[c.ID] {
				continue
			}
			if calDate != nil {
				c.CalendarDate = *calDate
			}
			if filterRange {
				day := localDayOf(c.CalendarDate, loc)
				if day < fromDay || day > toDay {
					continue
				}
			}
			seen[c.ID] = true
			if bm, ok := bmeta[c.BoardID]; ok {
				c.BoardName, c.BoardColor, c.CanEdit = bm.Name, bm.Color, bm.CanEdit
			}
			if start != nil {
				c.StartDate = *start
			}
			if due != nil {
				c.DueDate = *due
			}
			if closedAt != nil {
				c.ClosedAt = *closedAt
			}
			c.IsDueCompleted = done != nil && *done
			c.Colors = []string{}
			res = append(res, c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if len(res) == 0 {
			return res, nil
		}
		// Batch-load label colours scoped to each card's chosen board.
		byBoard := map[string][]int{}
		for i, c := range res {
			byBoard[c.BoardID] = append(byBoard[c.BoardID], i)
		}
		for bid, idxs := range byBoard {
			for start := 0; start < len(idxs); start += cardBatchSize {
				chunk := idxs[start:min(start+cardBatchSize, len(idxs))]
				largs := make([]any, 0, len(chunk)+1)
				largs = append(largs, bid)
				byID := make(map[string]int, len(chunk))
				for _, idx := range chunk {
					byID[res[idx].ID] = idx
					largs = append(largs, res[idx].ID)
				}
				lrows, err := e.DB.QueryContext(e.Ctx, `SELECT cl.card_id,l.color FROM card_labels cl JOIN labels l ON l.id=cl.label_id
					WHERE `+db.LabelOnBoard("l", "?1")+` AND cl.card_id IN (`+inPlaceholders(len(chunk))+`) ORDER BY l.position`, largs...)
				if err != nil {
					return nil, err
				}
				for lrows.Next() {
					var cid, col string
					if err := lrows.Scan(&cid, &col); err != nil {
						lrows.Close()
						return nil, err
					}
					if idx, ok := byID[cid]; ok && col != "" {
						res[idx].Colors = append(res[idx].Colors, col)
					}
				}
				if err := lrows.Err(); err != nil {
					lrows.Close()
					return nil, err
				}
				lrows.Close()
			}
		}
		return res, nil
	}

	// Pad SQL bounds by ±1 day in UTC so timestamps near midnight in any IANA timezone (UTC-12..UTC+14)
	// are always fetched and then bucketed & filtered precisely in loc.
	sqlFrom := from.AddDate(0, 0, -1).Format("2006-01-02")
	sqlToExcl := to.AddDate(0, 0, 2).Format("2006-01-02")
	cargs := append(append([]any{}, bargs...), sqlFrom, sqlToExcl)
	out.Cards, err = load(true, `SELECT c.id,c.name,p.board_id,c.start_date,c.due_date,c.closed_at,`+calExpr+` AS cal_date,c.is_due_completed,c.is_closed,(l.type='archive'),p.list_id
		FROM card_placements p
		JOIN cards c ON c.id=p.card_id
		JOIN lists l ON l.id=p.list_id
		JOIN boards b ON b.id=p.board_id
		WHERE p.board_id IN (`+bph+`) AND `+calExpr+`>=? AND `+calExpr+`<? AND c.is_draft=0 AND c.is_template=0 AND `+calListTypePred(show)+calStateWhere(state)+`
		ORDER BY cal_date, c.id, p.is_home DESC, b.position, b.id`, cargs...)
	if err != nil {
		return ProjectCalendarOut{}, err
	}
	// The No due date rail exists to schedule open cards. It keeps showing open cards for state=open and
	// state=all (a closed card is not something to schedule); state=closed leaves it empty rather than
	// inventing a closed unscheduled rail.
	if state != "closed" {
		out.Unscheduled, err = load(false, `SELECT c.id,c.name,p.board_id,c.start_date,c.due_date,c.closed_at,NULL,c.is_due_completed,c.is_closed,(l.type='archive'),p.list_id
			FROM card_placements p
			JOIN cards c ON c.id=p.card_id
			JOIN lists l ON l.id=p.list_id
			JOIN boards b ON b.id=p.board_id
			WHERE p.board_id IN (`+bph+`) AND `+calUnschedPred(show)+calStateWhere(state)+` AND c.is_draft=0 AND c.is_template=0
			ORDER BY (l.type='archive') ASC, c.updated_at DESC, c.id DESC, p.is_home DESC, b.position, b.id LIMIT 100`, bargs...)
		if err != nil {
			return ProjectCalendarOut{}, err
		}
	}
	return out, nil
}

func projectAgendaOp(e *ops.Env, in ProjectAgendaIn) (ProjectAgendaOut, error) {
	projName, viewable, activeIDs, err := projectBoardsViewable(e, in.ProjectID, in.BoardID, in.IncludeSubprojects)
	if err != nil {
		return ProjectAgendaOut{}, err
	}
	show, err := normalizeCalShow(in.Show)
	if err != nil {
		return ProjectAgendaOut{}, err
	}
	return loadProjectAgenda(e, in.ProjectID, projName, viewable, activeIDs, in.From, in.To, show, false, viewerLocation(e, false))
}

func loadProjectAgenda(e *ops.Env, projectID, projName string, viewable []projBoardMeta, activeIDs []string, fromIn, toIn, show string, publicPrivacy bool, loc *time.Location) (ProjectAgendaOut, error) {
	if loc == nil {
		loc = auth.DefaultLocation()
	}
	todayStr := localToday(calNow(), loc)
	today, _ := time.Parse("2006-01-02", todayStr)
	toDate := today
	if strings.TrimSpace(toIn) != "" {
		t, err := time.Parse("2006-01-02", strings.TrimSpace(toIn))
		if err != nil {
			return ProjectAgendaOut{}, ops.Invalid("to must be YYYY-MM-DD")
		}
		toDate = t
	}
	fromDate := toDate.AddDate(0, 0, -6)
	if strings.TrimSpace(fromIn) != "" {
		t, err := time.Parse("2006-01-02", strings.TrimSpace(fromIn))
		if err != nil {
			return ProjectAgendaOut{}, ops.Invalid("from must be YYYY-MM-DD")
		}
		fromDate = t
	}
	if fromDate.After(toDate) {
		return ProjectAgendaOut{}, ops.Invalid("from must be on or before to")
	}
	if toDate.Sub(fromDate) > 366*24*time.Hour {
		return ProjectAgendaOut{}, ops.Invalid("date range cannot exceed 366 days")
	}

	fromStr := fromDate.Format("2006-01-02")
	toStr := toDate.Format("2006-01-02")

	out := ProjectAgendaOut{
		ProjectID:   projectID,
		ProjectName: projName,
		From:        fromStr,
		To:          toStr,
		Boards:      make([]ProjectAgendaBoard, 0, len(viewable)),
		Items:       []AgendaItem{},
	}
	bmeta := make(map[string]projBoardMeta, len(viewable))
	bIdx := make(map[string]int, len(viewable))
	allViewIDs := make([]any, 0, len(viewable))
	for i, b := range viewable {
		out.Boards = append(out.Boards, ProjectAgendaBoard{ID: b.ID, Name: b.Name, Color: b.Color, ProjectID: b.ProjectID, ProjectName: b.ProjectName, Selected: b.Selected})
		bmeta[b.ID] = b
		bIdx[b.ID] = i
		allViewIDs = append(allViewIDs, b.ID)
	}
	if len(viewable) == 0 {
		return out, nil
	}

	// Pad SQL range by ±1 day so timestamps near midnight in loc are never dropped before local-day bucketing.
	sqlFrom := fromDate.AddDate(0, 0, -1).Format("2006-01-02")
	sqlToExcl := toDate.AddDate(0, 0, 2).Format("2006-01-02")

	activeSet := make(map[string]bool, len(activeIDs))
	for _, id := range activeIDs {
		activeSet[id] = true
	}

	// Per-board completed counts across all viewable boards (for the filter pills) and true active total.
	cntArgs := append(append([]any{}, allViewIDs...), sqlFrom, sqlToExcl)
	crows, err := e.DB.QueryContext(e.Ctx, `SELECT p.board_id, c.id, c.closed_at
		FROM card_placements p
		JOIN cards c ON c.id=p.card_id
		JOIN lists l ON l.id=p.list_id
		WHERE p.board_id IN (`+inPlaceholders(len(viewable))+`) AND c.is_closed=1 AND c.closed_at>=? AND c.closed_at<? AND c.is_draft=0 AND c.is_template=0 AND `+calListTypePred(show), cntArgs...)
	if err != nil {
		return ProjectAgendaOut{}, err
	}
	seenPerBoard := make(map[string]map[string]bool, len(viewable))
	seenActive := map[string]bool{}
	for crows.Next() {
		var bid, cid, closedAt string
		if err := crows.Scan(&bid, &cid, &closedAt); err != nil {
			crows.Close()
			return ProjectAgendaOut{}, err
		}
		day := localDayOf(closedAt, loc)
		if day < fromStr || day > toStr {
			continue
		}
		if m := seenPerBoard[bid]; m == nil {
			seenPerBoard[bid] = map[string]bool{cid: true}
			if i, ok := bIdx[bid]; ok {
				out.Boards[i].Completed++
			}
		} else if !m[cid] {
			m[cid] = true
			if i, ok := bIdx[bid]; ok {
				out.Boards[i].Completed++
			}
		}
		if activeSet[bid] {
			seenActive[cid] = true
		}
	}
	if err := crows.Err(); err != nil {
		crows.Close()
		return ProjectAgendaOut{}, err
	}
	crows.Close()
	out.Total = len(seenActive)

	if len(activeIDs) == 0 || out.Total == 0 {
		return out, nil
	}

	bargs := make([]any, len(activeIDs))
	for i, id := range activeIDs {
		bargs[i] = id
	}
	qargs := append(append([]any{}, bargs...), sqlFrom, sqlToExcl)
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT c.id,c.name,p.board_id,p.list_id,COALESCE(l.name,l.type),c.closed_at,c.start_date,c.due_date,(l.type='archive')
		FROM card_placements p
		JOIN cards c ON c.id=p.card_id
		JOIN lists l ON l.id=p.list_id
		JOIN boards b ON b.id=p.board_id
		WHERE p.board_id IN (`+inPlaceholders(len(activeIDs))+`) AND c.is_closed=1 AND c.closed_at>=? AND c.closed_at<? AND c.is_draft=0 AND c.is_template=0 AND `+calListTypePred(show)+`
		ORDER BY c.closed_at DESC, c.id DESC, p.is_home DESC, b.position, b.id`, qargs...)
	if err != nil {
		return ProjectAgendaOut{}, err
	}
	seen := map[string]bool{}
	for rows.Next() {
		var it AgendaItem
		var start, due *string
		if err := rows.Scan(&it.ID, &it.Name, &it.BoardID, &it.ListID, &it.ListName, &it.ClosedAt, &start, &due, &it.IsArchived); err != nil {
			rows.Close()
			return ProjectAgendaOut{}, err
		}
		if seen[it.ID] {
			continue
		}
		day := localDayOf(it.ClosedAt, loc)
		if day < fromStr || day > toStr {
			continue
		}
		seen[it.ID] = true
		if len(out.Items) >= calDisplayLimit {
			break
		}
		if bm, ok := bmeta[it.BoardID]; ok {
			it.BoardName, it.BoardColor = bm.Name, bm.Color
		}
		if start != nil {
			it.StartDate = *start
		}
		if due != nil {
			it.DueDate = *due
		}
		it.Labels = []AgendaLabel{}
		it.Members = []AgendaMember{}
		out.Items = append(out.Items, it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ProjectAgendaOut{}, err
	}
	rows.Close()
	out.Shown = len(out.Items)
	out.Truncated = out.Total > out.Shown
	if len(out.Items) == 0 {
		return out, nil
	}

	// Batch-load labels (scoped to each item's board) and assignees.
	byBoard := map[string][]int{}
	allCardIDs := make([]string, len(out.Items))
	itemByID := make(map[string]int, len(out.Items))
	for i, it := range out.Items {
		byBoard[it.BoardID] = append(byBoard[it.BoardID], i)
		allCardIDs[i] = it.ID
		itemByID[it.ID] = i
	}
	for bid, idxs := range byBoard {
		for start := 0; start < len(idxs); start += cardBatchSize {
			chunk := idxs[start:min(start+cardBatchSize, len(idxs))]
			largs := make([]any, 0, len(chunk)+1)
			largs = append(largs, bid)
			cIdx := make(map[string]int, len(chunk))
			for _, idx := range chunk {
				cIdx[out.Items[idx].ID] = idx
				largs = append(largs, out.Items[idx].ID)
			}
			lrows, err := e.DB.QueryContext(e.Ctx, `SELECT cl.card_id,COALESCE(l.name,''),l.color,l.pattern,l.icon FROM card_labels cl JOIN labels l ON l.id=cl.label_id
				WHERE `+db.LabelOnBoard("l", "?1")+` AND cl.card_id IN (`+inPlaceholders(len(chunk))+`) ORDER BY l.position`, largs...)
			if err != nil {
				return ProjectAgendaOut{}, err
			}
			for lrows.Next() {
				var cid, name, col, pat, ico string
				if err := lrows.Scan(&cid, &name, &col, &pat, &ico); err != nil {
					lrows.Close()
					return ProjectAgendaOut{}, err
				}
				if idx, ok := cIdx[cid]; ok {
					out.Items[idx].Labels = append(out.Items[idx].Labels, AgendaLabel{Name: name, Color: col, Pattern: pat, Icon: ico})
				}
			}
			if err := lrows.Err(); err != nil {
				lrows.Close()
				return ProjectAgendaOut{}, err
			}
			lrows.Close()
		}
	}
	for start := 0; start < len(allCardIDs); start += cardBatchSize {
		chunk := allCardIDs[start:min(start+cardBatchSize, len(allCardIDs))]
		margs := make([]any, len(chunk))
		for i, id := range chunk {
			margs[i] = id
		}
		mrows, err := e.DB.QueryContext(e.Ctx, `SELECT cm.card_id,u.id,u.name,u.is_agent,COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,'') FROM card_memberships cm JOIN users u ON u.id=cm.user_id
			WHERE cm.card_id IN (`+inPlaceholders(len(chunk))+`) ORDER BY u.name, u.id`, margs...)
		if err != nil {
			return ProjectAgendaOut{}, err
		}
		for mrows.Next() {
			var cid, mode, alias string
			var isAgent bool
			var m AgendaMember
			if err := mrows.Scan(&cid, &m.ID, &m.Name, &isAgent, &mode, &alias); err != nil {
				mrows.Close()
				return ProjectAgendaOut{}, err
			}
			if publicPrivacy && !isAgent {
				shown, anon := auth.PublicIdentity(m.Name, mode, alias)
				m.Name, m.Anon = shown, anon
				if anon {
					m.ID = ""
				}
			}
			if idx, ok := itemByID[cid]; ok {
				out.Items[idx].Members = append(out.Items[idx].Members, m)
			}
		}
		if err := mrows.Err(); err != nil {
			mrows.Close()
			return ProjectAgendaOut{}, err
		}
		mrows.Close()
	}

	return out, nil
}

// ---- UI handler for GET /projects/{id}/calendar ----

type projCalDay struct {
	Date    string
	Num     int
	InMonth bool
	Today   bool
	Cards   []projCalChip
}

type projCalChip struct {
	ProjectCalCard
	BoardStyle template.CSS
	Tip        calTiming
}

type projBoardPill struct {
	ID          string
	Name        string
	ProjectID   string
	ProjectName string
	Style       template.CSS
	Selected    bool
	Count       int
	Href        string
}

type agendaDayGroup struct {
	Date  string
	Label string
	Items []agendaRow
}

type agendaRow struct {
	AgendaItem
	BoardStyle template.CSS
	TimeLabel  string
	Tip        calTiming
}

type agendaPreset struct {
	Label  string
	Href   string
	Active bool
}

type calShowPill struct {
	Label    string
	Href     string
	Selected bool
}

func boardColorStyle(hex string) template.CSS {
	if c, err := boards.NormalizeColor(hex); err == nil && c != "" {
		return template.CSS("--bc:" + c)
	}
	return ""
}

func projCalURLAt(calBase, view, month, from, to, boardFilter, showFilter string) string {
	return projCalURLAtScope(calBase, view, month, from, to, boardFilter, showFilter, "", false)
}

// projCalURLAtScope builds a project calendar URL; stateFilter adds state=closed|all (open is the default and
// omitted); includeSubprojects adds subprojects=1 so the sub-project toggle survives every in-page navigation.
func projCalURLAtScope(calBase, view, month, from, to, boardFilter, showFilter, stateFilter string, includeSubprojects bool) string {
	v := url.Values{}
	switch view {
	case "agenda":
		v.Set("view", "agenda")
		if from != "" {
			v.Set("from", from)
		}
		if to != "" {
			v.Set("to", to)
		}
	case "day":
		v.Set("view", "day")
		if from != "" {
			v.Set("date", from)
		}
	default:
		if month != "" {
			v.Set("month", month)
		}
	}
	if boardFilter != "" {
		v.Set("board", boardFilter)
	}
	if showFilter != "" && showFilter != "active" {
		v.Set("show", showFilter)
	}
	if stateFilter != "" && stateFilter != "open" {
		v.Set("state", stateFilter)
	}
	if includeSubprojects {
		v.Set("subprojects", "1")
	}
	if q := v.Encode(); q != "" {
		return calBase + "?" + q
	}
	return calBase
}

func calShowFilters(calBase, view, month, from, to, boardFilter, curShow string) []calShowPill {
	return calShowFiltersScope(calBase, view, month, from, to, boardFilter, curShow, "", false)
}

func calShowFiltersScope(calBase, view, month, from, to, boardFilter, curShow, stateFilter string, includeSubprojects bool) []calShowPill {
	specs := []struct{ val, label string }{
		{"active", "Active"},
		{"archived", "Archived"},
		{"all", "All"},
	}
	out := make([]calShowPill, 0, len(specs))
	for _, sp := range specs {
		out = append(out, calShowPill{
			Label:    sp.label,
			Href:     projCalURLAtScope(calBase, view, month, from, to, boardFilter, sp.val, stateFilter, includeSubprojects),
			Selected: curShow == sp.val,
		})
	}
	return out
}

// calStateFiltersScope builds the card-state pills (Open/Closed/All). Open is the default and its links omit
// state, but the Open pill is still the selected one.
func calStateFiltersScope(calBase, view, month, from, to, boardFilter, curShow, curState string, includeSubprojects bool) []calShowPill {
	specs := []struct{ val, label string }{
		{"open", "Open"},
		{"closed", "Closed"},
		{"all", "All"},
	}
	out := make([]calShowPill, 0, len(specs))
	for _, sp := range specs {
		out = append(out, calShowPill{
			Label:    sp.label,
			Href:     projCalURLAtScope(calBase, view, month, from, to, boardFilter, curShow, sp.val, includeSubprojects),
			Selected: curState == sp.val,
		})
	}
	return out
}

// calBoardFilterQuery reads the board filter from a calendar URL. The dropdown submits one `board` value per checked
// box; the older single `board`/`boardId` comma form still works. Values are trimmed, split and de-duplicated.
func calBoardFilterQuery(q url.Values) string {
	vals := q["board"]
	if len(vals) == 0 {
		vals = q["boardId"]
	}
	var out []string
	seen := map[string]bool{}
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			bid := strings.TrimSpace(part)
			if bid != "" && !seen[bid] {
				seen[bid] = true
				out = append(out, bid)
			}
		}
	}
	return strings.Join(out, ",")
}

// calRootBoardFilter drops board ids that belong to the caller's viewable sub-project boards.
// The dropdown can submit sub-project board ids together with an unchecked "Include sub-projects" box;
// dropping only viewable sub-project boards keeps that page useful instead of a 404 while ensuring
// hidden boards and unknown ids both fall through to projectBoardsViewable -> 404 uniformly.
func calRootBoardFilter(e *ops.Env, projectID, boardFilter string) string {
	if strings.TrimSpace(boardFilter) == "" {
		return ""
	}
	subProjects := authz.VisibleSubtree(e, projectID)
	if len(subProjects) == 0 {
		return boardFilter
	}
	args := make([]any, len(subProjects))
	for i, id := range subProjects {
		args[i] = id
	}
	var subIDs []string
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT id FROM boards WHERE project_id IN (`+inPlaceholders(len(subProjects))+`) AND is_template=0`, args...)
	if err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				subIDs = append(subIDs, id)
			}
		}
		rows.Close()
	}
	if len(subIDs) == 0 {
		return boardFilter
	}
	viewableSub := map[string]bool{}
	for id, lvl := range authz.BoardLevels(e, subIDs) {
		if lvl >= authz.View {
			viewableSub[id] = true
		}
	}
	if len(viewableSub) == 0 {
		return boardFilter
	}
	var keep []string
	for _, part := range strings.Split(boardFilter, ",") {
		bid := strings.TrimSpace(part)
		if bid != "" && !viewableSub[bid] {
			keep = append(keep, bid)
		}
	}
	return strings.Join(keep, ",")
}

// calBoardFilterLabel is the dropdown's summary: all boards when nothing is filtered, the board's name for one,
// or the number of selected boards.
func calBoardFilterLabel(viewable []projBoardMeta, activeIDs []string, boardFilter string) string {
	if strings.TrimSpace(boardFilter) == "" || len(activeIDs) == 0 {
		return "All boards"
	}
	if len(activeIDs) == 1 {
		for _, b := range viewable {
			if b.ID == activeIDs[0] {
				return b.Name
			}
		}
	}
	return fmt.Sprintf("Selected boards (%d)", len(activeIDs))
}

func parseCalBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on":
		return true
	}
	return false
}

type dayListRow struct {
	ID         string
	Name       string
	BoardID    string
	BoardName  string
	BoardStyle template.CSS
	ListName   string
	StartDate  string
	DueDate    string
	ClosedAt   string
	IsClosed   bool
	IsArchived bool
	TimeLabel  string
	Tip        calTiming
	Labels     []AgendaLabel
	Members    []AgendaMember
}

// loadProjectDayCards loads cards (open due OR closed on dayStr in loc, excluding trash) matching show and state
// across activeIDs, deduplicated per card, with labels and assignees attached. Returns up to calDisplayLimit rows
// along with the true total matching count and whether results were truncated.
func loadProjectDayCards(e *ops.Env, activeIDs []string, bmeta map[string]projBoardMeta, dayStr string, loc *time.Location, todayStr string, publicPrivacy bool, show, state string) ([]dayListRow, int, bool, error) {
	if len(activeIDs) == 0 {
		return nil, 0, false, nil
	}
	if state == "" {
		state = "open"
	}
	if loc == nil {
		loc = auth.DefaultLocation()
	}
	dayDate, err := time.Parse("2006-01-02", dayStr)
	if err != nil {
		return nil, 0, false, err
	}
	sqlFrom := dayDate.AddDate(0, 0, -1).Format("2006-01-02")
	sqlToExcl := dayDate.AddDate(0, 0, 2).Format("2006-01-02")
	bargs := make([]any, len(activeIDs))
	for i, id := range activeIDs {
		bargs[i] = id
	}
	qargs := append(append([]any{}, bargs...), sqlFrom, sqlToExcl)
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT c.id,c.name,p.board_id,COALESCE(l.name,l.type),c.start_date,c.due_date,c.closed_at,`+calExpr+` AS cal_date,c.is_closed,(l.type='archive')
		FROM card_placements p
		JOIN cards c ON c.id=p.card_id
		JOIN lists l ON l.id=p.list_id
		JOIN boards b ON b.id=p.board_id
		WHERE p.board_id IN (`+inPlaceholders(len(activeIDs))+`) AND `+calExpr+`>=? AND `+calExpr+`<? AND c.is_draft=0 AND c.is_template=0 AND `+calListTypePred(show)+calStateWhere(state)+`
		ORDER BY c.is_closed ASC, cal_date DESC, c.id DESC, p.is_home DESC, b.position, b.id`, qargs...)
	if err != nil {
		return nil, 0, false, err
	}
	var out []dayListRow
	seen := map[string]bool{}
	total := 0
	truncated := false
	for rows.Next() {
		var r dayListRow
		var start, due, closedAt, calDate *string
		if err := rows.Scan(&r.ID, &r.Name, &r.BoardID, &r.ListName, &start, &due, &closedAt, &calDate, &r.IsClosed, &r.IsArchived); err != nil {
			rows.Close()
			return nil, 0, false, err
		}
		if seen[r.ID] {
			continue
		}
		if calDate == nil || localDayOf(*calDate, loc) != dayStr {
			continue
		}
		seen[r.ID] = true
		total++
		if len(out) >= calDisplayLimit {
			truncated = true
			continue
		}
		if bm, ok := bmeta[r.BoardID]; ok {
			r.BoardName, r.BoardStyle = bm.Name, boardColorStyle(bm.Color)
		}
		if start != nil {
			r.StartDate = *start
		}
		if due != nil {
			r.DueDate = *due
		}
		if closedAt != nil {
			r.ClosedAt = *closedAt
		}
		r.TimeLabel = formatDayCardTime(r.IsClosed, r.ClosedAt, r.StartDate, r.DueDate, todayStr, loc)
		r.Tip = buildCalTiming(r.IsClosed, r.IsArchived, r.StartDate, r.DueDate, r.ClosedAt, todayStr, loc, r.BoardName, r.Name)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, false, err
	}
	rows.Close()
	if len(out) == 0 {
		return out, total, truncated, nil
	}
	byBoard := map[string][]int{}
	allIDs := make([]string, len(out))
	byID := make(map[string]int, len(out))
	for i, r := range out {
		byBoard[r.BoardID] = append(byBoard[r.BoardID], i)
		allIDs[i] = r.ID
		byID[r.ID] = i
	}
	for bid, idxs := range byBoard {
		for start := 0; start < len(idxs); start += cardBatchSize {
			chunk := idxs[start:min(start+cardBatchSize, len(idxs))]
			largs := make([]any, 0, len(chunk)+1)
			largs = append(largs, bid)
			cIdx := make(map[string]int, len(chunk))
			for _, idx := range chunk {
				cIdx[out[idx].ID] = idx
				largs = append(largs, out[idx].ID)
			}
			lrows, err := e.DB.QueryContext(e.Ctx, `SELECT cl.card_id,COALESCE(l.name,''),l.color,l.pattern,l.icon FROM card_labels cl JOIN labels l ON l.id=cl.label_id
				WHERE `+db.LabelOnBoard("l", "?1")+` AND cl.card_id IN (`+inPlaceholders(len(chunk))+`) ORDER BY l.position`, largs...)
			if err != nil {
				return nil, 0, false, err
			}
			for lrows.Next() {
				var cid, name, col, pat, ico string
				if err := lrows.Scan(&cid, &name, &col, &pat, &ico); err != nil {
					lrows.Close()
					return nil, 0, false, err
				}
				if idx, ok := cIdx[cid]; ok {
					out[idx].Labels = append(out[idx].Labels, AgendaLabel{Name: name, Color: col, Pattern: pat, Icon: ico})
				}
			}
			lrows.Close()
		}
	}
	for start := 0; start < len(allIDs); start += cardBatchSize {
		chunk := allIDs[start:min(start+cardBatchSize, len(allIDs))]
		margs := make([]any, len(chunk))
		for i, id := range chunk {
			margs[i] = id
		}
		mrows, err := e.DB.QueryContext(e.Ctx, `SELECT cm.card_id,u.id,u.name,u.is_agent,COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,'') FROM card_memberships cm JOIN users u ON u.id=cm.user_id
			WHERE cm.card_id IN (`+inPlaceholders(len(chunk))+`) ORDER BY u.name, u.id`, margs...)
		if err != nil {
			return nil, 0, false, err
		}
		for mrows.Next() {
			var cid, mode, alias string
			var isAgent bool
			var m AgendaMember
			if err := mrows.Scan(&cid, &m.ID, &m.Name, &isAgent, &mode, &alias); err != nil {
				mrows.Close()
				return nil, 0, false, err
			}
			if publicPrivacy && !isAgent {
				shown, anon := auth.PublicIdentity(m.Name, mode, alias)
				m.Name, m.Anon = shown, anon
				if anon {
					m.ID = ""
				}
			}
			if idx, ok := byID[cid]; ok {
				out[idx].Members = append(out[idx].Members, m)
			}
		}
		mrows.Close()
	}
	return out, total, truncated, nil
}

func uiProjectCalendar(c *web.Ctx) error {
	projectID := c.R.PathValue("id")
	q := c.R.URL.Query()
	boardFilter := calBoardFilterQuery(q)
	includeSubprojects := parseCalBool(q.Get("subprojects"))
	if !includeSubprojects {
		boardFilter = calRootBoardFilter(c.Env, projectID, boardFilter)
	}
	projName, viewable, activeIDs, err := projectBoardsViewable(c.Env, projectID, boardFilter, includeSubprojects)
	if err != nil {
		return err
	}
	return renderProjectCalendar(c, projectID, "/projects/"+projectID, false, projName, viewable, activeIDs, boardFilter, includeSubprojects)
}

func uiPublicProjectCalendar(c *web.Ctx, bySlug bool) error {
	ref := c.R.PathValue("token")
	if bySlug {
		ref = c.R.PathValue("slug")
	}
	p, err := projects.ResolvePublic(c.Env.Ctx, c.Env.DB, ref, bySlug)
	if err != nil {
		return err
	}
	bs, err := projects.PublicBoards(c.Env.Ctx, c.Env.DB, p.ID)
	if err != nil {
		return err
	}
	q := c.R.URL.Query()
	boardFilter := strings.TrimSpace(q.Get("board"))
	if boardFilter == "" {
		boardFilter = strings.TrimSpace(q.Get("boardId"))
	}
	var viewable []projBoardMeta
	byID := map[string]int{}
	for _, b := range bs {
		col, _ := boards.NormalizeColor(b.Color)
		byID[b.ID] = len(viewable)
		viewable = append(viewable, projBoardMeta{ID: b.ID, Name: b.Name, Color: col, CanEdit: false})
	}
	want := map[string]bool{}
	if boardFilter != "" {
		for _, part := range strings.Split(boardFilter, ",") {
			bid := strings.TrimSpace(part)
			if bid == "" {
				continue
			}
			if _, ok := byID[bid]; !ok {
				return ops.NotFound("board")
			}
			want[bid] = true
		}
	}
	var activeIDs []string
	for i := range viewable {
		if len(want) == 0 || want[viewable[i].ID] {
			if len(want) > 0 {
				viewable[i].Selected = true
			}
			activeIDs = append(activeIDs, viewable[i].ID)
		}
	}
	c.W.Header().Set("Cache-Control", "no-store")
	return renderProjectCalendar(c, p.ID, p.BasePrefix, true, p.Name, viewable, activeIDs, boardFilter, false)
}

func renderProjectCalendar(c *web.Ctx, projectID, basePrefix string, isPublic bool, projName string, viewable []projBoardMeta, activeIDs []string, boardFilter string, includeSubprojects bool) error {
	q := c.R.URL.Query()
	view := q.Get("view")
	if view != "agenda" && view != "day" {
		view = "calendar"
	}
	show := parseCalShowUI(q.Get("show"))
	state := parseCalStateUI(q.Get("state"))
	stateParam := state
	if isPublic {
		// Public calendars keep showing open and closed cards; the state selector is private-only,
		// so public URLs and form inputs omit state.
		state = "all"
		stateParam = ""
	}
	month := strings.TrimSpace(q.Get("month"))
	dateQ := strings.TrimSpace(q.Get("date"))
	fromQ := strings.TrimSpace(q.Get("from"))
	toQ := strings.TrimSpace(q.Get("to"))

	calBase := basePrefix + "/calendar"
	avatarPrefix := "/avatars"
	if isPublic {
		avatarPrefix = basePrefix + "/avatars"
	}
	loc := viewerLocation(c.Env, isPublic)
	todayStr := localToday(calNow(), loc)
	hasSubprojects := false
	if !isPublic {
		hasSubprojects = len(authz.VisibleSubtree(c.Env, projectID)) > 0
	}
	data := map[string]any{
		"ProjectID":          projectID,
		"ProjectName":        projName,
		"BasePrefix":         basePrefix,
		"CalBase":            calBase,
		"AvatarPrefix":       avatarPrefix,
		"IsPublic":           isPublic,
		"View":               view,
		"BoardFilter":        boardFilter,
		"BoardFilterLabel":   calBoardFilterLabel(viewable, activeIDs, boardFilter),
		"Show":               show,
		"IncludeSubprojects": includeSubprojects,
		"HasSubprojects":     hasSubprojects,
	}

	if view == "day" {
		dayDate, err := time.Parse("2006-01-02", dateQ)
		if err != nil {
			dayDate, _ = time.Parse("2006-01-02", todayStr)
		}
		dayStr := dayDate.Format("2006-01-02")
		nextDayStr := dayDate.AddDate(0, 0, 1).Format("2006-01-02")
		prevDayStr := dayDate.AddDate(0, 0, -1).Format("2006-01-02")
		monthStr := dayDate.Format("2006-01")

		bmeta := make(map[string]projBoardMeta, len(viewable))
		allViewIDs := make([]any, 0, len(viewable))
		for _, b := range viewable {
			bmeta[b.ID] = b
			allViewIDs = append(allViewIDs, b.ID)
		}
		counts := map[string]int{}
		allDayTotal := 0
		if len(viewable) > 0 {
			sqlFrom := dayDate.AddDate(0, 0, -1).Format("2006-01-02")
			sqlToExcl := dayDate.AddDate(0, 0, 2).Format("2006-01-02")
			cargs := append(append([]any{}, allViewIDs...), sqlFrom, sqlToExcl)
			if crows, err := c.Env.DB.QueryContext(c.R.Context(), `SELECT p.board_id, c.id, `+calExpr+`
				FROM card_placements p JOIN cards c ON c.id=p.card_id JOIN lists l ON l.id=p.list_id
				WHERE p.board_id IN (`+inPlaceholders(len(viewable))+`) AND `+calExpr+`>=? AND `+calExpr+`<? AND c.is_draft=0 AND c.is_template=0 AND `+calListTypePred(show)+calStateWhere(state), cargs...); err == nil {
				seenBoard := make(map[string]map[string]bool, len(viewable))
				seenAll := map[string]bool{}
				for crows.Next() {
					var bid, cid string
					var calDate *string
					if crows.Scan(&bid, &cid, &calDate) == nil && calDate != nil && localDayOf(*calDate, loc) == dayStr {
						if seenBoard[bid] == nil {
							seenBoard[bid] = map[string]bool{cid: true}
							counts[bid]++
						} else if !seenBoard[bid][cid] {
							seenBoard[bid][cid] = true
							counts[bid]++
						}
						seenAll[cid] = true
					}
				}
				crows.Close()
				allDayTotal = len(seenAll)
			}
		}
		items, total, truncated, err := loadProjectDayCards(c.Env, activeIDs, bmeta, dayStr, loc, todayStr, isPublic, show, state)
		if err != nil {
			return err
		}
		var pills []projBoardPill
		for _, b := range viewable {
			href := projCalURLAtScope(calBase, "day", "", dayStr, "", b.ID, show, stateParam, includeSubprojects)
			if b.Selected && boardFilter == b.ID {
				href = projCalURLAtScope(calBase, "day", "", dayStr, "", "", show, stateParam, includeSubprojects)
			}
			pills = append(pills, projBoardPill{
				ID: b.ID, Name: b.Name, ProjectID: b.ProjectID, ProjectName: b.ProjectName, Style: boardColorStyle(b.Color), Selected: b.Selected, Count: counts[b.ID], Href: href,
			})
		}
		data["Date"] = dayStr
		data["DayTitle"] = dayDate.Format("Monday, January 2, 2006")
		data["State"] = stateParam
		data["PrevDayHref"] = projCalURLAtScope(calBase, "day", "", prevDayStr, "", boardFilter, show, stateParam, includeSubprojects)
		data["NextDayHref"] = projCalURLAtScope(calBase, "day", "", nextDayStr, "", boardFilter, show, stateParam, includeSubprojects)
		data["TodayHref"] = projCalURLAtScope(calBase, "day", "", todayStr, "", boardFilter, show, stateParam, includeSubprojects)
		data["CalendarHref"] = projCalURLAtScope(calBase, "calendar", monthStr, "", "", boardFilter, show, stateParam, includeSubprojects)
		data["DayHref"] = projCalURLAtScope(calBase, "day", "", dayStr, "", boardFilter, show, stateParam, includeSubprojects)
		data["AgendaHref"] = projCalURLAtScope(calBase, "agenda", "", dayStr, dayStr, boardFilter, show, "", includeSubprojects)
		data["AllBoardsHref"] = projCalURLAtScope(calBase, "day", "", dayStr, "", "", show, stateParam, includeSubprojects)
		data["StateFilters"] = calStateFiltersScope(calBase, "day", "", dayStr, "", boardFilter, show, stateParam, includeSubprojects)
		data["ShowFilters"] = calShowFiltersScope(calBase, "day", "", dayStr, "", boardFilter, show, stateParam, includeSubprojects)
		data["AllDayTotal"] = allDayTotal
		data["Boards"] = pills
		data["DayItems"] = items
		data["Total"] = total
		data["Shown"] = len(items)
		data["Truncated"] = truncated
		return c.Render("cards_project_calendar.html", data)
	}

	if view == "agenda" {
		out, err := loadProjectAgenda(c.Env, projectID, projName, viewable, activeIDs, fromQ, toQ, show, isPublic, loc)
		if err != nil {
			return err
		}
		data["From"] = out.From
		data["To"] = out.To
		data["Total"] = out.Total
		data["Shown"] = out.Shown
		data["Truncated"] = out.Truncated
		data["CalendarHref"] = projCalURLAtScope(calBase, "calendar", "", "", "", boardFilter, show, "", includeSubprojects)
		data["DayHref"] = projCalURLAtScope(calBase, "day", "", out.To, "", boardFilter, show, "", includeSubprojects)
		data["AgendaHref"] = projCalURLAtScope(calBase, "agenda", "", out.From, out.To, boardFilter, show, "", includeSubprojects)
		data["AllBoardsHref"] = projCalURLAtScope(calBase, "agenda", "", out.From, out.To, "", show, "", includeSubprojects)
		data["ShowFilters"] = calShowFiltersScope(calBase, "agenda", "", out.From, out.To, boardFilter, show, "", includeSubprojects)

		var pills []projBoardPill
		allCompleted := 0
		for _, b := range out.Boards {
			allCompleted += b.Completed
			href := projCalURLAtScope(calBase, "agenda", "", out.From, out.To, b.ID, show, "", includeSubprojects)
			if b.Selected && boardFilter == b.ID {
				href = projCalURLAtScope(calBase, "agenda", "", out.From, out.To, "", show, "", includeSubprojects)
			}
			pills = append(pills, projBoardPill{
				ID: b.ID, Name: b.Name, ProjectID: b.ProjectID, ProjectName: b.ProjectName, Style: boardColorStyle(b.Color), Selected: b.Selected, Count: b.Completed, Href: href,
			})
		}
		data["Boards"] = pills
		data["AllCompleted"] = allCompleted

		today, _ := time.Parse("2006-01-02", todayStr)
		monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
		lastMonthEnd := monthStart.AddDate(0, 0, -1)
		lastMonthStart := time.Date(lastMonthEnd.Year(), lastMonthEnd.Month(), 1, 0, 0, 0, 0, time.UTC)
		presetSpecs := []struct{ label, from, to string }{
			{"Today", todayStr, todayStr},
			{"Last 7 days", today.AddDate(0, 0, -6).Format("2006-01-02"), todayStr},
			{"Last 14 days", today.AddDate(0, 0, -13).Format("2006-01-02"), todayStr},
			{"Last 30 days", today.AddDate(0, 0, -29).Format("2006-01-02"), todayStr},
			{"This month", monthStart.Format("2006-01-02"), todayStr},
			{"Last month", lastMonthStart.Format("2006-01-02"), lastMonthEnd.Format("2006-01-02")},
		}
		var presets []agendaPreset
		for _, ps := range presetSpecs {
			presets = append(presets, agendaPreset{
				Label:  ps.label,
				Href:   projCalURLAtScope(calBase, "agenda", "", ps.from, ps.to, boardFilter, show, "", includeSubprojects),
				Active: out.From == ps.from && out.To == ps.to,
			})
		}
		data["Presets"] = presets

		if ft, err1 := time.Parse("2006-01-02", out.From); err1 == nil {
			if tt, err2 := time.Parse("2006-01-02", out.To); err2 == nil {
				if out.From == out.To {
					data["RangeLabel"] = ft.Format("Jan 2, 2006")
				} else if ft.Year() == tt.Year() {
					data["RangeLabel"] = fmt.Sprintf("%s – %s", ft.Format("Jan 2"), tt.Format("Jan 2, 2006"))
				} else {
					data["RangeLabel"] = fmt.Sprintf("%s – %s", ft.Format("Jan 2, 2006"), tt.Format("Jan 2, 2006"))
				}
			}
		}

		var groups []agendaDayGroup
		idxByDay := map[string]int{}
		for _, it := range out.Items {
			day := localDayOf(it.ClosedAt, loc)
			gIdx, ok := idxByDay[day]
			if !ok {
				label := day
				if dt, err := time.Parse("2006-01-02", day); err == nil {
					label = dt.Format("Monday, Jan 2, 2006")
				}
				gIdx = len(groups)
				idxByDay[day] = gIdx
				groups = append(groups, agendaDayGroup{Date: day, Label: label})
			}
			groups[gIdx].Items = append(groups[gIdx].Items, agendaRow{
				AgendaItem: it,
				BoardStyle: boardColorStyle(it.BoardColor),
				TimeLabel:  formatLocalTime(it.ClosedAt, loc),
				Tip:        buildCalTiming(true, it.IsArchived, it.StartDate, it.DueDate, it.ClosedAt, todayStr, loc, it.BoardName, it.Name),
			})
		}
		data["Groups"] = groups
		return c.Render("cards_project_calendar.html", data)
	}

	out, err := loadProjectCalendar(c.Env, projectID, projName, viewable, activeIDs, month, show, state, loc)
	if err != nil {
		return err
	}
	first, _ := time.Parse("2006-01", out.Month)
	from, _ := time.Parse("2006-01-02", out.From)
	to, _ := time.Parse("2006-01-02", out.To)
	byDay := map[string][]projCalChip{}
	for _, cd := range out.Cards {
		day := localDayOf(cd.CalendarDate, loc)
		byDay[day] = append(byDay[day], projCalChip{
			ProjectCalCard: cd,
			BoardStyle:     boardColorStyle(cd.BoardColor),
			Tip:            buildCalTiming(cd.IsClosed, cd.IsArchived, cd.StartDate, cd.DueDate, cd.ClosedAt, todayStr, loc, cd.BoardName, cd.Name),
		})
	}
	var days []projCalDay
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		k := d.Format("2006-01-02")
		days = append(days, projCalDay{Date: k, Num: d.Day(), InMonth: d.Month() == first.Month(), Today: k == todayStr, Cards: byDay[k]})
	}
	var unsched []projCalChip
	for _, cd := range out.Unscheduled {
		unsched = append(unsched, projCalChip{
			ProjectCalCard: cd,
			BoardStyle:     boardColorStyle(cd.BoardColor),
			Tip:            buildCalTiming(cd.IsClosed, cd.IsArchived, cd.StartDate, cd.DueDate, cd.ClosedAt, todayStr, loc, cd.BoardName, cd.Name),
		})
	}
	var pills []projBoardPill
	for _, b := range out.Boards {
		href := projCalURLAtScope(calBase, "calendar", out.Month, "", "", b.ID, show, stateParam, includeSubprojects)
		if b.Selected && boardFilter == b.ID {
			href = projCalURLAtScope(calBase, "calendar", out.Month, "", "", "", show, stateParam, includeSubprojects)
		}
		pills = append(pills, projBoardPill{
			ID: b.ID, Name: b.Name, ProjectID: b.ProjectID, ProjectName: b.ProjectName, Style: boardColorStyle(b.Color), Selected: b.Selected, Href: href,
		})
	}
	data["Title"] = first.Format("January 2006")
	data["State"] = stateParam
	data["PrevHref"] = projCalURLAtScope(calBase, "calendar", first.AddDate(0, -1, 0).Format("2006-01"), "", "", boardFilter, show, stateParam, includeSubprojects)
	data["NextHref"] = projCalURLAtScope(calBase, "calendar", first.AddDate(0, 1, 0).Format("2006-01"), "", "", boardFilter, show, stateParam, includeSubprojects)
	data["TodayHref"] = projCalURLAtScope(calBase, "calendar", "", "", "", boardFilter, show, stateParam, includeSubprojects)
	data["CalendarHref"] = projCalURLAtScope(calBase, "calendar", out.Month, "", "", boardFilter, show, stateParam, includeSubprojects)
	data["DayHref"] = projCalURLAtScope(calBase, "day", "", todayStr, "", boardFilter, show, stateParam, includeSubprojects)
	data["AgendaHref"] = projCalURLAtScope(calBase, "agenda", "", "", "", boardFilter, show, "", includeSubprojects)
	data["AllBoardsHref"] = projCalURLAtScope(calBase, "calendar", out.Month, "", "", "", show, stateParam, includeSubprojects)
	data["StateFilters"] = calStateFiltersScope(calBase, "calendar", out.Month, "", "", boardFilter, show, stateParam, includeSubprojects)
	data["ShowFilters"] = calShowFiltersScope(calBase, "calendar", out.Month, "", "", boardFilter, show, stateParam, includeSubprojects)
	data["Month"] = out.Month
	data["Weeks"] = len(days) / 7
	data["Weekdays"] = []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
	data["Days"] = days
	data["Unscheduled"] = unsched
	data["Boards"] = pills
	return c.Render("cards_project_calendar.html", data)
}
