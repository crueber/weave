package cardextras

import (
	"database/sql"
	"sort"
	"strings"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

// Card links: two stored types between two cards. "relates" is symmetric (stored once, src < dst); "depends_on" reads
// "src depends on dst" and, from dst, "is depended on by" (the same relation as "blocks"). Links are informational:
// card.next and claims ignore them. A card the caller cannot see is omitted from every answer and never counted.

const (
	linkRelates   = "relates"
	linkDependsOn = "depends_on"
)

var linkTypes = map[string]bool{linkRelates: true, linkDependsOn: true}

// LinkCard is the other end of a link as the caller may see it: shown on the caller's context placement.
type LinkCard struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	BoardID   string `json:"boardId"`
	BoardName string `json:"boardName"`
	ListName  string `json:"listName"`
	IsClosed  bool   `json:"isClosed"`
	State     string `json:"state" desc:"open | closed | archived | trashed"`
}

// Resolved reports whether the card no longer counts as open work (closed, archived or in the trash).
func (c LinkCard) Resolved() bool { return c.State != "open" }

type LinkItem struct {
	ID        string   `json:"id"`
	Type      string   `json:"type" desc:"relates | depends_on"`
	Direction string   `json:"direction" desc:"both (relates) | out (this card depends on the other) | in (the other depends on this card)"`
	Label     string   `json:"label" desc:"relates to | depends on | is depended on by"`
	Card      LinkCard `json:"card"`
	CreatedAt string   `json:"createdAt"`
}

type LinksOut struct {
	CanEdit bool       `json:"canEdit"`
	Blocked bool       `json:"blocked" desc:"true while a card this card depends on is still open"`
	Items   []LinkItem `json:"items"`
}

type LinksIn struct {
	CardID  string `path:"cardId" desc:"Card id"`
	BoardID string `query:"boardId" desc:"Context board when the card is on several boards (default as card.get)"`
}
type LinkCreateIn struct {
	CardID   string `path:"cardId" desc:"Source card id (the card that depends on / relates to the target)"`
	TargetID string `json:"targetId" required:"true" desc:"The other card (you need at least View on it)"`
	Type     string `json:"type" desc:"relates (default) | depends_on (this card depends on the target)"`
}
type LinkDeleteIn struct {
	ID string `path:"id" desc:"Link id"`
}
type LinkSearchIn struct {
	CardID  string `path:"cardId" desc:"Card the link would start from"`
	Q       string `query:"q" desc:"Case-insensitive part of the card title; empty lists cards of the current board"`
	BoardID string `query:"boardId" desc:"Context board (cards on it rank first)"`
	Limit   int    `query:"limit" desc:"Max results (default 10, max 25)"`
}
type LinkSearchOut struct {
	Items []LinkCard `json:"items"`
}

func linkLabel(typ, dir string) string {
	switch {
	case typ == linkRelates:
		return "relates to"
	case dir == "out":
		return "depends on"
	}
	return "is depended on by"
}

// linkCards describes the cards the caller can see (hint = preferred context board), keyed by card id: name, board,
// column and state on the caller's context placement. Cards the caller cannot see, drafts and templates are absent.
func linkCards(e *ops.Env, ids []string, hint string) map[string]LinkCard {
	out := map[string]LinkCard{}
	if len(ids) == 0 {
		return out
	}
	access := authz.CardAccesses(e, ids, hint)
	for i := 0; i < len(ids); i += 400 {
		part := ids[i:min(i+400, len(ids))]
		ph := "?" + strings.Repeat(",?", len(part)-1)
		args := make([]any, len(part))
		for j, id := range part {
			args[j] = id
		}
		rows, err := e.DB.QueryContext(e.Ctx, `SELECT c.id,c.name,c.is_closed,c.is_draft,c.is_template,p.board_id,b.name,COALESCE(l.name,''),l.type
			FROM cards c JOIN card_placements p ON p.card_id=c.id JOIN boards b ON b.id=p.board_id JOIN lists l ON l.id=p.list_id
			WHERE c.id IN (`+ph+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var c LinkCard
			var closed, draft, tmpl bool
			var ltype string
			if rows.Scan(&c.ID, &c.Name, &closed, &draft, &tmpl, &c.BoardID, &c.BoardName, &c.ListName, &ltype) != nil {
				continue
			}
			if a, ok := access[c.ID]; !ok || a.BoardID != c.BoardID || draft || tmpl {
				continue // only the caller's own context placement is ever read out
			}
			c.IsClosed = closed
			switch {
			case ltype == "trash":
				c.State = "trashed"
			case ltype == "archive":
				c.State = "archived"
			case closed:
				c.State = "closed"
			default:
				c.State = "open"
			}
			out[c.ID] = c
		}
		rows.Close()
	}
	return out
}

