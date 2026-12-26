package suggest

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

const (
	// minCorrected is the shortest word corrected: nearly every shorter one is a
	// letter away from several others.
	minCorrected = 4
	// maxMisspelt is how many misspelt words are corrected in one query. With more,
	// the query is more likely in a language the titles are not.
	maxMisspelt = 3
	// similarLimit is how many similar words are compared letter by letter.
	similarLimit = 20
)

// correct returns the query with its misspelt words replaced by the closest words
// used in titles, or "" when there is nothing to correct or a word has no close one.
func (s *Service) correct(ctx context.Context, normalized string) (string, error) {
	words := strings.Fields(normalized)
	known, err := s.q.KnownTitleWords(ctx, sqlcgen.KnownTitleWordsParams{Words: words, Last: words[len(words)-1]})
	if err != nil {
		return "", err
	}
	corrected := 0
	for i, w := range words {
		if slices.Contains(known, w) || !correctable(w) {
			continue
		}
		if corrected++; corrected > maxMisspelt {
			return "", nil
		}
		similar, err := s.q.SimilarTitleWords(ctx, sqlcgen.SimilarTitleWordsParams{Word: w, Swaps: swaps(w), Lim: similarLimit})
		if err != nil {
			return "", err
		}
		if words[i] = closest(w, similar); words[i] == "" {
			return "", nil
		}
	}
	if corrected == 0 {
		return "", nil
	}
	return strings.Join(words, " "), nil
}

// correctable reports whether w is a word of letters, long enough to correct.
func correctable(w string) bool {
	r := []rune(w)
	return len(r) >= minCorrected && !slices.ContainsFunc(r, func(c rune) bool { return !unicode.IsLetter(c) })
}

// swaps returns w with each pair of neighbouring letters exchanged.
func swaps(w string) []string {
	r := []rune(w)
	out := make([]string, 0, len(r))
	for i := 1; i < len(r); i++ {
		r[i-1], r[i] = r[i], r[i-1]
		out = append(out, string(r))
		r[i-1], r[i] = r[i], r[i-1]
	}
	return out
}

// closest returns the candidate fewest edits from w, the first of them on a tie, or
// "" when none is close: one edit for up to five letters, two for more.
func closest(w string, candidates []string) string {
	most := 2
	if len([]rune(w)) <= 5 {
		most = 1
	}
	best := ""
	for _, c := range candidates {
		if d := edits(w, c); d <= most {
			best, most = c, d-1
		}
	}
	return best
}

// edits counts the letters to insert, delete, replace, or exchange with a neighbour to
// turn a into b (optimal string alignment).
func edits(a, b string) int {
	x, y := []rune(a), []rune(b)
	var before []int // the row before prev
	prev := make([]int, len(y)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(x); i++ {
		row := make([]int, len(y)+1)
		row[0] = i
		for j := 1; j <= len(y); j++ {
			cost := 1
			if x[i-1] == y[j-1] {
				cost = 0
			}
			row[j] = min(prev[j]+1, row[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && x[i-1] == y[j-2] && x[i-2] == y[j-1] {
				row[j] = min(row[j], before[j-2]+1)
			}
		}
		before, prev = prev, row
	}
	return prev[len(y)]
}
