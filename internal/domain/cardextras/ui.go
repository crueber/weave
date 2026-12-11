package cardextras

import (
	"database/sql"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

// Member is an assignable user in the task forms.
type Member struct{ ID, Name string }

// CardOpt is a linkable card in the task forms.
type CardOpt struct{ ID, Name string }

type sectionData struct {
	CardID       string
	BoardID      string
	CanEdit      bool
	CanComment   bool
	CanManage    bool
	CanEditLinks bool
	Links        LinksOut
	LinkOpts     []LinkCard
	LinkQ        string
	Limit        int
	NextLimit    int
	HasMore      bool
	Lists        []TaskListItem
	Members      []Member
	Cards        []CardOpt
	Comments     CommentsOut
	Files        []AttachmentItem
	Groups       []GroupItem
	Time         TimeSummary
	Actions      []ActionItem
	Types        []string
	// checklist totals across all task lists (header count + overall progress)
	TasksDone  int
	TasksTotal int
}

func fmtDur(sec int) string {
	if sec < 0 {
		sec = 0
	}
	h, m, s := sec/3600, sec%3600/60, sec%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %02dm %02ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm %02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func fmtDate(s any) string {
	var str string
	switch v := s.(type) {
	case string:
		str = v
	case *string:
		if v != nil {
			str = *v
		}
	}
	t, err := time.Parse(time.RFC3339, str)
	if err != nil {
		return str
	}
	return t.Local().Format("Jan 2, 2006 15:04")
}

// fmtAgo renders a compact relative time ("just now", "5m ago", "3d ago"); older than ~a month falls back to the date.
func fmtAgo(s any) string {
	var str string
	switch v := s.(type) {
	case string:
		str = v
	case *string:
		if v != nil {
			str = *v
		}
	}
	t, err := time.Parse(time.RFC3339, str)
	if err != nil {
		return str
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Local().Format("Jan 2, 2006")
}

func pct(done, total int) int {
	if total <= 0 {
		return 0
	}
	return done * 100 / total
}

func fmtBytes(n int64) string {
	const u = 1024
	if n < u {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(u), 0
	for m := n / u; m >= u; m /= u {
		div *= u
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func init() {
	web.AddFuncs(template.FuncMap{
		"xDur":    fmtDur,
		"xDate":   fmtDate,
		"xBytes":  fmtBytes,
		"xAgo":    fmtAgo,
		"xPct":    pct,
		"xAction": ActionText,
		"xInitial": func(s *string) string {
			if s == nil || *s == "" {
				return "?"
			}
			return strings.ToUpper(string([]rune(*s)[:1]))
		},
		"xDateInput": func(s string) string {
			if len(s) >= 10 {
				return s[:10]
			}
			return s
		},
		"xJoin":      func(a []string) string { return strings.Join(a, ", ") },
		"xInt":       func(i int) string { return strconv.Itoa(i) },
		"xCellValue": func(r RowItem, f FieldItem) string { return r.Values[f.ID] },
		"xDict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
	})
	registerUI()
}

// base resolves the card's context board from the request's hint (?board= or the sheet's inherited board field; a
// board the caller cannot see is ignored), so a card on several boards shows the members, linkable cards and
// board-wide field groups of the board the sheet is showing, not always its home.
func base(c *web.Ctx, cardID string) (*sectionData, error) {
	a, err := authz.CardAccessFor(c.Env, cardID, c.BoardHint())
	if err != nil {
		return nil, err
	}
	board := a.BoardID
	cc := authz.Card(c.Env, cardID) // the cardextras ops need board Edit (CanEditExtras), not the worker rule
	signedIn := c.Env.User != nil
	return &sectionData{CardID: cardID, BoardID: board, CanEdit: cc.CanEditExtras && signedIn,
		CanComment: cc.CanComment && signedIn, CanManage: cc.CanManage, CanEditLinks: cc.CanEditLinks && signedIn}, nil
}

func limitParam(c *web.Ctx, def int) int {
	n, _ := strconv.Atoi(c.R.URL.Query().Get("limit"))
	if n < def || n > 1000 {
		return def
	}
	return n
}

func members(c *web.Ctx, d *sectionData) []Member {
	ms, _ := query(c.Env.Ctx, c.Env.DB, func(r *sql.Rows) (Member, error) { var m Member; return m, r.Scan(&m.ID, &m.Name) },
		`SELECT u.id,u.name FROM users u WHERE u.is_deactivated=0 AND u.deleted_at IS NULL AND u.id IN (
			SELECT user_id FROM board_memberships WHERE board_id=?1 AND user_id IS NOT NULL
			UNION SELECT gm.user_id FROM user_group_members gm JOIN board_memberships bm ON bm.group_id=gm.group_id WHERE bm.board_id=?1
			UNION SELECT pm.user_id FROM project_managers pm JOIN boards b ON b.project_id=pm.project_id WHERE b.id=?1
			UNION SELECT user_id FROM card_memberships WHERE card_id=?2) ORDER BY u.name`, d.BoardID, d.CardID)
	return ms
}

func linkable(c *web.Ctx, d *sectionData) []CardOpt {
	cs, _ := query(c.Env.Ctx, c.Env.DB, func(r *sql.Rows) (CardOpt, error) { var m CardOpt; return m, r.Scan(&m.ID, &m.Name) },
		`SELECT c.id,c.name FROM card_placements p JOIN cards c ON c.id=p.card_id WHERE p.board_id=? AND c.id<>? AND c.is_draft=0 AND c.is_template=0 ORDER BY c.name LIMIT 300`, d.BoardID, d.CardID)
	return cs
}

// renderSection renders one card-modal fragment (read via ops, so it matches REST/CLI).
func renderSection(c *web.Ctx, section, cardID string) error {
	d, err := base(c, cardID)
	if err != nil {
		return err
	}
	switch section {
	case "tasks":
		if d.Lists, err = ops.Typed[[]TaskListItem](c.Env, "tasklist.list", TaskListsIn{CardID: cardID}); err != nil {
			return err
		}
		for _, l := range d.Lists {
			d.TasksDone += l.TasksCompleted
			d.TasksTotal += l.TasksTotal
		}
		if d.CanEdit {
			d.Members, d.Cards = members(c, d), linkable(c, d)
		}
	case "comments":
		d.Limit = limitParam(c, 50)
		if d.Comments, err = ops.Typed[CommentsOut](c.Env, "comment.list", CommentsIn{CardID: cardID, Limit: d.Limit}); err != nil {
			return err
		}
		d.HasMore, d.NextLimit = d.Comments.Total > len(d.Comments.Items), d.Limit+50
	case "attachments":
		if d.Files, err = ops.Typed[[]AttachmentItem](c.Env, "attachment.list", CardIDIn{CardID: cardID}); err != nil {
			return err
		}
	case "fields":
		if d.Groups, err = ops.Typed[[]GroupItem](c.Env, "customfieldgroup.list", GroupListIn{CardID: cardID, BoardID: d.BoardID}); err != nil {
			return err
		}
		d.Types = []string{"text", "number", "date", "checkbox", "select", "url"}
	case "links":
		if d.Links, err = ops.Typed[LinksOut](c.Env, "cardlink.list", LinksIn{CardID: cardID, BoardID: d.BoardID}); err != nil {
			return err
		}
	case "link-options":
		q := c.R.URL.Query().Get("q")
		out, err := ops.Typed[LinkSearchOut](c.Env, "cardlink.search", LinkSearchIn{CardID: cardID, BoardID: d.BoardID, Q: q})
		if err != nil {
			return err
		}
		d.LinkOpts, d.LinkQ = out.Items, strings.TrimSpace(q)
	case "time":
		if d.Time, err = ops.Typed[TimeSummary](c.Env, "time.list", CardIDIn{CardID: cardID}); err != nil {
			return err
		}
	case "activity":
		d.Limit = limitParam(c, 50)
		if d.Actions, err = ops.Typed[[]ActionItem](c.Env, "activity.card", CardActionsIn{CardID: cardID, BoardID: d.BoardID, Limit: d.Limit}); err != nil {
			return err
		}
		d.HasMore, d.NextLimit = len(d.Actions) >= d.Limit, d.Limit+50
	}
	return c.RenderBlock("extras_card.html", section, d)
}

type boardFieldView struct {
	Field          FieldItem
	GroupID        string
	PrevID, NextID string
}

type boardFieldGroupView struct {
	Group          GroupItem
	PrevID, NextID string
	Fields         []boardFieldView
}

type availBaseGroup struct {
	ID, Name, Source string
}

type boardFieldsData struct {
	BoardID    string
	ProjectID  string
	CanEdit    bool
	Types      []string
	Groups     []boardFieldGroupView
	Standalone []boardFieldView
	MoveGroups []GroupItem
	BaseGroups []availBaseGroup
}

func makeFieldViews(fs []FieldItem) []boardFieldView {
	out := make([]boardFieldView, len(fs))
	for i, f := range fs {
		v := boardFieldView{Field: f}
		if f.GroupID != nil {
			v.GroupID = *f.GroupID
		}
		if i > 0 {
			v.PrevID = fs[i-1].ID
		}
		if i+1 < len(fs) {
			v.NextID = fs[i+1].ID
		}
		out[i] = v
	}
	return out
}

func renderBoardFields(c *web.Ctx, boardID string) error {
	out, err := ops.Typed[BoardFieldsOut](c.Env, "customfield.list", BoardFieldsIn{BoardID: boardID})
	if err != nil {
		return err
	}
	bc := authz.Board(c.Env, boardID)
	d := boardFieldsData{
		BoardID:    boardID,
		ProjectID:  bc.ProjectID,
		CanEdit:    bc.CanEditFields,
		Types:      []string{"text", "number", "date", "checkbox", "select", "url"},
		Standalone: makeFieldViews(out.Fields),
		Groups:     make([]boardFieldGroupView, len(out.Groups)),
	}
	for i, g := range out.Groups {
		gv := boardFieldGroupView{
			Group:  g,
			Fields: makeFieldViews(g.Fields),
		}
		if i > 0 {
			gv.PrevID = out.Groups[i-1].ID
		}
		if i+1 < len(out.Groups) {
			gv.NextID = out.Groups[i+1].ID
		}
		d.Groups[i] = gv
		if g.BaseGroupID == nil {
			d.MoveGroups = append(d.MoveGroups, g)
		}
	}
	if d.CanEdit && d.ProjectID != "" {
		ancIDs, _ := db.ProjectAncestorIDs(c.Env.Ctx, c.Env.DB, d.ProjectID)
		if len(ancIDs) > 0 {
			type rankedBG struct {
				bg   availBaseGroup
				rank int
			}
			rank := make(map[string]int, len(ancIDs))
			args := make([]any, 0, len(ancIDs)+1)
			for i, aid := range ancIDs {
				rank[aid] = i
				args = append(args, aid)
			}
			args = append(args, boardID)
			ph := "?" + strings.Repeat(",?", len(ancIDs)-1)
			rows, _ := query(c.Env.Ctx, c.Env.DB, func(r *sql.Rows) (rankedBG, error) {
				var item rankedBG
				var pid, pname string
				err := r.Scan(&item.bg.ID, &item.bg.Name, &pid, &pname)
				if pid != d.ProjectID {
					item.bg.Source = pname
				}
				item.rank = rank[pid]
				return item, err
			}, `SELECT b.id, COALESCE(b.name,''), b.project_id, COALESCE(p.name,'') FROM base_custom_field_groups b
				JOIN projects p ON p.id=b.project_id
				WHERE b.project_id IN (`+ph+`) AND NOT EXISTS (SELECT 1 FROM custom_field_groups g WHERE g.board_id=? AND g.base_group_id=b.id)
				ORDER BY b.created_at, b.id`, args...)
			sort.SliceStable(rows, func(i, j int) bool { return rows[i].rank < rows[j].rank })
			bgs := make([]availBaseGroup, len(rows))
			for i, it := range rows {
				bgs[i] = it.bg
			}
			d.BaseGroups = bgs
		}
	}
	return c.RenderBlock("extras_board_fields.html", "extras_board_fields", d)
}

// cardOf extracts the card id from an op result (CardID string or *string).
func cardOf(out any) string {
	return strField(out, "CardID")
}

func boardOf(out any) string {
	return strField(out, "BoardID")
}

func strField(out any, name string) string {
	v := reflect.ValueOf(out)
	for v.Kind() == reflect.Ptr && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return ""
	}
	f := v.FieldByName(name)
	if !f.IsValid() {
		return ""
	}
	if f.Kind() == reflect.Ptr {
		if f.IsNil() {
			return ""
		}
		f = f.Elem()
	}
	return f.String()
}

func afterMutation(c *web.Ctx, section string, out any) error {
	if section == "fields" && (c.R.FormValue("_ctx") == "settings" || c.R.URL.Query().Get("_ctx") == "settings") {
		board := c.R.FormValue("_board")
		if board == "" {
			board = c.R.FormValue("boardId")
		}
		if board == "" {
			board = boardOf(out)
		}
		if board == "" {
			return ops.Invalid("board context missing")
		}
		return renderBoardFields(c, board)
	}
	card := c.R.FormValue("_card")
	if card == "" {
		card = cardOf(out)
	}
	if card == "" {
		return ops.Invalid("card context missing")
	}
	return renderSection(c, section, card)
}

func retarget(c *web.Ctx, section string) {
	c.W.Header().Set("HX-Retarget", "#x-"+section)
	c.W.Header().Set("HX-Reswap", "outerHTML")
}

func formBool(s string) bool { return s == "on" || s == "true" || s == "1" }

func splitOptions(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' })
}

func registerUI() {
	// Fragments (public routes: the ops enforce board access, so public boards render read-only).
	for _, s := range []struct{ path, section string }{
		{"tasks", "tasks"}, {"comments", "comments"}, {"attachments", "attachments"},
		{"fields", "fields"}, {"time", "time"}, {"activity", "activity"},
	} {
		s := s
		web.RoutePublic("GET /ui/cards/{id}/"+s.path, func(c *web.Ctx) error { return renderSection(c, s.section, c.R.PathValue("id")) })
	}

	// Card links: signed-in only (not on public boards or share links).
	web.Route("GET /ui/cards/{id}/links", func(c *web.Ctx) error { return renderSection(c, "links", c.R.PathValue("id")) })
	web.Route("GET /ui/cards/{id}/link-candidates", func(c *web.Ctx) error { return renderSection(c, "link-options", c.R.PathValue("id")) })
	web.Route("POST /ui/cards/{cardId}/links", func(c *web.Ctx) error {
		if _, err := c.Do("cardlink.create"); err != nil {
			return err
		}
		return renderSection(c, "links", c.R.PathValue("cardId"))
	})
	web.Route("POST /ui/card-links/{id}/delete", func(c *web.Ctx) error {
		out, err := c.Do("cardlink.delete")
		if err != nil {
			return err
		}
		return afterMutation(c, "links", out)
	})

	// Plain mutations: bind the op's own input from the form, run it, re-render the fragment.
	for _, m := range []struct{ pattern, op, section string }{
		{"POST /ui/cards/{cardId}/task-lists", "tasklist.create", "tasks"},
		{"POST /ui/task-lists/{id}", "tasklist.update", "tasks"},
		{"POST /ui/task-lists/{id}/delete", "tasklist.delete", "tasks"},
		{"POST /ui/task-lists/{taskListId}/tasks", "task.create", "tasks"},
		{"POST /ui/tasks/{id}", "task.update", "tasks"},
		{"POST /ui/tasks/{id}/delete", "task.delete", "tasks"},
		{"POST /ui/cards/{cardId}/comments", "comment.create", "comments"},
		{"POST /ui/comments/{id}", "comment.update", "comments"},
		{"POST /ui/comments/{id}/delete", "comment.delete", "comments"},
		{"POST /ui/cards/{cardId}/attachments", "attachment.create", "attachments"},
		{"POST /ui/attachments/{id}", "attachment.update", "attachments"},
		{"POST /ui/attachments/{id}/cover", "attachment.cover", "attachments"},
		{"POST /ui/attachments/{id}/delete", "attachment.delete", "attachments"},
		{"POST /ui/custom-field-groups", "customfieldgroup.create", "fields"},
		{"POST /ui/custom-field-groups/{id}", "customfieldgroup.update", "fields"},
		{"POST /ui/custom-field-groups/{id}/delete", "customfieldgroup.delete", "fields"},
		{"POST /ui/custom-fields/{id}/delete", "customfield.delete", "fields"},
		{"POST /ui/cards/{cardId}/custom-field-values", "customfieldvalue.set", "fields"},
		{"POST /ui/cards/{cardId}/custom-field-values/clear", "customfieldvalue.clear", "fields"},
		{"POST /ui/cards/{cardId}/custom-field-groups/{groupId}/rows", "customfieldrow.create", "fields"},
		{"POST /ui/custom-field-rows/{id}", "customfieldrow.update", "fields"},
		{"POST /ui/custom-field-rows/{id}/delete", "customfieldrow.delete", "fields"},
		{"POST /ui/cards/{cardId}/time/start", "time.start", "time"},
		{"POST /ui/cards/{cardId}/time/stop", "time.stop", "time"},
		{"POST /ui/cards/{cardId}/time/reset", "time.reset", "time"},
		{"POST /ui/cards/{cardId}/time-entries", "time.add", "time"},
		{"POST /ui/time-entries/{id}", "time.update", "time"},
		{"POST /ui/time-entries/{id}/delete", "time.delete", "time"},
	} {
		m := m
		web.Route(m.pattern, func(c *web.Ctx) error {
			out, err := c.Do(m.op)
			if err != nil {
				return err
			}
			return afterMutation(c, m.section, out)
		})
	}

	// Board settings custom-fields fragment + drag-drop / group move.
	web.Route("GET /ui/boards/{boardId}/custom-fields", func(c *web.Ctx) error {
		return renderBoardFields(c, c.R.PathValue("boardId"))
	})
	web.Route("POST /ui/boards/{boardId}/custom-fields/drop", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		boardID := c.R.PathValue("boardId")
		if err := authz.RequireBoard(c.Env, boardID, authz.Edit); err != nil {
			return err
		}
		id := c.R.FormValue("id")
		var curBoard, curGroup string
		if err := c.Env.DB.QueryRowContext(c.Env.Ctx, `SELECT COALESCE(board_id,''), COALESCE(group_id,'') FROM custom_fields WHERE id=?`, id).Scan(&curBoard, &curGroup); err != nil || curBoard != boardID {
			return ops.NotFound("custom field")
		}
		in := &FieldUpdateIn{
			ID:       id,
			AfterID:  c.R.FormValue("afterId"),
			BeforeID: c.R.FormValue("beforeId"),
		}
		if c.R.Form.Has("container") {
			wantGroup := c.R.FormValue("container")
			if wantGroup != curGroup {
				in.GroupID = &wantGroup
			}
		}
		if _, err := ops.Call(c.Env, "customfield.update", in); err != nil {
			return err
		}
		c.W.Header().Set("HX-Retarget", "#set-fields-in")
		c.W.Header().Set("HX-Reswap", "innerHTML")
		return renderBoardFields(c, boardID)
	})
	web.Route("POST /ui/boards/{boardId}/custom-field-groups/{id}/move", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		boardID := c.R.PathValue("boardId")
		if err := authz.RequireBoard(c.Env, boardID, authz.Edit); err != nil {
			return err
		}
		id := c.R.PathValue("id")
		g, err := loadGroup(c.Env, c.Env.DB, id)
		if err != nil || !g.Board.Valid || g.Board.String != boardID {
			return ops.NotFound("custom field group")
		}
		if _, err := ops.Call(c.Env, "customfieldgroup.update", &GroupUpdateIn{
			ID:       id,
			AfterID:  c.R.FormValue("afterId"),
			BeforeID: c.R.FormValue("beforeId"),
		}); err != nil {
			return err
		}
		return renderBoardFields(c, boardID)
	})

	// Custom fields take a textarea of options, so bind them by hand.
	web.Route("POST /ui/custom-fields", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		f := c.R.Form
		out, err := ops.Call(c.Env, "customfield.create", &FieldCreateIn{BoardID: f.Get("boardId"), GroupID: f.Get("groupId"), BaseGroupID: f.Get("baseGroupId"),
			Name: f.Get("name"), Type: f.Get("type"), Options: splitOptions(f.Get("options")), ShowOnFrontOfCard: formBool(f.Get("showOnFrontOfCard"))})
		if err != nil {
			return err
		}
		return afterMutation(c, "fields", out)
	})
	web.Route("POST /ui/custom-fields/{id}", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		f := c.R.Form
		in := &FieldUpdateIn{ID: c.R.PathValue("id"), AfterID: f.Get("afterId"), BeforeID: f.Get("beforeId")}
		if f.Has("groupId") {
			v := f.Get("groupId")
			in.GroupID = &v
		}
		if f.Has("name") {
			v := f.Get("name")
			in.Name = &v
		}
		if f.Has("type") {
			v := f.Get("type")
			in.Type = &v
		}
		if f.Has("options") {
			v := splitOptions(f.Get("options"))
			in.Options = &v
		}
		if f.Has("showOnFrontOfCard") {
			v := formBool(f.Get("showOnFrontOfCard"))
			in.ShowOnFrontOfCard = &v
		}
		out, err := ops.Call(c.Env, "customfield.update", in)
		if err != nil {
			return err
		}
		return afterMutation(c, "fields", out)
	})

	// Drag-and-drop reorder endpoints (weave.js posts id, container, afterId, beforeId; the sortable URL carries ?_card=<cardId>).
	reorder := func(pattern, section string, run func(c *web.Ctx, id, container, after, before string) (any, error)) {
		web.Route(pattern, func(c *web.Ctx) error {
			c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
			if err := c.R.ParseForm(); err != nil {
				return ops.Invalid("invalid form data")
			}
			f := c.R.Form
			out, err := run(c, f.Get("id"), f.Get("container"), f.Get("afterId"), f.Get("beforeId"))
			if err != nil {
				return err
			}
			retarget(c, section)
			return afterMutation(c, section, out)
		})
	}
	reorder("POST /ui/tasks/reorder", "tasks", func(c *web.Ctx, id, list, a, b string) (any, error) {
		return ops.Call(c.Env, "task.update", &TaskUpdateIn{ID: id, TaskListID: list, AfterID: a, BeforeID: b})
	})
	reorder("POST /ui/task-lists/reorder", "tasks", func(c *web.Ctx, id, _, a, b string) (any, error) {
		return ops.Call(c.Env, "tasklist.update", &TaskListUpdateIn{ID: id, AfterID: a, BeforeID: b})
	})
	reorder("POST /ui/custom-field-groups/reorder", "fields", func(c *web.Ctx, id, _, a, b string) (any, error) {
		return ops.Call(c.Env, "customfieldgroup.update", &GroupUpdateIn{ID: id, AfterID: a, BeforeID: b})
	})
	reorder("POST /ui/custom-field-rows/reorder", "fields", func(c *web.Ctx, id, _, a, b string) (any, error) {
		return ops.Call(c.Env, "customfieldrow.update", &RowUpdateIn{ID: id, AfterID: a, BeforeID: b})
	})

	// Attachment file routes (authorized by the ops; public boards work anonymously).
	web.RoutePublic("GET /attachments/{id}/download/{name}", func(c *web.Ctx) error {
		out, err := c.Do("attachment.download")
		if err != nil {
			return err
		}
		return writeStream(c.W, c.R, out.(*ops.Stream))
	})
	web.RoutePublic("GET /attachments/{id}/thumbnail", func(c *web.Ctx) error {
		out, err := c.Do("attachment.thumbnail")
		if err != nil {
			return err
		}
		return writeStream(c.W, c.R, out.(*ops.Stream))
	})

	// Board media view.
	web.RoutePublic("GET /boards/{boardId}/media", func(c *web.Ctx) error {
		out, err := c.Do("attachment.media")
		if err != nil {
			return err
		}
		typ := c.R.URL.Query().Get("type")
		if typ == "" {
			typ = "all"
		}
		return c.Render("extras_media.html", map[string]any{"BoardID": c.R.PathValue("boardId"), "Type": typ, "Items": out})
	})

	// Board activity fragment.
	web.RoutePublic("GET /ui/boards/{id}/activity", func(c *web.Ctx) error {
		limit := limitParam(c, 50)
		items, err := ops.Typed[[]ActionItem](c.Env, "activity.board", ActionsIn{BoardID: c.R.PathValue("id"), Limit: limit})
		if err != nil {
			return err
		}
		return c.RenderBlock("extras_card.html", "board-activity", map[string]any{
			"BoardID": c.R.PathValue("id"), "Actions": items, "HasMore": len(items) >= limit, "NextLimit": limit + 50})
	})
}

// writeStream sends a file inline only for safe raster/video/audio types; everything else downloads.
func writeStream(w http.ResponseWriter, r *http.Request, st *ops.Stream) error {
	if st.Reader != nil {
		defer st.Reader.Close()
	}
	disp := "attachment"
	ct := strings.ToLower(strings.TrimSpace(st.ContentType))
	if (strings.HasPrefix(ct, "image/") && !strings.Contains(ct, "svg")) || strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") || ct == "application/pdf" {
		disp = "inline"
	}
	if disp == "attachment" {
		if ct == "" || strings.Contains(ct, "html") || strings.Contains(ct, "svg") || strings.Contains(ct, "javascript") {
			ct = "application/octet-stream"
		}
	}
	cc := st.CacheControl
	if cc == "" {
		cc = "private, max-age=300"
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
	w.Header().Set("Cache-Control", cc)
	if st.ETag != "" {
		w.Header().Set("ETag", st.ETag)
		if r != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) && attETagMatches(r.Header.Get("If-None-Match"), st.ETag) {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename*=UTF-8''%s`, disp, urlEscape(st.Name)))
	if st.Reader != nil {
		_, err := io.Copy(w, st.Reader)
		return err
	}
	_, err := w.Write(st.Data)
	return err
}

func attETagMatches(inm, etag string) bool {
	if inm == "" || etag == "" {
		return false
	}
	norm := func(s string) string { return strings.TrimPrefix(strings.TrimSpace(s), "W/") }
	want := norm(etag)
	for _, part := range strings.Split(inm, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || norm(p) == want {
			return true
		}
	}
	return false
}

func urlEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
