ALTER TABLE boards ADD COLUMN public_inbox_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE boards ADD COLUMN public_inbox_token TEXT;
ALTER TABLE boards ADD COLUMN public_inbox_rules TEXT;
ALTER TABLE boards ADD COLUMN public_inbox_rules_override INTEGER NOT NULL DEFAULT 0;
ALTER TABLE boards ADD COLUMN public_inbox_cooldown_sec INTEGER;
ALTER TABLE boards ADD COLUMN public_inbox_cooldown_override INTEGER NOT NULL DEFAULT 0;
ALTER TABLE boards ADD COLUMN public_inbox_hourly_limit INTEGER;
ALTER TABLE boards ADD COLUMN public_inbox_hourly_override INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_boards_public_inbox_token ON boards(public_inbox_token) WHERE public_inbox_token IS NOT NULL;
CREATE TABLE IF NOT EXISTS public_inbox_submissions (
  id TEXT PRIMARY KEY,
  board_id TEXT NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
  ip_hash TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pub_inbox_sub_ip ON public_inbox_submissions(board_id, ip_hash, created_at);
CREATE INDEX IF NOT EXISTS idx_pub_inbox_sub_board ON public_inbox_submissions(board_id, created_at);
