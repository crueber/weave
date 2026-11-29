-- Per-user timezone (IANA name, empty = server default) for calendar/due-date day boundaries,
-- and configurable project page live notification display duration in seconds (0 = default 6s).
ALTER TABLE users ADD COLUMN timezone TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN live_toast_seconds INTEGER NOT NULL DEFAULT 0;
