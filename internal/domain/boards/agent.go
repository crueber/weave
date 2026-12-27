package boards

import (
	"strings"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/events"
	"github.com/crueber/weave/internal/ops"
)

// Context-efficient reads and listener presence for agents.

type TreeIn struct {
	ID            string `path:"id" desc:"board id"`
	IncludeClosed bool   `query:"includeClosed" desc:"also return closed lists and closed cards (default false)"`
	ListIDs       string `query:"listIds" desc:"comma separated list ids to restrict the tree to"`
}

type TreeList struct {
	List
	Cards []events.CardSnap `json:"cards"`
}

type TreeOut struct {
	Board Board      `json:"board"`
	Lists []TreeList `json:"lists"`
}

type ListenersListIn struct {
	ID string `path:"id" desc:"list id"`
}

type ListenersBoardIn struct {
	ID string `path:"id" desc:"board id"`
}

// ListenerOut is one party currently streaming events for a list.
type ListenerOut struct {
	UserID  string   `json:"userId"`
	Name    string   `json:"name"`
	IsAgent bool     `json:"isAgent"`
	Label   string   `json:"label"`
	Since   string   `json:"since"`
	ListIDs []string `json:"listIds,omitempty" desc:"board.listeners only: the board's lists it listens to"`
}

// Initial is the avatar letter (templates).
func (l ListenerOut) Initial() string { return initialOf(l.Name) }

func init() {
	ops.Register(ops.Op{Name: "board.tree", Summary: "Board, lists and compact cards (id, name, description, labels, members, claim) in one call",
		Method: "GET", Path: "/boards/{id}/tree", UI: "exempt:the board page renders the same data as HTML; this is the compact machine read"}, boardTree)
	ops.Register(ops.Op{Name: "list.listeners", Summary: "Who is listening to this list right now (open /events streams with lists=)",
		Method: "GET", Path: "/lists/{id}/listeners", UI: "exempt:rendered server-side as the robot indicator in the board list headers (updates live via SSE listener.joined/left)"}, func(e *ops.Env, in ListenersListIn) ([]ListenerOut, error) {
		l, err := requireList(e, in.ID, authz.View)
		if err != nil {
			return nil, err
		}
		out := []ListenerOut{}
		for _, x := range e.Hub.Listeners.ForList(l.ID) {
			out = append(out, ListenerOut{UserID: x.UserID, Name: x.Name, IsAgent: x.IsAgent, Label: x.Label, Since: x.Since})
		}
		redactPublicListeners(e, l.BoardID, out)
		return out, nil
	})
	ops.Register(ops.Op{Name: "board.listeners", Summary: "Who is listening to any list of this board right now",
		Method: "GET", Path: "/boards/{id}/listeners", UI: "exempt:rendered server-side as the robot indicator in the board list headers (updates live via SSE listener.joined/left)"}, func(e *ops.Env, in ListenersBoardIn) ([]ListenerOut, error) {
		if err := authz.RequireBoard(e, in.ID, authz.View); err != nil {
			return nil, err
		}
		out := []ListenerOut{}
		for _, x := range e.Hub.Listeners.ForBoard(in.ID) {
			var ids []string
			for i, l := range x.Lists {
				if x.Boards[i] == in.ID {
					ids = append(ids, l)
				}
			}
			out = append(out, ListenerOut{UserID: x.UserID, Name: x.Name, IsAgent: x.IsAgent, Label: x.Label, Since: x.Since, ListIDs: ids})
		}
		redactPublicListeners(e, in.ID, out)
		return out, nil
	})
}

type publicUserPriv struct {
	name    string
	isAgent bool
	mode    string
	alias   string
}

func loadPublicUserPriv(e *ops.Env, ids []string) map[string]publicUserPriv {
	out := map[string]publicUserPriv{}
	if len(ids) == 0 {
		return out
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT id, COALESCE(name,''), COALESCE(is_agent,0), COALESCE(public_name_mode,'default'), COALESCE(public_display_name,'') FROM users WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var p publicUserPriv
		if rows.Scan(&id, &p.name, &p.isAgent, &p.mode, &p.alias) == nil {
			out[id] = p
		}
	}
	return out
}

func redactPublicListeners(e *ops.Env, boardID string, out []ListenerOut) {
	if len(out) == 0 || authz.IsBoardMember(e, boardID) {
		return
	}
	seen := map[string]bool{}
	var ids []string
	for _, l := range out {
		if !l.IsAgent && l.UserID != "" && !seen[l.UserID] {
			seen[l.UserID] = true
			ids = append(ids, l.UserID)
		}
	}
	priv := loadPublicUserPriv(e, ids)
	for i := range out {
		if out[i].IsAgent || out[i].UserID == "" {
			continue
		}
		p, ok := priv[out[i].UserID]
		if !ok || p.isAgent {
			continue
		}
		name := p.name
		if name == "" {
			name = out[i].Name
		}
		shown, anon := auth.PublicIdentity(name, p.mode, p.alias)
		out[i].Name = shown
		if anon {
			out[i].UserID = ""
			out[i].Label = shown
		} else if p.mode == "alias" {
			out[i].Label = shown
		}
	}
}

