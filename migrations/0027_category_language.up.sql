-- 0027: find the videos sharing both the category and the language of another.
--
-- Related videos put those sharing a tag as well first. The tag index alone
-- leads to every video with the tag, most of them in other categories or
-- languages; combined with this one, only the wanted ones are read.
--
-- Not partial, for the reason given in 0025.
CREATE INDEX documents_category_language_idx
    ON search.documents (category, language);
