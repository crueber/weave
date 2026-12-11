package projects

import (
	"context"
	"database/sql"
	"html/template"
	"log"
	"regexp"
	"strings"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/server"
)

// OnPublicRevoke is invoked whenever public access is disabled, rotated, downgraded, or deleted.
// Defaults to server.RevokePublicProject.
var OnPublicRevoke func(projectID string) = server.RevokePublicProject

const (
	PublicLevelSummary = "summary"
	PublicLevelFull    = "full"
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,46}[a-z0-9]$`)

var reservedSlugs = map[string]bool{
	"admin": true, "api": true, "auth": true, "avatars": true, "boards": true, "calendar": true,
	"cards": true, "dashboard": true, "events": true, "export": true, "healthz": true, "lists": true,
	"login": true, "logout": true, "media": true, "new": true, "notifications": true, "p": true,
	"projects": true, "public": true, "search": true, "settings": true, "share": true, "static": true,
	"ui": true, "users": true,
}

func normalizeSlug(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	if !slugRe.MatchString(s) || strings.Contains(s, "--") {
		return "", ops.Invalid("vanity slug must be 3-48 lowercase letters, digits or single hyphens")
	}
	if reservedSlugs[s] {
		return "", ops.Invalid("that vanity slug is reserved")
	}
	return s, nil
}

// PublicProject is the resolved, read-only public state of a shared project.
type PublicProject struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Description        string `json:"description"`
	BackgroundType     string `json:"backgroundType"`
	BackgroundColor    string `json:"backgroundColor"`
	BackgroundGradient string `json:"backgroundGradient"`
	BackgroundImageID  string `json:"backgroundImageId"`
	UseProjectLabels   bool   `json:"useProjectLabels"`
	PublicLevel        string `json:"publicLevel"` // summary | full
	PublicLiveActivity bool   `json:"publicLiveActivity"`
	BasePrefix         string `json:"-"` // "/public/projects/<token>" or "/p/<slug>"
}

// PublicHeroCSS renders the hero banner inline style using the public image route (never /projects/{id}/...).
func PublicHeroCSS(p PublicProject) template.CSS {
	if p.BackgroundType == "image" && isID(p.BackgroundImageID) && p.BasePrefix != "" {
		return template.CSS("background:center/cover no-repeat url(" + p.BasePrefix + "/background-image)")
	}
	if c := FlatColor(Project{BackgroundType: p.BackgroundType, BackgroundColor: p.BackgroundColor, BackgroundGradient: p.BackgroundGradient}); c != "" {
		return template.CSS("--hero-color:" + c)
	}
	return ""
}

// ResolvePublic resolves either a secret public_token or a configured vanity public_slug
// strictly while projects.is_public = 1. When bySlug is true, only public_slug is matched;
// when bySlug is false, public_token is matched (with fallback to public_slug on /public/projects/{ref} disabled
// so token routes only accept tokens and /p/{slug} only accepts slugs).
func ResolvePublic(ctx context.Context, d *db.DB, ref string, bySlug bool) (PublicProject, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return PublicProject{}, ops.NotFound("project")
	}
	col := "public_token"
	prefix := "/public/projects/" + ref
	if bySlug {
		ref = strings.ToLower(ref)
		col = "public_slug"
		prefix = "/p/" + ref
	}
	var p PublicProject
	err := d.QueryRowContext(ctx, `SELECT id,name,COALESCE(description,''),COALESCE(background_type,''),
		COALESCE(background_color,''),COALESCE(background_gradient,''),COALESCE(background_image_id,''),
		use_project_labels,COALESCE(public_level,'summary'),COALESCE(public_live_activity,1)
		FROM projects WHERE is_public=1 AND `+col+`=?`, ref).Scan(
		&p.ID, &p.Name, &p.Description, &p.BackgroundType, &p.BackgroundColor,
		&p.BackgroundGradient, &p.BackgroundImageID, &p.UseProjectLabels, &p.PublicLevel, &p.PublicLiveActivity)
	if err != nil {
		return PublicProject{}, ops.NotFound("project")
	}
	if p.PublicLevel != PublicLevelFull {
		p.PublicLevel = PublicLevelSummary
	}
	bg := db.EffectiveBackgroundOf(ctx, d, p.ID)
	p.BackgroundType = bg.Type
	p.BackgroundColor = bg.Color
	p.BackgroundGradient = bg.Gradient
	p.BackgroundImageID = bg.ImageID
	p.UseProjectLabels = db.EffectiveUseProjectLabels(ctx, d, p.ID).Value
	p.BasePrefix = prefix
	return p, nil
}

// PublicBoardRow is one board visible inside a publicly shared project.
type PublicBoardRow struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

// PublicBoards returns all non-template, non-excluded boards of a public project in board order.
func PublicBoards(ctx context.Context, d *db.DB, projectID string) ([]PublicBoardRow, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,name,COALESCE(color,'') FROM boards WHERE project_id=? AND is_template=0 AND COALESCE(public_excluded,0)=0 ORDER BY position, id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PublicBoardRow{}
	for rows.Next() {
		var b PublicBoardRow
		if err := rows.Scan(&b.ID, &b.Name, &b.Color); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ---- Ops ----

type SetPublicIn struct {
	ID                 string  `path:"id" desc:"Project id"`
	IsPublic           *bool   `json:"isPublic" desc:"Enable or disable public read-only sharing (disabling clears the token permanently)"`
	Rotate             bool    `json:"rotate" desc:"Generate a fresh 256-bit public token (revokes the previous link immediately)"`
	PublicLevel        *string `json:"publicLevel" desc:"Sharing detail level: summary (card titles, labels, due/closed, covers) | full (complete read-only cards)"`
	PublicLiveActivity *bool   `json:"publicLiveActivity" desc:"Show real-time rolling activity updates on the public project page (default true)"`
	PublicSlug         *string `json:"publicSlug" desc:"Optional vanity URL slug served at /p/{slug} while the project is public (3-48 lowercase letters, digits, hyphens; empty clears)"`
}

type PublicGetIn struct {
	Token string `path:"token" desc:"Public project token"`
}

type PublicOverviewOut struct {
	Project PublicProject    `json:"project"`
	Boards  []PublicBoardRow `json:"boards"`
}

func init() {
	ops.Register(ops.Op{
		Name:    "project.setPublic",
		Summary: "Enable/disable public read-only project sharing, rotate the public token, set sharing level (summary|full), toggle live activity, or set an optional vanity slug (project managers only)",
		Method:  "POST",
		Path:    "/projects/{id}/public",
		UI:      "POST /ui/projects/{id}/public",
	}, setProjectPublic)

	ops.Register(ops.Op{
		Name:    "project.public.get",
		Summary: "Anonymous read-only overview of a publicly shared project and its non-excluded boards",
		Method:  "GET",
		Path:    "/public/projects/{token}",
		Auth:    ops.AuthPublic,
		UI:      "GET /public/projects/{token}",
	}, func(e *ops.Env, in PublicGetIn) (PublicOverviewOut, error) {
		p, err := ResolvePublic(e.Ctx, e.DB, in.Token, false)
		if err != nil {
			return PublicOverviewOut{}, err
		}
		bs, err := PublicBoards(e.Ctx, e.DB, p.ID)
		if err != nil {
			return PublicOverviewOut{}, err
		}
		return PublicOverviewOut{Project: p, Boards: bs}, nil
	})
}

func setProjectPublic(e *ops.Env, in SetPublicIn) (Project, error) {
	if err := authz.RequireProject(e, in.ID, authz.Manage); err != nil {
		return Project{}, err
	}
	if in.PublicLevel != nil {
		switch *in.PublicLevel {
		case PublicLevelSummary, PublicLevelFull:
		default:
			return Project{}, ops.Invalid("publicLevel must be summary or full")
		}
	}
	var cleanSlug *string
	if in.PublicSlug != nil {
		s, err := normalizeSlug(*in.PublicSlug)
		if err != nil {
			return Project{}, err
		}
		cleanSlug = &s
	}

	shouldRevoke := false
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		var curPublic, curLive bool
		var curToken, curSlug, curLevel string
		err := tx.QueryRowContext(e.Ctx, `SELECT COALESCE(is_public,0),COALESCE(public_token,''),COALESCE(public_slug,''),COALESCE(public_level,'summary'),COALESCE(public_live_activity,1) FROM projects WHERE id=?`, in.ID).
			Scan(&curPublic, &curToken, &curSlug, &curLevel, &curLive)
		if err != nil {
			if db.IsNoRows(err) {
				return ops.NotFound("project")
			}
			return err
		}

		nextPublic := curPublic
		if in.IsPublic != nil {
			nextPublic = *in.IsPublic
		}
		if in.Rotate {
			nextPublic = true
		}

		nextLevel := curLevel
		if in.PublicLevel != nil {
			nextLevel = *in.PublicLevel
		}
		if nextLevel != PublicLevelFull {
			nextLevel = PublicLevelSummary
		}

		nextLive := curLive
		if in.PublicLiveActivity != nil {
			nextLive = *in.PublicLiveActivity
		}

		var nextSlug string
		var nextToken any
		if nextPublic {
			if curToken == "" || in.Rotate || !curPublic {
				nextToken = db.Token(32)
			} else {
				nextToken = curToken
			}
			if in.Rotate {
				// Rotating revokes any existing vanity slug too, unless the caller explicitly sets a different non-empty slug.
				if cleanSlug != nil && *cleanSlug != "" && *cleanSlug != curSlug {
					nextSlug = *cleanSlug
				}
			} else {
				if curPublic {
					nextSlug = curSlug
				}
				if cleanSlug != nil {
					nextSlug = *cleanSlug
				}
			}
		} else {
			// Turning off clears both token and vanity slug permanently so old links can never be resurrected.
			nextToken = nil
			nextSlug = ""
		}

		if (curPublic && !nextPublic) || in.Rotate || (curLive && !nextLive) || (curLevel != nextLevel) || (curSlug != "" && curSlug != nextSlug) {
			shouldRevoke = true
		}

		var slugArg any
		if nextSlug != "" {
			slugArg = nextSlug
		}
		_, err = tx.ExecContext(e.Ctx, `UPDATE projects SET is_public=?,public_token=?,public_slug=?,public_level=?,public_live_activity=?,updated_at=? WHERE id=?`,
			b2i(nextPublic), nextToken, slugArg, nextLevel, b2i(nextLive), db.Now(), in.ID)
		if err != nil {
			if db.IsUnique(err) {
				return ops.Conflict("vanity slug is already in use")
			}
			return err
		}
		return nil
	})
	if err != nil {
		return Project{}, err
	}
	if shouldRevoke && OnPublicRevoke != nil {
		OnPublicRevoke(in.ID)
	}
	p, err := Get(e, in.ID)
	if err != nil {
		return Project{}, err
	}
	actor := ""
	if e.User != nil {
		actor = e.User.UserID
	}
	log.Printf("projects: AUDIT project.setPublic project=%s by=%s isPublic=%v level=%s live=%v rotate=%v",
		p.ID, actor, p.IsPublic, p.PublicLevel, p.PublicLiveActivity, in.Rotate)

	// Never leak publicToken in realtime event payloads.
	publish(e, "project.updated", p.ID, p.EventView())
	return p, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
