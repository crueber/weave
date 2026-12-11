package projects

import (
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

type publicPageData struct {
	P            PublicProject
	Pulse        *projectPulse
	Boards       []boardRef
	BasePrefix   string
	CanWorkspace bool // signed-in visitor who also has normal workspace access to this project
}

func init() {
	// GET /public/projects/{token} dispatches through boards.PublicProjectsHandler to avoid a
	// ServeMux wildcard conflict with GET /public/{token}/background-image.
	boards.PublicProjectsHandler = func(c *web.Ctx, token string) error {
		c.R.SetPathValue("token", token)
		return publicProjectPage(c, false)
	}
	web.RoutePublic("GET /p/{slug}", func(c *web.Ctx) error { return publicProjectPage(c, true) })

	registerPublic := func(suffix string, h func(*web.Ctx, bool) error) {
		web.RoutePublic("GET /public/projects/{token}"+suffix, func(c *web.Ctx) error { return h(c, false) })
		web.RoutePublic("GET /p/{slug}"+suffix, func(c *web.Ctx) error { return h(c, true) })
	}

	registerPublic("/tiles", publicProjectTiles)
	registerPublic("/background-image", publicProjectBackground)
	registerPublic("/avatars/{userId}", publicProjectAvatar)
}

func resolvePublicCtx(c *web.Ctx, bySlug bool) (PublicProject, error) {
	ref := c.R.PathValue("token")
	if bySlug {
		ref = c.R.PathValue("slug")
	}
	return ResolvePublic(c.Env.Ctx, c.Env.DB, ref, bySlug)
}

func loadPublicProjectData(c *web.Ctx, bySlug bool, preserveOrder []string) (publicPageData, error) {
	p, err := resolvePublicCtx(c, bySlug)
	if err != nil {
		return publicPageData{}, err
	}
	bs, err := PublicBoards(c.Env.Ctx, c.Env.DB, p.ID)
	if err != nil {
		return publicPageData{}, err
	}
	d := publicPageData{
		P:            p,
		BasePrefix:   p.BasePrefix,
		CanWorkspace: c.Env.User != nil && authz.ProjectLevel(c.Env, p.ID) >= authz.View,
	}
	ids := make([]string, len(bs))
	for i, b := range bs {
		ids[i] = b.ID
		ref := boardRef{ID: b.ID, Name: b.Name}
		if hexColor.MatchString(b.Color) {
			ref.Style = template.CSS("--board-color:" + b.Color)
		}
		d.Boards = append(d.Boards, ref)
	}
	st, err := boards.StatsForBoards(c.Env.Ctx, c.Env.DB, c.Env.Hub, ids, true)
	if err != nil {
		return publicPageData{}, err
	}
	pp, err := boards.ProjectStatsForBoards(c.Env.Ctx, c.Env.DB, c.Env.Hub, p.ID, ids, true)
	if err != nil {
		return publicPageData{}, err
	}
	now := time.Now()
	d.Pulse = newProjectPulse(pp, now)
	for i := range d.Boards {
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

func publicProjectPage(c *web.Ctx, bySlug bool) error {
	d, err := loadPublicProjectData(c, bySlug, nil)
	if err != nil {
		return err
	}
	c.W.Header().Set("Cache-Control", "no-store")
	return c.Render("projects_public.html", d)
}

func publicProjectTiles(c *web.Ctx, bySlug bool) error {
	var order []string
	if raw := strings.TrimSpace(c.R.URL.Query().Get("order")); raw != "" {
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				order = append(order, id)
			}
		}
	}
	d, err := loadPublicProjectData(c, bySlug, order)
	if err != nil {
		return err
	}
	c.W.Header().Set("Cache-Control", "no-store")
	return c.RenderBlock("projects_public.html", "projects-pub-tiles-refresh", d)
}

func publicProjectBackground(c *web.Ctx, bySlug bool) error {
	p, err := resolvePublicCtx(c, bySlug)
	if err != nil {
		return err
	}
	if p.BackgroundType != "image" || !isID(p.BackgroundImageID) {
		return ops.NotFound("image")
	}
	var fn string
	err = c.Env.DB.QueryRowContext(c.Env.Ctx, `SELECT file FROM background_images WHERE id=? AND project_id=?`, p.BackgroundImageID, p.ID).Scan(&fn)
	if err != nil || fn == "" {
		eff := db.EffectiveBackgroundOf(c.Env.Ctx, c.Env.DB, p.ID)
		if eff.Type == "image" && eff.ImageID == p.BackgroundImageID && eff.SourceID != "" {
			err = c.Env.DB.QueryRowContext(c.Env.Ctx, `SELECT file FROM background_images WHERE id=? AND project_id=?`, p.BackgroundImageID, eff.SourceID).Scan(&fn)
		}
	}
	if err != nil || fn == "" {
		return ops.NotFound("image")
	}
	dir, err := FilesDir(c.Env)
	if err != nil {
		return ops.NotFound("image")
	}
	fp := filepath.Join(dir, filepath.FromSlash(fn))
	if rel, rerr := filepath.Rel(dir, fp); rerr != nil || strings.HasPrefix(rel, "..") {
		return ops.NotFound("image")
	}
	f, err := os.Open(fp)
	if err != nil {
		return ops.NotFound("image")
	}
	defer f.Close()
	mime := map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}[strings.ToLower(filepath.Ext(fn))]
	if mime == "" {
		var buf [512]byte
		n, _ := f.Read(buf[:])
		mime = http.DetectContentType(buf[:n])
		_, _ = f.Seek(0, io.SeekStart)
	}
	c.W.Header().Set("Content-Type", mime)
	c.W.Header().Set("Cache-Control", "no-cache")
	_, _ = io.Copy(c.W, f)
	return nil
}

