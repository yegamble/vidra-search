// Package search implements simple- and advanced-mode search (§1.7) for
// GET /internal/v1/search. It returns ranked video IDs only — vidra-core
// hydrates them and applies per-viewer visibility. Simple mode scores + filters
// in SQL (store.SearchSimple), which returns the exact hit count with the page.
// Advanced mode does a two-stage funnel: SQL stage-1 recall (store.SearchAdvancedRecall, capped at a
// window that widens with the requested page) then a Go stage-2 rerank
// (internal/ranking) over text / engagement / personalization features, with the
// ranker chosen by experiment assignment (heuristic or learned model). See the
// Response doc comment for how the two modes report their totals.
package search

import (
	"context"
	"log/slog"
	"sync"

	"github.com/google/uuid"

	"github.com/vidra/vidra-search/internal/experiment"
	"github.com/vidra/vidra-search/internal/normalize"
	"github.com/vidra/vidra-search/internal/paging"
	"github.com/vidra/vidra-search/internal/pgconv"
	"github.com/vidra/vidra-search/internal/ranking"
	"github.com/vidra/vidra-search/internal/spelling"
	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// ModelVersion identifies the W1 simple ranker.
const ModelVersion = "simple-v1"

// ExperimentKey is the experiment that routes advanced search to a ranker variant.
const ExperimentKey = "search_ranker"

const (
	defaultLimit = 20
	maxLimit     = 200
	// recallLimit is the base stage-1 advanced recall block: the window a
	// first-page advanced request recalls before the Go rerank.
	recallLimit = 500
	// maxRecallLimit is the hard ceiling on the advanced recall window. A request
	// paging past it is served an empty page with total_is_lower_bound set, which
	// is the response saying "we stopped looking" rather than "you reached the
	// end" — see the Response doc comment.
	maxRecallLimit = 4 * recallLimit
)

// Querier is the store surface search reads.
type Querier interface {
	SearchSimple(ctx context.Context, arg sqlcgen.SearchSimpleParams) ([]sqlcgen.SearchSimpleRow, error)
	CountWordMatches(ctx context.Context, arg sqlcgen.CountWordMatchesParams) (int64, error)
	SearchCommon(ctx context.Context, arg sqlcgen.SearchCommonParams) ([]sqlcgen.SearchCommonRow, error)
	SearchAdvancedRecall(ctx context.Context, arg sqlcgen.SearchAdvancedRecallParams) ([]sqlcgen.SearchAdvancedRecallRow, error)
	NeighborAffinity(ctx context.Context, arg sqlcgen.NeighborAffinityParams) ([]sqlcgen.NeighborAffinityRow, error)
	UserChannelAffinity(ctx context.Context, userID uuid.UUID) ([]sqlcgen.UserChannelAffinityRow, error)
	NeighborScoresFromSeeds(ctx context.Context, arg sqlcgen.NeighborScoresFromSeedsParams) ([]sqlcgen.NeighborScoresFromSeedsRow, error)
	spelling.Querier
}

// RankerProvider chooses the reranker for a request given the model version an
// experiment routes to. *model.Loader satisfies it; a nil provider falls back to
// the built-in heuristic.
type RankerProvider interface {
	RankerFor(wantVersion string) (ranking.Ranker, string)
}

// Experimenter assigns a subject to an experiment variant. *experiment.Registry
// satisfies it; nil disables experiments.
type Experimenter interface {
	Assign(key, subject string) (experiment.Assignment, bool)
}

// SessionVideoReader supplies the session's recent video ids (session-intent).
type SessionVideoReader interface {
	SessionVideos(ctx context.Context, sessionID string) []string
}

// Request is a parsed search request.
type Request struct {
	Query         string
	Limit         int
	Offset        int
	Tag           string
	Category      string
	Language      string
	License       string
	HideSensitive bool
	Mode          string
	UserID        string
	SessionID     string
	Personalized  bool
	// SkipCount leaves Response.Total nil for callers that do not need a total.
	// It is a no-op in advanced mode. The default — false — reports the count, because the point of the field is that the UI
	// gets a total.
	SkipCount bool
}

const (
	// CommonMatches is how many documents a query's words must be in before
	// simple mode stops ranking all of them. Ranking takes about 6 µs a match.
	CommonMatches = 50_000
	// commonNewest is how many of the newest documents are then searched.
	commonNewest = 50_000
	// commonEach is the most matches ranked from the newest documents, and again
	// from the most viewed.
	commonEach = 5_000
	// commonMinPool is the fewest matches worth ranking instead of all.
	commonMinPool = 1_000
	// commonRemembered is how many common queries are remembered before starting
	// over.
	commonRemembered = 1_000
)

// Hit is one ranked result: a video id and its score.
type Hit struct {
	VideoID string  `json:"video_id"`
	Score   float64 `json:"score"`
}

// Response is the search payload (§1.4).
//
// Paging contract — Total, TotalIsLowerBound and HasMore together let a client
// paging forward tell "you have seen every match" apart from "this service
// stopped looking", which a bare page of ids cannot express:
//
//   - Total counts the documents matching the query AND the request's filters
//     (eligibility, hide_sensitive, tag, category, language, license), ignoring
//     limit/offset. It is nil only when the caller asked to skip the count; nil
//     means "not computed", never "zero".
//   - In SIMPLE mode Total is EXACT, so `offset + len(IDs) == *Total` is a
//     reliable end-of-results test, unless the query's words are in
//     CommonMatches documents or more. Then only the newest and most viewed
//     matches are ranked and can be paged through, and Total is CommonMatches,
//     a LOWER BOUND.
//   - In ADVANCED mode Total is the size of the stage-1 recall set the Go
//     reranker actually saw — the number of ranked results this service can
//     serve, not the number of documents in the corpus that match. That recall
//     is capped (maxRecallLimit), so when the cap is reached Total is a LOWER
//     BOUND: more matching documents exist, they were never ranked.
//   - TotalIsLowerBound is true in exactly those two cases and false everywhere
//     else.
//   - HasMore is true when a forward page from this service would still return
//     at least one result. It is exact, and computed independently of Total, so
//     it stays correct under skip_count. It is false — and paging must stop —
//     once everything ranked has been served, which is precisely when
//     TotalIsLowerBound is the field that explains why.
//
// So: HasMore drives "fetch another page"; TotalIsLowerBound qualifies how the
// total should be rendered ("2,000 results" vs "top 2,000 results").
type Response struct {
	Query string `json:"query"`
	// CorrectedQuery is what was searched for instead when Query matched nothing and
	// has misspelt words; every other field is then about it. Empty otherwise.
	CorrectedQuery string                 `json:"corrected_query,omitempty"`
	IDs            []Hit                  `json:"ids"`
	ModelVersion   string                 `json:"model_version"`
	Experiment     *experiment.Assignment `json:"experiment,omitempty"`
	// Total is the hit count described above; nil when skip_count was requested.
	Total *int `json:"total,omitempty"`
	// TotalIsLowerBound marks Total as "at least this many" rather than exact.
	TotalIsLowerBound bool `json:"total_is_lower_bound"`
	// HasMore reports whether a further page would return results.
	HasMore bool `json:"has_more"`
}

// Service runs simple- and advanced-mode search.
type Service struct {
	q       Querier
	ranker  RankerProvider
	exp     Experimenter
	session SessionVideoReader
	logger  *slog.Logger

	common commonQueries
}

// commonQuery is what decides whether a query's words are common.
type commonQuery struct {
	query, tag, category, language, license string
	hideSensitive                           bool
}

// commonQueries remembers queries whose words were common when last searched.
// It is only a hint about what to start early; every search still counts.
type commonQueries struct {
	mu   sync.Mutex
	seen map[commonQuery]struct{}
}

func (c *commonQueries) has(query commonQuery) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.seen[query]
	return ok
}

