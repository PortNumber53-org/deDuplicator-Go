package db

import (
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"deduplicator/migrations"
)

const (
	upMigrationSuffix   = ".up.sql"
	downMigrationSuffix = ".down.sql"
)

// migrationNames returns the embedded migration file names that end with the
// given suffix, sorted in lexicographic order.
func migrationNames(suffix string) ([]string, error) {
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		return nil, fmt.Errorf("error listing embedded migrations: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

func readMigration(name string) (string, error) {
	content, err := migrations.FS.ReadFile(name)
	if err != nil {
		return "", fmt.Errorf("error reading embedded migration %s: %v", name, err)
	}
	return string(content), nil
}

// MigrateDatabase handles database migrations
func MigrateDatabase(db *sql.DB) error {
	log.Println("Running database migrations...")
	start := time.Now()

	// First, ensure migrations table exists
	if err := createMigrationsTable(db); err != nil {
		return fmt.Errorf("error creating migrations table: %v", err)
	}

	// Migration files are embedded in the binary, so the working directory
	// does not matter.
	files, err := migrationNames(upMigrationSuffix)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no embedded up migrations found")
	}

	// Apply each migration
	for _, filename := range files {
		applied, err := isMigrationApplied(db, filename)
		if err != nil {
			return fmt.Errorf("error checking migration status: %v", err)
		}

		if !applied {
			if err := applyMigration(db, filename); err != nil {
				return fmt.Errorf("error applying migration %s: %v", filename, err)
			}
		}
	}

	log.Printf("Database migrations completed successfully (took %dms)", time.Since(start).Milliseconds())
	return nil
}

func createMigrationsTable(db *sql.DB) error {
	query := `
		CREATE TABLE IF NOT EXISTS migrations (
			id SERIAL PRIMARY KEY,
			filename VARCHAR(255) NOT NULL,
			applied_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
		);
	`
	_, err := db.Exec(query)
	return err
}

func isMigrationApplied(db *sql.DB, filename string) (bool, error) {
	var exists bool
	query := `SELECT EXISTS(SELECT 1 FROM migrations WHERE filename = $1)`
	err := db.QueryRow(query, filename).Scan(&exists)
	return exists, err
}

func applyMigration(db *sql.DB, filename string) error {
	content, err := readMigration(filename)
	if err != nil {
		return err
	}

	// Begin transaction
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Apply the migration
	if _, err := tx.Exec(content); err != nil {
		return err
	}

	// Record the migration
	if _, err := tx.Exec(`INSERT INTO migrations (filename) VALUES ($1)`, filename); err != nil {
		return err
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return err
	}

	log.Printf("Applied migration: %s", filename)
	return nil
}

// RollbackLastMigration rolls back the last migration
func RollbackLastMigration(db *sql.DB) error {
	log.Println("Rolling back last migration...")
	start := time.Now()

	// Get the last applied migration. id breaks ties when two migrations were
	// recorded with the same timestamp.
	var filename string
	err := db.QueryRow(`
		SELECT filename 
		FROM migrations 
		ORDER BY applied_at DESC, id DESC 
		LIMIT 1
	`).Scan(&filename)

	if err != nil {
		if err == sql.ErrNoRows {
			log.Println("No migrations to roll back")
			return nil
		}
		return fmt.Errorf("error getting last migration: %v", err)
	}

	// Get the corresponding down migration file from the embedded files.
	downFile := strings.Replace(filename, upMigrationSuffix, downMigrationSuffix, 1)
	content, err := readMigration(downFile)
	if err != nil {
		return fmt.Errorf("no down migration for %s: %v", filename, err)
	}

	// Begin transaction
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Apply the down migration
	if _, err := tx.Exec(content); err != nil {
		return err
	}

	// Remove the migration record
	if _, err := tx.Exec(`DELETE FROM migrations WHERE filename = $1`, filename); err != nil {
		return err
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return err
	}

	log.Printf("Migration rollback completed successfully (took %dms)", time.Since(start).Milliseconds())
	return nil
}

// StatusMigrations prints the status of all migrations (applied, pending, or missing)
func StatusMigrations(db *sql.DB) error {
	// List all embedded .up.sql migration files
	files, err := migrationNames(upMigrationSuffix)
	if err != nil {
		return err
	}

	// Query all applied migrations from DB
	rows, err := db.Query(`SELECT filename FROM migrations`)
	if err != nil {
		return fmt.Errorf("error querying migrations table: %v", err)
	}
	defer rows.Close()

	applied := make(map[string]bool)
	for rows.Next() {
		var fname string
		if err := rows.Scan(&fname); err != nil {
			return fmt.Errorf("error scanning migration row: %v", err)
		}
		applied[fname] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating migration rows: %v", err)
	}

	fmt.Println("Migration Status:")
	fmt.Println("------------------")
	// Track which applied migrations are missing from code
	known := make(map[string]bool, len(files))
	for _, file := range files {
		known[file] = true
	}
	appliedButMissing := make([]string, 0)
	for fname := range applied {
		if !known[fname] {
			appliedButMissing = append(appliedButMissing, fname)
		}
	}
	sort.Strings(appliedButMissing)

	for _, file := range files {
		if applied[file] {
			fmt.Printf("[applied] %s\n", file)
		} else {
			fmt.Printf("[pending] %s\n", file)
		}
	}
	for _, missing := range appliedButMissing {
		fmt.Printf("[missing in code] %s\n", missing)
	}

	return nil
}

// ResetDatabase drops all tables and reapplies all migrations
func ResetDatabase(db *sql.DB) error {
	log.Println("Resetting database...")
	start := time.Now()

	// Begin transaction
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Drop all tables
	_, err = tx.Exec(`
		DO $$ DECLARE
			r RECORD;
		BEGIN
			FOR r IN (SELECT tablename FROM pg_tables WHERE schemaname = 'public') LOOP
				EXECUTE 'DROP TABLE IF EXISTS ' || quote_ident(r.tablename) || ' CASCADE';
			END LOOP;
		END $$;
	`)
	if err != nil {
		return fmt.Errorf("error dropping tables: %v", err)
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return err
	}

	// Run migrations
	if err := MigrateDatabase(db); err != nil {
		return fmt.Errorf("error running migrations: %v", err)
	}

	log.Printf("Database reset completed successfully (took %dms)", time.Since(start).Milliseconds())
	return nil
}
