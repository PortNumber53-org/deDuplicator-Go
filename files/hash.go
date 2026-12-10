package files

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"deduplicator/db"
	"deduplicator/logging"

	"github.com/lib/pq"
	"github.com/schollz/progressbar/v3"
)

func buildHashWhereClause(opts HashOptions) string {
	// Base: filter to the target hostname (case-insensitive).
	whereClause := `
		WHERE LOWER(hostname) = LOWER($1)
	`

	// If --refresh is set, we intentionally don't add any hash-related predicate.
	if !opts.Refresh {
		if opts.RetryProblematic && opts.Renew {
			whereClause += ` AND (hash IS NULL OR hash IN ('TIMEOUT_ERROR', 'HASH_ERROR') OR last_hashed_at < NOW() - INTERVAL '1 week')`
		} else if opts.RetryProblematic {
			whereClause += ` AND (hash IS NULL OR hash IN ('TIMEOUT_ERROR', 'HASH_ERROR'))`
		} else if opts.Renew {
			whereClause += ` AND (hash IS NULL OR last_hashed_at < NOW() - INTERVAL '1 week')`
		} else {
			whereClause += ` AND hash IS NULL`
		}
	}

	if !opts.FullHash {
		whereClause += `
		AND size IS NOT NULL
		AND size IN (
			SELECT size
			FROM files
			WHERE LOWER(hostname) = LOWER($1)
			AND size IS NOT NULL
			GROUP BY size
			HAVING COUNT(*) > 1
		)`
	}

	return whereClause
}

type hashBatchQueryOptions struct {
	LargeFirst      bool
	PrioritizePaths bool
}

func buildHashPathPriorityExpression(parameterIndex int) string {
	return fmt.Sprintf("COALESCE(array_position($%d::text[], COALESCE(root_folder, '')), cardinality($%d::text[]) + 1)", parameterIndex, parameterIndex)
}

func buildHashBatchQuery(whereClause string, batchSize int, opts hashBatchQueryOptions) string {
	if opts.PrioritizePaths {
		priorityExpr := buildHashPathPriorityExpression(2)
		if opts.LargeFirst {
			return fmt.Sprintf(
				`SELECT id, path, root_folder, COALESCE(size, -1) AS effective_size, %s AS path_priority
				FROM files %s
				AND (
					$3::int IS NULL
					OR %s > $3::int
					OR (
						%s = $3::int
						AND (
							$4::bigint IS NULL
							OR COALESCE(size, -1) < $4::bigint
							OR (COALESCE(size, -1) = $4::bigint AND id > $5)
						)
					)
				)
				ORDER BY path_priority ASC, COALESCE(size, -1) DESC, id ASC
				LIMIT %d`,
				priorityExpr,
				whereClause,
				priorityExpr,
				priorityExpr,
				batchSize,
			)
		}

		return fmt.Sprintf(
			`SELECT id, path, root_folder, COALESCE(size, -1) AS effective_size, %s AS path_priority
			FROM files %s
			AND (
				$3::int IS NULL
				OR %s > $3::int
				OR (%s = $3::int AND id > $4)
			)
			ORDER BY path_priority ASC, id ASC
			LIMIT %d`,
			priorityExpr,
			whereClause,
			priorityExpr,
			priorityExpr,
			batchSize,
		)
	}

	if opts.LargeFirst {
		return fmt.Sprintf(
			`SELECT id, path, root_folder, COALESCE(size, -1) AS effective_size
			FROM files %s
			AND (
				$2::bigint IS NULL
				OR COALESCE(size, -1) < $2::bigint
				OR (COALESCE(size, -1) = $2::bigint AND id > $3)
			)
			ORDER BY COALESCE(size, -1) DESC, id ASC
			LIMIT %d`,
			whereClause,
			batchSize,
		)
	}

	return fmt.Sprintf(
		`SELECT id, path, root_folder, COALESCE(size, -1) AS effective_size
		FROM files %s AND id > $2
		ORDER BY id ASC
		LIMIT %d`,
		whereClause,
		batchSize,
	)
}