func (c *commonQueries) set(query commonQuery, common bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !common {
		delete(c.seen, query)
		return
	}
	if c.seen == nil || len(c.seen) >= commonRemembered {
		c.seen = map[commonQuery]struct{}{}
	}
	c.seen[query] = struct{}{}
}

// NewService builds the search service. ranker, exp, and session may be nil:
// advanced mode then uses the built-in heuristic with no experiment routing and
// no session-intent signal.
func NewService(q Querier, ranker RankerProvider, exp Experimenter, session SessionVideoReader, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{q: q, ranker: ranker, exp: exp, session: session, logger: logger}
}

// Search runs the query and returns ranked ids. An empty (or whitespace-only)
// query returns no results rather than the whole corpus. mode=advanced runs the
// two-stage funnel; any other mode runs simple-mode SQL scoring. A query that
// matches nothing is searched for again with its misspelt words corrected.
func (s *Service) Search(ctx context.Context, req Request) (Response, error) {
	normalized := normalize.Normalize(req.Query)
	if normalized == "" {
		// An empty query matches nothing, and that zero is exact — say so rather
		// than leaving the client to guess whether the total was skipped.
		return Response{Query: req.Query, IDs: []Hit{}, ModelVersion: ModelVersion, Total: intPtr(0)}, nil
	}
	// The corrected query, if there is one, is searched for at the same time: one after
	// the other can outlast vidra-core's patience (800 ms) on a large catalogue.
	type answer struct {
		resp *Response
		err  error
	}
	correcting, stop := context.WithCancel(ctx)
	defer stop()
	corrected := make(chan answer, 1)
	go func() {
		resp, err := s.searchCorrected(correcting, req, normalized)
		corrected <- answer{resp, err}
	}()
	resp, err := s.search(ctx, req, normalized)
	if err != nil || len(resp.IDs) > 0 || (resp.Total != nil && *resp.Total > 0) {
		stop()
		<-corrected
		return resp, err
	}
	// Finding nothing is a complete answer, so a failure from here on returns that.
	better := <-corrected
	if better.err == nil && better.resp != nil {
		var none bool
		if none, better.err = s.matchesNothing(ctx, req, resp, normalized); none && better.err == nil {
			return *better.resp, nil
		}
	}
	if better.err != nil {
		s.logger.WarnContext(ctx, "search: spelling not corrected", "error", better.err)
	}
	return resp, nil
}

