//go:build integration

package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-search/internal/recommendation"
	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// relatedByOverlapReference is RelatedByOverlap as it was, comparing tags as
// sets.
const relatedByOverlapReference = `SELECT d.video_id, d.channel_id,
    ( (CASE WHEN d.category IS NOT NULL AND d.category = $1::text THEN 1 ELSE 0 END)
    + (CASE WHEN d.language IS NOT NULL AND d.language = $2::text THEN 1 ELSE 0 END)
    + cardinality(ARRAY(SELECT unnest(d.tags) INTERSECT SELECT unnest($3::text[])))
    )::int AS overlap
FROM search.documents d
WHERE d.eligible
  AND (NOT $4::bool OR NOT d.is_sensitive)
  AND d.video_id <> $5
  AND (
        d.category = $1::text
     OR d.language = $2::text
     OR d.tags && $3::text[]
      )
ORDER BY overlap DESC, d.views DESC, d.published_at DESC NULLS LAST, d.video_id
LIMIT $6::int`

// The videos include duplicate tags, on the seed too, which count once.
func seedOverlapping(t *testing.T, env *testEnv) {
	t.Helper()
	if _, err := env.store.Pool.Exec(context.Background(), `INSERT INTO search.documents
		(video_id, title, tags, eligible, is_sensitive, category, language, views, published_at, source_updated_at)
		SELECT md5(g.n || '/' || c.n || '/' || l.n || '/' || v)::uuid, 'video', g.tags, (g.n + c.n + l.n + v) % 9 <> 0, v = 2, c.category, l.language, v % 2,
		       CASE WHEN v <> 3 THEN date_trunc('day', now()) - v * interval '1 day' END, now()
		FROM (VALUES (1, '{}'::text[]), (2, ARRAY['a']), (3, ARRAY['a', 'a']), (4, ARRAY['a', 'b', 'a', 'c']), (5, ARRAY['c', 'b']), (6, ARRAY['x', ''])) g(n, tags),
		     (VALUES (1, 'music'), (2, 'food'), (3, NULL)) c(n, category), (VALUES (1, 'en'), (2, 'fr'), (3, NULL)) l(n, language), generate_series(1, 4) v`); err != nil {
		t.Fatalf("insert documents: %v", err)
	}
}

func TestIntegrationRelatedByOverlapMatchesTheSetStatement(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seedOverlapping(t, env)
	music, en, none := "music", "en", (*string)(nil)
	seen := 0
	for _, tags := range [][]string{{}, {"a"}, {"a", "b", "c"}, {"b", "x"}, {"", "zzz"}} {
		for _, p := range []sqlcgen.RelatedByOverlapParams{{Category: &music, Language: &en}, {Category: &music}, {Language: &en}, {Category: none, Language: none}} {
			for _, hide := range []bool{true, false} {
				for _, lim := range []int32{500, 9} {
					p.Tags, p.HideSensitive, p.Lim, p.VideoID = tags, hide, lim, uuid.Nil
					rows, err := env.store.Pool.Query(ctx, relatedByOverlapReference, p.Category, p.Language, p.Tags, p.HideSensitive, p.VideoID, p.Lim)
					if err != nil {
						t.Fatalf("reference: %v", err)
					}
					want, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sqlcgen.RelatedByOverlapRow])
					if err != nil {
						t.Fatalf("reference: %v", err)
					}
					got, err := env.store.Queries().RelatedByOverlap(ctx, p)
					if err != nil {
						t.Fatalf("RelatedByOverlap: %v", err)
					}
					seen += len(want)
					if len(got) != len(want) || len(want) > 0 && fmt.Sprint(got) != fmt.Sprint(want) {
						t.Errorf("tags %q hide %v limit %d: %d rows, want %d\n got %v\nwant %v", tags, hide, lim, len(got), len(want), got, want)
					}
				}
			}
		}
	}
	if seen < 1000 {
		t.Fatalf("only %d rows; too few to prove much", seen)
	}
}

