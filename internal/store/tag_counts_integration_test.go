//go:build integration

package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
	"github.com/vidra/vidra-search/internal/suggest"
)

func TestIntegrationTagCountsMatchTheLiveCount(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	q := env.store.Queries()

	// Tags in mixed case, with a LIKE metacharacter, repeated within one
	// document, only on sensitive documents, and only on ineligible ones.
	if _, err := env.store.Pool.Exec(ctx, `INSERT INTO search.documents
		(video_id, title, eligible, is_sensitive, views, tags, source_updated_at)
		SELECT md5(g::text)::uuid, 'tagged', g % 11 <> 0, g % 4 = 0, g % 5 * 10,
		       array_remove(ARRAY[
		           CASE WHEN g % 2 = 0 THEN 'music' ELSE 'Music' END,
		           CASE WHEN g % 3 = 0 THEN 'musical' END,
		           CASE WHEN g % 5 = 0 THEN 'mu_sic' END,
		           CASE WHEN g % 7 = 0 THEN 'mud' END, CASE WHEN g % 14 = 0 THEN 'mud' END,
		           CASE WHEN g % 4 = 0 THEN 'muted' END,
		           CASE WHEN g % 11 = 0 THEN 'mural' END,
		           CASE WHEN g = 1 THEN 'musk' END], NULL), now()
		FROM generate_series(1, 200) g`); err != nil {
		t.Fatalf("insert documents: %v", err)
	}
	refresh := func(minDocuments int32, wantReady bool) {
		t.Helper()
		// Twice: a second refresh must replace the rows, not add to them.
		for range 2 {
			if _, err := env.store.RefreshTagCounts(ctx, minDocuments); err != nil {
				t.Fatalf("refresh: %v", err)
			}
		}
		if ready, err := q.TagCountsReady(ctx); err != nil || ready != wantReady {
			t.Fatalf("ready = %t (%v), want %t", ready, err, wantReady)
		}
	}

	refresh(100, true)
	escape := strings.NewReplacer(`_`, `\_`)
	for _, prefix := range []string{"m", "mu", "music", "mu_", "mud", "mural", "x"} {
		for _, hide := range []bool{false, true} {
			for _, lim := range []int32{2, 15} {
				live, err := q.SuggestTagPrefix(ctx, sqlcgen.SuggestTagPrefixParams{HideSensitive: hide, Prefix: escape.Replace(prefix) + "%", Lim: lim})
				if err != nil {
					t.Fatalf("SuggestTagPrefix: %v", err)
				}
				counted, err := q.SuggestCountedTagPrefix(ctx, sqlcgen.SuggestCountedTagPrefixParams{HideSensitive: hide, Prefix: prefix, Lim: lim})
				if err != nil {
					t.Fatalf("SuggestCountedTagPrefix: %v", err)
				}
				if fmt.Sprint(counted) != fmt.Sprint(live) {
					t.Errorf("prefix %q hide=%t limit=%d\n got %v\nwant %v", prefix, hide, lim, counted, live)
				}
			}
		}
	}

	// After the refresh: a tag's witness is taken down, another tag loses all of
	// its documents, and a third is left with sensitive ones only.
	suggested := func(prefix string) (tags []string) {
		t.Helper()
		for _, s := range env.sugg.Suggest(ctx, suggest.Request{Query: prefix, HideSensitive: true}).Suggestions {
			tags = append(tags, s.Text)
			var shown bool
			if err := env.store.Pool.QueryRow(ctx, `SELECT eligible AND NOT is_sensitive AND $2 = ANY (tags)
				FROM search.documents WHERE video_id = $1`, s.VideoID, s.Text).Scan(&shown); err != nil || !shown {
				t.Errorf("%q is backed by %s, which may not be shown (%v)", s.Text, s.VideoID, err)
			}
		}
		return tags
	}
	if got := suggested("musical"); !slices.Contains(got, "musical") {
		t.Fatalf("suggestions = %v, want musical among them", got)
	}
	for _, sql := range []string{
		`UPDATE search.documents SET eligible = false WHERE video_id = (SELECT video_id FROM search.tag_counts WHERE tag = 'musical' AND NOT is_sensitive)`,
		`UPDATE search.documents SET eligible = false WHERE 'musk' = ANY (tags)`,
		`UPDATE search.documents SET is_sensitive = true WHERE 'mud' = ANY (tags)`,
	} {
		if _, err := env.store.Pool.Exec(ctx, sql); err != nil {
			t.Fatalf("update: %v", err)
		}
	}
	if err := env.cache.Client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush the suggestion cache: %v", err)
	}
	if got := suggested("musical"); !slices.Contains(got, "musical") {
		t.Errorf("musical vanished with its witness although other videos carry it: %v", got)
	}
	for _, gone := range []string{"musk", "mud"} {
		if got := suggested(gone); slices.Contains(got, gone) {
			t.Errorf("%q is still suggested although no showable video carries it", gone)
		}
	}

	refresh(200, false)
	var n int
	if err := env.store.Pool.QueryRow(ctx, `SELECT count(*) FROM search.tag_counts`).Scan(&n); err != nil || n != 0 {
		t.Errorf("a small catalogue stored %d rows (%v), want 0", n, err)
	}
	if got := suggested("musical"); !slices.Contains(got, "musical") {
		t.Errorf("live suggestions = %v, want musical among them", got)
	}
}
