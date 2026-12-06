package cards

import (
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

var weekdayNames = []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}

func init() {
	web.AddFuncs(template.FuncMap{
		"cards_md": func(s *string) template.HTML {
			if s == nil {
				return ""
			}
			return RenderMarkdown(*s)
		},
		"cards_md_s": func(s string) template.HTML { return RenderMarkdown(s) },
		"cards_f": func(f *float64) string {
			if f == nil {
				return ""
			}
			return strconv.FormatFloat(*f, 'f', -1, 64)
		},
		"cards_done": func(b *bool) bool { return b != nil && *b },
		"cards_overdue": func(s *string) bool {
			if s == nil || strings.TrimSpace(*s) == "" {
				return false
			}
			loc := auth.DefaultLocation()
			day := localDayOf(*s, loc)
			return day != "" && day < localToday(calNow(), loc)
		},
		"cards_when": func(s any) string {
			var v string
			switch x := s.(type) {
			case *string:
				if x != nil {
					v = *x
				}
			case string:
				v = x
			}
			if t, err := parseTime(v); err == nil {
				return t.Format("Jan 2, 2006 15:04")
			}
			return v
		},
		"cards_when_date": func(s any) string {
			var v string
			switch x := s.(type) {
			case *string:
				if x != nil {
					v = *x
				}
			case string:
				v = x
			}
			v = strings.TrimSpace(v)
			if len(v) == 10 {
				if t, err := time.Parse("2006-01-02", v); err == nil {
					return t.Format("Jan 2, 2006")
				}
			}
			if t, err := parseTime(v); err == nil {
				return t.Format("Jan 2, 2006 15:04")
			}
			return v
		},
		"cards_dt": func(s *string) string {
			if s == nil {
				return ""
			}
			if t, err := parseTime(*s); err == nil {
				return t.Format("2006-01-02T15:04")
			}
			return ""
		},
		"cards_date_ptr": func(s *string) string {
			if s == nil {
				return ""
			}
			v := strings.TrimSpace(*s)
			if len(v) == 10 {
				if _, err := time.Parse("2006-01-02", v); err == nil {
					return v
				}
			}
			if t, err := parseTime(v); err == nil {
				return t.Format("2006-01-02")
			}
			return ""
		},
		"cards_date": func(s string) string {
			if t, err := parseTime(s); err == nil {
				return t.Format("2006-01-02")
			}
			return ""
		},
		"cards_has": func(list []string, id string) bool {
			for _, x := range list {
				if x == id {
					return true
				}
			}
			return false
		},
		"cards_hasint": func(list []int, n int) bool {
			for _, x := range list {
				if x == n {
					return true
				}
			}
			return false
		},
		"cards_rec":        func(s *string) *Recurrence { return parseRecurrence(s) },
		"cards_freqs":      func() []string { return []string{"daily", "weekly", "monthly", "yearly"} },
		"cards_weekdays":   func() []string { return weekdayNames },
		"cards_valid_icon": boards.ValidLabelIcon,
		"cards_valid_pat":  boards.ValidLabelPattern,
		"cards_label_class": func(c string) string {
			cls, _ := boards.LabelClassAndStyle(c)
			return cls
		},
		"cards_label_style": func(c string) template.HTMLAttr {
			_, st := boards.LabelClassAndStyle(c)
			return st
		},
		"cards_label_pat": boards.LabelPatternAttr,
		"cards_pill_pat": func(pat, color string, all []LabelOpt) string {
			if boards.ValidLabelPattern(pat) {
				return pat
			}
			if _, ok := boards.ResolveColor(color); !ok {
				return ""
			}
			for _, o := range all {
				if _, ok := boards.ResolveColor(o.Color); !ok && boards.ValidLabelPattern(o.Pattern) {
					return o.Pattern
				}
			}
			return ""
		},
		"cards_initials": func(n string) string {
			f := strings.Fields(n)
			switch len(f) {
			case 0:
				return "?"
			case 1:
				return strings.ToUpper(string([]rune(f[0])[:1]))
			}
			return strings.ToUpper(string([]rune(f[0])[:1]) + string([]rune(f[len(f)-1])[:1]))
		},
	})

	web.Route("GET /ui/cards/{id}", func(c *web.Ctx) error { return renderModal(c, c.R.PathValue("id"), "view", nil) })
	web.Route("GET /cards/{id}", func(c *web.Ctx) error {
		d, err := buildModal(c, c.R.PathValue("id"), "view", nil)
		if err != nil {
			return err
		}
		return c.Render("cards_modal.html", d)
	})
	web.Route("GET /ui/cards/{id}/editing", func(c *web.Ctx) error { return renderDesc(c, c.R.PathValue("id"), "view", nil) })

	// plain mutations: run the op, then re-render the modal (_part=none: just 204, for the board's card shortcuts)
	for _, m := range []struct{ pat, op string }{
		{"POST /ui/cards/{id}/archive", "card.archive"}, {"POST /ui/cards/{id}/restore", "card.restore"},
		{"POST /ui/cards/{id}/close", "card.close"}, {"POST /ui/cards/{id}/cover", "card.cover.set"},
		{"POST /ui/cards/{id}/due/complete", "card.due.complete"}, {"POST /ui/cards/{id}/location", "card.location.set"},
		{"POST /ui/cards/{id}/recurrence/run", "card.recurrence.run"},
		{"POST /ui/cards/{id}/members", "card.member.add"}, {"POST /ui/cards/{id}/members/{userId}/remove", "card.member.remove"},
		{"POST /ui/cards/{id}/labels", "card.label.add"}, {"POST /ui/cards/{id}/labels/{labelId}/remove", "card.label.remove"},
		{"POST /ui/cards/{id}/share", "card.share.create"}, {"POST /ui/cards/{id}/share/revoke", "card.share.revoke"},
		{"POST /ui/cards/{id}/template", "card.template.save"},
	} {
		op := m.op
		web.Route(m.pat, func(c *web.Ctx) error {
			if _, err := doOn(c, op); err != nil {
				return err
			}
			if c.R.Form.Get("_part") == "none" {
				c.W.WriteHeader(http.StatusNoContent)
				return nil
			}
			return renderModal(c, c.R.PathValue("id"), "view", nil)
		})
	}
	for _, m := range []struct{ pat, op, msg string }{
		{"POST /ui/cards/{id}/subscribe", "card.subscribe", "Watching this card"},
		{"POST /ui/cards/{id}/unsubscribe", "card.unsubscribe", "Card muted: no notifications about it"},
	} {
		op, msg := m.op, m.msg
		web.Route(m.pat, func(c *web.Ctx) error {
			if _, err := c.Do(op); err != nil {
				return err
			}
			c.Toast(msg)
			return renderModal(c, c.R.PathValue("id"), "view", nil)
		})
	}
	web.Route("POST /ui/cards/{id}/notifications/read", func(c *web.Ctx) error {
		if _, err := c.Do("card.notifications.read"); err != nil {
			return err
		}
		c.Toast("Notifications marked as read")
		c.W.WriteHeader(http.StatusNoContent)
		return nil
	})

	web.Route("POST /ui/cards/{id}/update", uiUpdate)
	web.Route("POST /ui/cards/{id}/start", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		id := c.R.PathValue("id")
		if _, err := c.Do("card.start.set"); err != nil {
			return err
		}
		if c.R.Form.Get("_part") == "none" {
			c.W.WriteHeader(http.StatusNoContent)
			return nil
		}
		return renderModal(c, id, "view", nil)
	})
	web.Route("POST /ui/cards/{id}/due", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		id := c.R.PathValue("id")
		// a bare date (calendar drop) keeps the existing time of day
		if d := c.R.Form.Get("dueDate"); len(d) == 10 {
			if card, err := cardGetCard(c.Env, id); err == nil && card.DueDate != nil && len(*card.DueDate) > 10 {
				c.R.Form.Set("dueDate", d+(*card.DueDate)[10:])
			}
		}
		if _, err := c.Do("card.due.set"); err != nil {
			return err
		}
		if c.R.Form.Get("_part") == "none" {
			c.W.WriteHeader(http.StatusNoContent)
			return nil
		}
		return renderModal(c, id, "view", nil)
	})
	web.Route("POST /ui/cards/{id}/recurrence", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		f := c.R.Form
		in := RecurrenceIn{ID: c.R.PathValue("id")}
		if f.Get("freq") != "" {
			r := Recurrence{Freq: f.Get("freq"), Trigger: f.Get("trigger"), Until: f.Get("until"), ListID: f.Get("listId")}
			r.Interval, _ = strconv.Atoi(f.Get("interval"))
			r.Count, _ = strconv.Atoi(f.Get("count"))
			if r.Freq == "weekly" {
				for _, w := range f["weekdays"] {
					if n, err := strconv.Atoi(w); err == nil {
						r.Weekdays = append(r.Weekdays, n)
					}
				}
			}
			b, _ := json.Marshal(r)
			in.Recurrence = string(b)
		}
		if _, err := ops.Call(c.Env, "card.recurrence.set", &in); err != nil {
			return err
		}
		return renderModal(c, in.ID, "view", nil)
	})
	web.Route("POST /ui/cards/{id}/move", func(c *web.Ctx) error {
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("invalid form data")
		}
		if c.R.Form.Get("listId") == "" && c.R.Form.Get("container") != "" { // weave.js sortable posts "container"
			c.R.Form.Set("listId", c.R.Form.Get("container"))
		}
		out, err := doOn(c, "card.move")
		if err != nil {
			return err
		}
		if c.R.Form.Get("_part") == "modal" {
			moved := out.(Card)
			return renderModalOn(c, c.R.PathValue("id"), moved.BoardID, "view", nil)
		}
		c.W.WriteHeader(http.StatusNoContent)
		return nil
	})
	web.Route("POST /ui/cards/{id}/delete", func(c *web.Ctx) error {
		id := c.R.PathValue("id")
		card, _ := cardGetOn(c, id) // the context board: the full page goes back to the board it showed the card on
		if _, err := c.Do("card.delete"); err != nil {
			return err
		}
		c.W.Header().Set("HX-Trigger", fmt.Sprintf(`{"cardsClosed":{"boardId":%q}}`, card.BoardID))
		c.W.WriteHeader(http.StatusNoContent)
		return nil
	})
	// operations that produce a different card: show it in the modal
	for _, m := range []struct{ pat, op string }{
		{"POST /ui/cards/{id}/duplicate", "card.duplicate"}, {"POST /ui/cards/{id}/from-template", "card.fromTemplate"},
		{"POST /ui/cards/{id}/publish", "card.draft.publish"}, {"POST /ui/lists/{listId}/cards", "card.create"},
	} {
		op := m.op
		web.Route(m.pat, func(c *web.Ctx) error {
			out, err := doOn(c, op)
			if err != nil {
				return err
			}
			card := out.(Card)
			if c.R.Form.Get("_part") == "none" {
				c.W.Header().Set("HX-Trigger", fmt.Sprintf(`{"cardCreated":{"id":%q,"listId":%q}}`, card.ID, card.ListID))
				c.W.WriteHeader(http.StatusNoContent)
				return nil
			}
			c.W.Header().Set("HX-Retarget", "#modal")
			c.W.Header().Set("HX-Reswap", "innerHTML")
			return renderModal(c, card.ID, "view", nil)
		})
	}

	// description editing + locks
	web.Route("POST /ui/cards/{id}/editing/touch", func(c *web.Ctx) error {
		in, err := c.Bind("card.edit.touch")
		if err != nil {
			return err
		}
		out, err := ops.Typed[EditTouchOut](c.Env, "card.edit.touch", in)
		if err != nil {
			return err
		}
		if out.Granted {
			return renderDesc(c, c.R.PathValue("id"), "edit", nil)
		}
		return renderDesc(c, c.R.PathValue("id"), "locked", out.Holder)
	})
	web.Route("POST /ui/cards/{id}/editing/release", func(c *web.Ctx) error {
		if _, err := c.Do("card.edit.release"); err != nil {
			return err
		}
		return renderDesc(c, c.R.PathValue("id"), "view", nil)
	})
	web.Route("POST /ui/cards/{id}/description/preview", func(c *web.Ctx) error {
		if _, err := authz.RequireCard(c.Env, c.R.PathValue("id"), authz.View); err != nil {
			return err
		}
		c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.MaxDescBytes)
		if err := c.R.ParseForm(); err != nil {
			return ops.Invalid("description is too long")
		}
		c.W.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(c.W, RenderMarkdown(c.R.Form.Get("description")))
		return nil
	})

	// inbox: the panel and its routes live on the board page (boards/inbox.go); drafts load through boards.LoadDrafts
	// templates
	web.Route("GET /ui/projects/{projectId}/card-templates", func(c *web.Ctx) error {
		out, err := ops.Typed[TemplatesOut](c.Env, "card.template.list", TemplatesIn{c.R.PathValue("projectId")})
		if err != nil {
			return err
		}
		return c.RenderBlock("cards_templates.html", "cards_templates", map[string]any{"Items": out.Items, "ListID": c.R.URL.Query().Get("listId")})
	})

	// views
	web.Route("GET /boards/{id}/calendar", uiCalendar)
	web.Route("GET /boards/{id}/map", uiMap)
	web.RoutePublic("GET /share/{token}", func(c *web.Ctx) error {
		out, err := ops.Typed[SharedCard](c.Env, "card.share.view", ShareViewIn{c.R.PathValue("token")})
		if err != nil {
			if e, ok := err.(*ops.Error); ok && e.Status == 404 {
				http.NotFound(c.W, c.R)
				return nil
			}
			return err
		}
		return c.Render("cards_share.html", out)
	})
}

