package shared

import (
	"strings"
	"unicode/utf8"
)

// CleanText makes a text from elsewhere, such as the error of a provider, fit for a column:
// valid, without NUL, and at most limit bytes without cutting a letter in half.
func CleanText(text string, limit int) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\x00", "")
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}
