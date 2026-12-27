package projects

import (
	"database/sql"
	"encoding/json"
	"html/template"
	"regexp"
	"sort"
	"strings"

	"github.com/crueber/weave/internal/agentprompt"
	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

// Gradients is the allowed set of named Planka background presets, kept as stored
// data for compatibility (name -> legacy "from,to"). Weave renders every preset as a
// flat solid colour, see GradientSolids.
var Gradients = map[string]string{
	"old-lime": "#d4d47b,#7a9a3a", "ocean-dive": "#2a6f97,#61a5c2", "tzepesch-style": "#7b4b94,#e07a5f",
	"jungle-mesh": "#1b4332,#52b788", "strawberry-dust": "#ff758f,#ffb3c1", "purple-rose": "#6a4c93,#c77dff",
	"sun-scream": "#f9c74f,#f3722c", "warm-rust": "#b5651d,#e9c46a", "sky-change": "#4cc9f0,#4361ee",
	"green-eyes": "#2d6a4f,#95d5b2", "blue-xchange": "#0077b6,#90e0ef", "blood-orange": "#d00000,#faa307",
	"sour-peel": "#ffd60a,#7fb800", "green-ninja": "#0b3d0b,#38b000", "algae-green": "#1a936f,#88d498",
	"coral-reef": "#ff6b6b,#4ecdc4", "steel-grey": "#434343,#8b949e", "heat-waves": "#ff4e50,#f9d423",
	"velvet-lounge": "#5f0f40,#9a031e", "purple-rain": "#3c096c,#9d4edd", "blue-steel": "#274060,#5c7aa0",
	"blueish-curve": "#1d3557,#457b9d", "prism-light": "#a8dadc,#e0aaff", "green-mist": "#cce3de,#6b9080",
	"red-curtain": "#7d0a0a,#e63946",
}

// GradientSolids maps each preset to the single flat colour it renders as.
var GradientSolids = map[string]string{
	"old-lime": "#9aab4f", "ocean-dive": "#3f88ad", "tzepesch-style": "#a8639c",
	"jungle-mesh": "#2f7a5a", "strawberry-dust": "#f58da0", "purple-rose": "#9060b8",
	"sun-scream": "#f59e3a", "warm-rust": "#cf8a3a", "sky-change": "#3f7de8",
	"green-eyes": "#4f9a78", "blue-xchange": "#2a95cc", "blood-orange": "#e24a12",
	"sour-peel": "#a9c915", "green-ninja": "#238a12", "algae-green": "#47b283",
	"coral-reef": "#ff6b6b", "steel-grey": "#69727b", "heat-waves": "#f98a3c",
	"velvet-lounge": "#7d0f4a", "purple-rain": "#6a2aa8", "blue-steel": "#41608a",
	"blueish-curve": "#33597a", "prism-light": "#b9b2e6", "green-mist": "#8aae9f",
	"red-curtain": "#b5202c",
}

// GradientNames returns the sorted gradient names (for pickers).
func GradientNames() []string {
	n := make([]string, 0, len(Gradients))
	for k := range Gradients {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

var hexColor = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// Project is the API representation of a project.
type Project struct {
	ID                 string        `json:"id"`
	Name               string        `json:"name"`
	Description        string        `json:"description"`
	IsHidden           bool          `json:"isHidden"`
	UseProjectLabels   bool          `json:"useProjectLabels"`
	BackgroundType     string        `json:"backgroundType"` // "" | color | gradient | image
	BackgroundColor    string        `json:"backgroundColor"`
	BackgroundGradient string        `json:"backgroundGradient"`
	BackgroundImageID  string        `json:"backgroundImageId"`
	OwnerManagerID     string        `json:"ownerManagerId"`
	IsFavorite         bool          `json:"isFavorite"`
	ManagerUserIDs     []string      `json:"managerUserIds"`
	BoardCount         int           `json:"boardCount"`
	CanManage          bool          `json:"canManage"`
	BoardCreation      string        `json:"boardCreation" desc:"who may create boards in this project: owners (project managers only, the default) | members (also any project member)"`
	CanCreateBoard     bool          `json:"canCreateBoard" desc:"you may create boards in this project (per caller)"`
	AgentPrompt        string        `json:"agentPrompt,omitempty" desc:"this project's own text for the project agent prompt (plain text with {tokens}); absent = the admin default or the built-in text"`
	IsPublic           bool          `json:"isPublic" desc:"true when the project has an active public read-only link"`
	PublicToken        string        `json:"publicToken,omitempty" desc:"secret capability token for /public/projects/{token} (project managers only)"`
	PublicSlug         string        `json:"publicSlug,omitempty" desc:"optional vanity slug for /p/{slug} (active only while isPublic is true)"`
	PublicLevel        string        `json:"publicLevel,omitempty" desc:"summary (titles, labels, due/closed, covers) | full (complete read-only cards)"`
	PublicLiveActivity bool          `json:"publicLiveActivity" desc:"true when live activity updates are enabled on the public project page"`
	ParentID                  string        `json:"parentId,omitempty" desc:"parent project id; absent for a top-level project, and when you cannot open the parent"`
	Ancestors                 []authz.Crumb `json:"ancestors,omitempty" desc:"the parents you can open, outermost first (parents you cannot open are left out; project.get only)"`
	IsContainer               bool          `json:"isContainer,omitempty" desc:"true when you can open this project only as a container holding visible sub-projects (its own boards, description and settings are hidden)"`
	UseProjectLabelsOverride  bool          `json:"useProjectLabelsOverride,omitempty" desc:"true when this project explicitly overrides project-wide labels rather than inheriting"`
	UseProjectLabelsInherited bool          `json:"useProjectLabelsInherited,omitempty" desc:"true when project-wide labels is currently inherited from an ancestor project"`
	UseProjectLabelsSource    string        `json:"useProjectLabelsSource,omitempty" desc:"name of the ancestor project providing project-wide labels when inherited"`
	BackgroundOverride        bool          `json:"backgroundOverride,omitempty" desc:"true when this project explicitly overrides its background rather than inheriting"`
	BackgroundInherited       bool          `json:"backgroundInherited,omitempty" desc:"true when the current background is inherited from an ancestor project"`
	BackgroundSource          string        `json:"backgroundSource,omitempty" desc:"name of the ancestor project providing the background when inheriting"`
	AgentPromptOverride            bool          `json:"agentPromptOverride,omitempty" desc:"true when this project explicitly overrides the project agent prompt rather than inheriting"`
	AgentPromptInherited           bool          `json:"agentPromptInherited,omitempty" desc:"true when the active custom agent prompt is inherited from an ancestor project"`
	AgentPromptSource              string        `json:"agentPromptSource,omitempty" desc:"name of the ancestor project providing the agent prompt when inheriting"`
	LabelIconCategories            []string      `json:"labelIconCategories,omitempty" desc:"enabled label icon category slugs in pickers for boards in this project"`
	LabelIconCategoriesOverride    bool          `json:"labelIconCategoriesOverride,omitempty" desc:"true when this project explicitly overrides label icon categories rather than inheriting"`
	LabelIconCategoriesInherited   bool          `json:"labelIconCategoriesInherited,omitempty" desc:"true when label icon categories are inherited from an ancestor project"`
	LabelIconCategoriesSource      string        `json:"labelIconCategoriesSource,omitempty" desc:"name of the ancestor project providing label icon categories when inherited"`
	PublicInboxRules               string        `json:"publicInboxRules,omitempty" desc:"default markdown submission rules inherited by boards in this project when their public inbox is enabled"`
	PublicInboxRulesOverride       bool          `json:"publicInboxRulesOverride,omitempty" desc:"true when this project explicitly overrides public inbox rules rather than inheriting"`
	PublicInboxRulesInherited      bool          `json:"publicInboxRulesInherited,omitempty" desc:"true when public inbox rules are inherited from an ancestor project"`
	PublicInboxRulesSource         string        `json:"publicInboxRulesSource,omitempty" desc:"name of the ancestor project providing public inbox rules when inherited"`
	PublicInboxCooldownSec         int           `json:"publicInboxCooldownSec,omitempty" desc:"default per-IP cooldown in seconds (default 30) inherited by boards' public inbox"`
	PublicInboxCooldownOverride    bool          `json:"publicInboxCooldownOverride,omitempty" desc:"true when this project explicitly overrides public inbox cooldown rather than inheriting"`
	PublicInboxCooldownInherited   bool          `json:"publicInboxCooldownInherited,omitempty" desc:"true when public inbox cooldown is inherited from an ancestor project"`
	PublicInboxCooldownSource      string        `json:"publicInboxCooldownSource,omitempty" desc:"name of the ancestor project providing public inbox cooldown when inherited"`
	PublicInboxHourlyLimit         int           `json:"publicInboxHourlyLimit,omitempty" desc:"default per-IP max submissions per hour (default 5) inherited by boards' public inbox"`
	PublicInboxHourlyOverride      bool          `json:"publicInboxHourlyOverride,omitempty" desc:"true when this project explicitly overrides public inbox hourly limit rather than inheriting"`
	PublicInboxHourlyInherited     bool          `json:"publicInboxHourlyInherited,omitempty" desc:"true when public inbox hourly limit is inherited from an ancestor project"`
	PublicInboxHourlySource        string        `json:"publicInboxHourlySource,omitempty" desc:"name of the ancestor project providing public inbox hourly limit when inherited"`
	CreatedAt                      string        `json:"createdAt"`
	UpdatedAt                      string        `json:"updatedAt"`
}

// BackgroundCSS renders the inline style for a project's background.
func BackgroundCSS(p Project) template.CSS {
	switch p.BackgroundType {
	case "color":
		if hexColor.MatchString(p.BackgroundColor) {
			return template.CSS("background:" + p.BackgroundColor)
		}
	case "gradient":
		if _, ok := Gradients[p.BackgroundGradient]; ok {
			return template.CSS("background:" + GradientSolids[p.BackgroundGradient])
		}
	case "image":
		if isID(p.BackgroundImageID) && isID(p.ID) {
			return template.CSS("background:center/cover url(/projects/" + p.ID + "/background-images/" + p.BackgroundImageID + "/thumbnail)")
		}
	}
	return ""
}

// FlatColor is the one flat colour of a colour / gradient background ("" for images and no background).
func FlatColor(p Project) string {
	switch p.BackgroundType {
	case "color":
		if hexColor.MatchString(p.BackgroundColor) {
			return p.BackgroundColor
		}
	case "gradient":
		if _, ok := Gradients[p.BackgroundGradient]; ok {
			return GradientSolids[p.BackgroundGradient]
		}
	}
	return ""
}

// HeroCSS renders the inline style for the project page banner. An image uses the full-size original
// (the 480px thumbnail would blur across the banner) and never repeats; the banner itself is filled edge
// to edge by CSS (.projects-hero-band). A flat colour is NOT painted as a full-saturation fill (large
// area rule): it is exposed as --hero-color and CSS draws a faint tint plus a 4px full-colour band.
func HeroCSS(p Project) template.CSS {
	if p.BackgroundType == "image" && isID(p.BackgroundImageID) && isID(p.ID) {
		return template.CSS("background:center/cover no-repeat url(/projects/" + p.ID + "/background-images/" + p.BackgroundImageID + "/original)")
	}
	if c := FlatColor(p); c != "" {
		return template.CSS("--hero-color:" + c)
	}
	return ""
}

// CoverCSS renders the inline style for the cover strip of a project tile on the home page: the thumbnail
// for images, --hero-color (tint + bar by CSS) for flat colours.
func CoverCSS(p Project) template.CSS {
	if c := FlatColor(p); c != "" {
		return template.CSS("--hero-color:" + c)
	}
	return BackgroundCSS(p)
}

var idRe = regexp.MustCompile(`^[0-9a-f]+$`)

func isID(s string) bool { return s != "" && idRe.MatchString(s) }

const projCols = `p.id,p.name,COALESCE(p.description,''),p.is_hidden,p.use_project_labels,COALESCE(p.background_type,''),
 COALESCE(p.background_color,''),COALESCE(p.background_gradient,''),COALESCE(p.background_image_id,''),COALESCE(p.owner_manager_id,''),
 EXISTS(SELECT 1 FROM project_favorites f WHERE f.project_id=p.id AND f.user_id=?),
 COALESCE((SELECT group_concat(user_id) FROM project_managers m WHERE m.project_id=p.id),''),
 (SELECT COUNT(*) FROM boards b WHERE b.project_id=p.id AND b.is_template=0),COALESCE(p.agent_prompt,''),p.board_creation,
 COALESCE(p.is_public,0),COALESCE(p.public_token,''),COALESCE(p.public_slug,''),COALESCE(p.public_level,'summary'),COALESCE(p.public_live_activity,1),
 p.created_at,COALESCE(p.updated_at,''),COALESCE(p.parent_id,'')`

func scanProject(sc interface{ Scan(...any) error }) (Project, error) {
	var p Project
	var mgrs string
	err := sc.Scan(&p.ID, &p.Name, &p.Description, &p.IsHidden, &p.UseProjectLabels, &p.BackgroundType, &p.BackgroundColor,
		&p.BackgroundGradient, &p.BackgroundImageID, &p.OwnerManagerID, &p.IsFavorite, &mgrs, &p.BoardCount, &p.AgentPrompt, &p.BoardCreation,
		&p.IsPublic, &p.PublicToken, &p.PublicSlug, &p.PublicLevel, &p.PublicLiveActivity, &p.CreatedAt, &p.UpdatedAt, &p.ParentID)
	p.ManagerUserIDs = []string{}
	if mgrs != "" {
		p.ManagerUserIDs = strings.Split(mgrs, ",")
	}
	if p.PublicLevel == "" {
		p.PublicLevel = "summary"
	}
	return p, err
}

func uid(e *ops.Env) string {
	if e.User == nil {
		return ""
	}
	return e.User.UserID
}

// IsManager reports whether the caller is a manager of the project.
func IsManager(e *ops.Env, projectID string) bool {
	return authz.ProjectLevel(e, projectID) >= authz.Manage
}

// Get returns a project the caller may open as a member or container (not_found otherwise).
func Get(e *ops.Env, id string) (Project, error) {
	l := authz.ProjectLevel(e, id)
	isContainer := l == authz.None && authz.HasVisibleDescendant(e, id)
	if l == authz.None && !isContainer {
		return Project{}, ops.NotFound("project")
	}
	p, err := scanProject(e.DB.QueryRowContext(e.Ctx, `SELECT `+projCols+` FROM projects p WHERE p.id=?`, uid(e), id))
	if err != nil {
		return p, ops.NotFound("project")
	}
	anc := authz.VisibleAncestors(e, id)
	if isContainer {
		redactContainer(&p, anc)
		if p.ParentID != "" && !authz.CanOpenProject(e, p.ParentID) {
			p.ParentID = ""
		}
		return p, nil
	}
	p.CanManage = l >= authz.Manage
	p.CanCreateBoard = authz.CanCreateBoardWith(e, l, p.BoardCreation)
	if !p.CanManage {
		p.PublicToken = ""
	}
	p.ParentID = authz.ParentVisible(e, id)
	p.Ancestors = anc
	applyInheritance(e, &p)
	return p, nil
}

func redactContainer(p *Project, anc []authz.Crumb) {
	p.IsContainer = true
	p.Description = ""
	p.IsHidden = false
	p.UseProjectLabels = false
	p.BackgroundType = ""
	p.BackgroundColor = ""
	p.BackgroundGradient = ""
	p.BackgroundImageID = ""
	p.OwnerManagerID = ""
	p.IsFavorite = false
	p.ManagerUserIDs = []string{}
	p.BoardCount = 0
	p.CanManage = false
	p.BoardCreation = ""
	p.CanCreateBoard = false
	p.AgentPrompt = ""
	p.IsPublic = false
	p.PublicToken = ""
	p.PublicSlug = ""
	p.PublicLevel = ""
	p.PublicLiveActivity = false
	p.UseProjectLabelsOverride = false
	p.UseProjectLabelsInherited = false
	p.UseProjectLabelsSource = ""
	p.BackgroundOverride = false
	p.BackgroundInherited = false
	p.BackgroundSource = ""
	p.AgentPromptOverride = false
	p.AgentPromptInherited = false
	p.AgentPromptSource = ""
	p.LabelIconCategories = nil
	p.LabelIconCategoriesOverride = false
	p.LabelIconCategoriesInherited = false
	p.LabelIconCategoriesSource = ""
	p.PublicInboxRules = ""
	p.PublicInboxRulesOverride = false
	p.PublicInboxRulesInherited = false
	p.PublicInboxRulesSource = ""
	p.PublicInboxCooldownSec = 0
	p.PublicInboxCooldownOverride = false
	p.PublicInboxCooldownInherited = false
	p.PublicInboxCooldownSource = ""
	p.PublicInboxHourlyLimit = 0
	p.PublicInboxHourlyOverride = false
	p.PublicInboxHourlyInherited = false
	p.PublicInboxHourlySource = ""
	p.Ancestors = anc
}

func applyInheritance(e *ops.Env, p *Project) {
	lbl := db.EffectiveUseProjectLabels(e.Ctx, e.DB, p.ID)
	p.UseProjectLabels = lbl.Value
	p.UseProjectLabelsOverride = lbl.Override
	p.UseProjectLabelsInherited = lbl.Inherited
	if lbl.Inherited {
		p.UseProjectLabelsSource = lbl.SourceName
	}
	bg := db.EffectiveBackgroundOf(e.Ctx, e.DB, p.ID)
	p.BackgroundType = bg.Type
	p.BackgroundColor = bg.Color
	p.BackgroundGradient = bg.Gradient
	p.BackgroundImageID = bg.ImageID
	p.BackgroundOverride = bg.Override
	p.BackgroundInherited = bg.Inherited
	if !bg.Override && bg.SourceID != "" && bg.SourceID != p.ID {
		p.BackgroundSource = bg.SourceName
	}
	pr := db.EffectiveAgentPrompt(e.Ctx, e.DB, p.ID)
	p.AgentPrompt = pr.Prompt
	p.AgentPromptOverride = pr.Override
	p.AgentPromptInherited = pr.Inherited
	if !pr.Override && pr.SourceID != "" && pr.SourceID != p.ID {
		p.AgentPromptSource = pr.SourceName
	}
	ico := db.EffectiveLabelIconCategories(e.Ctx, e.DB, p.ID, boards.AllLabelIconCategoryIDs())
	p.LabelIconCategories = ico.Values
	p.LabelIconCategoriesOverride = ico.Override
	p.LabelIconCategoriesInherited = ico.Inherited
	if !ico.Override && ico.SourceID != "" && ico.SourceID != p.ID {
		p.LabelIconCategoriesSource = ico.SourceName
	}
	pir := db.EffectivePublicInboxRules(e.Ctx, e.DB, p.ID)
	p.PublicInboxRules = pir.Value
	p.PublicInboxRulesOverride = pir.Override
	p.PublicInboxRulesInherited = pir.Inherited
	if !pir.Override && pir.SourceID != "" && pir.SourceID != p.ID {
		p.PublicInboxRulesSource = pir.SourceName
	}
	pic := db.EffectivePublicInboxCooldown(e.Ctx, e.DB, p.ID)
	p.PublicInboxCooldownSec = pic.Value
	p.PublicInboxCooldownOverride = pic.Override
	p.PublicInboxCooldownInherited = pic.Inherited
	if !pic.Override && pic.SourceID != "" && pic.SourceID != p.ID {
		p.PublicInboxCooldownSource = pic.SourceName
	}
	pih := db.EffectivePublicInboxHourlyLimit(e.Ctx, e.DB, p.ID)
	p.PublicInboxHourlyLimit = pih.Value
	p.PublicInboxHourlyOverride = pih.Override
	p.PublicInboxHourlyInherited = pih.Inherited
	if !pih.Override && pih.SourceID != "" && pih.SourceID != p.ID {
		p.PublicInboxHourlySource = pih.SourceName
	}
}

// ListOpts filters List.
type ListOpts struct {
	Search        string
	IncludeHidden bool
	Order         string // byDefault | alphabetically | byCreationTime
	// TopOnly applies the home-page rule: a project is listed when it is top level OR the caller cannot open its parent
	// (so a child under a hidden parent is never unreachable); the others show inside their parent's page.
	TopOnly bool
}

// List returns projects visible to the caller.
func List(e *ops.Env, o ListOpts) ([]Project, error) {
	if e.User == nil {
		return nil, ops.Unauthorized()
	}
	// Collect the projects the caller directly views, plus any read-only container ancestors needed to reach them.
	directCond := `(p.id IN (SELECT project_id FROM project_managers WHERE user_id=?) OR p.id IN (
		SELECT b.project_id FROM boards b JOIN board_memberships m ON m.board_id=b.id WHERE m.user_id=? OR
		m.group_id IN (SELECT group_id FROM user_group_members WHERE user_id=?)))`
	directArgs := []any{e.User.UserID, e.User.UserID, e.User.UserID}
	hiddenCond := ""
	if !o.IncludeHidden {
		hiddenCond = ` AND p.is_hidden=0`
	}
	drows, err := e.DB.QueryContext(e.Ctx, `SELECT p.id FROM projects p WHERE `+directCond+hiddenCond, directArgs...)
	if err != nil {
		return nil, err
	}
	var directIDs []string
	for drows.Next() {
		var id string
		if drows.Scan(&id) == nil {
			directIDs = append(directIDs, id)
		}
	}
	if err := drows.Err(); err != nil {
		drows.Close()
		return nil, err
	}
	drows.Close()

	containerSet := authz.ContainerAncestors(e, directIDs)
	containerIDs := make([]string, 0, len(containerSet))
	for cid := range containerSet {
		containerIDs = append(containerIDs, cid)
	}

	q := `SELECT ` + projCols + ` FROM projects p WHERE 1=1`
	args := []any{uid(e)}
	if len(containerIDs) > 0 {
		ph := "?" + strings.Repeat(",?", len(containerIDs)-1)
		q += ` AND ((` + directCond + hiddenCond + `) OR p.id IN (` + ph + `))`
		args = append(args, directArgs...)
		for _, cid := range containerIDs {
			args = append(args, cid)
		}
	} else {
		q += ` AND ` + directCond + hiddenCond
		args = append(args, directArgs...)
	}
	if s := strings.TrimSpace(o.Search); s != "" {
		q += ` AND p.name LIKE ? ESCAPE '\'`
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)+"%")
	}
	switch o.Order {
	case "alphabetically":
		q += ` ORDER BY p.name COLLATE NOCASE, p.id`
	case "byCreationTime":
		q += ` ORDER BY p.created_at DESC, p.id DESC`
	default:
		q += ` ORDER BY p.created_at, p.id`
	}
	rows, err := e.DB.QueryContext(e.Ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	ids := make([]string, len(out))
	openable := make(map[string]bool, len(out))
	for i := range out {
		ids[i] = out[i].ID
		openable[out[i].ID] = true
	}
	lv := authz.ProjectLevels(e, ids)
	kept := out[:0]
	for i := range out {
		l := lv[out[i].ID]
		if l == authz.None {
			if !containerSet[out[i].ID] {
				continue
			}
			redactContainer(&out[i], nil)
			if out[i].ParentID != "" && !openable[out[i].ParentID] && !authz.CanOpenProject(e, out[i].ParentID) {
				out[i].ParentID = ""
			}
			if o.TopOnly && out[i].ParentID != "" {
				continue
			}
			kept = append(kept, out[i])
			continue
		}
		out[i].CanManage = l >= authz.Manage
		out[i].CanCreateBoard = authz.CanCreateBoardWith(e, l, out[i].BoardCreation)
		if !out[i].CanManage {
			out[i].PublicToken = ""
		}
		if out[i].ParentID != "" && !openable[out[i].ParentID] && !authz.CanOpenProject(e, out[i].ParentID) {
			out[i].ParentID = "" // an id the caller cannot open is not disclosed
		}
		if o.TopOnly && out[i].ParentID != "" {
			continue
		}
		applyInheritance(e, &out[i])
		kept = append(kept, out[i])
	}
	return kept, nil
}

// EventView returns a copy of p safe for realtime and event payloads (never includes the secret publicToken).
func (p Project) EventView() Project {
	p.PublicToken = ""
	// the actor's view of the tree is not for the room: other subscribers may not be able to open the parents
	p.ParentID, p.Ancestors = "", nil
	p.UseProjectLabelsSource, p.BackgroundSource, p.AgentPromptSource, p.LabelIconCategoriesSource = "", "", "", ""
	p.PublicInboxRulesSource, p.PublicInboxCooldownSource, p.PublicInboxHourlySource = "", "", ""
	return p
}

func publish(e *ops.Env, name, projectID string, data any) {
	switch v := data.(type) {
	case Project:
		data = v.EventView()
	case *Project:
		if v != nil {
			ev := v.EventView()
			data = ev
		}
	}
	e.Hub.Publish(realtime.Event{Name: name, Room: "project:" + projectID, Data: data})
}

// ---- inputs/outputs ----

type IDIn struct {
	ID string `path:"id" desc:"Project id"`
}

type ListIn struct {
	Search string `query:"search" desc:"Filter by name substring"`
	Hidden bool   `query:"hidden" desc:"Include hidden projects"`
	Order  string `query:"order" desc:"byDefault | alphabetically | byCreationTime (default: your preference)"`
}

type CreateIn struct {
	Name        string `json:"name" required:"true" desc:"Project name (max 128)"`
	Description string `json:"description" desc:"Description (max 1024)"`
	ParentID    string `json:"parentId" desc:"Create it inside this project (you must manage it); omit for a top-level project. Nesting is limited (WEAVE_MAX_PROJECT_DEPTH, default 3 levels)"`
}

type UpdateIn struct {
	ID                      string  `path:"id" desc:"Project id"`
	Name                    *string `json:"name" desc:"Project name (max 128)"`
	Description             *string `json:"description" desc:"Description (max 1024); empty clears"`
	IsHidden                *bool   `json:"isHidden" desc:"Hide from the home page"`
	UseProjectLabels        *bool   `json:"useProjectLabels" desc:"Share one label set across all boards of the project"`
	InheritUseProjectLabels *bool   `json:"inheritUseProjectLabels" desc:"Reset project-wide labels back to inheriting from the parent project (sub-projects only)"`
	BackgroundType          *string `json:"backgroundType" desc:"color | gradient | image | empty to clear"`
	BackgroundColor         *string `json:"backgroundColor" desc:"Hex colour like #1d6fa5 (type color)"`
	BackgroundGradient      *string `json:"backgroundGradient" desc:"Named gradient (type gradient), e.g. ocean-dive"`
	BackgroundImageID       *string `json:"backgroundImageId" desc:"Uploaded background image id (type image)"`
	InheritBackground       *bool   `json:"inheritBackground" desc:"Reset background back to inheriting from the parent project (sub-projects only)"`
	BoardCreation           *string `json:"boardCreation" desc:"Who may create boards: owners (project managers only, the default) | members (also anyone with access to a board of the project; they become the new board's owner)"`
	AgentPrompt                *string   `json:"agentPrompt" desc:"This project's text for the project agent prompt, plain text with {tokens} such as {project_name} {boards} {connect} {questionnaire} (max 20000 characters); empty string, or text equal to the default, goes back to the admin default"`
	InheritAgentPrompt         *bool     `json:"inheritAgentPrompt" desc:"Reset agent prompt back to inheriting from the parent project (sub-projects only)"`
	LabelIconCategories        *[]string `json:"labelIconCategories" desc:"Enabled monochrome label icon categories in pickers for boards in this project (builtin, arrows, geometric, weather, card-suits, music, religious, dice, zodiac, math)"`
	InheritLabelIconCategories *bool     `json:"inheritLabelIconCategories" desc:"Reset label icon categories back to inheriting from the parent project (sub-projects only)"`
	PublicInboxRules           *string   `json:"publicInboxRules" desc:"Default public inbox submission rules (markdown, max 4000 chars); empty clears on top-level projects or overrides empty on sub-projects"`
	InheritPublicInboxRules    *bool     `json:"inheritPublicInboxRules" desc:"Reset public inbox rules back to inheriting from the parent project (sub-projects only)"`
	PublicInboxCooldownSec     *int      `json:"publicInboxCooldownSec" desc:"Default per-IP cooldown in seconds for public inbox submissions (5..3600)"`
	InheritPublicInboxCooldown *bool     `json:"inheritPublicInboxCooldown" desc:"Reset public inbox cooldown back to inheriting from the parent project (sub-projects only)"`
	PublicInboxHourlyLimit     *int      `json:"publicInboxHourlyLimit" desc:"Default per-IP hourly limit for public inbox submissions (1..120)"`
	InheritPublicInboxHourly   *bool     `json:"inheritPublicInboxHourly" desc:"Reset public inbox hourly limit back to inheriting from the parent project (sub-projects only)"`
}

type DeleteIn struct {
	ID           string `path:"id" desc:"Project id"`
	WithChildren bool   `query:"withChildren" desc:"also delete the sub-projects you manage (and theirs, while you manage every step down); the default moves all sub-projects up to this project's parent"`
}

type DeleteOut struct {
	ID string `json:"id"`
}

func init() {
	ops.Register(ops.Op{Name: "project.list", Summary: "List projects visible to you", Method: "GET", Path: "/projects",
		UI: "GET /"}, func(e *ops.Env, in ListIn) ([]Project, error) {
		order := in.Order
		if order == "" {
			_ = e.DB.QueryRowContext(e.Ctx, `SELECT default_projects_order FROM users WHERE id=?`, uid(e)).Scan(&order)
		}
		return List(e, ListOpts{Search: in.Search, IncludeHidden: in.Hidden, Order: order})
	})

	ops.Register(ops.Op{Name: "project.get", Summary: "Get a project", Method: "GET", Path: "/projects/{id}",
		UI: "GET /projects/{id}"}, func(e *ops.Env, in IDIn) (Project, error) { return Get(e, in.ID) })

	ops.Register(ops.Op{Name: "project.create", Summary: "Create a project (you become its manager). Any signed-in admin or boardUser may; workers, guests and agent accounts may not", Method: "POST", Path: "/projects",
		UI: "POST /ui/projects"}, func(e *ops.Env, in CreateIn) (Project, error) {
		if !authz.CanCreateProject(e) {
			return Project{}, ops.Forbidden()
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return Project{}, ops.Invalid("name is required (max 128 characters)")
		}
		if err := ops.CheckLen("name", name, 128); err != nil {
			return Project{}, err
		}
		if err := ops.CheckLen("description", in.Description, 1024); err != nil {
			return Project{}, err
		}
		if in.ParentID != "" {
			if err := authz.RequireProject(e, in.ParentID, authz.Manage); err != nil {
				return Project{}, err
			}
		}
		id, mid, now := db.NewID(), db.NewID(), db.Now()
		err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			if err := checkParent(tx, "", in.ParentID); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO projects(id,name,description,owner_manager_id,parent_id,created_at) VALUES(?,?,?,?,?,?)`,
				id, name, nullStr(in.Description), mid, nullStr(in.ParentID), now); err != nil {
				return err
			}
			_, err := tx.Exec(`INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES(?,?,?,?)`, mid, id, e.User.UserID, now)
			return err
		})
		if err != nil {
			return Project{}, err
		}
		p, _ := Get(e, id)
		ev := p.EventView()
		publish(e, "project.created", id, ev)
		e.Hub.Publish(realtime.Event{Name: "project.created", Room: "user:" + e.User.UserID, Data: ev})
		if in.ParentID != "" && e.Hub != nil {
			e.Hub.Publish(realtime.Event{Name: "project.children.changed", Room: "project:" + in.ParentID, Data: map[string]any{}})
		}
		return p, nil
	})

	ops.Register(ops.Op{Name: "project.update", Summary: "Update a project (name, description, hidden, labels toggle, who may create boards, background, agent prompt text, public inbox defaults)", Method: "PATCH", Path: "/projects/{id}",
		UI: "POST /ui/projects/{id}"}, updateProject)

	ops.Register(ops.Op{Name: "project.delete", Summary: "Delete a project and everything in it. Its sub-projects move up to its parent unless withChildren deletes the ones you manage", Method: "DELETE", Path: "/projects/{id}",
		UI: "DELETE /ui/projects/{id}"}, deleteProject)

	ops.Register(ops.Op{Name: "project.favorite", Summary: "Mark a project as your favorite", Method: "POST", Path: "/projects/{id}/favorite",
		UI: "POST /ui/projects/{id}/favorite"}, func(e *ops.Env, in IDIn) (Project, error) { return setFavorite(e, in.ID, true) })
	ops.Register(ops.Op{Name: "project.unfavorite", Summary: "Remove a project from your favorites", Method: "DELETE", Path: "/projects/{id}/favorite",
		UI: "DELETE /ui/projects/{id}/favorite"}, func(e *ops.Env, in IDIn) (Project, error) { return setFavorite(e, in.ID, false) })
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func setFavorite(e *ops.Env, id string, on bool) (Project, error) {
	if err := authz.RequireProject(e, id, authz.View); err != nil {
		return Project{}, err
	}
	var err error
	if on {
		_, err = e.DB.ExecContext(e.Ctx, `INSERT OR IGNORE INTO project_favorites(project_id,user_id) VALUES(?,?)`, id, e.User.UserID)
	} else {
		_, err = e.DB.ExecContext(e.Ctx, `DELETE FROM project_favorites WHERE project_id=? AND user_id=?`, id, e.User.UserID)
	}
	if err != nil {
		return Project{}, err
	}
	p, err := Get(e, id)
	if err == nil {
		e.Hub.Publish(realtime.Event{Name: "project.updated", Room: "user:" + e.User.UserID, Data: p.EventView()})
	}
	return p, err
}

func updateProject(e *ops.Env, in UpdateIn) (Project, error) {
	if err := authz.RequireProject(e, in.ID, authz.Manage); err != nil {
		return Project{}, err
	}
	var newName string
	if in.Name != nil {
		newName = strings.TrimSpace(*in.Name)
		if newName == "" {
			return Project{}, ops.Invalid("name is required (max 128 characters)")
		}
		if err := ops.CheckLen("name", newName, 128); err != nil {
			return Project{}, err
		}
	}
	if in.Description != nil {
		if err := ops.CheckLen("description", *in.Description, 1024); err != nil {
			return Project{}, err
		}
	}
	if in.BackgroundColor != nil && *in.BackgroundColor != "" && !hexColor.MatchString(*in.BackgroundColor) {
		return Project{}, ops.Invalid("backgroundColor must be a hex colour like #1d6fa5")
	}
	if in.BackgroundGradient != nil && *in.BackgroundGradient != "" {
		if _, ok := Gradients[*in.BackgroundGradient]; !ok {
			return Project{}, ops.Invalid("unknown gradient " + *in.BackgroundGradient)
		}
	}
	var newPrompt string
	if in.AgentPrompt != nil {
		def, _ := notify.AgentPromptDefault(e, agentprompt.ScopeProject)
		txt, err := agentprompt.Normalize(*in.AgentPrompt, def)
		if err != nil {
			return Project{}, ops.Invalid("agentPrompt: " + err.Error())
		}
		newPrompt = txt
	}
	if in.BoardCreation != nil {
		switch *in.BoardCreation {
		case authz.BoardCreationOwners, authz.BoardCreationMembers:
		default:
			return Project{}, ops.Invalid("boardCreation must be owners or members")
		}
	}
	if in.BackgroundType != nil {
		switch *in.BackgroundType {
		case "", "color", "gradient", "image":
		default:
			return Project{}, ops.Invalid("backgroundType must be color, gradient, image or empty")
		}
	}
	var newIcoJSON string
	if in.LabelIconCategories != nil {
		cats, err := boards.NormalizeLabelIconCategories(*in.LabelIconCategories)
		if err != nil {
			return Project{}, err
		}
		b, _ := json.Marshal(cats)
		newIcoJSON = string(b)
	}
	var newPIRules string
	if in.PublicInboxRules != nil {
		newPIRules = strings.TrimSpace(*in.PublicInboxRules)
		if err := ops.CheckLen("publicInboxRules", newPIRules, 4000); err != nil {
			return Project{}, err
		}
	}
	if in.PublicInboxCooldownSec != nil && (*in.PublicInboxCooldownSec < 5 || *in.PublicInboxCooldownSec > 3600) {
		return Project{}, ops.Invalid("publicInboxCooldownSec must be between 5 and 3600")
	}
	if in.PublicInboxHourlyLimit != nil && (*in.PublicInboxHourlyLimit < 1 || *in.PublicInboxHourlyLimit > 120) {
		return Project{}, ops.Invalid("publicInboxHourlyLimit must be between 1 and 120")
	}
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		var cur Project
		var lblOvr, bgOvr, promptOvr, icoOvr, pirOvr, picOvr, pihOvr bool
		var icoJSON, pirVal string
		var picVal, pihVal sql.NullInt64
		var parentID string
		err := tx.QueryRowContext(e.Ctx, `SELECT name,COALESCE(description,''),is_hidden,use_project_labels,COALESCE(use_project_labels_override,0),COALESCE(background_type,''),
			COALESCE(background_color,''),COALESCE(background_gradient,''),COALESCE(background_image_id,''),COALESCE(background_override,0),COALESCE(agent_prompt,''),COALESCE(agent_prompt_override,0),board_creation,COALESCE(parent_id,''),
			COALESCE(label_icon_categories,''),COALESCE(label_icon_categories_override,0),
			COALESCE(public_inbox_rules,''),COALESCE(public_inbox_rules_override,0),public_inbox_cooldown_sec,COALESCE(public_inbox_cooldown_override,0),public_inbox_hourly_limit,COALESCE(public_inbox_hourly_override,0)
			FROM projects WHERE id=?`, in.ID).Scan(&cur.Name, &cur.Description, &cur.IsHidden, &cur.UseProjectLabels, &lblOvr,
			&cur.BackgroundType, &cur.BackgroundColor, &cur.BackgroundGradient, &cur.BackgroundImageID, &bgOvr, &cur.AgentPrompt, &promptOvr, &cur.BoardCreation, &parentID, &icoJSON, &icoOvr,
			&pirVal, &pirOvr, &picVal, &picOvr, &pihVal, &pihOvr)
		if err != nil {
			if db.IsNoRows(err) {
				return ops.NotFound("project")
			}
			return err
		}
		if (in.InheritUseProjectLabels != nil && *in.InheritUseProjectLabels || in.InheritBackground != nil && *in.InheritBackground || in.InheritAgentPrompt != nil && *in.InheritAgentPrompt || in.InheritLabelIconCategories != nil && *in.InheritLabelIconCategories || in.InheritPublicInboxRules != nil && *in.InheritPublicInboxRules || in.InheritPublicInboxCooldown != nil && *in.InheritPublicInboxCooldown || in.InheritPublicInboxHourly != nil && *in.InheritPublicInboxHourly) && parentID == "" {
			return ops.Invalid("only sub-projects can inherit settings from a parent project")
		}
		if in.Name != nil {
			cur.Name = newName
		}
		if in.Description != nil {
			cur.Description = strings.TrimSpace(*in.Description)
		}
		if in.IsHidden != nil {
			cur.IsHidden = *in.IsHidden
		}
		if in.InheritUseProjectLabels != nil && *in.InheritUseProjectLabels {
			lblOvr = false
			cur.UseProjectLabels = false
		} else if in.UseProjectLabels != nil {
			cur.UseProjectLabels = *in.UseProjectLabels
			lblOvr = true
		}
		if in.InheritBackground != nil && *in.InheritBackground {
			bgOvr = false
			cur.BackgroundType = ""
			cur.BackgroundColor = ""
			cur.BackgroundGradient = ""
			cur.BackgroundImageID = ""
		} else {
			if in.BackgroundColor != nil {
				cur.BackgroundColor = *in.BackgroundColor
			}
			if in.BackgroundGradient != nil {
				cur.BackgroundGradient = *in.BackgroundGradient
			}
			if in.BackgroundImageID != nil {
				if *in.BackgroundImageID != "" {
					var n int
					if err := tx.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM background_images WHERE id=? AND project_id=?`, *in.BackgroundImageID, in.ID).Scan(&n); err != nil {
						return err
					}
					if n == 0 {
						return ops.NotFound("background image")
					}
				}
				cur.BackgroundImageID = *in.BackgroundImageID
			}
			if in.BackgroundType != nil {
				cur.BackgroundType = *in.BackgroundType
			}
			if in.BackgroundType != nil || in.BackgroundColor != nil || in.BackgroundGradient != nil || in.BackgroundImageID != nil {
				bgOvr = true
			}
		}
		if in.InheritAgentPrompt != nil && *in.InheritAgentPrompt {
			promptOvr = false
			cur.AgentPrompt = ""
		} else if in.AgentPrompt != nil {
			cur.AgentPrompt = newPrompt
			if parentID != "" {
				promptOvr = true
			} else {
				promptOvr = newPrompt != ""
			}
		}
		if in.InheritLabelIconCategories != nil && *in.InheritLabelIconCategories {
			icoOvr = false
			icoJSON = ""
		} else if in.LabelIconCategories != nil {
			icoOvr = true
			icoJSON = newIcoJSON
		}
		if in.InheritPublicInboxRules != nil && *in.InheritPublicInboxRules {
			pirOvr = false
			pirVal = ""
		} else if in.PublicInboxRules != nil {
			pirVal = newPIRules
			if parentID != "" {
				pirOvr = true
			} else {
				pirOvr = newPIRules != ""
			}
		}
		if in.InheritPublicInboxCooldown != nil && *in.InheritPublicInboxCooldown {
			picOvr = false
			picVal = sql.NullInt64{}
		} else if in.PublicInboxCooldownSec != nil {
			picOvr = true
			picVal = sql.NullInt64{Int64: int64(*in.PublicInboxCooldownSec), Valid: true}
		}
		if in.InheritPublicInboxHourly != nil && *in.InheritPublicInboxHourly {
			pihOvr = false
			pihVal = sql.NullInt64{}
		} else if in.PublicInboxHourlyLimit != nil {
			pihOvr = true
			pihVal = sql.NullInt64{Int64: int64(*in.PublicInboxHourlyLimit), Valid: true}
		}
		if in.BoardCreation != nil {
			cur.BoardCreation = *in.BoardCreation
		}
		switch cur.BackgroundType {
		case "color":
			if cur.BackgroundColor == "" {
				return ops.Invalid("backgroundColor is required for type color")
			}
		case "gradient":
			if cur.BackgroundGradient == "" {
				return ops.Invalid("backgroundGradient is required for type gradient")
			}
		case "image":
			if cur.BackgroundImageID == "" {
				return ops.Invalid("backgroundImageId is required for type image")
			}
		}
		_, err = tx.ExecContext(e.Ctx, `UPDATE projects SET name=?,description=?,is_hidden=?,use_project_labels=?,use_project_labels_override=?,background_type=?,background_color=?,
			background_gradient=?,background_image_id=?,background_override=?,agent_prompt=?,agent_prompt_override=?,board_creation=?,label_icon_categories=?,label_icon_categories_override=?,
			public_inbox_rules=?,public_inbox_rules_override=?,public_inbox_cooldown_sec=?,public_inbox_cooldown_override=?,public_inbox_hourly_limit=?,public_inbox_hourly_override=?,updated_at=? WHERE id=?`,
			cur.Name, nullStr(cur.Description), cur.IsHidden, cur.UseProjectLabels, lblOvr,
			nullStr(cur.BackgroundType), nullStr(cur.BackgroundColor), nullStr(cur.BackgroundGradient), nullStr(cur.BackgroundImageID), bgOvr,
			nullStr(cur.AgentPrompt), promptOvr, cur.BoardCreation, nullStr(icoJSON), icoOvr,
			nullStr(pirVal), pirOvr, picVal, picOvr, pihVal, pihOvr, db.Now(), in.ID)
		return err
	})
	if err != nil {
		return Project{}, err
	}
	p, err := Get(e, in.ID)
	if err != nil {
		return Project{}, err
	}
	publish(e, "project.updated", in.ID, p.EventView())
	return p, nil
}
