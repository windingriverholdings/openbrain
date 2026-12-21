package db

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The replay tests (stale HNSW index) need pgvector 0.8.7 or later: older
// releases do not enforce an index's recorded dimension on insert, so the
// outage does not reproduce there. CI pins pgvector 0.8.7 (test.yml).
//
// Except for TestValidateEmbeddingStorage_LeavesNoRow's probe, every test here
// works inside a transaction that is rolled back, so no index, row or schema
// change survives.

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

// TestValidateEmbeddingStorage_LeavesNoRow proves a successful probe never
// commits its row. The probe must succeed first, or the check is vacuous.
func TestValidateEmbeddingStorage_LeavesNoRow(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()
	countProbes := func() int {
		var n int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM thoughts WHERE source = $1`, StorageProbeSource).Scan(&n))
		return n
	}
	before := countProbes()
	require.NoError(t, ValidateEmbeddingStorage(ctx, pool, 768), "probe must insert successfully")
	assert.Equal(t, before, countProbes(), "probe row must be rolled back")
	assert.Zero(t, before, "no probe row may ever be committed")
}

// replayOutage builds, inside tx, a TEMP thoughts table in the outage state:
// an HNSW index built while the column was vector(384), then the column made
// untyped as migration 008 did. Unqualified "thoughts" (as in sql/011)
// resolves to this table for the rest of tx.
func replayOutage(t *testing.T, ctx context.Context, tx pgx.Tx) {
	t.Helper()
	for _, stmt := range []string{
		`CREATE TEMP TABLE thoughts (LIKE public.thoughts
			INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS)`,
		`ALTER TABLE pg_temp.thoughts ALTER COLUMN embedding TYPE vector(384)`,
		`CREATE INDEX ON pg_temp.thoughts USING hnsw (embedding vector_cosine_ops)`,
		`ALTER TABLE pg_temp.thoughts ALTER COLUMN embedding TYPE vector`,
	} {
		_, err := tx.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
}

func readMigration011(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../sql/011_pin_embedding_dim_768.sql")
	require.NoError(t, err)
	return string(b)
}

// TestMigration011_FixesStaleIndex runs sql/011 against a replay of the
// outage and proves 768-dim inserts are rejected before and accepted after,
// with the HNSW index rebuilt and the existing row kept.
func TestMigration011_FixesStaleIndex(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()
	migration := readMigration011(t)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	replayOutage(t, ctx, tx)
	_, err = tx.Exec(ctx, `INSERT INTO pg_temp.thoughts (content, thought_type) VALUES ('no embedding', 'note')`)
	require.NoError(t, err)

	require.ErrorContains(t, ValidateEmbeddingStorage(ctx, tx, 768),
		"expected 384 dimensions, not 768", "replay must reproduce the outage")

	_, err = tx.Exec(ctx, migration)
	require.NoError(t, err)

	assert.NoError(t, ValidateEmbeddingStorage(ctx, tx, 768), "768 must be storable after 011")
	assert.Error(t, ValidateEmbeddingStorage(ctx, tx, 384), "column must now reject other dims")

	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM pg_temp.thoughts`).Scan(&n))
	assert.Equal(t, 1, n, "011 must keep existing rows")
	var hnsw int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM pg_indexes
		WHERE tablename = 'thoughts' AND schemaname LIKE 'pg_temp%' AND indexdef LIKE '%USING hnsw%'`).Scan(&hnsw))
	assert.Equal(t, 1, hnsw, "011 must keep (rebuild) the HNSW index")
}

// TestMigration011_Keeps768Embeddings proves rows that already hold 768-dim
// vectors (production had 216) survive 011 unchanged, next to NULL ones.
func TestMigration011_Keeps768Embeddings(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()
	migration := readMigration011(t)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	for _, stmt := range []string{
		`CREATE TEMP TABLE thoughts (LIKE public.thoughts
			INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS)`,
		`ALTER TABLE pg_temp.thoughts ALTER COLUMN embedding TYPE vector`,
		`INSERT INTO pg_temp.thoughts (content, thought_type) VALUES ('no embedding', 'note')`,
		`INSERT INTO pg_temp.thoughts (content, thought_type, embedding)
			VALUES ('has 768', 'note', '` + VecLiteral(onesVec(768)) + `'::vector)`,
	} {
		_, err = tx.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	_, err = tx.Exec(ctx, migration)
	require.NoError(t, err)

	var total, nulls, dims768 int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*),
		count(*) FILTER (WHERE embedding IS NULL),
		count(*) FILTER (WHERE vector_dims(embedding) = 768)
		FROM pg_temp.thoughts`).Scan(&total, &nulls, &dims768))
	assert.Equal(t, 2, total, "011 must keep every row")
	assert.Equal(t, 1, nulls, "NULL embedding must stay NULL")
	assert.Equal(t, 1, dims768, "768-dim embedding must survive")
}

// TestMigration011_FailsOnOtherDims proves 011 aborts, changing nothing, if
// any stored embedding is not 768-dim, instead of corrupting or dropping it.
func TestMigration011_FailsOnOtherDims(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()
	migration := readMigration011(t)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	replayOutage(t, ctx, tx)
	_, err = tx.Exec(ctx, `INSERT INTO pg_temp.thoughts (content, thought_type, embedding)
		VALUES ('old 384', 'note', '`+VecLiteral(onesVec(384))+`'::vector)`)
	require.NoError(t, err)

	sp, err := tx.Begin(ctx)
	require.NoError(t, err)
	_, err = sp.Exec(ctx, migration)
	require.ErrorContains(t, err, "expected 768 dimensions, not 384")
	require.NoError(t, sp.Rollback(ctx))

	var dims int
	require.NoError(t, tx.QueryRow(ctx,
		`SELECT vector_dims(embedding) FROM pg_temp.thoughts`).Scan(&dims))
	assert.Equal(t, 384, dims, "failed migration must leave the row untouched")
}

func onesVec(n int) []float32 {
	v := make([]float32, n)
	for i := range v {
		v[i] = 1
	}
	return v
}
