//go:build !linux

package helper

// waitExited is not available here: the caller collects the process first
// and signals afterwards. The helper itself only ever runs on Linux.
func waitExited(int) bool { return false }
