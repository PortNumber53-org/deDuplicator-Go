package cmd

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestNeedsOperationLockCoversDestructiveCommands(t *testing.T) {
	for _, name := range []string{"prune", "import", "mirror", "mirror-group", "dedupe-group", "move-dupes"} {
		if !needsOperationLock(name, nil) {
			t.Errorf("needsOperationLock(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "find", "hash", "hash-upgrade"} {
		if needsOperationLock(name, nil) {
			t.Errorf("needsOperationLock(%q) = true, want false", name)
		}
	}
	// The legacy list-dupes move path changes files, the list-only path does not.
	if !needsOperationLock("list-dupes", []string{"--dest", "/backup/dupes", "--run"}) {
		t.Error("list-dupes --run must take the operation lock")
	}
	if needsOperationLock("list-dupes", []string{"--count", "10"}) {
		t.Error("list-dupes without --run must not take the operation lock")
	}
}

func TestAcquireOperationLockRefusesConcurrentRun(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	mock.ExpectQuery(`SELECT pg_try_advisory_lock\(\$1\)`).
		WithArgs(fileOperationLockKey).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(false))

	lock, err := acquireOperationLock(context.Background(), database)
	if err == nil {
		t.Fatal("expected the second concurrent run to be refused")
	}
	if lock != nil {
		t.Fatal("expected no lock handle when the key is busy")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestOperationLockReleasesItsKey(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	mock.ExpectQuery(`SELECT pg_try_advisory_lock\(\$1\)`).
		WithArgs(fileOperationLockKey).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	mock.ExpectExec(`SELECT pg_advisory_unlock\(\$1\)`).
		WithArgs(fileOperationLockKey).
		WillReturnResult(sqlmock.NewResult(0, 1))

	lock, err := acquireOperationLock(context.Background(), database)
	if err != nil {
		t.Fatalf("acquireOperationLock: %v", err)
	}
	lock.release()
	lock.release() // a second release must be harmless

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
