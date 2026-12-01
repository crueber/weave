package projects

import (
	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

// childItem is one sub-project card of the project page: its own rolled-up open-card number (this sub-project plus
// whatever of ITS sub-projects the caller can open).
type childItem struct {
	P      Project
	Open   int
	Boards int
}

type childrenData struct {
	P         Project
	Items     []childItem
	CanCreate bool // authz CanCreateSubProject
}

type moveData struct {
	P          Project
	Candidates []MoveCandidate
	Max        int
}

func init() {
	web.Route("GET /ui/projects/{id}/children", func(c *web.Ctx) error {
		out, err := c.Do("project.children")
		if err != nil {
			return err
		}
		id := c.R.PathValue("id")
		p, err := Get(c.Env, id)
		if err != nil {
			return err
		}
		d := childrenData{P: p, CanCreate: authz.Project(c.Env, id).CanCreateSubProject && ops.Get("project.create") != nil}
		for _, ch := range out.([]Project) {
			it := childItem{P: ch}
			if pp, err := boards.ProjectStatsRolled(c.Env, ch.ID); err == nil {
				it.Open, it.Boards = pp.Open, pp.Boards
			}
			d.Items = append(d.Items, it)
		}
		return c.RenderBlock("projects_project.html", "projects-children", d)
	})
	web.Route("GET /ui/projects/{id}/new", func(c *web.Ctx) error {
		id := c.R.PathValue("id")
		if err := authz.RequireProject(c.Env, id, authz.Manage); err != nil {
			return err
		}
		if !authz.CanCreateSubProject(c.Env, id) {
			return ops.Forbidden()
		}
		p, err := Get(c.Env, id)
		if err != nil {
			return err
		}
		return c.RenderBlock("projects_project.html", "projects-new-sub", p)
	})
	web.Route("GET /ui/projects/{id}/move", func(c *web.Ctx) error {
		id := c.R.PathValue("id")
		if err := authz.RequireProject(c.Env, id, authz.Manage); err != nil {
			return err
		}
		p, err := Get(c.Env, id)
		if err != nil {
			return err
		}
		return c.RenderBlock("projects_settings.html", "projects-move", moveData{P: p, Candidates: MoveCandidates(c.Env, id), Max: authz.MaxProjectDepth()})
	})
	web.Route("POST /ui/projects/{id}/move", func(c *web.Ctx) error {
		if _, err := c.Do("project.move"); err != nil {
			return err
		}
		c.Redirect("/projects/" + c.R.PathValue("id") + "/settings")
		return nil
	})
}
