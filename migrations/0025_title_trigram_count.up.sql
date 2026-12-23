-- 0025: find the titles short enough to resemble a very short query.
--
-- A title can only pass the 0.3 similarity test if its number of distinct
-- trigrams is within 0.3x to 1/0.3x of the query's: for "su" (3 trigrams), at
-- most 10. The trigram index cannot use that. It offers every title sharing a
-- trigram (650,000 of 2M for "su"), and nearly all of them are read and
-- rejected. This index starts from the short titles instead.
--
-- Not partial: a WHERE eligible index is also picked as an eligibility filter
-- by statements that gain nothing from it.
CREATE INDEX documents_title_trigram_count_idx
    ON search.documents (cardinality(show_trgm(lower(title))));