// searchCorrected answers for the query with its misspelt words corrected. It returns
// nil when there is nothing to correct or the corrected query matches nothing either.
func (s *Service) searchCorrected(ctx context.Context, req Request, normalized string) (*Response, error) {
	query, err := spelling.Correct(ctx, s.q, normalized, false)
	if err != nil || query == "" {
		return nil, err
	}
	resp, err := s.search(ctx, req, query)
	if err != nil {
		return nil, err
	}
	if none, err := s.matchesNothing(ctx, req, resp, query); err != nil || none {
		return nil, err
	}
	resp.CorrectedQuery = query
	return &resp, nil
}

// matchesNothing tells a query without matches from a page past its last one, so that
// either every page of a search is corrected or none is.
func (s *Service) matchesNothing(ctx context.Context, req Request, resp Response, query string) (bool, error) {
	if len(resp.IDs) > 0 {
		return false, nil
	}
	if resp.Total == nil && paging.Offset(req.Offset) > 0 {
		req.Offset, req.Limit = 0, 1
		first, err := s.search(ctx, req, query)
		return len(first.IDs) == 0, err
	}
	return resp.Total == nil || *resp.Total == 0, nil
}

func (s *Service) search(ctx context.Context, req Request, normalized string) (Response, error) {
	if req.Mode == "advanced" {
		return s.searchAdvanced(ctx, req, normalized)
	}
	return s.searchSimple(ctx, req, normalized)
}

