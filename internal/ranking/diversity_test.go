package ranking

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"testing"
)

func tokens(ts ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(ts))
	for _, t := range ts {
		m[t] = struct{}{}
	}
	return m
}

// TestMMRDiversifiesTopics: two near-duplicate high-relevance docs plus a slightly
// lower-relevance doc on a different topic. With λ<1 the diverse doc must be
// promoted ahead of the second near-duplicate.
func TestMMRDiversifiesTopics(t *testing.T) {
	docs := []MMRDoc{
		{VideoID: "a", Relevance: 1.00, Tokens: tokens("cat:music", "tag:live")},
		{VideoID: "b", Relevance: 0.98, Tokens: tokens("cat:music", "tag:live")}, // near-dup of a
		{VideoID: "c", Relevance: 0.90, Tokens: tokens("cat:cooking", "tag:recipe")},
	}
	order := MMR(docs, 0.7, 3)
	if order[0] != "a" {
		t.Fatalf("most relevant should lead: %v", order)
	}
	if order[1] != "c" {
		t.Fatalf("diverse doc c should be promoted over near-duplicate b: %v", order)
	}
}

// TestMMRLambdaOneIsPureRelevance: λ=1 ignores similarity → strict relevance order.
func TestMMRLambdaOneIsPureRelevance(t *testing.T) {
	docs := []MMRDoc{
		{VideoID: "a", Relevance: 1.00, Tokens: tokens("cat:music")},
		{VideoID: "b", Relevance: 0.98, Tokens: tokens("cat:music")},
		{VideoID: "c", Relevance: 0.90, Tokens: tokens("cat:cooking")},
	}
	order := MMR(docs, 1.0, 3)
	want := []string{"a", "b", "c"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("λ=1 must be pure relevance order %v, got %v", want, order)
		}
	}
}

func TestMMRDeterministicAndTieBreak(t *testing.T) {
	docs := []MMRDoc{
		{VideoID: "z", Relevance: 0.5, Tokens: tokens("x")},
		{VideoID: "a", Relevance: 0.5, Tokens: tokens("y")},
		{VideoID: "m", Relevance: 0.5, Tokens: tokens("z")},
	}
	first := MMR(docs, 0.7, 3)
	if first[0] != "a" {
		t.Fatalf("equal-relevance tie must break by id asc, got %v", first)
	}
	for i := 0; i < 20; i++ {
		got := MMR(docs, 0.7, 3)
		for j := range got {
			if got[j] != first[j] {
				t.Fatalf("MMR not deterministic: %v vs %v", got, first)
			}
		}
	}
}

func TestMMRRespectsK(t *testing.T) {
	docs := []MMRDoc{
		{VideoID: "a", Relevance: 1}, {VideoID: "b", Relevance: 0.9}, {VideoID: "c", Relevance: 0.8},
	}
	if got := MMR(docs, 0.7, 2); len(got) != 2 {
		t.Fatalf("expected 2 results, got %d", len(got))
	}
	if got := MMR(docs, 0.7, 10); len(got) != 3 {
		t.Fatalf("k>n must clamp to n, got %d", len(got))
	}
}

// TestExplorationSlotDeterministic: the same seed always yields the same decision
// and index, and different seeds vary.
func TestExplorationSlotDeterministic(t *testing.T) {
	for _, seed := range []string{"user-1", "sess-abc", "user-2"} {
		fire1, idx1 := ExplorationSlot(seed, 0.1, 10)
		for i := 0; i < 10; i++ {
			fire2, idx2 := ExplorationSlot(seed, 0.1, 10)
			if fire1 != fire2 || idx1 != idx2 {
				t.Fatalf("ExplorationSlot not deterministic for %q: (%v,%d) vs (%v,%d)", seed, fire1, idx1, fire2, idx2)
			}
		}
	}
}

func TestExplorationSlotGuards(t *testing.T) {
	if fire, _ := ExplorationSlot("s", 0.1, 0); fire {
		t.Errorf("empty pool must never fire")
	}
	if fire, _ := ExplorationSlot("s", 0, 10); fire {
		t.Errorf("epsilon 0 must never fire")
	}
	// ε=1 always fires and returns an in-range index.
	fire, idx := ExplorationSlot("s", 1.0, 5)
	if !fire || idx < 0 || idx >= 5 {
		t.Errorf("epsilon 1 must fire with in-range index, got fire=%v idx=%d", fire, idx)
	}
}

