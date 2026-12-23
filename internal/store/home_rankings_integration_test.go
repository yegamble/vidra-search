//go:build integration

package store_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/recommendation"
	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// seedRankable inserts 400 documents with tied views and dates, missing
// languages and dates, and ineligible and sensitive ones. The sensitive ones
// have the most views, so they crowd the head of both orders.
func seedRankable(t *testing.T, env *testEnv) {
	t.Helper()
	if _, err := env.store.Pool.Exec(context.Background(), `INSERT INTO search.documents
		(video_id, channel_id, title, eligible, is_sensitive, language, views, published_at, source_updated_at)
		SELECT md5(g::text)::uuid, md5('c' || g % 90)::uuid, 'ranked', g % 11 <> 0, g % 4 = 0,
		       CASE WHEN g % 9 = 0 THEN NULL WHEN g % 2 = 0 THEN 'en' ELSE 'fr' END,
		       CASE WHEN g % 4 = 0 THEN 100000 + g % 7 ELSE g % 13 * 50 END,
		       CASE WHEN g % 7 = 0 THEN NULL ELSE date_trunc('hour', now()) - (g % 40) * interval '5 hours' END,
		       date_trunc('hour', now()) - interval '9 days'
		FROM generate_series(1, 400) g`); err != nil {
		t.Fatalf("insert documents: %v", err)
	}
}

func TestIntegrationHomeRankingsMatchTheLiveOrders(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seedRankable(t, env)
	const depth = 30
	if _, err := env.store.RefreshHomeRankings(ctx, 100, depth); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	q := env.store.Queries()

	en, none := "en", "xx"
	for _, hide := range []bool{false, true} {
		for _, lang := range []*string{nil, &en, &none} {
			live, err := q.HomeTrending(ctx, sqlcgen.HomeTrendingParams{HideSensitive: hide, Language: lang, Lim: depth})
			if err != nil {
				t.Fatalf("HomeTrending: %v", err)
			}
			ranked, err := q.RankedTrending(ctx, sqlcgen.RankedTrendingParams{HideSensitive: hide, Language: lang, Lim: depth})
			if err != nil {
				t.Fatalf("RankedTrending: %v", err)
			}
			want, got := []uuid.UUID{}, []uuid.UUID{}
			for _, r := range live {
				want = append(want, r.VideoID)
			}
			for _, r := range ranked {
				got = append(got, r.VideoID)
			}
			if len(want) != depth || !slices.Equal(got, want) {
				t.Errorf("trending hide=%t lang=%v\n got %v\nwant %v", hide, lang, got, want)
			}
		}
		top, err := q.PopularEligible(ctx, sqlcgen.PopularEligibleParams{HideSensitive: hide, Lim: 3})
		if err != nil {
			t.Fatalf("PopularEligible: %v", err)
		}
		for _, exclude := range [][]uuid.UUID{nil, {top[0].VideoID, top[2].VideoID}} {
			lim := int32(depth - len(exclude))
			live, err := q.PopularEligible(ctx, sqlcgen.PopularEligibleParams{HideSensitive: hide, Exclude: exclude, Lim: lim})
			if err != nil {
				t.Fatalf("PopularEligible: %v", err)
			}
			ranked, err := q.RankedPopular(ctx, sqlcgen.RankedPopularParams{HideSensitive: hide, Exclude: exclude, Lim: lim})
			if err != nil {
				t.Fatalf("RankedPopular: %v", err)
			}
			if len(live) != int(lim) || fmt.Sprint(ranked) != fmt.Sprint(live) {
				t.Errorf("popular hide=%t exclude=%d\n got %v\nwant %v", hide, len(exclude), ranked, live)
			}
		}
	}
}

func TestIntegrationHomeRankingsAreInvisibleToTheHomeFeed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seedRankable(t, env)
	home := func() recommendation.Response {
		t.Helper()
		resp, err := env.rec.Home(ctx, recommendation.HomeRequest{Limit: 12, HideSensitive: true, Lang: "en"})
		if err != nil {
			t.Fatalf("Home: %v", err)
		}
		if len(resp.Items) != 12 {
			t.Fatalf("Home returned %d items, want 12", len(resp.Items))
		}
		return resp
	}
	stored := func() (n int) {
		t.Helper()
		if err := env.store.Pool.QueryRow(ctx, `SELECT count(*) FROM search.home_rankings`).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	live := home()
	if _, err := env.store.RefreshHomeRankings(ctx, 100, 40); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if stored() == 0 {
		t.Fatal("refresh stored nothing")
	}
	if ranked := home(); !reflect.DeepEqual(ranked, live) {
		t.Errorf("home changed once ranked\n got %v\nwant %v", ranked, live)
	}

	// Taken down or marked sensitive AFTER the refresh: gone from the next
	// request. Enough of them that the ranking runs short and Home ranks live.
	for i, change := range []string{"eligible = false", "is_sensitive = true"} {
		gone := home().Items
		for _, it := range gone {
			if _, err := env.store.Pool.Exec(ctx, `UPDATE search.documents SET `+change+` WHERE video_id = $1`, it.VideoID); err != nil {
				t.Fatalf("update: %v", err)
			}
		}
		for _, now := range home().Items {
			for _, was := range gone {
				if now.VideoID == was.VideoID {
					t.Errorf("change %d (%s): %s is still recommended", i, change, now.VideoID)
				}
			}
		}
	}

	// Refreshing again replaces the rows; a small catalogue keeps none.
	before := stored()
	if _, err := env.store.RefreshHomeRankings(ctx, 100, 40); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if after := stored(); after > before {
		t.Errorf("a second refresh grew the table from %d to %d rows", before, after)
	}
	if _, err := env.store.RefreshHomeRankings(ctx, 400, 40); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if n := stored(); n != 0 {
		t.Errorf("a small catalogue stored %d rows, want 0", n)
	}
}
