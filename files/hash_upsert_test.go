package files

import (
	"strings"
	"testing"
)

// A stored hash is only trusted while the file size is unchanged. Both ingest
// paths must clear it when the size changes, or dedupe-group could delete a
// file that merely shares an old hash.
func TestIngestStatementsClearHashWhenSizeChanges(t *testing.T) {
	const invalidation = "hash = CASE WHEN files.size IS DISTINCT FROM EXCLUDED.size THEN NULL ELSE files.hash END"

	for name, statement := range map[string]string{
		"files find": findUpsertFileSQL,
		"update":     stdinUpsertFileSQL,
	} {
		if !strings.Contains(statement, invalidation) {
			t.Fatalf("%s does not clear the hash when the size changes:\n%s", name, statement)
		}
		if !strings.Contains(statement, "last_hashed_at = CASE WHEN files.size IS DISTINCT FROM EXCLUDED.size THEN NULL") {
			t.Fatalf("%s does not clear last_hashed_at when the size changes:\n%s", name, statement)
		}
	}
}
