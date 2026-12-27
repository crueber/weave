ALTER TABLE projects ADD COLUMN public_inbox_rules TEXT;
ALTER TABLE projects ADD COLUMN public_inbox_rules_override INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN public_inbox_cooldown_sec INTEGER;
ALTER TABLE projects ADD COLUMN public_inbox_cooldown_override INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN public_inbox_hourly_limit INTEGER;
ALTER TABLE projects ADD COLUMN public_inbox_hourly_override INTEGER NOT NULL DEFAULT 0;
