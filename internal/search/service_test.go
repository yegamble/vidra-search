package search

import (
	"context"
	"encoding/binary"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/ranking"
	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// These tests cover the paging contract on Response — the total, its
// lower-bound qualifier, and has_more — against a fake Querier, so they run in
// the default `make ci` gate with no Postgres. The half that needs REAL SQL
// (does the count actually agree with the page query?) lives in
// internal/store/search_total_integration_test.go.

// --- fakes ---------------------------------------------------------------

// testID returns a deterministic uuid for corpus position i.
func testID(i int) uuid.UUID {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[8:], uint64(i))
	return u
}

// fakeQuerier serves a synthetic corpus of `corpus` matching documents and
// records every params struct it is handed, so a test can assert exactly what
// the service asked the database for.
type fakeQuerier struct {
	corpus int // documents that match the query + filters
	pool   int // how many of them SearchCommon ranks

	only     string // when set, the one query that matches anything
	words    []string
	wordsErr error

	mu          sync.Mutex // a corrected query is searched for at the same time
	commonCalls []sqlcgen.SearchCommonParams

	simpleCalls []sqlcgen.SearchSimpleParams
	recallCalls []sqlcgen.SearchAdvancedRecallParams

	simpleErr error
	countErr  error
	commonErr error

	// onCount and onCommon, when set, run at the start of their statements.
	onCount, onCommon func()
}

// matching is how many documents match a query.
func (f *fakeQuerier) matching(query string) int {
	if f.only != "" && query != f.only {
		return 0
	}
	return f.corpus
}

func (f *fakeQuerier) KnownTitleWords(_ context.Context, arg sqlcgen.KnownTitleWordsParams) ([]string, error) {
	var known []string
	for _, w := range arg.Words {
		if slices.Contains(f.words, w) {
			known = append(known, w)
		}
	}
	return known, f.wordsErr
}

func (f *fakeQuerier) SimilarTitleWords(context.Context, sqlcgen.SimilarTitleWordsParams) ([]string, error) {
	return f.words, nil
}

func (f *fakeQuerier) SearchSimple(_ context.Context, arg sqlcgen.SearchSimpleParams) ([]sqlcgen.SearchSimpleRow, error) {
	f.mu.Lock()
	f.simpleCalls = append(f.simpleCalls, arg)
	f.mu.Unlock()
	if f.simpleErr != nil {
		return nil, f.simpleErr
	}
	rows := []sqlcgen.SearchSimpleRow{}
	for i := int(arg.Off); i < f.matching(arg.Query) && len(rows) < int(arg.Lim); i++ {
		rows = append(rows, sqlcgen.SearchSimpleRow{VideoID: testID(i), Score: float64(f.corpus - i), Total: int64(f.corpus)})
	}
	return rows, nil
}

func (f *fakeQuerier) CountWordMatches(_ context.Context, arg sqlcgen.CountWordMatchesParams) (int64, error) {
	if f.onCount != nil {
		f.onCount()
	}
	return int64(min(f.matching(arg.Query), int(arg.Ceiling))), f.countErr
}

func (f *fakeQuerier) SearchCommon(_ context.Context, arg sqlcgen.SearchCommonParams) ([]sqlcgen.SearchCommonRow, error) {
	if f.onCommon != nil {
		f.onCommon()
	}
	f.mu.Lock()
	f.commonCalls = append(f.commonCalls, arg)
	f.mu.Unlock()
	rows := []sqlcgen.SearchCommonRow{}
	for i := int(arg.Off); i < f.pool && len(rows) < int(arg.Lim); i++ {
		rows = append(rows, sqlcgen.SearchCommonRow{VideoID: testID(i), Score: float64(f.pool - i), Pool: int64(f.pool)})
	}
	return rows, f.commonErr
}

