package cards

import (
	"context"
	"database/sql"
	"strings"
	"sync"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
)

// DuplicateHooks let other domains (cardextras: tasks, attachments, custom fields)
// copy their data when a card is cloned (duplicate, from-template, recurrence).
// They run inside the clone transaction.
var DuplicateHooks []func(e *ops.Env, tx *sql.Tx, srcID, dstID string) error

type cloneRollbackKey struct{}

type cloneRollbackList struct {
	mu  sync.Mutex
	fns []func()
}

// RegisterCloneRollback registers a cleanup function (such as deleting copied attachment files)
// to execute in LIFO order if the enclosing clone transaction fails or rolls back.
func RegisterCloneRollback(ctx context.Context, fn func()) {
	if ctx == nil || fn == nil {
		return
	}
	rb, ok := ctx.Value(cloneRollbackKey{}).(*cloneRollbackList)
	if !ok || rb == nil {
		return
	}
	rb.mu.Lock()
	rb.fns = append(rb.fns, fn)
	rb.mu.Unlock()
}

func runCloneRollbacks(rb *cloneRollbackList) {
	rb.mu.Lock()
	fns := rb.fns
	rb.fns = nil
	rb.mu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
}

func runCloneTxEnv(e *ops.Env, fn func(*ops.Env, *sql.Tx) error) error {
	rb := &cloneRollbackList{}
	ce := *e
	ce.Ctx = context.WithValue(e.Ctx, cloneRollbackKey{}, rb)
	committed := false
	defer func() {
		if !committed {
			runCloneRollbacks(rb)
		}
	}()
	if err := e.DB.Tx(ce.Ctx, func(tx *sql.Tx) error { return fn(&ce, tx) }); err != nil {
		return err
	}
	committed = true
	return nil
}

type cloneOpts struct {
	Name       string
	ListID     string
	Position   float64
	StartDate  *string
	DueDate    *string
	Recurrence *string
	IsTemplate bool
	IsDraft    bool
	TemplateOf *string // template_project_id
	SkipExtras bool
	// Also are further placements of the copy (a recurrence spawn copies every board the card is on): one Landing per
	// other board's column. The copy's labels and members are then those any of its boards allows.
	Also []boards.Landing
}

// cloneCard copies a card into a list inside tx and returns the new id, plus what the column's archive-after rule
// archived to make room (emit it with boards.EmitAutoArchived after the commit).
func cloneCard(e *ops.Env, tx *sql.Tx, src Card, o cloneOpts) (string, boards.LandResult, error) {
	if e.Ctx.Value(cloneRollbackKey{}) == nil {
		rb := &cloneRollbackList{}
		ce := *e
		ce.Ctx = context.WithValue(e.Ctx, cloneRollbackKey{}, rb)
		done := false
		defer func() {
			if !done {
				runCloneRollbacks(rb)
			}
		}()
		return cloneCardBody(&ce, tx, src, o, &done)
	}
	done := true
	return cloneCardBody(e, tx, src, o, &done)
}

