-- Column setting: collapse this column by default on the board view (each browser can still expand or collapse it independently).
ALTER TABLE lists ADD COLUMN collapsed_by_default INTEGER NOT NULL DEFAULT 0;
