package suggest

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

func TestClosest(t *testing.T) {
	for _, tc := range []struct {
		word       string
		candidates []string
		want       string
	}{
		{"sunsett", []string{"sunsets", "sunset"}, "sunsets"}, // both one edit: the first
		{"sunsett", []string{"sunrise", "sunset"}, "sunset"},
		{"photografy", []string{"photographer", "photography"}, "photography"},
		{"restoratoin", []string{"restorations", "restoration"}, "restoration"}, // a swap is one edit
		{"huose", []string{"hose", "house"}, "hose"},
		{"huose", []string{"horse", "house"}, "house"}, // five letters, so only as one edit
		{"lanch", []string{"lynx", "launch"}, "launch"},
		{"lanch", []string{"lunge"}, ""}, // five letters: one edit only
		{"kitchn", []string{"chicken"}, ""},
		{"éclar", []string{"éclair"}, "éclair"}, // letters, not bytes
		{"sunsett", nil, ""},
	} {
		if got := closest(tc.word, tc.candidates); got != tc.want {
			t.Errorf("closest(%q, %q) = %q, want %q", tc.word, tc.candidates, got, tc.want)
		}
	}
}

func TestSwaps(t *testing.T) {
	if got := swaps("añb"); !slices.Equal(got, []string{"ñab", "abñ"}) {
		t.Fatalf("swaps = %q", got)
	}
}

// slowFuzzy answers every query but the trigram match, which waits for its context
// or fails.
type slowFuzzy struct {
	Querier
	titles []sqlcgen.SuggestTitlePrefixRow
	fail   error
}

func (slowFuzzy) SuggestChannelPrefix(context.Context, sqlcgen.SuggestChannelPrefixParams) ([]sqlcgen.SuggestChannelPrefixRow, error) {
	return nil, nil
}

func (slowFuzzy) TagCountsReady(context.Context) (bool, error) { return true, nil }

func (slowFuzzy) SuggestCountedTagPrefix(context.Context, sqlcgen.SuggestCountedTagPrefixParams) ([]sqlcgen.SuggestCountedTagPrefixRow, error) {
	return nil, nil
}

func (slowFuzzy) KnownTitleWords(context.Context, sqlcgen.KnownTitleWordsParams) ([]string, error) {
	return nil, nil
}

func (slowFuzzy) SimilarTitleWords(context.Context, sqlcgen.SimilarTitleWordsParams) ([]string, error) {
	return []string{"sunset"}, nil
}

func (f slowFuzzy) SuggestTitlePrefix(_ context.Context, arg sqlcgen.SuggestTitlePrefixParams) ([]sqlcgen.SuggestTitlePrefixRow, error) {
	if arg.Prefix == "sunset" {
		return f.titles, nil
	}
	return nil, nil
}

func (f slowFuzzy) SuggestTitleFuzzy(ctx context.Context, _ sqlcgen.SuggestTitleFuzzyParams) ([]sqlcgen.SuggestTitleFuzzyRow, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestASlowTrigramMatchDoesNotHoldBackCorrectedTitles(t *testing.T) {
	titles := []sqlcgen.SuggestTitlePrefixRow{{Title: "Sunset launch", VideoID: uuid.New()}}
	for _, tc := range []struct {
		name string
		q    slowFuzzy
		want int
	}{
		{"corrected titles", slowFuzzy{titles: titles}, 1},
		{"nothing corrected", slowFuzzy{}, 0},
		{"trigram match fails", slowFuzzy{titles: titles, fail: errors.New("broken")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			start := time.Now()
			got := NewService(tc.q, nil, nil, nil, nil, slog.New(slog.DiscardHandler)).Suggest(ctx, Request{Query: "sunsett", Limit: 10}).Suggestions
			if len(got) != tc.want {
				t.Fatalf("got %v, want %d", got, tc.want)
			}
			if took := time.Since(start); tc.want > 0 && took > time.Second {
				t.Fatalf("took %v", took)
			}
		})
	}
}

func TestCorrectable(t *testing.T) {
	for word, want := range map[string]bool{"suns": true, "sun": false, "日本語": false, "éclair": true, "r2d2": false, "c++x": false} {
		if got := correctable(word); got != want {
			t.Errorf("correctable(%q) = %t, want %t", word, got, want)
		}
	}
}
