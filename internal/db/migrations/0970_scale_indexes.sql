-- Additive scale indexes for notifications pagination, reverse card joins, labels/groups, filters, webhooks, and users.
CREATE INDEX IF NOT EXISTS notif_user_id ON notifications(user_id, id DESC);
CREATE INDEX IF NOT EXISTS cm_user ON card_memberships(user_id, card_id);
CREATE INDEX IF NOT EXISTS cl_label ON card_labels(label_id, card_id);
CREATE INDEX IF NOT EXISTS labels_board ON labels(board_id, position);
CREATE INDEX IF NOT EXISTS labels_project ON labels(project_id, position);
CREATE INDEX IF NOT EXISTS label_groups_board ON label_groups(board_id, position);
CREATE INDEX IF NOT EXISTS label_groups_project ON label_groups(project_id, position);
CREATE INDEX IF NOT EXISTS saved_filters_board ON saved_filters(board_id);
CREATE INDEX IF NOT EXISTS webhooks_project ON webhooks(project_id);
CREATE INDEX IF NOT EXISTS wd_next_attempt ON webhook_deliveries(delivered_at, next_attempt_at);
CREATE INDEX IF NOT EXISTS wd_created ON webhook_deliveries(created_at);
CREATE INDEX IF NOT EXISTS users_name_active ON users(LOWER(name), id) WHERE deleted_at IS NULL;
