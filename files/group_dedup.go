package files

import (
	"context"
	"database/sql"
	"deduplicator/db"
	"deduplicator/logging"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GroupDedupeOptions extends DedupeOptions with group-aware settings
type GroupDedupeOptions struct {
	GroupName     string // Path group to process
	BalanceMode   string // "priority", "equal", "capacity"
	RespectLimits bool   // Honor min/max copies from group settings
	DryRun        bool   // If true, only show what would be done
	MinSize       int64  // Minimum file size to consider
	Count         int    // Limit the number of duplicate groups to process
	Verbose       bool   // Show detailed progress for group resolution and queries
}

// FileLocation represents a file's location with metadata
type FileLocation struct {
	Hash         string
	Path         string
	Hostname     string
	HostName     string
	FriendlyPath string
	RootFolder   string
	Size         int64
	LastHashedAt sql.NullTime
	Priority     int
	MemberIndex  int
}

// groupDedupeReplication is a copy that must be created on a group host that is
// missing the file before excess copies elsewhere can be removed.
type groupDedupeReplication struct {
	Source    FileLocation
	SrcMember groupMember
	DstMember groupMember
	RelPath   string
}

// groupDedupePlan is the keep/copy/remove decision for a single hash.
type groupDedupePlan struct {
	Keep      []FileLocation
	Replicate []groupDedupeReplication
	Remove    []FileLocation
}

// groupDedupeTotals tallies what a run created and removed. Copies written to
// hosts that were missing a file offset the space reclaimed by the removals.
type groupDedupeTotals struct {
	Copied       int
	CopiedBytes  int64
	Removed      int
	RemovedBytes int64
}

func (t *groupDedupeTotals) add(other groupDedupeTotals) {
	t.Copied += other.Copied
	t.CopiedBytes += other.CopiedBytes
	t.Removed += other.Removed
	t.RemovedBytes += other.RemovedBytes
}

func formatGroupDedupeNet(totals groupDedupeTotals) string {
	net := totals.RemovedBytes - totals.CopiedBytes
	if net < 0 {
		return fmt.Sprintf("net %s added", formatBytes(-net))
	}
	return fmt.Sprintf("net %s freed", formatBytes(net))
}

// DeduplicateByGroup performs group-aware deduplication across multiple hosts
func DeduplicateByGroup(ctx context.Context, database *sql.DB, opts GroupDedupeOptions) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Get path group configuration
	group, err := db.GetPathGroupContext(ctx, database, opts.GroupName)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error getting path group: %v", err)
	}

	// Get all members of the group, resolved to concrete hosts and root folders.
	// The indexed file counts are what mirror-group uses to break ties when it
	// picks the relative path for a new copy; group deduplication picks the same
	// path so both commands agree on where a copy belongs.
	membersResolved := time.Now()
	members, err := resolveGroupMirrorMembers(ctx, database, opts.GroupName)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return err
	}
	memberResolutionTime := time.Since(membersResolved)

	if len(members) == 0 {
		return fmt.Errorf("path group '%s' has no members", opts.GroupName)
	}

	effectiveGroup := effectiveGroupCopyLimits(group, len(members), opts.RespectLimits)
	if effectiveGroup.MinCopies < 1 {
		return fmt.Errorf("path group '%s' has invalid min_copies=%d: must be at least 1", effectiveGroup.Name, effectiveGroup.MinCopies)
	}
	if effectiveGroup.MaxCopies != nil && *effectiveGroup.MaxCopies < effectiveGroup.MinCopies {
		return fmt.Errorf("path group '%s' has invalid copy limits: max_copies=%d is less than min_copies=%d", effectiveGroup.Name, *effectiveGroup.MaxCopies, effectiveGroup.MinCopies)
	}

	hostOrder, _ := groupDedupeHostTargets(members)
	targetCopies := groupDedupeTargetCopies(effectiveGroup, len(hostOrder))

	fmt.Printf("Processing path group '%s' (min_copies=%d, max_copies=%s)\n",
		effectiveGroup.Name, effectiveGroup.MinCopies, formatMaxCopies(effectiveGroup.MaxCopies))
	fmt.Printf("Group members: %d paths across %d hosts\n", len(members), len(hostOrder))
	fmt.Printf("Target: %d copies, one per host across %d hosts\n\n", targetCopies, min(targetCopies, len(hostOrder)))
	groupDedupeVerbosef(opts, "Stored limits: min_copies=%d, max_copies=%s; respect_limits=%t",
		group.MinCopies, formatMaxCopies(group.MaxCopies), opts.RespectLimits)
	groupDedupeVerbosef(opts, "Mode=%s, balance_mode=%s, min_size=%s bytes, count_limit=%s",
		groupDedupeMode(opts), opts.BalanceMode, formatBytes(opts.MinSize), formatGroupDedupeCountLimit(opts.Count))
	groupDedupeVerbosef(opts, "Resolved %d member paths in %s", len(members), memberResolutionTime.Round(time.Millisecond))
	for i, member := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		groupDedupeVerbosef(opts, "Member %d/%d: %s:%s -> %s (priority=%d, indexed files=%d)",
			i+1, len(members), member.HostName, member.FriendlyPath, member.RootFolder, member.Priority, member.FileCount)
	}

	// List the hashes that have more than one copy in the group. Only the
	// hash/size pairs are collected up front; the locations of each hash are
	// loaded and acted on one hash at a time below.
	candidates, err := findGroupDuplicateCandidates(ctx, database, members, opts)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error finding duplicates: %v", err)
	}

	if len(candidates) == 0 {
		fmt.Println("No duplicates found in this group.")
		return nil
	}

	fmt.Printf("Found %d duplicate file groups\n\n", len(candidates))

	// Process each hash as it is analyzed: load its locations, decide what to
	// keep, copy, and remove, and carry that out before looking at the next
	// hash. Nothing is buffered between analysis and action.
	totals := groupDedupeTotals{}
	failedGroups := 0
	processedGroups := 0

	for i, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		groupDedupeVerbosef(opts, "Loading locations for candidate %d/%d: hash=%s size=%s bytes",
			i+1, len(candidates), candidate.Hash, formatBytes(candidate.Size))
		locations, err := getFileLocationsForHash(ctx, database, candidate.Hash, candidate.Size, members, opts)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			logging.ErrorLogger.Printf("Error loading locations for hash %s: %v", candidate.Hash, err)
			failedGroups++
			continue
		}
		groupDedupeVerbosef(opts, "Candidate %d/%d has %d matching locations in the group",
			i+1, len(candidates), len(locations))
		if len(locations) <= 1 {
			if !opts.DryRun {
				if err := touchGroupHash(ctx, database, candidate.Hash, &candidate.Size, members); err != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					logging.ErrorLogger.Printf("Error updating traversal timestamp for hash %s: %v", candidate.Hash, err)
					failedGroups++
				}
			}
			continue
		}

		processedGroups++
		hashTotals, err := processGroupDuplicates(ctx, database, locations, members, targetCopies, opts)
		totals.add(hashTotals)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			logging.ErrorLogger.Printf("Error processing hash %s: %v", candidate.Hash, err)
			failedGroups++
			continue
		}
		if !opts.DryRun {
			if err := touchGroupHash(ctx, database, candidate.Hash, &candidate.Size, members); err != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				logging.ErrorLogger.Printf("Error updating traversal timestamp for hash %s: %v", candidate.Hash, err)
				failedGroups++
				continue
			}
		}
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if processedGroups == 0 && failedGroups == 0 {
		fmt.Println("No duplicates found in this group.")
		return nil
	}

	if opts.DryRun {
		fmt.Printf("\nDry run: Would create %d copies (%s), remove %d files (%s), %s\n",
			totals.Copied, formatBytes(totals.CopiedBytes),
			totals.Removed, formatBytes(totals.RemovedBytes),
			formatGroupDedupeNet(totals))
	} else {
		fmt.Printf("\nCreated %d copies (%s), removed %d files (%s), %s\n",
			totals.Copied, formatBytes(totals.CopiedBytes),
			totals.Removed, formatBytes(totals.RemovedBytes),
			formatGroupDedupeNet(totals))
	}
	if failedGroups > 0 {
		return fmt.Errorf("failed to process %d duplicate file groups; see error log for details", failedGroups)
	}

	return nil
}