func cloneCardBody(e *ops.Env, tx *sql.Tx, src Card, o cloneOpts, done *bool) (string, boards.LandResult, error) {
	var landed boards.LandResult
	boardID, _, err := listRef(e.Ctx, tx, o.ListID)
	if err != nil {
		return "", landed, err
	}
	id, now := db.NewID(), db.Now()
	var creator any
	if e.User != nil {
		creator = e.User.UserID
	} else if src.CreatorUserID != nil {
		creator = *src.CreatorUserID
	}
	_, err = tx.ExecContext(e.Ctx, `INSERT INTO cards(id,board_id,list_id,creator_user_id,position,name,description,start_date,due_date,is_draft,is_template,
		lat,lng,location_name,recurrence,list_changed_at,created_at,template_project_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, boardID, o.ListID, creator, o.Position, o.Name, src.Description, o.StartDate, o.DueDate, o.IsDraft, o.IsTemplate,
		src.Lat, src.Lng, src.LocationName, o.Recurrence, now, now, o.TemplateOf)
	if err != nil {
		return "", landed, err
	}
	lands := []boards.Landing{{CardID: id, ListID: o.ListID}}
	onBoards := []string{boardID}
	labelIDs := src.LabelIDs
	for _, x := range o.Also {
		b, _, err := listRef(e.Ctx, tx, x.ListID)
		if err != nil {
			return "", landed, err
		}
		pos := endPos(e.Ctx, tx, x.ListID)
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO card_placements(card_id,board_id,list_id,position,list_changed_at,is_home,placed_by,placed_at) VALUES(?,?,?,?,?,0,?,?)`,
			id, b, x.ListID, pos, now, creator, now); err != nil {
			return "", landed, err
		}
		lands = append(lands, boards.Landing{CardID: id, ListID: x.ListID})
		onBoards = append(onBoards, b)
	}
	if len(o.Also) > 0 { // the source's labels of every board (src.LabelIDs is one board's)
		if labelIDs, err = strs(e, tx, `SELECT label_id FROM card_labels WHERE card_id=? ORDER BY label_id`, src.ID); err != nil {
			return "", landed, err
		}
	}
	// duplicate, from-template and recurrence land a card in a column (drafts and templates are skipped by Landed);
	// with several placements the closing columns land last (one closes the card)
	if landed, err = boards.Landed(e.Ctx, tx, orderLandings(e.Ctx, tx, lands)...); err != nil {
		return "", landed, err
	}
	for _, l := range labelIDs {
		for _, b := range onBoards {
			if labelAllowed(e.Ctx, tx, b, l) {
				_, _ = tx.ExecContext(e.Ctx, `INSERT OR IGNORE INTO card_labels(card_id,label_id) VALUES(?,?)`, id, l)
				break
			}
		}
	}
	members := map[string]bool{}
	for _, b := range onBoards {
		for u := range boardMemberIDs(e.Ctx, tx, b) {
			members[u] = true
		}
	}
	for _, u := range src.MemberIDs {
		if members[u] {
			_, _ = tx.ExecContext(e.Ctx, `INSERT OR IGNORE INTO card_memberships(card_id,user_id) VALUES(?,?)`, id, u)
		}
	}
	if e.User != nil && !o.IsTemplate { // duplicating or starting from a template creates a card: "Watch cards I create"
		autoWatch(e.Ctx, tx, id, e.User.UserID, "subscribe_own_cards")
	}
	if !o.SkipExtras {
		for _, h := range DuplicateHooks {
			if err := h(e, tx, src.ID, id); err != nil {
				return "", landed, err
			}
		}
	}
	*done = true
	return id, landed, nil
}

