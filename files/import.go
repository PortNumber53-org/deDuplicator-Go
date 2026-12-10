package files

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"deduplicator/db"
	"deduplicator/logging"
)

// shellEscape safely quotes a string for use in a shell command (basic, single-quote style)
func shellEscape(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// ImportFiles imports files from a source directory to a target host
func ImportFiles(ctx context.Context, database *sql.DB, opts ImportOptions) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Validate options
	if opts.SourcePath == "" {
		return fmt.Errorf("source path is required")
	}
	if opts.HostName == "" {
		return fmt.Errorf("host name is required")
	}

	// Check if source path exists
	sourceInfo, err := os.Stat(opts.SourcePath)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error accessing source path: %v", err)
	}
	if !sourceInfo.IsDir() {
		return fmt.Errorf("source path must be a directory")
	}

	// Get host information from database
	var displayName, ip, rootPath, dbHostName string
	err = database.QueryRowContext(ctx, `
		SELECT name, ip, root_path
		FROM hosts
		WHERE LOWER(name) = LOWER($1)
	`, opts.HostName).Scan(&displayName, &ip, &rootPath)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err == sql.ErrNoRows {
			return fmt.Errorf("host not found: %s", opts.HostName)
		}
		return fmt.Errorf("error querying host: %v", err)
	}

	// Try to get the actual hostname for the target from the hosts table
	err = database.QueryRowContext(ctx, `SELECT hostname FROM hosts WHERE LOWER(name) = LOWER($1)`, opts.HostName).Scan(&dbHostName)
	if err != nil || dbHostName == "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		// fallback to opts.HostName if not present
		dbHostName = opts.HostName
	}

	// Get the current machine's hostname
	localHost, _ := os.Hostname()
	localHost = strings.ToLower(localHost)
	targetHost := strings.ToLower(dbHostName)
	isLocal := (localHost == targetHost)

	// Get the host's path mappings
	var host db.Host
	err = database.QueryRowContext(ctx, `
		SELECT id, name, hostname, root_path, settings
		FROM hosts
		WHERE LOWER(name) = LOWER($1)
	`, opts.HostName).Scan(
		&host.ID, &host.Name, &host.Hostname, &host.RootPath, &host.Settings,
	)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error getting host details: %v", err)
	}

	// Get the actual path for the friendly name
	paths, err := host.GetPaths()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error getting path mappings: %v", err)
	}

	// Look up the actual path for the friendly name
	actualPath, exists := paths[opts.FriendlyPath]
	if !exists {
		// If no mapping exists, fall back to the old behavior for backward compatibility
		actualPath = filepath.Join(host.RootPath, opts.FriendlyPath)
		fmt.Printf("Warning: No path mapping found for friendly name '%s', using default path: %s\n",
			opts.FriendlyPath, actualPath)
	}

	// Use the actual path from the mapping
	destRoot := actualPath
	if !strings.HasSuffix(destRoot, "/") {
		destRoot += "/"
	}

	fmt.Printf("Importing files from %s to %s (%s:%s)\n", opts.SourcePath, targetHost, targetHost, destRoot)
	if opts.DryRun {
		fmt.Println("DRY RUN: No files will be transferred or removed")
	}

	// Walk through the source directory
	var (
		transferCount       int
		transferTotalSize   int64 // Total size of transferred files
		skipCount           int
		skipTotalSize       int64 // Total size of skipped files
		errorCount          int
		fileCount           int
		removedCount        int   // Track number of files removed from source
		moveCount           int   // Track number of files moved to duplicate dir
		moveTotalSize       int64 // Total size of files moved to duplicate dir
		skipTooNewCount     int   // Track number of files skipped because they are too new
		skipTooNewTotalSize int64 // Total size of files skipped because they are too new
	)

	// Helper function to format file sizes
	formatSize := func(size int64) string {
		const unit = 1024
		if size < unit {
			return fmt.Sprintf("%d B", size)
		}
		div, exp := int64(unit), 0
		for n := size / unit; n >= unit; n /= unit {
			div *= unit
			exp++
		}
		return fmt.Sprintf("%.1f %cB", float64(size)/float64(div), "KMGTPE"[exp])
	}

	err = filepath.Walk(opts.SourcePath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			fmt.Printf("Error accessing path %s: %v\n", path, err)
			errorCount++
			return nil
		}

		// Skip directories
		if info.IsDir() {
			return nil
		}

		// Check file age if specified
		if opts.Age > 0 {
			ageDuration := time.Duration(opts.Age) * time.Minute
			if time.Since(info.ModTime()) < ageDuration {
				fmt.Printf("SKIP (too new): %s (age %s)\n", path, time.Since(info.ModTime()).Round(time.Second))
				skipTooNewCount++
				skipTooNewTotalSize += info.Size()
				return nil
			}
		}

		// Check if we've reached the count limit
		if opts.Count > 0 && fileCount >= opts.Count {
			return filepath.SkipAll
		}

		// Check if context is cancelled
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		fileCount++

		// Get relative path from source directory
		relPath, err := filepath.Rel(opts.SourcePath, path)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			fmt.Printf("Error getting relative path for %s: %v\n", path, err)
			errorCount++
			return nil
		}

		// Construct target path
		targetPath := filepath.Join(destRoot, relPath)

		// Check if target file exists
		targetExists := false
		if isLocal {
			if _, err := os.Stat(targetPath); err == nil {
				targetExists = true
			}
		} else {
			// For remote, use ssh to check existence
			sshCmd := exec.CommandContext(ctx, "ssh", targetHost, "test -e "+shellEscape(targetPath))
			if err := sshCmd.Run(); err == nil {
				targetExists = true
			}
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Handle duplicate files if DuplicateDir is specified
		if targetExists && opts.DuplicateDir != "" {
			// Create the duplicate directory path by appending the relative
			// path. A free name is chosen so an older duplicate is never
			// overwritten by a later import.
			duplicatePath, err := freeArchiveTarget(filepath.Join(opts.DuplicateDir, relPath))
			if err != nil {
				fmt.Printf("Error choosing duplicate path for %s: %v\n", path, err)
				errorCount++
				return nil
			}
			duplicateDir := filepath.Dir(duplicatePath)

			if opts.DryRun {
				fmt.Printf("Would move duplicate %s to %s\n", path, duplicatePath)
			} else {
				// Create the target directory structure
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := os.MkdirAll(duplicateDir, 0755); err != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					fmt.Printf("Error creating duplicate directory %s: %v\n", duplicateDir, err)
					errorCount++
					return nil
				}

				// Move the file to the duplicate directory using rsync for cross-filesystem moves
				fmt.Printf("Moving duplicate %s (%s) to %s\n", path, formatSize(info.Size()), duplicatePath)
				if err := ctx.Err(); err != nil {
					return err
				}
				err = os.Rename(path, duplicatePath)
				if err != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					// If rename fails due to cross-device link, use rsync
					if strings.Contains(err.Error(), "invalid cross-device link") {
						cmd := exec.CommandContext(ctx, "rsync", "-a", "--remove-source-files", path, duplicatePath)
						output, rsyncErr := cmd.CombinedOutput()
						if rsyncErr != nil {
							if err := ctx.Err(); err != nil {
								return err
							}
							fmt.Printf("Error moving duplicate file %s with rsync: %v\nOutput: %s\n", path, rsyncErr, output)
							errorCount++
							return nil
						}
					} else {
						// If it's another error, log it and continue
						fmt.Printf("Error moving duplicate file %s: %v\n", path, err)
						errorCount++
						return nil
					}
				}

				moveCount++
				moveTotalSize += info.Size()
			}
			return nil
		}

		if opts.DryRun {
			if targetExists {
				fmt.Printf("SKIP (target exists): %s\n", targetPath)
			} else if isLocal {
				fmt.Printf("Would transfer %s (%s) to %s\n", path, formatSize(info.Size()), targetPath)
			} else {
				fmt.Printf("Would transfer %s (%s) to %s:%s\n", path, formatSize(info.Size()), targetHost, targetPath)
			}
			if opts.RemoveSource && !targetExists {
				fmt.Printf("Would remove source file %s (%s) after transfer\n", path, formatSize(info.Size()))
			}
		} else {
			if targetExists {
				fmt.Printf("SKIP (target exists): %s\n", targetPath)
				skipCount++
				skipTotalSize += info.Size()
				return nil
			}

			// Calculate file hash
			hash, err := calculateFileHashContext(ctx, path)
			if err != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				fmt.Printf("Error calculating hash for %s: %v\n", path, err)
				errorCount++
				return nil
			}

			// Check if file with this hash already exists for this host
			var existingCount int
			err = database.QueryRowContext(ctx, `
				SELECT COUNT(*)
				FROM files
				WHERE hash = $1 AND hostname = $2
			`, hash, dbHostName).Scan(&existingCount)
			if err != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				fmt.Printf("Error querying database for hash %s: %v\n", hash, err)
				errorCount++
				return nil
			}

			if existingCount > 0 {
				if opts.DuplicateDir != "" {
					duplicatePath, err := freeArchiveTarget(filepath.Join(opts.DuplicateDir, relPath))
					if err != nil {
						fmt.Printf("Error choosing duplicate path for %s: %v\n", path, err)
						errorCount++
						return nil
					}
					duplicateDir := filepath.Dir(duplicatePath)

					if opts.DryRun {
						fmt.Printf("Would move duplicate %s to %s\n", path, duplicatePath)
					} else {
						if err := ctx.Err(); err != nil {
							return err
						}
						if err := os.MkdirAll(duplicateDir, 0755); err != nil {
							if err := ctx.Err(); err != nil {
								return err
							}
							fmt.Printf("Error creating duplicate directory %s: %v\n", duplicateDir, err)
							errorCount++
							return nil
						}

						fmt.Printf("Moving duplicate %s (%s) to %s\n", path, formatSize(info.Size()), duplicatePath)
						if err := ctx.Err(); err != nil {
							return err
						}
						if err := os.Rename(path, duplicatePath); err != nil {
							if err := ctx.Err(); err != nil {
								return err
							}
							if strings.Contains(err.Error(), "invalid cross-device link") {
								cmd := exec.CommandContext(ctx, "rsync", "-a", "--remove-source-files", path, duplicatePath)
								output, rsyncErr := cmd.CombinedOutput()
								if rsyncErr != nil {
									if err := ctx.Err(); err != nil {
										return err
									}
									fmt.Printf("Error moving duplicate file %s with rsync: %v\nOutput: %s\n", path, rsyncErr, output)
									errorCount++
									return nil
								}
							} else {
								fmt.Printf("Error moving duplicate file %s: %v\n", path, err)
								errorCount++
								return nil
							}
						}

						moveCount++
						moveTotalSize += info.Size()
					}
					return nil
				}

				fmt.Printf("SKIP (hash exists on target host): %s\n", path)
				skipCount++
				skipTotalSize += info.Size()
				return nil
			}

			// Create target directory structure first
			targetDir := filepath.Dir(targetPath)
			if isLocal {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := os.MkdirAll(targetDir, 0755); err != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					fmt.Printf("Error creating directory %s: %v\n", targetDir, err)
					errorCount++
					return nil
				}
			} else {
				mkdirCmd := exec.CommandContext(ctx, "ssh", targetHost, "mkdir", "-p", targetDir)
				if err := mkdirCmd.Run(); err != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					fmt.Printf("Error creating directory %s: %v\n", targetDir, err)
					errorCount++
					return nil
				}
			}

			// Use rsync to transfer the file
			var rsyncArgs []string
			if isLocal {
				if opts.RemoveSource {
					rsyncArgs = []string{"-avz", "--remove-source-files", path, targetPath}
				} else {
					rsyncArgs = []string{"-avz", path, targetPath}
				}
				fmt.Printf("Transferring %s (%s) to %s\n", path, formatSize(info.Size()), targetPath)
			} else {
				if opts.RemoveSource {
					rsyncArgs = []string{"-avz", "--remove-source-files", path, targetHost + ":" + targetPath}
				} else {
					rsyncArgs = []string{"-avz", path, targetHost + ":" + targetPath}
				}
				fmt.Printf("Transferring %s (%s) to %s:%s\n", path, formatSize(info.Size()), targetHost, targetPath)
			}

			rsyncCmd := exec.CommandContext(ctx, "rsync", rsyncArgs...)

			output, err := rsyncCmd.CombinedOutput()
			if err != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				fmt.Printf("Error transferring file %s: %v\n%s\n", path, err, output)
				errorCount++
				return nil
			}

			transferTotalSize += info.Size()

			if opts.RemoveSource {
				// rsync removes the source only after a good transfer.
				if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
					removedCount++
				} else {
					fmt.Printf("Warning: source file still exists after transfer: %s\n", path)
				}
			}

			// Debug output: print query and parameters with canonical hostname
			logging.InfoLogger.Printf("INSERT INTO files (path, size, hash, hostname) VALUES ('%s', %d, '%s', '%s')", targetPath, info.Size(), hash, dbHostName)
			// Add file to database using canonical hostname. The hash was just
			// calculated from the transferred bytes, so record when it was
			// taken; dedupe-group uses that timestamp to trust the hash.
			_, err = database.ExecContext(ctx, `
				INSERT INTO files (path, size, hash, hostname, last_hashed_at)
				VALUES ($1, $2, $3, $4, NOW())
				ON CONFLICT (path, hostname) DO UPDATE
				SET size = $2, hash = $3, last_hashed_at = NOW()
			`, targetPath, info.Size(), hash, dbHostName)
			if err != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				logging.ErrorLogger.Printf("Error adding file to database: %v", err)
				errorCount++
				return nil
			}
		}

		transferCount++
		return nil
	})

	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error walking source directory: %v", err)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	fmt.Printf("\nImport summary:\n")
	fmt.Printf("  Total files processed: %d\n", fileCount)
	fmt.Printf("  Files transferred: %d (%s)\n", transferCount, formatSize(transferTotalSize))
	if moveCount > 0 {
		fmt.Printf("  Files moved to duplicates: %d (%s)\n", moveCount, formatSize(moveTotalSize))
	}
	if skipCount > 0 {
		fmt.Printf("  Files skipped (already exist): %d (%s)\n", skipCount, formatSize(skipTotalSize))
	}
	if skipTooNewCount > 0 {
		fmt.Printf("  Files skipped (too new): %d (%s)\n", skipTooNewCount, formatSize(skipTooNewTotalSize))
	}
	if opts.RemoveSource {
		fmt.Printf("  Source files removed: %d\n", removedCount)
	}
	if errorCount > 0 {
		fmt.Printf("  Errors: %d\n", errorCount)
	}

	return nil
}
