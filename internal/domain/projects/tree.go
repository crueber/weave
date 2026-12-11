package projects

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

// Projects in projects (docs/DESIGN.md "Projects in projects"): structure only, access is never inherited.

// rowQuerier is what *sql.Tx and the database handle share.
type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// projectDepth is the depth of id (a top-level project is 1), read inside tx.
func projectDepth(tx rowQuerier, id string) (int, error) {
	var n int
	err := tx.QueryRow(`WITH RECURSIVE up(id,parent_id,d) AS (
		SELECT id,parent_id,1 FROM projects WHERE id=?
		UNION ALL SELECT p.id,p.parent_id,u.d+1 FROM projects p JOIN up u ON p.id=u.parent_id WHERE u.d<?)
		SELECT COALESCE(MAX(d),0) FROM up`, id, authz.HardMaxProjectDepth+2).Scan(&n)
	return n, err
}

// projectHeight is the height of id's subtree (a leaf is 1), read inside tx.
func projectHeight(tx rowQuerier, id string) (int, error) {
	var n int
	err := tx.QueryRow(`WITH RECURSIVE sub(id,d) AS (
		SELECT id,1 FROM projects WHERE id=?
		UNION SELECT p.id,s.d+1 FROM projects p JOIN sub s ON p.parent_id=s.id WHERE s.d<?)
		SELECT COALESCE(MAX(d),0) FROM sub`, id, authz.HardMaxProjectDepth+2).Scan(&n)
	return n, err
}

// checkParent validates hanging id (empty on create) under parent inside tx: the parent exists, no cycle (self, direct
// or indirect) and the depth limit holds for the whole subtree. The write transaction is serialised (BEGIN
// IMMEDIATE), so two concurrent moves cannot both pass and form a cycle.
func checkParent(tx *sql.Tx, id, parent string) error {
	if parent == "" {
		return nil
	}
	var one int
	if err := tx.QueryRow(`SELECT 1 FROM projects WHERE id=?`, parent).Scan(&one); err != nil {
		if db.IsNoRows(err) {
			return ops.NotFound("project")
		}
		return err
	}
	height := 1
	if id != "" {
		if parent == id {
			return ops.Invalid("a project cannot be its own parent")
		}
		var inSub int
		if err := tx.QueryRow(`WITH RECURSIVE sub(id) AS (SELECT id FROM projects WHERE parent_id=? UNION SELECT p.id FROM projects p JOIN sub s ON p.parent_id=s.id)
			SELECT COUNT(*) FROM sub WHERE id=?`, id, parent).Scan(&inSub); err != nil {
			return err
		}
		if inSub > 0 {
			return ops.Conflict("a project cannot be moved under one of its own sub-projects")
		}
		h, err := projectHeight(tx, id)
		if err != nil {
			return err
		}
		height = h
	}
	d, err := projectDepth(tx, parent)
	if err != nil {
		return err
	}
	if max := authz.MaxProjectDepth(); d+height > max {
		return ops.Conflict(fmt.Sprintf("projects can be nested at most %d levels deep (WEAVE_MAX_PROJECT_DEPTH)", max))
	}
	return nil
}

// ChildrenIn is project.children's input.
type ChildrenIn struct {
	ID string `path:"id" desc:"Parent project id"`
}

// MoveIn is project.move's input.
type MoveIn struct {
	ID       string `path:"id" desc:"Project id"`
	ParentID string `json:"parentId" desc:"New parent project id (you must manage it); empty moves the project to the top level"`
}