func (f *fakeQuerier) SearchAdvancedRecall(_ context.Context, arg sqlcgen.SearchAdvancedRecallParams) ([]sqlcgen.SearchAdvancedRecallRow, error) {
	f.mu.Lock()
	f.recallCalls = append(f.recallCalls, arg)
	f.mu.Unlock()
	rows := []sqlcgen.SearchAdvancedRecallRow{}
	for i := 0; i < f.matching(arg.Query) && len(rows) < int(arg.Lim); i++ {
		rows = append(rows, sqlcgen.SearchAdvancedRecallRow{
			VideoID: testID(i),
			TsRank:  float64(f.corpus - i),
		})
	}
	return rows, nil
}

func (f *fakeQuerier) NeighborAffinity(context.Context, sqlcgen.NeighborAffinityParams) ([]sqlcgen.NeighborAffinityRow, error) {
	return nil, nil
}

func (f *fakeQuerier) UserChannelAffinity(context.Context, uuid.UUID) ([]sqlcgen.UserChannelAffinityRow, error) {
	return nil, nil
}

func (f *fakeQuerier) NeighborScoresFromSeeds(context.Context, sqlcgen.NeighborScoresFromSeedsParams) ([]sqlcgen.NeighborScoresFromSeedsRow, error) {
	return nil, nil
}

// orderPreservingRanker keeps the recall order so the paging assertions test the
// windowing, not the ranker's feature blend.
type orderPreservingRanker struct{}

func (orderPreservingRanker) Rerank(docs []ranking.Doc) []ranking.Ranked {
	out := make([]ranking.Ranked, 0, len(docs))
	for i, d := range docs {
		out = append(out, ranking.Ranked{VideoID: d.VideoID, Score: float64(len(docs) - i)})
	}
	return out
}
func (orderPreservingRanker) Version() string { return "test-order-preserving" }

type stubRankerProvider struct{}

func (stubRankerProvider) RankerFor(string) (ranking.Ranker, string) {
	r := orderPreservingRanker{}
	return r, r.Version()
}

func newTestService(f *fakeQuerier) *Service {
	return NewService(f, stubRankerProvider{}, nil, nil, nil)
}

// --- simple mode ---------------------------------------------------------

// TestSimpleTotalIsExact proves simple mode reports the full match count, not the
// page size, and that the count is not inferred from the page.
func TestSimpleTotalIsExact(t *testing.T) {
	f := &fakeQuerier{corpus: 137}
	resp, err := newTestService(f).Search(context.Background(), Request{Query: "golang", Limit: 20})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if resp.Total == nil {
		t.Fatalf("total must be computed by default (skip_count defaults to false)")
	}
	if *resp.Total != 137 {
		t.Errorf("total = %d, want 137", *resp.Total)
	}
	if resp.TotalIsLowerBound {
		t.Errorf("simple-mode total is exact; total_is_lower_bound must be false")
	}
	if len(resp.IDs) != 20 {
		t.Errorf("ids = %d, want the requested page of 20", len(resp.IDs))
	}
	if !resp.HasMore {
		t.Errorf("has_more must be true with 117 hits left after the page")
	}
}

// TestSimpleTotalSurvivesAPagePastTheEnd proves a page with no rows, and so no
// row to carry the total, still reports it — for the same query and filters.
func TestSimpleTotalSurvivesAPagePastTheEnd(t *testing.T) {
	f := &fakeQuerier{corpus: 40}
	resp := mustSearch(t, newTestService(f), Request{
		Query: "golang", HideSensitive: true, Tag: "go", Category: "tech", Language: "es",
		License: "7", Limit: 5, Offset: 400,
	})
	if resp.Total == nil || *resp.Total != 40 {
		t.Errorf("total = %s, want 40", totalOf(resp))
	}
	if len(resp.IDs) != 0 || resp.HasMore {
		t.Errorf("ids = %d, has_more = %v past the end, want none", len(resp.IDs), resp.HasMore)
	}
	if len(f.simpleCalls) != 2 {
		t.Fatalf("made %d calls, want the page and one for its total", len(f.simpleCalls))
	}
	page, total := f.simpleCalls[0], f.simpleCalls[1]
	page.Off, page.Lim = 0, 1
	if page != total {
		t.Errorf("the total was asked for with other parameters\npage  %+v\ntotal %+v", page, total)
	}
}

