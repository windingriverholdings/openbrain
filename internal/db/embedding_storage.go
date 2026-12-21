package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// StorageProbeSource tags the throwaway row ValidateEmbeddingStorage inserts.
// The row is always rolled back and never committed.
const StorageProbeSource = "openbrain-embedding-storage-probe"

// txBeginner is satisfied by *pgxpool.Pool and by pgx.Tx (where Begin opens a
// savepoint), so the probe can run against a live pool or inside a caller's
// transaction.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ValidateEmbeddingStorage proves the thoughts table can actually store a
// vector of the configured dimension by inserting one inside a transaction
// and rolling it back.
//
// ValidateEmbeddingConfig only compares env against the embedding_config row.
// It cannot see what the storage itself enforces: a column typmod, or a
// pgvector index whose on-disk metadata still records an old dimension. In
// 2026 a stale HNSW index built when the column was vector(384) made every
// 768-dim capture fail with "expected 384 dimensions, not 768" while the
// config check passed. A real insert is the only check that covers every
// layer that can reject a vector.
func ValidateEmbeddingStorage(ctx context.Context, b txBeginner, dim int) (err error) {
	if dim <= 0 {
		return fmt.Errorf("validate embedding storage: dimension must be positive, got %d", dim)
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("validate embedding storage: begin: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			err = errors.Join(err, fmt.Errorf("validate embedding storage: rollback: %w", rbErr))
		}
	}()

	probe := make([]float32, dim)
	for i := range probe {
		probe[i] = 1 // non-zero: pgvector skips zero vectors in cosine indexes
	}
	if _, err := insertThoughtTx(ctx, tx, "embedding storage probe (rolled back)", probe,
		"note", nil, StorageProbeSource, nil, nil); err != nil {
		return fmt.Errorf(
			"thoughts table cannot store %d-dim embeddings (check the embedding column type and any vector index on it): %w",
			dim, err)
	}
	return nil
}