// Children returns the direct sub-projects of parentID that the caller can open (direct view or container holding visible descendants).
func Children(e *ops.Env, parentID string) ([]Project, error) {
	if !authz.CanOpenProject(e, parentID) {
		return nil, ops.NotFound("project")
	}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT `+projCols+` FROM projects p WHERE p.parent_id=? ORDER BY p.name COLLATE NOCASE, p.id`, uid(e), parentID)
	if err != nil {
		return nil, err
	}
	var all []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, p)
	}
	rows.Close()
	ids := make([]string, len(all))
	for i := range all {
		ids[i] = all[i].ID
	}
	lv := authz.ProjectLevels(e, ids)
	out := []Project{}
	for _, p := range all {
		l := lv[p.ID]
		if l < authz.View {
			if !authz.HasVisibleDescendant(e, p.ID) {
				continue
			}
			redactContainer(&p, nil)
			out = append(out, p)
			continue
		}
		p.CanManage = l >= authz.Manage
		p.CanCreateBoard = authz.CanCreateBoardWith(e, l, p.BoardCreation)
		if !p.CanManage {
			p.PublicToken = ""
		}
		applyInheritance(e, &p)
		out = append(out, p)
	}
	return out, nil
}

func moveProject(e *ops.Env, in MoveIn) (Project, error) {
	if err := authz.RequireProject(e, in.ID, authz.Manage); err != nil {
		return Project{}, err
	}
	if in.ParentID != "" {
		// the destination needs Manage too; one you cannot see is not_found
		if err := authz.RequireProject(e, in.ParentID, authz.Manage); err != nil {
			return Project{}, err
		}
	}
	var oldParent sql.NullString
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		_ = tx.QueryRow(`SELECT parent_id FROM projects WHERE id=?`, in.ID).Scan(&oldParent)
		if err := checkParent(tx, in.ID, in.ParentID); err != nil {
			return err
		}
		_, err := tx.ExecContext(e.Ctx, `UPDATE projects SET parent_id=?,updated_at=? WHERE id=?`, nullStr(in.ParentID), db.Now(), in.ID)
		if err != nil {
			return err
		}
		for _, hook := range boards.ProjectMoveHooks {
			if err := hook(e, tx, in.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Project{}, err
	}
	p, err := Get(e, in.ID)
	if err != nil {
		return Project{}, err
	}
	// ids only: never a name of a project some subscribers cannot see
	publish(e, "project.moved", in.ID, map[string]string{"id": in.ID})
	if e.Hub != nil {
		if oldParent.String != "" {
			e.Hub.Publish(realtime.Event{Name: "project.children.changed", Room: "project:" + oldParent.String, Data: map[string]any{}})
		}
		if newParent := strings.TrimSpace(in.ParentID); newParent != "" && newParent != oldParent.String {
			e.Hub.Publish(realtime.Event{Name: "project.children.changed", Room: "project:" + newParent, Data: map[string]any{}})
		}
	}
	return p, nil
}

// deleteOrder works out what deleting root removes. Without withChildren only root goes. With it, every sub-project
// the caller manages goes too, but only while the whole path down to it is deleted as well (a managed grandchild under
// a child the caller does not manage stays). It returns the ids to delete, deepest first, and the survivors whose
// parent is deleted (they are re-parented to root's parent).
func deleteOrder(e *ops.Env, root string, withChildren bool) (del []string, orphans []string) {
	order := []string{root}
	if !withChildren {
		rows, err := e.DB.QueryContext(e.Ctx, `SELECT id FROM projects WHERE parent_id=?`, root)
		if err == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					orphans = append(orphans, id)
				}
			}
			rows.Close()
		}
		return order, orphans
	}
	level := []string{root}
	for len(level) > 0 {
		var next []string
		for _, p := range level {
			rows, err := e.DB.QueryContext(e.Ctx, `SELECT id FROM projects WHERE parent_id=?`, p)
			if err != nil {
				continue
			}
			var kids []string
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					kids = append(kids, id)
				}
			}
			rows.Close()
			lv := authz.ProjectLevels(e, kids)
			for _, k := range kids {
				if lv[k] >= authz.Manage {
					order = append(order, k)
					next = append(next, k)
				} else {
					orphans = append(orphans, k)
				}
			}
		}
		level = next
	}
	for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
		order[i], order[j] = order[j], order[i]
	}
	return order, orphans
}

func deleteProject(e *ops.Env, in DeleteIn) (DeleteOut, error) {
	if err := authz.RequireProject(e, in.ID, authz.Manage); err != nil {
		return DeleteOut{}, err
	}
	var parent sql.NullString
	_ = e.DB.QueryRowContext(e.Ctx, `SELECT parent_id FROM projects WHERE id=?`, in.ID).Scan(&parent)
	del, orphans := deleteOrder(e, in.ID, in.WithChildren)
	if len(orphans) > 0 {
		// re-parent survivors to the grandparent in the same breath (never leave a child under a deleted row)
		q := `UPDATE projects SET parent_id=? WHERE id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(orphans)), ",") + `)`
		args := []any{nullStr(parent.String)}
		for _, o := range orphans {
			args = append(args, o)
		}
		if _, err := e.DB.ExecContext(e.Ctx, q, args...); err != nil {
			return DeleteOut{}, err
		}
	}
	for _, id := range del {
		files := imageFiles(e, id)
		// a card also placed on a board of another project survives (re-homed there)
		after, err := boards.DeleteProjectBoards(e, id, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(e.Ctx, `DELETE FROM projects WHERE id=?`, id)
			return err
		})
		if err != nil {
			return DeleteOut{}, err
		}
		removeFiles(e, files)
		if OnPublicRevoke != nil {
			OnPublicRevoke(id)
		}
		publish(e, "project.deleted", id, map[string]string{"id": id})
		after()
	}
	for _, o := range orphans {
		publish(e, "project.moved", o, map[string]string{"id": o})
	}
	if e.Hub != nil && parent.String != "" {
		e.Hub.Publish(realtime.Event{Name: "project.children.changed", Room: "project:" + parent.String, Data: map[string]any{}})
	}
	return DeleteOut{in.ID}, nil
}