// contextOps are the card writes whose boardId input names the placement they act on (docs/DESIGN.md "Placements",
// "Which placement a write acts on"): the UI maps its context board onto it. Every other op is left alone: card.place's
// boardId is the TARGET board, and customfieldgroup.create's boardId makes a board-wide group (that is why the UI's
// field is called board, not boardId).
var contextOps = map[string]bool{"card.move": true, "card.label.add": true, "card.label.remove": true, "card.close": true, "card.duplicate": true}

// doOn is c.Do for the card sheet and the board page: for the contextOps it fills the op's boardId (when the request
// did not set one) with the request's context board (web.Ctx.BoardHint: the sheet's hx-vals, the board page's
// board), but only when that board is a placement of the card the caller can see, i.e. when it is the board the
// sheet shows (CardAccessFor resolves the hint to itself). A stale or foreign hint is dropped, so the op falls back to
// its own default (the placement on listId's board, the only visible placement...) instead of failing on it.
func doOn(c *web.Ctx, op string) (any, error) {
	in, err := c.Bind(op)
	if err != nil {
		return nil, err
	}
	if hint := c.BoardHint(); hint != "" && contextOps[op] {
		v := reflect.ValueOf(in)
		if v.Kind() == reflect.Pointer {
			v = v.Elem()
		}
		if f := v.FieldByName("BoardID"); f.IsValid() && f.Kind() == reflect.String && f.CanSet() && f.String() == "" {
			if a, err := authz.CardAccessFor(c.Env, c.R.PathValue("id"), hint); err == nil && a.BoardID == hint {
				f.SetString(hint)
			}
		}
	}
	return ops.Call(c.Env, op, in)
}

