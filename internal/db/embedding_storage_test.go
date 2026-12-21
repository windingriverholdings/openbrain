package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests need no database, so CI always runs them. The real-Postgres
// replay of the outage lives in embedding_storage_integration_test.go.

// fakeRow is the pgx.Row QueryRow returns: Scan yields scanErr or an id.
type fakeRow struct{ scanErr error }

func (r fakeRow) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	*(dest[0].(*string)) = "00000000-0000-0000-0000-000000000000"
	return nil
}

// fakeTx records what the probe does. Only QueryRow and Rollback are used;
// the embedded nil pgx.Tx panics if anything else is called.
type fakeTx struct {
	pgx.Tx
	insertErr   error
	rollbackErr error

	queryCtx   context.Context
	args       []any
	rolledBack bool
	rbCtxErr   error
}

func (f *fakeTx) QueryRow(ctx context.Context, _ string, args ...any) pgx.Row {
	f.queryCtx = ctx
	f.args = args
	return fakeRow{scanErr: f.insertErr}
}

func (f *fakeTx) Rollback(ctx context.Context) error {
	f.rolledBack = true
	f.rbCtxErr = ctx.Err()
	return f.rollbackErr
}

type fakeBeginner struct {
	tx       *fakeTx
	beginErr error
}

func (b *fakeBeginner) Begin(context.Context) (pgx.Tx, error) {
	if b.beginErr != nil {
		return nil, b.beginErr
	}
	return b.tx, nil
}

// fakeConfigDB is a fixed embedding_config row.
type fakeConfigDB struct {
	model string
	dim   int
	err   error
}

func (f fakeConfigDB) GetEmbeddingConfig(context.Context) (string, int, error) {
	return f.model, f.dim, f.err
}

func (f fakeConfigDB) UpdateEmbeddingConfig(context.Context, string, int) error { return nil }

func dimensionErr() error {
	return &pgconn.PgError{Code: pgDataException, Message: "expected 384 dimensions, not 768"}
}

func TestValidateEmbeddingStorage_AcceptsAndRollsBack(t *testing.T) {
	tx := &fakeTx{}
	require.NoError(t, ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: tx}, 768))

	assert.True(t, tx.rolledBack, "probe must always roll back")
	require.Len(t, tx.args, 7)
	vec := tx.args[2].(string)
	assert.Equal(t, 768, strings.Count(vec, ",")+1, "probe vector must have the configured dimension")
	assert.NotContains(t, vec, "0,", "probe must be non-zero so cosine indexes do not skip it")
	assert.Equal(t, StorageProbeSource, tx.args[5])
}

func TestValidateEmbeddingStorage_DimensionRejected(t *testing.T) {
	tx := &fakeTx{insertErr: dimensionErr()}
	err := ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: tx}, 768)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot store 768-dim embeddings")
	assert.Contains(t, err.Error(), "expected 384 dimensions, not 768")
	var pgErr *pgconn.PgError
	assert.ErrorAs(t, err, &pgErr, "the Postgres error must stay inspectable")
	assert.True(t, tx.rolledBack)
}

// Any other insert failure (permissions, constraint, lost connection) must not
// be blamed on the embedding column.
func TestValidateEmbeddingStorage_OtherInsertFailureNotBlamedOnDimension(t *testing.T) {
	cause := &pgconn.PgError{Code: "42501", Message: "permission denied for table thoughts"}
	tx := &fakeTx{insertErr: cause}
	err := ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: tx}, 768)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "cannot store")
	assert.Contains(t, err.Error(), "probe insert of a 768-dim embedding failed")
	assert.ErrorIs(t, err, cause)
}

func TestValidateEmbeddingStorage_BeginError(t *testing.T) {
	cause := errors.New("connection refused")
	err := ValidateEmbeddingStorage(context.Background(), &fakeBeginner{beginErr: cause}, 768)
	require.Error(t, err)
	assert.ErrorIs(t, err, cause)
	assert.Contains(t, err.Error(), "begin")
}

func TestValidateEmbeddingStorage_RollbackErrorJoined(t *testing.T) {
	rbErr := errors.New("conn busy")
	tx := &fakeTx{rollbackErr: rbErr}
	err := ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: tx}, 768)
	require.Error(t, err, "a failed rollback must not be reported as success")
	assert.ErrorIs(t, err, rbErr)

	tx = &fakeTx{insertErr: dimensionErr(), rollbackErr: rbErr}
	err = ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: tx}, 768)
	assert.ErrorIs(t, err, rbErr)
	assert.Contains(t, err.Error(), "cannot store 768-dim embeddings", "insert error must survive the join")
}

func TestValidateEmbeddingStorage_RollbackTxClosedIgnored(t *testing.T) {
	tx := &fakeTx{rollbackErr: pgx.ErrTxClosed}
	assert.NoError(t, ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: tx}, 768))
}

// The probe must carry a deadline (no hang behind a migration lock), and the
// rollback must still run on a live context after the caller's ctx is done.
func TestValidateEmbeddingStorage_TimeoutAndFreshRollbackCtx(t *testing.T) {
	tx := &fakeTx{}
	require.NoError(t, ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: tx}, 4))
	deadline, ok := tx.queryCtx.Deadline()
	require.True(t, ok, "probe insert must have a deadline")
	assert.WithinDuration(t, time.Now().Add(storageProbeTimeout), deadline, storageProbeTimeout)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tx = &fakeTx{insertErr: context.Canceled}
	_ = ValidateEmbeddingStorage(ctx, &fakeBeginner{tx: tx}, 4)
	assert.True(t, tx.rolledBack)
	assert.NoError(t, tx.rbCtxErr, "rollback ctx must not inherit the caller's cancellation")
}

func TestValidateEmbeddingStorage_RejectsBadInput(t *testing.T) {
	assert.ErrorContains(t, ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: &fakeTx{}}, 0),
		"dimension must be positive")
	assert.ErrorContains(t, ValidateEmbeddingStorage(context.Background(), &fakeBeginner{tx: &fakeTx{}}, -1),
		"dimension must be positive")
	assert.ErrorContains(t, ValidateEmbeddingStorage(context.Background(), nil, 768),
		"no database handle")
}

func TestValidateEmbedding_RunsBothChecks(t *testing.T) {
	ctx := context.Background()
	ok := fakeConfigDB{model: "nomic-embed-text", dim: 768}

	tx := &fakeTx{}
	require.NoError(t, ValidateEmbedding(ctx, ok, &fakeBeginner{tx: tx}, "nomic-embed-text", 768))
	assert.True(t, tx.rolledBack, "storage probe must run when config matches")

	tx = &fakeTx{}
	err := ValidateEmbedding(ctx, fakeConfigDB{model: "other", dim: 768}, &fakeBeginner{tx: tx},
		"nomic-embed-text", 768)
	assert.ErrorContains(t, err, "embedding config mismatch")
	assert.False(t, tx.rolledBack, "config mismatch must stop before the storage probe")

	tx = &fakeTx{insertErr: dimensionErr()}
	err = ValidateEmbedding(ctx, ok, &fakeBeginner{tx: tx}, "nomic-embed-text", 768)
	assert.ErrorContains(t, err, "cannot store 768-dim embeddings")

	cause := errors.New("no embedding_config row")
	err = ValidateEmbedding(ctx, fakeConfigDB{err: cause}, &fakeBeginner{tx: &fakeTx{}}, "m", 768)
	assert.ErrorIs(t, err, cause)
}
