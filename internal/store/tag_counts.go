package store

import (
	"context"

	"github.com/vidra/vidra-search/internal/store/sqlcgen"
)

const (
	// TagCountMinDocuments is the eligible-document count above which tag counts
	// are precomputed. Below it, counting live takes milliseconds.
	TagCountMinDocuments = 10_000

	tagCountCursor = "tag_counts"
	tagCountLock   = int64(0x7669647261746167) // "vidratag"
)

// RefreshTagCounts rewrites search.tag_counts and marks it ready, in one
// transaction. With minDocuments eligible documents or fewer it empties and
// unmarks it, which sends requests back to counting live. It returns the number
// of rows stored.
func (s *Store) RefreshTagCounts(ctx context.Context, minDocuments int32) (int64, error) {
	tx, err := s.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Two replicas refreshing at once would each store a full copy.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tagCountLock); err != nil {
		return 0, err
	}
	q := s.Queries().WithTx(tx)
	if err := q.ClearTagCounts(ctx); err != nil {
		return 0, err
	}
	large, err := q.HasMoreEligibleThan(ctx, minDocuments)
	if err != nil {
		return 0, err
	}
	var stored, ready int64
	if large {
		if stored, err = q.FillTagCounts(ctx); err != nil {
			return 0, err
		}
		ready = 1
	}
	if err := q.SetWorkerCursor(ctx, sqlcgen.SetWorkerCursorParams{CursorName: tagCountCursor, CursorPos: ready}); err != nil {
		return 0, err
	}
	return stored, tx.Commit(ctx)
}
