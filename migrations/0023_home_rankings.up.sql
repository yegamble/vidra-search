-- 0023: the trending and most-viewed orders, precomputed for large catalogues.
--
-- Trending depends on now(), so no index can hold it. Most viewed could be
-- indexed, but an index on views would end HOT updates for every video.stats
-- event, and each would then rewrite the row's entries in all the GIN indexes.
-- Ranking live reads every eligible document per request: 0.6 s and 0.4 s at 2M.
--
-- The home_rankings job rewrites this table every few minutes. It is EMPTY on a
-- small catalogue, and requests then rank live as before.
--
-- Only the order is stored. Eligibility and sensitivity are checked against
-- search.documents on every read, so a takedown never waits for a refresh. For
-- the same reason there is no foreign key: a row whose document is gone is
-- skipped by the join. It is derived data: losing it costs one refresh interval.
CREATE TABLE search.home_rankings (
    list         TEXT NOT NULL CHECK (list IN ('trending', 'popular')),
    -- Trending keeps a list per language (NULL included), because the feed
    -- prefers the viewer's. Always NULL for popular.
    language     TEXT,
    is_sensitive BOOLEAN NOT NULL,
    score        DOUBLE PRECISION NOT NULL,
    -- The order's second key: published_at for popular, NULL for trending.
    tiebreak     TIMESTAMPTZ,
    video_id     UUID NOT NULL
);
CREATE INDEX home_rankings_list_idx ON search.home_rankings (list);
