package boards

import (
	"strings"

	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

type pubProjBoardMeta struct {
	ProjectID   string
	ProjectName string
	Level       string // summary | full
	Prefix      string
	Board       Board
	Siblings    []PublicBoardLink
}

func resolvePublicProjectBoard(e *ops.Env, ref, boardID string, bySlug bool) (pubProjBoardMeta, error) {
	ref = strings.TrimSpace(ref)
	boardID = strings.TrimSpace(boardID)
	if ref == "" || boardID == "" {
		return pubProjBoardMeta{}, ops.NotFound("board")
	}
	col := "public_token"
	prefix := "/public/projects/" + ref
	if bySlug {
		ref = strings.ToLower(ref)
		col = "public_slug"
		prefix = "/p/" + ref
	}
	var m pubProjBoardMeta
	err := e.DB.QueryRowContext(e.Ctx, `SELECT id, name, COALESCE(public_level,'summary') FROM projects WHERE is_public=1 AND `+col+`=?`, ref).
		Scan(&m.ProjectID, &m.ProjectName, &m.Level)
	if err != nil {
		return pubProjBoardMeta{}, ops.NotFound("board")
	}
	if m.Level != "full" {
		m.Level = "summary"
	}
	m.Prefix = prefix

	b, err := scanBoard(e.DB.QueryRowContext(e.Ctx, `SELECT `+boardCols+` FROM boards WHERE id=? AND project_id=? AND is_template=0 AND COALESCE(public_excluded,0)=0`, boardID, m.ProjectID))
	if err != nil {
		return pubProjBoardMeta{}, ops.NotFound("board")
	}
	b.PublicToken, b.PublicInboxToken, b.AgentPrompt = "", "", ""
	m.Board = b

	rows, err := e.DB.QueryContext(e.Ctx, `SELECT id, name FROM boards WHERE project_id=? AND is_template=0 AND COALESCE(public_excluded,0)=0 ORDER BY position, id`, m.ProjectID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var sb PublicBoardLink
			if rows.Scan(&sb.ID, &sb.Name) == nil {
				sb.Active = sb.ID == b.ID
				m.Siblings = append(m.Siblings, sb)
			}
		}
	}
	return m, nil
}

type PublicProjectBoardIn struct {
	Token   string `path:"token" desc:"Public project token"`
	BoardID string `path:"boardId" desc:"Board id within the public project"`
}

func init() {
	ops.Register(ops.Op{
		Name:    "project.public.board.get",
		Summary: "Anonymous read-only view of a board inside a publicly shared project",
		Method:  "GET",
		Path:    "/public/projects/{token}/boards/{boardId}",
		Auth:    ops.AuthPublic,
		UI:      "GET /public/projects/{token}/boards/{boardId}",
	}, func(e *ops.Env, in PublicProjectBoardIn) (BoardDetail, error) {
		m, err := resolvePublicProjectBoard(e, in.Token, in.BoardID, false)
		if err != nil {
			return BoardDetail{}, err
		}
		return loadPublicBoardDetail(e, m.Board)
	})

	reg := func(suffix string, h func(*web.Ctx, bool) error) {
		web.RoutePublic("GET /public/projects/{token}/boards/{boardId}"+suffix, func(c *web.Ctx) error { return h(c, false) })
		web.RoutePublic("GET /p/{slug}/boards/{boardId}"+suffix, func(c *web.Ctx) error { return h(c, true) })
	}
	reg("", publicProjectBoardPage)
	reg("/background-image", publicProjectBoardBg)
}

func loadPublicBoardDetail(e *ops.Env, b Board) (BoardDetail, error) {
	d := BoardDetail{Board: b, Level: "view"}
	var err error
	if d.Lists, err = listsOf(e, b.ID, false); err != nil {
		return d, err
	}
	pid, use := projectOfBoard(e, b.ID)
	if d.Labels, err = labelsOfProject(e, b.ID, pid, use); err != nil {
		return d, err
	}
	d.LabelGroups, err = groupsOfProject(e, b.ID, pid, use)
	return d, err
}

