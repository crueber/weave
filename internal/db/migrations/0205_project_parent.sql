-- Projects in projects: an adjacency list. NULL = top level. No backfill (nothing is nested yet). Cycles and the
-- depth limit (WEAVE_MAX_PROJECT_DEPTH) are enforced by the project ops inside one transaction; deleting a parent
-- re-parents its children to the grandparent in the op, SET NULL is only the safety net.
ALTER TABLE projects ADD COLUMN parent_id TEXT REFERENCES projects(id) ON DELETE SET NULL;
CREATE INDEX idx_projects_parent ON projects(parent_id);
