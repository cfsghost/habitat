package attach

import (
	"strings"
	"testing"
)

func TestDetachKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		sent   string
		detach bool
	}{
		{"ordinary input", []string{"ls -l\r"}, "ls -l\r", false},
		{"prefix then d", []string{"ab\x1dd"}, "ab", true},
		{"split over two reads", []string{"ab\x1d", "d"}, "ab", true},
		{"input after leaving is dropped", []string{"a\x1ddrm -rf\r"}, "a", true},
		{"prefix twice is one literal", []string{"\x1d\x1dx"}, "\x1dx", false},
		{"prefix then another key sends both", []string{"\x1dq"}, "\x1dq", false},
		{"three prefixes then d", []string{"\x1d\x1d\x1dd"}, "\x1d", true},
		{"d alone", []string{"d"}, "d", false},
		{"prefix held until the next key", []string{"\x1d"}, "", false},
	} {
		var d detacher
		var sent []byte
		detach := false
		for _, c := range tc.chunks {
			out, leave := d.feed([]byte(c))
			sent = append(sent, out...)
			if leave {
				detach = true
				break
			}
		}
		if string(sent) != tc.sent || detach != tc.detach {
			t.Errorf("%s: sent %q, detach %v", tc.name, sent, detach)
		}
	}
}

// A program that asks the terminal to report keys in full, as Claude Code
// does, gets Ctrl-] as an escape sequence and not as one byte. Leaving has
// to work there too.
func TestDetachKeysAsEscapeSequences(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		sent   string
		detach bool
	}{
		{"kitty protocol", []string{"\x1b[93;5u", "d"}, "", true},
		{"kitty protocol, d reported in full", []string{"\x1b[93;5u", "\x1b[100u"}, "", true},
		{"kitty protocol with events", []string{"\x1b[93;5:1u", "\x1b[93;5:3u", "\x1b[57442;1:3u", "\x1b[100;1:1u"}, "\x1b[93;5:3u\x1b[57442;1:3u", true},
		{"kitty protocol with text", []string{"\x1b[93;5u", "\x1b[100;;100u"}, "", true},
		{"num lock on", []string{"\x1b[93;133u", "\x1b[100;129u"}, "", true},
		{"modifyOtherKeys", []string{"\x1b[27;5;93~", "d"}, "", true},
		{"in one piece", []string{"ab\x1b[93;5ud"}, "ab", true},
		{"twice sends one, as typed", []string{"\x1b[93;5u", "\x1b[93;5u", "x"}, "\x1b[93;5ux", false},
		{"another key after it", []string{"\x1b[93;5u", "\x1b[A"}, "\x1b[93;5u\x1b[A", false},
		{"ctrl-d is not d", []string{"\x1b[93;5u", "\x1b[100;5u"}, "\x1b[93;5u\x1b[100;5u", false},
		{"shift-ctrl-] is not the prefix", []string{"\x1b[93;6u", "d"}, "\x1b[93;6ud", false},
		{"] alone", []string{"\x1b[93u", "d"}, "\x1b[93ud", false},
		{"other sequences pass", []string{"\x1b[1;5C\x1b[200~text\x1b[201~\x1b", "\x1b[", "\x1bOA"}, "\x1b[1;5C\x1b[200~text\x1b[201~\x1b\x1b[\x1bOA", false},
		{"a mouse report with d-like numbers", []string{"\x1b[<100;93;5M"}, "\x1b[<100;93;5M", false},
	} {
		var d detacher
		var sent []byte
		detach := false
		for _, c := range tc.chunks {
			out, leave := d.feed([]byte(c))
			sent = append(sent, out...)
			if leave {
				detach = true
				break
			}
		}
		if string(sent) != tc.sent || detach != tc.detach {
			t.Errorf("%s: sent %q, detach %v", tc.name, sent, detach)
		}
	}
}

// run feeds the pieces as separate reads. A piece "<wait>" stands for the
// rest of a sequence not arriving in time.
func run(pieces []string) (sent string, detach bool) {
	var d detacher
	for _, p := range pieces {
		var out []byte
		var leave bool
		if p == "<wait>" {
			if !d.waiting() {
				continue
			}
			out, leave = d.flush()
		} else {
			out, leave = d.feed([]byte(p))
		}
		sent += string(out)
		if leave {
			return sent, true
		}
	}
	return sent, false
}

