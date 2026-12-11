package boards

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

// BoardStats is the at-a-glance state of one board: what the project page tiles show and what board.stats returns.
// Counts only; never card names. Cards are counted the way the board view shows them: lists of type active and
// closed, no drafts (Inbox cards are drafts), no card templates, nothing in archive or trash.
type BoardStats struct {
	BoardID        string       `json:"boardId"`
	Name           string       `json:"name"`
	Open           int          `json:"open" desc:"cards not closed in columns that count as open (a live claim always counts)"`
	NotOpen        int          `json:"notOpen" desc:"cards not closed in columns excluded from open counts (claimed cards count as open instead)"`
	Total          int          `json:"total" desc:"counted cards: open + not open + done"`
	Done           int          `json:"done" desc:"closed cards (moved into a closed column or closed by hand)"`
	Overdue        int          `json:"overdue" desc:"open cards past their due date and not marked complete"`
	DueSoon        int          `json:"dueSoon" desc:"open cards due within 7 days, not marked complete"`
	Claimed        int          `json:"claimed" desc:"cards with a live claim (lease not expired)"`
	Listening      int          `json:"listening" desc:"listeners on the board's columns right now (open /events streams with lists=); 0 after a restart until they reconnect"`
	Members        int          `json:"members" desc:"people with a board membership, direct or via a group (agents not counted)"`
	MemberSample   []StatMember `json:"memberSample" desc:"up to 3 of those members, by name"`
	LastActivityAt string       `json:"lastActivityAt,omitempty" desc:"time of the newest activity-log entry (RFC3339); absent when there is none"`
	Activity7d     []int        `json:"activity7d" desc:"activity-log entries per 24 hours over the last 7 days, oldest first (last = past 24 hours)"`
	PerColumn      []ColumnStat `json:"perColumn" desc:"every active and closed column in board order with its card count"`
	position       float64
}

// ColumnStat is one active or closed column of a board, in board order.
type ColumnStat struct {
	ListID          string `json:"listId"`
	Name            string `json:"name"`
	Type            string `json:"type" desc:"active | closed"`
	ExcludeFromOpen bool   `json:"excludeFromOpen" desc:"this column is excluded from open counts"`
	Cards           int    `json:"cards" desc:"cards in the column (open and closed)"`
	Open            int    `json:"open"`
	NotOpen         int    `json:"notOpen"`
}

// StatMember is a board member shown on a tile (id for the avatar, name for its tooltip).
type StatMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Anon bool   `json:"anon,omitempty"`
}

// Cards returns the number of counted cards (open + not open + done).
func (s BoardStats) Cards() int { return s.Open + s.NotOpen + s.Done }

// statsWindow is the look-ahead for dueSoon and the look-back of Activity7d.
const statsWindow = 7 * 24 * time.Hour

var (
	statsNowMu sync.RWMutex
	statsNowFn = time.Now
)

func statsNow() time.Time {
	statsNowMu.RLock()
	fn := statsNowFn
	statsNowMu.RUnlock()
	return fn()
}

// SetStatsNowForTest overrides the clock used by Stats and ProjectStats and returns a restore func.
func SetStatsNowForTest(fn func() time.Time) func() {
	statsNowMu.Lock()
	prev := statsNowFn
	if fn == nil {
		statsNowFn = time.Now
	} else {
		statsNowFn = fn
	}
	statsNowMu.Unlock()
	return func() {
		statsNowMu.Lock()
		statsNowFn = prev
		statsNowMu.Unlock()
	}
}

