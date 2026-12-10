package files

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFreeArchiveTargetNeverReturnsAnExistingPath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "movie.mkv")

	got, err := freeArchiveTarget(target)
	if err != nil {
		t.Fatalf("freeArchiveTarget: %v", err)
	}
	if got != target {
		t.Fatalf("first archive path = %s, want %s", got, target)
	}

	if err := os.WriteFile(target, []byte("old archive"), 0644); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	got, err = freeArchiveTarget(target)
	if err != nil {
		t.Fatalf("freeArchiveTarget after existing archive: %v", err)
	}
	if got != filepath.Join(dir, "movie.1.mkv") {
		t.Fatalf("second archive path = %s, want %s", got, filepath.Join(dir, "movie.1.mkv"))
	}
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Fatalf("chosen archive path already exists: %v", err)
	}

	if err := os.WriteFile(got, []byte("older archive"), 0644); err != nil {
		t.Fatalf("write second archive: %v", err)
	}
	got, err = freeArchiveTarget(target)
	if err != nil {
		t.Fatalf("freeArchiveTarget after two archives: %v", err)
	}
	if got != filepath.Join(dir, "movie.2.mkv") {
		t.Fatalf("third archive path = %s, want %s", got, filepath.Join(dir, "movie.2.mkv"))
	}
}

func TestFreeArchiveTargetKeepsExtensionlessNamesFree(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "archive")
	if err := os.WriteFile(target, []byte("x"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := freeArchiveTarget(target)
	if err != nil {
		t.Fatalf("freeArchiveTarget: %v", err)
	}
	if got != target+".1" {
		t.Fatalf("archive path = %s, want %s", got, target+".1")
	}
}

func TestDuplicateGroupFilePathUsesRowRootFolder(t *testing.T) {
	group := DuplicateGroup{
		Files:       []string{"photos/a.jpg", "photos/b.jpg", "/abs/c.jpg"},
		RootFolders: []string{"/data/photos", "", ""},
	}

	if got, want := duplicateGroupFilePath(group, 0, "/legacy"), filepath.Join("/data/photos", "photos/a.jpg"); got != want {
		t.Fatalf("row with root_folder = %s, want %s", got, want)
	}
	if got, want := duplicateGroupFilePath(group, 1, "/legacy"), filepath.Join("/legacy", "photos/b.jpg"); got != want {
		t.Fatalf("row without root_folder = %s, want %s", got, want)
	}
	if got := duplicateGroupFilePath(group, 2, "/legacy"); got != "/abs/c.jpg" {
		t.Fatalf("absolute row = %s, want /abs/c.jpg", got)
	}
}

func TestPathWithinDirUsesResolvedPaths(t *testing.T) {
	if !pathWithinDir("/backup/dupes", "/backup/dupes/a.jpg") {
		t.Fatal("expected a child path to be inside the destination")
	}
	if pathWithinDir("/backup/dupes", "/backup/dupes-old/a.jpg") {
		t.Fatal("sibling prefix must not count as inside the destination")
	}
	if pathWithinDir("/backup/dupes", "a.jpg") {
		t.Fatal("relative paths must not count as inside the destination")
	}
	if !pathWithinDir("/backup/dupes/", "/backup/dupes") {
		t.Fatal("the directory itself must count as inside itself")
	}
}