// cardDuplicate copies a card next to itself on ONE board, the context board (boardId, else the home when visible):
// the copy is placed on that board only, with that board's labels and members.
func cardDuplicate(e *ops.Env, in DuplicateIn) (Card, error) {
	a, err := authz.CardEditAccess(e, in.ID, in.BoardID)
	if err != nil {
		return Card{}, err
	}
	boardID := a.BoardID
	if in.BoardID != "" && boardID != in.BoardID {
		return Card{}, ops.NotFound("card")
	}
	if in.BoardID == "" {
		boardID = editContext(a)
	}
	if !a.EditableOn(boardID) { // the copy is a new card on that board
		return Card{}, ops.Forbidden()
	}
	src, err := loadCardOn(e, e.DB, in.ID, boardID)
	if err != nil {
		return src, err
	}
	if src.IsTemplate {
		return src, ops.Invalid("use card.fromTemplate for templates")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		const suffix = " (copy)"
		name = clipStr(src.Name, ops.MaxCardNameLen-len(suffix)) + suffix
	} else if err := ops.CheckLen("name", name, ops.MaxCardNameLen); err != nil {
		return Card{}, err
	}
	var newID string
	var landed boards.LandResult
	var rebalanced bool
	err = runCloneTxEnv(e, func(ce *ops.Env, tx *sql.Tx) error {
		after := ""
		if !src.IsDraft {
			after = src.ID
		}
		pos, reb, err := positionFor(ce.Ctx, tx, src.ListID, "", after, "", nil)
		if err != nil {
			return err
		}
		rebalanced = reb
		newID, landed, err = cloneCard(ce, tx, src, cloneOpts{Name: name, ListID: src.ListID, Position: pos, StartDate: src.StartDate, DueDate: src.DueDate, Recurrence: src.Recurrence, IsDraft: src.IsDraft})
		return err
	})
	if err != nil {
		return Card{}, err
	}
	c, err := loadCard(e, e.DB, newID)
	if err == nil {
		d := map[string]any{"card": c, "listId": c.ListID, "duplicatedFrom": in.ID}
		if rebalanced {
			d["rebalanced"] = true
		}
		emit(e, "cardCreate", "card.created", boardID, newID, d)
	}
	boards.EmitAutoArchived(e, landed)
	return c, err
}

// ---- templates (project-wide)

type TemplateSaveIn struct {
	ID   string `path:"id" desc:"card to snapshot"`
	Name string `json:"name" desc:"template name (default: card name)"`
}

type TemplatesIn struct {
	ProjectID string `path:"projectId"`
}

type FromTemplateIn struct {
	ID       string   `path:"id" desc:"template card id"`
	ListID   string   `json:"listId" required:"true" desc:"list to create the new card in"`
	Name     string   `json:"name" desc:"default: template name"`
	Position *float64 `json:"position"`
}

type TemplatesOut struct {
	Items []Card `json:"items"`
}

func init() {
	boards.BoardMoveHooks = append(boards.BoardMoveHooks, func(e *ops.Env, tx *sql.Tx, boardID, oldProjectID, newProjectID string) error {
		_, err := tx.ExecContext(e.Ctx, `UPDATE cards SET template_project_id=? WHERE is_template=1 AND template_project_id=? AND id IN (SELECT card_id FROM card_placements WHERE board_id=? AND is_home=1)`,
			newProjectID, oldProjectID, boardID)
		return err
	})
	ops.Register(ops.Op{Name: "card.template.save", Summary: "Save a card as a project-wide card template", Method: "POST", Path: "/cards/{id}/template",
		UI: "POST /ui/cards/{id}/template"}, templateSave)
	ops.Register(ops.Op{Name: "card.template.list", Summary: "List the card templates of a project", Method: "GET", Path: "/projects/{projectId}/card-templates",
		UI: "GET /ui/projects/{projectId}/card-templates"}, templateList)
	ops.Register(ops.Op{Name: "card.fromTemplate", Summary: "Create a card from a card template", Method: "POST", Path: "/card-templates/{id}/cards",
		UI: "POST /ui/cards/{id}/from-template"}, fromTemplate)
}

func templateSave(e *ops.Env, in TemplateSaveIn) (Card, error) {
	boardID, err := editCard(e, in.ID)
	if err != nil {
		return Card{}, err
	}
	src, err := loadCardOn(e, e.DB, in.ID, boardID) // the template belongs to the context board's project
	if err != nil {
		return src, err
	}
	if src.IsTemplate {
		return src, ops.Invalid("card is already a template")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = src.Name
	}
	if err := ops.CheckLen("name", name, ops.MaxCardNameLen); err != nil {
		return Card{}, err
	}
	proj := boardProject(e.Ctx, e.DB, boardID)
	var newID string
	err = runCloneTxEnv(e, func(ce *ops.Env, tx *sql.Tx) error {
		var err error
		newID, _, err = cloneCard(ce, tx, src, cloneOpts{Name: name, ListID: src.ListID, Position: 0, IsTemplate: true, TemplateOf: &proj}) // a template never lands
		return err
	})
	if err != nil {
		return Card{}, err
	}
	return loadCard(e, e.DB, newID)
}

