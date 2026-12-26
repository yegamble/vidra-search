-- 0029: the words used in the titles of eligible documents, to correct a misspelt
-- word against.
--
-- Suggestions compare what was typed with whole titles, and a title of several words
-- is rarely similar enough to one misspelt word, so "sunsett" suggested nothing.
--
-- The title_words job brings the table up to date every 15 minutes. A word can outlast its
-- last title by that long; it is never shown, only used to look for titles, and
-- those are read live. COLLATE "C" lets the primary key serve prefix ranges.
-- Derived data: losing it costs corrections until the next run.
CREATE TABLE search.title_words (
    word   TEXT COLLATE "C" PRIMARY KEY,
    videos BIGINT NOT NULL -- how many use it, to choose between equally close words
);
CREATE INDEX title_words_trgm_idx ON search.title_words USING GIN (word gin_trgm_ops);
