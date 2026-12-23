// Package recommendation implements simple-mode related and home feeds (§1.8)
// for GET /internal/v1/recommendations/*. Both return ranked video IDs with a
// reason, composed deterministically from indexed candidate queries with a
// per-channel cap so no single creator dominates a feed.
package recommendation

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-search/internal/experiment"
	"github.com/vidra/vidra-search/internal/paging"
	"github.com/vidra/vidra-search/internal/pgconv"
	"github.com/vidra/vidra-search/internal/ranking"
	"github.com/vidra/vidra-search/internal/store/sqlcgen"
	"github.com/vidra/vidra-search/internal/trending"
)

// ModelVersion identifies the W1 simple recommender.
const ModelVersion = "simple-v1"

// AdvancedModelVersion identifies the W3 advanced (two-stage) recommender.
const AdvancedModelVersion = "advanced-v1"

// ExperimentKey routes recommendations to an experiment variant (for labelling;
// the recommender scoring is heuristic in v1).
const ExperimentKey = "rec_ranker"

const (
	defaultLimit    = 20
	maxRelatedLimit = 50
	maxHomeLimit    = 100
	// perChannelCap bounds how many results one channel may contribute.
	perChannelCap = 2
	// sameChannelCap bounds the same-channel "similar" seed for related.
	sameChannelCap = 2
	// closeOverlap is the overlap from which RelatedByCloseOverlap misses nothing.
	closeOverlap = 3
	// maxCloseTags bounds the tag pairs RelatedByCloseOverlap looks up. Core
	// allows five tags on a video.
	maxCloseTags = 5
)

// Reason values (§1.4 enum).
const (
	ReasonSubscribed = "subscribed"
	ReasonSimilar    = "similar"
	ReasonTrending   = "trending"
	ReasonCoWatch    = "co_watch"
	ReasonFresh      = "fresh"
	ReasonPopular    = "popular"
)

// Querier is the store surface the recommenders read.
type Querier interface {
	GetDocument(ctx context.Context, videoID uuid.UUID) (sqlcgen.GetDocumentRow, error)
	RelatedSameChannel(ctx context.Context, arg sqlcgen.RelatedSameChannelParams) ([]sqlcgen.RelatedSameChannelRow, error)
	RelatedByOverlap(ctx context.Context, arg sqlcgen.RelatedByOverlapParams) ([]sqlcgen.RelatedByOverlapRow, error)
	RelatedByCloseOverlap(ctx context.Context, arg sqlcgen.RelatedByCloseOverlapParams) ([]sqlcgen.RelatedByCloseOverlapRow, error)
	PopularEligible(ctx context.Context, arg sqlcgen.PopularEligibleParams) ([]sqlcgen.PopularEligibleRow, error)
	HomeTrending(ctx context.Context, arg sqlcgen.HomeTrendingParams) ([]sqlcgen.HomeTrendingRow, error)
	RankedPopular(ctx context.Context, arg sqlcgen.RankedPopularParams) ([]sqlcgen.RankedPopularRow, error)
	RankedTrending(ctx context.Context, arg sqlcgen.RankedTrendingParams) ([]sqlcgen.RankedTrendingRow, error)
	HomeRecent(ctx context.Context, arg sqlcgen.HomeRecentParams) ([]sqlcgen.HomeRecentRow, error)
	ListEligibleByIDs(ctx context.Context, arg sqlcgen.ListEligibleByIDsParams) ([]sqlcgen.ListEligibleByIDsRow, error)
	// Advanced (§1.8).
	NeighborsForVideo(ctx context.Context, arg sqlcgen.NeighborsForVideoParams) ([]sqlcgen.NeighborsForVideoRow, error)
	NeighborsForSeeds(ctx context.Context, arg sqlcgen.NeighborsForSeedsParams) ([]sqlcgen.NeighborsForSeedsRow, error)
	NeighborsForUserWatches(ctx context.Context, arg sqlcgen.NeighborsForUserWatchesParams) ([]sqlcgen.NeighborsForUserWatchesRow, error)
	NeighborAffinity(ctx context.Context, arg sqlcgen.NeighborAffinityParams) ([]sqlcgen.NeighborAffinityRow, error)
	UserChannelAffinity(ctx context.Context, userID uuid.UUID) ([]sqlcgen.UserChannelAffinityRow, error)
	ListDocFeaturesByIDs(ctx context.Context, arg sqlcgen.ListDocFeaturesByIDsParams) ([]sqlcgen.ListDocFeaturesByIDsRow, error)
	RecentlyWatchedVideos(ctx context.Context, arg sqlcgen.RecentlyWatchedVideosParams) ([]uuid.UUID, error)
	FreshLowViewEligible(ctx context.Context, arg sqlcgen.FreshLowViewEligibleParams) ([]sqlcgen.FreshLowViewEligibleRow, error)
	ListServiceConfig(ctx context.Context) ([]sqlcgen.SearchServiceConfig, error)
}

