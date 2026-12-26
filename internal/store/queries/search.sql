-- name: SearchSimple :many
-- Simple-mode hybrid search (§1.7). Candidate recall unions full-text
-- (websearch_to_tsquery), trigram title similarity, and exact tag/channel
-- matches; the score blends ts_rank_cd, trigram similarity, exact-match flags,
-- log-normalized views, and a 30-day freshness half-life. Static eligibility +
-- hide_sensitive + optional tag/category/language/license filters are applied
-- in SQL.
-- Order is fully deterministic: score DESC, then newest, then id.
--
-- `total` is the exact hit count, the same on every row. It comes from the same
-- pass as the page, because ranking has to visit every hit anyway.
--
-- Each kind of match is its own branch, so each can use its own index. As one OR,
-- a common word made Postgres test every title in the index for similarity. The
-- branches must stay disjoint: each excludes the ones before it, or a document
-- would be returned and counted twice.
--
-- Resemblance has three branches and the query's length picks one. Up to four
-- trigrams (three letters) it starts from the titles short enough to qualify
-- (0025). Beyond that it starts from the trigram index, up to twelve (a word)
-- giving it the trigram counts that can qualify as well, so it rejects the other
-- titles unread (0028); for longer queries nearly every count can, and testing it
-- only costs time. generate_series would list the counts more plainly, but keeps
-- the branch out of parallel workers. show_limit() is the threshold the % operator
-- uses.
--
-- The tag branch is skipped for plain words. Tags are part of tsv, so a document
-- tagged with exactly those words already matched in the first branch, and the
-- tag branch would read all of them to reject them. Punctuation, and "or", can
-- mean something else to websearch_to_tsquery, so those queries keep it.
--
-- Tags are compared through a text cast, not a subquery over unnest(d.tags): it
-- gives the same answer and leaves the scoring free to run in parallel workers.
-- OFFSET 0 keeps it there: without that fence the planner merges the two levels
-- and scores every hit in the one process that counts them.
SELECT h.video_id, h.score, count(*) OVER ()::bigint AS total
FROM (
  SELECT d.video_id, d.published_at,
    ( 0.5 * ts_rank_cd(d.tsv, websearch_to_tsquery('simple', @query::text))
    + 0.2 * COALESCE(similarity(lower(d.title), @query::text), 0)
    + 0.1 * (
        (CASE WHEN lower(d.title) = @query::text THEN 1.0 ELSE 0.0 END)
      + (CASE WHEN lower(coalesce(d.channel_name, '')) = @query::text THEN 0.5 ELSE 0.0 END)
      + (CASE WHEN @query::text = ANY(lower(d.tags::text)::text[]) THEN 0.5 ELSE 0.0 END)
      )
    + 0.1 * (ln(1 + d.views) / 20.0)
    + 0.1 * exp(-ln(2) * (EXTRACT(EPOCH FROM (now() - COALESCE(d.published_at, d.source_updated_at))) / 2592000.0))
    )::double precision AS score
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
  ) d
  WHERE d.eligible
    AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
    AND (sqlc.narg('tag')::text IS NULL OR sqlc.narg('tag') = ANY(d.tags))
    AND (sqlc.narg('category')::text IS NULL OR d.category = sqlc.narg('category'))
    AND (sqlc.narg('language')::text IS NULL OR d.language = sqlc.narg('language'))
    AND (sqlc.narg('license')::text IS NULL OR d.license = sqlc.narg('license'))
  OFFSET 0
) h
ORDER BY h.score DESC, h.published_at DESC NULLS LAST, h.video_id
LIMIT @lim::int OFFSET @off::int;

