-- Per-project enabled label icon categories (JSON array of category slugs); NULL with override=0 inherits from ancestors (default all enabled).
ALTER TABLE projects ADD COLUMN label_icon_categories TEXT;
ALTER TABLE projects ADD COLUMN label_icon_categories_override INTEGER NOT NULL DEFAULT 0;