type ModalLabelGroup struct {
	ID           string
	Name         string
	SingleSelect bool
	Options      []LabelOpt
	Selected     []LabelOpt
}

type modalData struct {
	Card              Card
	Opts              Options
	Editors           []EditHolder
	DescMode          string // view | edit | locked
	Locker            *EditHolder
	Origin            string
	LabelGroups       []ModalLabelGroup
	UngroupedLabels   []LabelOpt
	UngroupedSelected []LabelOpt
	// Boards are the card's placements the caller can see (home first), for the breadcrumb switcher and the
	// Boards row; both show only when Multi (more than one visible placement).
	Boards []sheetBoard
	Multi  bool
	// Caps: the card's capabilities (authz.CardPlacing: CanPlace, CanRemoveFromBoard). ShowBoards: the Boards row
	// shows (several visible boards, or the caller may add the card to one). Others: the other boards the caller can
	// see (the "also on N other boards" wording of archive and delete). CanRemoveHere: "Remove from this board".
	Caps            authz.CardCaps
	ShowBoards      bool
	Others          int
	CanRemoveHere   bool
	CanMove         bool
	BoardLists      []ListOpt
	OtherBoardLists []ListOpt
	PrevList        *ListOpt
	NextList        *ListOpt
}

// sheetBoard is one visible placement as the card sheet shows it.
type sheetBoard struct {
	Placement
	IsCtx       bool // the board the sheet shows the card on (Card.BoardID)
	ShowProject bool // its project differs from the context board's project (cross-project placement)
	CanRemove   bool // "Remove from this board" (authz.CardCaps.CanRemoveFromBoard)
}

