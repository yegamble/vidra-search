//go:build integration

package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// homeRecentReference is HomeRecent as it was before migration 0022: one sort
// over every eligible document. The indexed statement must return its rows.
const homeRecentReference = `SELECT d.video_id
	FROM search.documents d
	WHERE d.eligible
	  AND (NOT $1::bool OR NOT d.is_sensitive)
	  AND ($2::uuid[] IS NULL OR d.video_id <> ALL($2::uuid[]))
	ORDER BY ($3::text IS NOT NULL AND d.language = $3) DESC,
	         d.published_at DESC NULLS LAST, d.video_id
	LIMIT $4`

func TestIntegrationHomeRecentMatchesTheFullSort(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// 300 documents over few enough dates to tie, with missing languages and
	// dates, sensitive ones, ineligible ones, and one rare language.
	if _, err := env.store.Pool.Exec(ctx, `INSERT INTO search.documents
		(video_id, title, eligible, is_sensitive, language, published_at, source_updated_at)
		SELECT md5(g::text)::uuid, 'recent', g % 11 <> 0, g % 5 = 0,
		       CASE WHEN g % 100 = 1 THEN 'is' WHEN g % 9 = 0 THEN NULL WHEN g % 2 = 0 THEN 'en' ELSE 'fr' END,
		       CASE WHEN g % 7 = 0 THEN NULL ELSE timestamptz '2026-01-01' + (g % 40) * interval '1 hour' END,
		       now()
		FROM generate_series(1, 300) g`); err != nil {
		t.Fatalf("insert documents: %v", err)
	}

	str := func(s string) *string { return &s }
	exclude := []uuid.UUID{}
	rows, err := env.store.Pool.Query(ctx, `SELECT video_id FROM search.documents WHERE language = 'en' ORDER BY published_at DESC NULLS LAST LIMIT 4`)
	if err != nil {
		t.Fatalf("pick excluded: %v", err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		exclude = append(exclude, id)
	}
	rows.Close()

	for _, lang := range []*string{nil, str("en"), str("is"), str("xx")} {
		for _, hide := range []bool{false, true} {
			for _, ex := range [][]uuid.UUID{nil, exclude} {
				for _, lim := range []int32{1, 5, 30, 40, 170, 1000} {
					name := "none"
					if lang != nil {
						name = *lang
					}
					t.Run(fmt.Sprintf("%s/hide=%t/exclude=%d/limit=%d", name, hide, len(ex), lim), func(t *testing.T) {
						rows, err := env.store.Pool.Query(ctx, homeRecentReference, hide, ex, lang, lim)
						if err != nil {
							t.Fatalf("reference: %v", err)
						}
						defer rows.Close()
						want := []uuid.UUID{}
						for rows.Next() {
							var id uuid.UUID
							if err := rows.Scan(&id); err != nil {
								t.Fatalf("scan: %v", err)
							}
							want = append(want, id)
						}
						got, err := env.store.Queries().HomeRecent(ctx, sqlcgen.HomeRecentParams{
							HideSensitive: hide, Exclude: ex, Language: lang, Lim: lim,
						})
						if err != nil {
							t.Fatalf("HomeRecent: %v", err)
						}
						ids := make([]uuid.UUID, 0, len(got))
						for _, r := range got {
							ids = append(ids, r.VideoID)
						}
						if len(want) == 0 || !slices.Equal(ids, want) {
							t.Fatalf("got %d rows, want %d\n got %v\nwant %v", len(ids), len(want), ids, want)
						}
					})
				}
			}
		}
	}
}
