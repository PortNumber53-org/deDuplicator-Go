package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// readToolLog returns the calls recorded by a stubbed ssh or rsync binary.
func readToolLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatalf("read tool log %s: %v", path, err)
	}
	return string(data)
}

// recordingRsyncStub records the four arguments of each rsync call and succeeds
// without copying anything.
const recordingRsyncStub = `#!/bin/sh
printf '%s|%s|%s|%s\n' "$1" "$2" "$3" "$4" >> "$RSYNC_LOG"
exit 0
`

// installToolStubs puts stub ssh and rsync binaries first on PATH and returns
// the files they record their calls in.
func installToolStubs(t *testing.T, sshScript, rsyncScript string) (sshLog, rsyncLog string) {
	t.Helper()
	stubDir := t.TempDir()
	sshLog = filepath.Join(stubDir, "ssh.log")
	rsyncLog = filepath.Join(stubDir, "rsync.log")
	t.Setenv("SSH_LOG", sshLog)
	t.Setenv("RSYNC_LOG", rsyncLog)
	writeStub(t, stubDir, "ssh", sshScript)
	writeStub(t, stubDir, "rsync", rsyncScript)
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return sshLog, rsyncLog
}

// assertRemoteRelay checks that a copy between two remote hosts goes through a
// temporary file: one pull from the source, then one push to the destination.
func assertRemoteRelay(t *testing.T, rsyncLog, wantSource, wantDestination string) {
	t.Helper()
	relay := strings.Split(strings.TrimSpace(readToolLog(t, rsyncLog)), "\n")
	if len(relay) != 2 {
		t.Fatalf("rsync calls = %d, want 2 for a remote-to-remote copy:\n%s", len(relay), strings.Join(relay, "\n"))
	}
	pull := strings.Split(relay[0], "|")
	push := strings.Split(relay[1], "|")
	if len(pull) != 4 || len(push) != 4 {
		t.Fatalf("unexpected rsync call shape:\n%s", strings.Join(relay, "\n"))
	}
	if pull[0] != "-a" || pull[1] != "-s" || pull[2] != wantSource {
		t.Fatalf("pull call = %q, want %s pulled to a temporary file", pull, wantSource)
	}
	if !strings.Contains(pull[3], "deduplicator-mirror-") {
		t.Fatalf("pull destination = %q, want a temporary transfer file", pull[3])
	}
	if push[2] != pull[3] || push[3] != wantDestination {
		t.Fatalf("push call = %q, want the same temporary file pushed to %s", push, wantDestination)
	}
}

// The size and modification time of a remote file are read with a single ssh
// call, and its content hash with a second one.
func TestRemoteFileStateAndHashReadOverSSH(t *testing.T) {
	stubDir := t.TempDir()
	sshLog := filepath.Join(stubDir, "ssh.log")
	t.Setenv("SSH_LOG", sshLog)
	writeStub(t, stubDir, "ssh", `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -f*) printf '9 1700000000\n' ;;
  *) printf 'ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789  /remote/file.bin\n' ;;
esac
`)
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	state, err := groupFileStateOnHost(context.Background(), "backup.example", "/remote/file.bin")
	if err != nil {
		t.Fatalf("groupFileStateOnHost: %v", err)
	}
	if state.Size != 9 {
		t.Fatalf("remote size = %d, want 9", state.Size)
	}
	if !state.ModTime.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("remote modification time = %s, want %s", state.ModTime, time.Unix(1700000000, 0))
	}

	hash, err := groupFileHashOnHost(context.Background(), "backup.example", "/remote/file.bin")
	if err != nil {
		t.Fatalf("groupFileHashOnHost: %v", err)
	}
	if want := strings.Repeat("abcdef0123456789", 4); hash != want {
		t.Fatalf("remote hash = %s, want %s", hash, want)
	}

	calls := readToolLog(t, sshLog)
	requireContains(t, calls,
		"backup.example test -f '/remote/file.bin' && stat -c '%s %Y' -- '/remote/file.bin'",
		"backup.example if command -v sha256sum",
	)
}