// groupDedupeTargetCopies returns how many copies of each file the run keeps.
// Host diversity comes first: the group keeps one copy per distinct member host,
// raised to min_copies when the group has fewer hosts than that, and capped by
// max_copies when stored limits are honored.
func groupDedupeTargetCopies(group *db.PathGroup, hostCount int) int {
	target := max(hostCount, group.MinCopies)
	if group.MaxCopies != nil {
		target = min(target, *group.MaxCopies)
	}
	return max(target, 1)
}

// groupDedupeHostTargets lists the distinct hosts of a group in preference
// order, along with the preferred member path to use on each host.
func groupDedupeHostTargets(members []groupMember) ([]string, map[string]groupMember) {
	order := make([]string, 0, len(members))
	best := make(map[string]groupMember, len(members))
	for _, member := range members {
		key := strings.ToLower(member.Hostname)
		if _, ok := best[key]; ok {
			continue
		}
		best[key] = member
		order = append(order, key)
	}
	return order, best
}

// effectiveGroupCopyLimits returns the copy limits used for this run. By
// default, group deduplication retains as many copies as there are member
// paths. Stored group limits are an explicit opt-in through --respect-limits.
func effectiveGroupCopyLimits(group *db.PathGroup, memberCount int, respectLimits bool) *db.PathGroup {
	effective := *group
	if !respectLimits {
		effective.MinCopies = memberCount
		effective.MaxCopies = nil
	}
	return &effective
}

