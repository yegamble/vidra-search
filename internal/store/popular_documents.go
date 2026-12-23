package store

import "context"

const (
	// PopularMinDocuments is the eligible-document count above which the list is
	// kept. It is search's CommonMatches: no word can be common in fewer.
	PopularMinDocuments = 50_000
	// PopularDepth is how many are kept. Searching reads them all, so a longer
	// list is a slower search: 50,000 cost up to 0.5 s more than 20,000 at 2M.
	PopularDepth = 20_000

	popularLock = int64(0x7669647261706f70) // "vidrapop"
)

// RefreshPopularDocuments rewrites search.popular_documents in one transaction,
// or empties it for minDocuments eligible documents or fewer. It returns the
// number of rows stored.
func (s *Store) RefreshPopularDocuments(ctx context.Context, minDocuments, depth int32) (int64, error) {
	tx, err := s.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Two replicas refreshing at once would collide on the primary key.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, popularLock); err != nil {
		return 0, err
	}
	q := s.Queries().WithTx(tx)
	if err := q.ClearPopularDocuments(ctx); err != nil {
		return 0, err
	}
	large, err := q.HasMoreEligibleThan(ctx, minDocuments)
	if err != nil {
		return 0, err
	}
	var stored int64
	if large {
		if stored, err = q.FillPopularDocuments(ctx, depth); err != nil {
			return 0, err
		}
	}
	return stored, tx.Commit(ctx)
}
