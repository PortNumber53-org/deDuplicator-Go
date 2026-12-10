package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// The delete handler removes the index row first. If the file cannot be
// removed, the row must come back so the index does not lose a live file.
func TestServerDeleteRestoresRowWhenFileRemovalFails(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	root := t.TempDir()
	movieDir := filepath.Join(root, "movies")
	if err := os.MkdirAll(movieDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	relPath := "movies/movie.mkv"
	if err := os.WriteFile(filepath.Join(root, relPath), []byte("movie"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// A read-only directory makes os.Remove fail. Skip when permissions are not
	// enforced (for example when the test runs as root).
	probe := filepath.Join(movieDir, "probe")
	if err := os.WriteFile(probe, nil, 0644); err != nil {
		t.Fatalf("write probe: %v", err)
	}
	if err := os.Chmod(movieDir, 0555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	defer os.Chmod(movieDir, 0755) //nolint:errcheck
	if err := os.Remove(probe); err == nil {
		t.Skip("directory permissions are not enforced for this user")
	}

	server := newDeduplicatorHTTPServerWithOptions(deduplicatorHTTPServerOptions{
		db:            database,
		hostname:      "brain.local",
		localHostname: "brain.local",
		deleteEnabled: true,
		apiToken:      "secret-token",
	})

	mock.ExpectQuery(`(?s)SELECT id, path, COALESCE\(root_folder, ''\), hostname, size, COALESCE\(hash, ''\), last_hashed_at\s+FROM files\s+WHERE id = \$1 AND LOWER\(hostname\) = LOWER\(\$2\)`).
		WithArgs(5, "brain.local").
		WillReturnRows(sqlmock.NewRows([]string{"id", "path", "root_folder", "hostname", "size", "hash", "last_hashed_at"}).
			AddRow(5, relPath, root, "brain.local", int64(5), "hash", nil))
	mock.ExpectExec(`DELETE FROM files WHERE id = \$1 AND LOWER\(hostname\) = LOWER\(\$2\)`).
		WithArgs(5, "brain.local").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)INSERT INTO files \(id, path, hostname, size, hash, root_folder, last_hashed_at\)`).
		WithArgs(5, relPath, "brain.local", int64(5), "hash", root, nil).
		WillReturnResult(sqlmock.NewResult(0, 1))

	request := httptest.NewRequest(http.MethodPost, "/api/files/5/delete", nil)
	request.Header.Set("X-Api-Token", "secret-token")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code < http.StatusBadRequest {
		t.Fatalf("status = %d, want an error status, body = %s", response.Code, response.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the row must be restored when the file cannot be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, relPath)); err != nil {
		t.Fatalf("file must remain after a failed removal: %v", err)
	}
}