func groupDedupeVerbosef(opts GroupDedupeOptions, format string, args ...interface{}) {
	if opts.Verbose {
		fmt.Printf("VERBOSE: "+format+"\n", args...)
	}
}

func groupDedupeMode(opts GroupDedupeOptions) string {
	if opts.DryRun {
		return "dry-run"
	}
	return "run"
}

func formatGroupDedupeCountLimit(count int) string {
	if count <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%d", count)
}

// groupDuplicateCandidate is a hash/size pair that has more than one copy
// somewhere in the group. Its locations are loaded when the hash is processed.
type groupDuplicateCandidate struct {
	Hash string
	Size int64
}

// findGroupDuplicateCandidates lists the hash/size pairs that have more than one
// copy across the hosts in a path group. It deliberately does not load the file
// locations: the caller loads those one hash at a time so each hash is analyzed
// and acted on before the next one is looked at.
func findGroupDuplicateCandidates(ctx context.Context, database *sql.DB, members []groupMember, opts GroupDedupeOptions) ([]groupDuplicateCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Build query to find files across all group members
	query := `
		WITH group_files AS (
			SELECT f.hash, f.size, f.updated_at
			FROM files f
			WHERE f.hash IS NOT NULL
			AND f.hash NOT IN ('TIMEOUT_ERROR', 'HASH_ERROR')
			AND f.size IS NOT NULL
			AND (
	`

	args := []interface{}{}
	argCount := 0

	// Add conditions for each group member
	for i, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i > 0 {
			query += " OR "
		}
		groupDedupeVerbosef(opts, "Scoping member path %d/%d: %s:%s -> %s",
			i+1, len(members), member.HostName, member.FriendlyPath, member.RootFolder)
		query += fmt.Sprintf("(LOWER(f.hostname) = LOWER($%d) AND f.root_folder = $%d)", argCount+1, argCount+2)
		args = append(args, member.Hostname, member.RootFolder)
		argCount += 2
	}

	query += ")"

	if opts.MinSize > 0 {
		argCount++
		query += fmt.Sprintf(" AND f.size >= $%d", argCount)
		args = append(args, opts.MinSize)
	}

	query += `
		)
		SELECT hash, size, COUNT(*) as count, SUM(size) as total_size
		FROM group_files
		GROUP BY hash, size
		HAVING COUNT(*) > 1
		ORDER BY CASE WHEN COUNT(updated_at) < COUNT(*) THEN 0 ELSE 1 END,
			MIN(updated_at) ASC NULLS FIRST, total_size DESC, hash, size
	`

	if opts.Count > 0 {
		argCount++
		query += fmt.Sprintf(" LIMIT $%d", argCount)
		args = append(args, opts.Count)
	}

	groupDedupeVerbosef(opts, "Executing duplicate candidate query across %d member paths", len(members))
	queryStarted := time.Now()
	rows, err := database.QueryContext(ctx, query, args...)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("error querying duplicates: %v", err)
	}
	defer rows.Close()

	var duplicates []groupDuplicateCandidate
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var candidate groupDuplicateCandidate
		var count int
		var totalSize int64
		if err := rows.Scan(&candidate.Hash, &candidate.Size, &count, &totalSize); err != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, err
		}
		duplicates = append(duplicates, candidate)
	}

	if err := rows.Err(); err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, err
	}
	groupDedupeVerbosef(opts, "Duplicate candidate query completed in %s: %d candidate groups",
		time.Since(queryStarted).Round(time.Millisecond), len(duplicates))

	return duplicates, nil
}

