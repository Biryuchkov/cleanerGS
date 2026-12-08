package util

import (
	"regexp"
	"strings"
	"testing"
)

func TestVersionIsSemver(t *testing.T) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`).MatchString(Version()) {
		t.Errorf("версия %q не соответствует MAJOR.MINOR.PATCH", Version())
	}
	if s := VersionString("prog"); !strings.HasPrefix(s, "prog версия "+Version()) {
		t.Errorf("неожиданная строка версии: %s", s)
	}
}

func TestParseList(t *testing.T) {
	cases := map[string]string{
		"a":           "a",
		"a,b":         "a,b",
		" a , b ;c d": "a,b,c,d",
		"a,,b,a":      "a,b",
		"":            "",
		" , ; ":       "",
		"ws1,\nws2\n": "ws1,ws2",
	}
	for in, want := range cases {
		if got := strings.Join(ParseList(in), ","); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
