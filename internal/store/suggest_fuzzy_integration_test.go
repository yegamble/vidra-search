//go:build integration

package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// suggestTitleFuzzyReference is SuggestTitleFuzzy as it was before the index
// could tell how many trigrams a title has.
const suggestTitleFuzzyReference = `SELECT DISTINCT ON (lower(d.title)) d.title,
       similarity(lower(d.title), $1::text)::real AS sim,
       d.views, d.video_id
FROM search.documents d
WHERE d.eligible
  AND (NOT $2::bool OR NOT d.is_sensitive)
  AND lower(d.title) % $1::text
  AND similarity(lower(d.title), $1::text) >= 0.35
ORDER BY lower(d.title), sim DESC
LIMIT $3::int`

// The titles are every prefix, and every tail, of a few phrases, so for each query
// some sit on either side of the similarity threshold because they are too short,
// and some because they are too long.
func TestIntegrationSuggestTitleFuzzyMatchesTheUnboundedStatement(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	if _, err := env.store.Pool.Exec(ctx, `INSERT INTO search.documents (video_id, title, eligible, is_sensitive, views, source_updated_at)
		SELECT gen_random_uuid(), title, row_number() OVER (ORDER BY title) % 9 <> 0, row_number() OVER (ORDER BY title) % 7 = 0, 1, now()
		FROM (SELECT DISTINCT CASE side WHEN 1 THEN left(p, n) ELSE right(p, n) END AS title
		      FROM unnest(ARRAY['Sunset launch over the long harbour wall', 'Restoration of a wooden boat', 'aaaaaaaaaaaaaaaaaaaaaaaa', '日の出 日本 sunrise']) p,
		           generate_series(1, 40) n, generate_series(1, 2) side) titles
		WHERE title <> ''`); err != nil {
		t.Fatalf("insert documents: %v", err)
	}
	seen := 0
	for _, q := range []string{"s", "su", "sun", "sunsett", "sunste", "sunset", "restoratoin", "restoraton", "sun sunsetty", "sunset lanch", "sunset launch ovr", "wooden baot restoration", "harbor", "aaaa", "日の出", "!!", ""} {
		for _, hide := range []bool{true, false} {
			for _, lim := range []int32{1000, 7} {
				rows, err := env.store.Pool.Query(ctx, suggestTitleFuzzyReference, q, hide, lim)
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				want, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sqlcgen.SuggestTitleFuzzyRow])
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				got, err := env.store.Queries().SuggestTitleFuzzy(ctx, sqlcgen.SuggestTitleFuzzyParams{Q: q, HideSensitive: hide, Lim: lim})
				if err != nil {
					t.Fatalf("SuggestTitleFuzzy: %v", err)
				}
				seen += len(want)
				if len(got) != len(want) || len(want) > 0 && fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%q hide %v limit %d: %d rows, want %d\n got %v\nwant %v", q, hide, lim, len(got), len(want), got, want)
				}
			}
		}
	}
	if seen < 200 {
		t.Fatalf("only %d rows; too few to prove much", seen)
	}
}