func init() {
	ops.Register(ops.Op{Name: "project.children", Summary: "List the direct sub-projects of a project that you can open (sub-projects you cannot open are never listed or counted)", Method: "GET", Path: "/projects/{id}/children",
		UI: "GET /ui/projects/{id}/children"}, func(e *ops.Env, in ChildrenIn) ([]Project, error) { return Children(e, in.ID) })
	ops.Register(ops.Op{Name: "project.move", Summary: "Move a project under another project, or to the top level (needs Manage on the project and on the new parent; nesting depth and cycles are checked)", Method: "POST", Path: "/projects/{id}/move",
		UI: "POST /ui/projects/{id}/move"}, moveProject)
}

// MoveCandidate is a project the caller may move another project under.
type MoveCandidate struct {
	ID   string
	Path string // "Parent / Child" over the parents the caller can open
}

// MoveCandidates lists where id may move: projects the caller manages, never id itself or anything below it, and
// never a place that would exceed the depth limit for id's whole subtree.
func MoveCandidates(e *ops.Env, id string) []MoveCandidate {
	all, err := List(e, ListOpts{IncludeHidden: true, Order: "alphabetically"})
	if err != nil {
		return nil
	}
	skip := map[string]bool{id: true}
	for _, s := range authz.SubtreeIDs(e, id) {
		skip[s] = true
	}
	height, err := projectHeight(e.DB, id)
	if err != nil {
		return nil
	}
	max := authz.MaxProjectDepth()
	var out []MoveCandidate
	for _, p := range all {
		if skip[p.ID] || !p.CanManage {
			continue
		}
		d, err := projectDepth(e.DB, p.ID)
		if err != nil || d+height > max {
			continue
		}
		out = append(out, MoveCandidate{ID: p.ID, Path: pathOf(e, p)})
	}
	return out
}

func pathOf(e *ops.Env, p Project) string {
	parts := []string{}
	for _, c := range authz.VisibleAncestors(e, p.ID) {
		parts = append(parts, c.Name)
	}
	parts = append(parts, p.Name)
	return strings.Join(parts, " / ")
}
