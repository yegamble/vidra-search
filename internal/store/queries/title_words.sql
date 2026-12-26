-- name: RefreshTitleWords :execrows
-- Brings title_words in line with the titles of eligible documents, writing only
-- what changed. The titles are already split into words in tsv, with weight A. Words
-- with digits are names and numbers nobody wants corrected.
WITH used AS MATERIALIZED (
    SELECT w.word::text AS word, w.ndoc::bigint AS videos
    FROM ts_stat('SELECT tsv FROM search.documents WHERE eligible', 'a') AS w(word, ndoc, nentry)
    WHERE length(w.word) BETWEEN 3 AND 50 AND w.word ~ '^[[:alpha:]]+$'
      AND w.ndoc >= @min_videos::bigint
), gone AS (
    DELETE FROM search.title_words k
    WHERE NOT EXISTS (SELECT 1 FROM used u WHERE u.word = k.word)
)
INSERT INTO search.title_words AS k (word, videos)
SELECT u.word, u.videos FROM used u
ON CONFLICT (word) DO UPDATE SET videos = excluded.videos
WHERE k.videos <> excluded.videos;

-- name: KnownTitleWords :many
-- Which of the words are used in titles, and @last too if a used word starts with it,
-- as it may still be being typed. chr(1114111) closes the range as in
-- SuggestTitlePrefix.
SELECT k.word::text AS word FROM search.title_words k WHERE k.word = ANY(@words::text[])
UNION ALL
SELECT @last::text WHERE EXISTS (
    SELECT 1 FROM search.title_words k
    WHERE k.word >= @last::text AND k.word < (@last::text || chr(1114111)));

-- name: SimilarTitleWords :many
-- Used words that resemble @word, the most alike first. @swaps are @word with two
-- neighbouring letters exchanged: a common slip that changes too many trigrams of a
-- short word for % to find it ("huose" and "house").
SELECT k.word::text AS word
FROM search.title_words k
WHERE k.word % @word::text OR k.word = ANY(@swaps::text[])
ORDER BY similarity(k.word, @word::text) DESC, k.videos DESC, k.word
LIMIT @lim::int;
