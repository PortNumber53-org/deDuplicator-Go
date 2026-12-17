package files

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"deduplicator/db"
	"deduplicator/logging"
)

// GroupMirrorOptions controls group-aware mirroring.
type GroupMirrorOptions struct {
	GroupName string
	DryRun    bool
}

// groupMember is one member path of a path group resolved to a concrete host
// and root folder. It is shared by mirror-group and dedupe-group; FileCount is
// only populated for mirroring.
type groupMember struct {
	Index        int
	HostName     string
	Hostname     string
	FriendlyPath string
	RootFolder   string
	Priority     int
	FileCount    int64
}

type groupMirrorLocation struct {
	Hash        string
	Path        string
	Size        int64
	MemberIndex int
	UpdatedAt   sql.NullTime
}

type groupMirrorTask struct {
	Hash      string
	Size      int64
	RelPath   string
	Source    groupMirrorLocation
	SrcMember groupMember
	DstMember groupMember
}

type groupMirrorConflict struct {
	Hash   string
	Path   string
	Member groupMember
	Reason string
}

// MirrorGroup mirrors every hash in a path group to every member path.
func MirrorGroup(ctx context.Context, database *sql.DB, opts GroupMirrorOptions) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	groupName := strings.TrimSpace(opts.GroupName)
	if groupName == "" {
		return fmt.Errorf("mirror-group requires a group name")
	}

	members, err := resolveGroupMirrorMembers(ctx, database, groupName)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return err
	}
	if len(members) < 2 {
		return fmt.Errorf("path group '%s' needs at least 2 member paths to mirror", groupName)
	}

	hashLocations, memberPathHashes, err := loadGroupMirrorHashes(ctx, database, members)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return err
	}
	if len(hashLocations) == 0 {
		fmt.Printf("No hashed files found in group '%s'.\n", groupName)
		return nil
	}

	tasks, conflicts := planGroupMirrorTasks(hashLocations, members, memberPathHashes)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	fmt.Printf("Mirroring group '%s' across %d paths (target copies per hash: %d)\n", groupName, len(members), len(members))
	fmt.Printf("Found %d unique hashes; %d missing copies to create\n", len(hashLocations), len(tasks))
	if opts.DryRun {
		printGroupMirrorTasks(ctx, "Would copy", tasks)
		printGroupMirrorConflicts(ctx, conflicts)
		return nil
	}

	localHost, _ := os.Hostname()
	localHost = strings.ToLower(localHost)
	copied := 0
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		conflictRoot, conflictHash, conflictsWithOtherRoot, err := groupMirrorIndexedPathConflict(ctx, database, task)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   task.Hash,
				Path:   task.RelPath,
				Member: task.DstMember,
				Reason: err.Error(),
			})
			continue
		}
		if conflictsWithOtherRoot {
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   task.Hash,
				Path:   task.RelPath,
				Member: task.DstMember,
				Reason: fmt.Sprintf("destination path is already indexed under root_folder %s with hash %s", conflictRoot, conflictHash),
			})
			continue
		}

		dstAbs := filepath.Join(task.DstMember.RootFolder, task.RelPath)
		exists, err := groupMirrorFileExists(ctx, localHost, task.DstMember, dstAbs)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   task.Hash,
				Path:   task.RelPath,
				Member: task.DstMember,
				Reason: err.Error(),
			})
			continue
		}
		if exists {
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   task.Hash,
				Path:   task.RelPath,
				Member: task.DstMember,
				Reason: "destination file exists on disk but is not indexed with this hash",
			})
			continue
		}

		if err := ensureGroupMirrorParentDir(ctx, localHost, task.DstMember, dstAbs); err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   task.Hash,
				Path:   task.RelPath,
				Member: task.DstMember,
				Reason: err.Error(),
			})
			continue
		}

		if err := copyGroupMirrorFile(ctx, localHost, task); err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   task.Hash,
				Path:   task.RelPath,
				Member: task.DstMember,
				Reason: err.Error(),
			})
			continue
		}

		if err := recordGroupMirrorCopy(ctx, database, task); err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   task.Hash,
				Path:   task.RelPath,
				Member: task.DstMember,
				Reason: err.Error(),
			})
			continue
		}

		copied++
		fmt.Printf("Copied %s -> %s: %s\n", groupMirrorMemberLabel(task.SrcMember), groupMirrorMemberLabel(task.DstMember), task.RelPath)
	}

	// A traversal is useful even when every copy was already in place. Touch
	// every hash that was considered so the next run can prioritize files that
	// have never been visited or have gone the longest without a visit.
	if err := touchGroupHashes(ctx, database, orderedGroupMirrorHashes(hashLocations), members); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("error updating traversal timestamps: %v", err)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	fmt.Printf("\nMirror-group summary: copied %d files", copied)
	if len(conflicts) > 0 {
		fmt.Printf(", %d conflicts/skips", len(conflicts))
	}
	fmt.Println()
	printGroupMirrorConflicts(ctx, conflicts)
	return nil
}