// TrendingReader supplies the gated Redis trending-video list for the home feed.
// nil disables it (the feed then uses the SQL gravity trending path).
type TrendingReader interface {
	TrendingVideos(ctx context.Context) []trending.Scored
}

// Experimenter assigns a subject to an experiment variant (nil disables it).
type Experimenter interface {
	Assign(key, subject string) (experiment.Assignment, bool)
}

// RankerProvider is accepted for symmetry with search and future learned rec
// models; the v1 recommender scoring is heuristic, so it is currently unused.
type RankerProvider interface {
	RankerFor(wantVersion string) (ranking.Ranker, string)
}

// SessionReader supplies the session's recent video ids (session co-watch seed).
type SessionReader interface {
	SessionVideos(ctx context.Context, sessionID string) []string
}

// Item is one recommended video with its provenance.
type Item struct {
	VideoID string  `json:"video_id"`
	Score   float64 `json:"score"`
	Reason  string  `json:"reason"`
}

// Response is the recommendations payload (§1.4).
type Response struct {
	Items        []Item                 `json:"items"`
	ModelVersion string                 `json:"model_version"`
	Experiment   *experiment.Assignment `json:"experiment,omitempty"`
}

// RelatedRequest is a parsed related-feed request.
type RelatedRequest struct {
	VideoID       uuid.UUID
	Limit         int
	HideSensitive bool
	UserID        string
	SessionID     string
	Personalized  bool
}

// HomeRequest is a parsed home-feed request.
type HomeRequest struct {
	Limit         int
	HideSensitive bool
	Lang          string
	UserID        string
	SessionID     string
	Personalized  bool
}

// Service composes related and home feeds.
type Service struct {
	q       Querier
	trend   TrendingReader
	ranker  RankerProvider
	exp     Experimenter
	session SessionReader
	logger  *slog.Logger
}

// NewService builds the recommendation service. trend, ranker, exp, and session
// may be nil (the feed degrades gracefully: SQL trending path, no experiment
// label, no session co-watch seed).
func NewService(q Querier, trend TrendingReader, ranker RankerProvider, exp Experimenter, session SessionReader, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{q: q, trend: trend, ranker: ranker, exp: exp, session: session, logger: logger}
}

// advancedMode reports whether the instance search_mode is "advanced" (read from
// service_config; default simple). A config-read error falls back to simple.
func (s *Service) advancedMode(ctx context.Context) bool {
	rows, err := s.q.ListServiceConfig(ctx)
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.Key == "search_mode" {
			return r.Value == "advanced"
		}
	}
	return false
}

// candidate is an internal, pre-scored recommendation with its channel (for the
// per-channel cap) and reason.
type candidate struct {
	videoID   uuid.UUID
	channelID pgtype.UUID
	reason    string
}

// Related builds the related feed, dispatching to the advanced two-stage
// recommender when the instance search_mode is advanced, else the simple
// composition. Both return the same response shape.
func (s *Service) Related(ctx context.Context, req RelatedRequest) (Response, error) {
	if s.advancedMode(ctx) {
		return s.relatedAdvanced(ctx, req)
	}
	return s.relatedSimple(ctx, req.VideoID, req.Limit, req.HideSensitive)
}

// Home builds the home feed, dispatching to the advanced recommender when the
// instance search_mode is advanced, else the simple mix.
func (s *Service) Home(ctx context.Context, req HomeRequest) (Response, error) {
	if s.advancedMode(ctx) {
		return s.homeAdvanced(ctx, req)
	}
	return s.homeSimple(ctx, req.Limit, req.HideSensitive, req.Lang)
}