// touchGroupHash records a successful traversal of the matching files in this
// group. A nil size touches every row for the hash; dedupe supplies a size
// because it treats equal hashes with conflicting sizes as separate candidates.
func touchGroupHash(ctx context.Context, database *sql.DB, hash string, size *int64, members []groupMember) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `UPDATE files SET updated_at = NOW() WHERE hash = $1`
	args := []interface{}{hash}
	argCount := 1
	if size != nil {
		argCount++
		query += fmt.Sprintf(" AND size = $%d", argCount)
		args = append(args, *size)
	}

	query += " AND ("
	for i, member := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i > 0 {
			query += " OR "
		}
		query += fmt.Sprintf("(LOWER(hostname) = LOWER($%d) AND root_folder = $%d)", argCount+1, argCount+2)
		args = append(args, member.Hostname, member.RootFolder)
		argCount += 2
	}
	query += ")"

	_, err := database.ExecContext(ctx, query, args...)
	return err
}

// getFileLocationsForHash gets all file locations for a specific hash and size within the group.
func getFileLocationsForHash(ctx context.Context, database *sql.DB, hash string, size int64, members []groupMember, opts GroupDedupeOptions) ([]FileLocation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Map each member's host+root folder back to the member that owns it.
	memberByScope := make(map[string]groupMember, len(members))
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		memberByScope[groupDedupeScopeKey(member.Hostname, member.RootFolder)] = member
	}

	query := `
		SELECT f.hash, f.path, f.hostname, f.root_folder, f.size, f.last_hashed_at
		FROM files f
		WHERE f.hash = $1
		AND f.size = $2
		ORDER BY f.hostname, f.path
	`

	groupDedupeVerbosef(opts, "Executing location query for hash=%s size=%s bytes", hash, formatBytes(size))
	queryStarted := time.Now()
	rows, err := database.QueryContext(ctx, query, hash, size)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, err
	}
	defer rows.Close()

	var locations []FileLocation
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var loc FileLocation
		if err := rows.Scan(&loc.Hash, &loc.Path, &loc.Hostname, &loc.RootFolder, &loc.Size, &loc.LastHashedAt); err != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, err
		}

		if member, ok := memberByScope[groupDedupeScopeKey(loc.Hostname, loc.RootFolder)]; ok {
			loc.HostName = member.HostName
			loc.FriendlyPath = member.FriendlyPath
			loc.Priority = member.Priority
			loc.MemberIndex = member.Index
			locations = append(locations, loc)
		}
	}

	if err := rows.Err(); err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, err
	}
	groupDedupeVerbosef(opts, "Location query completed in %s", time.Since(queryStarted).Round(time.Millisecond))
	return locations, nil
}

// groupDedupeScopeKey identifies one member path (a host plus its root folder).
func groupDedupeScopeKey(hostname, rootFolder string) string {
	return strings.ToLower(hostname) + "\x00" + rootFolder
}

