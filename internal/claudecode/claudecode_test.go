package claudecode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

var ctx = context.Background()

func TestBuiltInKeyIsThePublishedOne(t *testing.T) {
	keys, err := ReleaseKeys()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.ToUpper(hex.EncodeToString(keys[0].PrimaryKey.Fingerprint)); got != KeyFingerprint {
		t.Errorf("fingerprint %s", got)
	}
}

// site is a release source with one signing key.
type site struct {
	t     *testing.T
	key   *openpgp.Entity
	files map[string][]byte
	srv   *httptest.Server

	mu    sync.Mutex
	hits  map[string]int
	holds map[string]chan struct{} // a path is not answered until its channel is closed
}

func (s *site) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func newSite(t *testing.T) *site {
	key, err := openpgp.NewEntity("Test Release Signing", "", "test@example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &site{t: t, key: key, files: map[string][]byte{}, hits: map[string]int{}, holds: map[string]chan struct{}{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		hold := s.holds[r.URL.Path]
		s.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		if ua := r.Header.Get("User-Agent"); ua != "habitat" {
			t.Errorf("user agent %q", ua)
		}
		b, ok := s.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *site) sign(doc []byte, key *openpgp.Entity) []byte {
	var sig bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sig, key, bytes.NewReader(doc), nil); err != nil {
		s.t.Fatal(err)
	}
	return sig.Bytes()
}

// publish adds a release whose manifest describes the given executable.
func (s *site) publish(version string, binary []byte) {
	sum := sha256.Sum256(binary)
	s.publishManifest(version, fmt.Sprintf(`{"version":%q,"commit":"x","platforms":{
		"linux-test":{"binary":"claude","checksum":%q,"size":%d},
		"linux-other":{"binary":"claude","checksum":%q,"size":1}}}`,
		version, hex.EncodeToString(sum[:]), len(binary), strings.Repeat("0", 64)))
	s.files["/"+version+"/linux-test/claude"] = binary
}

func (s *site) publishManifest(version, doc string) {
	s.files["/"+version+"/manifest.json"] = []byte(doc)
	s.files["/"+version+"/manifest.json.sig"] = s.sign([]byte(doc), s.key)
}

func (s *site) store() *Store {
	st, err := New(s.t.TempDir())
	if err != nil {
		s.t.Fatal(err)
	}
	st.Source, st.Keys, st.Platform, st.HTTP = s.srv.URL, openpgp.EntityList{s.key}, "linux-test", s.srv.Client()
	return st
}

