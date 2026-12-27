package projects

import (
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/crueber/weave/internal/agentprompt"
	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

type section struct {
	Title    string
	Projects []Project
}

type templateBoardRef struct {
	ID              string
	Name            string
	ProjectID       string
	ProjectName     string
	ProjectHidden   bool
	Style           template.CSS // --board-color from boards.color (validated #rrggbb only)
	Visibility      string       // private | group | public
	VisibilityLabel string
	Columns         int
	Cards           int
	CanManage       bool // board.template.publish (Manage on board)
}

type homeData struct {
	Sections            []section
	Templates           []templateBoardRef
	Search, View, Order string
	Hidden              bool
	Caps                authz.HomeCaps // what the caller may do here (authz.Home)
	CanCreate           bool           // Caps.CanCreateProject
}

type boardRef struct {
	ID, Name string
	Style    template.CSS // --board-color from boards.color (validated #rrggbb only)
	Tile     *boardTile   // statistics; nil when they could not be computed (the tile shows the name only)
	CanMove  bool         // authz.CanMoveBoards (board Manage: draggable onto sub-project tiles)
	stats    boards.BoardStats
}

type pageData struct {
	P              Project
	Pulse          *projectPulse // rolled-up project pulse across viewable boards; nil when all boards are empty
	Boards         []boardRef
	Caps           authz.ProjectCaps // every button of the page asks this (authz.Project)
	CanCreateBoard bool              // Caps.CanCreateBoard, and the board.create op is registered
	LiveDwellMs    int               // configured live notification dwell duration in ms (0 = default 6000)
}

type gradient struct {
	Name string
	CSS  template.CSS
}

type candidate struct{ ID, Name, Email string }

// settingsSection is one entry of the settings navigation (same shape as boards.SettingsSection).
type settingsSection struct{ ID, Title string }

type sharingBoard struct {
	ID, Name       string
	PublicExcluded bool
}

type iconCategoryRow struct {
	ID, Title, Description string
	Samples                []boards.LabelIconEntry
	Count                  int
	Enabled                bool
}

type settingsData struct {
	P              Project
	Sections       []settingsSection
	Active         string // section shown first (?section=)
	Done           bool   // render the "Saved" confirmation
	Error          string // inline validation/conflict message in a section (e.g. taken vanity slug)
	Gradients      []gradient
	Images         []BackgroundImage
	IconCategories []iconCategoryRow
	Managers       []Manager
	Candidates     []candidate
	Groups         []BaseGroup
	FieldTypes     []string
	SharingBoards  []sharingBoard    // "Sharing": every non-template board with its per-board opt-out state
	Prompt         promptEdit        // "Agents": the project prompt text editor
	Caps           authz.ProjectCaps // what the caller may do here (authz.Project)
}

// promptEdit feeds the shared bs_prompt editor (same shape as boards.PromptEdit).
type promptEdit struct {
	Text   string // the project's own text, else the text that applies without one
	Custom bool
	From   string
	Tokens []agentprompt.Token
}

func init() {
	web.AddFuncs(template.FuncMap{"projects_bg": BackgroundCSS, "projects_cover": CoverCSS, "projects_hero": HeroCSS, "projects_pub_hero": PublicHeroCSS})

	web.Route("GET /{$}", home)
	web.Route("GET /ui/projects/list", func(c *web.Ctx) error { return renderList(c) })
	web.Route("GET /ui/projects/new", func(c *web.Ctx) error {
		if !authz.CanCreateProject(c.Env) {
			return ops.Forbidden()
		}
		return c.RenderBlock("projects_home.html", "projects-new", nil)
	})
	web.Route("POST /ui/projects", func(c *web.Ctx) error {
		out, err := c.Do("project.create")
		if err != nil {
			return err
		}
		c.Redirect("/projects/" + out.(Project).ID)
		return nil
	})
	web.Route("GET /projects/{id}", projectPage)
	web.Route("GET /ui/projects/{id}/tiles", projectTiles)
	web.Route("POST /ui/projects/{id}", func(c *web.Ctx) error {
		pid := c.R.PathValue("id")
		_ = c.R.ParseForm()
		if c.R.Form.Get("_labelIconCategoriesPresent") == "1" && c.R.Form.Get("inheritLabelIconCategories") != "true" {
			cats := c.R.Form["labelIconCategories"]
			if cats == nil {
				cats = []string{}
			}
			b, _ := json.Marshal(cats)
			c.R.Form.Set("labelIconCategories", string(b))
		}
		sec := sectionParam(c)
		if _, err := c.Do("project.update"); err != nil {
			if oe, ok := err.(*ops.Error); ok && sec == "sharing" && (oe.Status == 400 || oe.Status == 409 || oe.Status == 422) {
				d, lerr := loadSettingsSection(c, pid, "sharing")
				if lerr != nil {
					return lerr
				}
				d.Error = oe.Msg
				return c.RenderBlock("projects_settings.html", "projects_set_sharing", d)
			}
			return err
		}
		return renderSection(c, pid, sec, true)
	})
	web.Route("POST /ui/projects/{id}/public", func(c *web.Ctx) error {
		pid := c.R.PathValue("id")
		if _, err := c.Do("project.setPublic"); err != nil {
			if oe, ok := err.(*ops.Error); ok && (oe.Status == 400 || oe.Status == 409 || oe.Status == 422) {
				d, lerr := loadSettingsSection(c, pid, "sharing")
				if lerr != nil {
					return lerr
				}
				d.Error = oe.Msg
				return c.RenderBlock("projects_settings.html", "projects_set_sharing", d)
			}
			return err
		}
		return renderSection(c, pid, "sharing", true)
	})
	web.Route("POST /ui/projects/{id}/public/boards/{boardId}", func(c *web.Ctx) error {
		pid, bid := c.R.PathValue("id"), c.R.PathValue("boardId")
		if err := authz.RequireProject(c.Env, pid, authz.Manage); err != nil {
			return err
		}
		excluded := c.R.FormValue("publicExcluded") == "true"
		if _, err := ops.Typed[boards.Board](c.Env, "board.update", boards.BoardUpdateIn{ID: bid, PublicExcluded: &excluded}); err != nil {
			return err
		}
		if OnPublicRevoke != nil && excluded {
			// Refresh/disconnect isn't strictly required on opt-out because broadcaster polls,
			// but revoking on opt-out ensures zero race window for newly hidden boards.
			OnPublicRevoke(pid)
		}
		return renderSection(c, pid, "sharing", true)
	})
	web.Route("DELETE /ui/projects/{id}", func(c *web.Ctx) error {
		if _, err := c.Do("project.delete"); err != nil {
			return err
		}
		c.Redirect("/")
		return nil
	})
	web.Route("POST /ui/projects/{id}/favorite", func(c *web.Ctx) error { return favorite(c, "project.favorite") })
	web.Route("DELETE /ui/projects/{id}/favorite", func(c *web.Ctx) error { return favorite(c, "project.unfavorite") })
	web.Route("POST /ui/projects/templates/{id}/unpublish", func(c *web.Ctx) error {
		b, err := ops.Typed[boards.Board](c.Env, "board.template.publish", boards.TemplatePublishIn{ID: c.R.PathValue("id"), IsTemplate: false})
		if err != nil {
			return err
		}
		c.Toast(`Returned "` + b.Name + `" to a normal board`)
		return renderList(c)
	})

	// The settings are a page (like board settings); the old dialog URL now lands there.
	web.Route("GET /projects/{id}/settings", func(c *web.Ctx) error {
		d, err := loadSettings(c, c.R.PathValue("id"))
		if err != nil {
			return err
		}
		return c.Render("projects_settings.html", d)
	})
	web.Route("GET /ui/projects/{id}/settings", func(c *web.Ctx) error {
		if err := authz.RequireProject(c.Env, c.R.PathValue("id"), authz.Manage); err != nil {
			return err
		}
		c.Redirect("/projects/" + c.R.PathValue("id") + "/settings")
		return nil
	})
	web.Route("GET /ui/projects/{id}/settings/{tab}", func(c *web.Ctx) error {
		return renderSection(c, c.R.PathValue("id"), c.R.PathValue("tab"), false)
	})

	web.Route("POST /ui/projects/{id}/managers", func(c *web.Ctx) error {
		if _, err := c.Do("project.manager.add"); err != nil {
			return err
		}
		return renderSection(c, c.R.PathValue("id"), "managers", false)
	})
	web.Route("DELETE /ui/projects/{id}/managers/{managerId}", func(c *web.Ctx) error {
		if _, err := c.Do("project.manager.remove"); err != nil {
			return err
		}
		return renderSection(c, c.R.PathValue("id"), "managers", false)
	})

	web.Route("POST /ui/projects/{id}/background-images", func(c *web.Ctx) error {
		if _, err := c.Do("project.background.upload"); err != nil {
			return err
		}
		return renderSection(c, c.R.PathValue("id"), "background", false)
	})
	web.Route("DELETE /ui/projects/{id}/background-images/{imageId}", func(c *web.Ctx) error {
		if _, err := c.Do("project.background.delete"); err != nil {
			return err
		}
		return renderSection(c, c.R.PathValue("id"), "background", false)
	})
	web.Route("GET /projects/{id}/background-images/{imageId}/{variant}", func(c *web.Ctx) error {
		out, err := c.Do("project.background.file")
		if err != nil {
			return err
		}
		st := out.(*ops.Stream)
		if st.Reader != nil {
			defer st.Reader.Close()
		}
		cc := st.CacheControl
		if cc == "" {
			cc = "private, max-age=86400"
		}
		c.W.Header().Set("Cache-Control", cc)
		if st.ETag != "" {
			c.W.Header().Set("ETag", st.ETag)
			if (c.R.Method == http.MethodGet || c.R.Method == http.MethodHead) && pbgETagMatches(c.R.Header.Get("If-None-Match"), st.ETag) {
				c.W.WriteHeader(http.StatusNotModified)
				return nil
			}
		}
		c.W.Header().Set("Content-Type", st.ContentType)
		if st.Reader != nil {
			_, _ = io.Copy(c.W, st.Reader)
		} else {
			_, _ = c.W.Write(st.Data)
		}
		return nil
	})

	fieldsTab := func(op string) func(*web.Ctx) error {
		return func(c *web.Ctx) error {
			if op == "project.field.create" {
				// the options textarea/input is comma separated; the op wants a JSON array
				_ = c.R.ParseForm()
				var opts []string
				for _, o := range strings.Split(c.R.Form.Get("options"), ",") {
					if o = strings.TrimSpace(o); o != "" {
						opts = append(opts, o)
					}
				}
				b, _ := json.Marshal(opts)
				c.R.Form.Set("options", string(b))
			}
			if _, err := c.Do(op); err != nil {
				return err
			}
			pid := c.R.FormValue("pid")
			if pid == "" {
				pid = c.R.PathValue("id")
			}
			return renderSection(c, pid, "fields", false)
		}
	}
	web.Route("POST /ui/projects/{id}/fieldgroups", fieldsTab("project.fieldgroup.create"))
	web.Route("POST /ui/fieldgroups/{id}", fieldsTab("project.fieldgroup.update"))
	web.Route("DELETE /ui/fieldgroups/{id}", fieldsTab("project.fieldgroup.delete"))
	web.Route("POST /ui/fieldgroups/{id}/fields", fieldsTab("project.field.create"))
	web.Route("POST /ui/basefields/{id}", fieldsTab("project.field.update"))
	web.Route("DELETE /ui/basefields/{id}", fieldsTab("project.field.delete"))
}

func favorite(c *web.Ctx, op string) error {
	out, err := c.Do(op)
	if err != nil {
		return err
	}
	if c.R.URL.Query().Get("ctx") == "home" {
		return renderList(c)
	}
	return c.RenderBlock("projects_project.html", "projects-star-block", map[string]any{"P": out.(Project), "Ctx": "page"})
}

func userPrefs(c *web.Ctx) (view, order string) {
	_ = c.Env.DB.QueryRowContext(c.Env.Ctx, `SELECT COALESCE(default_home_view,''),COALESCE(default_projects_order,'') FROM users WHERE id=?`, c.Env.User.UserID).Scan(&view, &order)
	return
}

func buildHome(c *web.Ctx) (homeData, error) {
	param := func(k string) string {
		if v := c.R.URL.Query().Get(k); v != "" {
			return v
		}
		return c.R.FormValue(k)
	}
	view, order := userPrefs(c)
	if v := param("view"); v != "" {
		view = v
	}
	if o := param("order"); o != "" {
		order = o
	}
	if view != "gridProjects" {
		view = "groupedProjects"
	}
	switch order {
	case "alphabetically", "byCreationTime":
	default:
		order = "byDefault"
	}
	hc := authz.Home(c.Env)
	d := homeData{Search: param("search"), View: view, Order: order, Hidden: param("hidden") == "true", Caps: hc, CanCreate: hc.CanCreateProject}
	ps, err := List(c.Env, ListOpts{Search: d.Search, IncludeHidden: d.Hidden, Order: order, TopOnly: d.Search == ""})
	if err != nil {
		return d, err
	}
	tpls, err := boards.ListMemberTemplateBoards(c.Env, d.Search, d.Hidden, order)
	if err != nil {
		return d, err
	}
	for _, t := range tpls {
		ref := templateBoardRef{
			ID:            t.ID,
			Name:          t.Name,
			ProjectID:     t.ProjectID,
			ProjectName:   t.ProjectName,
			ProjectHidden: t.ProjectHidden,
			Visibility:    t.TemplateVisibility,
			Columns:       t.Columns,
			Cards:         t.Cards,
			CanManage:     t.CanManage,
		}
		switch t.TemplateVisibility {
		case "public":
			ref.VisibilityLabel = "Everyone"
		case "group":
			if t.GroupName != "" {
				ref.VisibilityLabel = t.GroupName
			} else {
				ref.VisibilityLabel = "Group"
			}
		default:
			ref.VisibilityLabel = "Only me"
		}
		if hexColor.MatchString(t.Color) {
			ref.Style = template.CSS("--board-color:" + t.Color)
		}
		d.Templates = append(d.Templates, ref)
	}
	var fav, mine, team []Project
	for _, p := range ps {
		switch {
		case p.IsFavorite:
			fav = append(fav, p)
		case p.CanManage:
			mine = append(mine, p)
		default:
			team = append(team, p)
		}
	}
	add := func(title string, p []Project) {
		if len(p) > 0 {
			d.Sections = append(d.Sections, section{title, p})
		}
	}
	if view == "gridProjects" {
		all := append(append(append([]Project{}, fav...), mine...), team...)
		if (d.Search == "" && len(all) > 0) || len(all) > 0 {
			add("", all)
		}
		return d, nil
	}
	add("Favorites", fav)
	add("My projects", mine)
	add("Team projects", team)
	return d, nil
}

func home(c *web.Ctx) error {
	d, err := buildHome(c)
	if err != nil {
		return err
	}
	return c.Render("projects_home.html", d)
}

func renderList(c *web.Ctx) error {
	d, err := buildHome(c)
	if err != nil {
		return err
	}
	return c.RenderBlock("projects_home.html", "projects-list", d)
}

func loadProjectPageData(c *web.Ctx, preserveOrder []string) (pageData, error) {
	p, err := Get(c.Env, c.R.PathValue("id"))
	if err != nil {
		return pageData{}, err
	}
	pc := authz.Project(c.Env, p.ID)
	d := pageData{P: p, Caps: pc, CanCreateBoard: pc.CanCreateBoard && ops.Get("board.create") != nil}
	pp, err := boards.ProjectStatsRolled(c.Env, p.ID)
	if err != nil {
		return pageData{}, err
	}
	now := time.Now()
	d.Pulse = newProjectPulse(pp, now)
	if p.IsContainer {
		return d, nil
	}
	// Read-only listing of the boards the caller can open (page-specific join).
	q := `SELECT b.id,b.name,COALESCE(b.color,'') FROM boards b WHERE b.project_id=? AND b.is_template=0`
	args := []any{p.ID}
	if !pc.CanManage {
		q += ` AND b.id IN (SELECT board_id FROM board_memberships WHERE user_id=? OR group_id IN (SELECT group_id FROM user_group_members WHERE user_id=?))`
		args = append(args, c.Env.User.UserID, c.Env.User.UserID)
	}
	rows, err := c.Env.DB.QueryContext(c.Env.Ctx, q+` ORDER BY b.position,b.id`, args...)
	if err != nil {
		return pageData{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var b boardRef
		var col string
		if err := rows.Scan(&b.ID, &b.Name, &col); err != nil {
			return pageData{}, err
		}
		if hexColor.MatchString(col) {
			b.Style = template.CSS("--board-color:" + col)
		}
		d.Boards = append(d.Boards, b)
	}
	if err := rows.Err(); err != nil {
		return pageData{}, err
	}
	rows.Close()
	// Statistics for every listed board in a constant number of queries, then the order: most recently active
	// first (no activity: board position), computed once on page load. Refreshes preserve the current order
	// so tiles never jump out from under the user.
	ids := make([]string, len(d.Boards))
	for i, b := range d.Boards {
		ids[i] = b.ID
	}
	st, err := boards.Stats(c.Env, ids)
	if err != nil {
		return pageData{}, err
	}
	movable := authz.CanMoveBoards(c.Env, ids)
	for i := range d.Boards {
		d.Boards[i].CanMove = movable[d.Boards[i].ID]
		if s, ok := st[d.Boards[i].ID]; ok {
			d.Boards[i].stats = s
			d.Boards[i].Tile = newTile(s, now)
		}
	}
	if len(preserveOrder) > 0 {
		rank := make(map[string]int, len(preserveOrder))
		for i, id := range preserveOrder {
			if id != "" {
				rank[id] = i
			}
		}
		sort.SliceStable(d.Boards, func(i, j int) bool {
			ri, oki := rank[d.Boards[i].ID]
			rj, okj := rank[d.Boards[j].ID]
			if oki && okj {
				return ri < rj
			}
			if oki != okj {
				return oki
			}
			return boards.ActivityLess(d.Boards[i].stats, d.Boards[j].stats)
		})
	} else {
		sort.SliceStable(d.Boards, func(i, j int) bool { return boards.ActivityLess(d.Boards[i].stats, d.Boards[j].stats) })
	}
	return d, nil
}

func projectPage(c *web.Ctx) error {
	d, err := loadProjectPageData(c, nil)
	if err != nil {
		return err
	}
	if c.Env.User != nil {
		if sec := auth.UserLiveToastSeconds(c.Env.Ctx, c.Env.DB, c.Env.User.UserID); sec > 0 {
			d.LiveDwellMs = sec * 1000
		}
	}
	return c.Render("projects_project.html", d)
}

func projectTiles(c *web.Ctx) error {
	var order []string
	if raw := strings.TrimSpace(c.R.URL.Query().Get("order")); raw != "" {
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				order = append(order, id)
			}
		}
	}
	d, err := loadProjectPageData(c, order)
	if err != nil {
		return err
	}
	return c.RenderBlock("projects_project.html", "projects-tiles-refresh", d)
}

