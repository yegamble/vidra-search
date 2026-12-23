package recommendation

import (
	"context"
	"errors"
	"testing"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// overlapQuerier serves the two overlap statements and records which ran.
type overlapQuerier struct {
	Querier
	near    []int32 // the overlaps the close statement returns
	nearErr error
	calls   string
}

func (q *overlapQuerier) RelatedByCloseOverlap(context.Context, sqlcgen.RelatedByCloseOverlapParams) ([]sqlcgen.RelatedByCloseOverlapRow, error) {
	q.calls += "close "
	rows := make([]sqlcgen.RelatedByCloseOverlapRow, len(q.near))
	for i, n := range q.near {
		rows[i].Overlap = n
	}
	return rows, q.nearErr
}

func (q *overlapQuerier) RelatedByOverlap(context.Context, sqlcgen.RelatedByOverlapParams) ([]sqlcgen.RelatedByOverlapRow, error) {
	q.calls += "full "
	return []sqlcgen.RelatedByOverlapRow{{Overlap: -1}}, nil
}

// The close matches may only stand in for the full statement when they fill the
// limit with rows it could not have ranked below others.
func TestRelatedByOverlapUsesCloseMatchesOnlyWhenTheySuffice(t *testing.T) {
	c, l := "music", "en"
	tags := []string{"a", "b", "c", "d", "e", "f"}
	for name, tc := range map[string]struct {
		category, language *string
		tags               int
		near               []int32
		want               string
	}{
		"enough close matches":     {&c, &l, 3, []int32{5, 4, 3}, "close "},
		"too few":                  {&c, &l, 3, []int32{5, 4}, "close full "},
		"last one not close":       {&c, &l, 3, []int32{5, 4, 2}, "close full "},
		"one tag":                  {&c, &l, 1, []int32{3, 3, 3}, "close "},
		"no tags":                  {&c, &l, 0, nil, "full "},
		"one tag, no language":     {&c, nil, 1, nil, "full "},
		"two tags, no category":    {nil, &l, 2, []int32{3, 3, 3}, "close "},
		"two tags, nothing else":   {nil, nil, 2, nil, "full "},
		"three tags, nothing else": {nil, nil, 3, []int32{3, 3, 3}, "close "},
		"five tags":                {&c, &l, 5, []int32{3, 3, 3}, "close "},
		"too many tags":            {&c, &l, 6, nil, "full "},
	} {
		t.Run(name, func(t *testing.T) {
			q := &overlapQuerier{near: tc.near}
			rows, err := (&Service{q: q}).relatedByOverlap(context.Background(), sqlcgen.RelatedByOverlapParams{
				Category: tc.category, Language: tc.language, Tags: tags[:tc.tags], Lim: 3,
			})
			if err != nil || q.calls != tc.want {
				t.Fatalf("ran %q (error %v), want %q", q.calls, err, tc.want)
			}
			if tc.want == "close " && len(rows) != 3 || tc.want != "close " && rows[0].Overlap != -1 {
				t.Errorf("rows = %v, not those of the last statement run", rows)
			}
		})
	}

	boom := errors.New("boom")
	q := &overlapQuerier{nearErr: boom}
	if _, err := (&Service{q: q}).relatedByOverlap(context.Background(), sqlcgen.RelatedByOverlapParams{Category: &c, Language: &l, Tags: tags[:1], Lim: 3}); !errors.Is(err, boom) {
		t.Errorf("error = %v, want %v", err, boom)
	}
}