func TestInstall(t *testing.T) {
	s := newSite(t)
	binary := []byte("#!/bin/sh\necho claude\n")
	s.publish("2.1.100", binary)
	s.files["/latest"] = []byte("2.1.100\n")
	st := s.store()

	v, err := st.Resolve(ctx, "latest")
	if err != nil || v != "2.1.100" {
		t.Fatalf("%q, %v", v, err)
	}
	r, err := st.Install(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != v || r.Platform != "linux-test" || r.Size != int64(len(binary)) {
		t.Errorf("%+v", r)
	}
	path := filepath.Join(st.Dir, v, Binary)
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, binary) {
		t.Fatalf("installed file: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o555 {
		t.Errorf("mode %v", fi.Mode())
	}
	// The first version becomes the default; installing again downloads
	// nothing.
	if def, _ := st.Default(); def != v {
		t.Errorf("default %q", def)
	}
	before := s.count("/2.1.100/linux-test/claude")
	if _, err := st.Install(ctx, v); err != nil || s.count("/2.1.100/linux-test/claude") != before {
		t.Errorf("second install: %v, downloaded again: %v", err, s.count("/2.1.100/linux-test/claude") != before)
	}

	s.publish("2.1.101", []byte("newer"))
	if _, err := st.Install(ctx, "2.1.101"); err != nil {
		t.Fatal(err)
	}
	list, def, err := st.List()
	if err != nil || len(list) != 2 || list[0].Version != "2.1.101" || def != "2.1.100" {
		t.Errorf("%+v, default %q, %v", list, def, err)
	}

	// Removing: not the default, not one in use, and then for real.
	if err := st.Remove(ctx, "2.1.100", nil); !errors.Is(err, ErrInUse) {
		t.Errorf("removed the default: %v", err)
	}
	if err := st.Remove(ctx, "2.1.101", func() (bool, error) { return true, nil }); !errors.Is(err, ErrInUse) {
		t.Errorf("removed a version in use: %v", err)
	}
	if err := st.SetDefault("2.1.101"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDefault("9.9.9"); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("default set to a version that is not there: %v", err)
	}
	if err := st.Remove(ctx, "2.1.100", func() (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.Remove(ctx, "2.1.100", nil); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("%v", err)
	}
	if list, def, _ := st.List(); len(list) != 1 || def != "2.1.101" {
		t.Errorf("%+v, default %q", list, def)
	}
	left, _ := os.ReadDir(st.Dir)
	for _, e := range left {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

// Whatever the source serves, nothing is installed unless the manifest is
// signed by the expected key and the executable is the one it describes.
func TestInstallRefusals(t *testing.T) {
	good := []byte("the real thing")
	for name, tc := range map[string]struct {
		break_ func(s *site)
		want   string
	}{
		"manifest changed after signing": {func(s *site) {
			s.files["/1.0.0/manifest.json"] = bytes.Replace(s.files["/1.0.0/manifest.json"], []byte(`"commit":"x"`), []byte(`"commit":"y"`), 1)
		}, "not signed by Anthropic's release key"},
		"signed by another key": {func(s *site) {
			other, _ := openpgp.NewEntity("Someone Else", "", "else@example.invalid", nil)
			s.files["/1.0.0/manifest.json.sig"] = s.sign(s.files["/1.0.0/manifest.json"], other)
		}, "not signed by Anthropic's release key"},
		"no signature": {func(s *site) { delete(s.files, "/1.0.0/manifest.json.sig") }, "not installed without one"},
		"signature is not one": {func(s *site) {
			s.files["/1.0.0/manifest.json.sig"] = []byte("-----BEGIN PGP SIGNATURE-----\n\nAAAA\n-----END PGP SIGNATURE-----\n")
		},
			"not signed by Anthropic's release key"},
		"executable changed":   {func(s *site) { s.files["/1.0.0/linux-test/claude"] = []byte("the fake thing") }, "the checksum is"},
		"executable longer":    {func(s *site) { s.files["/1.0.0/linux-test/claude"] = append([]byte(nil), append(good, "plus"...)...) }, "more than"},
		"executable cut short": {func(s *site) { s.files["/1.0.0/linux-test/claude"] = good[:5] }, "got 5 bytes"},
		"executable missing":   {func(s *site) { delete(s.files, "/1.0.0/linux-test/claude") }, "404"},
		"signed manifest of another version": {func(s *site) {
			s.publish("0.9.0", good)
			s.files["/1.0.0/manifest.json"] = s.files["/0.9.0/manifest.json"]
			s.files["/1.0.0/manifest.json.sig"] = s.files["/0.9.0/manifest.json.sig"]
		}, `is of version "0.9.0"`},
		"platform not published": {func(s *site) {
			s.publishManifest("1.0.0", `{"version":"1.0.0","platforms":{"darwin-arm64":{"binary":"claude","checksum":"`+strings.Repeat("a", 64)+`","size":3}}}`)
		}, "not published for linux-test"},
		"entry with another file name": {func(s *site) {
			s.publishManifest("1.0.0", `{"version":"1.0.0","platforms":{"linux-test":{"binary":"../x","checksum":"`+strings.Repeat("a", 64)+`","size":3}}}`)
		}, "cannot be used"},
		"entry with an absurd size": {func(s *site) {
			s.publishManifest("1.0.0", `{"version":"1.0.0","platforms":{"linux-test":{"binary":"claude","checksum":"`+strings.Repeat("a", 64)+`","size":99999999999}}}`)
		}, "cannot be used"},
	} {
		s := newSite(t)
		s.publish("1.0.0", good)
		tc.break_(s)
		st := s.store()
		_, err := st.Install(ctx, "1.0.0")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if list, def, _ := st.List(); len(list) != 0 || def != "" {
			t.Errorf("%s: something was installed: %+v, default %q", name, list, def)
		}
		left, _ := os.ReadDir(st.Dir)
		if len(left) != 0 {
			t.Errorf("%s: left behind: %v", name, left)
		}
	}
}

func TestResolve(t *testing.T) {
	s := newSite(t)
	s.files["/latest"] = []byte("2.1.345")
	s.files["/stable"] = []byte("<html>not a version</html>")
	st := s.store()
	if v, err := st.Resolve(ctx, ""); err != nil || v != "2.1.345" {
		t.Errorf("%q, %v", v, err)
	}
	if v, err := st.Resolve(ctx, "2.0.1"); err != nil || v != "2.0.1" || s.count("/2.0.1") != 0 {
		t.Errorf("%q, %v", v, err)
	}
	if _, err := st.Resolve(ctx, "stable"); err == nil || !strings.Contains(err.Error(), "did not name a version") {
		t.Errorf("%v", err)
	}
	for _, bad := range []string{"../etc", "2.1", "v2.1.3", "2.1.3/../..", "default", ".tmp-x", "1.2.3 "} {
		if _, err := st.Resolve(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
		if _, err := st.Install(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("install %q: %v", bad, err)
		}
		if err := st.Remove(ctx, bad, nil); !errors.Is(err, ErrNotInstalled) {
			t.Errorf("remove %q: %v", bad, err)
		}
	}
}

func TestNewClearsInterruptedDownloads(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, StoreDir, ".tmp-abc")
	os.MkdirAll(stale, 0o755)
	os.WriteFile(filepath.Join(stale, Binary), []byte("half"), 0o555)
	if _, err := New(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("still there: %v", err)
	}
}

// An installation that is there but not complete is not passed off as one:
// it is refused where it would be used, and installing again repairs it
// from a verified download.
func TestInstallRepairs(t *testing.T) {
	binary := []byte("the real thing")
	for name, damage := range map[string]func(dir string){
		"executable missing": func(dir string) { os.Remove(filepath.Join(dir, Binary)) },
		"executable of another size": func(dir string) {
			os.Chmod(filepath.Join(dir, Binary), 0o755)
			os.WriteFile(filepath.Join(dir, Binary), []byte("short"), 0o555)
		},
		"executable replaced by a link": func(dir string) {
			os.Remove(filepath.Join(dir, Binary))
			os.Symlink("/bin/sh", filepath.Join(dir, Binary))
		},
		"record of another platform": func(dir string) {
			os.Chmod(filepath.Join(dir, releaseFile), 0o644)
			os.WriteFile(filepath.Join(dir, releaseFile), []byte(`{"version":"1.0.0","platform":"linux-other","checksum":"x","size":14}`), 0o444)
		},
		"record missing":                func(dir string) { os.Remove(filepath.Join(dir, releaseFile)) },
		"executable not runnable":       func(dir string) { os.Chmod(filepath.Join(dir, Binary), 0o444) },
		"executable only for its owner": func(dir string) { os.Chmod(filepath.Join(dir, Binary), 0o700) },
		"directory closed to others":    func(dir string) { os.Chmod(dir, 0o700) },
	} {
		s := newSite(t)
		s.publish("1.0.0", binary)
		st := s.store()
		if _, err := st.Install(ctx, "1.0.0"); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(st.Dir, "1.0.0")
		damage(dir)
		if _, err := st.Installed("1.0.0"); !errors.Is(err, ErrDamaged) || !strings.Contains(err.Error(), "habitat agent install 1.0.0") {
			t.Errorf("%s: %v", name, err)
		}
		if list, _, _ := st.List(); len(list) != 0 {
			t.Errorf("%s: listed: %+v", name, list)
		}
		// It is still the default, so that using it says what is wrong.
		if def, _ := st.Default(); def != "1.0.0" {
			t.Errorf("%s: default %q", name, def)
		}
		before := s.count("/1.0.0/linux-test/claude")
		if _, err := st.Install(ctx, "1.0.0"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if s.count("/1.0.0/linux-test/claude") != before+1 {
			t.Errorf("%s: not downloaded again", name)
		}
		got, err := os.ReadFile(filepath.Join(dir, Binary))
		fi, _ := os.Stat(filepath.Join(dir, Binary))
		if fi == nil || fi.Mode().Perm() != 0o555 {
			t.Errorf("%s: executable not runnable after the repair: %v", name, fi)
		}
		if r, ierr := st.Installed("1.0.0"); err != nil || ierr != nil || !bytes.Equal(got, binary) || r.Platform != "linux-test" {
			t.Errorf("%s: not repaired: %v, %v", name, err, ierr)
		}
		left, _ := os.ReadDir(st.Dir)
		if len(left) != 2 { // the version and the default
			t.Errorf("%s: left behind: %v", name, left)
		}
	}
}

// A download that takes long holds up nothing but its own version.
func TestSlowDownloadHoldsOnlyItsVersion(t *testing.T) {
	s := newSite(t)
	s.publish("1.0.0", []byte("one"))
	s.publish("2.0.0", []byte("two"))
	s.publish("3.0.0", []byte("three"))
	st := s.store()
	if _, err := st.Install(ctx, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Install(ctx, "2.0.0"); err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	s.holds["/3.0.0/linux-test/claude"] = hold
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { _, err := st.Install(ctx, "3.0.0"); results <- err }()
	}
	for s.count("/3.0.0/linux-test/claude") == 0 {
		time.Sleep(5 * time.Millisecond)
	}

	done := make(chan error, 1)
	go func() {
		if err := st.SetDefault("2.0.0"); err != nil {
			done <- err
			return
		}
		if err := st.Remove(ctx, "1.0.0", nil); err != nil {
			done <- err
			return
		}
		s.publish("4.0.0", []byte("four"))
		_, err := st.Install(ctx, "4.0.0")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("other versions wait for the slow download")
	}

	// Waiting for the version that is busy ends when the request does.
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := st.Remove(short, "3.0.0", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
	if _, err := st.Install(short, "3.0.0"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}

	// The two installs of the same version share one download.
	close(hold)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if n := s.count("/3.0.0/linux-test/claude"); n != 1 {
		t.Errorf("downloaded %d times", n)
	}
	if list, def, _ := st.List(); len(list) != 3 || def != "2.0.0" {
		t.Errorf("%+v, default %q", list, def)
	}
}

// A request that ends takes its download with it and leaves nothing.
func TestInstallStopsWithItsRequest(t *testing.T) {
	s := newSite(t)
	s.publish("1.0.0", []byte("one"))
	s.holds["/1.0.0/linux-test/claude"] = make(chan struct{})
	st := s.store()
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := st.Install(short, "1.0.0"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	if left, _ := os.ReadDir(st.Dir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}