// processGroupDuplicates processes a group of duplicate files: it keeps one copy
// per group host, creates the copies that are missing on other group hosts, and
// removes everything above that.
func processGroupDuplicates(ctx context.Context, database *sql.DB, locations []FileLocation, members []groupMember, targetCopies int, opts GroupDedupeOptions) (groupDedupeTotals, error) {
	if err := ctx.Err(); err != nil {
		return groupDedupeTotals{}, err
	}
	totals := groupDedupeTotals{}
	if len(locations) == 0 {
		return totals, nil
	}

	fmt.Printf("Hash: %s (size: %s, copies: %d)\n", locations[0].Hash, formatBytes(locations[0].Size), len(locations))

	// Prefer one copy per host; only keep a second copy on a host when the group
	// cannot supply enough distinct hosts. Priority decides which hosts and which
	// path on each host wins ties.
	plan := planGroupDuplicateLocations(locations, members, targetCopies)
	toKeep := plan.Keep
	toRemove := plan.Remove

	// Display what we're keeping
	fmt.Printf("  Keeping %d copies:\n", len(toKeep))
	for _, loc := range toKeep {
		if err := ctx.Err(); err != nil {
			return groupDedupeTotals{}, err
		}
		fmt.Printf("  - %s:%s/%s (priority %d)\n", loc.HostName, loc.FriendlyPath, loc.Path, loc.Priority)
	}

	if !opts.DryRun {
		if err := verifyGroupKeepers(ctx, toKeep); err != nil {
			if err := ctx.Err(); err != nil {
				return groupDedupeTotals{}, err
			}
			return totals, err
		}
	}

	// Fill in the hosts that do not have this file yet. Removals are held back
	// until every missing copy exists, so a failed transfer never reduces the
	// number of copies below the copies already on disk.
	if len(plan.Replicate) > 0 {
		if opts.DryRun {
			fmt.Printf("  Would create %d missing copies:\n", len(plan.Replicate))
			for _, task := range plan.Replicate {
				if err := ctx.Err(); err != nil {
					return groupDedupeTotals{}, err
				}
				fmt.Printf("  - %s:%s/%s -> %s:%s/%s\n",
					task.Source.HostName, task.Source.FriendlyPath, task.Source.Path,
					task.DstMember.HostName, task.DstMember.FriendlyPath, task.RelPath)
			}
			totals.Copied = len(plan.Replicate)
			for _, task := range plan.Replicate {
				if err := ctx.Err(); err != nil {
					return groupDedupeTotals{}, err
				}
				totals.CopiedBytes += task.Source.Size
			}
		} else {
			fmt.Printf("  Creating %d missing copies:\n", len(plan.Replicate))
			for _, task := range plan.Replicate {
				if err := ctx.Err(); err != nil {
					return groupDedupeTotals{}, err
				}
				fmt.Printf("  - %s:%s/%s -> %s:%s/%s\n",
					task.Source.HostName, task.Source.FriendlyPath, task.Source.Path,
					task.DstMember.HostName, task.DstMember.FriendlyPath, task.RelPath)
				created, err := replicateGroupCopy(ctx, database, task)
				if err != nil {
					if err := ctx.Err(); err != nil {
						return groupDedupeTotals{}, err
					}
					return totals, fmt.Errorf("keeping all copies because %s:%s/%s could not be created: %v",
						task.DstMember.HostName, task.DstMember.FriendlyPath, task.RelPath, err)
				}
				totals.Copied++
				totals.CopiedBytes += created.Size
				toKeep = append(toKeep, created)
				if err := verifyGroupKeepers(ctx, []FileLocation{created}); err != nil {
					if err := ctx.Err(); err != nil {
						return groupDedupeTotals{}, err
					}
					return totals, err
				}
			}
		}
	}

	// Display and process removals
	failed := 0

	if len(toRemove) > 0 {
		if opts.DryRun {
			fmt.Printf("  Would remove %d copies:\n", len(toRemove))
		} else {
			fmt.Printf("  Removing %d copies:\n", len(toRemove))
		}

		for _, loc := range toRemove {
			if err := ctx.Err(); err != nil {
				return groupDedupeTotals{}, err
			}
			fmt.Printf("  - %s:%s/%s (priority %d)\n", loc.HostName, loc.FriendlyPath, loc.Path, loc.Priority)

			if !opts.DryRun {
				if err := removeGroupFile(ctx, loc); err != nil {
					if err := ctx.Err(); err != nil {
						return groupDedupeTotals{}, err
					}
					logging.ErrorLogger.Printf("Warning: Failed to delete %s:%s/%s: %v", loc.HostName, loc.FriendlyPath, loc.Path, err)
					failed++
					continue
				}

				// Remove from database
				result, err := database.ExecContext(ctx, `
					DELETE FROM files
					WHERE path = $1 AND LOWER(hostname) = LOWER($2)
					AND root_folder = $3 AND hash = $4 AND size = $5
				`, loc.Path, loc.Hostname, loc.RootFolder, loc.Hash, loc.Size)
				if err != nil {
					if err := ctx.Err(); err != nil {
						return groupDedupeTotals{}, err
					}
					logging.ErrorLogger.Printf("Warning: Failed to delete file from database: %v", err)
					failed++
					continue
				}
				rows, err := result.RowsAffected()
				if err != nil || rows != 1 {
					if err := ctx.Err(); err != nil {
						return groupDedupeTotals{}, err
					}
					logging.ErrorLogger.Printf("Warning: Removed file but expected one matching database row, got rows=%d error=%v", rows, err)
					failed++
					continue
				}
			}

			totals.Removed++
			totals.RemovedBytes += loc.Size
		}
	}

	fmt.Println()
	if failed > 0 {
		return totals, fmt.Errorf("failed to remove %d duplicate copies", failed)
	}
	return totals, nil
}