// TestSimpleTotalCostsNoExtraStatement: only a page past the end needs one, and
// no hits at all is an exact zero without asking again.
func TestSimpleTotalCostsNoExtraStatement(t *testing.T) {
	for _, corpus := range []int{0, 3, 137} {
		f := &fakeQuerier{corpus: corpus}
		resp := mustSearch(t, newTestService(f), Request{Query: "golang", Limit: 20})
		if resp.Total == nil || *resp.Total != corpus {
			t.Errorf("total = %s, want %d", totalOf(resp), corpus)
		}
		if len(f.simpleCalls) != 1 {
			t.Errorf("%d hits took %d statements, want 1", corpus, len(f.simpleCalls))
		}
	}
}

// TestCommonWordRanksPartOfTheMatches: at the threshold only the pool is ranked
// and paged through, and the total says so on every page.
func TestCommonWordRanksPartOfTheMatches(t *testing.T) {
	for _, tc := range []struct {
		name        string
		offset, ids int
		more, skip  bool
	}{
		{"first page", 0, 20, true, false},
		{"last page, exactly full", 1980, 20, false, false},
		{"past the pool", 4000, 0, false, false},
		{"skip_count", 0, 20, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeQuerier{corpus: CommonMatches, pool: 2000}
			resp := mustSearch(t, newTestService(f), Request{Query: "golang", Limit: 20, Offset: tc.offset, SkipCount: tc.skip})
			if len(resp.IDs) != tc.ids || resp.HasMore != tc.more {
				t.Errorf("ids = %d, has_more = %v, want %d, %v", len(resp.IDs), resp.HasMore, tc.ids, tc.more)
			}
			if !resp.TotalIsLowerBound || (resp.Total == nil) != tc.skip || (!tc.skip && *resp.Total != CommonMatches) {
				t.Errorf("total = %s, lower bound = %v", totalOf(resp), resp.TotalIsLowerBound)
			}
			if len(f.simpleCalls) != 0 {
				t.Errorf("every match was ranked as well")
			}
		})
	}
}

// TestEveryMatchIsRankedUnlessCommonAndCovered: below the threshold, or with a
// pool too small to stand in for the rest, results and total stay exact — on
// every page, so a client paging through never changes list half-way.
func TestEveryMatchIsRankedUnlessCommonAndCovered(t *testing.T) {
	for _, tc := range []struct{ corpus, pool, commonCalls int }{
		{CommonMatches - 1, 2000, 0},
		{CommonMatches, commonMinPool - 1, 1},
		{CommonMatches, 0, 1},
	} {
		for _, offset := range []int{0, 1500} {
			f := &fakeQuerier{corpus: tc.corpus, pool: tc.pool}
			resp := mustSearch(t, newTestService(f), Request{Query: "golang", Limit: 20, Offset: offset})
			if len(resp.IDs) != 20 || !resp.HasMore || resp.TotalIsLowerBound {
				t.Errorf("%+v offset %d: ids = %d, has_more = %v, lower bound = %v", tc, offset, len(resp.IDs), resp.HasMore, resp.TotalIsLowerBound)
			}
			if len(f.commonCalls) < tc.commonCalls || (tc.commonCalls == 0 && len(f.commonCalls) > 0) {
				t.Errorf("%+v: %d pool queries", tc, len(f.commonCalls))
			}
		}
	}
	// An exact total that happens to equal the threshold must not look like a floor.
	f := &fakeQuerier{corpus: CommonMatches}
	if resp := mustSearch(t, newTestService(f), Request{Query: "golang"}); resp.Total == nil || *resp.Total != CommonMatches {
		t.Errorf("total = %s, want %d", totalOf(resp), CommonMatches)
	}
}