func applyPublicPrivacy(e *ops.Env, tiles []Tile, cols []Column, stripDesc, summaryOnly bool) {
	// Collect all distinct user IDs shown on tiles and column listeners so we apply public_name_mode in one query.
	uids := map[string]struct{}{}
	claimedCardIDs := []string{}
	for _, t := range tiles {
		for _, m := range t.Members {
			if m.ID != "" && !m.IsAgent {
				uids[m.ID] = struct{}{}
			}
		}
		if t.ClaimedBy != "" {
			claimedCardIDs = append(claimedCardIDs, t.ID)
		}
	}
	for _, col := range cols {
		for _, l := range col.Listeners {
			if l.UserID != "" && !l.IsAgent {
				uids[l.UserID] = struct{}{}
			}
		}
	}
	type userPriv struct {
		orig  string
		shown string
		anon  bool
	}
	priv := map[string]userPriv{}
	if len(uids) > 0 {
		args := make([]any, 0, len(uids))
		ph := make([]string, 0, len(uids))
		for id := range uids {
			ph = append(ph, "?")
			args = append(args, id)
		}
		rows, err := e.DB.QueryContext(e.Ctx, `SELECT id, name, COALESCE(public_name_mode,'default'), COALESCE(public_display_name,'') FROM users WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
		if err == nil {
			for rows.Next() {
				var id, name, mode, alias string
				if rows.Scan(&id, &name, &mode, &alias) == nil {
					shown, anon := auth.PublicIdentity(name, mode, alias)
					priv[id] = userPriv{orig: name, shown: shown, anon: anon}
				}
			}
			rows.Close()
		}
	}

	// Resolve claim holders' privacy preferences in one batched query.
	claimedPriv := map[string]string{}
	if len(claimedCardIDs) > 0 {
		args := make([]any, 0, len(claimedCardIDs))
		ph := make([]string, 0, len(claimedCardIDs))
		for _, cid := range claimedCardIDs {
			ph = append(ph, "?")
			args = append(args, cid)
		}
		rows, err := e.DB.QueryContext(e.Ctx, `SELECT c.id, u.name, COALESCE(u.is_agent,0), COALESCE(u.public_name_mode,'default'), COALESCE(u.public_display_name,'')
			FROM cards c JOIN users u ON u.id=c.claimed_by WHERE c.id IN (`+strings.Join(ph, ",")+`)`, args...)
		if err == nil {
			for rows.Next() {
				var cid, name, mode, alias string
				var isAgent bool
				if rows.Scan(&cid, &name, &isAgent, &mode, &alias) == nil {
					if isAgent {
						claimedPriv[cid] = name
					} else {
						shown, _ := auth.PublicIdentity(name, mode, alias)
						claimedPriv[cid] = shown
					}
				}
			}
			rows.Close()
		}
	}

	for ti := range tiles {
		t := &tiles[ti]
		t.AlsoOn = 0 // never leak cross-board counts to private boards
		t.Blocked = false
		if stripDesc {
			t.desc = ""
		}
		if summaryOnly {
			t.HasDescription = false
			t.Comments = 0
			t.Attachments = 0
			t.TasksTotal = 0
			t.TasksDone = 0
			t.Place = ""
			t.desc = ""
		}
		if t.ClaimedBy != "" {
			if shown, ok := claimedPriv[t.ID]; ok {
				t.ClaimedBy = shown
			}
		}
		for mi := range t.Members {
			m := &t.Members[mi]
			if m.IsAgent {
				continue
			}
			if p, ok := priv[m.ID]; ok {
				m.Name = p.shown
				m.Anon = p.anon
				if p.anon {
					m.ID = ""
				}
			}
		}
	}

	for ci := range cols {
		for li := range cols[ci].Listeners {
			l := &cols[ci].Listeners[li]
			if l.IsAgent {
				continue
			}
			if p, ok := priv[l.UserID]; ok {
				if p.anon {
					l.Name = p.shown
					l.Label = p.shown
					l.UserID = ""
				} else {
					if l.Label == "" || strings.EqualFold(strings.TrimSpace(l.Label), strings.TrimSpace(p.orig)) ||
						(p.orig != "" && p.shown != p.orig && strings.Contains(strings.ToLower(l.Label), strings.ToLower(p.orig))) {
						l.Label = p.shown
					}
					l.Name = p.shown
				}
			}
		}
	}
}

func publicProjectBoardPage(c *web.Ctx, bySlug bool) error {
	ref := c.R.PathValue("token")
	if bySlug {
		ref = c.R.PathValue("slug")
	}
	m, err := resolvePublicProjectBoard(c.Env, ref, c.R.PathValue("boardId"), bySlug)
	if err != nil {
		return err
	}
	d, err := loadPublicBoardDetail(c.Env, m.Board)
	if err != nil {
		return err
	}
	summaryOnly := m.Level != "full"
	pd, err := loadPageWith(c.Env, d, c.R.URL.Query(), pageOpts{
		readOnly:      true,
		publicPrivacy: true,
		stripDesc:     summaryOnly,
		summaryOnly:   summaryOnly,
	})
	if err != nil {
		return err
	}
	// Strictly read-only even for signed-in visitors.
	pd.Public = true
	pd.ReadOnly = true
	pd.Caps.CanConnectAgent = false
	pd.PageURL = m.Prefix + "/boards/" + m.Board.ID
	pd.BodyURL = pd.PageURL
	pd.PublicProjectPrefix = m.Prefix
	pd.PublicProjectName = m.ProjectName
	pd.PublicProjectLevel = m.Level
	pd.PublicBoardLinks = m.Siblings
	pd.PublicCardURLPrefix = m.Prefix + "/boards/" + m.Board.ID + "/cards/"
	pd.CoverURLPrefix = m.Prefix + "/boards/" + m.Board.ID + "/cards"
	pd.AvatarURLPrefix = m.Prefix + "/avatars/"

	c.W.Header().Set("Cache-Control", "no-store")
	return c.Render("boards_public.html", pd)
}

func publicProjectBoardBg(c *web.Ctx, bySlug bool) error {
	ref := c.R.PathValue("token")
	if bySlug {
		ref = c.R.PathValue("slug")
	}
	m, err := resolvePublicProjectBoard(c.Env, ref, c.R.PathValue("boardId"), bySlug)
	if err != nil {
		return err
	}
	if m.Board.BackgroundImageID == nil || *m.Board.BackgroundImageID == "" {
		return ops.NotFound("background image")
	}
	st, err := readBoardBackgroundFile(c.Env, m.Board.ID, *m.Board.BackgroundImageID, "original")
	if err != nil {
		return err
	}
	writeBackgroundStream(c.W, c.R, st, "no-cache")
	return nil
}
