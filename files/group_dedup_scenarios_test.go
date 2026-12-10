package files

import (
	"bytes"
	"context"
	"database/sql/driver"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

type scenarioGroupMember struct {
	HostName     string
	Hostname     string
	FriendlyPath string
	RootFolder   string
	Priority     int
	FileCount    int64
}

type scenarioFileCopy struct {
	Path       string
	Hostname   string
	RootFolder string
}

// expectGroupDedupeSetup mocks the group, member, and host lookups that every
// dedupe-group run performs before it queries for duplicates.
func expectGroupDedupeSetup(mock sqlmock.Sqlmock, groupName string, minCopies int, members []scenarioGroupMember) {
	groupRows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "name", "description", "min_copies", "max_copies", "created_at"}).
			AddRow(1, groupName, "Family files", minCopies, nil, time.Now())
	}
	// Once for the copy limits, once while resolving members.
	mock.ExpectQuery("FROM path_groups WHERE name = \\$1").WithArgs(groupName).WillReturnRows(groupRows())
	mock.ExpectQuery("FROM path_groups WHERE name = \\$1").WithArgs(groupName).WillReturnRows(groupRows())

	memberRows := sqlmock.NewRows([]string{"id", "group_id", "host_name", "friendly_path", "priority"})
	for i, member := range members {
		memberRows.AddRow(i+1, 1, member.HostName, member.FriendlyPath, member.Priority)
	}
	mock.ExpectQuery("FROM path_group_members pgm").WithArgs(groupName).WillReturnRows(memberRows)

	for i, member := range members {
		settings := fmt.Sprintf(`{"paths": {%q: %q}}`, member.FriendlyPath, member.RootFolder)
		mock.ExpectQuery("FROM hosts WHERE name = \\$1").
			WithArgs(member.HostName).
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "hostname", "ip", "root_path", "settings", "created_at"}).
				AddRow(i+1, member.HostName, member.Hostname, "", "", []byte(settings), time.Now()))
	}

	// Indexed file counts break ties when the relative path for a new copy is chosen.
	for _, member := range members {
		mock.ExpectQuery("SELECT COUNT\\(\\*\\)\\s+FROM files").
			WithArgs(member.Hostname, member.RootFolder).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(member.FileCount))
	}
}

// expectGroupDedupeDuplicates mocks the duplicate candidate query and the
// follow-up query that loads every location of that hash.
func expectGroupDedupeDuplicates(mock sqlmock.Sqlmock, members []scenarioGroupMember, hash string, size int64, copies []scenarioFileCopy) {
	scopeArgs := make([]driver.Value, 0, len(members)*2)
	for _, member := range members {
		scopeArgs = append(scopeArgs, member.Hostname, member.RootFolder)
	}
	mock.ExpectQuery("HAVING COUNT\\(\\*\\) > 1\\s+ORDER BY CASE WHEN COUNT\\(updated_at\\) < COUNT\\(\\*\\) THEN 0 ELSE 1 END,\\s+MIN\\(updated_at\\) ASC NULLS FIRST, total_size DESC, hash, size").
		WithArgs(scopeArgs...).
		WillReturnRows(sqlmock.NewRows([]string{"hash", "size", "count", "total_size"}).
			AddRow(hash, size, len(copies), size*int64(len(copies))))

	locationRows := sqlmock.NewRows([]string{"hash", "path", "hostname", "root_folder", "size", "last_hashed_at"})
	for _, file := range copies {
		// Copies are treated as hashed just now, so the keeper check trusts the
		// file timestamps instead of re-reading the content.
		locationRows.AddRow(hash, file.Path, file.Hostname, file.RootFolder, size, time.Now())
	}
	mock.ExpectQuery("WHERE f.hash = \\$1").
		WithArgs(hash, size).
		WillReturnRows(locationRows)
}

// A successful run refreshes traversal timestamps even when the copies are
// already balanced and no filesystem or hash data changes are needed.
func TestDedupeGroupTouchesBalancedHashWithoutFileChanges(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	localHost, err := os.Hostname()
	if err != nil {
		t.Fatalf("hostname: %v", err)
	}
	localRoot := t.TempDir()
	const (
		hash = "balanced-hash"
		size = int64(5)
	)
	if err := os.WriteFile(filepath.Join(localRoot, "same.bin"), []byte("12345"), 0644); err != nil {
		t.Fatalf("write local keeper: %v", err)
	}

	members := []scenarioGroupMember{
		{HostName: "Local", Hostname: localHost, FriendlyPath: "Data", RootFolder: localRoot, Priority: 100, FileCount: 1},
		{HostName: "Remote", Hostname: "remote.example", FriendlyPath: "Backup", RootFolder: "/remote/backup", Priority: 100, FileCount: 1},
	}
	expectGroupDedupeSetup(mock, "balanced", 2, members)
	expectGroupDedupeDuplicates(mock, members, hash, size, []scenarioFileCopy{
		{Path: "same.bin", Hostname: localHost, RootFolder: localRoot},
		{Path: "same.bin", Hostname: "remote.example", RootFolder: "/remote/backup"},
	})
	mock.ExpectExec(`(?s)UPDATE files SET updated_at = NOW\(\) WHERE hash = \$1 AND size = \$2 AND \(`).
		WithArgs(hash, size, localHost, localRoot, "remote.example", "/remote/backup").
		WillReturnResult(sqlmock.NewResult(0, 2))

	stubDir := t.TempDir()
	// The remote keeper answers the size and mtime probe used by the keeper check.
	writeStub(t, stubDir, "ssh", "#!/bin/sh\nprintf '5 1700000000\\n'\n")
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := DeduplicateByGroup(context.Background(), database, GroupDedupeOptions{
		GroupName:   "balanced",
		BalanceMode: "priority",
	}); err != nil {
		t.Fatalf("DeduplicateByGroup: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = writer
	run()
	_ = writer.Close()
	os.Stdout = original
	defer reader.Close()

	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatalf("read captured output: %v", err)
	}
	return output.String()
}

func requireContains(t *testing.T, output string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(output, want) {
			t.Fatalf("output is missing %q:\n%s", want, output)
		}
	}
}

