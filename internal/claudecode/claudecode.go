// Package claudecode obtains the Claude Code executable and keeps it in the
// data volume, one directory per version (design 5.5). Environments get that
// directory read-only; nothing is installed inside them.
//
// A release is trusted because of two checks, neither of which depends on
// where it was downloaded from: the release's manifest carries a signature
// by Anthropic's release key, a copy of which is built into this program,
// and the executable has the size and SHA-256 checksum that manifest states.
package claudecode

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/cfsghost/habitat/internal/api"
)

const (
	// StoreDir is where versions are kept, relative to the data root.
	StoreDir = "agents/claude-code"
	// MountDir is where StoreDir is mounted in an Environment, read-only.
	MountDir = "/opt/agents/claude-code"
	// Binary is the executable's file name in a version's directory.
	Binary = "claude"

	// DefaultSource is where Anthropic publishes releases.
	DefaultSource = "https://downloads.claude.ai/claude-code-releases"
	// KeyFingerprint is the fingerprint of Anthropic's release signing key,
	// as published in the Claude Code documentation. The built-in copy of
	// the key is checked against it.
	KeyFingerprint = "31DDDE24DDFAB679F42D7BD2BAA929FF1A7ECACE"

	// MaxBinarySize bounds what is downloaded, whatever a manifest says.
	MaxBinarySize = 2 << 30

	// forAll is what everyone must be allowed to do with a version's
	// directory and executable: read, and enter or run.
	forAll = 0o005

	defaultFile = "default"
	releaseFile = "release.json"
)

//go:embed release-key.asc
var releaseKey []byte

// Errors that callers tell apart. They are the API's, so that a failed
// request gets the right status without translation.
var (
	ErrNotInstalled = api.ErrNotFound
	ErrInvalid      = api.ErrInvalid
	ErrInUse        = api.ErrConflict
	// ErrDamaged is an installation that is there but not complete.
	ErrDamaged = api.ErrConflict
)

var versionRE = regexp.MustCompile(`^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}(-[A-Za-z0-9][A-Za-z0-9.]{0,31})?$`)

// ValidVersion reports whether s can be the number of a release.
func ValidVersion(s string) bool { return versionRE.MatchString(s) }

// Release describes an installed version.
type Release struct {
	Version     string `json:"version"`
	Platform    string `json:"platform"`
	Checksum    string `json:"checksum"`
	Size        int64  `json:"size"`
	InstalledAt string `json:"installedAt"`
}

// Store is the set of installed versions.
type Store struct {
	// Dir is StoreDir under the data root.
	Dir string
	// Source, Keys, Platform and HTTP are set by New and replaced in tests.
	Source   string
	Keys     openpgp.EntityList
	Platform string
	HTTP     *http.Client

	// mu is held only for short steps: putting a finished download in
	// place, removing a directory, and reading or writing the default. The
	// long work on a version is done holding that version alone.
	mu       sync.Mutex
	versions map[string]chan struct{}
}

// Platform is the name releases use for the machine this program runs on.
// Environment containers run on the same Docker engine and the Habitat base
// image is glibc-based (design 7.4).
func Platform() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "linux-x64", nil
	case "arm64":
		return "linux-arm64", nil
	}
	return "", fmt.Errorf("Claude Code is not published for %s", runtime.GOARCH)
}

// ReleaseKeys returns the built-in release signing key.
func ReleaseKeys() (openpgp.EntityList, error) {
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(releaseKey))
	if err != nil || len(keys) != 1 {
		return nil, fmt.Errorf("the built-in release key cannot be read: %v", err)
	}
	if got := strings.ToUpper(hex.EncodeToString(keys[0].PrimaryKey.Fingerprint)); got != KeyFingerprint {
		return nil, fmt.Errorf("the built-in release key has fingerprint %s, not the published %s", got, KeyFingerprint)
	}
	return keys, nil
}

// New opens the store under the data root and removes what an interrupted
// download left behind.
func New(dataRoot string) (*Store, error) {
	keys, err := ReleaseKeys()
	if err != nil {
		return nil, err
	}
	s := &Store{
		Dir: filepath.Join(dataRoot, StoreDir), Source: DefaultSource, Keys: keys,
		HTTP: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSHandshakeTimeout:   30 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		}},
	}
	s.Platform, _ = Platform() // an unsupported machine is reported on install
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			os.RemoveAll(filepath.Join(s.Dir, e.Name()))
		}
	}
	return s, nil
}