func TestCommonWordErrorsSurface(t *testing.T) {
	for _, f := range []*fakeQuerier{
		{corpus: 10, countErr: errors.New("boom")},
		{corpus: CommonMatches, pool: 2000, commonErr: errors.New("boom")},
	} {
		if _, err := newTestService(f).Search(context.Background(), Request{Query: "golang"}); err == nil {
			t.Errorf("want the error surfaced, got nil")
		}
	}
}

// TestSimpleHasMoreIsExactAtTheLastPage proves has_more comes from the
// over-fetched sentinel row and not from `len(ids) == limit`, which would report
// "more" on an exactly-full final page.
func TestSimpleHasMoreIsExactAtTheLastPage(t *testing.T) {
	// 40 hits, page 2 of 2 is exactly full: a naive len(ids)==limit test says
	// "more", the sentinel row says "done".
	f := &fakeQuerier{corpus: 40}
	resp, err := newTestService(f).Search(context.Background(), Request{Query: "golang", Limit: 20, Offset: 20})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(resp.IDs) != 20 {
		t.Fatalf("ids = %d, want a full final page of 20", len(resp.IDs))
	}
	if resp.HasMore {
		t.Errorf("has_more must be false on an exactly-full final page")
	}
	if got := f.simpleCalls[0].Lim; got != 21 {
		t.Errorf("page query LIMIT = %d, want limit+1 (the has_more sentinel)", got)
	}
	if resp.Total == nil || *resp.Total != 40 {
		t.Errorf("total = %s, want 40", totalOf(resp))
	}
}

// TestSimpleSkipCountOmitsTotalButKeepsHasMore proves skip_count omits the
// total, never asks again for one, and leaves has_more exact.
func TestSimpleSkipCountOmitsTotalButKeepsHasMore(t *testing.T) {
	f := &fakeQuerier{corpus: 100}
	resp, err := newTestService(f).Search(context.Background(), Request{Query: "golang", Limit: 20, SkipCount: true})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if past := mustSearch(t, newTestService(f), Request{Query: "golang", Offset: 400, SkipCount: true}); past.Total != nil {
		t.Errorf("total = %d past the end, want it omitted", *past.Total)
	}
	if len(f.simpleCalls) != 2 {
		t.Errorf("two skip_count requests took %d statements, want 2", len(f.simpleCalls))
	}
	if resp.Total != nil {
		t.Errorf("total = %d, want it omitted entirely under skip_count", *resp.Total)
	}
	if !resp.HasMore {
		t.Errorf("has_more must stay exact under skip_count")
	}
}

// TestSimpleErrorSurfaces proves a failing statement is an error, not an empty
// page or a silently-omitted total (which the client would read as skip_count).
func TestSimpleErrorSurfaces(t *testing.T) {
	f := &fakeQuerier{corpus: 10, simpleErr: errors.New("boom")}
	if _, err := newTestService(f).Search(context.Background(), Request{Query: "golang"}); err == nil {
		t.Fatalf("want the error surfaced, got nil")
	}
}

// TestEmptyQueryReportsExactZero proves the short-circuit path still carries a
// total, so "no results" is never confused with "total not computed".
func TestEmptyQueryReportsExactZero(t *testing.T) {
	f := &fakeQuerier{corpus: 100}
	resp, err := newTestService(f).Search(context.Background(), Request{Query: "   "})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if resp.Total == nil || *resp.Total != 0 {
		t.Errorf("total = %s, want an exact 0", totalOf(resp))
	}
	if resp.TotalIsLowerBound || resp.HasMore {
		t.Errorf("empty query: total_is_lower_bound/has_more must both be false, got %v/%v",
			resp.TotalIsLowerBound, resp.HasMore)
	}
}

// --- advanced mode -------------------------------------------------------

