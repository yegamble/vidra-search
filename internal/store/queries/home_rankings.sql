-- name: HasMoreEligibleThan :one
SELECT EXISTS (SELECT 1 FROM search.documents WHERE eligible OFFSET @threshold::int);

-- name: ClearHomeRankings :exec
DELETE FROM search.home_rankings;

-- name: FillTrendingRanking :execrows
-- The first `depth` documents of HomeTrending's order in every language, kept
-- separately for sensitive and other documents so that hiding the sensitive
-- ones cannot leave a list short.
INSERT INTO search.home_rankings (list, language, is_sensitive, score, video_id)
SELECT 'trending', r.language, r.is_sensitive, r.score, r.video_id
FROM (
    SELECT s.language, s.is_sensitive, s.score, s.video_id, row_number() OVER (
        PARTITION BY s.language, s.is_sensitive ORDER BY s.score DESC, s.video_id) AS rn
    FROM (
        SELECT d.language, d.is_sensitive, d.video_id,
               d.views / power(EXTRACT(EPOCH FROM (now() - COALESCE(d.published_at, d.source_updated_at)))::float8 / 3600.0 + 2, 1.5) AS score
        FROM search.documents d
        WHERE d.eligible
    ) s
) r
WHERE r.rn <= @depth::int;

-- name: FillPopularRanking :execrows
-- FillTrendingRanking for PopularEligible's order, which ignores language.
INSERT INTO search.home_rankings (list, is_sensitive, score, tiebreak, video_id)
SELECT 'popular', r.is_sensitive, r.views, r.published_at, r.video_id
FROM (
    SELECT d.is_sensitive, d.views, d.published_at, d.video_id, row_number() OVER (
        PARTITION BY d.is_sensitive ORDER BY d.views DESC, d.published_at DESC NULLS LAST, d.video_id) AS rn
    FROM search.documents d
    WHERE d.eligible
) r
WHERE r.rn <= @depth::int;

-- name: RankedTrending :many
-- HomeTrending from the precomputed order. Fewer than `lim` rows means the
-- ranking is empty or ran out, not that the feed did: the caller ranks live.
SELECT d.video_id, d.channel_id
FROM search.home_rankings r
JOIN search.documents d ON d.video_id = r.video_id
WHERE r.list = 'trending'
  AND d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
ORDER BY (sqlc.narg('language')::text IS NOT NULL AND r.language = sqlc.narg('language')) DESC,
         r.score DESC, r.video_id
LIMIT @lim::int;

-- name: RankedPopular :many
-- PopularEligible from the precomputed order, on RankedTrending's terms.
SELECT d.video_id, d.channel_id
FROM search.home_rankings r
JOIN search.documents d ON d.video_id = r.video_id
WHERE r.list = 'popular'
  AND d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND (@exclude::uuid[] IS NULL OR d.video_id <> ALL(@exclude::uuid[]))
ORDER BY r.score DESC, r.tiebreak DESC NULLS LAST, r.video_id
LIMIT @lim::int;
