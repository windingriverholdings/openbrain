package db

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReembedDB_AllModeSelectsEmbeddedRows checks the two fetch modes behind
// `openbrain reembed` and `openbrain reembed --all` against real SQL: the
// default selects only thoughts with no embedding, --all selects every one.
func TestReembedDB_AllModeSelectsEmbeddedRows(t *testing.T) {
	pool := integrationPool(t)
	ctx := context.Background()
	source := "reembed-all-mode-test"
	cleanupSource(t, pool, source)
	t.Cleanup(func() { cleanupSource(t, pool, source) })

	embedded, err := InsertThought(ctx, pool, "already embedded", onesVec(768), "note", nil, source, nil, nil)
	require.NoError(t, err)
	var empty string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO thoughts (content, thought_type, source)
		VALUES ('no embedding', 'note', $1) RETURNING id::text`, source).Scan(&empty))

	fetchIDs := func(r ReembedDB) map[string]bool {
		ids := map[string]bool{}
		for offset := 0; ; offset += reembedBatchSize {
			batch, err := r.FetchThoughtsToEmbed(ctx, reembedBatchSize, offset)
			require.NoError(t, err)
			if len(batch) == 0 {
				return ids
			}
			for _, row := range batch {
				ids[row.ID] = true
			}
		}
	}

	nullOnly := fetchIDs(NewReembedDB(pool))
	assert.True(t, nullOnly[empty], "default mode must select the thought with no embedding")
	assert.False(t, nullOnly[embedded], "default mode must skip embedded thoughts")

	all := fetchIDs(NewReembedAllDB(pool))
	assert.True(t, all[empty], "--all must select the thought with no embedding")
	assert.True(t, all[embedded], "--all must select embedded thoughts too")
}