// A key's sequence can arrive in more than one read.
func TestDetachKeysCutBetweenReads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pieces []string
		sent   string
		detach bool
	}{
		{"the prefix cut", []string{"\x1b", "[93;", "5u", "d"}, "", true},
		{"d cut", []string{"\x1b[93;5u", "\x1b[1", "00u"}, "", true},
		{"both cut, byte by byte", strings.Split("\x1b[93;5u\x1b[100u", ""), "", true},
		{"modifyOtherKeys cut", []string{"\x1b[27;5", ";93~", "d"}, "", true},
		{"another key cut", []string{"a\x1b[", "A", "b"}, "a\x1b[Ab", false},
		{"Escape alone is passed on when nothing follows", []string{"\x1b", "<wait>", "x"}, "\x1bx", false},
		{"Escape alone after the prefix", []string{"\x1d", "\x1b", "<wait>"}, "\x1d\x1b", false},
		{"an unfinished sequence is passed on as it is", []string{"\x1b[93;", "<wait>", "5ud"}, "\x1b[93;5ud", false},
		{"d left over when the wait ends", []string{"\x1d", "\x1b[9", "<wait>"}, "\x1d\x1b[9", false},
		{"Escape then a letter", []string{"\x1bd"}, "\x1bd", false},
		{"not a sequence", []string{"\x1b[\x01", "x"}, "\x1b[\x01x", false},
	} {
		if sent, detach := run(tc.pieces); sent != tc.sent || detach != tc.detach {
			t.Errorf("%s: sent %q, detach %v", tc.name, sent, detach)
		}
	}
}

// Holding Ctrl-] down is one press, not two.
func TestDetachPrefixHeldDown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pieces []string
		sent   string
		detach bool
	}{
		{"held, then d", []string{"\x1b[93;5:1u", "\x1b[93;5:2u", "\x1b[93;5:2u", "\x1b[93;5:3u", "\x1b[100;1:1u"}, "\x1b[93;5:3u", true},
		{"held, then another key", []string{"\x1b[93;5:1u", "\x1b[93;5:2u", "x"}, "\x1b[93;5:1ux", false},
		{"pressed twice", []string{"\x1b[93;5:1u", "\x1b[93;5:3u", "\x1b[93;5:1u", "x"}, "\x1b[93;5:3u\x1b[93;5:1ux", false},
	} {
		if sent, detach := run(tc.pieces); sent != tc.sent || detach != tc.detach {
			t.Errorf("%s: sent %q, detach %v", tc.name, sent, detach)
		}
	}
}

// Pasted text is passed on whole, whatever is in it.
func TestPasteIsNotKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pieces []string
		sent   string
		detach bool
	}{
		{"the keys as bytes", []string{"\x1b[200~a\x1ddb\x1b[201~"}, "\x1b[200~a\x1ddb\x1b[201~", false},
		{"the keys as sequences", []string{"\x1b[200~\x1b[93;5u\x1b[100u\x1b[201~"}, "\x1b[200~\x1b[93;5u\x1b[100u\x1b[201~", false},
		{"over several reads", []string{"\x1b[200~a\x1d", "d", "\x1d", "<wait>", "d\x1b[201~z"}, "\x1b[200~a\x1dd\x1dd\x1b[201~z", false},
		{"the end mark cut", []string{"\x1b[20", "0~\x1dd\x1b[2", "<wait>", "01", "~\x1dd"}, "\x1b[200~\x1dd\x1b[201~", true},
		{"a start mark inside a paste", []string{"\x1b[200~\x1b[200~\x1dd\x1b[201~\x1d", "d"}, "\x1b[200~\x1b[200~\x1dd\x1b[201~", true},
		{"what looks like the end mark", []string{"\x1b[200~\x1b[2x\x1dd\x1b[201~"}, "\x1b[200~\x1b[2x\x1dd\x1b[201~", false},
		{"after the prefix", []string{"\x1d\x1b[200~d\x1b[201~"}, "\x1d\x1b[200~d\x1b[201~", false},
		{"the keys work after a paste", []string{"\x1b[200~x\x1b[201~", "\x1dd"}, "\x1b[200~x\x1b[201~", true},
	} {
		if sent, detach := run(tc.pieces); sent != tc.sent || detach != tc.detach {
			t.Errorf("%s: sent %q, detach %v", tc.name, sent, detach)
		}
	}
}
