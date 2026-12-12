package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// shareInput handles `share add <environment> <folder> ...`. The service
// runs in a container and cannot see this computer's files, so the folder
// is looked at here: it is turned into the full path Docker needs, it must
// be a folder that exists, and some folders are refused or warned about.
// Every other command is returned as it is.
func shareInput(cfg config, args []string) ([]string, error) {
	if len(args) < 2 || args[0] != "share" || args[1] != "add" {
		return args, nil
	}
	// The options of this command take no values, so the second argument
	// that is not an option is the folder.
	seen, rest := 0, false
	for i := 2; i < len(args); i++ {
		if !rest && args[i] == "--" {
			rest = true // what follows is never an option
			continue
		}
		if !rest && strings.HasPrefix(args[i], "-") {
			continue
		}
		if seen++; seen < 2 {
			continue
		}
		dir, err := hostFolder(cfg, args[i])
		if err != nil {
			return nil, err
		}
		out := append([]string(nil), args...)
		out[i] = dir
		return out, nil
	}
	return args, nil // the service says what is missing
}

// hostFolder returns the folder's real, full path.
func hostFolder(cfg config, arg string) (string, error) {
	// The folder is checked on this computer and mounted by Docker. With a
	// Docker engine on another computer the same path names other files.
	host, err := dockerEndpoint()
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(host, "unix://") {
		return "", fmt.Errorf("Docker is reached at %s, which is not on this computer. A folder can only be shared when Docker runs here, because Habitat cannot look at the folders of another computer", host)
	}
	// The path is followed the way the system follows it: a ".." after a
	// link leads to the parent of what the link points at. It must not be
	// shortened as text first (filepath.Abs and filepath.Clean do that),
	// or "link/.." would name the folder the link is in.
	raw := arg
	if !filepath.IsAbs(raw) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		raw = wd + string(filepath.Separator) + raw
	}
	// The real path, so that what is checked is what gets mounted.
	dir, err := filepath.EvalSymlinks(raw)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%s does not exist on this computer. Create the folder first", raw)
	}
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(dir); err != nil {
		return "", err
	} else if !fi.IsDir() {
		return "", fmt.Errorf("%s is a file. Only folders can be shared", dir)
	}
	// The folder must not hold the socket that controls Docker: with it
	// the environment would control this computer. On macOS the engine is
	// in a virtual machine and its socket is not among this computer's files.
	if runtime.GOOS == "linux" {
		if sock, err := dockerSocketSource(cfg); err == nil {
			if real, err := filepath.EvalSymlinks(sock); err == nil {
				sock = real
			}
			if inside(sock, dir) {
				return "", fmt.Errorf("%s cannot be shared: it holds %s, which controls Docker on this computer", dir, sock)
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if real, err := filepath.EvalSymlinks(home); err == nil {
			home = real
		}
		switch {
		case inside(home, dir):
			fmt.Fprintf(os.Stderr, "habitat: warning: %s holds your whole home folder, with your keys and logins in it. Sharing one project folder is safer.\n", dir)
		default:
			for _, secret := range []string{".ssh", ".gnupg", ".aws", ".kube", ".docker", ".claude", ".config", ".netrc", ".npmrc", ".git-credentials"} {
				if inside(dir, filepath.Join(home, secret)) {
					fmt.Fprintf(os.Stderr, "habitat: warning: %s usually holds keys or logins. The agent in the environment will be able to read them.\n", dir)
					break
				}
			}
		}
	}
	return dir, nil
}

// dockerEndpoint returns where the docker command reaches the engine, as
// in unix:///var/run/docker.sock or ssh://host.
var dockerEndpoint = func() (string, error) {
	return docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
}

// inside reports whether p is dir or lies in it.
func inside(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
