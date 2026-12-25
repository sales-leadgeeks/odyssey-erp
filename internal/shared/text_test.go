package shared

import (
	"testing"
	"unicode/utf8"
)

func TestCleanText(t *testing.T) {
	for _, test := range []struct {
		text  string
		limit int
		want  string
	}{
		{"plain", 10, "plain"},
		{"plain", 3, "pla"},
		{"a\x00b\xff\xfec", 10, "ab\uFFFDc"},
		{"ééé", 3, "é"},
		{"é", 1, ""},
		{"", 0, ""},
	} {
		got := CleanText(test.text, test.limit)
		if got != test.want || !utf8.ValidString(got) {
			t.Errorf("CleanText(%q, %d) = %q, want %q", test.text, test.limit, got, test.want)
		}
	}
}
