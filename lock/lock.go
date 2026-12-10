package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const fallbackLockDir = "/tmp/deduplicator"

// maxAcquireAttempts bounds retries after a stale lock is cleaned.
const maxAcquireAttempts = 3

type Lock struct {
	path     string
	flow     string
	acquired bool
}

// New creates a new Lock instance
func New(flow string) *Lock {
	if flow == "" {
		panic("flow name cannot be empty")
	}
	path := filepath.Join(lockDir(), fmt.Sprintf("%s.lock", flow))
	return &Lock{
		path: path,
		flow: flow,
	}
}

// isProcessRunning checks if a process with the given PID is running
func isProcessRunning(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}

	// On Unix systems, FindProcess always succeeds, so we need to send
	// signal 0 to check if the process actually exists
	err = process.Signal(syscall.Signal(0))
	return err == nil
}

// cleanStaleLock removes the lock file if the process is no longer running
func (l *Lock) cleanStaleLock() error {
	content, err := os.ReadFile(l.path)
	if err != nil {
		return err
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		// A lock file without a PID cannot name a live process. The lock is
		// written with its PID already in place, so this file is stale.
		return os.Remove(l.path)
	}

	if !isProcessRunning(pid) {
		return os.Remove(l.path)
	}

	return fmt.Errorf("process is still running (PID: %d)", pid)
}

// Acquire tries to acquire the lock.
//
// The PID is written to a private file first and then linked into place. The
// link is atomic, so the lock file never exists with an empty body and a second
// process cannot mistake a fresh lock for a stale one.
func (l *Lock) Acquire() error {
	// Ensure the directory exists
	if err := os.MkdirAll(filepath.Dir(l.path), 0755); err != nil {
		return fmt.Errorf("failed to create lock directory: %v", err)
	}

	tempPath := filepath.Join(
		filepath.Dir(l.path),
		fmt.Sprintf(".%s.%d.tmp", filepath.Base(l.path), os.Getpid()),
	)
	if err := os.WriteFile(tempPath, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		return fmt.Errorf("failed to write lock file: %v", err)
	}
	defer os.Remove(tempPath)

	for attempt := 0; attempt < maxAcquireAttempts; attempt++ {
		err := os.Link(tempPath, l.path)
		if err == nil {
			l.acquired = true
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("failed to create lock file: %v", err)
		}
		if cleanErr := l.cleanStaleLock(); cleanErr != nil {
			return fmt.Errorf("another instance of %s flow is already running: %v", l.flow, cleanErr)
		}
	}

	return fmt.Errorf("failed to acquire %s lock after %d attempts", l.flow, maxAcquireAttempts)
}

// Release releases the lock
func (l *Lock) Release() error {
	if !l.acquired {
		return nil
	}
	l.acquired = false
	if err := os.Remove(l.path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove lock file: %v", err)
	}
	return nil
}

// MustAcquire creates a new Lock instance and acquires it, panicking on error
func MustAcquire(flow string) *Lock {
	l := New(flow)
	if err := l.Acquire(); err != nil {
		panic(fmt.Sprintf("failed to acquire %s lock: %v", flow, err))
	}
	return l
}

// lockDir resolves the lock directory, allowing override via DEDUPLICATOR_LOCK_DIR.
func lockDir() string {
	if custom := os.Getenv("DEDUPLICATOR_LOCK_DIR"); custom != "" {
		return custom
	}
	// Back-compat for earlier deploy scripts
	if custom := os.Getenv("LOCAL_MIGRATE_LOCK_DIR"); custom != "" {
		return custom
	}
	return fallbackLockDir
}