func templateList(e *ops.Env, in TemplatesIn) (TemplatesOut, error) {
	if err := authz.RequireProject(e, in.ProjectID, authz.View); err != nil {
		return TemplatesOut{}, err
	}
	ids, err := strs(e, e.DB, `SELECT id FROM cards WHERE is_template=1 AND template_project_id=? ORDER BY name`, in.ProjectID)
	if err != nil {
		return TemplatesOut{}, err
	}
	items, err := loadCardsOn(e, e.DB, "", ids)
	if err != nil {
		return TemplatesOut{}, err
	}
	for i := range items {
		items[i].ShareToken = nil
	}
	return TemplatesOut{Items: items}, nil
}

func fromTemplate(e *ops.Env, in FromTemplateIn) (Card, error) {
	tpl, err := loadCard(e, e.DB, in.ID)
	if err != nil || !tpl.IsTemplate || tpl.TemplateProjectID == nil {
		return Card{}, ops.NotFound("card template")
	}
	if err := authz.RequireProject(e, *tpl.TemplateProjectID, authz.View); err != nil {
		return Card{}, err
	}
	boardID, ltype, err := listRef(e.Ctx, e.DB, in.ListID)
	if err != nil {
		return Card{}, err
	}
	if err := authz.RequireBoard(e, boardID, authz.Edit); err != nil {
		return Card{}, err
	}
	if boardProject(e.Ctx, e.DB, boardID) != *tpl.TemplateProjectID {
		return Card{}, ops.Invalid("template belongs to a different project")
	}
	if ltype != "active" && ltype != "closed" {
		return Card{}, ops.Invalid("cards can only be created in active or closed lists")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = tpl.Name
	}
	if err := ops.CheckLen("name", name, ops.MaxCardNameLen); err != nil {
		return Card{}, err
	}
	var newID string
	var landed boards.LandResult
	err = runCloneTxEnv(e, func(ce *ops.Env, tx *sql.Tx) error {
		pos, _, err := positionFor(ce.Ctx, tx, in.ListID, "", "", "", in.Position)
		if err != nil {
			return err
		}
		newID, landed, err = cloneCard(ce, tx, tpl, cloneOpts{Name: name, ListID: in.ListID, Position: pos})
		return err
	})
	if err != nil {
		return Card{}, err
	}
	c, err := loadCard(e, e.DB, newID)
	if err == nil {
		emit(e, "cardCreate", "card.created", boardID, newID, map[string]any{"card": c, "listId": in.ListID, "templateId": in.ID})
	}
	boards.EmitAutoArchived(e, landed)
	return c, err
}

// ---- drafts + board inbox

type DraftCreateIn struct {
	BoardID     string `path:"boardId"`
	Name        string `json:"name" required:"true"`
	Description string `json:"description"`
}

type InboxSetIn struct {
	BoardID string `path:"boardId"`
	Enabled bool   `json:"enabled"`
}

type InboxIn struct {
	BoardID string `path:"boardId"`
}

type InboxOut struct {
	Enabled bool   `json:"enabled"`
	Items   []Card `json:"items"`
}

type PublishIn struct {
	ID       string   `path:"id" desc:"draft card id"`
	ListID   string   `json:"listId" required:"true"`
	Position *float64 `json:"position"`
}