func familyScenarioMembers() []scenarioGroupMember {
	return []scenarioGroupMember{
		{HostName: "Brain", Hostname: "brain", FriendlyPath: "Personal", RootFolder: "/brain/personal", Priority: 100, FileCount: 900},
		{HostName: "PI4", Hostname: "pi4", FriendlyPath: "BKP_Media", RootFolder: "/pi4/bkp", Priority: 100, FileCount: 500},
		{HostName: "Pinky", Hostname: "pinky", FriendlyPath: "Personal", RootFolder: "/pinky/personal", Priority: 100, FileCount: 100},
	}
}

// A file with copies on only two of the group's three hosts is copied to the
// third host, keeping one copy per host and removing every other copy.
func TestDedupeGroupPlansOneCopyPerHostAcrossThreeHosts(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	const (
		hash = "79f2c7fdd4672fdfd5b3c581daa64800c84351bf95c3e4dbb866c47730c0ce5a"
		size = int64(29951662080)
	)
	members := familyScenarioMembers()

	expectGroupDedupeSetup(mock, "family", 3, members)
	expectGroupDedupeDuplicates(mock, members, hash, size, []scenarioFileCopy{
		{Path: "PINKY/brain2/i00025.avi", Hostname: "brain", RootFolder: "/brain/personal"},
		{Path: "i/precover3/i00025.avi", Hostname: "brain", RootFolder: "/brain/personal"},
		{Path: "pinky2/recover/i00025.avi", Hostname: "brain", RootFolder: "/brain/personal"},
		{Path: "pinky2/recover/i00025.avi", Hostname: "pi4", RootFolder: "/pi4/bkp"},
	})

	var runErr error
	output := captureStdout(t, func() {
		runErr = DeduplicateByGroup(context.Background(), database, GroupDedupeOptions{
			GroupName:   "family",
			BalanceMode: "priority",
			DryRun:      true,
		})
	})
	if runErr != nil {
		t.Fatalf("DeduplicateByGroup: %v", runErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}

	requireContains(t, output,
		"Target: 3 copies, one per host across 3 hosts",
		"Keeping 2 copies:",
		"- Brain:Personal/PINKY/brain2/i00025.avi",
		"- PI4:BKP_Media/pinky2/recover/i00025.avi",
		"Would create 1 missing copies:",
		// The new copy uses the relative path that already has the most copies,
		// sourced from a copy this run keeps, exactly as mirror-group would.
		"- PI4:BKP_Media/pinky2/recover/i00025.avi -> Pinky:Personal/pinky2/recover/i00025.avi",
		"Would remove 2 copies:",
		"- Brain:Personal/i/precover3/i00025.avi",
		"- Brain:Personal/pinky2/recover/i00025.avi",
		fmt.Sprintf("Dry run: Would create 1 copies (%s), remove 2 files (%s), net %s freed",
			formatBytes(size), formatBytes(2*size), formatBytes(size)),
	)
	if strings.Contains(output, "Would remove 2 copies:\n  - PI4") {
		t.Fatalf("the only PI4 copy must be kept:\n%s", output)
	}
}

// Copies stacked on a single host are trimmed to one, with the rest of the group
// filled in from that copy.
func TestDedupeGroupReplicatesWhenEveryCopyIsOnOneHost(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	const (
		hash = "7a7767089feb1ed99551fae29836ab68a54d0d00b89e3237101117d9da745cad"
		size = int64(18500311040)
	)
	members := familyScenarioMembers()

	expectGroupDedupeSetup(mock, "family", 3, members)
	expectGroupDedupeDuplicates(mock, members, hash, size, []scenarioFileCopy{
		{Path: "archive/i00026.mov", Hostname: "brain", RootFolder: "/brain/personal"},
		{Path: "zfs_fast/i00026.mov", Hostname: "brain", RootFolder: "/brain/personal"},
	})

	var runErr error
	output := captureStdout(t, func() {
		runErr = DeduplicateByGroup(context.Background(), database, GroupDedupeOptions{
			GroupName:   "family",
			BalanceMode: "priority",
			DryRun:      true,
		})
	})
	if runErr != nil {
		t.Fatalf("DeduplicateByGroup: %v", runErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}

	requireContains(t, output,
		"Keeping 1 copies:",
		"- Brain:Personal/archive/i00026.mov",
		"Would create 2 missing copies:",
		"-> PI4:BKP_Media/archive/i00026.mov",
		"-> Pinky:Personal/archive/i00026.mov",
		"Would remove 1 copies:",
		"- Brain:Personal/zfs_fast/i00026.mov",
		// Two new copies cost more space than the single removal reclaims.
		fmt.Sprintf("Dry run: Would create 2 copies (%s), remove 1 files (%s), net %s added",
			formatBytes(2*size), formatBytes(size), formatBytes(size)),
	)
}
