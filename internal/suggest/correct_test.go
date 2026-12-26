package suggest

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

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