// cardGetOn is the in-process card.get on the request's context board (c.BoardHint: ?board= or the sheet's board
// field). The hint goes to card.get, which resolves it (a board the caller cannot see is ignored); the sheet then
// renders only the resolved Card.BoardID.
func cardGetOn(c *web.Ctx, id string) (Card, error) {
	return ops.Typed[Card](c.Env, "card.get", GetIn{ID: id, BoardID: c.BoardHint()})
}

func buildModal(c *web.Ctx, id, mode string, locker *EditHolder) (modalData, error) {
	return buildModalOn(c, id, c.BoardHint(), mode, locker)
}

func buildModalOn(c *web.Ctx, id, boardID, mode string, locker *EditHolder) (modalData, error) {
	d := modalData{DescMode: mode, Locker: locker}
	var err error
	if d.Card, err = ops.Typed[Card](c.Env, "card.get", GetIn{ID: id, BoardID: boardID}); err != nil {
		return d, err
	}
	if d.Opts, err = ops.Typed[Options](c.Env, "card.options", OptionsIn{ID: id, BoardID: d.Card.BoardID}); err != nil {
		return d, err
	}
	d.CanMove = d.Opts.CanEditHere && !d.Card.IsTemplate && !d.Card.IsDraft && len(d.Opts.Lists) > 0
	for _, l := range d.Opts.Lists {
		if l.BoardID == d.Card.BoardID {
			d.BoardLists = append(d.BoardLists, l)
		} else {
			d.OtherBoardLists = append(d.OtherBoardLists, l)
		}
	}
	if d.CanMove {
		for i := range d.BoardLists {
			if d.BoardLists[i].ID == d.Card.ListID {
				if i > 0 {
					l := d.BoardLists[i-1]
					d.PrevList = &l
				}
				if i+1 < len(d.BoardLists) {
					l := d.BoardLists[i+1]
					d.NextList = &l
				}
				break
			}
		}
	}
	// Partition board labels & selected card labels into first-class LabelGroups (Option 1) + ungrouped.
	optsByGroup := make(map[string][]LabelOpt, len(d.Opts.LabelGroups)+1)
	knownGroups := make(map[string]bool, len(d.Opts.LabelGroups))
	for _, g := range d.Opts.LabelGroups {
		knownGroups[g.ID] = true
	}
	for _, l := range d.Opts.Labels {
		gid := ""
		if knownGroups[l.GroupID] {
			gid = l.GroupID
		}
		optsByGroup[gid] = append(optsByGroup[gid], l)
	}
	selByGroup := make(map[string][]LabelOpt, len(d.Opts.LabelGroups)+1)
	for _, l := range d.Opts.CardLabels {
		gid := ""
		if knownGroups[l.GroupID] {
			gid = l.GroupID
		}
		selByGroup[gid] = append(selByGroup[gid], l)
	}
	for _, g := range d.Opts.LabelGroups {
		opts := optsByGroup[g.ID]
		sel := selByGroup[g.ID]
		if len(opts) == 0 && len(sel) == 0 {
			continue
		}
		d.LabelGroups = append(d.LabelGroups, ModalLabelGroup{
			ID:           g.ID,
			Name:         g.Name,
			SingleSelect: g.SingleSelect,
			Options:      opts,
			Selected:     sel,
		})
	}
	d.UngroupedLabels = optsByGroup[""]
	d.UngroupedSelected = selByGroup[""]
	d.Caps = authz.CardPlacing(c.Env, id)
	d.Boards, d.Multi = sheetBoards(d.Card, d.Caps), len(d.Card.Placements) > 1
	d.ShowBoards = !d.Card.IsDraft && !d.Card.IsTemplate && (d.Multi || d.Caps.CanPlace)
	d.Others = max(0, len(d.Card.Placements)-1)
	d.CanRemoveHere = d.Caps.CanRemoveFromBoard(d.Card.BoardID)
	if el, err := ops.Typed[EditListOut](c.Env, "card.edit.list", IDIn{id}); err == nil {
		d.Editors = el.Editors
	}
	if a, err := authz.CardAccessFor(c.Env, id, d.Card.BoardID); err == nil && !isCardMember(c.Env, a) {
		d.Opts.CardMembers = redactPublicUserOpts(c.Env, d.Opts.CardMembers)
		d.Opts.Members = redactPublicUserOpts(c.Env, d.Opts.Members)
		d.Editors = redactPublicEditors(c.Env, d.Editors)
		if d.Locker != nil {
			redacted := redactPublicEditors(c.Env, []EditHolder{*d.Locker})
			d.Locker = &redacted[0]
		}
	}
	// links are built from the configured public URL, never from the client-controlled Host header
	if cfg, _ := c.Env.Svc["config"].(config.Config); strings.TrimSpace(cfg.BaseURL) != "" {
		d.Origin = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	} else {
		scheme := "http"
		if c.R.TLS != nil {
			scheme = "https"
		}
		d.Origin = scheme + "://" + c.R.Host
	}
	return d, nil
}