func redactPublicTreeCards(e *ops.Env, boardID string, lists []TreeList) {
	if len(lists) == 0 || authz.IsBoardMember(e, boardID) {
		return
	}
	seen := map[string]bool{}
	var ids []string
	addID := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, tl := range lists {
		for _, c := range tl.Cards {
			for _, m := range c.Members {
				if !m.IsAgent {
					addID(m.ID)
				}
			}
			if c.ClaimedBy != nil {
				addID(*c.ClaimedBy)
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	priv := loadPublicUserPriv(e, ids)
	for li := range lists {
		for ci := range lists[li].Cards {
			c := &lists[li].Cards[ci]
			for mi := range c.Members {
				m := &c.Members[mi]
				if m.IsAgent || m.ID == "" {
					continue
				}
				p, ok := priv[m.ID]
				if !ok || p.isAgent {
					continue
				}
				name := p.name
				if name == "" {
					name = m.Name
				}
				shown, anon := auth.PublicIdentity(name, p.mode, p.alias)
				m.Name = shown
				if anon {
					m.ID = ""
				}
			}
			if c.ClaimedBy != nil && *c.ClaimedBy != "" {
				if p, ok := priv[*c.ClaimedBy]; ok && !p.isAgent {
					name := p.name
					if name == "" && c.ClaimedByName != nil {
						name = *c.ClaimedByName
					}
					shown, anon := auth.PublicIdentity(name, p.mode, p.alias)
					if anon {
						c.ClaimedBy = nil
					}
					s := shown
					c.ClaimedByName = &s
				}
			}
		}
	}
}

func boardTree(e *ops.Env, in TreeIn) (TreeOut, error) {
	lvl := authz.BoardLevel(e, in.ID)
	if lvl < authz.View {
		return TreeOut{}, ops.NotFound("board")
	}
	b, err := GetBoard(e.Ctx, e.DB, in.ID)
	if err != nil {
		return TreeOut{}, err
	}
	if lvl < authz.Manage {
		b.PublicToken = ""
		b.PublicInboxToken = ""
	}
	all, err := listsOf(e, in.ID, true)
	if err != nil {
		return TreeOut{}, err
	}
	only := map[string]bool{}
	for _, id := range strings.Split(in.ListIDs, ",") {
		if id = strings.TrimSpace(id); id != "" {
			only[id] = true
		}
	}
	out := TreeOut{Board: b, Lists: []TreeList{}}
	idx := map[string]int{}
	for _, l := range all {
		if (l.Type == "closed" && !in.IncludeClosed) || (len(only) > 0 && !only[l.ID]) {
			continue
		}
		idx[l.ID] = len(out.Lists)
		out.Lists = append(out.Lists, TreeList{List: l, Cards: []events.CardSnap{}})
	}
	if len(out.Lists) == 0 || events.SnapshotsOn == nil {
		return out, nil
	}
	// the cards placed on this board in the selected columns, each once, in this board's column order (closed is per card)
	q := `SELECT c.id FROM card_placements p JOIN cards c ON c.id=p.card_id WHERE p.board_id=? AND c.is_draft=0 AND c.is_template=0` +
		` AND p.list_id IN (?` + strings.Repeat(",?", len(out.Lists)-1) + `)`
	args := make([]any, 0, 1+len(out.Lists))
	args = append(args, in.ID)
	for _, tl := range out.Lists {
		args = append(args, tl.ID)
	}
	if !in.IncludeClosed {
		q += ` AND c.is_closed=0`
	}
	q += ` ORDER BY p.list_id, p.position, c.created_at, c.id`
	ids := strs(e, q, args...)
	var also map[string]int
	if len(ids) > 0 {
		var filterIDs []string
		if in.ListIDs != "" {
			filterIDs = ids
		}
		also = authz.AlsoOn(e, in.ID, filterIDs)
	}
	for _, c := range events.SnapshotsOn(e, in.ID, ids) {
		if i, ok := idx[c.ListID]; ok {
			c.AlsoOnBoards = also[c.ID]
			out.Lists[i].Cards = append(out.Lists[i].Cards, c)
		}
	}
	redactPublicTreeCards(e, in.ID, out.Lists)
	return out, nil
}