// A remote file that is gone reports the missing-file error, not a generic
// command failure, so callers can tell the two cases apart.
func TestRemoteFileStateReportsMissingFile(t *testing.T) {
	stubDir := t.TempDir()
	t.Setenv("SSH_LOG", filepath.Join(stubDir, "ssh.log"))
	writeStub(t, stubDir, "ssh", `#!/bin/sh
echo "$*" >> "$SSH_LOG"
exit 1
`)
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := groupFileStateOnHost(context.Background(), "backup.example", "/remote/missing.bin")
	if err == nil {
		t.Fatal("expected the remote probe to report a missing file")
	}
	if !errors.Is(err, errGroupFileMissing) {
		t.Fatalf("error = %v, want the missing-file error", err)
	}
}

// A remote file written after its hash timestamp must be read again before a
// multi-host run trusts the stored hash.
func TestGroupFileUnchangedRechecksRemoteContentAfterHashing(t *testing.T) {
	content := "abcde"
	sum := sha256.Sum256([]byte(content))
	correctHash := hex.EncodeToString(sum[:])

	tests := []struct {
		name       string
		remoteHash string
		want       bool
	}{
		{name: "content still matches", remoteHash: correctHash, want: true},
		{name: "content changed", remoteHash: strings.Repeat("a", 64), want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stubDir := t.TempDir()
			sshLog := filepath.Join(stubDir, "ssh.log")
			t.Setenv("SSH_LOG", sshLog)
			t.Setenv("REMOTE_MTIME", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			t.Setenv("REMOTE_HASH", test.remoteHash)
			writeStub(t, stubDir, "ssh", `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -f*) printf '%s %s\n' 5 "$REMOTE_MTIME" ;;
  *) printf '%s  /remote/video.bin\n' "$REMOTE_HASH" ;;
esac
`)
			t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			location := FileLocation{
				Hostname:     "backup.example",
				RootFolder:   "/remote",
				Path:         "video.bin",
				Hash:         correctHash,
				Size:         int64(len(content)),
				LastHashedAt: sql.NullTime{Time: time.Now().Add(-time.Minute), Valid: true},
			}

			unchanged, err := groupFileUnchanged(context.Background(), location)
			if err != nil {
				t.Fatalf("groupFileUnchanged: %v", err)
			}
			if unchanged != test.want {
				t.Fatalf("unchanged = %t, want %t", unchanged, test.want)
			}
			if calls := readToolLog(t, sshLog); !strings.Contains(calls, "if command -v sha256sum") {
				t.Fatalf("expected a remote content recheck, ssh calls:\n%s", calls)
			}
		})
	}
}

// Removal on another host runs over ssh. The path is quoted, so spaces and
// apostrophes stay part of the file name.
func TestRemoveGroupFileUsesShellSafeRemoteRm(t *testing.T) {
	t.Run("removes the verified remote file", func(t *testing.T) {
		stubDir := t.TempDir()
		sshLog := filepath.Join(stubDir, "ssh.log")
		t.Setenv("SSH_LOG", sshLog)
		t.Setenv("STAT_LINE", "4 1500000000")
		writeStub(t, stubDir, "ssh", `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -f*) printf '%s\n' "$STAT_LINE" ;;
  rm*) exit 0 ;;
esac
`)
		t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		location := FileLocation{
			Hostname:     "brain.example",
			RootFolder:   "/remote",
			Path:         "Mom's files/a b.bin",
			Hash:         "stored-hash",
			Size:         4,
			LastHashedAt: sql.NullTime{Time: time.Now(), Valid: true},
		}

		if err := removeGroupFile(context.Background(), location); err != nil {
			t.Fatalf("removeGroupFile: %v", err)
		}
		calls := readToolLog(t, sshLog)
		want := "brain.example rm -- '/remote/Mom'\\''s files/a b.bin'"
		if !strings.Contains(calls, want) {
			t.Fatalf("remote rm call is missing:\nwant %s\nssh calls:\n%s", want, calls)
		}
	})

	t.Run("refuses when the remote size changed", func(t *testing.T) {
		stubDir := t.TempDir()
		sshLog := filepath.Join(stubDir, "ssh.log")
		t.Setenv("SSH_LOG", sshLog)
		t.Setenv("STAT_LINE", "5 1500000000")
		writeStub(t, stubDir, "ssh", `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -f*) printf '%s\n' "$STAT_LINE" ;;
  rm*) exit 0 ;;
esac
`)
		t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		location := FileLocation{
			Hostname:     "brain.example",
			RootFolder:   "/remote",
			Path:         "changed.bin",
			Hash:         "stored-hash",
			Size:         4,
			LastHashedAt: sql.NullTime{Time: time.Now(), Valid: true},
		}

		if err := removeGroupFile(context.Background(), location); err == nil {
			t.Fatal("expected the changed remote size to stop the removal")
		}
		if calls := readToolLog(t, sshLog); strings.Contains(calls, "rm --") {
			t.Fatalf("no remote rm may run after a failed check, ssh calls:\n%s", calls)
		}
	})
}

