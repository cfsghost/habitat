package helper

import (
	"context"
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// afterVerify is called between checking the socket and connecting to it.
// Tests use it to change the path at the worst possible moment.
var afterVerify func()

// dialSocket connects to the socket file at path, and only to that file.
//
// The directory holding it is writable from inside the Environment, so the
// name can be made to point elsewhere at any moment: at a symbolic link to a
// socket only Habitat should reach, for example. Checking the path and then
// connecting to the path would leave a gap between the two. Instead the file
// is opened without following a link, which pins one particular file whatever
// happens to its name afterwards; that file is checked, and the connection is
// made to that same file through its descriptor.
func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return nil, fmt.Errorf("%s is not a socket", path)
	}
	if afterVerify != nil {
		afterVerify()
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", fd))
}
