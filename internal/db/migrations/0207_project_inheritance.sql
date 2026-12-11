-- Explicit sub-project setting override flags (0 = inherit from nearest ancestor when parent_id IS NOT NULL).
ALTER TABLE projects ADD COLUMN use_project_labels_override INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN background_override INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN agent_prompt_override INTEGER NOT NULL DEFAULT 0;

UPDATE projects SET use_project_labels_override = 1 WHERE use_project_labels = 1;
UPDATE projects SET background_override = 1 WHERE COALESCE(background_type, '') NOT IN ('', 'none');
UPDATE projects SET agent_prompt_override = 1 WHERE COALESCE(agent_prompt, '') <> '';
