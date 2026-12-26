-- 0028: let the trigram index rule out titles of the wrong length.
--
-- A title can only pass a similarity threshold of L if its number of distinct
-- trigrams is within L times to 1/L times the query's (see 0025). The trigram
-- index alone cannot tell, so for a misspelt word every title containing most of
-- it was read and rejected: 66,667 of 2M for "sunsett". With the count as a
-- second column the index rejects them itself.
--
-- The count is a one-element array because that has a built-in GIN operator class;
-- a plain integer would need the btree_gin extension. Statements that test only
-- the title use this index as they did the old one, which it replaces.
CREATE INDEX documents_title_fuzzy_idx
    ON search.documents USING GIN (lower(title) gin_trgm_ops, (ARRAY[cardinality(show_trgm(lower(title)))]));
DROP INDEX search.documents_lower_title_trgm_idx;
