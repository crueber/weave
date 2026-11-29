-- Record who created (or last replaced the URL of) a notification service so the creator
-- can view and edit their own board-level service URL while other board managers see
-- credential-bearing parts masked.
ALTER TABLE notification_services ADD COLUMN created_by TEXT REFERENCES users(id) ON DELETE SET NULL;