// setupThreeHostDedupeFixture prepares a group whose file lives on Brain twice
// and on the local host once. A run must keep one copy per host, copy the file
// to Pinky, and remove the extra Brain copy.
func setupThreeHostDedupeFixture(t *testing.T, mock sqlmock.Sqlmock) (localHost, localRoot, hash string, size int64, members []scenarioGroupMember) {
	t.Helper()
	localHost, err := os.Hostname()
	if err != nil {
		t.Fatalf("hostname: %v", err)
	}
	localRoot = t.TempDir()
	const content = "family-data"
	hash = "79f2c7fdd4672fdfd5b3c581daa64800c84351bf95c3e4dbb866c47730c0ce5a"
	size = int64(len(content))

	localCopy := filepath.Join(localRoot, "archive", "f.mov")
	if err := os.MkdirAll(filepath.Dir(localCopy), 0755); err != nil {
		t.Fatalf("mkdir local copy: %v", err)
	}
	if err := os.WriteFile(localCopy, []byte(content), 0644); err != nil {
		t.Fatalf("write local copy: %v", err)
	}
	// The row is hashed after the file was written, so the size and time check
	// trusts the stored hash.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(localCopy, past, past); err != nil {
		t.Fatalf("set local copy time: %v", err)
	}

	members = []scenarioGroupMember{
		{HostName: "Brain", Hostname: "brain.example", FriendlyPath: "Personal", RootFolder: "/brain", Priority: 100, FileCount: 900},
		{HostName: "PI4", Hostname: localHost, FriendlyPath: "BKP_Media", RootFolder: localRoot, Priority: 100, FileCount: 500},
		{HostName: "Pinky", Hostname: "pinky.example", FriendlyPath: "Personal", RootFolder: "/pinky", Priority: 100, FileCount: 100},
	}
	expectGroupDedupeSetup(mock, "family", 3, members)
	expectGroupDedupeDuplicates(mock, members, hash, size, []scenarioFileCopy{
		{Path: "archive/f.mov", Hostname: "brain.example", RootFolder: "/brain"},
		{Path: "temp/f.mov", Hostname: "brain.example", RootFolder: "/brain"},
		{Path: "archive/f.mov", Hostname: localHost, RootFolder: localRoot},
	})
	return
}

// A full dedupe-group run across three hosts: one copy is kept on each host, a
// missing copy is relayed from a remote source to a remote destination, and the
// extra copy on the source host is removed from disk and from the database.
func TestDedupeGroupRunsCopiesAndRemovalsAcrossThreeHosts(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	localHost, localRoot, hash, size, _ := setupThreeHostDedupeFixture(t, mock)

	expectGroupMirrorNoIndexedPathConflict(mock, "pinky.example", "archive/f.mov", "/pinky")
	mock.ExpectExec(`(?s)INSERT INTO files \(path, hostname, size, hash, root_folder, last_hashed_at, updated_at\)`).
		WithArgs("archive/f.mov", "pinky.example", size, hash, "/pinky").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`(?s)DELETE FROM files\s+WHERE path = \$1 AND LOWER\(hostname\) = LOWER\(\$2\)\s+AND root_folder = \$3 AND hash = \$4 AND size = \$5`).
		WithArgs("temp/f.mov", "brain.example", "/brain", hash, size).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)UPDATE files SET updated_at = NOW\(\) WHERE hash = \$1 AND size = \$2 AND \(`).
		WithArgs(hash, size, "brain.example", "/brain", localHost, localRoot, "pinky.example", "/pinky").
		WillReturnResult(sqlmock.NewResult(0, 3))

	// The database mock keeps its default in-order matching, so the expectations
	// above also prove that the new copy is recorded before any removal runs.
	sshLog, rsyncLog := installToolStubs(t, `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -f*) printf '11 1500000000\n' ;;
  test\ -e*) exit 1 ;;
  mkdir*) exit 0 ;;
  rm*) exit 0 ;;
  *) exit 1 ;;
