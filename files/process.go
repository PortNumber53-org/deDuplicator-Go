package files

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
)

// stdinUpsertFileSQL records a file and clears a stored hash when the file
// size changed, so a stale hash can never be used for duplicate decisions.
const stdinUpsertFileSQL = `
		INSERT INTO files (path, hostname, size)
		VALUES ($1, $2, $3)
		ON CONFLICT (path, hostname)
		DO UPDATE SET
			size = EXCLUDED.size,
			hash = CASE WHEN files.size IS DISTINCT FROM EXCLUDED.size THEN NULL ELSE files.hash END,
			last_hashed_at = CASE WHEN files.size IS DISTINCT FROM EXCLUDED.size THEN NULL ELSE files.last_hashed_at END
	`

// ProcessStdin processes a list of files from standard input and adds them to the database
func ProcessStdin(ctx context.Context, db *sql.DB) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Get hostname for current machine
	hostname, err := os.Hostname()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("error getting hostname: %v", err)
	}

	// Convert hostname to lowercase for consistency
	hostname = strings.ToLower(hostname)
	log.Printf("Looking up host for hostname: %s", hostname)

	// Find host in database by hostname (case-insensitive)
	var hostName string
	err = db.QueryRowContext(ctx, `
		SELECT hostname
		FROM hosts
		WHERE LOWER(hostname) = LOWER($1)
	`, hostname).Scan(&hostName)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == sql.ErrNoRows {
			return fmt.Errorf("no host found for hostname %s, please add it using 'dedupe manage add'", hostname)
		}
		return fmt.Errorf("error finding host: %v", err)
	}
	log.Printf("Found host: %s", hostName)

	// Begin transaction
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("error starting transaction: %v", err)
	}
	defer tx.Rollback()

	// Prepare statement for batch inserts
	stmt, err := tx.PrepareContext(ctx, stdinUpsertFileSQL)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("error preparing statement: %v", err)
	}
	defer stmt.Close()

	// Read file paths from stdin
	input := os.Stdin
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			input.Close()
		case <-stopWatch:
		}
	}()
	defer func() { close(stopWatch); <-watchDone }()
	scanner := bufio.NewScanner(input)
	var processed, skipped int

	for scanner.Scan() {
		// Check for context cancellation
		select {
		case <-ctx.Done():
			return fmt.Errorf("operation cancelled after processing %d files", processed)
		default:
		}

		path := scanner.Text()
		if path == "" {
			continue
		}

		// Get file info
		fileInfo, err := os.Lstat(path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("Warning: Error accessing path %s: %v", path, err)
			skipped++
			continue
		}

		// Skip directories
		if fileInfo.IsDir() {
			log.Printf("Skipping directory: %s", path)
			skipped++
			continue
		}

		// Skip symlinks, device files, etc.
		if !fileInfo.Mode().IsRegular() {
			log.Printf("Skipping non-regular file: %s", path)
			skipped++
			continue
		}

		// Insert file into database
		_, err = stmt.ExecContext(ctx, path, hostName, fileInfo.Size())
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("Warning: Error inserting file %s: %v", path, err)
			skipped++
			continue
		}

		processed++
		if processed%100 == 0 {
			log.Printf("Processed %d files so far...", processed)
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading from stdin: %v", err)
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("error committing transaction: %v", err)
	}

	log.Printf("Successfully processed %d files, skipped %d files", processed, skipped)
	return nil
}
