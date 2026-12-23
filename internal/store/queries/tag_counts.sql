-- name: ClearTagCounts :exec
DELETE FROM search.tag_counts;

-- name: FillTagCounts :execrows
-- One row per tag, separately for sensitive and other documents, with the
-- most-viewed document of each as the witness.
INSERT INTO search.tag_counts (tag, is_sensitive, documents, views, video_id)
SELECT r.tag, r.is_sensitive, r.documents, r.views, r.video_id
FROM (
    SELECT t.tag::text AS tag, d.is_sensitive, d.views, d.video_id,
           count(*) OVER (PARTITION BY t.tag, d.is_sensitive) AS documents,
           row_number() OVER (PARTITION BY t.tag, d.is_sensitive ORDER BY d.views DESC, d.video_id) AS rn
    FROM search.documents d, unnest(d.tags) AS t(tag)
    WHERE d.eligible
) r
WHERE r.rn = 1;

-- name: TagCountsReady :one
SELECT EXISTS (SELECT 1 FROM search.worker_cursors WHERE cursor_name = 'tag_counts' AND cursor_pos > 0);

-- name: SuggestCountedTagPrefix :many
-- SuggestTagPrefix from the stored counts. @prefix is the normalized prefix
-- itself; the range works as in SuggestTitlePrefix. The witness is the stored
-- document if it still qualifies, else any document that does, else the tag is
-- dropped.
SELECT c.tag, c.cnt, w.video_id::uuid AS video_id
FROM (
    SELECT s.tag, sum(s.documents)::bigint AS cnt
    FROM search.tag_counts s
    WHERE lower(s.tag) ~>=~ @prefix::text
      AND lower(s.tag) ~<~ (@prefix::text || chr(1114111))
      AND (NOT @hide_sensitive::bool OR NOT s.is_sensitive)
    GROUP BY s.tag
    ORDER BY cnt DESC, s.tag
    LIMIT @lim::int
) c
CROSS JOIN LATERAL (
    SELECT COALESCE(
        (SELECT d.video_id
         FROM search.tag_counts s
         JOIN search.documents d ON d.video_id = s.video_id
         WHERE lower(s.tag) = lower(c.tag) AND s.tag = c.tag
           AND d.eligible AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
           AND c.tag = ANY (d.tags)
         ORDER BY s.views DESC, s.video_id
         LIMIT 1),
        (SELECT d.video_id
         FROM search.documents d
         WHERE d.eligible AND (NOT @hide_sensitive::bool OR NOT d.is_sensitive)
           AND d.tags @> ARRAY[c.tag]
         LIMIT 1)
    ) AS video_id
) w
WHERE w.video_id IS NOT NULL
ORDER BY c.cnt DESC, c.tag;