// sheetBoards marks the context placement and the placements in another project than the context board's.
func sheetBoards(card Card, caps authz.CardCaps) []sheetBoard {
	proj := ""
	for _, p := range card.Placements {
		if p.BoardID == card.BoardID {
			proj = p.ProjectID
		}
	}
	out := make([]sheetBoard, 0, len(card.Placements))
	for _, p := range card.Placements {
		out = append(out, sheetBoard{Placement: p, IsCtx: p.BoardID == card.BoardID, ShowProject: p.ProjectID != proj, CanRemove: caps.CanRemoveFromBoard(p.BoardID)})
	}
	return out
}

func renderModal(c *web.Ctx, id, mode string, locker *EditHolder) error {
	return renderModalOn(c, id, c.BoardHint(), mode, locker)
}

func renderModalOn(c *web.Ctx, id, boardID, mode string, locker *EditHolder) error {
	d, err := buildModalOn(c, id, boardID, mode, locker)
	if err != nil {
		return err
	}
	return c.RenderBlock("cards_modal.html", "cards_modal_body", d)
}

func renderDesc(c *web.Ctx, id, mode string, locker *EditHolder) error {
	d, err := buildModal(c, id, mode, locker)
	if err != nil {
		return err
	}
	return c.RenderBlock("cards_modal.html", "cards_desc", d)
}

