package search

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

func TestSearchCorrectsAQueryThatMatchesNothing(t *testing.T) {
	for _, mode := range []string{"simple", "advanced"} {
		for _, tc := range []struct {
			name, query, only string
			words             []string
			wordsErr          error
			corrected         string
		}{
			{"misspelt", "Sunsett", "sunset", []string{"sunset"}, nil, "sunset"},
			{"unfinished word", "sunse", "sunset", []string{"sunset"}, nil, "sunset"},
			{"matches as typed", "sunsett", "sunsett", []string{"sunset"}, nil, ""},
			{"spelt right", "sunset", "beach", []string{"sunset"}, nil, ""},
			{"nothing close", "sunsett", "beach", []string{"beach"}, nil, ""},
			{"the correction matches nothing", "sunsett", "beach", []string{"sunset"}, nil, ""},
			{"no word list", "sunsett", "sunset", []string{"sunset"}, errors.New("broken"), ""},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				for _, page := range []struct {
					offset, ids int
					skip, more  bool
				}{{0, 20, false, true}, {20, 5, false, false}, {40, 0, false, false}, {0, 20, true, true}, {20, 5, true, false}, {40, 0, true, false}} {
					f := &fakeQuerier{corpus: 25, only: tc.only, words: tc.words, wordsErr: tc.wordsErr}
					resp, err := newTestService(f).Search(context.Background(), Request{Query: tc.query, Mode: mode, Limit: 20, Offset: page.offset, SkipCount: page.skip})
					if err != nil {
						t.Fatalf("Search: %v", err)
					}
					want, more := page.ids, page.more
					if tc.corrected == "" && tc.query != tc.only {
						want, more = 0, false
					}
					if resp.Query != tc.query || resp.CorrectedQuery != tc.corrected || len(resp.IDs) != want || resp.HasMore != more {
						t.Errorf("%+v: query %q, corrected %q, %d ids, more %t; want corrected %q, %d ids, more %t",
							page, resp.Query, resp.CorrectedQuery, len(resp.IDs), resp.HasMore, tc.corrected, want, more)
					}
				}
			})
		}
	}
}

// blockingQuerier holds the corrected search until its context ends.
type blockingQuerier struct {
	*fakeQuerier
	held string
}

func (b blockingQuerier) SearchSimple(ctx context.Context, arg sqlcgen.SearchSimpleParams) ([]sqlcgen.SearchSimpleRow, error) {
	if arg.Query == b.held {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.fakeQuerier.SearchSimple(ctx, arg)
}

func TestSearchThatFindsSomethingDoesNotWaitForTheCorrection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := blockingQuerier{&fakeQuerier{corpus: 3, words: []string{"sunset"}}, "sunset"}
	resp, err := NewService(q, nil, nil, nil, nil).Search(ctx, Request{Query: "sunsett"})
	if err != nil || len(resp.IDs) != 3 || resp.CorrectedQuery != "" || ctx.Err() != nil {
		t.Fatalf("Search = %+v (%v), context %v", resp, err, ctx.Err())
	}
}
