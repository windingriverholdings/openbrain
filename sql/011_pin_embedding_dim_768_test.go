package sql_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// migration011Code returns 011's SQL with comments and blank lines removed.
func migration011Code(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("011_pin_embedding_dim_768.sql")
	require.NoError(t, err)
	var stmts []string
	for _, line := range strings.Split(string(data), "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "--") {
			stmts = append(stmts, strings.ToUpper(l))
		}
	}
	return strings.Join(stmts, " ")
}

func TestMigration011_PinsEmbeddingTo768(t *testing.T) {
	assert.Contains(t, migration011Code(t),
		"ALTER TABLE THOUGHTS ALTER COLUMN EMBEDDING TYPE VECTOR(768)")
}

func TestMigration011_DropsNoData(t *testing.T) {
	code := migration011Code(t)
	for _, bad := range []string{"UPDATE ", "DELETE ", "TRUNCATE", "DROP TABLE", "DROP INDEX", "USING NULL"} {
		assert.NotContains(t, code, bad, "011 must only retype the column")
	}
}