func nullableInt64Value(value sql.NullInt64) interface{} {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func resolveHashPriorityRootFolders(host *db.Host, paths []string) ([]string, error) {
	priorityPaths := make([]string, 0, len(paths))
	seenPaths := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, seen := seenPaths[path]; seen {
			continue
		}
		seenPaths[path] = struct{}{}
		priorityPaths = append(priorityPaths, path)
	}
	if len(priorityPaths) == 0 {
		return nil, nil
	}

	configuredPaths, err := host.GetPaths()
	if err != nil {
		return nil, fmt.Errorf("error decoding host paths: %v", err)
	}

	rootFolders := make([]string, 0, len(priorityPaths))
	seenRoots := make(map[string]struct{}, len(priorityPaths))
	for _, path := range priorityPaths {
		rootFolder, ok := configuredPaths[path]
		if !ok {
			if !filepath.IsAbs(path) {
				return nil, fmt.Errorf("friendly path '%s' not found for server '%s'", path, host.Name)
			}
			rootFolder = path
		}
		if _, seen := seenRoots[rootFolder]; seen {
			continue
		}
		seenRoots[rootFolder] = struct{}{}
		rootFolders = append(rootFolders, rootFolder)
	}

	return rootFolders, nil
}

// HashFiles calculates hashes for files in the database
func HashFiles(ctx context.Context, sqldb *sql.DB, opts HashOptions) (resultErr error) {
	// Normalize driver cancellation errors and close any active batch on every exit.
	var activeRows *sql.Rows
	defer func() {
		if activeRows != nil {
			activeRows.Close()
		}
		if err := ctx.Err(); err != nil {
			resultErr = fmt.Errorf("hashing cancelled: %w", err)
		}
	}()
	// Get host information by hostname (case-insensitive)
	host, err := db.GetHostByHostnameContext(ctx, sqldb, opts.Server)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Try by name if not found by hostname
		host, err = db.GetHostContext(ctx, sqldb, opts.Server)
		if err != nil {
			return fmt.Errorf("server not found: %s", opts.Server)
		}
	}
	hostname := host.Hostname
	priorityRootFolders, err := resolveHashPriorityRootFolders(host, opts.Paths)
	if err != nil {
		return err
	}

	// Build base WHERE clause (no SELECT list) based on options.
	// We batch using `id > lastID` so we don't re-process rows even if the filter
	// would still match after updating their hash (notably for --retry-problematic).
	whereClause := buildHashWhereClause(opts)
	// First, count total files to process
	var totalFiles int64
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM files %s", whereClause)
	err = sqldb.QueryRowContext(ctx, countQuery, hostname).Scan(&totalFiles)
	if err != nil {
		return fmt.Errorf("error counting files: %v", err)
	}

	if totalFiles == 0 {
		// fmt.Println("No files need hashing")
		return nil
	}

	// --count caps the number of files processed in this run.
	limit := hashProcessingLimit(totalFiles, opts.Count)

	// Create progress bar
	bar := newProgressBar(limit, "Processing files...",
		progressbar.OptionShowCount(),
		progressbar.OptionSetWidth(15))

	// Prepare update statement
	// last_hashed_at records when the read starts, not when it ends, so
	// dedupe-group can trust a file only if it was last written before hashing.
	stmt, err := sqldb.PrepareContext(ctx, `
		UPDATE files
		SET hash = $1, last_hashed_at = $2
		WHERE id = $3
	`)
	if err != nil {
		return fmt.Errorf("error preparing statement: %v", err)
	}
	defer stmt.Close()

	// Prepare statement to mark files that timed out
	skipStmt, err := sqldb.PrepareContext(ctx, `
		UPDATE files
		SET hash = 'TIMEOUT_ERROR', last_hashed_at = NOW()
		WHERE id = $1
	`)
	if err != nil {
		return fmt.Errorf("error preparing skip statement: %v", err)
	}
	defer skipStmt.Close()

	// Prepare statement to mark files that errored (non-timeout)
	hashErrStmt, err := sqldb.PrepareContext(ctx, `
		UPDATE files
		SET hash = 'HASH_ERROR', last_hashed_at = NOW()
		WHERE id = $1
	`)
	if err != nil {
		return fmt.Errorf("error preparing hash error statement: %v", err)
	}
	defer hashErrStmt.Close()

	// Instead of querying all files at once, we'll fetch them in batches
	// to avoid keeping all file records in memory
	batchSize := 100

	// Use a keyset bookmark for batching instead of OFFSET.
	lastID := 0
	var lastEffectiveSize sql.NullInt64
	var lastPathPriority sql.NullInt64

	// Track statistics
	var processed, skipped, failed int64

	prioritizePaths := len(priorityRootFolders) > 0
	batchQuery := buildHashBatchQuery(whereClause, batchSize, hashBatchQueryOptions{
		LargeFirst:      opts.LargeFirst,
		PrioritizePaths: prioritizePaths,
	})
	for {
		// Check for context cancellation
		select {
		case <-ctx.Done():
			return fmt.Errorf("operation cancelled after processing %d of %d files", processed+skipped, totalFiles)
		default:
		}

		var rows *sql.Rows
		if prioritizePaths && opts.LargeFirst {
			rows, err = sqldb.QueryContext(ctx, batchQuery, hostname, pq.Array(priorityRootFolders), nullableInt64Value(lastPathPriority), nullableInt64Value(lastEffectiveSize), lastID)
		} else if prioritizePaths {
			rows, err = sqldb.QueryContext(ctx, batchQuery, hostname, pq.Array(priorityRootFolders), nullableInt64Value(lastPathPriority), lastID)
		} else if opts.LargeFirst {
			rows, err = sqldb.QueryContext(ctx, batchQuery, hostname, nullableInt64Value(lastEffectiveSize), lastID)
		} else {
			rows, err = sqldb.QueryContext(ctx, batchQuery, hostname, lastID)
		}
		if err != nil {
			return fmt.Errorf("error querying files: %v", err)
		}

		activeRows = rows
		fileCount := 0
		for rows.Next() {
			if processed+skipped+failed >= limit {
				break
			}
			select {
			case <-ctx.Done():
				rows.Close()
				// fmt.Printf("\nOperation cancelled after processing %d files\n", processed)
				return fmt.Errorf("operation cancelled")
			default:
			}
			var id int
			var dbPath string
			var rootFolder sql.NullString
			var effectiveSize int64
			var pathPriority int64
			if prioritizePaths {
				err = rows.Scan(&id, &dbPath, &rootFolder, &effectiveSize, &pathPriority)
			} else {
				err = rows.Scan(&id, &dbPath, &rootFolder, &effectiveSize)
			}
			if err != nil {
				logging.InfoLogger.Printf("Warning: Error scanning row: %v", err)
				continue
			}

			// Update lastID to the current file's id
			lastID = id
			lastEffectiveSize = sql.NullInt64{Int64: effectiveSize, Valid: true}
			if prioritizePaths {
				lastPathPriority = sql.NullInt64{Int64: pathPriority, Valid: true}
			}
			fileCount++

			// Construct the full dbPath from root_folder + dbPath
			fullPath := filepath.Join(rootFolder.String, dbPath)

			// Display the file name before hashing
			logging.InfoLogger.Printf("Hashing file: %s", filepath.Base(dbPath))

			// Calculate hash - this will block until the hash is complete or times out
			hashStartedAt := time.Now()
			hash, err := calculateFileHashContext(ctx, fullPath)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if strings.Contains(err.Error(), "hashing timed out") || strings.Contains(err.Error(), "hashing operation cancelled") {
					logging.InfoLogger.Printf("Warning: Timeout while hashing file %s: %v", dbPath, err)
					// Mark file as problematic in the database
					_, dbErr := skipStmt.ExecContext(ctx, id)
					if dbErr != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						logging.InfoLogger.Printf("Warning: Error marking file as problematic: %v", dbErr)
					} else {
						skipped++
						logging.InfoLogger.Printf("Marked file as problematic: %s", dbPath)
					}
				} else {
					logging.InfoLogger.Printf("Warning: Error hashing file %s: %v", dbPath, err)
					_, dbErr := hashErrStmt.ExecContext(ctx, id)
					if dbErr != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						logging.InfoLogger.Printf("Warning: Error marking file as hash error: %v", dbErr)
					}
				}
				failed++
				bar.Add(1)
				continue
			}

			// Update database
			_, err = stmt.ExecContext(ctx, hash, hashStartedAt, id)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				logging.InfoLogger.Printf("Warning: Error updating hash for file %s: %v", dbPath, err)
				failed++
				bar.Add(1)
				continue
			}

			processed++
			bar.Add(1)

			// Check for context cancellation after each file
			select {
			case <-ctx.Done():
				rows.Close()
				return fmt.Errorf("operation cancelled after processing %d of %d files", processed+skipped, totalFiles)
			default:
			}
		}

		rows.Close()
		activeRows = nil

		if err := rows.Err(); err != nil {
			return fmt.Errorf("error iterating rows: %v", err)
		}

		if processed+skipped+failed >= limit {
			break
		}
		if fileCount < batchSize {
			break
		}
	}

	// fmt.Printf("\nSuccessfully processed %d files\n", processed)
	if skipped > 0 {
		// fmt.Printf("Skipped %d problematic files (marked with TIMEOUT_ERROR in database)\n", skipped)
	}
	return nil
}