func publicProjectAvatar(c *web.Ctx, bySlug bool) error {
	p, err := resolvePublicCtx(c, bySlug)
	if err != nil {
		return err
	}
	uid := strings.TrimSpace(c.R.PathValue("userId"))
	if uid == "" {
		return ops.NotFound("avatar")
	}
	// Only serve avatars for people who actually participate in a non-excluded board of this public project
	// (prevents enumerating arbitrary user IDs on the server).
	var ok int
	err = c.Env.DB.QueryRowContext(c.Env.Ctx, `SELECT 1 WHERE
		EXISTS(SELECT 1 FROM project_managers pm WHERE pm.project_id=? AND pm.user_id=?)
		OR EXISTS(SELECT 1 FROM board_memberships bm JOIN boards b ON b.id=bm.board_id
			WHERE b.project_id=? AND b.is_template=0 AND COALESCE(b.public_excluded,0)=0
			AND (bm.user_id=? OR bm.group_id IN (SELECT group_id FROM user_group_members WHERE user_id=?)))
		OR EXISTS(SELECT 1 FROM card_memberships cm JOIN card_placements cp ON cp.card_id=cm.card_id JOIN boards b ON b.id=cp.board_id
			WHERE b.project_id=? AND b.is_template=0 AND COALESCE(b.public_excluded,0)=0 AND cm.user_id=?)
		OR EXISTS(SELECT 1 FROM comments co JOIN card_placements cp ON cp.card_id=co.card_id JOIN boards b ON b.id=cp.board_id
			WHERE b.project_id=? AND b.is_template=0 AND COALESCE(b.public_excluded,0)=0 AND co.user_id=?)`,
		p.ID, uid, p.ID, uid, uid, p.ID, uid, p.ID, uid).Scan(&ok)
	if err != nil || ok == 0 {
		return ops.NotFound("avatar")
	}
	data, ct, isSVG, err := auth.ReadPublicAvatar(c.Env, uid)
	if err != nil {
		return err
	}
	h := c.W.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Type", ct)
	if isSVG {
		h.Set("Content-Security-Policy", "sandbox")
	}
	h.Set("Cache-Control", "no-cache")
	_, _ = c.W.Write(data)
	return nil
}
