-- A column can be excluded from "open" counts: its cards still count as total and are
-- not closed, but the board tile, project pulse, overdue and due-soon ignore them.
ALTER TABLE lists ADD COLUMN exclude_from_open INTEGER NOT NULL DEFAULT 0;