// hashProcessingLimit returns how many files this run may process. A positive
// count caps the total; zero or a negative count keeps the total.
func hashProcessingLimit(totalFiles int64, count int) int64 {
	if count > 0 && int64(count) < totalFiles {
		return int64(count)
	}
	return totalFiles
}

// ListProblematicFiles lists files that have been marked with TIMEOUT_ERROR
func ListProblematicFiles(ctx context.Context, sqldb *sql.DB, hostname string) error {
	host, err := db.GetHost(sqldb, hostname)
	if err != nil {
		// Callers may pass the OS hostname instead of the friendly name.
		host, err = db.GetHostByHostname(sqldb, hostname)
		if err != nil {
			return fmt.Errorf("host not found: %s", hostname)
		}
	}

	// Query for problematic files. files.hostname stores the canonical
	// hosts.hostname value, not the friendly name.
	query := `
		SELECT id, path, size, last_hashed_at
		FROM files
		WHERE LOWER(hostname) = LOWER($1) AND hash = 'TIMEOUT_ERROR'
		ORDER BY last_hashed_at DESC
	`

	rows, err := sqldb.QueryContext(ctx, query, host.Hostname)
	if err != nil {
		return fmt.Errorf("error querying problematic files: %v", err)
	}
	defer rows.Close()

	var count int
	fmt.Printf("Files marked as problematic (TIMEOUT_ERROR) for host '%s':\n", host.Name)
	fmt.Printf("%-8s %-15s %-20s %s\n", "ID", "SIZE", "LAST ATTEMPT", "PATH")

	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var id int
		var dbPath string
		var size int64
		var lastHashedAt sql.NullTime

		err := rows.Scan(&id, &dbPath, &size, &lastHashedAt)
		if err != nil {
			return fmt.Errorf("error scanning row: %v", err)
		}

		lastAttempt := "never"
		if lastHashedAt.Valid {
			lastAttempt = lastHashedAt.Time.Format("2006-01-02 15:04:05")
		}
		fmt.Printf("%-8d %-15s %-20s %s\n", id, formatBytes(size), lastAttempt, dbPath)
		count++
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating rows: %v", err)
	}

	if count == 0 {
		fmt.Println("No problematic files found.")
	} else {
		fmt.Printf("\nFound %d problematic files.\n", count)
		fmt.Println("\nTo retry these files, use: deduplicator files hash --retry-problematic")
	}

	return nil
}
