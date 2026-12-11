package cardextras

import (
	"database/sql"
	"encoding/json"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

var fieldTypes = map[string]bool{"text": true, "number": true, "date": true, "checkbox": true, "select": true, "url": true}

type FieldItem struct {
	ID                string   `json:"id"`
	BoardID           *string  `json:"boardId,omitempty"`
	GroupID           *string  `json:"groupId"`
	BaseGroupID       *string  `json:"baseGroupId"`
	Name              string   `json:"name"`
	Type              string   `json:"type"`
	Options           []string `json:"options"`
	Position          float64  `json:"position"`
	ShowOnFrontOfCard bool     `json:"showOnFrontOfCard"`
}

type BoardFieldsIn struct {
	BoardID string `path:"boardId"`
}

type BoardFieldsOut struct {
	Groups []GroupItem `json:"groups"`
	Fields []FieldItem `json:"fields"`
}

// RowItem is one row of a group's table for a card. Non-repeatable groups have a single row with id "".
type RowItem struct {
	ID       string            `json:"id"`
	CardID   string            `json:"cardId"`
	GroupID  string            `json:"groupId"`
	Position float64           `json:"position"`
	Values   map[string]string `json:"values"` // fieldId -> content
}

type GroupItem struct {
	ID          string      `json:"id"`
	Scope       string      `json:"scope"` // board | card
	BoardID     *string     `json:"boardId"`
	CardID      *string     `json:"cardId"`
	BaseGroupID *string     `json:"baseGroupId"`
	Name        string      `json:"name"`
	Repeatable  bool        `json:"repeatable"`
	Position    float64     `json:"position"`
	Fields      []FieldItem `json:"fields"`
	Rows        []RowItem   `json:"rows"`
}

// FieldsOut is the custom-field state of one card (groups that apply to it, with its values).
type ValueItem struct {
	CardID  string `json:"cardId"`
	GroupID string `json:"groupId"`
	FieldID string `json:"fieldId"`
	RowID   string `json:"rowId"`
	Content string `json:"content"`
}

type GroupListIn struct {
	CardID  string `path:"cardId"`
	BoardID string `query:"boardId" desc:"context board when the card is on several boards: its board-wide groups are shown (card-level groups always are); default as card.get"`
}
type GroupCreateIn struct {
	BoardID     string `json:"boardId" desc:"Board id for the custom-field group"`
	CardID      string `json:"cardId" desc:"Deprecated: custom field groups belong to a board, not a card"`
	BaseGroupID string `json:"baseGroupId" desc:"Derive fields from a project base custom-field group"`
	Name        string `json:"name" desc:"Group name (defaults to the base group name)"`
	Repeatable  bool   `json:"repeatable" desc:"Repeatable groups are a table: each card can hold many rows"`
}
type GroupUpdateIn struct {
	ID         string   `path:"id"`
	Name       *string  `json:"name"`
	Repeatable *bool    `json:"repeatable" desc:"Only changeable while the group holds no values"`
	Position   *float64 `json:"position"`
	AfterID    string   `json:"afterId"`
	BeforeID   string   `json:"beforeId"`
}
type FieldCreateIn struct {
	BoardID           string   `json:"boardId" desc:"Add a standalone field to this board"`
	GroupID           string   `json:"groupId" desc:"or add the field to this group"`
	BaseGroupID       string   `json:"baseGroupId" desc:"or add it to this project base group"`
	Name              string   `json:"name" required:"true"`
	Type              string   `json:"type" desc:"text|number|date|checkbox|select|url (default text)"`
	Options           []string `json:"options" desc:"Choices for select fields"`
	ShowOnFrontOfCard bool     `json:"showOnFrontOfCard"`
}
type FieldUpdateIn struct {
	ID                string    `path:"id"`
	GroupID           *string   `json:"groupId" desc:"Move field to a group on the same board, or empty string for standalone"`
	Name              *string   `json:"name"`
	Type              *string   `json:"type" desc:"Changing the type clears the field's existing values"`
	Options           *[]string `json:"options"`
	ShowOnFrontOfCard *bool     `json:"showOnFrontOfCard"`
	Position          *float64  `json:"position"`
	AfterID           string    `json:"afterId"`
	BeforeID          string    `json:"beforeId"`
}
type ValueSetIn struct {
	CardID  string `path:"cardId"`
	GroupID string `json:"groupId" desc:"Group id (empty for standalone board fields)"`
	FieldID string `json:"fieldId" required:"true"`
	RowID   string `json:"rowId" desc:"Row id for repeatable groups; empty otherwise"`
	Content string `json:"content" desc:"Value; empty clears (checkbox: true|false)"`
}
type ValueClearIn struct {
	CardID  string `path:"cardId"`
	GroupID string `json:"groupId" desc:"Group id (empty for standalone board fields)"`
	FieldID string `json:"fieldId" required:"true"`
	RowID   string `json:"rowId"`
}
type RowCreateIn struct {
	CardID  string `path:"cardId"`
	GroupID string `path:"groupId"`
}
type RowUpdateIn struct {
	ID       string   `path:"id"`
	Position *float64 `json:"position"`
	AfterID  string   `json:"afterId"`
	BeforeID string   `json:"beforeId"`
}

type groupRow struct {
	ID                     string
	Board, Card, BaseGroup sql.NullString
	Name                   string
	Repeatable             bool
	Position               float64
}

func loadGroup(e *ops.Env, q querier, id string) (groupRow, error) {
	var g groupRow
	var rep int
	if q.QueryRowContext(e.Ctx, `SELECT g.id,g.board_id,g.card_id,g.base_group_id,COALESCE(g.name,b.name,''),g.repeatable,g.position
		FROM custom_field_groups g LEFT JOIN base_custom_field_groups b ON b.id=g.base_group_id WHERE g.id=?`, id).
		Scan(&g.ID, &g.Board, &g.Card, &g.BaseGroup, &g.Name, &rep, &g.Position) != nil {
		return g, ops.NotFound("custom field group")
	}
	g.Repeatable = rep != 0
	return g, nil
}

func (g groupRow) scope() (string, []any) {
	if g.Board.Valid {
		return "board_id=?", []any{g.Board.String}
	}
	return "card_id=?", []any{g.Card.String}
}

func scanField(r *sql.Rows) (FieldItem, error) {
	var f FieldItem
	var boardID, gid, bid, opts sql.NullString
	var front int
	err := r.Scan(&f.ID, &boardID, &gid, &bid, &f.Name, &f.Type, &opts, &f.Position, &front)
	f.BoardID, f.GroupID, f.BaseGroupID, f.ShowOnFrontOfCard = strp(boardID), strp(gid), strp(bid), front != 0
	f.Options = []string{}
	if opts.Valid {
		_ = json.Unmarshal([]byte(opts.String), &f.Options)
	}
	return f, err
}

const fieldSelect = `SELECT id,board_id,group_id,base_group_id,name,type,options,position,show_on_front_of_card FROM custom_fields`

func groupFields(e *ops.Env, q querier, g groupRow) ([]FieldItem, error) {
	if g.BaseGroup.Valid {
		return query(e.Ctx, q, scanField, fieldSelect+` WHERE group_id=? OR base_group_id=? ORDER BY position,id`, g.ID, g.BaseGroup.String)
	}
	return query(e.Ctx, q, scanField, fieldSelect+` WHERE group_id=? ORDER BY position,id`, g.ID)
}

func groupItem(g groupRow, fields []FieldItem) GroupItem {
	it := GroupItem{ID: g.ID, Scope: "card", BoardID: strp(g.Board), CardID: strp(g.Card), BaseGroupID: strp(g.BaseGroup),
		Name: g.Name, Repeatable: g.Repeatable, Position: g.Position, Fields: fields, Rows: []RowItem{}}
	if g.Board.Valid {
		it.Scope = "board"
	}
	return it
}

// appliesTo reports whether a group may hold values of the card, for the value and row writers (the caller already
// passed authz.RequireCard Edit): a card-level group applies to its own card; a board-wide group applies when the
// card is placed on that board AND the caller may edit the card there (a board's fields are that board's business:
// authz.RequireCardOn). With a single placement this is exactly "the group is the card's board's".
func appliesTo(e *ops.Env, g groupRow, cardID string) bool {
	if g.Board.Valid {
		return authz.RequireCardOn(e, cardID, g.Board.String, authz.Edit) == nil
	}
	return g.Card.String == cardID
}

func normalizeValue(typ string, options []string, content string) (string, error) {
	switch typ {
	case "number":
		f, err := strconv.ParseFloat(strings.TrimSpace(content), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", ops.Invalid("value must be a number")
		}
		return strconv.FormatFloat(f, 'f', -1, 64), nil
	case "date":
		c := strings.TrimSpace(content)
		if _, err := time.Parse("2006-01-02", c); err == nil {
			return c, nil
		}
		t, err := time.Parse(time.RFC3339, c)
		if err != nil {
			return "", ops.Invalid("value must be a date (YYYY-MM-DD or RFC3339)")
		}
		return t.UTC().Format(time.RFC3339), nil
	case "checkbox":
		switch strings.ToLower(strings.TrimSpace(content)) {
		case "true", "1", "on", "yes":
			return "true", nil
		case "false", "0", "off", "no":
			return "false", nil
		}
		return "", ops.Invalid("value must be true or false")
	case "select":
		for _, o := range options {
			if o == content {
				return content, nil
			}
		}
		return "", ops.Invalid("value is not one of the field's options")
	case "url":
		u, err := url.Parse(strings.TrimSpace(content))
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return "", ops.Invalid("value must be an http(s) URL")
		}
		return u.String(), nil
	}
	if len(content) > 1<<16 {
		return "", ops.Invalid("value too long")
	}
	return content, nil
}

