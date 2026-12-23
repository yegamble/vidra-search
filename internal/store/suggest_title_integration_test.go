//go:build integration

package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// suggestTitleReference is SuggestTitlePrefix as it was: every title under the
// prefix, sorted. COLLATE "C" and the video_id tiebreak make explicit the order
// the index walk returns; the old statement left both to the database.
const suggestTitleReference = `SELECT DISTINCT ON (lower(d.title) COLLATE "C") d.title, d.views, d.video_id
	FROM search.documents d
	WHERE d.eligible
	  AND (NOT $1::bool OR NOT d.is_sensitive)
	  AND lower(d.title) LIKE $2::text
	ORDER BY lower(d.title) COLLATE "C", d.views DESC, d.video_id
	LIMIT $3`

func TestIntegrationSuggestTitlePrefixMatchesTheFullSort(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Repeated titles in mixed case with tied views, punctuation that collations
	// reorder, LIKE metacharacters, non-ASCII, and a title equal to the prefix.
	titles := []string{"Sun", "sun", "SUN", "Sun Rise", "sun-rise", "Sunrise", "sunset", "Sunset 2", "sunset 10",
		"sun_burn", "sunXburn", "sun%", "sun% off", "sun\\down", "sunét", "Sun 日の出", "sun 😀", "supper", "sum", "éclair", "Éclair 2", "zebra"}
	for i, title := range titles {
		for j := range 6 {
			if _, err := env.store.Pool.Exec(ctx, `INSERT INTO search.documents
				(video_id, title, eligible, is_sensitive, views, source_updated_at)
				VALUES (md5($1::text)::uuid, $2, $3, $4, $5, now())`,
				fmt.Sprint(i, "/", j), title, j != 5, j == 4 || i%5 == 0, (j%3)*100); err != nil {
				t.Fatalf("insert document: %v", err)
			}
		}
	}

	escape := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	matched := 0
	for _, prefix := range []string{"s", "su", "sun", "sun ", "sun_", "sun%", `sun\`, "sunset", "sunset 2", "sun 日", "é", "zebra", "zebras", "%", "_"} {
		for _, hide := range []bool{false, true} {
			for _, lim := range []int32{1, 3, 15, 100} {
				rows, err := env.store.Pool.Query(ctx, suggestTitleReference, hide, escape.Replace(prefix)+"%", lim)
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				want := []sqlcgen.SuggestTitlePrefixRow{}
				for rows.Next() {
					var r sqlcgen.SuggestTitlePrefixRow
					if err := rows.Scan(&r.Title, &r.Views, &r.VideoID); err != nil {
						t.Fatalf("scan: %v", err)
					}
					want = append(want, r)
				}
				rows.Close()
				got, err := env.store.Queries().SuggestTitlePrefix(ctx, sqlcgen.SuggestTitlePrefixParams{
					HideSensitive: hide, Prefix: prefix, Lim: lim,
				})
				if err != nil {
					t.Fatalf("SuggestTitlePrefix: %v", err)
				}
				matched += len(want)
				if !slices.Equal(got, want) {
					t.Errorf("prefix %q hide=%t limit=%d\n got %v\nwant %v", prefix, hide, lim, got, want)
				}
			}
		}
	}
	if matched == 0 {
		t.Fatal("no prefix matched anything; the comparison proved nothing")
	}
}
