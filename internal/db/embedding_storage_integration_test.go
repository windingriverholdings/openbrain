package db

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Everything below runs inside one transaction that is rolled back, so it is
// safe against any database (no index, row or schema change survives).

// TestValidateEmbeddingStorage_RejectsDimensionMismatch is the guard for the
// 2026-12 outage: storage that enforces a different dimension than the model
// produces must fail validation instead of failing every capture at runtime.
//
// It replays the outage on a TEMP table named thoughts, which shadows the
// real one for this transaction (pg_temp is first on the search path) and
// needs no table ownership: build an HNSW index while the column is
// vector(4), then make the column untyped as migration 008 did. The index
// keeps enforcing 4 dimensions, exactly as the real index kept 384.
func TestValidateEmbeddingStorage_RejectsDimensionMismatch(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })

	for _, stmt := range []string{
		`CREATE TEMP TABLE thoughts (LIKE public.thoughts
			INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS)`,
		`ALTER TABLE pg_temp.thoughts ALTER COLUMN embedding TYPE vector(4)`,
		`CREATE INDEX ON pg_temp.thoughts USING hnsw (embedding vector_cosine_ops)`,
		`ALTER TABLE pg_temp.thoughts ALTER COLUMN embedding TYPE vector`,
	} {
		_, err = tx.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	err = ValidateEmbeddingStorage(ctx, tx, 768)
	require.Error(t, err, "768-dim model against 4-dim storage must fail validation")
	assert.Contains(t, err.Error(), "expected 4 dimensions, not 768")
	assert.Contains(t, err.Error(), "cannot store 768-dim embeddings")

	assert.NoError(t, ValidateEmbeddingStorage(ctx, tx, 4),
		"matching dimension must pass validation")
}

// TestValidateEmbeddingStorage_LiveSchemaAcceptsConfiguredDim checks the
// target database itself accepts the default 768-dim model output.
func TestValidateEmbeddingStorage_LiveSchemaAcceptsConfiguredDim(t *testing.T) {
	pool := integrationPool(t)
	assert.NoError(t, ValidateEmbeddingStorage(context.Background(), pool, 768))
}

// TestValidateEmbeddingStorage_LeavesNoRow proves the probe never commits.
func TestValidateEmbeddingStorage_LeavesNoRow(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()
	_ = ValidateEmbeddingStorage(ctx, pool, 768)

	var n int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM thoughts WHERE source = $1`, StorageProbeSource).Scan(&n))
	assert.Zero(t, n, "probe row must be rolled back")
}

func TestValidateEmbeddingStorage_RejectsNonPositiveDim(t *testing.T) {
	assert.Error(t, ValidateEmbeddingStorage(context.Background(), nil, 0))
}

// TestMigration011_FixesStaleIndex runs sql/011 against a replay of the
// outage (HNSW built at vector(384), column then made untyped by 008) and
// proves 768-dim inserts are rejected before and accepted after.
func TestMigration011_FixesStaleIndex(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()

	migration, err := os.ReadFile("../../sql/011_pin_embedding_dim_768.sql")
	require.NoError(t, err)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })

	for _, stmt := range []string{
		`CREATE TEMP TABLE thoughts (LIKE public.thoughts
			INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS)`,
		`ALTER TABLE pg_temp.thoughts ALTER COLUMN embedding TYPE vector(384)`,
		`CREATE INDEX ON pg_temp.thoughts USING hnsw (embedding vector_cosine_ops)`,
		`ALTER TABLE pg_temp.thoughts ALTER COLUMN embedding TYPE vector`,
		`INSERT INTO pg_temp.thoughts (content, thought_type) VALUES ('kept, no embedding', 'note')`,
	} {
		_, err = tx.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	require.ErrorContains(t, ValidateEmbeddingStorage(ctx, tx, 768),
		"expected 384 dimensions, not 768", "replay must reproduce the outage")

	// Unqualified "thoughts" in 011 resolves to the temp table here.
	_, err = tx.Exec(ctx, string(migration))
	require.NoError(t, err)

	assert.NoError(t, ValidateEmbeddingStorage(ctx, tx, 768), "768 must be storable after 011")
	assert.Error(t, ValidateEmbeddingStorage(ctx, tx, 384), "column must now reject other dims")
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM pg_temp.thoughts`).Scan(&n))
	assert.Equal(t, 1, n, "011 must keep existing rows")
}
