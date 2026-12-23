-- name: RelatedSameChannel :many
-- Most recent other videos from the same channel (related "similar" seed).
SELECT d.video_id, d.channel_id
FROM search.documents d
WHERE d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND d.channel_id = @channel_id
  AND d.video_id <> @video_id
ORDER BY d.published_at DESC NULLS LAST, d.video_id
LIMIT @lim::int;

-- name: RelatedByOverlap :many
-- Videos sharing tags/category/language with the seed, scored by overlap size.
-- @tags must hold no duplicates: each one a video has counts once. Set operations
-- on the tags gave the same number, but took most of the statement's time.
SELECT d.video_id, d.channel_id,
    ( (CASE WHEN d.category IS NOT NULL AND d.category = sqlc.narg('category') THEN 1 ELSE 0 END)
    + (CASE WHEN d.language IS NOT NULL AND d.language = sqlc.narg('language') THEN 1 ELSE 0 END)
    + (SELECT count(*) FROM unnest(@tags::text[]) AS t WHERE t = ANY(d.tags))
    )::int AS overlap
FROM search.documents d
WHERE d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND d.video_id <> @video_id
  AND (
        d.category = sqlc.narg('category')
     OR d.language = sqlc.narg('language')
     OR d.tags && @tags::text[]
      )
ORDER BY overlap DESC, d.views DESC, d.published_at DESC NULLS LAST, d.video_id
LIMIT @lim::int;

-- name: RelatedByCloseOverlap :many
-- The videos RelatedByOverlap scores 3 or more, and some it scores 2: those
-- sharing a tag, the category and the language, and those sharing two tags. Rows
-- scoring 3 or more are therefore exactly the first rows of RelatedByOverlap, at
-- a fraction of the reading. The second branch leaves the first one's rows out,
-- and finds a video by its two lowest shared tags only, so no video comes twice.
-- @tags must hold no duplicates.
SELECT c.video_id, c.channel_id, c.overlap
FROM (
    SELECT m.video_id, m.channel_id, m.views, m.published_at,
        (2 + (SELECT count(*) FROM unnest(@tags::text[]) AS t WHERE t = ANY(m.tags)))::int AS overlap
    FROM search.documents m
    WHERE m.eligible
      AND (NOT @hide_sensitive::bool OR NOT m.is_sensitive)
      AND m.video_id <> @video_id
      AND m.category = sqlc.narg('category') AND m.language = sqlc.narg('language')
      AND m.tags && @tags::text[]
    UNION ALL
    SELECT m.video_id, m.channel_id, m.views, m.published_at,
        ( (CASE WHEN m.category IS NOT NULL AND m.category = sqlc.narg('category') THEN 1 ELSE 0 END)
        + (CASE WHEN m.language IS NOT NULL AND m.language = sqlc.narg('language') THEN 1 ELSE 0 END)
        + (SELECT count(*) FROM unnest(@tags::text[]) AS t WHERE t = ANY(m.tags))
        )::int AS overlap
    FROM unnest(@tags::text[]) AS a
    JOIN unnest(@tags::text[]) AS b ON a < b
    JOIN search.documents m ON m.tags @> ARRAY[a, b]
    WHERE m.eligible
      AND (NOT @hide_sensitive::bool OR NOT m.is_sensitive)
      AND m.video_id <> @video_id
      AND (m.category = sqlc.narg('category') AND m.language = sqlc.narg('language')) IS NOT TRUE
      AND NOT EXISTS (SELECT 1 FROM unnest(@tags::text[]) AS t WHERE t < b AND t <> a AND t = ANY(m.tags))
    OFFSET 0 -- a fence: without it the planner does not read in parallel
) c
ORDER BY c.overlap DESC, c.views DESC, c.published_at DESC NULLS LAST, c.video_id
LIMIT @lim::int;

-- name: PopularEligible :many
-- Top eligible videos by views, excluding a caller-supplied set (self + picks).
SELECT d.video_id, d.channel_id
FROM search.documents d
WHERE d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND (@exclude::uuid[] IS NULL OR d.video_id <> ALL(@exclude::uuid[]))
ORDER BY d.views DESC, d.published_at DESC NULLS LAST, d.video_id
LIMIT @lim::int;

-- name: HomeTrending :many
-- Hacker-News-style gravity: views / (hours_since_published + 2)^1.5. Same
-- language is preferred first (language-aware) without excluding other langs.
-- The age is cast to float8 before power(): EXTRACT returns numeric, and
-- numeric power() over every eligible document was nearly all of this
-- statement's time (426 ms of it on a 13,776-document index; 40 ms in float8).
SELECT d.video_id, d.channel_id,
    ( d.views / power(EXTRACT(EPOCH FROM (now() - COALESCE(d.published_at, d.source_updated_at)))::float8 / 3600.0 + 2, 1.5) )::double precision AS score
FROM search.documents d
WHERE d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND (@exclude::uuid[] IS NULL OR d.video_id <> ALL(@exclude::uuid[]))
ORDER BY (sqlc.narg('language')::text IS NOT NULL AND d.language = sqlc.narg('language')) DESC,
         score DESC, d.video_id
LIMIT @lim::int;

-- name: ListEligibleByIDs :many
-- Fetch the eligible (and, when requested, non-sensitive) documents among a set
-- of ids — used to filter the gated Redis trending list before it feeds the home
-- feed. Order is not preserved here; the caller re-imposes the trending order.
SELECT d.video_id, d.channel_id
FROM search.documents d
WHERE d.eligible
  AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
  AND d.video_id = ANY(@ids::uuid[]);

-- name: HomeRecent :many
-- Freshest eligible videos. With a language: documents with no language, then
-- that language, then the rest, newest first inside each. (No language sorts
-- first because the comparison is NULL there and DESC puts NULL first.)
--
-- Each group is its own index-ordered read (0022). The rest is read only when
-- the first two did not fill the page: on a catalogue that is nearly all one
-- language, looking for other languages would walk the whole index.
WITH preferred AS MATERIALIZED (
    (SELECT 0 AS grp, d.video_id, d.channel_id, d.published_at
     FROM search.documents d
     WHERE d.eligible
       AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
       AND (@exclude::uuid[] IS NULL OR d.video_id <> ALL(@exclude::uuid[]))
       AND sqlc.narg('language')::text IS NOT NULL AND d.language IS NULL
     ORDER BY d.published_at DESC NULLS LAST, d.video_id
     LIMIT @lim::int)
    UNION ALL
    (SELECT 1 AS grp, d.video_id, d.channel_id, d.published_at
     FROM search.documents d
     WHERE d.eligible
       AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
       AND (@exclude::uuid[] IS NULL OR d.video_id <> ALL(@exclude::uuid[]))
       AND d.language = sqlc.narg('language')::text
     ORDER BY d.published_at DESC NULLS LAST, d.video_id
     LIMIT @lim::int)
), rest AS (
    SELECT 2 AS grp, d.video_id, d.channel_id, d.published_at
    FROM search.documents d
    WHERE d.eligible
      AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
      AND (@exclude::uuid[] IS NULL OR d.video_id <> ALL(@exclude::uuid[]))
      AND (sqlc.narg('language')::text IS NULL OR d.language <> sqlc.narg('language')::text)
      AND (SELECT count(*) FROM preferred) < @lim::int
    ORDER BY d.published_at DESC NULLS LAST, d.video_id
    LIMIT @lim::int
)
SELECT r.video_id, r.channel_id
FROM (SELECT * FROM preferred UNION ALL SELECT * FROM rest) r
ORDER BY r.grp, r.published_at DESC NULLS LAST, r.video_id
LIMIT @lim::int;
