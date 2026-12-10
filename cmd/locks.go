package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// fileOperationLockKey is the advisory lock key shared by every deduplicator
// instance that uses the same database. The value is the ASCII text "dedupe".
const fileOperationLockKey int64 = 0x646564757065

// fileOperationTimeout bounds how long an unlock may take during shutdown.
const fileOperationTimeout = 5 * time.Second

// needsOperationLock reports whether a files subcommand removes or creates
// files, and therefore must not overlap another such run.
func needsOperationLock(subcommand string, args []string) bool {
	switch subcommand {
	case "prune", "import", "mirror", "mirror-group", "dedupe-group", "move-dupes":
		return true
	case "list-dupes":
		// The legacy --run path moves files like move-dupes does.
		for _, arg := range args {
			if arg == "--run" || arg == "-run" || arg == "--run=true" {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// operationLock is a session advisory lock held on one database connection.
type operationLock struct {
	conn *sql.Conn
}

// acquireOperationLock takes the database-wide file operation lock. Unlike the
// per-host lock files, this lock also excludes runs on other hosts.
func acquireOperationLock(ctx context.Context, database *sql.DB) (*operationLock, error) {
	conn, err := database.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("error opening lock connection: %v", err)
	}

	var acquired bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, fileOperationLockKey).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("error acquiring operation lock: %v", err)
	}
	if !acquired {
		_ = conn.Close()
		return nil, fmt.Errorf("another deduplicator file operation is running; wait for it to finish and try again")
	}
	return &operationLock{conn: conn}, nil
}

// release unlocks and closes the dedicated connection.
func (l *operationLock) release() {
	if l == nil || l.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), fileOperationTimeout)
	defer cancel()
	_, _ = l.conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, fileOperationLockKey)
	_ = l.conn.Close()
	l.conn = nil
}
