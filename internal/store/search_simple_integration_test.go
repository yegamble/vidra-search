//go:build integration

package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// searchSimpleReference is SearchSimple as it was with its matches in one OR,
// without the page. Its rows are every hit in order, so their number is what
// SearchSimpleCount returned.
const searchSimpleReference = `WITH q AS (
    SELECT websearch_to_tsquery('simple', $1::text) AS tsq
)
SELECT d.video_id,
    ( 0.5 * ts_rank_cd(d.tsv, q.tsq)
    + 0.2 * COALESCE(similarity(lower(d.title), $1::text), 0)
    + 0.1 * (
        (CASE WHEN lower(d.title) = $1::text THEN 1.0 ELSE 0.0 END)
      + (CASE WHEN lower(coalesce(d.channel_name, '')) = $1::text THEN 0.5 ELSE 0.0 END)
      + (CASE WHEN $1::text = ANY(SELECT lower(x) FROM unnest(d.tags) AS x) THEN 0.5 ELSE 0.0 END)
      )
    + 0.1 * (ln(1 + d.views) / 20.0)
    + 0.1 * exp(-ln(2) * (EXTRACT(EPOCH FROM (now() - COALESCE(d.published_at, d.source_updated_at))) / 2592000.0))
    )::double precision AS score
FROM search.documents d, q
WHERE d.eligible
  AND (NOT $2::bool OR NOT d.is_sensitive)
  AND (
        d.tsv @@ q.tsq
     OR lower(d.title) % $1::text
     OR d.tags @> ARRAY[$1::text]
     OR lower(d.channel_name) = $1::text
      )
  AND ($3::text IS NULL OR $3 = ANY(d.tags))
  AND ($4::text IS NULL OR d.category = $4)
  AND ($5::text IS NULL OR d.language = $5)
  AND ($6::text IS NULL OR d.license = $6)
ORDER BY score DESC, d.published_at DESC NULLS LAST, d.video_id`

func seedSearchable(t *testing.T, env *testEnv) {
	t.Helper()
	// Every title with every channel and tag set, so documents match in one,
	// several, or all of the ways, and scores tie. The titles sit on both sides
	// of the similarity threshold for short queries; "aaaaaaaaaaaaaaaa" is long
	// with few trigrams; "su.abcdef" is exactly at the threshold for "su", as a host
	// name full-text does not split. "sea" and "sunset.harbour.com on" have nearly the
	// fewest and the most trigrams that can resemble "sea sunsetty" and "sunset". "!!" and "-sunset" are found only as a tag or
	// channel, never as words. The other tags are ones a text cast could mangle.
	if _, err := env.store.Pool.Exec(context.Background(), `INSERT INTO search.documents
		(video_id, title, channel_name, tags, eligible, is_sensitive, category, language, license, views, published_at, source_updated_at)
		SELECT md5(t.n || '/' || c.n || '/' || g.n)::uuid, t.title, c.name, g.tags,
		       (t.n + c.n + g.n) % 11 <> 0, (t.n + g.n) % 5 = 0,
		       CASE WHEN t.n % 2 = 0 THEN 'music' END, CASE WHEN g.n % 2 = 0 THEN 'en' ELSE 'fr' END, CASE WHEN c.n = 1 THEN '7' END,
		       (t.n * 37 + c.n) % 3 * 1000,
		       CASE WHEN t.n % 7 <> 0 THEN date_trunc('day', now()) - (t.n % 4) * interval '9 days' END,
		       date_trunc('day', now()) - interval '40 days'
		FROM unnest(ARRAY['su', 'Sun', 'sun', 'sung', 'sum up', 'suns out', 'sun sea', 'the sun', 'sun and sea', 'Sunset', 'sunsets', 'sunset launch',
		                  'launch at sunset', 'sunset over the long harbour wall', 'unrelated words entirely', 'aaaaaaaaaaaaaaaa', 'aa', 'a', '日の出', '日本',
		                  'null', 'su.com', 'su.abcdef', 'c++', 'rock, paper', '50%', 'éclair', 'Éclairs',
		                  'sea', 'sunset.harbour.com on']) WITH ORDINALITY t(title, n),
		     (VALUES (1, 'Sunset'), (2, 'Harbour TV'), (3, NULL), (4, '!!')) c(n, name),
		     (VALUES (1, '{}'::text[]), (2, ARRAY['sunset', 'SU']), (3, ARRAY['rock, paper', 'NULL', 'a"b', 'c\\d', '{x}', '', ' sun ']),
		             (4, ARRAY['sunset launch', 'C++', 'Éclair', NULL]), (5, ARRAY['!!', '-sunset'])) g(n, tags)`); err != nil {
		t.Fatalf("insert documents: %v", err)
	}
}

func TestIntegrationSearchSimpleMatchesTheSingleOrStatement(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seedSearchable(t, env)

	str := func(s string) *string { return &s }
	filters := []sqlcgen.SearchSimpleParams{
		{}, {HideSensitive: true}, {Tag: str("sunset")}, {Category: str("music")}, {Language: str("en")}, {License: str("7")},
		{HideSensitive: true, Tag: str("sunset"), Category: str("music"), Language: str("en"), License: str("7")},
	}
	matched := 0
	for _, query := range []string{
		"a", "aa", "aaa", "s", "su", "sun", "suns", "sunset", "sunsett", "sea sunset", "sea sunsetty", "sea sunsettyy", "sunset launch", "launch", "-sunset", "sun or launch", `"sunset launch"`,
		"harbour tv", "日", "日本", "日の出", "null", "c++", "rock, paper", `a"b`, `c\d`, "{x}", "50%", "éclair", "the", "zzqxv", "!!",
	} {
		for i, p := range filters {
			// One transaction, so both statements see the same now().
			tx, err := env.store.Pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			rows, err := tx.Query(ctx, searchSimpleReference, query, p.HideSensitive, p.Tag, p.Category, p.Language, p.License)
			if err != nil {
				t.Fatalf("reference: %v", err)
			}
			var want []sqlcgen.SearchSimpleRow
			for rows.Next() {
				var id uuid.UUID
				var score float64
				if err := rows.Scan(&id, &score); err != nil {
					t.Fatalf("scan: %v", err)
				}
				want = append(want, sqlcgen.SearchSimpleRow{VideoID: id, Score: score})
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("reference: %v", err)
			}
			for j := range want {
				want[j].Total = int64(len(want))
			}
			matched += len(want)

			p.Query = query
			for _, page := range [][2]int32{{0, 1000}, {0, 5}, {3, 10}} {
				p.Off, p.Lim = page[0], page[1]
				got, err := sqlcgen.New(tx).SearchSimple(ctx, p)
				if err != nil {
					t.Fatalf("SearchSimple: %v", err)
				}
				from := min(int(p.Off), len(want))
				wantPage := want[from:min(from+int(p.Lim), len(want))]
				if fmt.Sprint(got) != fmt.Sprint(wantPage) {
					t.Errorf("query %q filter %d offset %d limit %d: %d rows, want %d\n got %v\nwant %v",
						query, i, p.Off, p.Lim, len(got), len(wantPage), got, wantPage)
				}
			}
			_ = tx.Rollback(ctx)
		}
	}
	if matched < 1000 {
		t.Fatalf("the queries matched %d rows in all; too few to prove much", matched)
	}
}
