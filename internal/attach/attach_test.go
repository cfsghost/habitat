package attach

import "testing"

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
