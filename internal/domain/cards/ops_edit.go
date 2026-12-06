package cards

import (
	"database/sql"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

// IdleAfter is how long an editing heartbeat may be silent before another user may take over.
const IdleAfter = 60 * time.Second

// EditHolder is a user currently (or recently) editing a card field.
type EditHolder struct {
	UserID    string `json:"userId"`
	Name      string `json:"name"`
	Field     string `json:"field"`
	TouchedAt string `json:"touchedAt"`
	Idle      bool   `json:"idle" desc:"no heartbeat for more than 60s: others may take over"`
	Me        bool   `json:"me"`
}

type EditTouchIn struct {
	ID       string `path:"id"`
	Field    string `json:"field" desc:"field being edited, default description"`
	Takeover bool   `json:"takeover" desc:"claim the lock from a holder who has been idle > 60s"`
}

type EditReleaseIn struct {
	ID    string `path:"id"`
	Field string `json:"field" desc:"default description"`
}

type EditTouchOut struct {
	Granted bool         `json:"granted"`
	Holder  *EditHolder  `json:"holder,omitempty" desc:"the user blocking you when not granted"`
	Editors []EditHolder `json:"editors"`
}

type EditListOut struct {
	Editors []EditHolder `json:"editors"`
}

func init() {
	ops.Register(ops.Op{Name: "card.edit.touch", Summary: "Claim/heartbeat the collaborative edit lock on a card field", Method: "POST", Path: "/cards/{id}/editing",
		UI: "POST /ui/cards/{id}/editing/touch"}, editTouch)
	ops.Register(ops.Op{Name: "card.edit.release", Summary: "Release your edit lock on a card field", Method: "DELETE", Path: "/cards/{id}/editing",
		UI: "POST /ui/cards/{id}/editing/release"}, func(e *ops.Env, in EditReleaseIn) (EditListOut, error) {
		boardID, err := viewCard(e, in.ID)
		if err != nil {
			return EditListOut{}, err
		}
		f := in.Field
		if f == "" {
			f = "description"
		}
		if _, err := e.DB.ExecContext(e.Ctx, `DELETE FROM card_editing WHERE card_id=? AND user_id=? AND field=?`, in.ID, e.User.UserID, f); err != nil {
			return EditListOut{}, err
		}
		list := editors(e, in.ID)
		publishEditing(e, boardID, in.ID, list)
		return EditListOut{list}, nil
	})
	ops.Register(ops.Op{Name: "card.edit.list", Summary: "Who is editing which fields of a card", Method: "GET", Path: "/cards/{id}/editing",
		UI: "GET /ui/cards/{id}/editing"}, func(e *ops.Env, in IDIn) (EditListOut, error) {
		a, err := authz.CardAccessFor(e, in.ID, "")
		if err != nil {
			return EditListOut{}, err
		}
		list := editors(e, in.ID)
		if !isCardMember(e, a) {
			list = redactPublicEditors(e, list)
		}
		return EditListOut{list}, nil
	})
}

func publishEditing(e *ops.Env, boardID, cardID string, list []EditHolder) {
	if e.Hub == nil {
		return
	}
	pub := make([]EditHolder, len(list))
	for i, h := range list {
		h.Me = false
		pub[i] = h
	}
	boards, _ := placementBoards(e, e.DB, cardID)
	if len(boards) == 0 && boardID != "" {
		boards = []string{boardID}
	}
	for _, b := range boards {
		e.Hub.Publish(rtEvent("card.editing", "board:"+b, map[string]any{"cardId": cardID, "editors": pub}))
	}
}

// editors lists lock holders (everything newer than 10 minutes), freshest first.
func editors(e *ops.Env, cardID string) []EditHolder {
	out := []EditHolder{}
	cutoff := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT ce.user_id,COALESCE(u.name,''),ce.field,ce.touched_at FROM card_editing ce LEFT JOIN users u ON u.id=ce.user_id
		WHERE ce.card_id=? AND ce.touched_at>=? ORDER BY ce.touched_at DESC`, cardID, cutoff)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var h EditHolder
		_ = rows.Scan(&h.UserID, &h.Name, &h.Field, &h.TouchedAt)
		if t, err := time.Parse(time.RFC3339, h.TouchedAt); err == nil {
			h.Idle = time.Since(t) > IdleAfter
		}
		h.Me = e.User != nil && h.UserID == e.User.UserID
		out = append(out, h)
	}
	return out
}

func editTouch(e *ops.Env, in EditTouchIn) (EditTouchOut, error) {
	boardID, err := editCard(e, in.ID)
	if err != nil {
		return EditTouchOut{}, err
	}
	field := in.Field
	if field == "" {
		field = "description"
	}
	var blocker *EditHolder
	err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		cutoff := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
		_, _ = tx.ExecContext(e.Ctx, `DELETE FROM card_editing WHERE touched_at<?`, cutoff)
		rows, err := tx.QueryContext(e.Ctx, `SELECT ce.user_id,COALESCE(u.name,''),ce.touched_at FROM card_editing ce LEFT JOIN users u ON u.id=ce.user_id
			WHERE ce.card_id=? AND ce.field=? AND ce.user_id<>?`, in.ID, field, e.User.UserID)
		if err != nil {
			return err
		}
		var others []EditHolder
		for rows.Next() {
			h := EditHolder{Field: field}
			_ = rows.Scan(&h.UserID, &h.Name, &h.TouchedAt)
			if t, err := time.Parse(time.RFC3339, h.TouchedAt); err == nil {
				h.Idle = time.Since(t) > IdleAfter
			}
			others = append(others, h)
		}
		rows.Close()
		for i := range others {
			if !others[i].Idle || !in.Takeover {
				blocker = &others[i]
				return nil
			}
		}
		for _, h := range others { // takeover of idle holders
			_, _ = tx.ExecContext(e.Ctx, `DELETE FROM card_editing WHERE card_id=? AND field=? AND user_id=?`, in.ID, field, h.UserID)
		}
		_, err = tx.ExecContext(e.Ctx, `INSERT INTO card_editing(card_id,user_id,field,touched_at) VALUES(?,?,?,?)
			ON CONFLICT(card_id,user_id,field) DO UPDATE SET touched_at=excluded.touched_at`, in.ID, e.User.UserID, field, db.Now())
		return err
	})
	if err != nil {
		return EditTouchOut{}, err
	}
	list := editors(e, in.ID)
	if blocker == nil {
		publishEditing(e, boardID, in.ID, list)
	}
	return EditTouchOut{Granted: blocker == nil, Holder: blocker, Editors: list}, nil
}

// ---- calendar + map views

type CalendarIn struct {
	BoardID string `path:"boardId"`
	Month   string `query:"month" desc:"YYYY-MM, default current month"`
	Show    string `query:"show" desc:"which cards to include: active (default), archived, or all"`
}

type CalendarCard struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	StartDate      string   `json:"startDate,omitempty"`
	DueDate        string   `json:"dueDate"`
	ClosedAt       string   `json:"closedAt,omitempty" desc:"when the card was closed (UTC)"`
	CalendarDate   string   `json:"calendarDate" desc:"date plotted on the calendar: closedAt when closed, otherwise dueDate or startDate"`
	IsDueCompleted bool     `json:"isDueCompleted"`
	IsClosed       bool     `json:"isClosed" desc:"the card is closed (done)"`
	IsArchived     bool     `json:"isArchived,omitempty" desc:"the card is archived on this board"`
	ListID         string   `json:"listId"`
	Colors         []string `json:"labelColors"`
}

type CalendarOut struct {
	Month       string         `json:"month"`
	From        string         `json:"from" desc:"first grid day (Monday)"`
	To          string         `json:"to" desc:"last grid day (Sunday)"`
	Cards       []CalendarCard `json:"cards"`
	Unscheduled []CalendarCard `json:"unscheduled" desc:"open active cards without due date (up to 50)"`
}

type MapPoint struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Lat          float64 `json:"lat"`
	Lng          float64 `json:"lng"`
	LocationName string  `json:"locationName"`
	ListID       string  `json:"listId"`
}

type MapOut struct {
	Points []MapPoint `json:"points"`
}

func init() {
	ops.Register(ops.Op{Name: "card.calendar", Summary: "Cards of a board for a month grid (due date, or closed date once closed; active by default, or archived/all via show)", Method: "GET", Path: "/boards/{boardId}/calendar",
		UI: "GET /boards/{id}/calendar"}, calendar)
	ops.Register(ops.Op{Name: "card.map", Summary: "Cards of a board that have a map location", Method: "GET", Path: "/boards/{boardId}/map",
		UI: "GET /boards/{id}/map"}, func(e *ops.Env, in InboxIn) (MapOut, error) {
		if err := authz.RequireBoard(e, in.BoardID, authz.View); err != nil {
			return MapOut{}, err
		}
		out := MapOut{Points: []MapPoint{}}
		rows, err := e.DB.QueryContext(e.Ctx, `SELECT c.id,c.name,c.lat,c.lng,COALESCE(c.location_name,''),p.list_id FROM card_placements p JOIN cards c ON c.id=p.card_id JOIN lists l ON l.id=p.list_id
			WHERE p.board_id=? AND c.lat IS NOT NULL AND c.lng IS NOT NULL AND c.is_draft=0 AND c.is_template=0 AND l.type IN ('active','closed') ORDER BY c.name, c.id`, in.BoardID)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var p MapPoint
			_ = rows.Scan(&p.ID, &p.Name, &p.Lat, &p.Lng, &p.LocationName, &p.ListID)
			out.Points = append(out.Points, p)
		}
		return out, nil
	})
}

func calendar(e *ops.Env, in CalendarIn) (CalendarOut, error) {
	if err := authz.RequireBoard(e, in.BoardID, authz.View); err != nil {
		return CalendarOut{}, err
	}
	show, err := normalizeCalShow(in.Show)
	if err != nil {
		return CalendarOut{}, err
	}
	m := time.Now().UTC()
	if in.Month != "" {
		t, err := time.Parse("2006-01", in.Month)
		if err != nil {
			return CalendarOut{}, ops.Invalid("month must be YYYY-MM")
		}
		m = t
	}
	first := time.Date(m.Year(), m.Month(), 1, 0, 0, 0, 0, time.UTC)
	from := first.AddDate(0, 0, -((int(first.Weekday()) + 6) % 7)) // back to Monday
	last := first.AddDate(0, 1, -1)
	to := last.AddDate(0, 0, (7-int(last.Weekday()))%7) // forward to Sunday
	out := CalendarOut{Month: first.Format("2006-01"), From: from.Format("2006-01-02"), To: to.Format("2006-01-02"), Cards: []CalendarCard{}, Unscheduled: []CalendarCard{}}
	load := func(q string, args ...any) ([]CalendarCard, error) {
		res := []CalendarCard{}
		rows, err := e.DB.QueryContext(e.Ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c CalendarCard
			var start, due, closedAt, calDate *string
			var done *bool
			if err := rows.Scan(&c.ID, &c.Name, &start, &due, &closedAt, &calDate, &done, &c.IsClosed, &c.IsArchived, &c.ListID); err != nil {
				rows.Close()
				return nil, err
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
			if calDate != nil {
				c.CalendarDate = *calDate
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
		byID := make(map[string]int, len(res))
		ids := make([]string, len(res))
		for i := range res {
			byID[res[i].ID] = i
			ids[i] = res[i].ID
		}
		for start := 0; start < len(ids); start += cardBatchSize {
			chunk := ids[start:min(start+cardBatchSize, len(ids))]
			largs := make([]any, 0, len(chunk)+1)
			largs = append(largs, in.BoardID)
			for _, id := range chunk {
				largs = append(largs, id)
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
				if idx, ok := byID[cid]; ok {
					res[idx].Colors = append(res[idx].Colors, col)
				}
			}
			if err := lrows.Err(); err != nil {
				lrows.Close()
				return nil, err
			}
			lrows.Close()
		}
		return res, nil
	}
	// Closed cards plot on their closed date; open cards plot on their due date, or start date when no due date is set.
	// Archived cards are included when show is "archived" or "all", while trashed cards are always excluded.
	out.Cards, err = load(`SELECT c.id,c.name,c.start_date,c.due_date,c.closed_at,`+calExpr+` AS cal_date,c.is_due_completed,c.is_closed,(l.type='archive'),p.list_id FROM card_placements p JOIN cards c ON c.id=p.card_id JOIN lists l ON l.id=p.list_id
		WHERE p.board_id=? AND `+calExpr+`>=? AND `+calExpr+`<? AND c.is_draft=0 AND c.is_template=0 AND `+calListTypePred(show)+` ORDER BY cal_date, c.id`,
		in.BoardID, from.Format("2006-01-02"), to.AddDate(0, 0, 1).Format("2006-01-02"))
	if err != nil {
		return CalendarOut{}, err
	}
	out.Unscheduled, err = load(`SELECT c.id,c.name,c.start_date,c.due_date,c.closed_at,NULL,c.is_due_completed,c.is_closed,(l.type='archive'),p.list_id FROM card_placements p JOIN cards c ON c.id=p.card_id JOIN lists l ON l.id=p.list_id
		WHERE p.board_id=? AND `+calUnschedPred(show)+` AND c.is_draft=0 AND c.is_template=0 ORDER BY (l.type='archive') ASC, c.updated_at DESC, c.id DESC LIMIT 50`, in.BoardID)
	if err != nil {
		return CalendarOut{}, err
	}
	return out, nil
}