// relatedSimple builds the related feed for a seed video (§1.8 simple): up to two
// recent same-channel videos, then tag/category/language overlap, then a popular
// fill. Excludes the seed; respects eligibility + hide_sensitive; caps each
// channel. A missing seed yields an empty feed.
func (s *Service) relatedSimple(ctx context.Context, videoID uuid.UUID, limit int, hideSensitive bool) (Response, error) {
	limit = paging.Limit(limit, defaultLimit, maxRelatedLimit)
	resp := Response{Items: []Item{}, ModelVersion: ModelVersion}

	seed, err := s.q.GetDocument(ctx, videoID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return resp, nil
		}
		return Response{}, err
	}

	comp := newComposer(limit)
	comp.exclude(videoID)

	// 1. Same-channel recent (cap 2).
	if _, ok := pgconv.UUIDValue(seed.ChannelID); ok {
		rows, err := s.q.RelatedSameChannel(ctx, sqlcgen.RelatedSameChannelParams{
			HideSensitive: hideSensitive, ChannelID: seed.ChannelID, VideoID: videoID, Lim: sameChannelCap,
		})
		if err != nil {
			return Response{}, err
		}
		for _, r := range rows {
			comp.add(candidate{videoID: r.VideoID, channelID: r.ChannelID, reason: ReasonSimilar})
		}
	}

	// 2. Tag/category/language overlap.
	if !comp.full() {
		rows, err := s.relatedByOverlap(ctx, sqlcgen.RelatedByOverlapParams{
			Category: seed.Category, Language: seed.Language, Tags: distinct(seed.Tags),
			HideSensitive: hideSensitive, VideoID: videoID, Lim: int32(limit * 3),
		})
		if err != nil {
			return Response{}, err
		}
		for _, r := range rows {
			comp.add(candidate{videoID: r.VideoID, channelID: r.ChannelID, reason: ReasonSimilar})
		}
	}

	// 3. Popular fill.
	if !comp.full() {
		rows, err := s.popular(ctx, sqlcgen.PopularEligibleParams{
			HideSensitive: hideSensitive, Exclude: comp.excluded(), Lim: int32(limit),
		})
		if err != nil {
			return Response{}, err
		}
		for _, r := range rows {
			comp.add(candidate{videoID: r.VideoID, channelID: r.ChannelID, reason: ReasonPopular})
		}
	}

	resp.Items = comp.items()
	return resp, nil
}

// relatedByOverlap returns what RelatedByOverlap does. That statement reads every
// video sharing the category or the language, so the close matches are tried
// first: when they alone fill the limit, no other video can displace them.
func (s *Service) relatedByOverlap(ctx context.Context, p sqlcgen.RelatedByOverlapParams) ([]sqlcgen.RelatedByOverlapRow, error) {
	most := len(p.Tags)
	if p.Category != nil {
		most++
	}
	if p.Language != nil {
		most++
	}
	if len(p.Tags) == 0 || len(p.Tags) > maxCloseTags || most < closeOverlap {
		return s.q.RelatedByOverlap(ctx, p)
	}
	near, err := s.q.RelatedByCloseOverlap(ctx, sqlcgen.RelatedByCloseOverlapParams{
		Category: p.Category, Language: p.Language, Tags: p.Tags,
		HideSensitive: p.HideSensitive, VideoID: p.VideoID, Lim: p.Lim,
	})
	if err != nil {
		return nil, err
	}
	if len(near) < int(p.Lim) || near[len(near)-1].Overlap < closeOverlap {
		return s.q.RelatedByOverlap(ctx, p)
	}
	rows := make([]sqlcgen.RelatedByOverlapRow, len(near))
	for i, r := range near {
		rows[i] = sqlcgen.RelatedByOverlapRow(r)
	}
	return rows, nil
}

