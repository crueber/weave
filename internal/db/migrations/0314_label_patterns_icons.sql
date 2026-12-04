-- Label patterns and icons (plus optional empty color on labels).
ALTER TABLE labels ADD COLUMN pattern TEXT NOT NULL DEFAULT '';
ALTER TABLE labels ADD COLUMN icon TEXT NOT NULL DEFAULT '';