var sections = []settingsSection{{"general", "General"}, {"background", "Background"}, {"icons", "Label icons"}, {"managers", "Managers"}, {"sharing", "Sharing"}, {"fields", "Custom fields"}, {"agents", "Agents"}, {"danger", "Danger zone"}}

// sectionParam is the section a UI mutation came from (_section, or the legacy tab field).
func sectionParam(c *web.Ctx) string {
	if s := c.R.FormValue("_section"); s != "" {
		return s
	}
	return c.R.FormValue("tab")
}

// loadSettings loads everything the settings page shows; managers only (others get 403 as before).
func loadSettings(c *web.Ctx, id string) (settingsData, error) {
	return loadSettingsSection(c, id, "")
}

// loadSettingsSection loads only the data required for the named section ("" loads every section for the full page).
func loadSettingsSection(c *web.Ctx, id, only string) (settingsData, error) {
	p, err := Get(c.Env, id)
	if err != nil {
		return settingsData{}, err
	}
	pc := authz.Project(c.Env, id)
	if !pc.CanView {
		return settingsData{}, ops.NotFound("project")
	}
	if !pc.CanManage {
		return settingsData{}, ops.Forbidden()
	}
	d := settingsData{P: p, Sections: sections, Active: "general", FieldTypes: FieldTypes, Caps: pc}
	if only == "" && c.R != nil {
		q := c.R.URL.Query().Get("section")
		for _, s := range sections {
			if s.ID == q {
				d.Active = q
			}
		}
	}
	if only == "" || only == "agents" {
		def, admin := notify.AgentPromptDefault(c.Env, agentprompt.ScopeProject)
		d.Prompt = promptEdit{Text: def, From: "Weave's built-in text", Tokens: agentprompt.Tokens(agentprompt.ScopeProject)}
		if admin {
			d.Prompt.From = "the admin default"
		}
		if p.ParentID != "" {
			if p.AgentPromptOverride {
				d.Prompt.Custom = true
				if p.AgentPrompt != "" {
					d.Prompt.Text = p.AgentPrompt
				}
			} else {
				if p.AgentPrompt != "" {
					d.Prompt.Text = p.AgentPrompt
					d.Prompt.From = "parent project " + p.AgentPromptSource
				} else if p.AgentPromptSource != "" {
					d.Prompt.From = d.Prompt.From + " (via " + p.AgentPromptSource + ")"
				}
			}
		} else if p.AgentPrompt != "" {
			d.Prompt.Text, d.Prompt.Custom = p.AgentPrompt, true
		}
	}
	if only == "" || only == "background" {
		for _, n := range GradientNames() {
			d.Gradients = append(d.Gradients, gradient{n, BackgroundCSS(Project{BackgroundType: "gradient", BackgroundGradient: n})})
		}
		if d.Images, err = ops.Typed[[]BackgroundImage](c.Env, "project.background.list", IDIn{id}); err != nil {
			return d, err
		}
	}
	if only == "" || only == "managers" {
		if d.Managers, err = ops.Typed[[]Manager](c.Env, "project.manager.list", IDIn{id}); err != nil {
			return d, err
		}
		// project.manager.remove: never the last manager; the owning manager only with CanRemoveOwnerManager.
		for i := range d.Managers {
			m := &d.Managers[i]
			m.CanRemove = len(d.Managers) > 1 && (!m.IsOwner || pc.CanRemoveOwnerManager)
		}
		// Manager candidates come from the caller's own directory (user.list: the same privacy rules as everywhere else,
		// e-mail addresses only for admins), minus people who cannot be managers and those who already are.
		if d.Candidates, err = managerCandidates(c.Env, d.Managers); err != nil {
			return d, err
		}
	}
	if only == "" || only == "sharing" {
		rows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT id, name, COALESCE(public_excluded,0) FROM boards WHERE project_id=? AND is_template=0 ORDER BY position, id`, id)
		if err != nil {
			return d, err
		}
		for rows.Next() {
			var sb sharingBoard
			if err := rows.Scan(&sb.ID, &sb.Name, &sb.PublicExcluded); err != nil {
				rows.Close()
				return d, err
			}
			d.SharingBoards = append(d.SharingBoards, sb)
		}
		rows.Close()
	}
	if only == "" || only == "fields" {
		if d.Groups, err = ops.Typed[[]BaseGroup](c.Env, "project.fieldgroup.list", IDIn{id}); err != nil {
			return d, err
		}
	}
	if only == "" || only == "icons" {
		enabled := make(map[string]bool, len(p.LabelIconCategories))
		for _, id := range p.LabelIconCategories {
			enabled[id] = true
		}
		for _, cat := range boards.LabelIconCategories {
			samples := cat.Items
			if len(samples) > 6 {
				samples = samples[:6]
			}
			d.IconCategories = append(d.IconCategories, iconCategoryRow{
				ID:          cat.ID,
				Title:       cat.Title,
				Description: cat.Description,
				Samples:     samples,
				Count:       len(cat.Items),
				Enabled:     enabled[cat.ID],
			})
		}
	}
	return d, nil
}

// managerCandidates lists the people the caller may add as project managers, from the user.list directory op.
func managerCandidates(e *ops.Env, managers []Manager) ([]candidate, error) {
	l, err := ops.Typed[auth.UserList](e, "user.list", auth.ListIn{})
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, m := range managers {
		have[m.UserID] = true
	}
	out := []candidate{}
	for _, u := range l.Items {
		if u == nil || have[u.ID] || u.IsDeactivated || !CanBeManager(u.Role, u.IsAgent) {
			continue
		}
		cd := candidate{ID: u.ID, Name: u.Name, Email: u.Email}
		if cd.Email == "" && u.Username != nil && *u.Username != "" {
			cd.Email = "@" + *u.Username
		}
		out = append(out, cd)
	}
	return out, nil
}

// renderSection re-renders one settings section after a change; done shows the "Saved" tick.
func renderSection(c *web.Ctx, id, section string, done bool) error {
	switch section {
	case "background", "icons", "managers", "sharing", "fields", "agents":
	default:
		section = "general"
	}
	d, err := loadSettingsSection(c, id, section)
	if err != nil {
		return err
	}
	d.Done = done
	return c.RenderBlock("projects_settings.html", "projects_set_"+section, d)
}

func pbgETagMatches(inm, etag string) bool {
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