// TestRecallWindow pins the block-quantised window: the base block for any page
// inside it, whole blocks beyond, capped at the ceiling.
func TestRecallWindow(t *testing.T) {
	cases := []struct {
		offset, limit, want int
	}{
		{0, 20, recallLimit},
		{480, 20, recallLimit},      // last page fully inside the base block
		{500, 20, 2 * recallLimit},  // first page past it widens by a whole block
		{980, 20, 2 * recallLimit},  // still inside block 2
		{1000, 20, 3 * recallLimit}, // block 3
		{1600, 20, maxRecallLimit},  // block 4 == the ceiling
		{50000, 20, maxRecallLimit}, // way past the ceiling stays clamped
		{-1, 20, recallLimit},       // negative offset is normalised before this
		{0, maxLimit, recallLimit},  // the largest single page still fits block 1
	}
	for _, tc := range cases {
		if got := recallWindow(tc.offset, tc.limit); got != tc.want {
			t.Errorf("recallWindow(%d, %d) = %d, want %d", tc.offset, tc.limit, got, tc.want)
		}
	}
}

// TestAdvancedTotalIsExactWhenRecallFits proves the lower-bound flag is only set
// when the service actually stopped looking.
func TestAdvancedTotalIsExactWhenRecallFits(t *testing.T) {
	f := &fakeQuerier{corpus: 137}
	resp, err := newTestService(f).Search(context.Background(), Request{Query: "golang", Mode: "advanced", Limit: 20})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if resp.Total == nil || *resp.Total != 137 {
		t.Fatalf("total = %s, want 137", totalOf(resp))
	}
	if resp.TotalIsLowerBound {
		t.Errorf("recall came back under the window; total is exact, flag must be false")
	}
	if got := f.recallCalls[0].Lim; got != int32(recallLimit+1) {
		t.Errorf("recall LIMIT = %d, want window+1 (the overflow probe)", got)
	}
}

// TestAdvancedTotalIsLowerBoundWhenRecallCaps proves an over-full recall is
// reported honestly: the window size, marked as a lower bound — never a
// fabricated corpus-wide total.
func TestAdvancedTotalIsLowerBoundWhenRecallCaps(t *testing.T) {
	f := &fakeQuerier{corpus: 10_000}
	resp, err := newTestService(f).Search(context.Background(), Request{Query: "golang", Mode: "advanced", Limit: 20})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if resp.Total == nil || *resp.Total != recallLimit {
		t.Fatalf("total = %s, want the recall window size %d", totalOf(resp), recallLimit)
	}
	if !resp.TotalIsLowerBound {
		t.Errorf("recall hit its cap; total_is_lower_bound must be true")
	}
	if !resp.HasMore {
		t.Errorf("has_more must be true — the window can still grow")
	}
	// The probe row must never reach the client as a result.
	if len(resp.IDs) != 20 {
		t.Errorf("ids = %d, want 20", len(resp.IDs))
	}
}

// TestAdvancedPagingCrossesTheRecallBoundary is the regression test for the bug:
// a client paging forward past the base recall block used to get an empty page
// indistinguishable from the end of results. Every page up to the corpus size
// must now be non-empty, and the walk must terminate.
func TestAdvancedPagingCrossesTheRecallBoundary(t *testing.T) {
	const corpus = 1234
	const limit = 20
	f := &fakeQuerier{corpus: corpus}
	svc := newTestService(f)

	seen := 0
	pages := 0
	for offset := 0; ; offset += limit {
		resp, err := svc.Search(context.Background(), Request{
			Query: "golang", Mode: "advanced", Limit: limit, Offset: offset,
		})
		if err != nil {
			t.Fatalf("offset %d: %v", offset, err)
		}
		pages++
		if pages > 200 {
			t.Fatalf("paging did not terminate — has_more never went false")
		}
		if len(resp.IDs) == 0 {
			t.Fatalf("offset %d returned an EMPTY page while has_more was true on the "+
				"previous page — this is the recall cliff", offset)
		}
		seen += len(resp.IDs)
		if !resp.HasMore {
			break
		}
	}
	if seen != corpus {
		t.Errorf("walked %d results, want the whole %d-document corpus", seen, corpus)
	}
}