esac
`, recordingRsyncStub)

	var runErr error
	output := captureStdout(t, func() {
		runErr = DeduplicateByGroup(context.Background(), database, GroupDedupeOptions{
			GroupName:   "family",
			BalanceMode: "priority",
		})
	})
	if runErr != nil {
		t.Fatalf("DeduplicateByGroup: %v", runErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}

	requireContains(t, output,
		"Keeping 2 copies:",
		"Creating 1 missing copies:",
		"- Brain:Personal/archive/f.mov -> Pinky:Personal/archive/f.mov",
		"Removing 1 copies:",
		"- Brain:Personal/temp/f.mov",
		"Created 1 copies",
		"removed 1 files",
	)

	// Neither host in the transfer is the local machine, so the copy is relayed
	// through a temporary file.
	assertRemoteRelay(t, rsyncLog,
		"brain.example:/brain/archive/f.mov",
		"pinky.example:/pinky/archive/f.mov",
	)

	requireContains(t, readToolLog(t, sshLog),
		"brain.example test -f '/brain/archive/f.mov' && stat",
		"pinky.example test -e '/pinky/archive/f.mov'",
		"pinky.example mkdir -p '/pinky/archive'",
		"brain.example rm -- '/brain/temp/f.mov'",
	)
}

// If a missing copy cannot be created, the run must keep every existing copy:
// no remote rm and no database DELETE may run.
func TestDedupeGroupKeepsAllCopiesWhenTransferFails(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	setupThreeHostDedupeFixture(t, mock)
	expectGroupMirrorNoIndexedPathConflict(mock, "pinky.example", "archive/f.mov", "/pinky")

	sshLog, _ := installToolStubs(t, `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -f*) printf '11 1500000000\n' ;;
  test\ -e*) exit 1 ;;
  mkdir*) exit 0 ;;
  rm*) exit 0 ;;
  *) exit 1 ;;
esac
`, `#!/bin/sh
exit 1
`)

	var runErr error
	output := captureStdout(t, func() {
		runErr = DeduplicateByGroup(context.Background(), database, GroupDedupeOptions{
			GroupName:   "family",
			BalanceMode: "priority",
		})
	})
	if runErr == nil {
		t.Fatal("expected the failed copy to fail the run")
	}
	if !strings.Contains(runErr.Error(), "failed to process 1 duplicate file groups") {
		t.Fatalf("run error = %v, want the failed-group error", runErr)
	}
	if strings.Contains(output, "Removing") {
		t.Fatalf("no copy may be removed after a failed transfer:\n%s", output)
	}
	if calls := readToolLog(t, sshLog); strings.Contains(calls, "rm --") {
		t.Fatalf("no remote rm may run after a failed transfer, ssh calls:\n%s", calls)
	}
	// No INSERT or DELETE expectation exists, so an unexpected statement would
	// also change the run error checked above.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// A keeper that changed on another host must stop the whole hash: nothing is
// copied and nothing is removed.
func TestDedupeGroupRefusesRemovalsWhenRemoteKeeperChanged(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	setupThreeHostDedupeFixture(t, mock)

	sshLog, _ := installToolStubs(t, `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  *"'/brain/archive/f.mov'"*) printf '12 1500000000\n' ;;
  test\ -f*) printf '11 1500000000\n' ;;
  *) exit 1 ;;