-- name: CountWordMatches :one
-- How many documents contain the query's words and pass the filters, counting no
-- further than the ceiling. SearchSimple's other kinds of match are left out:
-- they cannot make a word common.
SELECT count(*) FROM (
  SELECT 1 FROM search.documents d
  WHERE d.eligible
    AND d.tsv @@ websearch_to_tsquery('simple', @query::text)
    AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
    AND (sqlc.narg('tag')::text IS NULL OR sqlc.narg('tag') = ANY(d.tags))
    AND (sqlc.narg('category')::text IS NULL OR d.category = sqlc.narg('category'))
    AND (sqlc.narg('language')::text IS NULL OR d.language = sqlc.narg('language'))
    AND (sqlc.narg('license')::text IS NULL OR d.license = sqlc.narg('license'))
  LIMIT @ceiling::int
) c;

-- name: SearchCommon :many
-- SearchSimple for a word so common that ranking every match takes too long. It
-- ranks the matches among the newest documents, the most viewed (0026), and
-- those titled exactly like the query, with the same score and order. `pool` is
-- how many it ranked, the same on every row.
--
-- The newest are bounded by documents READ, not by matches found: a word used
-- only in old videos would otherwise walk the whole index. `each` caps what the
-- newest and the most viewed contribute, for words in nearly every document. No
-- rows come back until the most-viewed list exists.
SELECT h.video_id, h.score, count(*) OVER ()::bigint AS pool
FROM (
  SELECT d.video_id, d.published_at,
    ( 0.5 * ts_rank_cd(d.tsv, websearch_to_tsquery('simple', @query::text))
    + 0.2 * COALESCE(similarity(lower(d.title), @query::text), 0)
    + 0.1 * (
        (CASE WHEN lower(d.title) = @query::text THEN 1.0 ELSE 0.0 END)
      + (CASE WHEN lower(coalesce(d.channel_name, '')) = @query::text THEN 0.5 ELSE 0.0 END)
      + (CASE WHEN @query::text = ANY(lower(d.tags::text)::text[]) THEN 0.5 ELSE 0.0 END)
      )
    + 0.1 * (ln(1 + d.views) / 20.0)
    + 0.1 * exp(-ln(2) * (EXTRACT(EPOCH FROM (now() - COALESCE(d.published_at, d.source_updated_at))) / 2592000.0))
    )::double precision AS score
  FROM search.documents d
  WHERE d.eligible
    AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
    AND (sqlc.narg('tag')::text IS NULL OR sqlc.narg('tag') = ANY(d.tags))
    AND (sqlc.narg('category')::text IS NULL OR d.category = sqlc.narg('category'))
    AND (sqlc.narg('language')::text IS NULL OR d.language = sqlc.narg('language'))
    AND (sqlc.narg('license')::text IS NULL OR d.license = sqlc.narg('license'))
    AND d.video_id IN (
      (SELECT n.video_id FROM (
        SELECT e.video_id, e.tsv, e.published_at FROM search.documents e
        WHERE e.eligible
        ORDER BY e.published_at DESC NULLS LAST, e.video_id
        LIMIT @newest::int
      ) n
       WHERE n.tsv @@ websearch_to_tsquery('simple', @query::text)
       ORDER BY n.published_at DESC NULLS LAST, n.video_id
       LIMIT @each::int)
      UNION
      (SELECT v.video_id FROM search.popular_documents p
       JOIN search.documents v ON v.video_id = p.video_id
       WHERE v.tsv @@ websearch_to_tsquery('simple', @query::text)
       ORDER BY p.position
       LIMIT @each::int)
      UNION
      (SELECT t.video_id FROM search.documents t
       WHERE t.eligible AND lower(t.title) = @query::text AND t.tsv @@ websearch_to_tsquery('simple', @query::text)
       ORDER BY t.published_at DESC NULLS LAST, t.video_id
       LIMIT 1000)
    )
  OFFSET 0
) h
WHERE EXISTS (SELECT 1 FROM search.popular_documents)
ORDER BY h.score DESC, h.published_at DESC NULLS LAST, h.video_id
LIMIT @lim::int OFFSET @off::int;
