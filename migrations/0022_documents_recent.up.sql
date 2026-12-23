-- 0022: let "newest first" be read from an index.
--
-- HomeRecent orders by published_at DESC NULLS LAST, video_id, optionally
-- grouped by language. documents_eligible_published_idx (0002) cannot serve it:
-- a plain DESC index holds NULLS FIRST. So every home request read and sorted
-- every eligible document: 0.4 s of it at 2M documents.
--
-- Neither index covers views or likes, so a video.stats update stays HOT.
CREATE INDEX documents_recent_idx
    ON search.documents (published_at DESC NULLS LAST, video_id) WHERE eligible;
CREATE INDEX documents_language_recent_idx
    ON search.documents (language, published_at DESC NULLS LAST, video_id) WHERE eligible;