// TestExplorationSlotDistribution: over many distinct seeds, the fire rate is
// approximately ε (deterministic per seed, but uniform across the population).
func TestExplorationSlotDistribution(t *testing.T) {
	const n = 20000
	const eps = 0.1
	fires := 0
	for i := 0; i < n; i++ {
		if fire, _ := ExplorationSlot("subject-"+itoa(i), eps, 8); fire {
			fires++
		}
	}
	rate := float64(fires) / n
	if math.Abs(rate-eps) > 0.02 {
		t.Errorf("fire rate %.4f not ≈ ε=%.2f", rate, eps)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(b[pos:])
}

// mmrReference is MMR as first written: every round recomputes each remaining
// candidate's similarity against every doc already selected. It is kept only as
// the oracle for TestMMRMatchesReference.
func mmrReference(docs []MMRDoc, lambda float64, k int) []string {
	n := len(docs)
	if n == 0 || k <= 0 {
		return nil
	}
	if k > n {
		k = n
	}
	cand := make([]MMRDoc, n)
	copy(cand, docs)
	sort.SliceStable(cand, func(i, j int) bool {
		if cand[i].Relevance != cand[j].Relevance {
			return cand[i].Relevance > cand[j].Relevance
		}
		return cand[i].VideoID < cand[j].VideoID
	})
	selected := make([]MMRDoc, 0, k)
	used := make([]bool, n)
	out := make([]string, 0, k)
	for len(out) < k {
		bestIdx := -1
		var bestScore float64
		for i := range cand {
			if used[i] {
				continue
			}
			var maxSim float64
			for _, s := range selected {
				if sim := jaccard(cand[i].Tokens, s.Tokens); sim > maxSim {
					maxSim = sim
				}
			}
			mmr := lambda*cand[i].Relevance - (1-lambda)*maxSim
			if bestIdx == -1 || mmr > bestScore {
				bestScore = mmr
				bestIdx = i
			}
		}
		if bestIdx == -1 {
			break
		}
		used[bestIdx] = true
		selected = append(selected, cand[bestIdx])
		out = append(out, cand[bestIdx].VideoID)
	}
	return out
}

// mmrCorpus builds n candidates with overlapping tag sets, duplicate relevances
// (so the tie-break is exercised) and some tag-less docs, from a fixed seed.
func mmrCorpus(n int, seed uint64) []MMRDoc {
	next := func() uint64 { // xorshift64: deterministic, no global rand
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return seed
	}
	docs := make([]MMRDoc, n)
	for i := range docs {
		toks := map[string]struct{}{}
		for j := uint64(0); j < next()%9; j++ { // 0..8 tokens from a 40-word vocabulary
			toks[fmt.Sprintf("t%d", next()%40)] = struct{}{}
		}
		docs[i] = MMRDoc{
			VideoID:   fmt.Sprintf("v%04d", i),
			Relevance: float64(next()%50) / 50, // coarse: many exact ties
			Tokens:    toks,
		}
	}
	return docs
}

// The incremental MMR must pick exactly what the original picked, in the same
// order, for every λ and k — it is a cost change, not a ranking change.
func TestMMRMatchesReference(t *testing.T) {
	for _, n := range []int{1, 2, 7, 50, 137} {
		for seed := uint64(1); seed <= 4; seed++ {
			docs := mmrCorpus(n, seed*0x9E3779B97F4A7C15)
			for _, lambda := range []float64{0, 0.3, 0.7, 1} {
				for _, k := range []int{1, n / 2, n, n + 5} {
					got, want := MMR(docs, lambda, k), mmrReference(docs, lambda, k)
					if !slices.Equal(got, want) {
						t.Fatalf("n=%d seed=%d λ=%v k=%d:\n got %v\nwant %v", n, seed, lambda, k, got, want)
					}
				}
			}
		}
	}
}

func BenchmarkMMR(b *testing.B) {
	for _, n := range []int{50, 200, 350} {
		docs := mmrCorpus(n, 0x9E3779B97F4A7C15)
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				MMR(docs, 0.7, n)
			}
		})
		b.Run(fmt.Sprintf("reference/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				mmrReference(docs, 0.7, n)
			}
		})
	}
}
