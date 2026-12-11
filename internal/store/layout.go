package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DataVersion is the version of the data volume layout this build writes.
// A build refuses to open a volume written by a newer build.
const DataVersion = 1

const versionFile = "VERSION"

// dirs are the top-level directories of the data volume (design section 8).
var dirs = []struct {
	path string
	mode os.FileMode
}{
	{"metadata", 0o700},
	{"credentials", 0o700},
	{"agents/claude-code", 0o755},
	// Handed to the Environments' user when it is first mounted.
	{"agent-state/claude-code", 0o700},
	{"utility", 0o700},
	{"helper", 0o755},
	{"environments", 0o755},
	{"templates", 0o755},
	{"snapshots", 0o700},
	{"logs", 0o700},
}

// InitLayout creates the data volume layout under root if it is missing and
// checks the layout version. It returns the version found on disk.
func InitLayout(root string) (int, error) {
	found, err := readDataVersion(root)
	if err != nil {
		return 0, err
	}
	if found > DataVersion {
		return found, fmt.Errorf("data volume has layout version %d, but this build supports up to %d: upgrade Habitat", found, DataVersion)
	}
	for _, d := range dirs {
		p := filepath.Join(root, d.path)
		if err := os.MkdirAll(p, d.mode); err != nil {
			return found, fmt.Errorf("create %s: %w", d.path, err)
		}
		if err := os.Chmod(p, d.mode); err != nil {
			return found, fmt.Errorf("set mode of %s: %w", d.path, err)
		}
	}
	// Layout upgrades between versions go here, one step per version.
	if found != DataVersion {
		if err := writeDataVersion(root, DataVersion); err != nil {
			return found, err
		}
	}
	return DataVersion, nil
}

func readDataVersion(root string) (int, error) {
	b, err := os.ReadFile(filepath.Join(root, versionFile))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read data version: %w", err)
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || v < 1 {
		return 0, fmt.Errorf("data version file is not valid: %q", strings.TrimSpace(string(b)))
	}
	return v, nil
}

func writeDataVersion(root string, v int) error {
	tmp := filepath.Join(root, versionFile+".tmp")
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(v)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write data version: %w", err)
	}
	return os.Rename(tmp, filepath.Join(root, versionFile))
}
