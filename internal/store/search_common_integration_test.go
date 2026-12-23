//go:build integration

package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/search"
	"github.com/vidra/vidra-search/internal/store"
	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// The list must exist wherever a word can be common, and not cost a refresh elsewhere.
func TestIntegrationPopularListStartsWhereWordsCanBeCommon(t *testing.T) {
	if store.PopularMinDocuments != search.CommonMatches {
		t.Fatalf("list kept above %d documents, words common from %d", store.PopularMinDocuments, search.CommonMatches)
	}
}

// With a window over every document, SearchCommon must return exactly the word
// matches SearchSimple returns: same filters, scores and order.
func TestIntegrationSearchCommonRanksLikeSearchSimple(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seedSearchable(t, env)
	if _, err := env.store.RefreshPopularDocuments(ctx, 0, 1); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	str := func(s string) *string { return &s }
	matched := 0
	for _, query := range []string{"sunset", "sunset launch", "sun", "su", "harbour tv", "sun or launch", "a", "zzqxv"} {
		words := map[uuid.UUID]bool{}
		rows, err := env.store.Pool.Query(ctx, `SELECT video_id FROM search.documents WHERE tsv @@ websearch_to_tsquery('simple', $1)`, query)
		if err != nil {
			t.Fatalf("matches: %v", err)
		}
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan: %v", err)
			}
			words[id] = true
		}
		for i, p := range []sqlcgen.SearchSimpleParams{
			{}, {HideSensitive: true}, {Tag: str("sunset")}, {Category: str("music")}, {Language: str("en")}, {License: str("7")},
		} {
			// One transaction, so both statements see the same now().
			tx, err := env.store.Pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			q := sqlcgen.New(tx)
			p.Query, p.Lim = query, 1000
			all, err := q.SearchSimple(ctx, p)
			if err != nil {
				t.Fatalf("SearchSimple: %v", err)
			}
			var want []sqlcgen.SearchCommonRow
			for _, r := range all {
				if words[r.VideoID] {
					want = append(want, sqlcgen.SearchCommonRow{VideoID: r.VideoID, Score: r.Score})
				}
			}
			for j := range want {
				want[j].Pool = int64(len(want))
			}
			matched += len(want)
			count := sqlcgen.CountWordMatchesParams{Query: query, HideSensitive: p.HideSensitive, Tag: p.Tag,
				Category: p.Category, Language: p.Language, License: p.License, Ceiling: 1000}
			if n, err := q.CountWordMatches(ctx, count); err != nil || int(n) != len(want) {
				t.Errorf("query %q filter %d: counted %d (%v), want %d", query, i, n, err, len(want))
			}
			count.Ceiling = 3
			if n, err := q.CountWordMatches(ctx, count); err != nil || int(n) != min(3, len(want)) {
				t.Errorf("query %q filter %d: counted %d (%v) with a ceiling of 3", query, i, n, err)
			}
			for _, page := range [][2]int32{{0, 1000}, {3, 5}} {
				got, err := q.SearchCommon(ctx, sqlcgen.SearchCommonParams{Query: query, HideSensitive: p.HideSensitive, Tag: p.Tag,
					Category: p.Category, Language: p.Language, License: p.License, Newest: 1000, Each: 1000, Off: page[0], Lim: page[1]})
				if err != nil {
					t.Fatalf("SearchCommon: %v", err)
				}
				from := min(int(page[0]), len(want))
				if wantPage := want[from:min(from+int(page[1]), len(want))]; fmt.Sprint(got) != fmt.Sprint(wantPage) {
					t.Errorf("query %q filter %d page %v\n got %v\nwant %v", query, i, page, got, wantPage)
				}
			}
			_ = tx.Rollback(ctx)
		}
	}
	if matched < 500 {
		t.Fatalf("only %d matches in all; too few to prove much", matched)
	}
}

func TestIntegrationSearchCommonPool(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	// 1 is the newest. 90 and 91 are the most viewed, 95 is titled exactly like
	// the query, 2 does not match, and 92 is viewed but does not match either.
	if _, err := env.store.Pool.Exec(ctx, `INSERT INTO search.documents (video_id, title, eligible, views, published_at, source_updated_at)
		SELECT ('00000000-0000-0000-0000-' || lpad(g::text, 12, '0'))::uuid,
		       CASE WHEN g IN (2, 92) THEN 'other' WHEN g = 95 THEN 'Sunset' ELSE 'sunset number ' || g END,
		       true, CASE WHEN g BETWEEN 90 AND 92 THEN 1000 ELSE 0 END, now() - g * interval '1 day', now()
		FROM generate_series(1, 100) g`); err != nil {
		t.Fatalf("insert documents: %v", err)
	}
	id := func(n int) uuid.UUID { return uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", n)) }
	each := int32(100)
	expect := func(step string, want ...int) {
		t.Helper()
		rows, err := env.store.Queries().SearchCommon(ctx, sqlcgen.SearchCommonParams{Query: "sunset", HideSensitive: true, Newest: 4, Each: each, Lim: 100})
		if err != nil {
			t.Fatalf("SearchCommon: %v", err)
		}
		got := map[uuid.UUID]bool{}
		for _, r := range rows {
			got[r.VideoID] = true
		}
		ok := len(rows) == len(want)
		for _, n := range want {
			ok = ok && got[id(n)]
		}
		if !ok {
			t.Errorf("%s: ranked %v, want %v", step, rows, want)
		}
	}

	expect("before the first refresh")
	if n, err := env.store.RefreshPopularDocuments(ctx, 99, 3); err != nil || n != 3 {
		t.Fatalf("refresh stored %d (%v), want 3", n, err)
	}
	expect("refreshed", 1, 3, 4, 90, 91, 95)
	each = 1
	expect("one from each: the newest and the most viewed", 1, 90, 95)
	each = 100
	if _, err := env.store.Pool.Exec(ctx, `UPDATE search.documents SET eligible = eligible AND video_id <> $1,
		is_sensitive = video_id = $2 WHERE video_id IN ($1, $2)`, id(90), id(91)); err != nil {
		t.Fatalf("take down: %v", err)
	}
	expect("one taken down and one marked sensitive since the refresh", 1, 3, 4, 95)
	if n, err := env.store.RefreshPopularDocuments(ctx, 99, 3); err != nil || n != 0 {
		t.Fatalf("a catalogue at the minimum stored %d (%v), want 0", n, err)
	}
	expect("after shrinking")
}