func init() {
	boards.LoadDrafts = loadDrafts
	boards.CreatePublicDraft = createPublicDraft
	ops.Register(ops.Op{Name: "card.inbox.set", Summary: "Enable or disable the board inbox (drafts)", Method: "PUT", Path: "/boards/{boardId}/inbox",
		UI: "POST /ui/boards/{boardId}/inbox/settings"}, func(e *ops.Env, in InboxSetIn) (InboxOut, error) {
		if err := authz.RequireBoard(e, in.BoardID, authz.Manage); err != nil {
			return InboxOut{}, err
		}
		if _, err := e.DB.ExecContext(e.Ctx, `UPDATE boards SET has_inbox=?,updated_at=? WHERE id=?`, in.Enabled, db.Now(), in.BoardID); err != nil {
			return InboxOut{}, err
		}
		return inboxList(e, InboxIn{in.BoardID})
	})
	ops.Register(ops.Op{Name: "card.inbox.list", Summary: "List the drafts in the board inbox", Method: "GET", Path: "/boards/{boardId}/inbox",
		UI: "GET /ui/boards/{boardId}/inbox"}, inboxList)
	ops.Register(ops.Op{Name: "card.draft.create", Summary: "Capture a draft card into the board inbox", Method: "POST", Path: "/boards/{boardId}/drafts",
		UI: "POST /ui/boards/{boardId}/inbox"}, draftCreate)
	ops.Register(ops.Op{Name: "card.draft.publish", Summary: "Publish an inbox draft into a list", Method: "POST", Path: "/cards/{id}/publish",
		UI: "POST /ui/cards/{id}/publish"}, draftPublish)
}