// dueDateBounds computes timezone-aware local date boundaries for overdue and due-soon classification:
//   - date-only due_date (YYYY-MM-DD, len 10): < today is overdue; >= today && <= soonEnd is due soon
//   - timestamped due_date (RFC3339, len > 10): < todayStartUTC is overdue; >= todayStartUTC && < soonEndExclUTC is due soon
func dueDateBounds(now time.Time, loc *time.Location) (today, soonEnd, todayStartUTC, soonEndExclUTC string) {
	if loc == nil {
		loc = time.UTC
	}
	nowLoc := now.In(loc)
	todayStart := time.Date(nowLoc.Year(), nowLoc.Month(), nowLoc.Day(), 0, 0, 0, 0, loc)
	today = todayStart.Format("2006-01-02")
	soonEnd = todayStart.AddDate(0, 0, 7).Format("2006-01-02")
	todayStartUTC = todayStart.UTC().Format(time.RFC3339)
	soonEndExclUTC = todayStart.AddDate(0, 0, 8).UTC().Format(time.RFC3339)
	return
}

const (
	overdueCondSQL = `c.is_closed=0 AND COALESCE(c.due_date,'')<>'' AND COALESCE(c.is_due_completed,0)=0 AND ((length(c.due_date)=10 AND c.due_date<?) OR (length(c.due_date)>10 AND julianday(c.due_date)<julianday(?)))`
	dueSoonCondSQL = `c.is_closed=0 AND COALESCE(c.due_date,'')<>'' AND COALESCE(c.is_due_completed,0)=0 AND ((length(c.due_date)=10 AND c.due_date>=? AND c.due_date<=?) OR (length(c.due_date)>10 AND julianday(c.due_date)>=julianday(?) AND julianday(c.due_date)<julianday(?)))`
)

