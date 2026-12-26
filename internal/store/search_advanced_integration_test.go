//go:build integration

package store_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// searchAdvancedReference is SearchAdvancedRecall as it was with its matches in
// one OR and every column computed for every match.
const searchAdvancedReference = `WITH q AS (
    SELECT websearch_to_tsquery('simple', $1::text) AS tsq
),
recall AS (
    SELECT d.video_id
    FROM search.documents d, q
    WHERE d.eligible
      AND (NOT $2::bool OR NOT d.is_sensitive)
      AND (
            d.tsv @@ q.tsq
         OR lower(d.title) % $1::text
         OR d.tags @> ARRAY[$1::text]
         OR lower(d.channel_name) = $1::text
          )
    UNION
    SELECT qve.video_id
    FROM search.query_video_engagement qve
    JOIN search.documents d ON d.video_id = qve.video_id
    WHERE qve.normalized_query = $1::text
      AND qve.clicks > 0
      AND d.eligible
      AND (NOT $2::bool OR NOT d.is_sensitive)
)
SELECT d.video_id, d.channel_id, d.language, d.category, d.tags,
       d.views, d.published_at, d.source_updated_at,
       ts_rank_cd(d.tsv, q.tsq)::double precision AS ts_rank,
       COALESCE(similarity(lower(d.title), $1::text), 0)::double precision AS trgm_sim,
       ( (CASE WHEN lower(d.title) = $1::text THEN 1.0 ELSE 0.0 END)
       + (CASE WHEN lower(coalesce(d.channel_name, '')) = $1::text THEN 0.5 ELSE 0.0 END)
       + (CASE WHEN $1::text = ANY(SELECT lower(x) FROM unnest(d.tags) AS x) THEN 0.5 ELSE 0.0 END)
       )::double precision AS exact_flags,
       COALESCE(qve.impressions, 0)::bigint AS impressions,
       COALESCE(qve.clicks, 0)::bigint AS clicks,
       COALESCE(qve.meaningful_watches, 0)::bigint AS meaningful_watches
FROM search.documents d
CROSS JOIN q
JOIN recall r ON r.video_id = d.video_id
LEFT JOIN search.query_video_engagement qve
       ON qve.normalized_query = $1::text AND qve.video_id = d.video_id
WHERE ($3::text IS NULL OR $3 = ANY(d.tags))
  AND ($4::text IS NULL OR d.category = $4)
  AND ($5::text IS NULL OR d.language = $5)
  AND ($6::text IS NULL OR d.license = $6)
ORDER BY ts_rank DESC, d.views DESC, d.video_id
LIMIT $7::int`

func TestIntegrationSearchAdvancedRecallMatchesTheSingleOrStatement(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seedSearchable(t, env)
	// Go cannot read a NULL tag back, and the catalogue cannot send one.
	if _, err := env.store.Pool.Exec(ctx, `UPDATE search.documents SET tags = array_remove(tags, NULL)`); err != nil {
		t.Fatalf("clean tags: %v", err)
	}
	// Clicks on videos that match in every way and in none, some without clicks.
	if _, err := env.store.Pool.Exec(ctx, `INSERT INTO search.query_video_engagement (normalized_query, video_id, impressions, clicks, meaningful_watches)
		SELECT q, video_id, 20, row_number() OVER (PARTITION BY q ORDER BY video_id) % 3, 1
		FROM search.documents, unnest(ARRAY['sun', 'sunset', 'zzqxv', '!!', 'harbour tv', 'c++']) q
		WHERE views > 0`); err != nil {
		t.Fatalf("insert engagement: %v", err)
	}

	str := func(s string) *string { return &s }
	filters := []sqlcgen.SearchAdvancedRecallParams{
		{}, {HideSensitive: true}, {Tag: str("sunset")}, {Category: str("music")}, {Language: str("en")}, {License: str("7")},
		{HideSensitive: true, Tag: str("sunset"), Category: str("music"), Language: str("en"), License: str("7")},
	}
	matched, clicked := 0, 0
	for _, query := range []string{
		"a", "aa", "aaa", "s", "su", "sun", "suns", "sunset", "sunsett", "sea sunset", "sea sunsetty", "sea sunsettyy", "sunset launch", "launch", "-sunset", "sun or launch", `"sunset launch"`,
		"harbour tv", "日", "日本", "日の出", "null", "c++", "rock, paper", `a"b`, `c\d`, "{x}", "50%", "éclair", "the", "zzqxv", "!!",
	} {
		for i, p := range filters {
			for _, lim := range []int32{1000, 7} {
				p.Query, p.Lim = query, lim
				rows, err := env.store.Pool.Query(ctx, searchAdvancedReference, p.Query, p.HideSensitive, p.Tag, p.Category, p.Language, p.License, p.Lim)
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				want, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sqlcgen.SearchAdvancedRecallRow])
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				got, err := env.store.Queries().SearchAdvancedRecall(ctx, p)
				if err != nil {
					t.Fatalf("SearchAdvancedRecall: %v", err)
				}
				matched += len(want)
				for _, w := range want {
					if w.Clicks > 0 {
						clicked++
					}
				}
				if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
					t.Errorf("query %q filter %d limit %d: %d rows, want %d\n got %v\nwant %v", query, i, lim, len(got), len(want), got, want)
				}
			}
		}
	}
	if matched < 1000 || clicked < 100 {
		t.Fatalf("matched %d rows, %d of them clicked; too few to prove much", matched, clicked)
	}
}