esac
`, recordingRsyncStub)

	var runErr error
	output := captureStdout(t, func() {
		runErr = DeduplicateByGroup(context.Background(), database, GroupDedupeOptions{
			GroupName:   "family",
			BalanceMode: "priority",
		})
	})
	if runErr == nil {
		t.Fatal("expected the changed keeper to fail the run")
	}
	if !strings.Contains(runErr.Error(), "failed to process 1 duplicate file groups") {
		t.Fatalf("run error = %v, want the failed-group error", runErr)
	}
	if strings.Contains(output, "Removing") {
		t.Fatalf("no copy may be removed after a failed keeper check:\n%s", output)
	}
	if calls := readToolLog(t, sshLog); strings.Contains(calls, "rm --") {
		t.Fatalf("no remote rm may run after a failed keeper check, ssh calls:\n%s", calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// mirror-group copies a file between two remote hosts through the machine that
// runs the job, and records the new copy for the destination host.
func TestMirrorGroupRelaysBetweenTwoRemoteHosts(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	members := []scenarioGroupMember{
		{HostName: "Brain", Hostname: "brain.example", FriendlyPath: "Personal", RootFolder: "/brain", Priority: 100, FileCount: 10},
		{HostName: "Pinky", Hostname: "pinky.example", FriendlyPath: "Personal", RootFolder: "/pinky", Priority: 100, FileCount: 0},
	}

	mock.ExpectQuery(`(?s)SELECT id, name, description, min_copies, max_copies, created_at\s+FROM path_groups WHERE name = \$1`).
		WithArgs("family").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "description", "min_copies", "max_copies", "created_at"}).
			AddRow(1, "family", "Mirror test", 2, nil, time.Now()))
	memberRows := sqlmock.NewRows([]string{"id", "group_id", "host_name", "friendly_path", "priority"})
	for i, member := range members {
		memberRows.AddRow(i+1, 1, member.HostName, member.FriendlyPath, member.Priority)
	}
	mock.ExpectQuery(`(?s)SELECT pgm.id, pgm.group_id, pgm.host_name, pgm.friendly_path, pgm.priority\s+FROM path_group_members pgm`).
		WithArgs("family").
		WillReturnRows(memberRows)
	for _, member := range members {
		expectGroupMirrorHost(mock, member.HostName, member.Hostname, member.FriendlyPath, member.RootFolder)
	}
	expectGroupMirrorCount(mock, "brain.example", "/brain", 10)
	expectGroupMirrorCount(mock, "pinky.example", "/pinky", 0)
	expectGroupMirrorFiles(mock, "brain.example", "/brain", []groupMirrorLocation{
		{Path: "albums/photo.jpg", Hash: "hash-photo", Size: 5},
	})
	expectGroupMirrorFiles(mock, "pinky.example", "/pinky", nil)

	expectGroupMirrorNoIndexedPathConflict(mock, "pinky.example", "albums/photo.jpg", "/pinky")
	mock.ExpectExec(`(?s)INSERT INTO files \(path, hostname, size, hash, root_folder, last_hashed_at, updated_at\)`).
		WithArgs("albums/photo.jpg", "pinky.example", int64(5), "hash-photo", "/pinky").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`(?s)UPDATE files SET updated_at = NOW\(\) WHERE hash = \$1 AND \(`).
		WithArgs("hash-photo", "brain.example", "/brain", "pinky.example", "/pinky").
		WillReturnResult(sqlmock.NewResult(0, 2))

	sshLog, rsyncLog := installToolStubs(t, `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -e*) exit 1 ;;
  mkdir*) exit 0 ;;
  *) exit 1 ;;
