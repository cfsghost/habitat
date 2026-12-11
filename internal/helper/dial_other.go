//go:build !linux

package helper

import (
	"context"
	"fmt"
	"net"
	"os"
)

var afterVerify func()

// dialSocket on systems other than Linux exists so that the package builds
// and its tests run on a developer's machine. Habitat itself only runs on
// Linux. This version checks the path and then connects to the path, which
// leaves the gap that the Linux version closes.
func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("%s is not a socket", path)
	}
	if afterVerify != nil {
		afterVerify()
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}
