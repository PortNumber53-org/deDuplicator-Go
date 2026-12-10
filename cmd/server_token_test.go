package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestServerDeleteRequiresAPIToken(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	root := t.TempDir()
	relPath := "movies/movie.mkv"
	fullPath := filepath.Join(root, relPath)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte("movie"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	server := newDeduplicatorHTTPServerWithOptions(deduplicatorHTTPServerOptions{
		db:            database,
		hostname:      "brain.local",
		localHostname: "brain.local",
		deleteEnabled: true,
		apiToken:      "secret-token",
	})

	// Without a token the request is rejected before any database access.
	request := httptest.NewRequest(http.MethodPost, "/api/files/5/delete", nil)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(fullPath); err != nil {
		t.Fatalf("file must remain after an unauthorized request: %v", err)
	}

	mock.ExpectQuery(`(?s)SELECT id, path, COALESCE\(root_folder, ''\), hostname, size, COALESCE\(hash, ''\), last_hashed_at\s+FROM files\s+WHERE id = \$1 AND LOWER\(hostname\) = LOWER\(\$2\)`).
		WithArgs(5, "brain.local").
		WillReturnRows(sqlmock.NewRows([]string{"id", "path", "root_folder", "hostname", "size", "hash", "last_hashed_at"}).
			AddRow(5, relPath, root, "brain.local", int64(5), "hash", nil))
	mock.ExpectExec(`DELETE FROM files WHERE id = \$1 AND LOWER\(hostname\) = LOWER\(\$2\)`).
		WithArgs(5, "brain.local").
		WillReturnResult(sqlmock.NewResult(0, 1))

	request = httptest.NewRequest(http.MethodPost, "/api/files/5/delete", nil)
	request.Header.Set("X-Api-Token", "secret-token")
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
		t.Fatalf("expected the file to be removed, stat err: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestServerHealthReportsTokenRequirement(t *testing.T) {
	database, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	server := newDeduplicatorHTTPServerWithOptions(deduplicatorHTTPServerOptions{
		db:            database,
		hostname:      "brain.local",
		localHostname: "brain.local",
		deleteEnabled: true,
		apiToken:      "secret-token",
	})

	request := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}

	var health healthResponse
	if err := json.Unmarshal(response.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if !health.DeleteAuthRequired {
		t.Fatalf("deleteAuthRequired = false, want true: %#v", health)
	}
}