// planGroupDuplicateLocations keeps exactly one copy per group host, schedules a
// copy for every group host that is still missing the file, and removes the rest.
// A second copy on a host is only ever kept when the group has fewer hosts than
// targetCopies, and those extra copies spread over unused member paths first.
// Priority decides which hosts are covered when targetCopies is lower than the
// number of hosts, and which path on a host is kept.
func planGroupDuplicateLocations(locations []FileLocation, members []groupMember, targetCopies int) groupDedupePlan {
	ordered := append([]FileLocation(nil), locations...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Priority != ordered[j].Priority {
			return ordered[i].Priority < ordered[j].Priority
		}
		if !strings.EqualFold(ordered[i].HostName, ordered[j].HostName) {
			return strings.ToLower(ordered[i].HostName) < strings.ToLower(ordered[j].HostName)
		}
		if ordered[i].FriendlyPath != ordered[j].FriendlyPath {
			return ordered[i].FriendlyPath < ordered[j].FriendlyPath
		}
		if ordered[i].Path != ordered[j].Path {
			return ordered[i].Path < ordered[j].Path
		}
		return ordered[i].RootFolder < ordered[j].RootFolder
	})

	var plan groupDedupePlan
	if len(ordered) == 0 {
		return plan
	}
	if targetCopies <= 0 {
		plan.Remove = ordered
		return plan
	}

	hostOrder, hostMembers := groupDedupeHostTargets(members)
	// Cover the preferred hosts first when the target is lower than the host count.
	coverage := hostOrder
	if targetCopies < len(coverage) {
		coverage = coverage[:targetCopies]
	}
	covering := make(map[string]bool, len(coverage))
	for _, hostKey := range coverage {
		covering[hostKey] = true
	}

	selected := make([]bool, len(ordered))
	covered := make(map[string]bool, len(coverage))
	sourceIndex := -1
	for i, loc := range ordered {
		hostKey := strings.ToLower(loc.Hostname)
		if !covering[hostKey] || covered[hostKey] {
			continue
		}
		selected[i] = true
		covered[hostKey] = true
		if sourceIndex < 0 {
			sourceIndex = i
		}
	}

	if sourceIndex < 0 {
		// No copy lives on a covered host. Keep the most preferred copy rather
		// than deleting the file outright, and give up one coverage slot to it.
		selected[0] = true
		covered[strings.ToLower(ordered[0].Hostname)] = true
		sourceIndex = 0
		if len(coverage) > 0 {
			coverage = coverage[:len(coverage)-1]
		}
	}

	source := chooseGroupDedupeSource(ordered, selected, members, ordered[sourceIndex])
	if source.MemberIndex >= 0 && source.MemberIndex < len(members) {
		for _, hostKey := range coverage {
			if covered[hostKey] {
				continue
			}
			plan.Replicate = append(plan.Replicate, groupDedupeReplication{
				Source:    source,
				SrcMember: members[source.MemberIndex],
				DstMember: hostMembers[hostKey],
				RelPath:   source.Path,
			})
		}
	}

	// Only when the group cannot supply enough distinct hosts do additional
	// copies on an already-covered host count toward the target. Spread those
	// extra copies over member paths that are not in use yet before doubling up
	// inside a single member path.
	extra := targetCopies - len(covered) - len(plan.Replicate)
	usedMembers := make(map[int]bool, len(members))
	for i, loc := range ordered {
		if selected[i] {
			usedMembers[loc.MemberIndex] = true
		}
	}
	for _, freshMemberOnly := range []bool{true, false} {
		for i, loc := range ordered {
			if extra <= 0 {
				break
			}
			if selected[i] || !covering[strings.ToLower(loc.Hostname)] {
				continue
			}
			if freshMemberOnly && usedMembers[loc.MemberIndex] {
				continue
			}
			selected[i] = true
			usedMembers[loc.MemberIndex] = true
			extra--
		}
	}

	for i, loc := range ordered {
		if selected[i] {
			plan.Keep = append(plan.Keep, loc)
		} else {
			plan.Remove = append(plan.Remove, loc)
		}
	}
	return plan
}

// chooseGroupDedupeSource picks the copy that new copies are made from. The
// relative path is chosen exactly as mirror-group chooses it — the path that
// already has the most copies, then the member with the most indexed files —
// so both commands put a copy of a hash at the same place instead of spreading
// it over the nested paths a single host happens to use. Among the copies at
// that path, one that this run keeps is preferred over one it is about to
// remove.
func chooseGroupDedupeSource(ordered []FileLocation, selected []bool, members []groupMember, fallback FileLocation) FileLocation {
	mirrorLocations := make([]groupMirrorLocation, 0, len(ordered))
	for _, loc := range ordered {
		if loc.MemberIndex < 0 || loc.MemberIndex >= len(members) {
			continue
		}
		mirrorLocations = append(mirrorLocations, groupMirrorLocation{
			Hash:        loc.Hash,
			Path:        loc.Path,
			Size:        loc.Size,
			MemberIndex: loc.MemberIndex,
		})
	}

	relPath, ok := chooseGroupMirrorPath(mirrorLocations, members)
	if !ok {
		return fallback
	}

	candidate := fallback
	found := false
	for i, loc := range ordered {
		if loc.Path != relPath {
			continue
		}
		if selected[i] {
			return loc
		}
		if !found {
			candidate = loc
			found = true
		}
	}
	return candidate
}

