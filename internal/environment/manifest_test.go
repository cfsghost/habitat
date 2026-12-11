package environment

import (
	"strings"
	"testing"
)

func TestParseManifest(t *testing.T) {
	m, err := ParseManifest([]byte(`
name: web-app
description: The web app
image: habitat-base:dev
agents:
  - type: claude-code
    version: 2.1.341
resources:
  cpus: 1.5
  memory: 4g
`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "web-app" || m.Image != "habitat-base:dev" || m.Resources.CPUs != 1.5 ||
		len(m.Agents) != 1 || m.Agents[0].Version != "2.1.341" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
}

func TestParseManifestRejects(t *testing.T) {
	cases := map[string]struct{ yaml, want string }{
		"no name":          {"image: x", "name is required"},
		"unknown field":    {"name: a\ncolour: red", "colour"},
		"not yet":          {"name: a\nports: [3000]", "not supported by this version"},
		"bad agent":        {"name: a\nagents: [{type: codex}]", "not supported"},
		"duplicate agent":  {"name: a\nagents: [{type: claude-code}, {type: claude-code}]", "more than once"},
		"bad version":      {"name: a\nagents: [{type: claude-code, version: '../x'}]", "version"},
		"version channel":  {"name: a\nagents: [{type: claude-code, version: latest}]", "release number"},
		"mode as option":   {"name: a\nagents: [{type: claude-code, permissionMode: '--x'}]", "permissionMode"},
		"model as option":  {"name: a\nagents: [{type: claude-code, model: '-x'}]", "model"},
		"model with space": {"name: a\nagents: [{type: claude-code, model: 'a b'}]", "model"},
		"too many args":    {"name: a\nagents: [{type: claude-code, args: [" + strings.Repeat("x,", 65) + "]}]", "args"},
		"unknown subfield": {"name: a\nresources: {disk: 1g}", "disk"},
		"negative cpus":    {"name: a\nresources: {cpus: -1}", "negative"},
		"nan cpus":         {"name: a\nresources: {cpus: .nan}", "must be a number"},
		"infinite cpus":    {"name: a\nresources: {cpus: .inf}", "must be a number"},
		"tiny cpus":        {"name: a\nresources: {cpus: 0.001}", "smaller than"},
		"huge cpus":        {"name: a\nresources: {cpus: 1e30}", "too large"},
		"bad memory":       {"name: a\nresources: {memory: lots}", "memory"},
		"image whitespace": {"name: a\nimage: 'a b'", "whitespace"},
		"second document":  {"name: a\n---\nname: a\nbogus: 1", "more than one YAML document"},
		"second doc same":  {"name: a\n---\nname: a", "more than one YAML document"},
		"second doc bad":   {"name: a\n---\n[", "manifest"},
		"not yaml":         {"name: [", "YAML"},
		"not a mapping":    {"- a", "YAML"},
		"too large":        {"name: a\n#" + strings.Repeat("x", MaxManifestSize), "larger"},
	}
	for name, c := range cases {
		_, err := ParseManifest([]byte(c.yaml))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !IsInvalid(err) {
			t.Errorf("%s: error is not marked invalid: %v", name, err)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %q does not mention %q", name, err, c.want)
		}
	}
}

func TestParseManifestAcceptsDocumentMarkers(t *testing.T) {
	for _, in := range []string{"---\nname: a\n", "name: a\n...\n", "---\nname: a\n...\n"} {
		if _, err := ParseManifest([]byte(in)); err != nil {
			t.Errorf("%q rejected: %v", in, err)
		}
	}
}

func TestValidateName(t *testing.T) {
	for _, ok := range []string{"a", "web", "web-app", "a1", "x-1-y", strings.Repeat("a", 63)} {
		if err := ValidateName(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Web", "1a", "-a", "a-", "a_b", "a.b", "a/b", "..", "a b", "ä", strings.Repeat("a", 64)} {
		if err := ValidateName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParseMemory(t *testing.T) {
	good := map[string]int64{
		"": 0, "512m": 512 << 20, "4g": 4 << 30, "4G": 4 << 30, "2gb": 2 << 30,
		"1GiB": 1 << 30, "8388608": 8 << 20, "8192k": 8 << 20, " 1g ": 1 << 30,
	}
	for in, want := range good {
		got, err := ParseMemory(in)
		if err != nil || got != want {
			t.Errorf("ParseMemory(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"4t", "g", "-1g", "1.5g", "1 g", "1m", "5m", "99999999999999999999g", "9223372036854775807g"} {
		if _, err := ParseMemory(bad); err == nil {
			t.Errorf("ParseMemory(%q) accepted", bad)
		}
	}
}

func TestCanTransition(t *testing.T) {
	allowed := map[[2]string]bool{
		{PhasePending, PhaseProvisioning}: true, {PhasePending, PhaseDeleting}: true,
		{PhaseProvisioning, PhaseRunning}: true, {PhaseProvisioning, PhaseFailed}: true,
		{PhaseRunning, PhaseStopped}: true, {PhaseRunning, PhaseFailed}: true, {PhaseRunning, PhaseDeleting}: true,
		{PhaseStopped, PhaseProvisioning}: true, {PhaseStopped, PhaseDeleting}: true,
		{PhaseFailed, PhaseProvisioning}: true, {PhaseFailed, PhaseDeleting}: true,
	}
	phases := []string{PhasePending, PhaseProvisioning, PhaseRunning, PhaseStopped, PhaseFailed, PhaseDeleting}
	for _, from := range phases {
		for _, to := range phases {
			want := from == to || allowed[[2]string{from, to}]
			if got := CanTransition(from, to); got != want {
				t.Errorf("CanTransition(%s, %s) = %v, want %v", from, to, got, want)
			}
		}
	}
	if CanTransition("Nonsense", "Nonsense") || CanTransition(PhaseRunning, "Nonsense") {
		t.Error("unknown phase accepted")
	}
}