// touchGroupHashes updates traversal timestamps for all considered hashes using
// batched UPDATE statements instead of one query per hash.
func touchGroupHashes(ctx context.Context, database *sql.DB, hashes []string, members []groupMember) error {
	if len(hashes) == 0 {
		return nil
	}
	if len(hashes) == 1 {
		return touchGroupHash(ctx, database, hashes[0], nil, members)
	}

	// Keep each statement well below PostgreSQL's bind-parameter limit.
	const maxHashesPerStatement = 1000
	var query strings.Builder
	for start := 0; start < len(hashes); start += maxHashesPerStatement {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + maxHashesPerStatement
		if end > len(hashes) {
			end = len(hashes)
		}
		batch := hashes[start:end]

		query.Reset()
		query.WriteString("UPDATE files SET updated_at = NOW() WHERE hash IN (")
		args := make([]interface{}, 0, len(batch)+len(members)*2)
		argCount := 0
		for i, hash := range batch {
			if i > 0 {
				query.WriteString(", ")
			}
			argCount++
			fmt.Fprintf(&query, "$%d", argCount)
			args = append(args, hash)
		}

		query.WriteString(") AND (")
		for i, member := range members {
			if i > 0 {
				query.WriteString(" OR ")
			}
			fmt.Fprintf(&query, "(LOWER(hostname) = LOWER($%d) AND root_folder = $%d)", argCount+1, argCount+2)
			args = append(args, member.Hostname, member.RootFolder)
			argCount += 2
		}
		query.WriteString(")")

		if _, err := database.ExecContext(ctx, query.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// resolveGroupMembers resolves every member path of a group to a concrete host
// and root folder, in group priority order. It is shared by mirror-group and
// dedupe-group; only mirroring needs the per-member file counts.
func resolveGroupMembers(database *sql.DB, groupName string) ([]groupMember, error) {
	return resolveGroupMembersContext(context.Background(), database, groupName)
}

func resolveGroupMembersContext(ctx context.Context, database *sql.DB, groupName string) ([]groupMember, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := db.GetPathGroupContext(ctx, database, groupName); err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("error getting path group: %v", err)
	}

	groupMembers, err := db.ListGroupMembersContext(ctx, database, groupName)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("error listing group members: %v", err)
	}

	members := make([]groupMember, 0, len(groupMembers))
	for i, member := range groupMembers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		host, err := db.GetHostContext(ctx, database, member.HostName)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("error getting host '%s': %v", member.HostName, err)
		}
		paths, err := host.GetPaths()
		if err != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("error decoding paths for host '%s': %v", member.HostName, err)
		}
		rootFolder, ok := paths[member.FriendlyPath]
		if !ok {
			return nil, fmt.Errorf("friendly path '%s' not found on host '%s'", member.FriendlyPath, member.HostName)
		}

		members = append(members, groupMember{
			Index:        i,
			HostName:     member.HostName,
			Hostname:     host.Hostname,
			FriendlyPath: member.FriendlyPath,
			RootFolder:   rootFolder,
			Priority:     member.Priority,
		})
	}

	return members, nil
}

