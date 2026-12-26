-- Advanced-mode feature reads (§1.7, §1.8). Stage-1 recall returns rich per-doc
-- columns so the Go linear ranker (internal/ranking) can rerank without extra
-- round trips; the affinity/session queries supply the personalization features.

-- name: SearchAdvancedRecall :many
-- Stage-1 recall for advanced search: the simple-mode hybrid recall (full-text ∪
-- trigram title ∪ exact tag/channel) UNION the videos that earned clicks for this
-- exact query (query_video_engagement), capped at @lim (500). Each row carries the
-- text-match components and the per-(query,video) engagement counters (LEFT
-- JOINed) so stage-2 computes text_score + smoothed CTR + meaningful-watch-rate in
-- Go. Ordered by text relevance then views so the cap keeps the most relevant.
--
-- `top` picks the rows from the order alone; the other columns are worked out only
-- for those it kept. Its branches are SearchSimple's, plus the clicked videos, and
-- must stay disjoint for the same reason: each excludes the ones before it, or a
-- document would come back twice. SearchSimple explains the branches and OFFSET 0.
WITH top AS MATERIALIZED (
  SELECT h.video_id, h.ts_rank FROM (
    SELECT d.video_id, d.views, ts_rank_cd(d.tsv, websearch_to_tsquery('simple', @query::text))::double precision AS ts_rank
    FROM (
      SELECT m.* FROM search.documents m
      WHERE m.tsv @@ websearch_to_tsquery('simple', @query::text)
      UNION ALL
      SELECT m.* FROM search.documents m
      WHERE cardinality(show_trgm(@query::text)) <= 4
        AND cardinality(show_trgm(lower(m.title))) <= ceil(cardinality(show_trgm(@query::text)) / show_limit())::int
        AND similarity(lower(m.title), @query::text) >= show_limit()
        AND NOT m.tsv @@ websearch_to_tsquery('simple', @query::text)
      UNION ALL
      SELECT m.* FROM search.documents m
      WHERE cardinality(show_trgm(@query::text)) BETWEEN 5 AND 12
        AND lower(m.title) % @query::text
        AND ARRAY[cardinality(show_trgm(lower(m.title)))] &&
            (array_positions(array_fill(1, ARRAY[ceil(cardinality(show_trgm(@query::text)) / show_limit())::int]), 1))[floor(cardinality(show_trgm(@query::text)) * show_limit())::int:]
        AND NOT m.tsv @@ websearch_to_tsquery('simple', @query::text)
      UNION ALL
      SELECT m.* FROM search.documents m
      WHERE cardinality(show_trgm(@query::text)) > 12
        AND lower(m.title) % @query::text
        AND NOT m.tsv @@ websearch_to_tsquery('simple', @query::text)
      UNION ALL
      SELECT m.* FROM search.documents m
      WHERE (@query::text !~ '^[[:alnum:] ]+$' OR @query::text ~ '(^| )or( |$)')
        AND m.tags @> ARRAY[@query::text]
        AND NOT m.tsv @@ websearch_to_tsquery('simple', @query::text)
        AND NOT lower(m.title) % @query::text
      UNION ALL
      SELECT m.* FROM search.documents m
      WHERE lower(m.channel_name) = @query::text
        AND NOT m.tsv @@ websearch_to_tsquery('simple', @query::text)
        AND NOT lower(m.title) % @query::text
        AND NOT m.tags @> ARRAY[@query::text]
      UNION ALL
      SELECT m.* FROM search.query_video_engagement e JOIN search.documents m ON m.video_id = e.video_id
      WHERE e.normalized_query = @query::text AND e.clicks > 0
        AND NOT m.tsv @@ websearch_to_tsquery('simple', @query::text)
        AND NOT lower(m.title) % @query::text
        AND NOT m.tags @> ARRAY[@query::text]
        AND lower(m.channel_name) IS DISTINCT FROM @query::text
    ) d
    WHERE d.eligible
      AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
      AND (sqlc.narg('tag')::text IS NULL OR sqlc.narg('tag') = ANY(d.tags))
      AND (sqlc.narg('category')::text IS NULL OR d.category = sqlc.narg('category'))
      AND (sqlc.narg('language')::text IS NULL OR d.language = sqlc.narg('language'))
      AND (sqlc.narg('license')::text IS NULL OR d.license = sqlc.narg('license'))
    OFFSET 0
  ) h
  ORDER BY h.ts_rank DESC, h.views DESC, h.video_id
  LIMIT @lim::int
)
SELECT d.video_id, d.channel_id, d.language, d.category, d.tags,
       d.views, d.published_at, d.source_updated_at, t.ts_rank,
       COALESCE(similarity(lower(d.title), @query::text), 0)::double precision AS trgm_sim,
       ( (CASE WHEN lower(d.title) = @query::text THEN 1.0 ELSE 0.0 END)
       + (CASE WHEN lower(coalesce(d.channel_name, '')) = @query::text THEN 0.5 ELSE 0.0 END)
       + (CASE WHEN @query::text = ANY(SELECT lower(x) FROM unnest(d.tags) AS x) THEN 0.5 ELSE 0.0 END)
       )::double precision AS exact_flags,
       COALESCE(qve.impressions, 0)::bigint AS impressions,
       COALESCE(qve.clicks, 0)::bigint AS clicks,
       COALESCE(qve.meaningful_watches, 0)::bigint AS meaningful_watches