// uiUpdate handles the title and description forms of the modal.
func uiUpdate(c *web.Ctx) error {
	c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
	if err := c.R.ParseForm(); err != nil {
		return ops.Invalid("invalid form data")
	}
	id, part := c.R.PathValue("id"), c.R.Form.Get("_part")
	if part == "desc" || part == "autosave" {
		// refuse to overwrite if somebody else took the lock over meanwhile
		if el, err := ops.Typed[EditListOut](c.Env, "card.edit.list", IDIn{id}); err == nil {
			for _, h := range el.Editors {
				if !h.Me && h.Field == "description" && !h.Idle {
					return ops.Conflict(h.Name + " is editing the description now")
				}
			}
		}
	}
	if _, err := c.Do("card.update"); err != nil {
		return err
	}
	switch part {
	case "autosave":
		// keep editing: just confirm the draft was stored (the editor keeps its lock and focus)
		_, _ = ops.Call(c.Env, "card.edit.touch", &EditTouchIn{ID: id, Field: "description"})
		c.W.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(c.W, "Saved")
		return nil
	case "desc":
		_, _ = ops.Call(c.Env, "card.edit.release", &EditReleaseIn{ID: id, Field: "description"})
		c.W.Header().Set("HX-Trigger", `{"cards:saved":true}`)
		return renderDesc(c, id, "view", nil)
	case "title":
		d, err := buildModal(c, id, "view", nil)
		if err != nil {
			return err
		}
		return c.RenderBlock("cards_modal.html", "cards_title", d)
	}
	return renderModal(c, id, "view", nil)
}

// inboxCount is the number of drafts for the "Inbox (N)" pointer on the calendar and map pages: only when the board
// has the inbox on and the caller is a member (drafts are not shown to people who only see a public board).
func inboxCount(c *web.Ctx, b boards.Board) int {
	if !b.HasInbox || c.Env.User == nil || !authz.IsBoardMember(c.Env, b.ID) {
		return 0
	}
	var n int
	_ = c.Env.DB.QueryRowContext(c.R.Context(), `SELECT COUNT(*) FROM cards WHERE board_id=? AND is_draft=1 AND is_template=0`, b.ID).Scan(&n)
	return n
}

type calChip struct {
	CalendarCard
	Tip calTiming
}

type calDay struct {
	Date    string
	Num     int
	InMonth bool
	Today   bool
	Cards   []calChip
}

