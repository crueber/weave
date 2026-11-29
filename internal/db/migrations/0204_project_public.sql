-- Public read-only sharing of an entire project, per-board opt-out, sharing level,
-- optional vanity slug, live activity toggle, and per-user public display privacy.
ALTER TABLE projects ADD COLUMN is_public INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN public_token TEXT;
ALTER TABLE projects ADD COLUMN public_slug TEXT;
ALTER TABLE projects ADD COLUMN public_level TEXT NOT NULL DEFAULT 'summary';
ALTER TABLE projects ADD COLUMN public_live_activity INTEGER NOT NULL DEFAULT 1;
CREATE UNIQUE INDEX IF NOT EXISTS projects_public_token ON projects(public_token) WHERE public_token IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS projects_public_slug ON projects(public_slug) WHERE public_slug IS NOT NULL;

ALTER TABLE boards ADD COLUMN public_excluded INTEGER NOT NULL DEFAULT 0;

ALTER TABLE users ADD COLUMN public_name_mode TEXT NOT NULL DEFAULT 'default';
ALTER TABLE users ADD COLUMN public_display_name TEXT NOT NULL DEFAULT '';
