-- Links between cards (cardextras): "relates to" (symmetric) and "depends on" (read from the other end as
-- "is depended on by" / "blocks"). One row per link; a relates pair is stored once with src < dst.
CREATE TABLE card_links (
  id TEXT PRIMARY KEY,
  src_card_id TEXT NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
  dst_card_id TEXT NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
  type TEXT NOT NULL CHECK (type IN ('relates','depends_on')),
  created_by TEXT REFERENCES users(id) ON DELETE SET NULL,
  created_at TEXT NOT NULL,
  CHECK (src_card_id <> dst_card_id),
  UNIQUE (src_card_id, dst_card_id, type)
);
CREATE INDEX card_links_src ON card_links(src_card_id);
CREATE INDEX card_links_dst ON card_links(dst_card_id);