func uiCalendar(c *web.Ctx) error {
	board := c.R.PathValue("id")
	if err := authz.RequireBoard(c.Env, board, authz.View); err != nil {
		return err
	}
	cr, err := boards.BoardCrumb(c.R.Context(), c.Env.DB, board)
	if err != nil {
		return err
	}
	q := c.R.URL.Query()
	show := parseCalShowUI(q.Get("show"))
	calBase := "/boards/" + board + "/calendar"
	loc := viewerLocation(c.Env, false)
	today := localToday(calNow(), loc)
	col := ""
	if cr.Board.Color != nil {
		col = *cr.Board.Color
	}
	if q.Get("view") == "day" {
		dayDate, err := time.Parse("2006-01-02", strings.TrimSpace(q.Get("date")))
		if err != nil {
			dayDate, _ = time.Parse("2006-01-02", today)
		}
		dayStr := dayDate.Format("2006-01-02")
		nextDayStr := dayDate.AddDate(0, 0, 1).Format("2006-01-02")
		prevDayStr := dayDate.AddDate(0, 0, -1).Format("2006-01-02")
		monthStr := dayDate.Format("2006-01")
		bmeta := map[string]projBoardMeta{board: {ID: board, Name: cr.Board.Name, Color: col}}
		items, total, truncated, err := loadProjectDayCards(c.Env, []string{board}, bmeta, dayStr, loc, today, false, show, "all")
		if err != nil {
			return err
		}
		return c.Render("cards_calendar.html", map[string]any{
			"Board": cr.Board, "ProjectName": cr.ProjectName, "BoardID": board, "View": "day", "Show": show,
			"ShowFilters": calShowFilters(calBase, "day", "", dayStr, "", "", show),
			"MonthHref":   projCalURLAt(calBase, "calendar", monthStr, "", "", "", show),
			"DayHref":     projCalURLAt(calBase, "day", "", dayStr, "", "", show),
			"PrevDayHref": projCalURLAt(calBase, "day", "", prevDayStr, "", "", show),
			"NextDayHref": projCalURLAt(calBase, "day", "", nextDayStr, "", "", show),
			"TodayHref":   projCalURLAt(calBase, "day", "", today, "", "", show),
			"Date":        dayStr, "DayTitle": dayDate.Format("Monday, January 2, 2006"), "Month": monthStr,
			"PrevDay": prevDayStr, "NextDay": nextDayStr, "TodayDate": today,
			"DayItems": items, "Total": total, "Shown": len(items), "Truncated": truncated, "Inbox": inboxCount(c, cr.Board),
		})
	}
	out, err := loadProjectCalendar(c.Env, "", cr.ProjectName,
		[]projBoardMeta{{ID: board, Name: cr.Board.Name, Color: col, CanEdit: authz.BoardLevel(c.Env, board) >= authz.Edit}},
		[]string{board}, strings.TrimSpace(q.Get("month")), show, "all", loc)
	if err != nil {
		return err
	}
	first, _ := time.Parse("2006-01", out.Month)
	from, _ := time.Parse("2006-01-02", out.From)
	to, _ := time.Parse("2006-01-02", out.To)
	toCalChip := func(p ProjectCalCard) calChip {
		return calChip{
			CalendarCard: CalendarCard{
				ID: p.ID, Name: p.Name, StartDate: p.StartDate, DueDate: p.DueDate, ClosedAt: p.ClosedAt, CalendarDate: p.CalendarDate,
				IsDueCompleted: p.IsDueCompleted, IsClosed: p.IsClosed, IsArchived: p.IsArchived, ListID: p.ListID, Colors: p.Colors,
			},
			Tip: buildCalTiming(p.IsClosed, p.IsArchived, p.StartDate, p.DueDate, p.ClosedAt, today, loc, "", p.Name),
		}
	}
	byDay := map[string][]calChip{}
	for _, cd := range out.Cards {
		day := localDayOf(cd.CalendarDate, loc)
		byDay[day] = append(byDay[day], toCalChip(cd))
	}
	var days []calDay
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		k := d.Format("2006-01-02")
		days = append(days, calDay{Date: k, Num: d.Day(), InMonth: d.Month() == first.Month(), Today: k == today, Cards: byDay[k]})
	}
	unsched := make([]calChip, 0, min(len(out.Unscheduled), 50))
	for _, cd := range out.Unscheduled {
		if len(unsched) >= 50 {
			break
		}
		unsched = append(unsched, toCalChip(cd))
	}
	return c.Render("cards_calendar.html", map[string]any{
		"Board": cr.Board, "ProjectName": cr.ProjectName, "BoardID": board, "View": "month", "Show": show, "TodayDate": today,
		"ShowFilters": calShowFilters(calBase, "calendar", out.Month, "", "", "", show),
		"PrevHref":    projCalURLAt(calBase, "calendar", first.AddDate(0, -1, 0).Format("2006-01"), "", "", "", show),
		"NextHref":    projCalURLAt(calBase, "calendar", first.AddDate(0, 1, 0).Format("2006-01"), "", "", "", show),
		"TodayHref":   projCalURLAt(calBase, "calendar", "", "", "", "", show),
		"MonthHref":   projCalURLAt(calBase, "calendar", out.Month, "", "", "", show),
		"DayHref":     projCalURLAt(calBase, "day", "", today, "", "", show),
		"Weeks":       len(days) / 7,
		"Title":       first.Format("January 2006"), "Prev": first.AddDate(0, -1, 0).Format("2006-01"), "Next": first.AddDate(0, 1, 0).Format("2006-01"),
		"Weekdays": []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}, "Days": days, "Unscheduled": unsched,
		"Inbox": inboxCount(c, cr.Board),
	})
}

