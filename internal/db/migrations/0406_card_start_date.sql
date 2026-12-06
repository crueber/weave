-- cards domain: optional start date (YYYY-MM-DD floating date or RFC3339 UTC timestamp).
ALTER TABLE cards ADD COLUMN start_date TEXT;
CREATE INDEX IF NOT EXISTS cards_start ON cards(board_id, start_date) WHERE start_date IS NOT NULL;