// TestAdvancedBoundaryPageIsNotTheEnd nails the exact off-by-block that used to
// break: the last page of the base block must say "more", and the first page
// past it must actually deliver.
func TestAdvancedBoundaryPageIsNotTheEnd(t *testing.T) {
	f := &fakeQuerier{corpus: 1234}
	svc := newTestService(f)

	last := mustSearch(t, svc, Request{Query: "golang", Mode: "advanced", Limit: 20, Offset: recallLimit - 20})
	if len(last.IDs) != 20 {
		t.Fatalf("last page of the base block: ids = %d, want 20", len(last.IDs))
	}
	if !last.HasMore {
		t.Errorf("last page of the base block must report has_more")
	}

	next := mustSearch(t, svc, Request{Query: "golang", Mode: "advanced", Limit: 20, Offset: recallLimit})
	if len(next.IDs) != 20 {
		t.Errorf("first page past the base block: ids = %d, want 20 (this was the cliff)", len(next.IDs))
	}
	// The window widened to two blocks, which the 1234-doc corpus still overflows,
	// so the total is the widened window and still a lower bound.
	if next.Total == nil || *next.Total != 2*recallLimit {
		t.Errorf("total = %s, want the widened window %d", totalOf(next), 2*recallLimit)
	}
	if !next.TotalIsLowerBound {
		t.Errorf("the corpus still overflows the widened window; total_is_lower_bound must be true")
	}

	// A corpus that FITS the widened window reports an exact total there.
	small := newTestService(&fakeQuerier{corpus: 700})
	fits := mustSearch(t, small, Request{Query: "golang", Mode: "advanced", Limit: 20, Offset: recallLimit})
	if fits.Total == nil || *fits.Total != 700 {
		t.Errorf("total = %s, want the exact 700-doc corpus", totalOf(fits))
	}
	if fits.TotalIsLowerBound {
		t.Errorf("the widened window covers the 700-doc corpus; total is exact")
	}
}

// totalOf renders Response.Total for failure messages ("<omitted>" when nil).
func totalOf(r Response) string {
	if r.Total == nil {
		return "<omitted>"
	}
	return strconv.Itoa(*r.Total)
}

// TestAdvancedStopsHonestlyAtTheCeiling proves that at the hard recall ceiling
// paging stops (has_more false, so no client loops on empty pages) while
// total_is_lower_bound stays true to say the corpus was NOT exhausted.
func TestAdvancedStopsHonestlyAtTheCeiling(t *testing.T) {
	f := &fakeQuerier{corpus: 50_000}
	svc := newTestService(f)

	resp := mustSearch(t, svc, Request{Query: "golang", Mode: "advanced", Limit: 20, Offset: maxRecallLimit - 20})
	if len(resp.IDs) != 20 {
		t.Fatalf("last servable page: ids = %d, want 20", len(resp.IDs))
	}
	if resp.HasMore {
		t.Errorf("has_more must be false at the ceiling — further pages cannot be served")
	}
	if !resp.TotalIsLowerBound {
		t.Errorf("total_is_lower_bound must stay true: the corpus was not exhausted")
	}
	if resp.Total == nil || *resp.Total != maxRecallLimit {
		t.Errorf("total = %s, want the ceiling %d", totalOf(resp), maxRecallLimit)
	}
	// And the recall never asks Postgres for more than the ceiling (+ the probe).
	if got := f.recallCalls[0].Lim; got != int32(maxRecallLimit+1) {
		t.Errorf("recall LIMIT = %d, want the ceiling+1", got)
	}
}

