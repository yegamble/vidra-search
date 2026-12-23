-- name: ClearPopularDocuments :exec
DELETE FROM search.popular_documents;

-- name: FillPopularDocuments :execrows
INSERT INTO search.popular_documents (position, video_id)
SELECT row_number() OVER (ORDER BY d.views DESC, d.published_at DESC NULLS LAST, d.video_id), d.video_id
FROM search.documents d
WHERE d.eligible
ORDER BY 1
LIMIT @depth::int;
