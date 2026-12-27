package messaging

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

// gap is a place in a text that is filled in: {{1}} or {{title}}.
var gap = regexp.MustCompile(`\{\{\s*([A-Za-z0-9_]+)\s*\}\}`)

func gaps(text string) []string {
	var found []string
	for _, one := range gap.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(found, one[1]) {
			found = append(found, one[1])
		}
	}
	return found
}

// known are what the gaps of a notice can be, in the order in which numbers name them.
var known = []string{"title", "text", "link"}

const longestBody = 1024 // of a message, with what is filled in

// unfit says why a template cannot carry a code, or a notice, or nothing if it can. base is the address of this program.
func unfit(t connectors.MessageTemplate, code bool, base string) string {
	switch {
	case t.Status != connectors.TemplateApproved:
		return "Meta belum atau tidak lagi menyetujuinya / Meta has not approved it, or does not any more"
	case code != (t.Category == "AUTHENTICATION"):
		if code {
			return "Untuk kode dibutuhkan templat kategori Authentication / A code needs a template of the category Authentication"
		}
		return "Templat kategori Authentication hanya untuk kode / Templates of the category Authentication are for codes only"
	case t.Other || t.Media != "" || len(gaps(t.Header)) > 0:
		return "Judul atau bagiannya membutuhkan isi yang tidak dimiliki program ini / Its header or a part of it needs what this program does not have"
	}
	open := 0 // buttons with a gap
	for _, button := range t.Buttons {
		switch filled := len(gaps(button.URL)); {
		case button.Kind == "OTP" && code, filled > 0 && code:
			open++
		case filled == 0 && (button.Kind == "URL" || button.Kind == "QUICK_REPLY" || button.Kind == "PHONE_NUMBER"):
		case filled == 1 && base != "" && strings.HasPrefix(button.URL, base+"/{{"):
			open++
		default:
			return "Tombolnya tidak menuju alamat program ini / Its button does not lead to the address of this program"
		}
	}
	if open > 1 {
		return "Lebih dari satu tombol yang harus diisi / More than one button has to be filled in"
	}
	found := gaps(t.Body)
	if code {
		if len(found) != 1 {
			return "Untuk kode dibutuhkan tepat satu isian / A code needs exactly one placeholder"
		}
		return ""
	}
	for _, name := range found {
		if !slices.Contains(names(t, len(found)), name) {
			return "Isiannya tidak dikenal: pakai {{1}} judul, {{2}} isi, {{3}} tautan / Its placeholders are not known: use {{1}} title, {{2}} text, {{3}} link"
		}
	}
	switch {
	case len(found) == 0 || !slices.Contains(found, names(t, len(found))[0]):
		return "Tidak ada tempat untuk judul: {{1}}, atau {{title}} / There is no place for the title: {{1}}, or {{title}}"
	case base == "" && slices.Contains(found, names(t, len(known))[len(known)-1]):
		return "Program ini tidak punya alamat di internet untuk tautannya / This program has no address on the internet for the link"
	}
	return ""
}

// names are what the gaps may be called. Those with numbers have to be the first ones, as Meta wants all of them in order.
func names(t connectors.MessageTemplate, count int) []string {
	if t.Named {
		return known
	}
	var numbers []string
	for i := range min(count, len(known)) {
		numbers = append(numbers, strconv.Itoa(i+1))
	}
	return numbers
}

// indonesian says which side of a text goes into a template.
func indonesian(t connectors.MessageTemplate) bool {
	return t.Language == "id" || strings.HasPrefix(t.Language, "id_")
}

var spaces = regexp.MustCompile(`\s+`)

// line writes a text of several lines as one: Meta takes no others.
func line(text notifications.Text, inIndonesian bool) string {
	var parts []string
	for one := range strings.Lines(string(text)) {
		id, en := notifications.Text(strings.TrimSpace(one)).Sides()
		if !inIndonesian {
			id = en
		}
		if id = spaces.ReplaceAllString(strings.TrimSpace(id), " "); id != "" {
			parts = append(parts, id)
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, "; ")
}

func short(text string, most int) string {
	if utf8.RuneCountInString(text) <= most {
		return text
	}
	return string([]rune(text)[:max(most-1, 0)]) + "…"
}

// fill puts a notice into a template that fits.
func fill(t connectors.MessageTemplate, base string, msg notifications.OutboundMessage) (values []connectors.TemplateValue, button *connectors.ButtonValue) {
	page := msg.URL
	if !strings.HasPrefix(page, "/") || strings.HasPrefix(page, "//") {
		page = notifications.Inbox
	}
	says := []string{short(line(notifications.Text(msg.Title), indonesian(t)), 200), "", short(base+page, 400)}
	left := longestBody - utf8.RuneCountInString(gap.ReplaceAllString(t.Body, "")) - utf8.RuneCountInString(says[0])
	found := gaps(t.Body)
	named := names(t, len(known))
	if slices.Contains(found, named[2]) {
		left -= utf8.RuneCountInString(says[2])
	}
	says[1] = short(line(msg.Body, indonesian(t)), min(max(left, 1), 700))
	if !t.Named { // in their order, wherever they stand
		slices.Sort(found)
	}
	for _, name := range found {
		value := connectors.TemplateValue{Text: says[slices.Index(named, name)]}
		if t.Named {
			value.Name = name
		}
		values = append(values, value)
	}
	for i, one := range t.Buttons {
		if len(gaps(one.URL)) > 0 {
			button = &connectors.ButtonValue{Index: i, Text: strings.TrimPrefix(page, "/")}
		}
	}
	return values, button
}

// fillCode puts a code into a template that fits. The button that copies it needs it, too.
func fillCode(t connectors.MessageTemplate, code string) (values []connectors.TemplateValue, button *connectors.ButtonValue) {
	value := connectors.TemplateValue{Text: code}
	if t.Named {
		value.Name = gaps(t.Body)[0]
	}
	for i, one := range t.Buttons {
		if one.Kind == "OTP" || len(gaps(one.URL)) > 0 {
			button = &connectors.ButtonValue{Index: i, Text: code}
		}
	}
	return []connectors.TemplateValue{value}, button
}
