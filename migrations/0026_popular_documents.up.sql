-- 0026: the most viewed documents, for ranking very common words.
--
-- A word in 50,000 documents or more is ranked over the newest and the most
-- viewed ones only. An index gives the newest; one on views would end HOT
-- updates for every video.stats event (see 0023), so a job rewrites this list
-- every few minutes. While it is empty, every match is ranked as before.
--
-- It only nominates. Eligibility, sensitivity and the match itself are checked
-- against search.documents on every search, so there is no foreign key either.
CREATE TABLE search.popular_documents (
    position INT PRIMARY KEY, -- 1 is the most viewed
    video_id UUID NOT NULL
);
