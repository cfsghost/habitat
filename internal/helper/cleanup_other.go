//go:build !linux

package helper

// killMarked needs /proc. Elsewhere only the command's process group is
// ended; the helper itself only ever runs on Linux.
func killMarked(string) {}
