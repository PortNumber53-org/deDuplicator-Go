package db

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestUpdateHostPathsMergesIntoExistingSettings(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT settings FROM hosts WHERE name = \$1 FOR UPDATE`).
		WithArgs("Brain").
		WillReturnRows(sqlmock.NewRows([]string{"settings"}).
			AddRow([]byte(`{"paths":{"photos":"/data/photos"}}`)))
	mock.ExpectExec(`UPDATE hosts SET settings = \$2 WHERE name = \$1`).
		WithArgs("Brain", `{"paths":{"photos":"/data/photos","videos":"/data/videos"}}`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	err = UpdateHostPaths(database, "Brain", func(paths map[string]string) error {
		if paths == nil {
			t.Fatal("expected a non-nil paths map")
		}
		if paths["photos"] != "/data/photos" {
			t.Fatalf("existing path was not preserved: %v", paths)
		}
		paths["videos"] = "/data/videos"
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateHostPaths error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestUpdateHostPathsHandlesEmptySettings(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT settings FROM hosts WHERE name = \$1 FOR UPDATE`).
		WithArgs("Brain").
		WillReturnRows(sqlmock.NewRows([]string{"settings"}).AddRow(nil))
	mock.ExpectExec(`UPDATE hosts SET settings = \$2 WHERE name = \$1`).
		WithArgs("Brain", `{"paths":{"photos":"/data/photos"}}`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	err = UpdateHostPaths(database, "Brain", func(paths map[string]string) error {
		if paths == nil {
			t.Fatal("expected a non-nil paths map")
		}
		paths["photos"] = "/data/photos"
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateHostPaths error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestUpdateHostPathsReturnsErrHostNotFound(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT settings FROM hosts WHERE name = \$1 FOR UPDATE`).
		WithArgs("Ghost").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	called := false
	err = UpdateHostPaths(database, "Ghost", func(map[string]string) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrHostNotFound) {
		t.Fatalf("expected ErrHostNotFound, got: %v", err)
	}
	if called {
		t.Fatal("mutate callback must not run when the host is missing")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestUpdateHostPathsRollsBackWhenMutateFails(t *testing.T) {
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT settings FROM hosts WHERE name = \$1 FOR UPDATE`).
		WithArgs("Brain").
		WillReturnRows(sqlmock.NewRows([]string{"settings"}).
			AddRow([]byte(`{"paths":{"photos":"/data/photos"}}`)))
	mock.ExpectRollback()

	sentinel := errors.New("cannot delete the last path")
	err = UpdateHostPaths(database, "Brain", func(map[string]string) error {
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected the mutate error, got: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