// Path is where a version's executable is found inside an Environment.
func Path(version string) string { return MountDir + "/" + version + "/" + Binary }

func (s *Store) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	resp, err := s.open(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("download %s: larger than %d bytes", url, limit)
	}
	return b, nil
}

func (s *Store) open(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// Nothing about this installation or its user is sent.
	req.Header.Set("User-Agent", "habitat")
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	return resp, nil
}

// Resolve turns what the user asked for into a version number: a number is
// checked and returned, and "latest" or "stable" is looked up at the source.
// The answer of that lookup decides nothing about trust: the version it
// names is verified like any other.
func (s *Store) Resolve(ctx context.Context, want string) (string, error) {
	switch want {
	case "":
		want = "latest"
	case "latest", "stable":
	default:
		if !ValidVersion(want) {
			return "", fmt.Errorf("%w: %q is not a Claude Code version; give a number such as 2.1.345, or latest or stable", ErrInvalid, want)
		}
		return want, nil
	}
	b, err := s.get(ctx, s.Source+"/"+want, 256)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if !ValidVersion(v) {
		return "", fmt.Errorf("the source did not name a version for %q", want)
	}
	return v, nil
}

type manifest struct {
	Version   string `json:"version"`
	Platforms map[string]struct {
		Binary   string `json:"binary"`
		Checksum string `json:"checksum"`
		Size     int64  `json:"size"`
	} `json:"platforms"`
}

var checksumRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// lockVersion waits for the right to change one version. Work on one version
// does not hold up work on another, and the wait ends when ctx does.
func (s *Store) lockVersion(ctx context.Context, version string) (unlock func(), err error) {
	s.mu.Lock()
	if s.versions == nil {
		s.versions = map[string]chan struct{}{}
	}
	ch := s.versions[version]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.versions[version] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("gave up waiting for another operation on Claude Code %s: %w", version, ctx.Err())
	}
}

// Install downloads and verifies a version, unless a complete installation
// of it is already there, and makes it the default if there is none. An
// installation that is not complete is replaced by a verified download.
// Two calls for the same version share one download: the second waits for
// the first and finds its result.
func (s *Store) Install(ctx context.Context, version string) (Release, error) {
	if !ValidVersion(version) {
		return Release{}, fmt.Errorf("%w: %q is not a Claude Code version", ErrInvalid, version)
	}
	if s.Platform == "" {
		_, err := Platform()
		return Release{}, err
	}
	unlock, err := s.lockVersion(ctx, version)
	if err != nil {
		return Release{}, err
	}
	defer unlock()
	if r, err := s.release(version); err == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return r, s.defaultIfNone(version)
	}
	base := s.Source + "/" + version
	doc, err := s.get(ctx, base+"/manifest.json", 1<<20)
	if err != nil {
		return Release{}, err
	}
	sig, err := s.get(ctx, base+"/manifest.json.sig", 64<<10)
	if err != nil {
		return Release{}, fmt.Errorf("the release has no signature that could be fetched, and is not installed without one: %w", err)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(s.Keys, bytes.NewReader(doc), bytes.NewReader(sig), nil); err != nil {
		return Release{}, fmt.Errorf("the release manifest of %s is not signed by Anthropic's release key: %v", version, err)
	}
	var m manifest
	if err := json.Unmarshal(doc, &m); err != nil {
		return Release{}, fmt.Errorf("the release manifest of %s cannot be read: %v", version, err)
	}
	// A manifest with a good signature, but of another release, would
	// otherwise pass for this one.
	if m.Version != version {
		return Release{}, fmt.Errorf("the release manifest is of version %q, not %s", m.Version, version)
	}
	p, ok := m.Platforms[s.Platform]
	switch {
	case !ok:
		return Release{}, fmt.Errorf("Claude Code %s is not published for %s", version, s.Platform)
	case p.Binary != Binary || !checksumRE.MatchString(p.Checksum) || p.Size <= 0 || p.Size > MaxBinarySize:
		return Release{}, fmt.Errorf("the release manifest of %s has an entry for %s that cannot be used", version, s.Platform)
	}

	tmp := filepath.Join(s.Dir, ".tmp-"+random())
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return Release{}, err
	}
	defer os.RemoveAll(tmp) // nothing is left there after the rename
	if err := s.fetchBinary(ctx, base+"/"+s.Platform+"/"+Binary, filepath.Join(tmp, Binary), p.Size, p.Checksum); err != nil {
		return Release{}, err
	}
	r := Release{Version: version, Platform: s.Platform, Checksum: p.Checksum, Size: p.Size, InstalledAt: time.Now().UTC().Format(time.RFC3339)}
	b, _ := json.MarshalIndent(r, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, releaseFile), append(b, '\n'), 0o444); err != nil {
		return Release{}, err
	}
	if err := os.Chmod(tmp, 0o755); err != nil { // whatever the umask is
		return Release{}, err
	}
	// Only this last step is done with the whole store held. The directory
	// appears under its version only when it is complete, and takes the
	// place of an incomplete one.
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.Dir, version)
	if _, err := os.Lstat(dir); err == nil {
		old := filepath.Join(s.Dir, ".tmp-replaced-"+random())
		if err := os.Rename(dir, old); err != nil {
			return Release{}, err
		}
		defer os.RemoveAll(old)
	}
	if err := os.Rename(tmp, dir); err != nil {
		return Release{}, err
	}
	return r, s.defaultIfNone(version)
}