// TestAdvancedEmptyRecallIsExactZero proves a no-hit advanced query reports an
// exact zero rather than an unqualified one.
func TestAdvancedEmptyRecallIsExactZero(t *testing.T) {
	f := &fakeQuerier{corpus: 0}
	resp := mustSearch(t, newTestService(f), Request{Query: "golang", Mode: "advanced"})
	if resp.Total == nil || *resp.Total != 0 {
		t.Errorf("total = %s, want an exact 0", totalOf(resp))
	}
	if resp.TotalIsLowerBound || resp.HasMore {
		t.Errorf("empty recall: both flags must be false, got %v/%v", resp.TotalIsLowerBound, resp.HasMore)
	}
}

func mustSearch(t *testing.T, svc *Service, req Request) Response {
	t.Helper()
	resp, err := svc.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("search %+v: %v", req, err)
	}
	return resp
}

// A query known to be common is ranked while its words are counted; any other
// is not ranked until the count says so.
func TestCommonQueryIsRankedWhileItIsCounted(t *testing.T) {
	f := &fakeQuerier{corpus: CommonMatches, pool: 2000}
	svc := NewService(f, nil, nil, nil, nil)
	search := func(req Request) Response {
		t.Helper()
		resp, err := svc.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		return resp
	}

	counted := false
	f.onCount = func() { counted = true }
	f.onCommon = func() {
		if !counted {
			t.Error("a query not known to be common was ranked before it was counted")
		}
	}
	first := search(Request{Query: "sunset"})

	ranking := make(chan struct{})
	f.onCommon = func() { close(ranking) }
	f.onCount = func() {
		select {
		case <-ranking:
		case <-time.After(5 * time.Second):
			t.Error("the ranking did not start while the words were counted")
		}
	}
	if second := search(Request{Query: "sunset"}); !reflect.DeepEqual(first, second) {
		t.Errorf("second search = %+v, want the same as the first", second)
	}

	// The same words in one category are another matter.
	f.onCount, f.onCommon = func() {
		time.Sleep(50 * time.Millisecond) // long enough for an early ranking to start
		counted = true
	}, func() {
		if !counted {
			t.Error("a filter not searched before was taken for common")
		}
	}
	counted = false
	search(Request{Query: "sunset", Category: "music"})
}

// The hint must never decide the answer: a query that stopped being common is
// ranked in full, with its exact total, and is no longer started early.
func TestCommonQueryThatBecomesRareIsCountedExactly(t *testing.T) {
	f := &fakeQuerier{corpus: CommonMatches, pool: 2000}
	svc := NewService(f, nil, nil, nil, nil)
	ctx := context.Background()
	if _, err := svc.Search(ctx, Request{Query: "sunset"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	f.corpus = CommonMatches - 1
	for range 2 {
		resp, err := svc.Search(ctx, Request{Query: "sunset"})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if resp.TotalIsLowerBound || resp.Total == nil || *resp.Total != CommonMatches-1 {
			t.Errorf("total = %v (lower bound %v), want exactly %d", resp.Total, resp.TotalIsLowerBound, CommonMatches-1)
		}
	}
	if len(f.commonCalls) != 2 {
		t.Errorf("ranked %d times as common, want 2: once when it was, once before finding out", len(f.commonCalls))
	}
	// An early ranking that fails does not matter once the query is not common.
	f.corpus = CommonMatches
	if _, err := svc.Search(ctx, Request{Query: "sunset"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	f.corpus, f.commonErr = CommonMatches-1, errors.New("boom")
	if _, err := svc.Search(ctx, Request{Query: "sunset"}); err != nil {
		t.Errorf("Search: %v", err)
	}
}

func TestCommonQueriesAreBounded(t *testing.T) {
	var c commonQueries
	for i := range 3 * commonRemembered {
		c.set(commonQuery{query: strconv.Itoa(i)}, true)
	}
	if len(c.seen) > commonRemembered {
		t.Errorf("remembers %d queries, want at most %d", len(c.seen), commonRemembered)
	}
}
