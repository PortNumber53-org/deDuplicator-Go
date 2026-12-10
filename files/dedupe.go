package files

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// DedupFiles deduplicates files by moving them to a destination directory.
//
// The copy in the most populated directory stays; every other copy of the same
// hash and size is moved under DestDir. Sources are resolved from each row's
// root_folder, with the legacy hosts.root_path used only as a fallback. An
// archived file is never overwritten: a free name is chosen instead.
func DedupFiles(ctx context.Context, db *sql.DB, opts DedupeOptions) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Check if the destination directory is valid
	if opts.DestDir == "" {
		return fmt.Errorf("destination directory cannot be empty")
	}

	// Check if the parent directory exists
	parentDir := filepath.Dir(opts.DestDir)
	if _, err := os.Stat(parentDir); os.IsNotExist(err) {
		return fmt.Errorf("parent directory %s does not exist, please create it first", parentDir)
	}

	// Ensure destination directory exists
	if !opts.DryRun {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.MkdirAll(opts.DestDir, 0755); err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("error creating destination directory: %v", err)
		}
	}

	// Get hostname for current machine
	hostname, err := os.Hostname()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error getting hostname: %v", err)
	}

	// Convert hostname to lowercase for consistency
	hostname = strings.ToLower(hostname)

	// Find duplicate groups
	groups, err := FindDuplicateGroups(ctx, db, hostname, opts.MinSize, opts.Count)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return err
	}

	// Get the legacy root path for current host. It is only used for rows that
	// carry no root_folder of their own. Lookups use the canonical hostname,
	// the same key the rest of the tool stores in files.hostname.
	var rootPath string
	err = db.QueryRowContext(ctx, `
		SELECT root_path 
		FROM hosts 
		WHERE LOWER(hostname) = LOWER($1)
	`, hostname).Scan(&rootPath)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err == sql.ErrNoRows {
			return fmt.Errorf("no host found for hostname %s, please add it using 'dedupe manage add'", hostname)
		}
		return fmt.Errorf("error getting root path: %v", err)
	}

	// Process duplicate groups
	var totalGroups, totalFiles int
	var totalSavings int64

	if len(groups) == 0 {
		fmt.Println("No duplicates found")
		return nil
	}

	fmt.Printf("Found %d groups of duplicate files:\n\n", len(groups))
	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Skip a group that already lives under the destination tree. The
		// comparison uses the resolved full path, because files.path is
		// relative to the row's root_folder.
		if opts.IgnoreDestDir {
			inDest := false
			for i := range group.Files {
				if err := ctx.Err(); err != nil {
					return err
				}
				if pathWithinDir(opts.DestDir, duplicateGroupFilePath(group, i, rootPath)) {
					inDest = true
					break
				}
			}
			if inDest {
				fmt.Printf("Skipping hash %s: a copy is already under %s\n", group.Hash, opts.DestDir)
				continue
			}
		}

		// Print duplicate group with colors
		fmt.Printf("\033[33mHash: %s\033[0m\n", group.Hash)
		fmt.Printf("Size: %s bytes\n", formatBytes(group.Size))
		fmt.Printf("Duplicates: %d files\n", len(group.Files))
		fmt.Println("Files:")
		for i := range group.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			fmt.Printf("\033[90m  %s (%s)\033[0m\n",
				duplicateGroupFilePath(group, i, rootPath),
				group.Hosts[i])
		}
		savings := group.Size * int64(len(group.Files)-1)
		fmt.Printf("Potential savings: %s bytes\n", formatBytes(savings))
		totalSavings += savings
		fmt.Println()

		// Process the group for deduplication if not in dry run mode
		if !opts.DryRun {
			if err := deduplicateGroupContext(ctx, group, rootPath, opts, db); err != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				return fmt.Errorf("error deduplicating group with hash %s: %v", group.Hash, err)
			}
		}

		totalGroups++
		totalFiles += len(group.Files)
	}

	if opts.DryRun {
		fmt.Printf("\nTotal potential space savings: %s bytes\n", formatBytes(totalSavings))
		fmt.Println("Dry run mode - no files were moved. Use --run to actually move files.")
	} else {
		fmt.Printf("\nTotal space saved: %s bytes\n", formatBytes(totalSavings))
	}

	return nil
}

// duplicateGroupFilePath resolves the on-disk path of one duplicate row. Stored
// absolute paths win; otherwise root_folder is the base, then the legacy host
// root path.
func duplicateGroupFilePath(group DuplicateGroup, index int, fallbackRoot string) string {
	rootFolder := ""
	if index < len(group.RootFolders) {
		rootFolder = group.RootFolders[index]
	}
	return joinRootAndPath(rootFolder, fallbackRoot, group.Files[index])
}

func joinRootAndPath(rootFolder, fallbackRoot, storedPath string) string {
	if filepath.IsAbs(storedPath) {
		return filepath.Clean(storedPath)
	}
	base := strings.TrimSpace(rootFolder)
	if base == "" {
		base = strings.TrimSpace(fallbackRoot)
	}
	if base == "" {
		return filepath.Clean(storedPath)
	}
	return filepath.Join(base, storedPath)
}