// loadDrafts is boards.LoadDrafts: a board's drafts for the Inbox panel in one query (no authz; the board page
// has authorized the board).
func loadDrafts(e *ops.Env, boardID string) ([]boards.Draft, error) {
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT c.id,c.name,COALESCE(u.id,''),COALESCE(u.name,''),COALESCE(u.is_agent,0),
		COALESCE(c.description,'')<>'',c.created_at
		FROM cards c LEFT JOIN users u ON u.id=c.creator_user_id
		WHERE c.board_id=? AND c.is_draft=1 AND c.is_template=0 ORDER BY c.created_at, c.id`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []boards.Draft{}
	for rows.Next() {
		var d boards.Draft
		if err := rows.Scan(&d.ID, &d.Name, &d.CreatorID, &d.CreatorName, &d.CreatorIsAgent, &d.HasDescription, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func inboxList(e *ops.Env, in InboxIn) (InboxOut, error) {
	if err := authz.RequireBoard(e, in.BoardID, authz.View); err != nil {
		return InboxOut{}, err
	}
	// Public viewers (signed in or anonymous non-members) never see board drafts, matching CanSeeInbox.
	if !authz.IsBoardMember(e, in.BoardID) {
		return InboxOut{}, ops.NotFound("inbox")
	}
	out := InboxOut{Items: []Card{}}
	_ = e.DB.QueryRowContext(e.Ctx, `SELECT has_inbox FROM boards WHERE id=?`, in.BoardID).Scan(&out.Enabled)
	ids, err := strs(e, e.DB, `SELECT id FROM cards WHERE board_id=? AND is_draft=1 AND is_template=0 ORDER BY created_at`, in.BoardID)
	if err != nil {
		return InboxOut{}, err
	}
	items, err := loadCardsOn(e, e.DB, in.BoardID, ids)
	if err != nil {
		return InboxOut{}, err
	}
	for i := range items {
		items[i].ShareToken = nil
	}
	out.Items = items
	return out, nil
}

func draftCreate(e *ops.Env, in DraftCreateIn) (Card, error) {
	if err := authz.RequireBoard(e, in.BoardID, authz.Edit); err != nil {
		return Card{}, err
	}
	var inbox bool
	_ = e.DB.QueryRowContext(e.Ctx, `SELECT has_inbox FROM boards WHERE id=?`, in.BoardID).Scan(&inbox)
	if !inbox {
		return Card{}, ops.Invalid("the board inbox is not enabled")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Card{}, ops.Invalid("name is required")
	}
	if err := ops.CheckLen("name", name, ops.MaxCardNameLen); err != nil {
		return Card{}, err
	}
	if len(in.Description) > ops.MaxDescBytes {
		return Card{}, ops.Invalid("description is too long (max 200 KB)")
	}
	// A draft still needs a home list (schema); boards must hide is_draft cards from list rendering.
	list := firstList(e, in.BoardID, "active")
	if list == "" {
		return Card{}, ops.Invalid("board has no active list")
	}
	var desc any
	if in.Description != "" {
		desc = in.Description
	}
	id, now := db.NewID(), db.Now()
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(e.Ctx, `INSERT INTO cards(id,board_id,list_id,creator_user_id,position,name,description,is_draft,list_changed_at,created_at)
			VALUES(?,?,?,?,?,?,?,1,?,?)`, id, in.BoardID, list, e.User.UserID, endPos(e.Ctx, tx, list), name, desc, now, now)
		if err == nil {
			autoWatch(e.Ctx, tx, id, e.User.UserID, "subscribe_own_cards")
		}
		return err
	})
	if err != nil {
		return Card{}, err
	}
	c, err := loadCard(e, e.DB, id)
	if err == nil {
		emit(e, "cardCreate", "card.created", in.BoardID, id, map[string]any{"card": c, "draft": true})
	}
	return c, err
}

// createPublicDraft is boards.CreatePublicDraft: creates an anonymous inbox draft (creator_user_id=NULL)
// enforcing maxDrafts open drafts on the board.
func createPublicDraft(e *ops.Env, boardID, name, description string, maxDrafts int) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return ops.Invalid("title is required")
	}
	if err := ops.CheckLen("name", name, ops.MaxCardNameLen); err != nil {
		return err
	}
	if len(description) > ops.MaxDescBytes {
		return ops.Invalid("description too long")
	}
	var desc any
	if description != "" {
		desc = description
	}
	id, now := db.NewID(), db.Now()
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		var inbox, isTpl bool
		if err := tx.QueryRowContext(e.Ctx, `SELECT has_inbox, is_template FROM boards WHERE id=?`, boardID).Scan(&inbox, &isTpl); err != nil {
			if err == sql.ErrNoRows {
				return ops.NotFound("board")
			}
			return err
		}
		if isTpl {
			return ops.NotFound("board")
		}
		if !inbox {
			return ops.Invalid("the board inbox is not enabled")
		}
		list, err := firstListQ(e.Ctx, tx, boardID, "active")
		if err != nil {
			return err
		}
		if list == "" {
			return ops.Invalid("board has no active list")
		}
		if maxDrafts > 0 {
			var open int
			if err := tx.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM cards WHERE board_id=? AND is_draft=1 AND is_template=0`, boardID).Scan(&open); err != nil {
				return err
			}
			if open >= maxDrafts {
				return ops.TooManyRequests("This board's inbox is currently full. Please try again later.", 60)
			}
		}
		_, err = tx.ExecContext(e.Ctx, `INSERT INTO cards(id,board_id,list_id,creator_user_id,position,name,description,is_draft,list_changed_at,created_at)
			VALUES(?,?,?,NULL,?,?,?,1,?,?)`, id, boardID, list, endPos(e.Ctx, tx, list), name, desc, now, now)
		return err
	})
	if err != nil {
		return err
	}
	if c, err := loadCard(e, e.DB, id); err == nil {
		emit(e, "cardCreate", "card.created", boardID, id, map[string]any{"card": c, "draft": true})
	}
	return nil
}