type mapPt struct {
	MapPoint
	X, Y, LY float64
}
type mapLine struct{ X1, Y1, X2, Y2 float64 }

func uiMap(c *web.Ctx) error {
	board := c.R.PathValue("id")
	out, err := ops.Typed[MapOut](c.Env, "card.map", InboxIn{board})
	if err != nil {
		return err
	}
	const W, H = 800.0, 440.0
	cr, err := boards.BoardCrumb(c.R.Context(), c.Env.DB, board)
	if err != nil {
		return err
	}
	data := map[string]any{"Board": cr.Board, "ProjectName": cr.ProjectName, "BoardID": board, "W": W, "H": H, "Points": []mapPt{}, "Grid": []mapLine{},
		"Inbox": inboxCount(c, cr.Board)}
	if len(out.Points) > 0 {
		minLat, maxLat, minLng, maxLng := 90.0, -90.0, 180.0, -180.0
		for _, p := range out.Points {
			minLat, maxLat = math.Min(minLat, p.Lat), math.Max(maxLat, p.Lat)
			minLng, maxLng = math.Min(minLng, p.Lng), math.Max(maxLng, p.Lng)
		}
		padLat, padLng := math.Max(1, (maxLat-minLat)*0.15), math.Max(1, (maxLng-minLng)*0.15)
		minLat, maxLat, minLng, maxLng = minLat-padLat, maxLat+padLat, minLng-padLng, maxLng+padLng
		spanLat, spanLng := maxLat-minLat, maxLng-minLng
		s := math.Min((W-80)/spanLng, (H-80)/spanLat) // uniform degrees-per-pixel
		ox, oy := (W-spanLng*s)/2, (H-spanLat*s)/2
		var pts []mapPt
		for _, p := range out.Points {
			x, y := ox+(p.Lng-minLng)*s, oy+(maxLat-p.Lat)*s
			pts = append(pts, mapPt{p, math.Round(x*10) / 10, math.Round(y*10) / 10, math.Round(y*10)/10 - 12})
		}
		var grid []mapLine
		step := math.Pow(10, math.Floor(math.Log10(math.Max(spanLat, spanLng)/3)))
		for lng := math.Ceil(minLng/step) * step; lng <= maxLng; lng += step {
			x := ox + (lng-minLng)*s
			grid = append(grid, mapLine{x, oy, x, oy + spanLat*s})
		}
		for lat := math.Ceil(minLat/step) * step; lat <= maxLat; lat += step {
			y := oy + (maxLat-lat)*s
			grid = append(grid, mapLine{ox, y, ox + spanLng*s, y})
		}
		data["Points"], data["Grid"] = pts, grid
		data["Bounds"] = fmt.Sprintf("lat %.2f..%.2f, lng %.2f..%.2f; grid every %g degrees", minLat, maxLat, minLng, maxLng, step)
	}
	return c.Render("cards_map.html", data)
}