// replicateGroupCopy creates one missing copy on a group host and indexes it,
// reusing the mirror-group transfer path.
func replicateGroupCopy(ctx context.Context, database *sql.DB, task groupDedupeReplication) (FileLocation, error) {
	if err := ctx.Err(); err != nil {
		return FileLocation{}, err
	}
	localHost, err := os.Hostname()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return FileLocation{}, err
		}
		return FileLocation{}, err
	}
	localHost = strings.ToLower(localHost)

	relPath, err := cleanGroupMirrorRelPath(task.RelPath)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return FileLocation{}, err
		}
		return FileLocation{}, err
	}

	mirrorTask := groupMirrorTask{
		Hash:      task.Source.Hash,
		Size:      task.Source.Size,
		RelPath:   relPath,
		SrcMember: task.SrcMember,
		DstMember: task.DstMember,
	}

	conflictRoot, conflictHash, conflicts, err := groupMirrorIndexedPathConflict(ctx, database, mirrorTask)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return FileLocation{}, err
		}
		return FileLocation{}, err
	}
	if conflicts {
		return FileLocation{}, fmt.Errorf("destination path is already indexed under root_folder %s with hash %s", conflictRoot, conflictHash)
	}

	dstAbs := filepath.Join(task.DstMember.RootFolder, relPath)
	exists, err := groupMirrorFileExists(ctx, localHost, task.DstMember, dstAbs)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return FileLocation{}, err
		}
		return FileLocation{}, err
	}
	if exists {
		return FileLocation{}, fmt.Errorf("destination file exists on disk but is not indexed with this hash")
	}

	if err := ensureGroupMirrorParentDir(ctx, localHost, task.DstMember, dstAbs); err != nil {
		if err := ctx.Err(); err != nil {
			return FileLocation{}, err
		}
		return FileLocation{}, err
	}
	if err := copyGroupMirrorFile(ctx, localHost, mirrorTask); err != nil {
		if err := ctx.Err(); err != nil {
			return FileLocation{}, err
		}
		return FileLocation{}, err
	}
	if err := recordGroupMirrorCopy(ctx, database, mirrorTask); err != nil {
		if err := ctx.Err(); err != nil {
			return FileLocation{}, err
		}
		return FileLocation{}, err
	}

	return FileLocation{
		Hash:         task.Source.Hash,
		Path:         relPath,
		Hostname:     task.DstMember.Hostname,
		HostName:     task.DstMember.HostName,
		FriendlyPath: task.DstMember.FriendlyPath,
		RootFolder:   task.DstMember.RootFolder,
		Size:         task.Source.Size,
		// recordGroupMirrorCopy stamped last_hashed_at with NOW().
		LastHashedAt: sql.NullTime{Time: time.Now(), Valid: true},
		Priority:     task.DstMember.Priority,
		MemberIndex:  task.DstMember.Index,
	}, nil
}

// The modification-time rule has no slack: last_hashed_at marks the start of
// the read, so any later write must trigger a content check.

// errGroupFileMissing reports that the file itself is gone, as opposed to an
// error while checking it.
var errGroupFileMissing = errors.New("file is missing")

type groupFileState struct {
	Size    int64
	ModTime time.Time
}

// groupFileStateOnHost returns the size and modification time of a file on the
// local host or on a remote host reached over ssh.
func groupFileStateOnHost(ctx context.Context, hostname, fullPath string) (groupFileState, error) {
	localHost, err := os.Hostname()
	if err != nil {
		return groupFileState{}, err
	}
	if strings.EqualFold(localHost, hostname) {
		info, err := os.Stat(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				return groupFileState{}, errGroupFileMissing
			}
			return groupFileState{}, err
		}
		if !info.Mode().IsRegular() {
			return groupFileState{}, fmt.Errorf("path is not a regular file: %s", fullPath)
		}
		return groupFileState{Size: info.Size(), ModTime: info.ModTime()}, nil
	}

	quotedPath := shellEscape(fullPath)
	command := fmt.Sprintf("test -f %s && stat -c '%%s %%Y' -- %s", quotedPath, quotedPath)
	output, err := exec.CommandContext(ctx, "ssh", hostname, command).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return groupFileState{}, errGroupFileMissing
		}
		return groupFileState{}, fmt.Errorf("remote file check failed: %v", err)
	}
	fields := strings.Fields(string(output))
	if len(fields) < 2 {
		return groupFileState{}, fmt.Errorf("unexpected remote stat output %q for %s", strings.TrimSpace(string(output)), fullPath)
	}
	size, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return groupFileState{}, fmt.Errorf("cannot parse remote size %q for %s: %v", fields[0], fullPath, err)
	}
	seconds, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return groupFileState{}, fmt.Errorf("cannot parse remote modification time %q for %s: %v", fields[1], fullPath, err)
	}
	return groupFileState{Size: size, ModTime: time.Unix(seconds, 0)}, nil
}