func draftPublish(e *ops.Env, in PublishIn) (Card, error) {
	boardID, err := editCard(e, in.ID)
	if err != nil {
		return Card{}, err
	}
	c, err := loadCard(e, e.DB, in.ID)
	if err != nil {
		return c, err
	}
	if !c.IsDraft {
		return c, ops.Invalid("card is not a draft")
	}
	lb, lt, err := listRef(e.Ctx, e.DB, in.ListID)
	if err != nil {
		return c, err
	}
	if err := authz.RequireBoard(e, lb, authz.Edit); err != nil {
		return c, err
	}
	if lt != "active" && lt != "closed" {
		return c, ops.Invalid("drafts can only be published into active or closed lists")
	}
	var landed boards.LandResult
	err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		pos, _, err := positionFor(e.Ctx, tx, in.ListID, in.ID, "", "", in.Position)
		if err != nil {
			return err
		}
		now := db.Now()
		// the placement first (its board may change: the mirror re-homes the card), then the card's own fields;
		// is_draft=0 reindexes the card for search under its new board
		if err := onePlacement(tx.ExecContext(e.Ctx, `UPDATE card_placements SET board_id=?,list_id=?,position=?,list_changed_at=? WHERE card_id=? AND is_home=1`,
			lb, in.ListID, pos, now, in.ID)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(e.Ctx, `UPDATE cards SET is_draft=0,updated_at=? WHERE id=?`, now, in.ID); err != nil {
			return err
		}
		landed, err = boards.Landed(e.Ctx, tx, boards.Landing{CardID: in.ID, ListID: in.ListID}) // after is_draft=0
		return err
	})
	if err != nil {
		return c, err
	}
	c, err = loadCard(e, e.DB, in.ID)
	if err == nil {
		if lb != boardID {
			emitScoped(e, "", "cardDelete", "card.deleted", boardID, in.ID, nil, []string{boardID}) // left the draft's board only
		}
		emit(e, "cardCreate", "card.created", lb, in.ID, map[string]any{"card": c, "listId": in.ListID, "published": true})
	}
	boards.EmitAutoArchived(e, landed)
	return c, err
}

// ---- share links

type ShareOut struct {
	Token string `json:"token"`
	URL   string `json:"url" desc:"public read-only path"`
}

type ShareViewIn struct {
	Token string `path:"token"`
}

type SharedLabel struct {
	Name    string `json:"name"`
	Color   string `json:"color"`
	Pattern string `json:"pattern,omitempty"`
	Icon    string `json:"icon,omitempty"`
}

type SharedCard struct {
	Name           string        `json:"name"`
	Description    string        `json:"description"`
	BoardName      string        `json:"boardName"`
	ListName       string        `json:"listName"`
	StartDate      *string       `json:"startDate"`
	DueDate        *string       `json:"dueDate"`
	IsDueCompleted bool          `json:"isDueCompleted"`
	IsClosed       bool          `json:"isClosed" desc:"the card is closed (done)"`
	Labels         []SharedLabel `json:"labels"`
	Members        []string      `json:"members"`
	LocationName   string        `json:"locationName,omitempty"`
	Lat            *float64      `json:"lat"`
	Lng            *float64      `json:"lng"`
}