// searchSimple is the SQL-scored path (§1.7 simple). Simple mode pushes
// limit/offset into SQL, so it has no recall cliff: its total is exact and
// HasMore is decided by over-fetching a single sentinel row, which keeps HasMore
// correct even when the caller skips the count.
func (s *Service) searchSimple(ctx context.Context, req Request, normalized string) (Response, error) {
	resp := Response{Query: req.Query, IDs: []Hit{}, ModelVersion: ModelVersion}
	limit := paging.Limit(req.Limit, defaultLimit, maxLimit)
	offset := paging.Offset(req.Offset)
	// Ask for one row past the page. Its presence — not an inference from the
	// count — is what makes HasMore exact.
	params := sqlcgen.SearchSimpleParams{
		Query:         normalized,
		HideSensitive: req.HideSensitive,
		Tag:           pgconv.OptStr(req.Tag),
		Category:      pgconv.OptStr(req.Category),
		Language:      pgconv.OptStr(req.Language),
		License:       pgconv.OptStr(req.License),
		Off:           int32(offset),
		Lim:           int32(limit + 1),
	}
	if common, ok, err := s.searchCommon(ctx, req, params, limit); err != nil || ok {
		return common, err
	}
	rows, err := s.q.SearchSimple(ctx, params)
	if err != nil {
		return Response{}, err
	}
	if !req.SkipCount {
		// Every row carries the exact total. A page past the last hit has no row
		// to carry it, so ask the first page for it.
		counted := rows
		if len(rows) == 0 && offset > 0 {
			params.Off, params.Lim = 0, 1
			if counted, err = s.q.SearchSimple(ctx, params); err != nil {
				return Response{}, err
			}
		}
		total := 0
		if len(counted) > 0 {
			total = int(counted[0].Total)
		}
		resp.Total = intPtr(total)
	}
	if len(rows) > limit {
		resp.HasMore = true
		rows = rows[:limit]
	}
	hits := make([]Hit, 0, len(rows))
	for _, r := range rows {
		hits = append(hits, Hit{VideoID: r.VideoID.String(), Score: r.Score})
	}
	resp.IDs = hits
	return resp, nil
}

// searchCommon answers for a query whose words are in CommonMatches documents or
// more, by ranking only the newest and most viewed of them. ok is false when the
// query is not that common, or when too few of those match to stand in for the
// rest; the caller then ranks every match.
func (s *Service) searchCommon(ctx context.Context, req Request, p sqlcgen.SearchSimpleParams, limit int) (resp Response, ok bool, err error) {
	params := sqlcgen.SearchCommonParams{
		Query: p.Query, HideSensitive: p.HideSensitive, Tag: p.Tag, Category: p.Category,
		Language: p.Language, License: p.License, Newest: commonNewest, Each: commonEach, Off: p.Off, Lim: p.Lim,
	}
	// A query that was common last time is ranked while its words are counted.
	var (
		rows    []sqlcgen.SearchCommonRow
		rankErr error
		started sync.WaitGroup
	)
	key := commonQuery{p.Query, req.Tag, req.Category, req.Language, req.License, req.HideSensitive}
	early := s.common.has(key)
	if early {
		started.Add(1)
		go func() {
			defer started.Done()
			rows, rankErr = s.q.SearchCommon(ctx, params)
		}()
	}
	matches, err := s.q.CountWordMatches(ctx, sqlcgen.CountWordMatchesParams{
		Query: p.Query, HideSensitive: p.HideSensitive, Tag: p.Tag, Category: p.Category,
		Language: p.Language, License: p.License, Ceiling: CommonMatches,
	})
	started.Wait()
	if err != nil {
		return Response{}, false, err
	}
	s.common.set(key, matches >= CommonMatches)
	if matches < CommonMatches {
		return Response{}, false, nil
	}
	if !early {
		rows, rankErr = s.q.SearchCommon(ctx, params)
	}
	if rankErr != nil {
		return Response{}, false, rankErr
	}
	// A page past the end has no row to carry the pool size. It has to be known:
	// every page of a search must make the same choice below.
	sized := rows
	if len(rows) == 0 && p.Off > 0 {
		params.Off, params.Lim = 0, 1
		if sized, err = s.q.SearchCommon(ctx, params); err != nil {
			return Response{}, false, err
		}
	}
	if len(sized) == 0 || sized[0].Pool < commonMinPool {
		return Response{}, false, nil
	}
	resp = Response{Query: req.Query, IDs: []Hit{}, ModelVersion: ModelVersion, TotalIsLowerBound: true}
	if !req.SkipCount {
		resp.Total = intPtr(CommonMatches)
	}
	if len(rows) > limit {
		resp.HasMore = true
		rows = rows[:limit]
	}
	for _, r := range rows {
		resp.IDs = append(resp.IDs, Hit{VideoID: r.VideoID.String(), Score: r.Score})
	}
	return resp, true, nil
}

// intPtr returns a pointer to v (Response.Total distinguishes 0 from "not computed").
func intPtr(v int) *int { return &v }