type linkRow struct {
	id, src, dst, typ, at string
}

func loadLinks(e *ops.Env, cardID string) ([]linkRow, error) {
	return query(e.Ctx, e.DB, func(r *sql.Rows) (linkRow, error) {
		var l linkRow
		return l, r.Scan(&l.id, &l.src, &l.dst, &l.typ, &l.at)
	}, `SELECT id,src_card_id,dst_card_id,type,created_at FROM card_links WHERE src_card_id=?1 OR dst_card_id=?1 ORDER BY created_at,id`, cardID)
}

func linkItems(e *ops.Env, cardID, hint string) ([]LinkItem, bool, error) {
	rows, err := loadLinks(e, cardID)
	if err != nil {
		return nil, false, err
	}
	other := func(l linkRow) string {
		if l.src == cardID {
			return l.dst
		}
		return l.src
	}
	ids := make([]string, 0, len(rows))
	for _, l := range rows {
		ids = append(ids, other(l))
	}
	cards := linkCards(e, ids, hint)
	items := []LinkItem{}
	blocked := false
	for _, l := range rows {
		c, ok := cards[other(l)]
		if !ok {
			continue // hidden (or draft/template): omitted, never counted
		}
		it := LinkItem{ID: l.id, Type: l.typ, Card: c, CreatedAt: l.at, Direction: "both"}
		if l.typ == linkDependsOn {
			it.Direction = "in"
			if l.src == cardID {
				it.Direction = "out"
				if !c.Resolved() {
					blocked = true
				}
			}
		}
		it.Label = linkLabel(l.typ, it.Direction)
		items = append(items, it)
	}
	order := map[string]int{"depends on": 0, "is depended on by": 1, "relates to": 2}
	sort.SliceStable(items, func(i, j int) bool { return order[items[i].Label] < order[items[j].Label] })
	return items, blocked, nil
}

