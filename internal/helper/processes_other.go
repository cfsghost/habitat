//go:build !linux

package helper

import (
	"errors"
	"time"
)

// startedSince is only known on Linux.
func startedSince(string, int, time.Time) (int, error) {
	return 0, errors.New("not supported on this system")
}
