package lock

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestLockFileContainsThePIDWhenItAppears(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEDUPLICATOR_LOCK_DIR", dir)

	l := New("probe")
	if err := l.Acquire(); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()

	content, err := os.ReadFile(filepath.Join(dir, "probe.lock"))
	if err != nil {
		t.Fatalf("read lock: %v", err)
	}
	pid, err := strconv.Atoi(string(content))
	if err != nil {
		t.Fatalf("lock file does not contain a PID: %q", string(content))
	}
	if pid != os.Getpid() {
		t.Fatalf("lock PID = %d, want %d", pid, os.Getpid())
	}
}

func TestEmptyLockFileIsTreatedAsStale(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEDUPLICATOR_LOCK_DIR", dir)

	if err := os.WriteFile(filepath.Join(dir, "stale.lock"), nil, 0644); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}

	l := New("stale")
	if err := l.Acquire(); err != nil {
		t.Fatalf("an empty lock file must be replaced: %v", err)
	}
	l.Release()
}

func TestLockHeldByLiveProcessIsNotStolen(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEDUPLICATOR_LOCK_DIR", dir)

	if err := os.WriteFile(filepath.Join(dir, "live.lock"), []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		t.Fatalf("write live lock: %v", err)
	}

	l := New("live")
	if err := l.Acquire(); err == nil {
		t.Fatal("a lock held by a running process must not be taken")
	}
}

func TestReleaseLeavesNoLockFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEDUPLICATOR_LOCK_DIR", dir)

	l := New("cleanup")
	if err := l.Acquire(); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cleanup.lock")); !os.IsNotExist(err) {
		t.Fatalf("lock file still exists after release: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
}
