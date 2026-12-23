-- 0024: how many eligible documents carry each tag, precomputed for large
-- catalogues.
--
-- Tag completions are ordered by that count, and counting live unnests the tags
-- of every eligible document on every keystroke: 0.8 s to 2 s at 2M documents,
-- against the 250 ms vidra-core allows.
--
-- The tag_counts job rewrites this table every few minutes and marks it ready
-- in search.worker_cursors ('tag_counts'). On a small catalogue it stays empty
-- and unmarked, and requests count live as before.
--
-- Counts may be a few minutes old; what may be shown is not. video_id is a
-- witness that the tag is public, and every read checks it again. No foreign
-- key, for the reason given in 0023. Derived data: losing it costs one refresh.
CREATE TABLE search.tag_counts (
    tag          TEXT NOT NULL,
    is_sensitive BOOLEAN NOT NULL,
    documents    BIGINT NOT NULL,
    views        BIGINT NOT NULL, -- the witness's, at the refresh
    video_id     UUID NOT NULL
);
CREATE INDEX tag_counts_lower_tag_prefix_idx ON search.tag_counts (lower(tag) text_pattern_ops);
