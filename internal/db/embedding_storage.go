package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// StorageProbeSource tags the throwaway row ValidateEmbeddingStorage inserts.
// The row is always rolled back and never committed.
const StorageProbeSource = "openbrain-embedding-storage-probe"

// storageProbeTimeout bounds the probe insert. Without it, a binary started
// while a migration holds ACCESS EXCLUSIVE on thoughts would hang at startup
// instead of failing with a clear error.
const storageProbeTimeout = 10 * time.Second

// storageRollbackTimeout bounds the probe's rollback. Like bulkRollbackTimeout,
// rollback runs on a fresh context so an expired probe ctx cannot leave the
// connection mid-transaction.
const storageRollbackTimeout = 5 * time.Second

// pgDataException is the SQLSTATE pgvector raises for a vector whose
// dimension the column or index does not accept ("expected N dimensions").
const pgDataException = "22000"

// TxBeginner is satisfied by *pgxpool.Pool and by pgx.Tx (where Begin opens a
// savepoint), so the probe can run against a live pool or inside a caller's
// transaction.
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ValidateEmbedding runs every startup embedding check: the configured model
// and dimension must match the embedding_config row, and the thoughts table
// must accept a vector of that dimension. Binaries call it once before
// serving.
func ValidateEmbedding(ctx context.Context, cfgDB EmbeddingConfigDB, b TxBeginner, model string, dim int) error {
	if err := ValidateEmbeddingConfig(ctx, cfgDB, model, dim); err != nil {
		return err
	}
	return ValidateEmbeddingStorage(ctx, b, dim)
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
//
// The probe needs INSERT on thoughts, which every binary already needs to
// capture.
func ValidateEmbeddingStorage(ctx context.Context, b TxBeginner, dim int) (err error) {
	if dim <= 0 {
		return fmt.Errorf("validate embedding storage: dimension must be positive, got %d", dim)
	}
	if b == nil {
		return errors.New("validate embedding storage: no database handle")
	}
	probeCtx, cancel := context.WithTimeout(ctx, storageProbeTimeout)
	defer cancel()

	tx, err := b.Begin(probeCtx)
	if err != nil {
		return fmt.Errorf("validate embedding storage: begin: %w", err)
	}
	defer func() {
		rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), storageRollbackTimeout)
		defer rbCancel()
		if rbErr := tx.Rollback(rbCtx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			err = errors.Join(err, fmt.Errorf("validate embedding storage: rollback: %w", rbErr))
		}
	}()

	probe := make([]float32, dim)
	for i := range probe {
		probe[i] = 1 // non-zero: pgvector skips zero vectors in cosine indexes
	}
	_, err = insertThoughtTx(probeCtx, tx, "embedding storage probe (rolled back)", probe,
		"note", nil, StorageProbeSource, nil, nil)
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgDataException {
		return fmt.Errorf(
			"thoughts table cannot store %d-dim embeddings (check the embedding column type and any vector index on it): %w",
			dim, err)
	}
	return fmt.Errorf("validate embedding storage: probe insert of a %d-dim embedding failed: %w", dim, err)
}
