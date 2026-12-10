package files

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeHashFixture(t *testing.T, content string) (root, path, hash, localHost string) {
	t.Helper()
	root = t.TempDir()
	path = "video.bin"
	fullPath := filepath.Join(root, path)
	if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	hash, err := calculateFileHash(fullPath)
	if err != nil {
		t.Fatalf("hash fixture: %v", err)
	}
	localHost, err = os.Hostname()
	if err != nil {
		t.Fatalf("hostname: %v", err)
	}
	return root, path, hash, localHost
}

// A file rewritten in place with the same size keeps its row, but its content
// no longer matches. Removal must be refused.
func TestRemoveGroupFileRefusesContentChangedAfterHashing(t *testing.T) {
	root, path, hash, localHost := writeHashFixture(t, "11111")
	fullPath := filepath.Join(root, path)

	location := FileLocation{
		Hostname:     localHost,
		RootFolder:   root,
		Path:         path,
		Hash:         hash,
		Size:         5,
		LastHashedAt: sql.NullTime{Time: time.Now(), Valid: true},
	}

	// Same length, different bytes, newer modification time.
	if err := os.WriteFile(fullPath, []byte("22222"), 0644); err != nil {
		t.Fatalf("rewrite fixture: %v", err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(fullPath, future, future); err != nil {
		t.Fatalf("touch fixture: %v", err)
	}

	unchanged, err := groupFileUnchanged(context.Background(), location)
	if err != nil {
		t.Fatalf("groupFileUnchanged: %v", err)
	}
	if unchanged {
		t.Fatal("a file whose content changed must not count as unchanged")
	}

	if err := removeGroupFile(context.Background(), location); err == nil {
		t.Fatal("expected removal of changed content to fail")
	}
	if _, err := os.Stat(fullPath); err != nil {
		t.Fatalf("file must remain after a refused removal: %v", err)
	}
}

func TestVerifyGroupKeepersRefusesChangedContent(t *testing.T) {
	root, path, hash, localHost := writeHashFixture(t, "abcdef")
	fullPath := filepath.Join(root, path)

	location := FileLocation{
		Hostname:     localHost,
		RootFolder:   root,
		Path:         path,
		Hash:         hash,
		Size:         6,
		LastHashedAt: sql.NullTime{Time: time.Now(), Valid: true},
	}

	if err := os.WriteFile(fullPath, []byte("abcdeX"), 0644); err != nil {
		t.Fatalf("rewrite fixture: %v", err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(fullPath, future, future); err != nil {
		t.Fatalf("touch fixture: %v", err)
	}

	if err := verifyGroupKeepers(context.Background(), []FileLocation{location}); err == nil {
		t.Fatal("expected the keeper check to refuse changed content")
	}
}

// Rows without a hash timestamp still have their content checked, so imported
// or legacy rows cannot be deleted on a stale hash.
func TestRemoveGroupFileChecksContentWithoutHashTimestamp(t *testing.T) {
	root, path, hash, localHost := writeHashFixture(t, "content")

	location := FileLocation{
		Hostname:   localHost,
		RootFolder: root,
		Path:       path,
		Hash:       hash,
		Size:       int64(len("content")),
	}

	if err := removeGroupFile(context.Background(), location); err != nil {
		t.Fatalf("expected matching content to be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
		t.Fatalf("expected the file to be removed, stat err: %v", err)
	}
}

func TestRemoveGroupFileAcceptsUnmodifiedFileWithTimestamp(t *testing.T) {
	root, path, hash, localHost := writeHashFixture(t, "kept")

	location := FileLocation{
		Hostname:     localHost,
		RootFolder:   root,
		Path:         path,
		Hash:         hash,
		Size:         int64(len("kept")),
		LastHashedAt: sql.NullTime{Time: time.Now().Add(time.Minute), Valid: true},
	}

	if err := removeGroupFile(context.Background(), location); err != nil {
		t.Fatalf("expected an unmodified file to be removed: %v", err)
	}
}