FROM top t
JOIN search.documents d ON d.video_id = t.video_id
LEFT JOIN search.query_video_engagement qve
       ON qve.normalized_query = @query::text AND qve.video_id = d.video_id
ORDER BY t.ts_rank DESC, d.views DESC, d.video_id;

-- name: NeighborAffinity :many
-- Per-candidate personal affinity: for each candidate that neighbors a video the
-- user has watched, the projection-weighted sum of neighbor scores.
SELECT n.neighbor_id AS video_id, sum(uwp.weight * n.score)::double precision AS affinity
FROM search.user_watch_projection uwp
JOIN search.item_neighbors n ON n.video_id = uwp.video_id
WHERE uwp.user_id = @user_id
  AND n.neighbor_id = ANY(@candidates::uuid[])
GROUP BY n.neighbor_id;

-- name: UserChannelAffinity :many
-- Total decayed watch weight the user has accumulated on each channel — the
-- "direct channel affinity" personalization term (and the "subscribed"-style
-- reason source, since search has no subscription data).
SELECT d.channel_id, sum(uwp.weight)::double precision AS weight
FROM search.user_watch_projection uwp
JOIN search.documents d ON d.video_id = uwp.video_id
WHERE uwp.user_id = @user_id
  AND d.channel_id IS NOT NULL
GROUP BY d.channel_id;

-- name: ListDocFeaturesByIDs :many
-- Rerank features for a candidate id set (advanced related/home): eligible (and,
-- when requested, non-sensitive) docs only. Order is not preserved.
SELECT d.video_id, d.channel_id, d.language, d.category, d.tags,
       d.views, d.published_at, d.source_updated_at
FROM search.documents d
WHERE d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND d.video_id = ANY(@ids::uuid[]);

-- name: RecentlyWatchedVideos :many
-- The user's most recently watched videos (novelty demotion / hide-watched).
SELECT video_id
FROM search.user_watch_projection
WHERE user_id = @user_id
ORDER BY last_watched_at DESC, video_id
LIMIT @lim::int;

-- name: FreshLowViewEligible :many
-- The ε-greedy exploration pool: fresh, low-view eligible docs, newest first.
SELECT d.video_id, d.channel_id
FROM search.documents d
WHERE d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND d.views <= @max_views::bigint
  AND (sqlc.narg('language')::text IS NULL OR d.language = sqlc.narg('language'))
ORDER BY d.published_at DESC NULLS LAST, d.video_id
LIMIT @lim::int;
