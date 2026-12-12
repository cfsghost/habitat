package main

import "testing"

func TestPlain(t *testing.T) {
	for in, want := range map[string]string{
		`not found: no environment named "nope"`:                       `no environment named "nope"`,
		`conflict: environment "idle" is not running (Stopped)`:        `environment "idle" is not running (Stopped)`,
		`invalid: refused by the helper: no such session: "99"`:        `no such session: "99"`,
		"flag provided but not defined: -bogus\nusage:":                "unknown option --bogus\nusage:",
		"flag needs an argument: -name\nusage:":                        "option --name needs a value\nusage:",
		`the helper in environment "web" does not answer`:              `the helper in environment "web" does not answer`,
		`deleting "idle" removes its workspace: not found: stays here`: `deleting "idle" removes its workspace: not found: stays here`,
	} {
		if got := plain(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}
