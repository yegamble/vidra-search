package store

import "context"

const (
	// HomeRankingMinDocuments is the eligible-document count above which the
	// home orders are precomputed. Below it, ranking live takes milliseconds.
	HomeRankingMinDocuments = 10_000
	// HomeRankingDepth is how much of each order is kept. A home request reads
	// at most 200 rows; the rest covers documents taken down since the refresh.
	HomeRankingDepth = 500

	homeRankingLock = int64(0x7669647261686f6d) // "vidrahom"
)

// RefreshHomeRankings rewrites search.home_rankings, in one transaction so a
// reader sees the old orders or the new ones. With minDocuments eligible
// documents or fewer it leaves the table empty, which sends requests back to
// ranking live. It returns the number of rows stored.
func (s *Store) RefreshHomeRankings(ctx context.Context, minDocuments, depth int32) (int64, error) {
	tx, err := s.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Two replicas refreshing at once would each store a full copy.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, homeRankingLock); err != nil {
		return 0, err
	}
	q := s.Queries().WithTx(tx)
	if err := q.ClearHomeRankings(ctx); err != nil {
		return 0, err
	}
	large, err := q.HasMoreEligibleThan(ctx, minDocuments)
	if err != nil {
		return 0, err
	}
	var stored int64
	if large {
		trending, err := q.FillTrendingRanking(ctx, depth)
		if err != nil {
			return 0, err
		}
		popular, err := q.FillPopularRanking(ctx, depth)
		if err != nil {
			return 0, err
		}
		stored = trending + popular
	}
	return stored, tx.Commit(ctx)
}