// Stats computes BoardStats for the given boards in a constant number of queries, whatever the number of boards
// (access via authz.BoardLevels, one boards+last-activity query, one grouped lists x cards query, one bounded
// 7-day activity query on the actions(board_id,created_at) index, one members query; listeners are in memory).
// Boards the caller cannot view, unknown ids and duplicates are simply absent from the result.
//
// Rules: open = is_closed=0, done = is_closed=1 (moved into a closed column or closed by hand); overdue and
// dueSoon (due within 7 days) count open cards whose due date is not marked complete; claimed = a live lease
// (claimed_until >= now); listening = distinct listeners on the board's columns right now; members = active,
// non-agent people with a direct or group membership; Activity7d = activity-log rows (any recorded action) per
// rolling 24-hour window, oldest first, the last entry being the past 24 hours.
func Stats(e *ops.Env, boardIDs []string) (map[string]BoardStats, error) {
	lv := authz.BoardLevels(e, boardIDs)
	var ids []string
	seen := map[string]bool{}
	for _, id := range boardIDs {
		if !seen[id] && lv[id] >= authz.View {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	uid := ""
	if e.User != nil {
		uid = e.User.UserID
	}
	loc := auth.UserLocation(e.Ctx, e.DB, uid)
	return statsForBoards(e.Ctx, e.DB, e.Hub, ids, false, loc, statsNow())
}

// StatsForBoards computes BoardStats for pre-validated boardIDs (used by both authz-checked Stats
// and token-validated public project pages). When publicPrivacy is true, member names follow each
// user's public display preference (default / alias / anonymous) and anonymous user IDs are hidden.
func StatsForBoards(ctx context.Context, d *db.DB, hub *realtime.Hub, ids []string, publicPrivacy bool) (map[string]BoardStats, error) {
	return statsForBoards(ctx, d, hub, ids, publicPrivacy, auth.DefaultLocation(), statsNow())
}

func statsForBoards(ctx context.Context, d *db.DB, hub *realtime.Hub, ids []string, publicPrivacy bool, loc *time.Location, now time.Time) (map[string]BoardStats, error) {
	out := map[string]BoardStats{}
	if len(ids) == 0 {
		return out, nil
	}
	in := "?" + strings.Repeat(",?", len(ids)-1)
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	with := func(pre ...any) []any { return append(append([]any{}, pre...), args...) }
	now = now.UTC()
	nowS := now.Format(time.RFC3339)
	today, soonEnd, todayStartUTC, soonEndExclUTC := dueDateBounds(now, loc)

	// 1. the boards, with the newest activity (MAX on the actions_board index: one index probe per board).
	rows, err := d.QueryContext(ctx, `SELECT b.id,b.name,b.position,COALESCE((SELECT MAX(a.created_at) FROM actions a WHERE a.board_id=b.id),'')
		FROM boards b WHERE b.id IN (`+in+`)`, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		s := BoardStats{MemberSample: []StatMember{}, Activity7d: make([]int, 7), PerColumn: []ColumnStat{}}
		if err := rows.Scan(&s.BoardID, &s.Name, &s.position, &s.LastActivityAt); err != nil {
			rows.Close()
			return nil, err
		}
		out[s.BoardID] = s
	}
	rows.Close()

	// 2. every active/closed column with its card counts (one grouped pass over all the boards).
	claimedSQL := `c.claimed_by IS NOT NULL AND c.claimed_until>=?`
	openSQL := `c.is_closed=0 AND (l.exclude_from_open=0 OR (` + claimedSQL + `))`
	rows, err = d.QueryContext(ctx, `SELECT l.board_id,l.id,COALESCE(l.name,''),l.type,COALESCE(l.exclude_from_open,0),
		COUNT(c.id),
		COALESCE(SUM(`+openSQL+`),0),
		COALESCE(SUM(c.is_closed=1),0),
		COALESCE(SUM(c.is_closed=0 AND l.exclude_from_open=1 AND NOT (`+claimedSQL+`)),0),
		COALESCE(SUM(`+overdueCondSQL+` AND (l.exclude_from_open=0 OR (`+claimedSQL+`))),0),
		COALESCE(SUM(`+dueSoonCondSQL+` AND (l.exclude_from_open=0 OR (`+claimedSQL+`))),0),
		COALESCE(SUM(`+claimedSQL+`),0)
		FROM lists l LEFT JOIN card_placements p ON p.list_id=l.id LEFT JOIN cards c ON c.id=p.card_id AND c.is_draft=0 AND c.is_template=0
		WHERE l.board_id IN (`+in+`) AND l.type IN ('active','closed')
		GROUP BY l.id ORDER BY l.board_id, l.position, l.id`,
		with(nowS, nowS, today, todayStartUTC, nowS, today, soonEnd, todayStartUTC, soonEndExclUTC, nowS, nowS)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var bid string
		var c ColumnStat
		var closed, overdue, soon, claimed int
		if err := rows.Scan(&bid, &c.ListID, &c.Name, &c.Type, &c.ExcludeFromOpen, &c.Cards, &c.Open, &closed, &c.NotOpen, &overdue, &soon, &claimed); err != nil {
			rows.Close()
			return nil, err
		}
		s, ok := out[bid]
		if !ok {
			continue
		}
		s.PerColumn = append(s.PerColumn, c)
		s.Open += c.Open
		s.NotOpen += c.NotOpen
		s.Done += closed
		s.Total += c.Cards
		s.Overdue += overdue
		s.DueSoon += soon
		s.Claimed += claimed
		out[bid] = s
	}
	rows.Close()

	// 3. activity per rolling 24-hour window over the last 7 days (range scan on actions(board_id,created_at)).
	rows, err = d.QueryContext(ctx, `SELECT board_id, CAST(julianday(?)-julianday(created_at) AS INTEGER), COUNT(*)
		FROM actions WHERE board_id IN (`+in+`) AND created_at>=? AND created_at<=? GROUP BY 1,2`,
		append(with(nowS), now.Add(-statsWindow).Format(time.RFC3339), nowS)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var bid string
		var ago, n int
		if err := rows.Scan(&bid, &ago, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if s, ok := out[bid]; ok {
			ago = min(max(ago, 0), 6)
			s.Activity7d[6-ago] += n
		}
	}
	rows.Close()

	// 4. members: direct and through user groups, people only (agents show up as claimed/listening instead).
	person := `u.is_agent=0 AND u.is_deactivated=0 AND u.deleted_at IS NULL`
	rows, err = d.QueryContext(ctx, `SELECT m.board_id,u.id,u.name,COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,'') FROM board_memberships m JOIN users u ON u.id=m.user_id
		WHERE m.board_id IN (`+in+`) AND `+person+`
		UNION SELECT m.board_id,u.id,u.name,COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,'') FROM board_memberships m JOIN user_group_members g ON g.group_id=m.group_id JOIN users u ON u.id=g.user_id
		WHERE m.board_id IN (`+in+`) AND `+person+`
		ORDER BY 1, 3 COLLATE NOCASE, 2`, append(with(), args...)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var bid, mode, alias string
		var m StatMember
		if err := rows.Scan(&bid, &m.ID, &m.Name, &mode, &alias); err != nil {
			rows.Close()
			return nil, err
		}
		if publicPrivacy {
			shown, anon := auth.PublicIdentity(m.Name, mode, alias)
			m.Name, m.Anon = shown, anon
			if anon {
				m.ID = ""
			}
		}
		if s, ok := out[bid]; ok {
			s.Members++
			if len(s.MemberSample) < 3 {
				s.MemberSample = append(s.MemberSample, m)
			}
			out[bid] = s
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// 5. listeners (in memory, not stored: 0 after a restart until agents reconnect).
	if hub != nil {
		for id, s := range out {
			s.Listening = len(hub.Listeners.ForBoard(id))
			out[id] = s
		}
	}
	return out, nil
}

// ActivityLess orders boards most recently active first; boards without any activity come after all the others in
// their board position order; ties fall back to position, then id, so the order is stable.
func ActivityLess(a, b BoardStats) bool {
	if (a.LastActivityAt != "") != (b.LastActivityAt != "") {
		return a.LastActivityAt != ""
	}
	if a.LastActivityAt != b.LastActivityAt {
		return a.LastActivityAt > b.LastActivityAt
	}
	if a.position != b.position {
		return a.position < b.position
	}
	return a.BoardID < b.BoardID
}

// ProjectPulse is the rolled-up, deduplicated at-a-glance state of every viewable board in a project.
// Cards placed on multiple boards in the project are counted once; members, listeners and 7-day activity are deduplicated too.
type ProjectPulse struct {
	ProjectID        string       `json:"projectId"`
	Boards           int          `json:"boards" desc:"number of viewable boards in the project"`
	ActiveBoards     int          `json:"activeBoards" desc:"viewable boards that hold at least one card"`
	Open             int          `json:"open" desc:"distinct open cards across viewable boards"`
	NotOpen          int          `json:"notOpen" desc:"distinct open cards whose only placements are in columns excluded from open counts"`
	Total            int          `json:"total" desc:"distinct counted cards: open + not open + done"`
	Done             int          `json:"done" desc:"distinct closed cards across viewable boards"`
	Closed7d         int          `json:"closed7d" desc:"distinct cards closed in the last 7 days across viewable boards (including archived)"`
	Overdue          int          `json:"overdue" desc:"distinct open cards past their due date and not marked complete"`
	DueSoon          int          `json:"dueSoon" desc:"distinct open cards due within 7 days, not marked complete"`
	Claimed          int          `json:"claimed" desc:"distinct cards with a live claim (lease not expired)"`
	Listening        int          `json:"listening" desc:"distinct listeners on the project's viewable boards right now"`
	Members          int          `json:"members" desc:"distinct active human members across the project's viewable boards"`
	MemberSample     []StatMember `json:"memberSample" desc:"up to 5 of those members, by name"`
	LastActivityAt   string       `json:"lastActivityAt,omitempty" desc:"time of the newest activity-log entry across viewable boards (RFC3339)"`
	Activity7d       []int        `json:"activity7d" desc:"deduplicated activity-log entries per 24 hours over the last 7 days, oldest first"`
	Projects         int          `json:"projects,omitempty" desc:"projects rolled into these numbers: this one plus the sub-projects you can open (only when includesChildren)"`
	IncludesChildren bool         `json:"includesChildren" desc:"true when sub-projects you can open are rolled into these numbers (own=1 turns that off)"`
}

// ProjectStats computes rolled-up, deduplicated pulse metrics across the viewable boards of a project.
func ProjectStats(e *ops.Env, projectID string, boardIDs []string) (ProjectPulse, error) {
	lv := authz.BoardLevels(e, boardIDs)
	var ids []string
	seen := map[string]bool{}
	for _, id := range boardIDs {
		if !seen[id] && lv[id] >= authz.View {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	uid := ""
	if e.User != nil {
		uid = e.User.UserID
	}
	loc := auth.UserLocation(e.Ctx, e.DB, uid)
	return projectStatsForBoards(e.Ctx, e.DB, e.Hub, projectID, ids, false, loc, statsNow())
}

// ProjectBoardIDsRolledUp is every non-template board of the project and of the sub-projects the caller can open
// (a visible grandchild under a hidden child counts, counts only), plus the number of projects rolled in. Callers
// still filter the ids through authz.BoardLevels (ProjectStats does).
func ProjectBoardIDsRolledUp(e *ops.Env, projectID string) (ids []string, projects int, err error) {
	var pids []string
	if authz.ProjectLevel(e, projectID) >= authz.View {
		pids = append(pids, projectID)
	}
	pids = append(pids, authz.VisibleSubtree(e, projectID)...)
	for i := 0; i < len(pids); i += 500 {
		chunk := pids[i:min(i+500, len(pids))]
		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}
		rows, qerr := e.DB.QueryContext(e.Ctx, `SELECT id FROM boards WHERE is_template=0 AND project_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`) ORDER BY project_id, position, id`, args...)
		if qerr != nil {
			return nil, 0, qerr
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, 0, err
			}
			ids = append(ids, id)
		}
		rows.Close()
	}
	return ids, len(pids), nil
}

// ProjectStatsRolled is ProjectStats over the project and the sub-projects the caller can open. Nothing of a
// sub-project the caller cannot open is counted (its boards are not even loaded).
func ProjectStatsRolled(e *ops.Env, projectID string) (ProjectPulse, error) {
	ids, n, err := ProjectBoardIDsRolledUp(e, projectID)
	if err != nil {
		return ProjectPulse{}, err
	}
	out, err := ProjectStats(e, projectID, ids)
	if err != nil {
		return out, err
	}
	if n > 1 || (n > 0 && authz.ProjectLevel(e, projectID) < authz.View) {
		out.Projects, out.IncludesChildren = n, true
	}
	return out, nil
}

// ProjectStatsForBoards computes rolled-up project pulse metrics for pre-validated boardIDs.
func ProjectStatsForBoards(ctx context.Context, d *db.DB, hub *realtime.Hub, projectID string, ids []string, publicPrivacy bool) (ProjectPulse, error) {
	return projectStatsForBoards(ctx, d, hub, projectID, ids, publicPrivacy, auth.DefaultLocation(), statsNow())
}

func projectStatsForBoards(ctx context.Context, d *db.DB, hub *realtime.Hub, projectID string, ids []string, publicPrivacy bool, loc *time.Location, now time.Time) (ProjectPulse, error) {
	out := ProjectPulse{ProjectID: projectID, MemberSample: []StatMember{}, Activity7d: make([]int, 7), Boards: len(ids)}
	if len(ids) == 0 {
		return out, nil
	}
	in := "?" + strings.Repeat(",?", len(ids)-1)
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	with := func(pre ...any) []any { return append(append([]any{}, pre...), args...) }
	now = now.UTC()
	nowS := now.Format(time.RFC3339)
	ago7S := now.Add(-statsWindow).Format(time.RFC3339)
	today, soonEnd, todayStartUTC, soonEndExclUTC := dueDateBounds(now, loc)

	// 1. distinct cards across active and closed columns of the viewable boards (multi-board cards counted once).
	claimedSQL := `c.claimed_by IS NOT NULL AND c.claimed_until>=?`
	openSQL := `c.is_closed=0 AND (l.exclude_from_open=0 OR (` + claimedSQL + `))`
	var allOpen int
	if err := d.QueryRowContext(ctx, `SELECT
		COUNT(DISTINCT CASE WHEN `+openSQL+` THEN c.id END),
		COUNT(DISTINCT CASE WHEN c.is_closed=1 THEN c.id END),
		COUNT(DISTINCT CASE WHEN c.is_closed=0 THEN c.id END),
		COUNT(DISTINCT CASE WHEN `+overdueCondSQL+` AND (l.exclude_from_open=0 OR (`+claimedSQL+`)) THEN c.id END),
		COUNT(DISTINCT CASE WHEN `+dueSoonCondSQL+` AND (l.exclude_from_open=0 OR (`+claimedSQL+`)) THEN c.id END),
		COUNT(DISTINCT CASE WHEN `+claimedSQL+` THEN c.id END),
		COUNT(DISTINCT p.board_id)
		FROM card_placements p
		JOIN lists l ON l.id=p.list_id AND l.type IN ('active','closed')
		JOIN cards c ON c.id=p.card_id AND c.is_draft=0 AND c.is_template=0
		WHERE p.board_id IN (`+in+`)`, with(nowS, today, todayStartUTC, nowS, today, soonEnd, todayStartUTC, soonEndExclUTC, nowS, nowS)...).Scan(
		&out.Open, &out.Done, &allOpen, &out.Overdue, &out.DueSoon, &out.Claimed, &out.ActiveBoards); err != nil {
		return out, err
	}
	out.NotOpen = max(allOpen-out.Open, 0)
	out.Total = out.Open + out.NotOpen + out.Done

	// 2. distinct cards closed in the last 7 days (including archived cards so weekly velocity stays accurate).
	if err := d.QueryRowContext(ctx, `SELECT COUNT(DISTINCT c.id)
		FROM card_placements p
		JOIN lists l ON l.id=p.list_id AND l.type IN ('active','closed','archive')
		JOIN cards c ON c.id=p.card_id AND c.is_draft=0 AND c.is_template=0
		WHERE p.board_id IN (`+in+`) AND c.is_closed=1 AND c.closed_at>=? AND c.closed_at<=?`,
		append(append([]any{}, args...), ago7S, nowS)...).Scan(&out.Closed7d); err != nil {
		return out, err
	}

	// 3. newest activity and deduplicated 7-day sparkline across viewable boards (fanned-out origin_id counted once).
	if err := d.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at),'') FROM actions WHERE board_id IN (`+in+`)`, args...).Scan(&out.LastActivityAt); err != nil {
		return out, err
	}
	rows, err := d.QueryContext(ctx, `SELECT CAST(julianday(?)-julianday(created_at) AS INTEGER), COUNT(DISTINCT COALESCE(origin_id, id))
		FROM actions WHERE board_id IN (`+in+`) AND created_at>=? AND created_at<=? GROUP BY 1`,
		append(with(nowS), ago7S, nowS)...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var ago, n int
		if err := rows.Scan(&ago, &n); err != nil {
			rows.Close()
			return out, err
		}
		ago = min(max(ago, 0), 6)
		out.Activity7d[6-ago] += n
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	// 4. distinct active human members across the viewable boards.
	person := `u.is_agent=0 AND u.is_deactivated=0 AND u.deleted_at IS NULL`
	rows, err = d.QueryContext(ctx, `SELECT u.id,u.name,COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,'') FROM board_memberships m JOIN users u ON u.id=m.user_id
		WHERE m.board_id IN (`+in+`) AND `+person+`
		UNION SELECT u.id,u.name,COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,'') FROM board_memberships m JOIN user_group_members g ON g.group_id=m.group_id JOIN users u ON u.id=g.user_id
		WHERE m.board_id IN (`+in+`) AND `+person+`
		ORDER BY 2 COLLATE NOCASE, 1`, append(with(), args...)...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var mode, alias string
		var m StatMember
		if err := rows.Scan(&m.ID, &m.Name, &mode, &alias); err != nil {
			rows.Close()
			return out, err
		}
		if publicPrivacy {
			shown, anon := auth.PublicIdentity(m.Name, mode, alias)
			m.Name, m.Anon = shown, anon
			if anon {
				m.ID = ""
			}
		}
		out.Members++
		if len(out.MemberSample) < 5 {
			out.MemberSample = append(out.MemberSample, m)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	// 5. distinct live listeners across viewable boards.
	if hub != nil {
		lseen := map[string]bool{}
		for _, id := range ids {
			for _, l := range hub.Listeners.ForBoard(id) {
				key := l.UserID + "|" + l.Label + "|" + l.Since
				if !lseen[key] {
					lseen[key] = true
					out.Listening++
				}
			}
		}
	}
	return out, nil
}

// ProjectStatsIn is project.stats's input.
type ProjectStatsIn struct {
	ProjectID string `path:"projectId" desc:"project id"`
	Own       bool   `query:"own" desc:"only this project's own boards, without the sub-projects you can open (default: roll them up)"`
}

// StatsIn is board.stats's input.
type StatsIn struct {
	ProjectID string `path:"projectId" desc:"project id"`
	BoardID   string `query:"boardId" desc:"only this board of the project (default: every board of the project you can open)"`
}

func init() {
	ops.Register(ops.Op{Name: "board.stats", Summary: "At-a-glance numbers for the boards of a project (or one board), most recently active first, as on the project page tiles. Cards count as on the board view (no drafts or Inbox cards, templates, archive or trash). Counts only, never card names; boards you cannot open are left out",
		Method: "GET", Path: "/projects/{projectId}/boards/stats",
		UI: "GET /projects/{id}"}, boardStats)
	ops.Register(ops.Op{Name: "project.stats", Summary: "Rolled-up, deduplicated project pulse across every viewable board of a project (distinct open/done/overdue/dueSoon/claimed cards, weekly closures, 7-day activity sparkline, members, live listeners). Counts only, never card names",
		Method: "GET", Path: "/projects/{projectId}/stats",
		UI: "GET /projects/{id}"}, projectStatsOp)
}

func projectStatsOp(e *ops.Env, in ProjectStatsIn) (ProjectPulse, error) {
	if !authz.CanOpenProject(e, in.ProjectID) {
		return ProjectPulse{}, ops.NotFound("project")
	}
	if !in.Own {
		return ProjectStatsRolled(e, in.ProjectID)
	}
	if authz.ProjectLevel(e, in.ProjectID) < authz.View {
		return ProjectStats(e, in.ProjectID, nil)
	}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT id FROM boards WHERE project_id=? AND is_template=0 ORDER BY position, id`, in.ProjectID)
	if err != nil {
		return ProjectPulse{}, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return ProjectPulse{}, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	return ProjectStats(e, in.ProjectID, ids)
}

func boardStats(e *ops.Env, in StatsIn) ([]BoardStats, error) {
	var n int
	if err := e.DB.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM projects WHERE id=?`, in.ProjectID).Scan(&n); err != nil || n == 0 {
		return nil, ops.NotFound("project")
	}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT id FROM boards WHERE project_id=? AND is_template=0 ORDER BY position, id`, in.ProjectID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if in.BoardID == "" || id == in.BoardID {
			ids = append(ids, id)
		}
	}
	rows.Close()
	st, err := Stats(e, ids)
	if err != nil {
		return nil, err
	}
	if len(st) == 0 {
		if in.BoardID != "" {
			return nil, ops.NotFound("board")
		}
		if authz.ProjectLevel(e, in.ProjectID) == authz.None {
			return nil, ops.NotFound("project")
		}
	}
	out := make([]BoardStats, 0, len(st))
	for _, id := range ids {
		if s, ok := st[id]; ok {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return ActivityLess(out[i], out[j]) })
	return out, nil
}
