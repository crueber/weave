-- Custom fields overhaul: promote card-scoped groups to board-scoped, add board_id to custom_fields
-- so fields can live standalone on a board (group_id IS NULL) and survive group deletion (ON DELETE SET NULL).

UPDATE custom_field_groups
SET board_id = (SELECT board_id FROM cards WHERE cards.id = custom_field_groups.card_id),
    card_id = NULL
WHERE card_id IS NOT NULL AND board_id IS NULL;

CREATE TEMP TABLE _cfv_bak AS
SELECT id, card_id, group_id, field_id, row_id, content FROM custom_field_values;

DROP TABLE custom_field_values;

CREATE TABLE custom_fields_new (
  id TEXT PRIMARY KEY,
  board_id TEXT REFERENCES boards(id) ON DELETE CASCADE,
  group_id TEXT REFERENCES custom_field_groups(id) ON DELETE SET NULL,
  base_group_id TEXT REFERENCES base_custom_field_groups(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  type TEXT NOT NULL DEFAULT 'text',
  options TEXT,
  position REAL NOT NULL,
  show_on_front_of_card INTEGER NOT NULL DEFAULT 0
);

INSERT INTO custom_fields_new (id, board_id, group_id, base_group_id, name, type, options, position, show_on_front_of_card)
SELECT id,
       COALESCE((SELECT g.board_id FROM custom_field_groups g WHERE g.id = custom_fields.group_id), NULL),
       group_id,
       base_group_id,
       name,
       type,
       options,
       position,
       show_on_front_of_card
FROM custom_fields;

DROP TABLE custom_fields;
ALTER TABLE custom_fields_new RENAME TO custom_fields;

CREATE INDEX cf_group ON custom_fields(group_id, position);
CREATE INDEX cf_base ON custom_fields(base_group_id, position);
CREATE INDEX cf_board ON custom_fields(board_id, position) WHERE board_id IS NOT NULL;

CREATE TABLE custom_field_values (
  id TEXT PRIMARY KEY,
  card_id TEXT NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
  group_id TEXT REFERENCES custom_field_groups(id) ON DELETE SET NULL,
  field_id TEXT NOT NULL REFERENCES custom_fields(id) ON DELETE CASCADE,
  row_id TEXT NOT NULL DEFAULT '',
  content TEXT
);

INSERT INTO custom_field_values (id, card_id, group_id, field_id, row_id, content)
SELECT id, card_id, group_id, field_id, row_id, content FROM _cfv_bak;

DROP TABLE _cfv_bak;

CREATE INDEX cfv_card ON custom_field_values(card_id);
CREATE UNIQUE INDEX cfv_grouped ON custom_field_values(card_id, group_id, field_id, row_id) WHERE group_id IS NOT NULL;
CREATE UNIQUE INDEX cfv_ungrouped ON custom_field_values(card_id, field_id, row_id) WHERE group_id IS NULL;
