package helper

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// StoreDir is the directory of the data volume that holds helper programs,
// one subdirectory per build.
const StoreDir = "helper"

// BinaryName is the helper's file name inside its build directory.
const BinaryName = "helper"

var idRE = regexp.MustCompile(`^[0-9a-f]{16}$`)

// Install copies the helper program at src into the data volume and returns
// the name of its directory under StoreDir. The name is derived from the
// program's content, so every build has its own directory and containers
// started with an earlier build keep the program they are running.
func Install(dataRoot, src string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("helper program: %w", err)
	}
	defer in.Close()
	h := sha256.New()
	if _, err := io.Copy(h, in); err != nil {
		return "", fmt.Errorf("read helper program: %w", err)
	}
	sum := h.Sum(nil)
	id := hex.EncodeToString(sum[:8])
	store := filepath.Join(dataRoot, StoreDir)
	dst := filepath.Join(store, id)
	if got, err := hashFile(filepath.Join(dst, BinaryName)); err == nil && got == hex.EncodeToString(sum) {
		return id, nil
	}
	// Built in a temporary directory and renamed, so a directory with the
	// final name is always complete.
	tmp, err := os.MkdirTemp(store, ".tmp-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	out, err := os.OpenFile(filepath.Join(tmp, BinaryName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return "", fmt.Errorf("copy helper program: %w", err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	// A damaged directory of the same name is in nobody's use that works.
	if err := os.RemoveAll(dst); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", fmt.Errorf("install helper program: %w", err)
	}
	return id, nil
}

// Installed reports whether the build directory id holds a helper program.
func Installed(dataRoot, id string) bool {
	if !idRE.MatchString(id) {
		return false
	}
	fi, err := os.Lstat(filepath.Join(dataRoot, StoreDir, id, BinaryName))
	return err == nil && fi.Mode().IsRegular()
}

// Prune removes every build directory whose name is not in keep, and
// leftovers of interrupted installs.
func Prune(dataRoot string, keep map[string]bool) error {
	store := filepath.Join(dataRoot, StoreDir)
	entries, err := os.ReadDir(store)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if keep[e.Name()] {
			continue
		}
		errs = append(errs, os.RemoveAll(filepath.Join(store, e.Name())))
	}
	return errors.Join(errs...)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