esac
`, recordingRsyncStub)

	// Collect the error instead of failing inside captureStdout, so a failure
	// cannot leave os.Stdout pointed at the pipe.
	var runErr error
	output := captureStdout(t, func() {
		runErr = MirrorGroup(context.Background(), database, GroupMirrorOptions{GroupName: "family"})
	})
	if runErr != nil {
		t.Fatalf("MirrorGroup: %v", runErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
	requireContains(t, output,
		"Copied Brain:Personal -> Pinky:Personal: albums/photo.jpg",
		"Mirror-group summary: copied 1 files",
	)

	assertRemoteRelay(t, rsyncLog,
		"brain.example:/brain/albums/photo.jpg",
		"pinky.example:/pinky/albums/photo.jpg",
	)

	requireContains(t, readToolLog(t, sshLog),
		"pinky.example test -e '/pinky/albums/photo.jpg'",
		"pinky.example mkdir -p '/pinky/albums'",
	)
}

// Importing to a host that is not the local machine checks and creates the path
// over ssh, transfers with rsync to the remote host, removes the source when
// asked, and indexes the row under the canonical hostname.
func TestImportTransfersToRemoteHostAndIndexesCanonicalHostname(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	source := t.TempDir()
	content := "abc"
	sourceFile := filepath.Join(source, "file.txt")
	if err := os.WriteFile(sourceFile, []byte(content), 0644); err != nil {
		t.Fatalf("write source file: %v", err)
	}

	mock.ExpectQuery(`(?s)SELECT name, ip, root_path\s+FROM hosts\s+WHERE LOWER\(name\) = LOWER\(\$1\)`).
		WithArgs("Backup1").
		WillReturnRows(sqlmock.NewRows([]string{"name", "ip", "root_path"}).
			AddRow("Backup1", "", "/backups"))
	mock.ExpectQuery(`(?s)SELECT hostname FROM hosts WHERE LOWER\(name\) = LOWER\(\$1\)`).
		WithArgs("Backup1").
		WillReturnRows(sqlmock.NewRows([]string{"hostname"}).AddRow("backup1.example"))
	mock.ExpectQuery(`(?s)SELECT id, name, hostname, root_path, settings\s+FROM hosts\s+WHERE LOWER\(name\) = LOWER\(\$1\)`).
		WithArgs("Backup1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "hostname", "root_path", "settings"}).
			AddRow(1, "Backup1", "backup1.example", "/backups", []byte(`{"paths":{"photos":"/remote/photos"}}`)))
	mock.ExpectQuery(`(?s)SELECT COUNT\(\*\)\s+FROM files\s+WHERE hash = \$1 AND hostname = \$2`).
		WithArgs(sqlmock.AnyArg(), "backup1.example").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(`(?s)INSERT INTO files \(path, size, hash, hostname, last_hashed_at\)`).
		WithArgs("/remote/photos/file.txt", int64(len(content)), sqlmock.AnyArg(), "backup1.example").
		WillReturnResult(sqlmock.NewResult(1, 1))

	sshLog, rsyncLog := installToolStubs(t, `#!/bin/sh
echo "$*" >> "$SSH_LOG"
case "$2" in
  test\ -e*) exit 1 ;;
  mkdir) exit 0 ;;
esac
`, `#!/bin/sh
echo "$*" >> "$RSYNC_LOG"
count=$#
src=$(eval echo \${$((count-1))})
for a in "$@"; do
  if [ "$a" = "--remove-source-files" ]; then rm -f -- "$src"; fi
done
exit 0
`)

	if err := ImportFiles(context.Background(), database, ImportOptions{
		SourcePath:   source,
		HostName:     "Backup1",
		FriendlyPath: "photos",
		RemoveSource: true,
	}); err != nil {
		t.Fatalf("ImportFiles: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}

	requireContains(t, readToolLog(t, sshLog),
		"backup1.example test -e '/remote/photos/file.txt'",
		"backup1.example mkdir -p /remote/photos",
	)
	wantRsync := "-avz --remove-source-files " + sourceFile + " backup1.example:/remote/photos/file.txt"
	if got := strings.TrimSpace(readToolLog(t, rsyncLog)); got != wantRsync {
		t.Fatalf("rsync call = %q, want %q", got, wantRsync)
	}
	if _, err := os.Stat(sourceFile); !os.IsNotExist(err) {
		t.Fatalf("expected the transferred source file to be removed, stat err: %v", err)
	}
}