// pathWithinDir reports whether path is dir or sits inside it.
func pathWithinDir(dir, path string) bool {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "" || dir == "." || !filepath.IsAbs(dir) {
		return false
	}
	path = filepath.Clean(path)
	if path == dir {
		return true
	}
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

// deduplicateGroup handles the deduplication of a single group of duplicate files
func deduplicateGroup(group DuplicateGroup, rootPath string, opts DedupeOptions, db *sql.DB) error {
	return deduplicateGroupContext(context.Background(), group, rootPath, opts, db)
}

func deduplicateGroupContext(ctx context.Context, group DuplicateGroup, rootPath string, opts DedupeOptions, db *sql.DB) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(group.Files) < 2 {
		return nil // Nothing to deduplicate
	}

	type fileInfo struct {
		path           string
		fullPath       string
		host           string
		rootFolder     string
		parentDirCount int
	}
	files := make([]fileInfo, len(group.Files))

	// Count files in the directory of each resolved source path.
	for i := range group.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		rootFolder := ""
		if i < len(group.RootFolders) {
			rootFolder = group.RootFolders[i]
		}
		fullPath := joinRootAndPath(rootFolder, rootPath, group.Files[i])
		parentDir := filepath.Dir(fullPath)
		entries, err := os.ReadDir(parentDir)
		fileCount := 0
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			// If directory doesn't exist, assign count of 0
			log.Printf("Warning: Could not read directory %s: %v", parentDir, err)
		} else {
			// Count only files (not directories)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if !entry.IsDir() {
					fileCount++
				}
			}
		}

		files[i] = fileInfo{
			path:           group.Files[i],
			fullPath:       fullPath,
			host:           group.Hosts[i],
			rootFolder:     rootFolder,
			parentDirCount: fileCount,
		}
	}

	// Sort files by parent directory count (ascending), with stable tie
	// breakers so two runs keep the same copy.
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].parentDirCount != files[j].parentDirCount {
			return files[i].parentDirCount < files[j].parentDirCount
		}
		if files[i].host != files[j].host {
			return files[i].host < files[j].host
		}
		return files[i].path < files[j].path
	})

	// Keep the last file (from most populated directory) and move the rest
	keeper := files[len(files)-1]
	if _, err := os.Stat(keeper.fullPath); err != nil {
		log.Printf("Warning: keeper %s cannot be read (%v); skipping hash %s", keeper.fullPath, err, group.Hash)
		fmt.Printf("\nNot touching hash %s: keeper %s is not readable\n", group.Hash, keeper.fullPath)
		return nil
	}

	fmt.Printf("\nHash: %s (size: %s)\n", group.Hash, formatBytes(group.Size))
	fmt.Printf("Keeping: %s (%s) [parent dir has %d files]\n",
		keeper.path,
		keeper.host,
		keeper.parentDirCount)

	// Move all files except the last one (which is from the most populated directory)
	for i := 0; i < len(files)-1; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		sourcePath := files[i].fullPath

		// Skip if source file doesn't exist
		if _, err := os.Stat(sourcePath); os.IsNotExist(err) {
			log.Printf("Warning: Source file does not exist: %s", sourcePath)
			continue
		}

		// Create target path, applying strip prefix if specified
		targetPath := files[i].path
		if opts.StripPrefix != "" && strings.HasPrefix(targetPath, opts.StripPrefix) {
			targetPath = targetPath[len(opts.StripPrefix):]
			// Remove leading slash if present
			targetPath = strings.TrimPrefix(targetPath, "/")
		}
		targetPath = filepath.Join(opts.DestDir, archiveRelativePath(targetPath))
		if filepath.Clean(targetPath) == filepath.Clean(sourcePath) {
			log.Printf("Warning: refusing to move %s onto itself", sourcePath)
			continue
		}
		freeTarget, err := freeArchiveTarget(targetPath)
		if err != nil {
			return err
		}
		targetDir := filepath.Dir(freeTarget)

		fmt.Printf("Moving: %s (%s) [parent dir has %d files]\n  -> %s\n",
			sourcePath, files[i].host, files[i].parentDirCount, freeTarget)

		// Create target directory
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.MkdirAll(targetDir, 0755); err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("error creating directory %s: %v", targetDir, err)
		}

		// Move the file using rsync to handle cross-filesystem moves
		// First try with os.Rename for efficiency (same filesystem)
		if err := ctx.Err(); err != nil {
			return err
		}
		renameErr := os.Rename(sourcePath, freeTarget)
		if renameErr != nil {
			// If rename fails due to cross-device link, use rsync
			if strings.Contains(renameErr.Error(), "invalid cross-device link") {
				// Use rsync to copy the file
				cmd := exec.CommandContext(ctx, "rsync", "-a", "--remove-source-files", sourcePath, freeTarget)
				output, err := cmd.CombinedOutput()
				if err != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					return fmt.Errorf("error moving file %s with rsync: %v\nOutput: %s", sourcePath, err, output)
				}
			} else {
				// If it's another error, return it
				return fmt.Errorf("error moving file %s: %v", sourcePath, renameErr)
			}
		}

		// Delete the file from the database
		_, err = db.ExecContext(ctx, `
			DELETE FROM files
			WHERE path = $1
			AND LOWER(hostname) = LOWER($2)
			AND COALESCE(root_folder, '') = $3
		`, files[i].path, files[i].host, files[i].rootFolder)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			log.Printf("Warning: Failed to delete file %s from database: %v", files[i].path, err)
		}
	}

	return nil
}
