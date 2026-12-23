package recommendation

import (
	"context"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

// homeTrending and popular read the precomputed orders (home_rankings, at most
// a few minutes old), and rank live when those cannot fill the request: a small
// catalogue, no refresh yet, or too many documents taken down since the last one.

func (s *Service) homeTrending(ctx context.Context, p sqlcgen.HomeTrendingParams) ([]sqlcgen.HomeTrendingRow, error) {
	ranked, err := s.q.RankedTrending(ctx, sqlcgen.RankedTrendingParams{
		HideSensitive: p.HideSensitive, Language: p.Language, Lim: p.Lim,
	})
	if err != nil {
		return nil, err
	}
	if len(ranked) < int(p.Lim) {
		return s.q.HomeTrending(ctx, p)
	}
	rows := make([]sqlcgen.HomeTrendingRow, len(ranked))
	for i, r := range ranked {
		rows[i] = sqlcgen.HomeTrendingRow{VideoID: r.VideoID, ChannelID: r.ChannelID}
	}
	return rows, nil
}

func (s *Service) popular(ctx context.Context, p sqlcgen.PopularEligibleParams) ([]sqlcgen.PopularEligibleRow, error) {
	ranked, err := s.q.RankedPopular(ctx, sqlcgen.RankedPopularParams(p))
	if err != nil {
		return nil, err
	}
	if len(ranked) < int(p.Lim) {
		return s.q.PopularEligible(ctx, p)
	}
	rows := make([]sqlcgen.PopularEligibleRow, len(ranked))
	for i, r := range ranked {
		rows[i] = sqlcgen.PopularEligibleRow(r)
	}
	return rows, nil
}
