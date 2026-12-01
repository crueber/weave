package authz

import (
	"os"
	"strconv"

	"github.com/crueber/weave/internal/ops"
)

// Projects in projects. Access is NOT inherited (a parent only groups its children): every rule here either asks the
// ordinary ProjectLevel of each project in a subtree or reads structure without exposing it. Privacy rule: a viewer
// never gets the name, id, boards, activity or count of a project they cannot View, roll-ups included.

// DefaultMaxProjectDepth is the default nesting limit (top level counts as depth 1).
const DefaultMaxProjectDepth = 3

// HardMaxProjectDepth is the ceiling even when WEAVE_MAX_PROJECT_DEPTH is 0 (off) or larger.
const HardMaxProjectDepth = 20

// MaxProjectDepth reads WEAVE_MAX_PROJECT_DEPTH: default 3, 0 = off (the hard ceiling of 20 stays), garbage or negative
// falls back to the default, anything above the ceiling is capped.
func MaxProjectDepth() int {
	v := os.Getenv("WEAVE_MAX_PROJECT_DEPTH")
	if v == "" {
		return DefaultMaxProjectDepth
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return DefaultMaxProjectDepth
	}
	if n == 0 || n > HardMaxProjectDepth {
		return HardMaxProjectDepth
	}
	return n
}

// Crumb is one visible ancestor of a project.
type Crumb struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SubtreeIDs returns every descendant project id of root (root excluded), unfiltered. Internal use only: callers
// MUST filter through ProjectLevels before showing anything (VisibleSubtree does).
func SubtreeIDs(e *ops.Env, root string) []string {
	rows, err := e.DB.QueryContext(e.Ctx, `WITH RECURSIVE sub(id) AS (
		SELECT id FROM projects WHERE parent_id=? UNION SELECT p.id FROM projects p JOIN sub s ON p.parent_id=s.id)
		SELECT id FROM sub`, root)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != root {
			out = append(out, id)
		}
	}
	return out
}

// VisibleSubtree returns the descendants of root the caller can View (a visible grandchild under a hidden child is
// included: it has its own access). Root itself is not included.
func VisibleSubtree(e *ops.Env, root string) []string {
	all := SubtreeIDs(e, root)
	if len(all) == 0 {
		return nil
	}
	lv := ProjectLevels(e, all)
	out := make([]string, 0, len(all))
	for _, id := range all {
		if lv[id] >= View {
			out = append(out, id)
		}
	}
	return out
}

// ancestorsRaw returns the ancestors of id, nearest parent first.
func ancestorsRaw(e *ops.Env, id string) []Crumb {
	rows, err := e.DB.QueryContext(e.Ctx, `WITH RECURSIVE up(id,parent_id,name,d) AS (
		SELECT p.id,p.parent_id,p.name,0 FROM projects p WHERE p.id=(SELECT parent_id FROM projects WHERE id=?)
		UNION ALL SELECT p.id,p.parent_id,p.name,u.d+1 FROM projects p JOIN up u ON p.id=u.parent_id WHERE u.d<?)
		SELECT id,name FROM up ORDER BY d`, id, HardMaxProjectDepth+1)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Crumb
	for rows.Next() {
		var c Crumb
		if rows.Scan(&c.ID, &c.Name) == nil {
			out = append(out, c)
		}
	}
	return out
}

// VisibleAncestors returns the ancestors of projectID the caller can View, outermost first. Hidden ones are skipped
// with no placeholder (a count or "..." would leak structure).
func VisibleAncestors(e *ops.Env, projectID string) []Crumb {
	raw := ancestorsRaw(e, projectID)
	if len(raw) == 0 {
		return nil
	}
	ids := make([]string, len(raw))
	for i, c := range raw {
		ids[i] = c.ID
	}
	lv := ProjectLevels(e, ids)
	var out []Crumb
	for i := len(raw) - 1; i >= 0; i-- {
		if lv[raw[i].ID] >= View {
			out = append(out, raw[i])
		}
	}
	return out
}

// ParentVisible returns the parent id of projectID when the caller can View that parent, else "".
func ParentVisible(e *ops.Env, projectID string) string {
	var pid *string
	if e.DB.QueryRowContext(e.Ctx, `SELECT parent_id FROM projects WHERE id=?`, projectID).Scan(&pid) != nil || pid == nil {
		return ""
	}
	if ProjectLevel(e, *pid) >= View {
		return *pid
	}
	return ""
}

// CanCreateSubProject: Manage on the parent, the right to create projects at all, and room under the depth limit
// (a project already at the limit cannot take another level: project.create would refuse with a conflict).
func CanCreateSubProject(e *ops.Env, parentID string) bool {
	return CanCreateProject(e) && ProjectLevel(e, parentID) >= Manage && ProjectDepth(e, parentID)+1 <= MaxProjectDepth()
}

// ProjectDepth is the depth of a project (a top-level project is 1; 0 when it does not exist).
func ProjectDepth(e *ops.Env, projectID string) int {
	var n int
	_ = e.DB.QueryRowContext(e.Ctx, `WITH RECURSIVE up(id,parent_id,d) AS (
		SELECT id,parent_id,1 FROM projects WHERE id=?
		UNION ALL SELECT p.id,p.parent_id,u.d+1 FROM projects p JOIN up u ON p.id=u.parent_id WHERE u.d<?)
		SELECT COALESCE(MAX(d),0) FROM up`, projectID, HardMaxProjectDepth+2).Scan(&n)
	return n
}