// Every video scoring 3 or more must come out of the close statement, once and
// in the full statement's order, with whatever it adds after them.
func TestIntegrationRelatedByCloseOverlapHoldsEveryCloseMatch(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seedOverlapping(t, env)
	var self uuid.UUID
	if err := env.store.Pool.QueryRow(ctx, `SELECT video_id FROM search.documents
		WHERE eligible AND category = 'music' AND language = 'en' AND tags @> '{a,b,c}' ORDER BY video_id LIMIT 1`).Scan(&self); err != nil {
		t.Fatalf("find a seed: %v", err)
	}
	music, en := "music", "en"
	seen := 0
	for _, tags := range [][]string{{}, {"a"}, {"c", "a", "b"}, {"b", "x"}, {"x", ""}, {"", "a", "b", "c", "x"}} {
		for _, p := range []sqlcgen.RelatedByOverlapParams{{Category: &music, Language: &en}, {Category: &music}, {Language: &en}, {}} {
			for _, hide := range []bool{true, false} {
				for _, id := range []uuid.UUID{uuid.Nil, self} {
					p.Tags, p.HideSensitive, p.VideoID, p.Lim = tags, hide, id, 500
					full, err := env.store.Queries().RelatedByOverlap(ctx, p)
					if err != nil {
						t.Fatalf("RelatedByOverlap: %v", err)
					}
					var want []sqlcgen.RelatedByCloseOverlapRow
					for _, r := range full {
						if r.Overlap >= 3 {
							want = append(want, sqlcgen.RelatedByCloseOverlapRow(r))
						}
					}
					got, err := env.store.Queries().RelatedByCloseOverlap(ctx, sqlcgen.RelatedByCloseOverlapParams{
						Category: p.Category, Language: p.Language, Tags: tags, HideSensitive: hide, VideoID: id, Lim: 500,
					})
					if err != nil {
						t.Fatalf("RelatedByCloseOverlap: %v", err)
					}
					seen += len(want)
					ids := map[uuid.UUID]bool{}
					for i, r := range got {
						if ids[r.VideoID] {
							t.Errorf("tags %q: %s comes twice", tags, r.VideoID)
						}
						ids[r.VideoID] = true
						if i >= len(want) && r.Overlap >= 3 {
							t.Errorf("tags %q: %v is not a match the full statement has", tags, r)
						}
					}
					if len(got) < len(want) || fmt.Sprint(got[:len(want)]) != fmt.Sprint(want) {
						t.Errorf("tags %q hide %v: got %v\nwant first %v", tags, hide, got, want)
					}
				}
			}
		}
	}
	if seen < 200 {
		t.Fatalf("only %d close matches; too few to prove much", seen)
	}
}

// A seed that lists a tag twice must not count it twice.
func TestIntegrationRelatedIgnoresDuplicateSeedTags(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	insert := func(n byte, tags []string, views int) uuid.UUID {
		id := uuid.UUID{15: n}
		if _, err := env.store.Pool.Exec(ctx, `INSERT INTO search.documents (video_id, title, tags, eligible, views, published_at, source_updated_at)
			VALUES ($1, 'video', $2, true, $3, now(), now())`, id, tags, views); err != nil {
			t.Fatalf("insert: %v", err)
		}
		return id
	}
	seed := insert(1, []string{"a", "b", "a"}, 0)
	insert(2, []string{"a"}, 1)
	popular := insert(3, []string{"b"}, 100)
	got, err := env.rec.Related(ctx, recommendation.RelatedRequest{VideoID: seed, Limit: 10})
	if err != nil {
		t.Fatalf("Related: %v", err)
	}
	// One shared tag each, so the more viewed video is first.
	if len(got.Items) != 2 || got.Items[0].VideoID != popular.String() {
		t.Errorf("items = %v, want the more viewed video first", got.Items)
	}
}
