package files

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// A stat error that does not prove the file is gone (here ENOTDIR, like an
// unreadable or unmounted parent) must keep the row.
func TestPruneKeepsRowsWhenThePathCannotBeChecked(t *testing.T) {
	t.Setenv("ENVIRONMENT", "")

	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("hostname: %v", err)
	}
	hostname = strings.ToLower(hostname)

	mock.ExpectQuery(`SELECT id, name, hostname, ip, root_path, settings, created_at FROM hosts WHERE LOWER\(hostname\) = LOWER\(\$1\)`).
		WithArgs(hostname).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "hostname", "ip", "root_path", "settings", "created_at"}).
			AddRow(1, "testhost", hostname, "", root, []byte(`{}`), time.Now()))

	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM files WHERE LOWER\(hostname\) = LOWER\(\$1\)`).
		WithArgs(hostname).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))

	// "blocker/child.txt" makes Lstat fail with ENOTDIR, which is not ENOENT.
	mock.ExpectQuery(`SELECT id, path, root_folder FROM files WHERE LOWER\(hostname\) = LOWER\(\$1\)`).
		WithArgs(hostname).
		WillReturnRows(sqlmock.NewRows([]string{"id", "path", "root_folder"}).
			AddRow(7, "blocker/child.txt", root))

	mock.ExpectBegin()
	mock.ExpectPrepare(`DELETE FROM files WHERE id = \$1`)

	if err := PruneNonExistentFiles(context.Background(), database, PruneOptions{}); err != nil {
		t.Fatalf("PruneNonExistentFiles: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a row that cannot be checked must not be deleted: %v", err)
	}
}