// homeSimple builds the home feed (§1.8 simple): a language-aware mix of
// HN-gravity trending, fresh, and popular, interleaved so all three contribute,
// with a per-channel cap.
func (s *Service) homeSimple(ctx context.Context, limit int, hideSensitive bool, lang string) (Response, error) {
	limit = paging.Limit(limit, defaultLimit, maxHomeLimit)
	resp := Response{Items: []Item{}, ModelVersion: ModelVersion}
	language := pgconv.OptStr(lang)
	fetch := int32(limit * 2)

	// Prefer the gated Redis trending list; fall back to SQL HN-gravity when it is
	// empty or unavailable (§1.8 home, W2 upgrade).
	trendingCands := s.redisTrendingCandidates(ctx, hideSensitive)
	if trendingCands == nil {
		rows, err := s.homeTrending(ctx, sqlcgen.HomeTrendingParams{
			HideSensitive: hideSensitive, Exclude: nil, Language: language, Lim: fetch,
		})
		if err != nil {
			return Response{}, err
		}
		trendingCands = make([]candidate, 0, len(rows))
		for _, r := range rows {
			trendingCands = append(trendingCands, candidate{videoID: r.VideoID, channelID: r.ChannelID, reason: ReasonTrending})
		}
	}

	recent, err := s.q.HomeRecent(ctx, sqlcgen.HomeRecentParams{
		HideSensitive: hideSensitive, Exclude: nil, Language: language, Lim: fetch,
	})
	if err != nil {
		return Response{}, err
	}
	popular, err := s.popular(ctx, sqlcgen.PopularEligibleParams{
		HideSensitive: hideSensitive, Exclude: nil, Lim: fetch,
	})
	if err != nil {
		return Response{}, err
	}

	recentCands := make([]candidate, 0, len(recent))
	for _, r := range recent {
		recentCands = append(recentCands, candidate{videoID: r.VideoID, channelID: r.ChannelID, reason: ReasonFresh})
	}
	popularCands := make([]candidate, 0, len(popular))
	for _, r := range popular {
		popularCands = append(popularCands, candidate{videoID: r.VideoID, channelID: r.ChannelID, reason: ReasonPopular})
	}
	streams := [][]candidate{trendingCands, recentCands, popularCands}

	comp := newComposer(limit)
	// Round-robin interleave so trending/fresh/popular all contribute.
	for i := 0; !comp.full(); i++ {
		progressed := false
		for _, stream := range streams {
			if i < len(stream) {
				comp.add(stream[i])
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	resp.Items = comp.items()
	return resp, nil
}

// redisTrendingCandidates turns the gated Redis trending-video list into ordered
// candidates, keeping only the still-eligible (and non-sensitive when requested)
// documents and preserving the trending order. It returns nil — signalling the
// caller to fall back to SQL gravity — when the list is unavailable, empty, or
// yields no eligible videos.
func (s *Service) redisTrendingCandidates(ctx context.Context, hideSensitive bool) []candidate {
	if s.trend == nil {
		return nil
	}
	scored := s.trend.TrendingVideos(ctx)
	if len(scored) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(scored))
	for _, sc := range scored {
		if id, err := uuid.Parse(sc.Item); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.q.ListEligibleByIDs(ctx, sqlcgen.ListEligibleByIDsParams{HideSensitive: hideSensitive, Ids: ids})
	if err != nil {
		return nil
	}
	eligible := make(map[uuid.UUID]pgtype.UUID, len(rows))
	for _, r := range rows {
		eligible[r.VideoID] = r.ChannelID
	}
	cands := make([]candidate, 0, len(scored))
	for _, sc := range scored {
		id, err := uuid.Parse(sc.Item)
		if err != nil {
			continue
		}
		ch, ok := eligible[id]
		if !ok {
			continue
		}
		cands = append(cands, candidate{videoID: id, channelID: ch, reason: ReasonTrending})
	}
	if len(cands) == 0 {
		return nil
	}
	return cands
}

// --- composer: dedupe + per-channel cap + deterministic scoring ---

type composer struct {
	limit    int
	seen     map[uuid.UUID]bool
	perChan  map[uuid.UUID]int
	excludes []uuid.UUID
	picks    []candidate
}

func newComposer(limit int) *composer {
	return &composer{limit: limit, seen: map[uuid.UUID]bool{}, perChan: map[uuid.UUID]int{}}
}

func (c *composer) exclude(id uuid.UUID) {
	c.seen[id] = true
	c.excludes = append(c.excludes, id)
}

func (c *composer) excluded() []uuid.UUID {
	// Exclude already-picked ids as well, so a fill query never re-proposes them.
	out := append([]uuid.UUID(nil), c.excludes...)
	for _, p := range c.picks {
		out = append(out, p.videoID)
	}
	return out
}

func (c *composer) full() bool { return len(c.picks) >= c.limit }

func (c *composer) add(cand candidate) {
	if c.full() || c.seen[cand.videoID] {
		return
	}
	if ch, ok := pgconv.UUIDValue(cand.channelID); ok {
		if c.perChan[ch] >= perChannelCap {
			return
		}
		c.perChan[ch]++
	}
	c.seen[cand.videoID] = true
	c.picks = append(c.picks, cand)
}

// items assigns descending synthetic scores so the emitted order equals score
// order (vidra-core preserves id order; the score is an informational hint).
func (c *composer) items() []Item {
	n := len(c.picks)
	out := make([]Item, 0, n)
	for i, p := range c.picks {
		out = append(out, Item{
			VideoID: p.videoID.String(),
			Score:   float64(n-i) / float64(n),
			Reason:  p.reason,
		})
	}
	return out
}

// distinct returns s without duplicates, never nil.
func distinct(s []string) []string {
	out := append([]string{}, s...)
	slices.Sort(out)
	return slices.Compact(out)
}