func init() {
	ops.Register(ops.Op{Name: "card.share.create", Summary: "Create (or return) the anonymous read-only share link", Method: "POST", Path: "/cards/{id}/share",
		UI: "POST /ui/cards/{id}/share"}, func(e *ops.Env, in IDIn) (ShareOut, error) {
		a, err := authz.CardEditAccess(e, in.ID, "")
		if err != nil {
			return ShareOut{}, err
		}
		if a.HomeBoardID == "" || !a.EditableOn(a.HomeBoardID) {
			return ShareOut{}, ops.Forbidden()
		}
		var tok *string
		var draft, tmpl bool
		if err := e.DB.QueryRowContext(e.Ctx, `SELECT share_token,is_draft,is_template FROM cards WHERE id=?`, in.ID).Scan(&tok, &draft, &tmpl); err != nil {
			if err == sql.ErrNoRows {
				return ShareOut{}, ops.NotFound("card")
			}
			return ShareOut{}, err
		}
		if draft || tmpl {
			return ShareOut{}, ops.Invalid("drafts and templates cannot be shared")
		}
		if tok == nil {
			t := db.Token(16)
			if _, err := e.DB.ExecContext(e.Ctx, `UPDATE cards SET share_token=?,updated_at=? WHERE id=?`, t, db.Now(), in.ID); err != nil {
				return ShareOut{}, err
			}
			tok = &t
		}
		return ShareOut{*tok, "/share/" + *tok}, nil
	})
	ops.Register(ops.Op{Name: "card.share.revoke", Summary: "Revoke the card's share link", Method: "DELETE", Path: "/cards/{id}/share",
		UI: "POST /ui/cards/{id}/share/revoke"}, func(e *ops.Env, in IDIn) (Deleted, error) {
		a, err := authz.CardEditAccess(e, in.ID, "")
		if err != nil {
			return Deleted{}, err
		}
		if a.HomeBoardID == "" || !a.EditableOn(a.HomeBoardID) {
			return Deleted{}, ops.Forbidden()
		}
		_, err = e.DB.ExecContext(e.Ctx, `UPDATE cards SET share_token=NULL,updated_at=? WHERE id=?`, db.Now(), in.ID)
		return Deleted{in.ID}, err
	})
	ops.Register(ops.Op{Name: "card.share.view", Summary: "Read a shared card anonymously", Method: "GET", Path: "/share/{token}", Auth: ops.AuthPublic,
		UI: "GET /share/{token}"}, shareView)
}

func shareView(e *ops.Env, in ShareViewIn) (SharedCard, error) {
	var out SharedCard
	if in.Token == "" {
		return out, ops.NotFound("shared card")
	}
	var id, homeBoardID string
	var desc *string
	var done *bool
	err := e.DB.QueryRowContext(e.Ctx, `SELECT c.id,c.board_id,c.name,c.description,b.name,COALESCE(l.name,l.type),c.start_date,c.due_date,c.is_due_completed,c.is_closed,c.lat,c.lng,COALESCE(c.location_name,'')
		FROM cards c JOIN boards b ON b.id=c.board_id JOIN lists l ON l.id=c.list_id WHERE c.share_token=? AND c.is_draft=0 AND c.is_template=0`, in.Token).
		Scan(&id, &homeBoardID, &out.Name, &desc, &out.BoardName, &out.ListName, &out.StartDate, &out.DueDate, &done, &out.IsClosed, &out.Lat, &out.Lng, &out.LocationName)
	if err == sql.ErrNoRows {
		return out, ops.NotFound("shared card")
	}
	if err != nil {
		return out, err
	}
	if desc != nil {
		out.Description = *desc
	}
	out.IsDueCompleted = done != nil && *done
	out.Labels, out.Members = []SharedLabel{}, []string{}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT COALESCE(l.name,''),l.color,l.pattern,l.icon FROM card_labels cl JOIN labels l ON l.id=cl.label_id
		WHERE cl.card_id=?1 AND `+db.LabelOnBoard("l", "?2")+` ORDER BY l.position, l.id`, id, homeBoardID)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var l SharedLabel
		if err := rows.Scan(&l.Name, &l.Color, &l.Pattern, &l.Icon); err != nil {
			rows.Close()
			return out, err
		}
		out.Labels = append(out.Labels, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	mrows, err := e.DB.QueryContext(e.Ctx, `SELECT u.name, COALESCE(u.is_agent,0), COALESCE(u.public_name_mode,'default'), COALESCE(u.public_display_name,'')
		FROM card_memberships m JOIN users u ON u.id=m.user_id WHERE m.card_id=? ORDER BY u.name, u.id`, id)
	if err != nil {
		return out, err
	}
	for mrows.Next() {
		var name, mode, alias string
		var isAgent bool
		if err := mrows.Scan(&name, &isAgent, &mode, &alias); err != nil {
			mrows.Close()
			return out, err
		}
		if !isAgent {
			name, _ = auth.PublicIdentity(name, mode, alias)
		}
		out.Members = append(out.Members, name)
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return out, err
	}
	mrows.Close()
	return out, nil
}
