package termstate

import (
	"strings"
	"testing"
)

func TestTracker(t *testing.T) {
	for _, tc := range []struct {
		name           string
		out            []string
		restore, enter string
	}{
		{"at rest", []string{"hello\r\n\x1b[31mred\x1b[0m\x1b[2J\x1b[H"}, "", ""},
		{"a fullscreen program with full key reports",
			[]string{"\x1b[?1049h\x1b[>1u\x1b[?1000h\x1b[?1006h\x1b[?2004h\x1b[?25ltext"},
			"\x1b[?1000l\x1b[?1006l\x1b[?2004l\x1b[<1u\x1b[?1049l\x1b[?25h\x1b[0m",
			"\x1b[?1049h\x1b[>1u\x1b[?1000h\x1b[?1006h\x1b[?2004h\x1b[?25l"},
		{"it cleaned up after itself",
			[]string{"\x1b[?1049h\x1b[>1u\x1b[?1000;1006h\x1b[?25l", "work", "\x1b[?25h\x1b[?1000;1006l\x1b[<u\x1b[?1049l"}, "", ""},
		{"sequences cut anywhere",
			[]string{"\x1b", "[?10", "49h\x1b[", ">", "3", "u"},
			"\x1b[<1u\x1b[?1049l\x1b[0m", "\x1b[?1049h\x1b[>3u"},
		{"keys on the main screen, then the alternate screen",
			[]string{"\x1b[>1u\x1b[?1049h\x1b[=5u"},
			"\x1b[=0u\x1b[?1049l\x1b[<1u\x1b[0m", "\x1b[>1u\x1b[?1049h\x1b[=5u"},
		{"flags put aside twice, one taken back", []string{"\x1b[>1u\x1b[>3u\x1b[>7u\x1b[<u"}, "\x1b[<2u\x1b[0m", "\x1b[>1u\x1b[>3u"},
		{"more taken back than put aside", []string{"\x1b[>1u\x1b[<5u"}, "", ""},
		{"modifyOtherKeys", []string{"\x1b[>4;2m"}, "\x1b[>4;0m\x1b[0m", "\x1b[>4;2m"},
		{"modifyOtherKeys off again", []string{"\x1b[>4;2m\x1b[>4m"}, "", ""},
		{"an update under way is ended, not resumed", []string{"\x1b[?2026h"}, "\x1b[?2026l\x1b[0m", ""},
		{"other private modes are left alone", []string{"\x1b[?7l\x1b[?12h\x1b[<0;10;5M"}, "", ""},
	} {
		var tr Tracker
		for _, o := range tc.out {
			tr.Write([]byte(o))
		}
		if got := string(tr.Restore()); got != tc.restore {
			t.Errorf("%s: restore %q, want %q", tc.name, got, tc.restore)
		}
		if got := string(tr.Enter()); got != tc.enter {
			t.Errorf("%s: enter %q, want %q", tc.name, got, tc.enter)
		}
		// A terminal brought into the state and out again is at rest.
		var again Tracker
		again.Write(tr.Enter())
		again.Write(tr.Restore())
		if got := string(again.Restore()); got != "" {
			t.Errorf("%s: after enter and restore: %q", tc.name, got)
		}
	}
}

func TestClone(t *testing.T) {
	var a Tracker
	a.Write([]byte("\x1b[?1049h\x1b[>1u\x1b[?10"))
	b := a.Clone()
	b.Write([]byte("00h\x1b[<u\x1b[?1049l"))
	if got := string(a.Restore()); got != "\x1b[<1u\x1b[?1049l\x1b[0m" {
		t.Errorf("the original changed: %q", got)
	}
	if got := string(b.Restore()); got != "\x1b[?1000l\x1b[0m" {
		t.Errorf("the copy: %q", got)
	}
}

// Whatever a program writes, what is kept and what is written for a
// terminal stays small.
func TestStateIsBounded(t *testing.T) {
	var tr Tracker
	for i := 0; i < 100000; i++ {
		tr.Write([]byte("\x1b[>31u\x1b[?1049h\x1b[>99999999999999999999u\x1b[?1049l\x1b[>4;99999999999999999999m"))
	}
	tr.Write([]byte("\x1b[?1049h"))
	const limit = 512
	if n := len(tr.Enter()); n > limit {
		t.Errorf("enter is %d bytes", n)
	}
	if n := len(tr.Restore()); n > limit {
		t.Errorf("restore is %d bytes", n)
	}
	if n := len(tr.keys[0].saved) + len(tr.keys[1].saved); n > 2*maxSaved {
		t.Errorf("%d sets of flags kept", n)
	}
	// Leaving still ends with keys reported the plain way.
	if got := string(tr.Restore()); !strings.Contains(got, "\x1b[<16u\x1b[=0u\x1b[?1049l\x1b[<16u\x1b[=0u") {
		t.Errorf("restore %q", got)
	}
	// Taking everything back clears it.
	tr.Write([]byte("\x1b[<99u\x1b[?1049l\x1b[<99u\x1b[>4;0m"))
	if got := string(tr.Restore()); got != "" {
		t.Errorf("after taking all back: %q", got)
	}
}
