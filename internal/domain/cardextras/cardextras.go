package cardextras

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

// querier is satisfied by *sql.Tx and *db.DB.
type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// DeletedOut is returned by delete ops; CardID lets the UI refresh the right fragment.
type DeletedOut struct {
	ID     string `json:"id"`
	CardID string `json:"cardId"`
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func strp(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	return &ns.String
}

// dataDir resolves the data directory: Svc["dataDir"], else the process config, else ./data.
func dataDir(e *ops.Env) string {
	if s, ok := e.Svc["dataDir"].(string); ok && s != "" {
		return s
	}
	if c, ok := e.Svc["config"].(config.Config); ok && c.DataDir != "" {
		return c.DataDir
	}
	return "./data"
}

func uid(e *ops.Env) string {
	if e.User == nil {
		return ""
	}
	return e.User.UserID
}

// emit records an activity row (through the notify hook when installed, else directly)
// and publishes the realtime event.
func emit(e *ops.Env, typ, boardID, cardID, name string, data map[string]any) {
	emitScoped(e, typ, boardID, cardID, name, data, nil)
}

// emitScoped is emit with an explicit board scope (ops.Event.Boards). A card event otherwise reaches every board the
// card is on; a value of a board-wide custom-field group is that board's vocabulary and must stay there.
func emitScoped(e *ops.Env, typ, boardID, cardID, name string, data map[string]any, boards []string) {
	if data == nil {
		data = map[string]any{}
	}
	if cardID != "" {
		data["cardId"] = cardID
		tagHiddenCard(e, cardID, data)
	}
	ev := ops.Event{Type: typ, BoardID: boardID, CardID: cardID, Name: name, Data: data, Boards: boards}
	if ops.EmitHook != nil {
		ops.Emit(e, ev)
		return
	}
	_, _ = RecordAction(e, ev)
	if e.Hub != nil && boardID != "" {
		e.Hub.Publish(realtime.Event{Name: name, Room: "board:" + boardID, Data: data})
	}
}

// tagHiddenCard marks an event about a board inbox draft or a card template. Readers that may not see the card drop
// these events; the tag has to be stored with the event because the read side cannot tell after a hard delete (the
// card row the old filters consulted is gone). One indexed row read; a missing card just leaves the event untagged.
func tagHiddenCard(e *ops.Env, cardID string, data map[string]any) {
	if e.DB == nil || cardID == "" {
		return
	}
	var draft, template bool
	if err := e.DB.QueryRowContext(e.Ctx, `SELECT is_draft,is_template FROM cards WHERE id=?`, cardID).Scan(&draft, &template); err != nil {
		return
	}
	if draft {
		data["draft"] = true
	}
	if template {
		data["isTemplate"] = true
	}
}

// RecordAction writes one activity (actions) row for ev and returns its id. It is
// called by the notify domain's ops.EmitHook for every domain event.
func RecordAction(e *ops.Env, ev ops.Event) (string, error) {
	if ev.BoardID == "" {
		return "", nil
	}
	data := "{}"
	if ev.Data != nil {
		if b, err := json.Marshal(ev.Data); err == nil {
			data = string(b)
		}
	}
	id := db.NewID()
	_, err := e.DB.ExecContext(e.Ctx, `INSERT INTO actions(id,board_id,card_id,user_id,type,data,created_at) VALUES(?,?,?,?,?,?,?)`,
		id, ev.BoardID, nz(ev.CardID), nz(uid(e)), ev.Type, data, db.Now())
	return id, err
}

func inPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return "?" + strings.Repeat(",?", n-1)
}

// place computes the REAL position for an item dropped between afterID and beforeID
// within a scope (table + where clause). ok=false means "no repositioning requested".
func place(ctx context.Context, q querier, table, scope string, scopeArgs []any, selfID, afterID, beforeID string, explicit *float64) (pos float64, ok bool, err error) {
	if explicit != nil {
		if math.IsNaN(*explicit) || math.IsInf(*explicit, 0) {
			return 0, false, ops.Invalid("invalid position")
		}
		return *explicit, true, nil
	}
	if selfID != "" {
		if afterID == selfID {
			afterID = ""
		}
		if beforeID == selfID {
			beforeID = ""
		}
	}
	if afterID == "" && beforeID == "" {
		return 0, false, nil
	}
	get := func(id string) (float64, error) {
		var p float64
		args := append([]any{id}, scopeArgs...)
		if err := q.QueryRowContext(ctx, "SELECT position FROM "+table+" WHERE id=? AND "+scope, args...).Scan(&p); err != nil {
			return 0, ops.Invalid("neighbour " + id + " not found in this container")
		}
		return p, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		var p, n float64
		if afterID != "" {
			if p, err = get(afterID); err != nil {
				return
			}
		}
		if beforeID != "" {
			if n, err = get(beforeID); err != nil {
				return
			}
		}
		switch {
		case afterID != "" && beforeID != "":
			if d := n - p; d < 1 && d > -1 {
				if err = rebalance(ctx, q, table, scope, scopeArgs); err != nil {
					return
				}
				continue
			}
			return (p + n) / 2, true, nil
		case afterID != "":
			var o sql.NullFloat64
			args := append([]any{p, selfID}, scopeArgs...)
			_ = q.QueryRowContext(ctx, "SELECT MIN(position) FROM "+table+" WHERE position>? AND id<>? AND "+scope, args...).Scan(&o)
			if !o.Valid {
				return p + db.PositionGap, true, nil
			}
			if o.Float64-p >= 1 {
				return (p + o.Float64) / 2, true, nil
			}
			if err = rebalance(ctx, q, table, scope, scopeArgs); err != nil {
				return
			}
		default:
			var o sql.NullFloat64
			args := append([]any{n, selfID}, scopeArgs...)
			_ = q.QueryRowContext(ctx, "SELECT MAX(position) FROM "+table+" WHERE position<? AND id<>? AND "+scope, args...).Scan(&o)
			if !o.Valid {
				if n >= 2 {
					return n / 2, true, nil
				}
				if err = rebalance(ctx, q, table, scope, scopeArgs); err != nil {
					return
				}
				continue
			}
			if n-o.Float64 >= 1 {
				return (o.Float64 + n) / 2, true, nil
			}
			if err = rebalance(ctx, q, table, scope, scopeArgs); err != nil {
				return
			}
		}
	}
	return 0, false, fmt.Errorf("reposition failed")
}

func rebalance(ctx context.Context, q querier, table, scope string, scopeArgs []any) error {
	rows, err := q.QueryContext(ctx, "SELECT id FROM "+table+" WHERE "+scope+" ORDER BY position, id", scopeArgs...)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for i, id := range ids {
		if _, err := q.ExecContext(ctx, "UPDATE "+table+" SET position=? WHERE id=?", float64(i+1)*db.PositionGap, id); err != nil {
			return err
		}
	}
	return nil
}

func endPosition(ctx context.Context, q querier, table, scope string, args ...any) float64 {
	var m sql.NullFloat64
	_ = q.QueryRowContext(ctx, "SELECT MAX(position) FROM "+table+" WHERE "+scope, args...).Scan(&m)
	return m.Float64 + db.PositionGap
}

func query[T any](ctx context.Context, q querier, scan func(*sql.Rows) (T, error), sqlStr string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanString(r *sql.Rows) (string, error) { var s string; return s, r.Scan(&s) }

func humanize(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
