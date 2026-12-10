package files

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxArchiveNameAttempts bounds the search for a free archive name.
const maxArchiveNameAttempts = 1000

// freeArchiveTarget returns a path for an archived copy that does not exist
// yet. It never returns an existing path, so moving a file into the archive
// cannot overwrite an older archive.
func freeArchiveTarget(target string) (string, error) {
	if _, err := os.Lstat(target); err != nil {
		if os.IsNotExist(err) {
			return target, nil
		}
		return "", fmt.Errorf("cannot check archive target %s: %v", target, err)
	}

	extension := filepath.Ext(target)
	base := strings.TrimSuffix(target, extension)
	for attempt := 1; attempt <= maxArchiveNameAttempts; attempt++ {
		candidate := base + "." + strconv.Itoa(attempt) + extension
		if _, err := os.Lstat(candidate); err != nil {
			if os.IsNotExist(err) {
				return candidate, nil
			}
			return "", fmt.Errorf("cannot check archive target %s: %v", candidate, err)
		}
	}
	return "", fmt.Errorf("no free archive name for %s after %d attempts", target, maxArchiveNameAttempts)
}