func resolveGroupMirrorMembers(ctx context.Context, database *sql.DB, groupName string) ([]groupMember, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	members, err := resolveGroupMembersContext(ctx, database, groupName)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, err
	}

	for i := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		members[i].FileCount, err = countGroupMirrorMemberFiles(ctx, database, members[i])
		if err != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, err
		}
	}

	return members, nil
}

func countGroupMirrorMemberFiles(ctx context.Context, database *sql.DB, member groupMember) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var count int64
	err := database.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM files
		WHERE LOWER(hostname) = LOWER($1)
		AND root_folder = $2
	`, member.Hostname, member.RootFolder).Scan(&count)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("error counting files for %s: %v", groupMirrorMemberLabel(member), err)
	}
	return count, nil
}

func loadGroupMirrorHashes(ctx context.Context, database *sql.DB, members []groupMember) (map[string][]groupMirrorLocation, map[int]map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	hashLocations := make(map[string][]groupMirrorLocation)
	memberPathHashes := make(map[int]map[string]string, len(members))

	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		memberPathHashes[member.Index] = make(map[string]string)
		rows, err := database.QueryContext(ctx, `
			SELECT path, hash, size, updated_at
			FROM files
			WHERE LOWER(hostname) = LOWER($1)
			AND root_folder = $2
			AND hash IS NOT NULL
			AND hash NOT IN ('TIMEOUT_ERROR', 'HASH_ERROR')
			AND size IS NOT NULL
			ORDER BY updated_at ASC NULLS FIRST, hash, path
		`, member.Hostname, member.RootFolder)
		if err != nil {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			return nil, nil, fmt.Errorf("error loading files for %s: %v", groupMirrorMemberLabel(member), err)
		}

		for rows.Next() {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			var path, hash string
			var size int64
			var updatedAt sql.NullTime
			if err := rows.Scan(&path, &hash, &size, &updatedAt); err != nil {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				rows.Close()
				return nil, nil, fmt.Errorf("error scanning files for %s: %v", groupMirrorMemberLabel(member), err)
			}
			memberPathHashes[member.Index][path] = hash
			hashLocations[hash] = append(hashLocations[hash], groupMirrorLocation{
				Hash:        hash,
				Path:        path,
				Size:        size,
				MemberIndex: member.Index,
				UpdatedAt:   updatedAt,
			})
		}
		if err := rows.Err(); err != nil {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			rows.Close()
			return nil, nil, fmt.Errorf("error iterating files for %s: %v", groupMirrorMemberLabel(member), err)
		}
		rows.Close()
	}

	return hashLocations, memberPathHashes, nil
}

func planGroupMirrorTasks(hashLocations map[string][]groupMirrorLocation, members []groupMember, memberPathHashes map[int]map[string]string) ([]groupMirrorTask, []groupMirrorConflict) {
	var tasks []groupMirrorTask
	var conflicts []groupMirrorConflict
	plannedDestPaths := make(map[int]map[string]string, len(members))
	hashes := orderedGroupMirrorHashes(hashLocations)

	for _, hash := range hashes {
		locations := hashLocations[hash]
		size, ok := groupMirrorCommonSize(locations)
		if !ok {
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   hash,
				Reason: "same hash has conflicting sizes",
			})
			continue
		}

		relPath, ok := chooseGroupMirrorPath(locations, members)
		if !ok {
			continue
		}
		cleanRelPath, err := cleanGroupMirrorRelPath(relPath)
		if err != nil {
			conflicts = append(conflicts, groupMirrorConflict{
				Hash:   hash,
				Path:   relPath,
				Reason: err.Error(),
			})
			continue
		}
		source, ok := chooseGroupMirrorSource(locations, members, relPath)
		if !ok {
			continue
		}

		present := make(map[int]struct{}, len(locations))
		for _, loc := range locations {
			present[loc.MemberIndex] = struct{}{}
		}

		for _, member := range members {
			if _, ok := present[member.Index]; ok {
				continue
			}

			if existingHash, ok := memberPathHashes[member.Index][cleanRelPath]; ok && existingHash != hash {
				conflicts = append(conflicts, groupMirrorConflict{
					Hash:   hash,
					Path:   cleanRelPath,
					Member: member,
					Reason: fmt.Sprintf("destination path is already indexed with different hash %s", existingHash),
				})
				continue
			}

			if plannedDestPaths[member.Index] == nil {
				plannedDestPaths[member.Index] = make(map[string]string)
			}
			if plannedHash, ok := plannedDestPaths[member.Index][cleanRelPath]; ok && plannedHash != hash {
				conflicts = append(conflicts, groupMirrorConflict{
					Hash:   hash,
					Path:   cleanRelPath,
					Member: member,
					Reason: fmt.Sprintf("destination path is already planned for different hash %s", plannedHash),
				})
				continue
			}
			plannedDestPaths[member.Index][cleanRelPath] = hash

			tasks = append(tasks, groupMirrorTask{
				Hash:      hash,
				Size:      size,
				RelPath:   cleanRelPath,
				Source:    source,
				SrcMember: members[source.MemberIndex],
				DstMember: member,
			})
		}
	}

	return tasks, conflicts
}

// orderedGroupMirrorHashes puts hashes containing an unvisited file first,
// followed by the hash whose oldest file was visited least recently. Stable
// hash ordering makes ties deterministic.
func orderedGroupMirrorHashes(hashLocations map[string][]groupMirrorLocation) []string {
	type hashAge struct {
		hash      string
		updatedAt sql.NullTime
	}

	ages := make([]hashAge, 0, len(hashLocations))
	for hash, locations := range hashLocations {
		age := hashAge{hash: hash}
		for _, loc := range locations {
			if !loc.UpdatedAt.Valid {
				age.updatedAt = sql.NullTime{}
				break
			}
			if !age.updatedAt.Valid || loc.UpdatedAt.Time.Before(age.updatedAt.Time) {
				age.updatedAt = loc.UpdatedAt
			}
		}
		ages = append(ages, age)
	}

	sort.Slice(ages, func(i, j int) bool {
		if ages[i].updatedAt.Valid != ages[j].updatedAt.Valid {
			return !ages[i].updatedAt.Valid
		}
		if ages[i].updatedAt.Valid && !ages[i].updatedAt.Time.Equal(ages[j].updatedAt.Time) {
			return ages[i].updatedAt.Time.Before(ages[j].updatedAt.Time)
		}
		return ages[i].hash < ages[j].hash
	})

	hashes := make([]string, len(ages))
	for i, age := range ages {
		hashes[i] = age.hash
	}
	return hashes
}

func groupMirrorCommonSize(locations []groupMirrorLocation) (int64, bool) {
	if len(locations) == 0 {
		return 0, false
	}
	size := locations[0].Size
	for _, loc := range locations[1:] {
		if loc.Size != size {
			return 0, false
		}
	}
	return size, true
}

func chooseGroupMirrorPath(locations []groupMirrorLocation, members []groupMember) (string, bool) {
	if len(locations) == 0 {
		return "", false
	}

	type pathCandidate struct {
		Path                string
		Copies              int
		BestMemberFileCount int64
		BestMemberLabel     string
	}

	candidatesByPath := make(map[string]*pathCandidate)
	for _, loc := range locations {
		member := members[loc.MemberIndex]
		candidate := candidatesByPath[loc.Path]
		if candidate == nil {
			candidate = &pathCandidate{Path: loc.Path, BestMemberLabel: groupMirrorMemberLabel(member)}
			candidatesByPath[loc.Path] = candidate
		}
		candidate.Copies++
		label := groupMirrorMemberLabel(member)
		if member.FileCount > candidate.BestMemberFileCount ||
			(member.FileCount == candidate.BestMemberFileCount && label < candidate.BestMemberLabel) {
			candidate.BestMemberFileCount = member.FileCount
			candidate.BestMemberLabel = label
		}
	}

	candidates := make([]pathCandidate, 0, len(candidatesByPath))
	for _, candidate := range candidatesByPath {
		candidates = append(candidates, *candidate)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Copies != candidates[j].Copies {
			return candidates[i].Copies > candidates[j].Copies
		}
		if candidates[i].BestMemberFileCount != candidates[j].BestMemberFileCount {
			return candidates[i].BestMemberFileCount > candidates[j].BestMemberFileCount
		}
		return candidates[i].Path < candidates[j].Path
	})

	return candidates[0].Path, true
}

func chooseGroupMirrorSource(locations []groupMirrorLocation, members []groupMember, relPath string) (groupMirrorLocation, bool) {
	var candidates []groupMirrorLocation
	for _, loc := range locations {
		if loc.Path == relPath {
			candidates = append(candidates, loc)
		}
	}
	if len(candidates) == 0 {
		candidates = append(candidates, locations...)
	}
	if len(candidates) == 0 {
		return groupMirrorLocation{}, false
	}
	sort.Slice(candidates, func(i, j int) bool {
		left := members[candidates[i].MemberIndex]
		right := members[candidates[j].MemberIndex]
		if left.FileCount != right.FileCount {
			return left.FileCount > right.FileCount
		}
		return groupMirrorMemberLabel(left) < groupMirrorMemberLabel(right)
	})
	return candidates[0], true
}

func cleanGroupMirrorRelPath(relPath string) (string, error) {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return "", fmt.Errorf("empty relative path")
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe relative path")
	}
	return cleaned, nil
}

func groupMirrorFileExists(ctx context.Context, localHost string, member groupMember, absPath string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if groupMirrorIsLocal(localHost, member) {
		_, err := os.Stat(absPath)
		if err == nil {
			return true, nil
		}
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("error checking destination file: %v", err)
	}

	cmd := exec.CommandContext(ctx, "ssh", member.Hostname, "test -e "+shellEscape(absPath))
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("ssh destination check failed: %v", err)
}

func ensureGroupMirrorParentDir(ctx context.Context, localHost string, member groupMember, absPath string) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	parentDir := filepath.Dir(absPath)
	if groupMirrorIsLocal(localHost, member) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.MkdirAll(parentDir, 0755); err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("mkdir failed: %v", err)
		}
		return nil
	}

	cmd := exec.CommandContext(ctx, "ssh", member.Hostname, "mkdir -p "+shellEscape(parentDir))
	output, err := cmd.CombinedOutput()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("remote mkdir failed: %v %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func copyGroupMirrorFile(ctx context.Context, localHost string, task groupMirrorTask) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	srcAbs := filepath.Join(task.SrcMember.RootFolder, task.RelPath)
	dstAbs := filepath.Join(task.DstMember.RootFolder, task.RelPath)

	srcEndpoint := groupMirrorRsyncEndpoint(localHost, task.SrcMember, srcAbs)
	dstEndpoint := groupMirrorRsyncEndpoint(localHost, task.DstMember, dstAbs)
	srcLocal := groupMirrorIsLocal(localHost, task.SrcMember)
	dstLocal := groupMirrorIsLocal(localHost, task.DstMember)

	if srcLocal || dstLocal {
		return runGroupMirrorRsync(ctx, srcEndpoint, dstEndpoint)
	}

	tmpFile, err := os.CreateTemp("", "deduplicator-mirror-*")
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("creating temporary transfer file failed: %v", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		_ = os.Remove(tmpPath)
		return fmt.Errorf("closing temporary transfer file failed: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer os.Remove(tmpPath)

	if err := runGroupMirrorRsync(ctx, srcEndpoint, tmpPath); err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return err
	}
	return runGroupMirrorRsync(ctx, tmpPath, dstEndpoint)
}

func runGroupMirrorRsync(ctx context.Context, source, destination string) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	// -s (--secluded-args/--protect-args) sends remote paths to the far side
	// verbatim instead of through a remote shell, so paths need no quoting and
	// spaces or glob characters in them stay intact.
	cmd := exec.CommandContext(ctx, "rsync", "-a", "-s", source, destination)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("rsync failed: %v %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func groupMirrorIndexedPathConflict(ctx context.Context, database *sql.DB, task groupMirrorTask) (string, string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", "", false, err
	}
	var rootFolder, hash sql.NullString
	err := database.QueryRowContext(ctx, `
		SELECT root_folder, hash
		FROM files
		WHERE LOWER(hostname) = LOWER($1)
		AND path = $2
		AND COALESCE(root_folder, '') <> $3
		LIMIT 1
	`, task.DstMember.Hostname, task.RelPath, task.DstMember.RootFolder).Scan(&rootFolder, &hash)
	if err == sql.ErrNoRows {
		return "", "", false, nil
	}
	if err != nil {
		if err := ctx.Err(); err != nil {
			return "", "", false, err
		}
		return "", "", false, fmt.Errorf("error checking indexed path conflicts: %v", err)
	}
	return rootFolder.String, hash.String, true, nil
}

func recordGroupMirrorCopy(ctx context.Context, database *sql.DB, task groupMirrorTask) (resultErr error) {
	defer cancellationResult(ctx, &resultErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	result, err := database.ExecContext(ctx, `
		INSERT INTO files (path, hostname, size, hash, root_folder, last_hashed_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW(), NOW())
		ON CONFLICT (path, hostname)
		DO UPDATE SET
			size = EXCLUDED.size,
			hash = EXCLUDED.hash,
			root_folder = EXCLUDED.root_folder,
			last_hashed_at = EXCLUDED.last_hashed_at,
			updated_at = EXCLUDED.updated_at
		WHERE COALESCE(files.root_folder, '') = COALESCE(EXCLUDED.root_folder, '')
	`, task.RelPath, task.DstMember.Hostname, task.Size, task.Hash, task.DstMember.RootFolder)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error recording mirrored file: %v", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("error checking mirrored file insert result: %v", err)
	}
	if rowsAffected == 0 {
		return fmt.Errorf("destination path is already indexed under a different root_folder")
	}
	return nil
}

// groupMirrorRsyncEndpoint builds an rsync path. Remote paths are passed
// unquoted: runGroupMirrorRsync uses -s, so rsync hands the path to the remote
// rsync directly and a shell never sees it. Quoting here would be taken as part
// of the file name and turn an absolute path into one relative to the home
// directory.
func groupMirrorRsyncEndpoint(localHost string, member groupMember, absPath string) string {
	if groupMirrorIsLocal(localHost, member) {
		return absPath
	}
	return member.Hostname + ":" + absPath
}

func groupMirrorIsLocal(localHost string, member groupMember) bool {
	return strings.EqualFold(localHost, member.Hostname)
}

func groupMirrorMemberLabel(member groupMember) string {
	return fmt.Sprintf("%s:%s", member.HostName, member.FriendlyPath)
}

func printGroupMirrorTasks(ctx context.Context, prefix string, tasks []groupMirrorTask) {
	if len(tasks) == 0 {
		return
	}
	fmt.Printf("\n%s %d files:\n", prefix, len(tasks))
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		fmt.Printf("  %s -> %s: %s (%s)\n",
			groupMirrorMemberLabel(task.SrcMember),
			groupMirrorMemberLabel(task.DstMember),
			task.RelPath,
			task.Hash,
		)
	}
}

func printGroupMirrorConflicts(ctx context.Context, conflicts []groupMirrorConflict) {
	if len(conflicts) == 0 {
		return
	}
	fmt.Printf("\nConflicts/skips:\n")
	for _, conflict := range conflicts {
		if ctx.Err() != nil {
			return
		}
		member := ""
		if conflict.Member.HostName != "" {
			member = " " + groupMirrorMemberLabel(conflict.Member)
		}
		path := ""
		if conflict.Path != "" {
			path = " " + conflict.Path
		}
		fmt.Printf("  %s%s%s: %s\n", conflict.Hash, member, path, conflict.Reason)
		logging.ErrorLogger.Printf("mirror-group conflict hash=%s member=%s path=%s reason=%s",
			conflict.Hash,
			groupMirrorMemberLabel(conflict.Member),
			conflict.Path,
			conflict.Reason,
		)
	}
}