// groupFileHashOnHost computes the full-file SHA-256 of a file on the local
// host or on a remote host reached over ssh.
func groupFileHashOnHost(ctx context.Context, hostname, fullPath string) (string, error) {
	localHost, err := os.Hostname()
	if err != nil {
		return "", err
	}
	if strings.EqualFold(localHost, hostname) {
		return calculateFileHash(fullPath)
	}

	quotedPath := shellEscape(fullPath)
	command := fmt.Sprintf("if command -v sha256sum >/dev/null 2>&1; then sha256sum -- %s; else shasum -a 256 -- %s; fi", quotedPath, quotedPath)
	output, err := exec.CommandContext(ctx, "ssh", hostname, command).Output()
	if err != nil {
		return "", fmt.Errorf("remote hash failed: %v", err)
	}
	fields := strings.Fields(string(output))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return "", fmt.Errorf("unexpected remote hash output %q for %s", strings.TrimSpace(string(output)), fullPath)
	}
	return strings.ToLower(fields[0]), nil
}

// groupFileUnchanged reports whether the file on disk still matches the row
// that dedupe-group is about to delete or keep. The size is checked first. When
// the row has a hash timestamp and the file was not modified after it, the
// stored hash is trusted. Otherwise the content hash is compared, so a stale
// hash can never cause a file to be removed.
func groupFileUnchanged(ctx context.Context, loc FileLocation) (bool, error) {
	fullPath := filepath.Join(loc.RootFolder, loc.Path)
	state, err := groupFileStateOnHost(ctx, loc.Hostname, fullPath)
	if err != nil {
		if errors.Is(err, errGroupFileMissing) {
			return false, nil
		}
		return false, err
	}
	if state.Size != loc.Size {
		return false, nil
	}
	// last_hashed_at is stamped when the read starts, so only a file whose last
	// write ended before that moment can be trusted without re-reading it. This
	// closes the window where a file is rewritten while it is being hashed.
	if loc.LastHashedAt.Valid && state.ModTime.Before(loc.LastHashedAt.Time) {
		return true, nil
	}
	if loc.Hash == "" {
		return true, nil
	}
	actual, err := groupFileHashOnHost(ctx, loc.Hostname, fullPath)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(actual, loc.Hash), nil
}

// verifyGroupKeepers refuses to continue unless every copy that must survive is
// still on disk and unchanged since it was hashed.
func verifyGroupKeepers(ctx context.Context, keepers []FileLocation) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, loc := range keepers {
		if err := ctx.Err(); err != nil {
			return err
		}
		matches, err := groupFileUnchanged(ctx, loc)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("could not verify keeper %s:%s/%s: %v", loc.HostName, loc.FriendlyPath, loc.Path, err)
		}
		if !matches {
			return fmt.Errorf("refusing to remove duplicates because keeper is missing or changed since it was hashed: %s:%s/%s", loc.HostName, loc.FriendlyPath, loc.Path)
		}
	}
	return nil
}

func groupFileMatchesRecordedSize(ctx context.Context, loc FileLocation) (bool, error) {
	state, err := groupFileStateOnHost(ctx, loc.Hostname, filepath.Join(loc.RootFolder, loc.Path))
	if err != nil {
		if errors.Is(err, errGroupFileMissing) {
			return false, nil
		}
		return false, err
	}
	return state.Size == loc.Size, nil
}

func removeGroupFile(ctx context.Context, loc FileLocation) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	unchanged, err := groupFileUnchanged(ctx, loc)
	if err != nil {
		return err
	}
	if !unchanged {
		return fmt.Errorf("file is missing or its content changed since it was hashed")
	}
	fullPath := filepath.Join(loc.RootFolder, loc.Path)
	localHost, err := os.Hostname()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return err
	}
	if strings.EqualFold(localHost, loc.Hostname) {
		info, err := os.Stat(fullPath)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != loc.Size {
			return fmt.Errorf("file is missing or its size changed")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Remove(fullPath); err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return err
		}
		return nil
	}

	quotedPath := shellEscape(fullPath)
	command := fmt.Sprintf("rm -- %s", quotedPath)
	cmd := exec.CommandContext(ctx, "ssh", loc.Hostname, command)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("remote remove failed: %v %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// formatMaxCopies formats the max copies value
func formatMaxCopies(maxCopies *int) string {
	if maxCopies == nil {
		return "unlimited"
	}
	return fmt.Sprintf("%d", *maxCopies)
}
