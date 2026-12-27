package messaging

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

func TestNumbers(t *testing.T) {
	for typed, want := range map[string]string{"0812-3456-7890": "6281234567890", "+62 (812) 3456.7890": "6281234567890", "006281234567890": "6281234567890", "6281234567890": "6281234567890", "+1 631 555 5555": "16315555555"} {
		number, ok := normal(typed)
		require.True(t, ok, typed)
		require.Equal(t, want, number)
	}
	for _, typed := range []string{"", "12", "0812 abc 7890", "+", "1234567890123456", "+062812345678"} {
		_, ok := normal(typed)
		require.False(t, ok, typed)
	}
	require.Equal(t, "+62•••890", masked("6281234567890"))
}

func body(text string, change ...func(*connectors.MessageTemplate)) connectors.MessageTemplate {
	t := connectors.MessageTemplate{Name: "x", Language: "en", Category: "UTILITY", Status: "APPROVED", Body: text}
	for _, do := range change {
		do(&t)
	}
	return t
}

func TestWhichTemplatesFit(t *testing.T) {
	const base = "https://erp.example.test"
	named := func(t *connectors.MessageTemplate) { t.Named = true }
	code := func(t *connectors.MessageTemplate) { t.Category = "AUTHENTICATION" }
	button := func(kind, url string) func(*connectors.MessageTemplate) {
		return func(t *connectors.MessageTemplate) {
			t.Buttons = append(t.Buttons, connectors.TemplateButton{Kind: kind, URL: url})
		}
	}
	for want, some := range map[string][]connectors.MessageTemplate{
		"":                     {body("a {{1}} b"), body("{{2}} a {{1}} {{3}} b"), body("a {{title}} {{link}} b", named), body("a {{1}} b", button("QUICK_REPLY", "")), body("a {{1}} b", button("URL", base+"/{{1}}")), body("a {{1}} b", button("URL", "https://other.test/"))},
		"approved it":          {body("a {{1}} b", func(t *connectors.MessageTemplate) { t.Status = "PAUSED" })},
		"for codes only":       {body("a {{1}} b", code)},
		"no place for the":     {body("a"), body("a {{text}} b", named)},
		"not known":            {body("a {{1}} {{3}} b"), body("{{1}} {{2}} {{3}} {{4}}"), body("{{title}} {{price}}", named), body("a {{2}} b")},
		"does not lead":        {body("a {{1}} b", button("URL", "https://other.test/{{1}}")), body("a {{1}} b", button("COPY_CODE", "")), body("a {{1}} b", button("URL", base+".evil.test/{{1}}"))},
		"More than one button": {body("a {{1}} b", button("URL", base+"/{{1}}"), button("URL", base+"/{{1}}"))},
		"needs what this":      {body("a {{1}} b", func(t *connectors.MessageTemplate) { t.Header = "{{1}}" }), body("a {{1}} b", func(t *connectors.MessageTemplate) { t.Media = "IMAGE" }), body("a {{1}} b", func(t *connectors.MessageTemplate) { t.Other = true })},
	} {
		for _, one := range some {
			if want == "" {
				require.Empty(t, unfit(one, false, base), one.Body)
			} else {
				require.Contains(t, unfit(one, false, base), want, one.Body)
			}
		}
	}
	require.Contains(t, unfit(body("{{1}} {{2}} {{3}}"), false, ""), "no address on the internet")
	require.Empty(t, unfit(body("{{1}}", code, button("OTP", "")), true, base))
	require.Contains(t, unfit(body("{{1}}"), true, base), "category Authentication")
	require.Contains(t, unfit(body("{{1}} {{2}}", code), true, base), "exactly one")
}

// TestWhatIsFilledIn: one line, in the language of the template, and never more than Meta takes.
func TestWhatIsFilledIn(t *testing.T) {
	msg := notifications.OutboundMessage{Title: "Judul · PT A / Title · PT A", Body: "Satu\t  dua / One\n\nWO-1", URL: "/x?company=7"}
	values, button := fill(body("{{2}} {{1}} {{3}}", func(t *connectors.MessageTemplate) {
		t.Buttons = []connectors.TemplateButton{{Kind: "QUICK_REPLY"}, {Kind: "URL", URL: "https://a.test/{{1}}"}}
	}), "https://a.test", msg)
	require.Equal(t, []connectors.TemplateValue{{Text: "Title · PT A"}, {Text: "One; WO-1"}, {Text: "https://a.test/x?company=7"}}, values)
	require.Equal(t, &connectors.ButtonValue{Index: 1, Text: "x?company=7"}, button)
	in := func(t *connectors.MessageTemplate) { t.Language, t.Named = "id", true }
	values, _ = fill(body("{{text}} {{title}}", in), "", msg)
	require.Equal(t, []connectors.TemplateValue{{Name: "text", Text: "Satu dua; WO-1"}, {Name: "title", Text: "Judul · PT A"}}, values)
	msg.URL, msg.Body, msg.Title = "https://evil.test", "", strings.Repeat("é", 5000)
	values, _ = fill(body("{{1}} {{2}} {{3}}"), "https://a.test", msg)
	require.Equal(t, "https://a.test/notices", values[2].Text)
	require.Equal(t, "-", values[1].Text)
	msg.Body = notifications.Text(strings.Repeat("ü", 5000))
	long := body(strings.Repeat("x", 600) + "{{1}} {{2}} {{3}}")
	values, _ = fill(long, "https://a.test", msg)
	all := 602
	for _, value := range values {
		all += utf8.RuneCountInString(value.Text)
	}
	require.LessOrEqual(t, all, longestBody)
}

func TestEveryReasonHasASentence(t *testing.T) {
	for _, reason := range []string{connectors.ReasonToken, connectors.ReasonPayment, connectors.ReasonAccount, connectors.ReasonLimit, connectors.ReasonPair, connectors.ReasonTemplate, connectors.ReasonRecipient, connectors.ReasonStopped, connectors.ReasonHeld, connectors.ReasonAsleep, connectors.ReasonLate, connectors.ReasonServer, connectors.ReasonUnclear, connectors.ReasonOther} {
		require.Equal(t, 1, strings.Count(sentences[reason], " / "), reason)
	}
	require.Equal(t, sentences[connectors.ReasonOther], sentence("WHATEVER"))
}