func cleanOptions(in []string) []string {
	seen, out := map[string]bool{}, []string{}
	for _, o := range in {
		o = strings.TrimSpace(o)
		if o != "" && !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out
}

// loadBoardGroupsWithFields loads a board's custom-field groups (with their merged own + base fields)
// and its standalone board fields (group_id IS NULL).
func loadBoardGroupsWithFields(e *ops.Env, board string) ([]groupRow, map[string][]FieldItem, []FieldItem, bool, error) {
	groups, err := query(e.Ctx, e.DB, func(r *sql.Rows) (groupRow, error) {
		var g groupRow
		var rep int
		err := r.Scan(&g.ID, &g.Board, &g.Card, &g.BaseGroup, &g.Name, &rep, &g.Position)
		g.Repeatable = rep != 0
		return g, err
	}, `SELECT g.id,g.board_id,g.card_id,g.base_group_id,COALESCE(g.name,b.name,''),g.repeatable,g.position
		FROM custom_field_groups g LEFT JOIN base_custom_field_groups b ON b.id=g.base_group_id
		WHERE g.board_id=? ORDER BY g.position, g.id`, board)
	if err != nil {
		return nil, nil, nil, false, err
	}
	standalone, err := query(e.Ctx, e.DB, scanField, fieldSelect+` WHERE board_id=? AND group_id IS NULL ORDER BY position, id`, board)
	if err != nil {
		return nil, nil, nil, false, err
	}
	mergedByGroup := map[string][]FieldItem{}
	hasRepeatable := false
	if len(groups) > 0 {
		gIDs := make([]any, 0, len(groups))
		var bIDs []any
		seenBase := map[string]bool{}
		for _, g := range groups {
			gIDs = append(gIDs, g.ID)
			if g.BaseGroup.Valid && g.BaseGroup.String != "" && !seenBase[g.BaseGroup.String] {
				seenBase[g.BaseGroup.String] = true
				bIDs = append(bIDs, g.BaseGroup.String)
			}
			if g.Repeatable {
				hasRepeatable = true
			}
		}
		fq := fieldSelect + ` WHERE group_id IN (` + inPlaceholders(len(gIDs)) + `)`
		fargs := gIDs
		if len(bIDs) > 0 {
			fq += ` OR base_group_id IN (` + inPlaceholders(len(bIDs)) + `)`
			fargs = append(fargs, bIDs...)
		}
		fq += ` ORDER BY position,id`
		allFields, err := query(e.Ctx, e.DB, scanField, fq, fargs...)
		if err != nil {
			return nil, nil, nil, false, err
		}
		fieldsByGroup := map[string][]FieldItem{}
		fieldsByBase := map[string][]FieldItem{}
		for _, f := range allFields {
			if f.GroupID != nil {
				fieldsByGroup[*f.GroupID] = append(fieldsByGroup[*f.GroupID], f)
			}
			if f.BaseGroupID != nil {
				fieldsByBase[*f.BaseGroupID] = append(fieldsByBase[*f.BaseGroupID], f)
			}
		}
		for _, g := range groups {
			own := fieldsByGroup[g.ID]
			var fields []FieldItem
			if g.BaseGroup.Valid && g.BaseGroup.String != "" {
				base := fieldsByBase[g.BaseGroup.String]
				if len(own) == 0 {
					fields = append([]FieldItem{}, base...)
				} else if len(base) == 0 {
					fields = append([]FieldItem{}, own...)
				} else {
					fields = make([]FieldItem, 0, len(own)+len(base))
					fields = append(fields, own...)
					fields = append(fields, base...)
					sort.Slice(fields, func(i, j int) bool {
						if fields[i].Position != fields[j].Position {
							return fields[i].Position < fields[j].Position
						}
						return fields[i].ID < fields[j].ID
					})
				}
			} else {
				fields = append([]FieldItem{}, own...)
			}
			mergedByGroup[g.ID] = fields
		}
	}
	return groups, mergedByGroup, standalone, hasRepeatable, nil
}

func boardFields(e *ops.Env, board string) (BoardFieldsOut, error) {
	groups, mergedByGroup, standalone, _, err := loadBoardGroupsWithFields(e, board)
	if err != nil {
		return BoardFieldsOut{}, err
	}
	outGroups := make([]GroupItem, 0, len(groups))
	for _, g := range groups {
		fields := mergedByGroup[g.ID]
		if fields == nil {
			fields = []FieldItem{}
		}
		outGroups = append(outGroups, groupItem(g, fields))
	}
	if standalone == nil {
		standalone = []FieldItem{}
	}
	return BoardFieldsOut{Groups: outGroups, Fields: standalone}, nil
}

// cardFields assembles every group and standalone field applying to a card as seen on board (the context board:
// the caller can view the card there) with fields, rows and values. Another board's fields are not shown.
func cardFields(e *ops.Env, cardID, board string) ([]GroupItem, error) {
	groups, mergedByGroup, standalone, hasRepeatable, err := loadBoardGroupsWithFields(e, board)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 && len(standalone) == 0 {
		return []GroupItem{}, nil
	}
	rowsByGroup := map[string][]RowItem{}
	if hasRepeatable {
		rlist, err := query(e.Ctx, e.DB, func(r *sql.Rows) (RowItem, error) {
			ri := RowItem{CardID: cardID}
			return ri, r.Scan(&ri.ID, &ri.GroupID, &ri.Position)
		}, `SELECT id,group_id,position FROM custom_field_rows WHERE card_id=? ORDER BY position,id`, cardID)
		if err != nil {
			return nil, err
		}
		for _, ri := range rlist {
			rowsByGroup[ri.GroupID] = append(rowsByGroup[ri.GroupID], ri)
		}
	}
	type vk struct{ g, f, r string }
	vals := map[vk]string{}
	vs, err := query(e.Ctx, e.DB, func(r *sql.Rows) (ValueItem, error) {
		var v ValueItem
		var c sql.NullString
		err := r.Scan(&v.GroupID, &v.FieldID, &v.RowID, &c)
		v.Content = c.String
		return v, err
	}, `SELECT COALESCE(group_id,''),field_id,row_id,content FROM custom_field_values WHERE card_id=?`, cardID)
	if err != nil {
		return nil, err
	}
	for _, v := range vs {
		vals[vk{v.GroupID, v.FieldID, v.RowID}] = v.Content
	}
	out := make([]GroupItem, 0, len(groups)+1)
	if len(standalone) > 0 {
		ri := RowItem{ID: "", CardID: cardID, GroupID: "", Values: map[string]string{}}
		for _, f := range standalone {
			if c, ok := vals[vk{"", f.ID, ""}]; ok {
				ri.Values[f.ID] = c
			}
		}
		b := board
		out = append(out, GroupItem{
			ID:      "",
			Scope:   "board",
			BoardID: &b,
			Name:    "",
			Fields:  standalone,
			Rows:    []RowItem{ri},
		})
	}
	for _, g := range groups {
		fields := mergedByGroup[g.ID]
		if fields == nil {
			fields = []FieldItem{}
		}
		it := groupItem(g, fields)
		rowIDs := []RowItem{{ID: "", CardID: cardID, GroupID: g.ID}}
		if g.Repeatable {
			rowIDs = rowsByGroup[g.ID]
		}
		for _, ri := range rowIDs {
			ri.Values = map[string]string{}
			for _, f := range fields {
				if c, ok := vals[vk{g.ID, f.ID, ri.ID}]; ok {
					ri.Values[f.ID] = c
				}
			}
			it.Rows = append(it.Rows, ri)
		}
		out = append(out, it)
	}
	return out, nil
}

func init() {
	ops.Register(ops.Op{Name: "customfield.list", Summary: "List a board's custom-field groups and standalone custom fields",
		Method: "GET", Path: "/boards/{boardId}/custom-fields", Auth: ops.AuthUser, UI: "GET /ui/boards/{boardId}/custom-fields"},
		func(e *ops.Env, in BoardFieldsIn) (BoardFieldsOut, error) {
			if err := authz.RequireBoard(e, in.BoardID, authz.View); err != nil {
				return BoardFieldsOut{}, err
			}
			return boardFields(e, in.BoardID)
		})

	ops.Register(ops.Op{Name: "customfieldgroup.list", Summary: "Custom-field groups and standalone fields applying to a card on a board, with rows and values",
		Method: "GET", Path: "/cards/{cardId}/custom-field-groups", Auth: ops.AuthPublic, UI: "GET /ui/cards/{id}/fields"},
		func(e *ops.Env, in GroupListIn) ([]GroupItem, error) {
			a, err := authz.CardAccessFor(e, in.CardID, in.BoardID)
			if err != nil {
				return nil, err
			}
			return cardFields(e, in.CardID, a.BoardID)
		})

	ops.Register(ops.Op{Name: "customfieldgroup.create", Summary: "Create a custom-field group for a board", Method: "POST", Path: "/custom-field-groups",
		UI: "POST /ui/custom-field-groups"}, func(e *ops.Env, in GroupCreateIn) (GroupItem, error) {
		if in.CardID != "" {
			return GroupItem{}, ops.Invalid("custom field groups belong to a board, not a card")
		}
		if in.BoardID == "" {
			return GroupItem{}, ops.Invalid("boardId is required")
		}
		board := in.BoardID
		if err := authz.RequireBoard(e, board, authz.Edit); err != nil {
			return GroupItem{}, err
		}
		name := strings.TrimSpace(in.Name)
		if err := ops.CheckLen("name", name, ops.MaxNameLen); err != nil {
			return GroupItem{}, err
		}
		var base any
		if in.BaseGroupID != "" {
			var boardProj string
			if err := e.DB.QueryRowContext(e.Ctx, `SELECT project_id FROM boards WHERE id=?`, board).Scan(&boardProj); err != nil {
				return GroupItem{}, ops.NotFound("board")
			}
			ancIDs, err := db.ProjectAncestorIDs(e.Ctx, e.DB, boardProj)
			if err != nil {
				return GroupItem{}, err
			}
			var bn sql.NullString
			var bgProj string
			if e.DB.QueryRowContext(e.Ctx, `SELECT b.name, b.project_id FROM base_custom_field_groups b WHERE b.id=?`, in.BaseGroupID).Scan(&bn, &bgProj) != nil {
				return GroupItem{}, ops.Invalid("base group not found in this board's project")
			}
			allowed := false
			for _, aid := range ancIDs {
				if aid == bgProj {
					allowed = true
					break
				}
			}
			if !allowed {
				return GroupItem{}, ops.Invalid("base group not found in this board's project")
			}
			base = in.BaseGroupID
		} else if name == "" {
			return GroupItem{}, ops.Invalid("name is required")
		}
		id := db.NewID()
		err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			pos := endPosition(e.Ctx, tx, "custom_field_groups", "board_id=?", board)
			_, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_field_groups(id,board_id,card_id,base_group_id,name,repeatable,position,created_at) VALUES(?,?,NULL,?,?,?,?,?)`,
				id, board, base, nz(name), b2i(in.Repeatable), pos, db.Now())
			return err
		})
		if err != nil {
			return GroupItem{}, err
		}
		g, _ := loadGroup(e, e.DB, id)
		fields, _ := groupFields(e, e.DB, g)
		emit(e, "customFieldGroupCreate", board, "", "customfieldgroup.created", map[string]any{"groupId": id, "name": g.Name})
		return groupItem(g, fields), nil
	})

	groupAuth := func(e *ops.Env, id string, min authz.Level) (groupRow, string, error) {
		g, err := loadGroup(e, e.DB, id)
		if err != nil {
			return g, "", err
		}
		if !g.Board.Valid { // a card-level group: the card's access (any placement), the context board
			board, err := authz.RequireCard(e, g.Card.String, min)
			return g, board, err
		}
		return g, g.Board.String, authz.RequireBoard(e, g.Board.String, min)
	}

	ops.Register(ops.Op{Name: "customfieldgroup.update", Summary: "Rename, reposition or toggle repeatable on a custom-field group", Method: "PATCH", Path: "/custom-field-groups/{id}",
		UI: "POST /ui/custom-field-groups/{id}"}, func(e *ops.Env, in GroupUpdateIn) (GroupItem, error) {
		g, board, err := groupAuth(e, in.ID, authz.Edit)
		if err != nil {
			return GroupItem{}, err
		}
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			var sets []string
			var args []any
			if in.Name != nil {
				n := strings.TrimSpace(*in.Name)
				if n == "" && !g.BaseGroup.Valid {
					return ops.Invalid("name cannot be empty")
				}
				if err := ops.CheckLen("name", n, ops.MaxNameLen); err != nil {
					return err
				}
				sets, args = append(sets, "name=?"), append(args, nz(n))
			}
			if in.Repeatable != nil && *in.Repeatable != g.Repeatable {
				var n int
				_ = tx.QueryRowContext(e.Ctx, `SELECT (SELECT COUNT(*) FROM custom_field_values WHERE group_id=?)+(SELECT COUNT(*) FROM custom_field_rows WHERE group_id=?)`, in.ID, in.ID).Scan(&n)
				if n > 0 {
					return ops.Conflict("cannot change repeatable while the group holds values; delete them first")
				}
				sets, args = append(sets, "repeatable=?"), append(args, b2i(*in.Repeatable))
			}
			scope, scopeArgs := g.scope()
			pos, ok, err := place(e.Ctx, tx, "custom_field_groups", scope, scopeArgs, in.ID, in.AfterID, in.BeforeID, in.Position)
			if err != nil {
				return err
			}
			if ok {
				sets, args = append(sets, "position=?"), append(args, pos)
			}
			if len(sets) == 0 {
				return nil
			}
			args = append(args, in.ID)
			_, err = tx.ExecContext(e.Ctx, `UPDATE custom_field_groups SET `+strings.Join(sets, ",")+` WHERE id=?`, args...)
			return err
		})
		if err != nil {
			return GroupItem{}, err
		}
		g, _ = loadGroup(e, e.DB, in.ID)
		fields, _ := groupFields(e, e.DB, g)
		emit(e, "customFieldGroupUpdate", board, g.Card.String, "customfieldgroup.updated", map[string]any{"groupId": in.ID, "name": g.Name})
		return groupItem(g, fields), nil
	})

	ops.Register(ops.Op{Name: "customfieldgroup.delete", Summary: "Delete a custom-field group (non-repeatable fields become standalone board fields)", Method: "DELETE", Path: "/custom-field-groups/{id}",
		UI: "POST /ui/custom-field-groups/{id}/delete"}, func(e *ops.Env, in IDIn) (DeletedOut, error) {
		g, board, err := groupAuth(e, in.ID, authz.Edit)
		if err != nil {
			return DeletedOut{}, err
		}
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			if g.Repeatable || g.BaseGroup.Valid || !g.Board.Valid {
				if _, err := tx.ExecContext(e.Ctx, `DELETE FROM custom_field_values WHERE group_id=?`, in.ID); err != nil {
					return err
				}
			}
			if !g.Board.Valid {
				if _, err := tx.ExecContext(e.Ctx, `DELETE FROM custom_fields WHERE group_id=?`, in.ID); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(e.Ctx, `DELETE FROM custom_field_groups WHERE id=?`, in.ID)
			return err
		})
		if err != nil {
			return DeletedOut{}, err
		}
		emit(e, "customFieldGroupDelete", board, g.Card.String, "customfieldgroup.deleted", map[string]any{"groupId": in.ID, "name": g.Name})
		return DeletedOut{ID: in.ID, CardID: g.Card.String}, nil
	})

	ops.Register(ops.Op{Name: "customfield.create", Summary: "Add a standalone field to a board, a group, or a project base group", Method: "POST", Path: "/custom-fields",
		UI: "POST /ui/custom-fields"}, func(e *ops.Env, in FieldCreateIn) (FieldItem, error) {
		targets := 0
		for _, s := range []string{in.BoardID, in.GroupID, in.BaseGroupID} {
			if s != "" {
				targets++
			}
		}
		if targets != 1 {
			return FieldItem{}, ops.Invalid("exactly one of boardId, groupId, or baseGroupId is required")
		}
		typ := in.Type
		if typ == "" {
			typ = "text"
		}
		if !fieldTypes[typ] {
			return FieldItem{}, ops.Invalid("type must be one of text, number, date, checkbox, select, url")
		}
		opts := cleanOptions(in.Options)
		if typ == "select" && len(opts) == 0 {
			return FieldItem{}, ops.Invalid("select fields need at least one option")
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return FieldItem{}, ops.Invalid("name is required")
		}
		if err := ops.CheckLen("name", name, ops.MaxNameLen); err != nil {
			return FieldItem{}, err
		}
		var board, fieldBoardID, cardID string
		switch {
		case in.BoardID != "":
			if err := authz.RequireBoard(e, in.BoardID, authz.Edit); err != nil {
				return FieldItem{}, err
			}
			board, fieldBoardID = in.BoardID, in.BoardID
		case in.GroupID != "":
			g, b, err := groupAuth(e, in.GroupID, authz.Edit)
			if err != nil {
				return FieldItem{}, err
			}
			if g.BaseGroup.Valid {
				return FieldItem{}, ops.Invalid("fields of a base-derived group are managed on the base group")
			}
			board, cardID = b, g.Card.String
			if g.Board.Valid {
				fieldBoardID = g.Board.String
			}
		default:
			var project string
			if e.DB.QueryRowContext(e.Ctx, `SELECT project_id FROM base_custom_field_groups WHERE id=?`, in.BaseGroupID).Scan(&project) != nil {
				return FieldItem{}, ops.NotFound("base custom field group")
			}
			if err := authz.RequireProject(e, project, authz.Manage); err != nil {
				return FieldItem{}, err
			}
		}
		ob, _ := json.Marshal(opts)
		id := db.NewID()
		err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			var pos float64
			switch {
			case in.BoardID != "":
				pos = endPosition(e.Ctx, tx, "custom_fields", "board_id=? AND group_id IS NULL", in.BoardID)
			case in.GroupID != "":
				pos = endPosition(e.Ctx, tx, "custom_fields", "group_id=?", in.GroupID)
			default:
				pos = endPosition(e.Ctx, tx, "custom_fields", "base_group_id=?", in.BaseGroupID)
			}
			_, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_fields(id,board_id,group_id,base_group_id,name,type,options,position,show_on_front_of_card) VALUES(?,?,?,?,?,?,?,?,?)`,
				id, nz(fieldBoardID), nz(in.GroupID), nz(in.BaseGroupID), name, typ, string(ob), pos, b2i(in.ShowOnFrontOfCard))
			return err
		})
		if err != nil {
			return FieldItem{}, err
		}
		if board != "" {
			emit(e, "customFieldCreate", board, cardID, "customfield.created", map[string]any{"fieldId": id, "name": name})
		}
		fs, err := query(e.Ctx, e.DB, scanField, fieldSelect+` WHERE id=?`, id)
		if err != nil || len(fs) == 0 {
			return FieldItem{}, err
		}
		return fs[0], nil
	})

	// fieldAuth resolves a field to its board, group, or base group and authorizes the caller.
	fieldAuth := func(e *ops.Env, id string) (f FieldItem, board, cardID string, err error) {
		fs, err := query(e.Ctx, e.DB, scanField, fieldSelect+` WHERE id=?`, id)
		if err != nil {
			return
		}
		if len(fs) == 0 {
			err = ops.NotFound("custom field")
			return
		}
		f = fs[0]
		if f.GroupID != nil {
			var g groupRow
			if g, board, err = groupAuth(e, *f.GroupID, authz.Edit); err != nil {
				return
			}
			cardID = g.Card.String
			return
		}
		if f.BoardID != nil {
			board = *f.BoardID
			err = authz.RequireBoard(e, board, authz.Edit)
			return
		}
		if f.BaseGroupID == nil {
			err = ops.NotFound("custom field")
			return
		}
		var project string
		_ = e.DB.QueryRowContext(e.Ctx, `SELECT project_id FROM base_custom_field_groups WHERE id=?`, *f.BaseGroupID).Scan(&project)
		err = authz.RequireProject(e, project, authz.Manage)
		return
	}

	ops.Register(ops.Op{Name: "customfield.update", Summary: "Edit a custom field (name, type, options, group, front-of-card, position)", Method: "PATCH", Path: "/custom-fields/{id}",
		UI: "POST /ui/custom-fields/{id}"}, func(e *ops.Env, in FieldUpdateIn) (FieldItem, error) {
		f, board, cardID, err := fieldAuth(e, in.ID)
		if err != nil {
			return FieldItem{}, err
		}
		typ := f.Type
		if in.Type != nil {
			if !fieldTypes[*in.Type] {
				return FieldItem{}, ops.Invalid("type must be one of text, number, date, checkbox, select, url")
			}
			typ = *in.Type
		}
		opts := f.Options
		if in.Options != nil {
			opts = cleanOptions(*in.Options)
		}
		if typ == "select" && len(opts) == 0 {
			return FieldItem{}, ops.Invalid("select fields need at least one option")
		}

		curGroup := ""
		if f.GroupID != nil {
			curGroup = *f.GroupID
		}
		wantGroup := curGroup
		movingGroup := false
		var srcRep, dstRep bool
		if in.GroupID != nil {
			if f.BaseGroupID != nil || f.BoardID == nil {
				return FieldItem{}, ops.Invalid("only board custom fields can move between groups and standalone")
			}
			wantGroup = strings.TrimSpace(*in.GroupID)
			if wantGroup != curGroup {
				movingGroup = true
				if curGroup != "" {
					srcG, err := loadGroup(e, e.DB, curGroup)
					if err != nil {
						return FieldItem{}, err
					}
					srcRep = srcG.Repeatable
				}
				if wantGroup != "" {
					dstG, err := loadGroup(e, e.DB, wantGroup)
					if err != nil || !dstG.Board.Valid || dstG.Board.String != *f.BoardID {
						return FieldItem{}, ops.NotFound("custom field group")
					}
					if dstG.BaseGroup.Valid {
						return FieldItem{}, ops.Invalid("fields of a base-derived group are managed on the base group")
					}
					dstRep = dstG.Repeatable
				}
			}
		}

		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			ob, _ := json.Marshal(opts)
			sets := []string{"type=?", "options=?"}
			args := []any{typ, string(ob)}
			if in.Name != nil {
				n := strings.TrimSpace(*in.Name)
				if n == "" {
					return ops.Invalid("name cannot be empty")
				}
				if err := ops.CheckLen("name", n, ops.MaxNameLen); err != nil {
					return err
				}
				sets, args = append(sets, "name=?"), append(args, n)
			}
			if typ != f.Type {
				if _, err := tx.ExecContext(e.Ctx, `DELETE FROM custom_field_values WHERE field_id=?`, in.ID); err != nil {
					return err
				}
			}
			if movingGroup {
				if srcRep || dstRep {
					var n int
					if err := tx.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM custom_field_values WHERE field_id=?`, in.ID).Scan(&n); err != nil {
						return err
					}
					if n > 0 {
						return ops.Conflict("cannot move a field with existing values into or out of a repeatable group")
					}
				}
				sets, args = append(sets, "group_id=?"), append(args, nz(wantGroup))
				if _, err := tx.ExecContext(e.Ctx, `UPDATE custom_field_values SET group_id=? WHERE field_id=?`, nz(wantGroup), in.ID); err != nil {
					return err
				}
			}
			if in.ShowOnFrontOfCard != nil {
				sets, args = append(sets, "show_on_front_of_card=?"), append(args, b2i(*in.ShowOnFrontOfCard))
			}
			var scope string
			var scopeArgs []any
			switch {
			case movingGroup && wantGroup != "":
				scope, scopeArgs = "group_id=?", []any{wantGroup}
			case movingGroup && wantGroup == "":
				scope, scopeArgs = "board_id=? AND group_id IS NULL", []any{*f.BoardID}
			case f.GroupID != nil:
				scope, scopeArgs = "group_id=?", []any{*f.GroupID}
			case f.BoardID != nil:
				scope, scopeArgs = "board_id=? AND group_id IS NULL", []any{*f.BoardID}
			default:
				scope, scopeArgs = "base_group_id=?", []any{*f.BaseGroupID}
			}
			if movingGroup && in.AfterID == "" && in.BeforeID == "" && in.Position == nil {
				pos := endPosition(e.Ctx, tx, "custom_fields", scope, scopeArgs...)
				sets, args = append(sets, "position=?"), append(args, pos)
			} else {
				pos, ok, err := place(e.Ctx, tx, "custom_fields", scope, scopeArgs, in.ID, in.AfterID, in.BeforeID, in.Position)
				if err != nil {
					return err
				}
				if ok {
					sets, args = append(sets, "position=?"), append(args, pos)
				}
			}
			args = append(args, in.ID)
			_, err = tx.ExecContext(e.Ctx, `UPDATE custom_fields SET `+strings.Join(sets, ",")+` WHERE id=?`, args...)
			return err
		})
		if err != nil {
			return FieldItem{}, err
		}
		if board != "" {
			emit(e, "customFieldUpdate", board, cardID, "customfield.updated", map[string]any{"fieldId": in.ID})
		}
		fs, err := query(e.Ctx, e.DB, scanField, fieldSelect+` WHERE id=?`, in.ID)
		if err != nil || len(fs) == 0 {
			return FieldItem{}, err
		}
		return fs[0], nil
	})

	ops.Register(ops.Op{Name: "customfield.delete", Summary: "Delete a custom field and its values", Method: "DELETE", Path: "/custom-fields/{id}",
		UI: "POST /ui/custom-fields/{id}/delete"}, func(e *ops.Env, in IDIn) (DeletedOut, error) {
		f, board, cardID, err := fieldAuth(e, in.ID)
		if err != nil {
			return DeletedOut{}, err
		}
		if _, err := e.DB.ExecContext(e.Ctx, `DELETE FROM custom_fields WHERE id=?`, in.ID); err != nil {
			return DeletedOut{}, err
		}
		if board != "" {
			emit(e, "customFieldDelete", board, cardID, "customfield.deleted", map[string]any{"fieldId": in.ID, "name": f.Name})
		}
		return DeletedOut{ID: in.ID, CardID: cardID}, nil
	})

	// valueTarget validates (card, group, field, row) and returns the field and board.
	// When groupID == "", the field must be a standalone board field on a placement board the caller can edit.
	valueTarget := func(e *ops.Env, cardID, groupID, fieldID, rowID string) (FieldItem, groupRow, string, error) {
		board, err := authz.RequireCard(e, cardID, authz.Edit)
		if err != nil {
			return FieldItem{}, groupRow{}, "", err
		}
		if groupID == "" {
			fs, err := query(e.Ctx, e.DB, scanField, fieldSelect+` WHERE id=?`, fieldID)
			if err != nil {
				return FieldItem{}, groupRow{}, "", err
			}
			if len(fs) == 0 || fs[0].BoardID == nil {
				return FieldItem{}, groupRow{}, "", ops.NotFound("custom field")
			}
			f := fs[0]
			if authz.RequireCardOn(e, cardID, *f.BoardID, authz.Edit) != nil {
				return f, groupRow{}, "", ops.NotFound("custom field")
			}
			if f.GroupID != nil {
				return f, groupRow{}, "", ops.Invalid("groupId is required for grouped custom fields")
			}
			if rowID != "" {
				return f, groupRow{}, "", ops.Invalid("rowId is only valid for repeatable groups")
			}
			return f, groupRow{Board: sql.NullString{String: *f.BoardID, Valid: true}}, *f.BoardID, nil
		}
		g, err := loadGroup(e, e.DB, groupID)
		if err != nil || !appliesTo(e, g, cardID) {
			return FieldItem{}, g, "", ops.NotFound("custom field group")
		}
		fields, err := groupFields(e, e.DB, g)
		if err != nil {
			return FieldItem{}, g, "", err
		}
		var f FieldItem
		found := false
		for _, x := range fields {
			if x.ID == fieldID {
				f, found = x, true
			}
		}
		if !found {
			return f, g, "", ops.NotFound("custom field")
		}
		if g.Repeatable {
			var n int
			_ = e.DB.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM custom_field_rows WHERE id=? AND card_id=? AND group_id=?`, rowID, cardID, groupID).Scan(&n)
			if rowID == "" || n == 0 {
				return f, g, "", ops.Invalid("rowId must reference an existing row of this repeatable group")
			}
		} else if rowID != "" {
			return f, g, "", ops.Invalid("rowId is only valid for repeatable groups")
		}
		return f, g, board, nil
	}

	ops.Register(ops.Op{Name: "customfieldvalue.set", Summary: "Set a card's value for a custom field (validated by field type); empty clears", Method: "PUT", Path: "/cards/{cardId}/custom-field-values",
		UI: "POST /ui/cards/{cardId}/custom-field-values"}, func(e *ops.Env, in ValueSetIn) (ValueItem, error) {
		f, g, board, err := valueTarget(e, in.CardID, in.GroupID, in.FieldID, in.RowID)
		if err != nil {
			return ValueItem{}, err
		}
		board, scope := groupScope(g, board)
		out := ValueItem{CardID: in.CardID, GroupID: in.GroupID, FieldID: in.FieldID, RowID: in.RowID}
		if in.Content == "" {
			if in.GroupID == "" {
				_, err = e.DB.ExecContext(e.Ctx, `DELETE FROM custom_field_values WHERE card_id=? AND group_id IS NULL AND field_id=? AND row_id=?`, in.CardID, in.FieldID, in.RowID)
			} else {
				_, err = e.DB.ExecContext(e.Ctx, `DELETE FROM custom_field_values WHERE card_id=? AND group_id=? AND field_id=? AND row_id=?`, in.CardID, in.GroupID, in.FieldID, in.RowID)
			}
			if err != nil {
				return out, err
			}
			emitScoped(e, "customFieldValueDelete", board, in.CardID, "customfieldvalue.updated", map[string]any{"fieldId": in.FieldID, "name": f.Name}, scope)
			return out, nil
		}
		content, err := normalizeValue(f.Type, f.Options, in.Content)
		if err != nil {
			return out, err
		}
		if in.GroupID == "" {
			_, err = e.DB.ExecContext(e.Ctx, `INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES(?,?,NULL,?,?,?)
				ON CONFLICT(card_id,field_id,row_id) WHERE group_id IS NULL DO UPDATE SET content=excluded.content`, db.NewID(), in.CardID, in.FieldID, in.RowID, content)
		} else {
			_, err = e.DB.ExecContext(e.Ctx, `INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES(?,?,?,?,?,?)
				ON CONFLICT(card_id,group_id,field_id,row_id) WHERE group_id IS NOT NULL DO UPDATE SET content=excluded.content`, db.NewID(), in.CardID, in.GroupID, in.FieldID, in.RowID, content)
		}
		if err != nil {
			return out, err
		}
		out.Content = content
		emitScoped(e, "customFieldValueUpdate", board, in.CardID, "customfieldvalue.updated", map[string]any{"fieldId": in.FieldID, "name": f.Name, "content": clip(content, 200)}, scope)
		return out, nil
	})

	ops.Register(ops.Op{Name: "customfieldvalue.clear", Summary: "Remove a card's value for a custom field", Method: "POST", Path: "/cards/{cardId}/custom-field-values/clear",
		UI: "POST /ui/cards/{cardId}/custom-field-values/clear"}, func(e *ops.Env, in ValueClearIn) (ValueItem, error) {
		f, g, board, err := valueTarget(e, in.CardID, in.GroupID, in.FieldID, in.RowID)
		if err != nil {
			return ValueItem{}, err
		}
		board, scope := groupScope(g, board)
		if in.GroupID == "" {
			_, err = e.DB.ExecContext(e.Ctx, `DELETE FROM custom_field_values WHERE card_id=? AND group_id IS NULL AND field_id=? AND row_id=?`, in.CardID, in.FieldID, in.RowID)
		} else {
			_, err = e.DB.ExecContext(e.Ctx, `DELETE FROM custom_field_values WHERE card_id=? AND group_id=? AND field_id=? AND row_id=?`, in.CardID, in.GroupID, in.FieldID, in.RowID)
		}
		if err != nil {
			return ValueItem{}, err
		}
		emitScoped(e, "customFieldValueDelete", board, in.CardID, "customfieldvalue.updated", map[string]any{"fieldId": in.FieldID, "name": f.Name}, scope)
		return ValueItem{CardID: in.CardID, GroupID: in.GroupID, FieldID: in.FieldID, RowID: in.RowID}, nil
	})

	ops.Register(ops.Op{Name: "customfieldrow.create", Summary: "Add a row to a repeatable custom-field group on a card", Method: "POST", Path: "/cards/{cardId}/custom-field-groups/{groupId}/rows",
		UI: "POST /ui/cards/{cardId}/custom-field-groups/{groupId}/rows"}, func(e *ops.Env, in RowCreateIn) (RowItem, error) {
		board, err := authz.RequireCard(e, in.CardID, authz.Edit)
		if err != nil {
			return RowItem{}, err
		}
		g, err := loadGroup(e, e.DB, in.GroupID)
		if err != nil || !appliesTo(e, g, in.CardID) {
			return RowItem{}, ops.NotFound("custom field group")
		}
		if !g.Repeatable {
			return RowItem{}, ops.Invalid("group is not repeatable")
		}
		id := db.NewID()
		var pos float64
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			pos = endPosition(e.Ctx, tx, "custom_field_rows", "card_id=? AND group_id=?", in.CardID, in.GroupID)
			_, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_field_rows(id,card_id,group_id,position,created_at) VALUES(?,?,?,?,?)`, id, in.CardID, in.GroupID, pos, db.Now())
			return err
		})
		if err != nil {
			return RowItem{}, err
		}
		board, scope := groupScope(g, board)
		emitScoped(e, "customFieldRowCreate", board, in.CardID, "customfieldvalue.updated", map[string]any{"groupId": in.GroupID, "name": g.Name}, scope)
		return RowItem{ID: id, CardID: in.CardID, GroupID: in.GroupID, Position: pos, Values: map[string]string{}}, nil
	})

	rowAuth := func(e *ops.Env, id string) (cardID, groupID, board string, g groupRow, err error) {
		if e.DB.QueryRowContext(e.Ctx, `SELECT card_id,group_id FROM custom_field_rows WHERE id=?`, id).Scan(&cardID, &groupID) != nil {
			return "", "", "", g, ops.NotFound("row")
		}
		board, err = authz.RequireCard(e, cardID, authz.Edit)
		if err != nil {
			return "", "", "", g, err
		}
		g, err = loadGroup(e, e.DB, groupID)
		if err != nil || !appliesTo(e, g, cardID) {
			return "", "", "", g, ops.NotFound("row")
		}
		return cardID, groupID, board, g, nil
	}

	ops.Register(ops.Op{Name: "customfieldrow.update", Summary: "Reorder a row of a repeatable group", Method: "PATCH", Path: "/custom-field-rows/{id}",
		UI: "POST /ui/custom-field-rows/{id}"}, func(e *ops.Env, in RowUpdateIn) (RowItem, error) {
		cardID, groupID, board, g, err := rowAuth(e, in.ID)
		if err != nil {
			return RowItem{}, err
		}
		var pos float64
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			p, ok, err := place(e.Ctx, tx, "custom_field_rows", "card_id=? AND group_id=?", []any{cardID, groupID}, in.ID, in.AfterID, in.BeforeID, in.Position)
			if err != nil {
				return err
			}
			if ok {
				if _, err = tx.ExecContext(e.Ctx, `UPDATE custom_field_rows SET position=? WHERE id=?`, p, in.ID); err != nil {
					return err
				}
			}
			return tx.QueryRowContext(e.Ctx, `SELECT position FROM custom_field_rows WHERE id=?`, in.ID).Scan(&pos)
		})
		if err != nil {
			return RowItem{}, err
		}
		board, scope := groupScope(g, board)
		emitScoped(e, "customFieldRowUpdate", board, cardID, "customfieldvalue.updated", map[string]any{"groupId": groupID}, scope)
		return RowItem{ID: in.ID, CardID: cardID, GroupID: groupID, Position: pos, Values: map[string]string{}}, nil
	})

	ops.Register(ops.Op{Name: "customfieldrow.delete", Summary: "Delete a row of a repeatable group and its values", Method: "DELETE", Path: "/custom-field-rows/{id}",
		UI: "POST /ui/custom-field-rows/{id}/delete"}, func(e *ops.Env, in IDIn) (DeletedOut, error) {
		cardID, groupID, board, g, err := rowAuth(e, in.ID)
		if err != nil {
			return DeletedOut{}, err
		}
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(e.Ctx, `DELETE FROM custom_field_values WHERE card_id=? AND group_id=? AND row_id=?`, cardID, groupID, in.ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(e.Ctx, `DELETE FROM custom_field_rows WHERE id=?`, in.ID)
			return err
		})
		if err != nil {
			return DeletedOut{}, err
		}
		board, scope := groupScope(g, board)
		emitScoped(e, "customFieldRowDelete", board, cardID, "customfieldvalue.updated", map[string]any{"groupId": groupID}, scope)
		return DeletedOut{in.ID, cardID}, nil
	})
}

// groupScope is the board scope of an event about a card's values in group g: a board-wide group is that board's
// vocabulary (shown on that board only), so the event stays on that board; a card-level group's events reach every
// board the card is on (nil scope) from the caller's context board.
func groupScope(g groupRow, ctxBoard string) (string, []string) {
	if g.Board.Valid && g.Board.String != "" {
		return g.Board.String, []string{g.Board.String}
	}
	return ctxBoard, nil
}
