CREATE INDEX IF NOT EXISTS documents_lower_title_trgm_idx
    ON search.documents USING GIN (lower(title) gin_trgm_ops);
DROP INDEX IF EXISTS search.documents_title_fuzzy_idx;
