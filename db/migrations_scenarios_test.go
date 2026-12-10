package db

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"deduplicator/migrations"

	"github.com/DATA-DOG/go-sqlmock"
)

// captureStdout runs fn and returns everything it printed to stdout.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	origStdout := os.Stdout
	os.Stdout = w

	runErr := fn()

	_ = w.Close()
	os.Stdout = origStdout

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()

	return buf.String(), runErr
}

// chdirTemp switches to a temporary directory so the tests prove that
// migrations no longer depend on the working directory.
func chdirTemp(t *testing.T) {
	t.Helper()

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
}

func TestEmbeddedMigrationsContainUpFiles(t *testing.T) {
	names, err := migrationNames(".up.sql")
	if err != nil {
		t.Fatalf("migrationNames: %v", err)
	}
	if len(names) != 7 {
		t.Fatalf("expected 7 embedded up migrations, got %d: %v", len(names), names)
	}

	expected := []string{
		"000001_init.up.sql",
		"000002_files.up.sql",
		"000003_add_settings_json_to_hosts.up.sql",
		"000004_add_root_folder_to_files.up.sql",
		"000005_add_path_groups.up.sql",
		"000006_add_updated_at_to_files.up.sql",
		"000007_add_hash_query_indexes.up.sql",
	}
	for i, name := range expected {
		if names[i] != name {
			t.Fatalf("migration %d: expected %s, got %s", i, name, names[i])
		}
		content, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatalf("embedded file %s is missing: %v", name, err)
		}
		if len(bytes.TrimSpace(content)) == 0 {
			t.Fatalf("embedded file %s is empty", name)
		}
	}

	// Every up migration that has a down migration must be readable from the
	// embedded files too. 000003 has no down migration by design.
	downNames, err := migrationNames(downMigrationSuffix)
	if err != nil {
		t.Fatalf("migrationNames down: %v", err)
	}
	downSet := make(map[string]bool, len(downNames))
	for _, name := range downNames {
		downSet[name] = true
	}
	for _, name := range expected {
		down := strings.Replace(name, upMigrationSuffix, downMigrationSuffix, 1)
		if down == "000003_add_settings_json_to_hosts.down.sql" {
			continue
		}
		if !downSet[down] {
			t.Fatalf("missing embedded down migration %s", down)
		}
	}
}

func TestMigrateDatabaseAppliesPendingFilesFromAnyDirectory(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	chdirTemp(t)

	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS migrations`).WillReturnResult(sqlmock.NewResult(0, 1))

	upNames, err := migrationNames(upMigrationSuffix)
	if err != nil {
		t.Fatalf("migrationNames up: %v", err)
	}
	if len(upNames) == 0 {
		t.Fatal("no embedded up migrations")
	}
	for range upNames {
		mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectBegin()
		mock.ExpectExec(`(?s).*`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO migrations`).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
	}

	if err := MigrateDatabase(db); err != nil {
		t.Fatalf("MigrateDatabase error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestMigrateDatabaseSkipsAppliedFiles(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	chdirTemp(t)

	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS migrations`).WillReturnResult(sqlmock.NewResult(0, 1))
	for i := 0; i < 7; i++ {
		mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	}

	if err := MigrateDatabase(db); err != nil {
		t.Fatalf("MigrateDatabase error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestRollbackLastMigrationRunsDownFile(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	chdirTemp(t)

	mock.ExpectQuery(`SELECT filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename"}).AddRow("000004_add_root_folder_to_files.up.sql"))
	mock.ExpectBegin()
	mock.ExpectExec(`(?s).*`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`DELETE FROM migrations`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	if err := RollbackLastMigration(db); err != nil {
		t.Fatalf("RollbackLastMigration error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestRollbackLastMigrationFailsWithoutDownFile(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	chdirTemp(t)

	mock.ExpectQuery(`SELECT filename`).
		WillReturnRows(sqlmock.NewRows([]string{"filename"}).AddRow("000003_add_settings_json_to_hosts.up.sql"))

	err = RollbackLastMigration(db)
	if err == nil {
		t.Fatal("expected an error when the down migration is missing")
	}
	if !strings.Contains(err.Error(), "no down migration") {
		t.Fatalf("expected a clear 'no down migration' error, got: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestStatusMigrationsFlagsMissingFiles(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	chdirTemp(t)

	mock.ExpectQuery(`SELECT filename FROM migrations`).
		WillReturnRows(sqlmock.NewRows([]string{"filename"}).
			AddRow("000001_init.up.sql").
			AddRow("000999_missing.up.sql"))

	out, err := captureStdout(t, func() error { return StatusMigrations(db) })
	if err != nil {
		t.Fatalf("StatusMigrations error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
	if !strings.Contains(out, "[applied] 000001_init.up.sql") {
		t.Fatalf("expected applied migration in output, got: %s", out)
	}
	if !strings.Contains(out, "[pending] 000006_add_updated_at_to_files.up.sql") {
		t.Fatalf("expected pending migration in output, got: %s", out)
	}
	if !strings.Contains(out, "missing in code") {
		t.Fatalf("expected missing migration to be flagged, output: %s", out)
	}
}

func TestStatusMigrationsListsPendingWhenEmpty(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	chdirTemp(t)

	mock.ExpectQuery(`SELECT filename FROM migrations`).
		WillReturnRows(sqlmock.NewRows([]string{"filename"}))

	out, err := captureStdout(t, func() error { return StatusMigrations(db) })
	if err != nil {
		t.Fatalf("StatusMigrations error: %v", err)
	}

	if strings.Contains(out, "[applied]") {
		t.Fatalf("expected no applied migrations, got: %s", out)
	}
	if got := strings.Count(out, "[pending]"); got != 7 {
		t.Fatalf("expected 6 pending migrations, got %d: %s", got, out)
	}
}
