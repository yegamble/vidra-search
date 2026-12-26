//go:build integration

package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
	"github.com/vidra/vidra-search/internal/suggest"
)

func TestIntegrationMisspeltWordsAreCorrected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := env.store.Pool.Exec(ctx, sql); err != nil {
			t.Fatalf("exec: %v", err)
		}
	}
	refresh := func(want int64) {
		t.Helper()
		if n, err := env.store.RefreshTitleWords(ctx); err != nil || n != want {
			t.Fatalf("refresh wrote %d words (%v), want %d", n, err, want)
		}
	}
	// A long title each, so none resembles one misspelt word as a whole.
	exec(`INSERT INTO search.documents (video_id, title, tags, eligible, is_sensitive, views, source_updated_at)
		SELECT gen_random_uuid(), title, ARRAY['tagonly'], title NOT LIKE 'Hidden%', title LIKE 'Forbidden%', 1, now()
		FROM unnest(ARRAY['Sunset launch over the long harbour wall', 'Quokka on an island far from anywhere',
			'House of 2024 cards, played by candlelight', 'Hidden zeppelin over the wide grey northern sea',
			'Forbidden dances from a very old ballroom', 'Éclair baking for absolute beginners at home']) title`)
	refresh(27)
	refresh(0) // nothing changed, nothing written

	suggest := func(q string, hide bool) (texts []string) {
		t.Helper()
		for _, s := range env.sugg.Suggest(ctx, suggest.Request{Query: q, HideSensitive: hide}).Suggestions {
			texts = append(texts, s.Text)
			if s.VideoID == "" {
				t.Errorf("%q: %q has no video for vidra-core to check", q, s.Text)
			}
		}
		return texts
	}
	const sunset, quokka = "Sunset launch over the long harbour wall", "Quokka on an island far from anywhere"
	for _, tc := range []struct {
		q    string
		hide bool
		want string // "" for no suggestion
	}{
		{"sunsett", true, sunset},
		{"Sunsett LANCH", true, sunset},
		{"sunsett laun", true, sunset}, // the last word is still being typed
		{"quoka", true, quokka},
		{"quoak", true, ""},                                           // two edits in five letters
		{"huose", true, "House of 2024 cards, played by candlelight"}, // only a swap finds it
		{"écliar", true, "Éclair baking for absolute beginners at home"},
		{"forbiden", false, "Forbidden dances from a very old ballroom"},
		{"forbiden", true, ""},
		{"zepelin", false, ""}, // only a hidden title uses it
		{"tagonyl", true, ""},  // a tag, not a title word
		{"sunsett zzqxvk", true, ""},
		{"sun", true, sunset},
		{"snu", true, ""}, // too short
		{"sunsett 2024", true, ""},
		{"!!", true, ""},
	} {
		var want []string
		if tc.want != "" {
			want = []string{tc.want}
		}
		if got := suggest(tc.q, tc.hide); !slices.Equal(got, want) {
			t.Errorf("%q (hide %t) suggests %q, want %q", tc.q, tc.hide, got, want)
		}
	}

	// A viewer's own earlier typing mistake does not stand in the way.
	user := uuid.New()
	exec(fmt.Sprintf(`INSERT INTO search.user_search_history (user_id, normalized_query, display_query) VALUES ('%s', 'sunsett', 'sunsett')`, user))
	var texts []string
	for _, s := range env.sugg.Suggest(ctx, suggestRequest(user)).Suggestions {
		texts = append(texts, s.Text)
	}
	if !slices.Contains(texts, sunset) || !slices.Contains(texts, "sunsett") {
		t.Errorf("with history: %q, want both the earlier search and %q", texts, sunset)
	}

	// Taken down: gone from the suggestions at once, from the words at the next run.
	exec(`UPDATE search.documents SET eligible = false WHERE title LIKE 'Quokka%'`)
	if got := suggest("quoka", true); len(got) != 0 {
		t.Errorf("a hidden title is suggested: %q", got)
	}
	refresh(1) // "from" is in one title fewer
	if known, err := env.store.Queries().KnownTitleWords(ctx, sqlcgen.KnownTitleWordsParams{Words: []string{"quokka", "sunset"}, Last: "sunset"}); err != nil || slices.Contains(known, "quokka") || !slices.Contains(known, "sunset") {
		t.Errorf("known = %q (%v), want sunset only", known, err)
	}
}

func suggestRequest(user uuid.UUID) suggest.Request {
	return suggest.Request{Query: "sunsett", HideSensitive: true, IncludeHistory: true, UserID: user.String()}
}
