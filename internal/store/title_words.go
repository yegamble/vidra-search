package store

import "context"

const (
	// titleWordsLargeCatalogue is the eligible-document count above which a word
	// must be in two titles to be used for corrections. In that many titles a word
	// used once is mostly a typing mistake itself, and there are very many of them.
	titleWordsLargeCatalogue = 10_000

	titleWordsLock = int64(0x7669647261776f72) // "vidrawor"
)

// RefreshTitleWords brings search.title_words up to date and returns the number of
// words added or changed.
func (s *Store) RefreshTitleWords(ctx context.Context) (int64, error) {
	tx, err := s.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Two replicas refreshing at once could deadlock on each other's rows.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, titleWordsLock); err != nil {
		return 0, err
	}
	q := s.Queries().WithTx(tx)
	large, err := q.HasMoreEligibleThan(ctx, titleWordsLargeCatalogue)
	if err != nil {
		return 0, err
	}
	minVideos := int64(1)
	if large {
		minVideos = 2
	}
	changed, err := q.RefreshTitleWords(ctx, minVideos)
	if err != nil {
		return 0, err
	}
	return changed, tx.Commit(ctx)
}