func random() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) fetchBinary(ctx context.Context, url, path string, size int64, checksum string) error {
	resp, err := s.open(ctx, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o555)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	// One byte more than expected is asked for, to notice a longer file
	// without reading all of it.
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(resp.Body, size+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if n != size {
		return fmt.Errorf("download %s: got %s bytes where the signed manifest says %d", url, atLeast(n, size), size)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != checksum {
		return fmt.Errorf("download %s: the checksum is %s where the signed manifest says %s", url, got, checksum)
	}
	// Set outright: the mode given when the file was made is narrowed by
	// this process's umask.
	if err := f.Chmod(0o555); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

func atLeast(n, size int64) string {
	if n > size {
		return "more than " + strconv.FormatInt(size, 10)
	}
	return strconv.FormatInt(n, 10)
}

// release reads the record of an installed version and checks that the
// installation it describes is there: an executable of the recorded size,
// for this machine's platform, that an Environment's user can run. The checksum is not computed again: the
// directory is written only by this program, after verifying a download.
func (s *Store) release(version string) (Release, error) {
	var r Release
	if !ValidVersion(version) {
		return r, fmt.Errorf("%w: %q is not a Claude Code version", ErrInvalid, version)
	}
	dir := filepath.Join(s.Dir, version)
	di, err := os.Lstat(dir)
	if err != nil {
		return r, fmt.Errorf("%w: Claude Code %s is not installed. Install it with: habitat agent install %s", ErrNotInstalled, version, version)
	}
	damaged := func(what string) (Release, error) {
		return Release{}, fmt.Errorf("%w: the installation of Claude Code %s cannot be used: %s. Repair it with: habitat agent install %s", ErrDamaged, version, what, version)
	}
	b, err := os.ReadFile(filepath.Join(dir, releaseFile))
	if err != nil || json.Unmarshal(b, &r) != nil || r.Version != version {
		return damaged("its record is missing or cannot be read")
	}
	if r.Platform != s.Platform {
		return damaged(fmt.Sprintf("it is for %s and this machine needs %s", r.Platform, s.Platform))
	}
	fi, err := os.Lstat(filepath.Join(dir, Binary))
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != r.Size {
		return damaged("its executable is missing or not the one that was installed")
	}
	// An Environment's user is neither the owner of these files nor in
	// their group, so what counts is what everyone may do.
	if !di.IsDir() || di.Mode().Perm()&forAll != forAll || fi.Mode().Perm()&forAll != forAll {
		return damaged("an environment's user may not read and run its executable")
	}
	return r, nil
}

// Installed returns the record of an installed version.
func (s *Store) Installed(version string) (Release, error) { return s.release(version) }

// List returns the installed versions, newest first, and the default one.
func (s *Store) List() ([]Release, string, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, "", err
	}
	var out []Release
	for _, e := range entries {
		if !e.IsDir() || !ValidVersion(e.Name()) {
			continue
		}
		if r, err := s.release(e.Name()); err == nil {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return newer(out[i].Version, out[j].Version) })
	def, _ := s.Default()
	return out, def, nil
}

func newer(a, b string) bool {
	pa, pb := strings.SplitN(a, "-", 2), strings.SplitN(b, "-", 2)
	na, nb := strings.Split(pa[0], "."), strings.Split(pb[0], ".")
	for i := 0; i < 3; i++ {
		x, _ := strconv.Atoi(na[i])
		y, _ := strconv.Atoi(nb[i])
		if x != y {
			return x > y
		}
	}
	return a > b
}

// Default returns the version used where an Environment names none. It is
// empty when none is set, or when the one that was set is no longer there.
// A default whose installation is incomplete is still the default: using it
// fails with what to do about it.
func (s *Store) Default() (string, error) {
	b, err := os.ReadFile(filepath.Join(s.Dir, defaultFile))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if !ValidVersion(v) {
		return "", nil
	}
	if _, err := os.Lstat(filepath.Join(s.Dir, v)); err != nil {
		return "", nil
	}
	return v, nil
}

// SetDefault makes an installed version the default.
func (s *Store) SetDefault(version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.release(version); err != nil {
		return err
	}
	before, _ := s.Default()
	if err := s.writeDefault(version); err != nil {
		return err
	}
	// The version it takes over from is no longer wanted for itself. Not
	// knowing that costs disk space and nothing else.
	retired := without(s.Retired(), version)
	if before != "" && before != version {
		retired = append(without(retired, before), before)
	}
	s.writeRetired(retired)
	return nil
}

// retiredFile lists, one to a line, the versions that were the default and
// were replaced by another.
const retiredFile = "retired"

// maxRetired bounds the list. The oldest entries go first.
const maxRetired = 64

// Retired returns the installed versions that were once the default and no
// longer are. Nothing asked for them since, so they can go once nothing
// runs them.
func (s *Store) Retired() []string {
	b, err := os.ReadFile(filepath.Join(s.Dir, retiredFile))
	if err != nil || len(b) > 64<<10 {
		return nil
	}
	def, _ := s.Default()
	var out []string
	for _, v := range strings.Fields(string(b)) {
		if !ValidVersion(v) || v == def {
			continue
		}
		if _, err := os.Lstat(filepath.Join(s.Dir, v)); err != nil {
			continue
		}
		out = append(without(out, v), v)
	}
	return out
}

func (s *Store) writeRetired(list []string) error {
	if len(list) > maxRetired {
		list = list[len(list)-maxRetired:]
	}
	tmp := filepath.Join(s.Dir, ".tmp-retired-"+random())
	if err := os.WriteFile(tmp, []byte(strings.Join(list, "\n")+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.Dir, retiredFile))
}

func without(list []string, version string) []string {
	out := []string{}
	for _, v := range list {
		if v != version {
			out = append(out, v)
		}
	}
	return out
}

func (s *Store) writeDefault(version string) error {
	tmp := filepath.Join(s.Dir, ".tmp-default-"+random())
	if err := os.WriteFile(tmp, []byte(version+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.Dir, defaultFile))
}

// defaultIfNone is called with s.mu held.
func (s *Store) defaultIfNone(version string) error {
	if v, err := s.Default(); err != nil || v != "" {
		return err
	}
	return s.writeDefault(version)
}

// Remove deletes an installed version, complete or not. The default version
// is kept: another one is made the default first. Whether the version is
// still being run is for the caller to find out, with inUse. That question
// can take a while, and only this one version is held meanwhile.
func (s *Store) Remove(ctx context.Context, version string, inUse func() (bool, error)) error {
	if !ValidVersion(version) {
		return fmt.Errorf("%w: Claude Code %s is not installed", ErrNotInstalled, version)
	}
	unlock, err := s.lockVersion(ctx, version)
	if err != nil {
		return err
	}
	defer unlock()
	dir := filepath.Join(s.Dir, version)
	if _, err := os.Lstat(dir); err != nil {
		return fmt.Errorf("%w: Claude Code %s is not installed", ErrNotInstalled, version)
	}
	isDefault := func() error {
		if def, _ := s.Default(); def == version {
			return fmt.Errorf("%w: Claude Code %s is the default version. Choose another first with: habitat agent default <version>", ErrInUse, version)
		}
		return nil
	}
	if err := isDefault(); err != nil { // before the slower question
		return err
	}
	if inUse != nil {
		if used, err := inUse(); err != nil {
			return err
		} else if used {
			return fmt.Errorf("%w: Claude Code %s is running in an environment. It reads its program from disk while it runs, so the version stays until it ends", ErrInUse, version)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := isDefault(); err != nil { // it may have become the default meanwhile
		return err
	}
	gone := filepath.Join(s.Dir, ".tmp-removed-"+random())
	if err := os.Rename(dir, gone); err != nil {
		return err
	}
	return os.RemoveAll(gone)
}