// BlockedBy reports, for the given cards, whether each depends on a card that is still open and that the caller can
// see (the data of a "Blocked" badge). Cards that are not blocked are absent.
func BlockedBy(e *ops.Env, cardIDs []string) map[string]bool {
	out := map[string]bool{}
	if len(cardIDs) == 0 {
		return out
	}
	type pair struct{ src, dst string }
	var pairs []pair
	var dsts []string
	seen := map[string]bool{}
	for i := 0; i < len(cardIDs); i += 400 {
		part := cardIDs[i:min(i+400, len(cardIDs))]
		ph := "?" + strings.Repeat(",?", len(part)-1)
		args := make([]any, len(part))
		for j, id := range part {
			args[j] = id
		}
		rows, err := e.DB.QueryContext(e.Ctx, `SELECT src_card_id,dst_card_id FROM card_links WHERE type='depends_on' AND src_card_id IN (`+ph+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var p pair
			if rows.Scan(&p.src, &p.dst) == nil {
				pairs = append(pairs, p)
				if !seen[p.dst] {
					seen[p.dst] = true
					dsts = append(dsts, p.dst)
				}
			}
		}
		rows.Close()
	}
	cards := linkCards(e, dsts, "")
	for _, p := range pairs {
		if c, ok := cards[p.dst]; ok && !c.Resolved() {
			out[p.src] = true
		}
	}
	return out
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// linkEvent records the quiet card.updated (changed: links) on one end. The data names no other card.
func linkEvent(e *ops.Env, cardID, hint, typ string) {
	board := hint
	if a, err := authz.CardAccessFor(e, cardID, hint); err == nil {
		board = a.BoardID
	} else {
		_ = e.DB.QueryRowContext(e.Ctx, `SELECT board_id FROM cards WHERE id=?`, cardID).Scan(&board)
	}
	if board == "" {
		return
	}
	emit(e, "cardUpdate", board, cardID, "card.updated", map[string]any{"changed": []string{"links"}, "quiet": true, "linkType": typ})
}

func init() {
	ops.Register(ops.Op{Name: "cardlink.list", Summary: "List the cards linked to a card (relates to, depends on, is depended on by)", Method: "GET", Path: "/cards/{cardId}/links",
		UI: "GET /ui/cards/{id}/links"}, func(e *ops.Env, in LinksIn) (LinksOut, error) {
		a, err := authz.CardAccessFor(e, in.CardID, in.BoardID)
		if err != nil {
			return LinksOut{}, err
		}
		if hiddenToViewer(e, in.CardID, a.BoardID) {
			return LinksOut{}, ops.NotFound("card")
		}
		items, blocked, err := linkItems(e, in.CardID, a.BoardID)
		if err != nil {
			return LinksOut{}, err
		}
		return LinksOut{CanEdit: a.Level >= authz.Edit, Blocked: blocked, Items: items}, nil
	})

	ops.Register(ops.Op{Name: "cardlink.create", Summary: "Link a card to another card (relates, or depends_on)", Method: "POST", Path: "/cards/{cardId}/links",
		UI: "POST /ui/cards/{cardId}/links"}, func(e *ops.Env, in LinkCreateIn) (LinkItem, error) {
		typ := strings.TrimSpace(in.Type)
		if typ == "" {
			typ = linkRelates
		}
		if !linkTypes[typ] {
			return LinkItem{}, ops.Invalid("type must be relates or depends_on")
		}
		board, err := authz.RequireCard(e, in.CardID, authz.Edit)
		if err != nil {
			return LinkItem{}, err
		}
		if in.TargetID == in.CardID {
			return LinkItem{}, ops.Invalid("a card cannot link to itself")
		}
		ta, err := authz.CardAccessFor(e, in.TargetID, board)
		if err != nil || ta.Level < authz.View {
			return LinkItem{}, ops.NotFound("card")
		}
		target, ok := linkCards(e, []string{in.TargetID}, board)[in.TargetID]
		if !ok {
			return LinkItem{}, ops.NotFound("card")
		}
		src, dst := in.CardID, in.TargetID
		if typ == linkRelates && src > dst {
			src, dst = dst, src
		}
		id, now := db.NewID(), db.Now()
		uid := ""
		if e.User != nil {
			uid = e.User.UserID
		}
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			var n int
			if typ == linkDependsOn {
				_ = tx.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM card_links WHERE type='depends_on' AND src_card_id=? AND dst_card_id=?`, dst, src).Scan(&n)
				if n > 0 {
					return ops.Conflict("the other card already depends on this one")
				}
			}
			_ = tx.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM card_links WHERE src_card_id=? AND dst_card_id=? AND type=?`, src, dst, typ).Scan(&n)
			if n > 0 {
				return ops.Conflict("these cards are already linked")
			}
			_, err := tx.ExecContext(e.Ctx, `INSERT INTO card_links(id,src_card_id,dst_card_id,type,created_by,created_at) VALUES(?,?,?,?,?,?)`,
				id, src, dst, typ, nz(uid), now)
			return err
		})
		if err != nil {
			return LinkItem{}, err
		}
		linkEvent(e, in.CardID, board, typ)
		linkEvent(e, in.TargetID, ta.BoardID, typ)
		it := LinkItem{ID: id, Type: typ, Card: target, CreatedAt: now, Direction: "both"}
		if typ == linkDependsOn {
			it.Direction = "out"
		}
		it.Label = linkLabel(typ, it.Direction)
		return it, nil
	})

	ops.Register(ops.Op{Name: "cardlink.delete", Summary: "Remove a link between two cards", Method: "DELETE", Path: "/card-links/{id}",
		UI: "POST /ui/card-links/{id}/delete"}, func(e *ops.Env, in LinkDeleteIn) (DeletedOut, error) {
		var src, dst, typ string
		if e.DB.QueryRowContext(e.Ctx, `SELECT src_card_id,dst_card_id,type FROM card_links WHERE id=?`, in.ID).Scan(&src, &dst, &typ) != nil {
			return DeletedOut{}, ops.NotFound("link")
		}
		sa, serr := authz.CardAccessFor(e, src, "")
		da, derr := authz.CardAccessFor(e, dst, "")
		seeSrc, seeDst := serr == nil, derr == nil
		switch {
		case !seeSrc && !seeDst:
			return DeletedOut{}, ops.NotFound("link")
		case !((seeSrc && sa.Level >= authz.Edit) || (seeDst && da.Level >= authz.Edit)):
			return DeletedOut{}, ops.Forbidden()
		}
		if _, err := e.DB.ExecContext(e.Ctx, `DELETE FROM card_links WHERE id=?`, in.ID); err != nil {
			return DeletedOut{}, err
		}
		linkEvent(e, src, sa.BoardID, typ)
		linkEvent(e, dst, da.BoardID, typ)
		card := src
		if !seeSrc {
			card = dst
		}
		return DeletedOut{ID: in.ID, CardID: card}, nil
	})

	ops.Register(ops.Op{Name: "cardlink.search", Summary: "Find cards to link to (title search across the boards you can see, current board first)", Method: "GET", Path: "/cards/{cardId}/link-candidates",
		UI: "GET /ui/cards/{id}/link-candidates"}, func(e *ops.Env, in LinkSearchIn) (LinkSearchOut, error) {
		board, err := authz.RequireCard(e, in.CardID, authz.Edit)
		if err != nil {
			return LinkSearchOut{}, err
		}
		if in.BoardID != "" {
			if a, err := authz.CardAccessFor(e, in.CardID, in.BoardID); err == nil {
				board = a.BoardID
			}
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 10
		}
		limit = min(limit, 25)
		q := strings.TrimSpace(in.Q)
		if len(q) > 200 {
			q = q[:200]
		}
		out := LinkSearchOut{Items: []LinkCard{}}
		const base = `SELECT c.id FROM cards c WHERE c.is_draft=0 AND c.is_template=0 AND c.id<>?1
			AND NOT EXISTS(SELECT 1 FROM card_links k WHERE (k.src_card_id=?1 AND k.dst_card_id=c.id) OR (k.dst_card_id=?1 AND k.src_card_id=c.id))
			AND (?3='' OR c.name LIKE '%'||?3||'%' ESCAPE '\')`
		pfx := escapeLike(q) + "%"
		seen := map[string]bool{}
		run := func(sqlStr string, args ...any) {
			ids, err := query(e.Ctx, e.DB, scanString, sqlStr, args...)
			if err != nil || len(ids) == 0 {
				return
			}
			fresh := ids[:0]
			for _, id := range ids {
				if !seen[id] {
					fresh = append(fresh, id)
				}
			}
			cards := linkCards(e, fresh, board)
			for _, id := range fresh {
				if c, ok := cards[id]; ok && len(out.Items) < limit && !seen[id] {
					seen[id] = true
					out.Items = append(out.Items, c)
				}
			}
		}
		esc := escapeLike(q)
		// 1: cards on the current board; 2: every other board the caller can see (filtered through authz)
		run(base+` AND EXISTS(SELECT 1 FROM card_placements p WHERE p.card_id=c.id AND p.board_id=?2)
			ORDER BY c.name LIKE ?4 ESCAPE '\' DESC, c.name COLLATE NOCASE LIMIT 60`, in.CardID, board, esc, pfx)
		if q != "" && len(out.Items) < limit {
			run(base+` AND NOT EXISTS(SELECT 1 FROM card_placements p WHERE p.card_id=c.id AND p.board_id=?2)
				ORDER BY c.name LIKE ?4 ESCAPE '\' DESC, c.name COLLATE NOCASE LIMIT 400`, in.CardID, board, esc, pfx)
		}
		return out, nil
	})
}
