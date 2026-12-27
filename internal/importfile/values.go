package importfile

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// reader turns a cell into the value of its column, or says what is wrong with it.
type reader func(cell) (value, indonesian, english string)

var decimalPlaces = map[Kind]int{Money: 2, Quantity: 4, Rate: 10}

func newReader(column Column) reader {
	var read reader
	switch column.Kind {
	case Money, Quantity, Rate:
		digits := column.Digits
		if digits == 0 {
			digits = 12
		}
		read = func(c cell) (string, string, string) {
			return number(c, decimalPlaces[column.Kind], digits, column.Signed)
		}
	case Whole:
		read = whole
	case Date:
		read = date
	case YesNo:
		read = choice([]Option{
			{Yes, "Ya / Yes", []string{"y", "true", "benar", "1"}},
			{No, "Tidak / No", []string{"n", "t", "false", "salah", "0"}},
		})
	case Choice:
		read = choice(column.Options)
	default:
		longest := column.Longest
		if longest == 0 {
			longest = 200
		}
		read = func(c cell) (string, string, string) { return text(c, longest, column.Lines) }
	}
	return func(c cell) (string, string, string) {
		switch {
		case c.open:
			return "", "selnya berisi rumus tanpa hasil; buka berkasnya di program lembar kerja dan simpan lagi", "the cell has a formula without a result; open the file in the spreadsheet program and save it again"
		case c.broken:
			return "", "selnya berisi kesalahan " + c.text, "the cell has the error " + c.text
		case c.empty():
			return "", "", ""
		case column.Kind != Text && len(c.text) > longestValue:
			return "", "isinya terlalu panjang", "it is too long"
		}
		return read(c)
	}
}

const longestValue = 1000 // of anything that is no text, in bytes

// calculated is a number as a spreadsheet writes one that is too long for its cell. What it was before nobody knows.
var calculated = regexp.MustCompile(`^[+-]?[0-9]([.,][0-9]+)?[eE][+-][0-9]{2,3}$`)

// folded puts one blank where there are several, or one that only looks like it, as text from web pages has.
func folded(value string, lines bool) string {
	var out strings.Builder
	blank := false
	for _, r := range value {
		if r == '\n' || r == '\r' || r == '\t' || !unicode.IsSpace(r) {
			if blank && out.Len() > 0 && (r != '\n' || !lines) {
				out.WriteByte(' ')
			}
			blank = false
			out.WriteRune(r)
			continue
		}
		blank = true
	}
	return out.String()
}

// text keeps a text as it is written, but for its blanks. A number in its place is one that the spreadsheet made of what somebody typed:
// it is taken when the cell shows all of it.
func text(c cell, longest int, lines bool) (string, string, string) {
	if c.truth {
		return "", "selnya berisi TRUE atau FALSE; format kolomnya sebagai teks", "the cell is TRUE or FALSE; format the column as text"
	}
	if len(c.text) > utf8.UTFMax*longest+longestValue { // before anything is done with all of it
		return "", fmt.Sprintf("paling panjang %d karakter", longest), fmt.Sprintf("at most %d characters", longest)
	}
	value := strings.TrimSpace(c.text)
	if c.number {
		var clear bool
		if value, clear = shown(c); !clear {
			return "", fmt.Sprintf("selnya berisi angka %s, yang tidak tampil utuh di lembar kerja; format kolomnya sebagai teks, lalu tulis lagi", c.text), fmt.Sprintf("the cell is the number %s, which the spreadsheet does not show as a whole; format the column as text and write it again", c.text)
		}
	}
	if calculated.MatchString(value) {
		return "", fmt.Sprintf("%s adalah angka yang disingkat lembar kerja, jadi angka aslinya hilang; format kolomnya sebagai teks, lalu tulis lagi", value), fmt.Sprintf("%s is a number that a spreadsheet has shortened, so its digits are lost; format the column as text and write it again", value)
	}
	value = folded(strings.ReplaceAll(value, "\r\n", "\n"), lines)
	for _, r := range value {
		switch {
		case r == '\n' && lines:
		case r == '\n', r == '\t', r == '\r':
			return "", "ada ganti baris atau tab di dalamnya", "it has a line break or a tab in it"
		case r == utf8.RuneError || unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r):
			return "", "ada karakter yang tidak terlihat di dalamnya; ketik lagi", "it has a character in it that cannot be seen; type it again"
		}
	}
	if utf8.RuneCountInString(value) > longest {
		return "", fmt.Sprintf("paling panjang %d karakter", longest), fmt.Sprintf("at most %d characters", longest)
	}
	return value, "", ""
}

var (
	digitsOnly  = regexp.MustCompile(`^-?[0-9]+$`)
	zerosFormat = regexp.MustCompile(`^0+$`)
)

// shown returns the digits of a whole number as its cell shows them, and false where the cell shows something else: a
// number without a format turns into 1.2E+15 after eleven digits, and none has more than fifteen that are certain.
func shown(c cell) (string, bool) {
	stored := strings.TrimSpace(c.text)
	if value, sure := inDigits(stored); sure && !digitsOnly.MatchString(stored) {
		stored = value // 8.12E+10
	}
	digits := strings.TrimPrefix(stored, "-")
	switch {
	case !digitsOnly.MatchString(stored), len(digits) > 15:
		return "", false
	case plainFormat(c.format):
		return stored, len(digits) <= 11
	case zerosFormat.MatchString(c.format):
		if missing := len(c.format) - len(digits); missing > 0 {
			stored = strings.TrimSuffix(stored, digits) + strings.Repeat("0", missing) + digits
		}
		return stored, true
	}
	return "", false
}

// plainFormat is one that shows a number as it is, but shortens it after eleven digits.
func plainFormat(format string) bool {
	return format == "" || format == "@" || strings.EqualFold(format, "general")
}

// tiny says whether a number is as good as zero. No spreadsheet stores one below 1e-308, and all the digits of 1e-1000000 take
// minutes to write out.
func tiny(value string) bool { return hundredsBelow.MatchString(value) }

var hundredsBelow = regexp.MustCompile(`[eE]-0*[1-9][0-9]{2,}$`)

// shortened writes a number as a cell without a format shows it, if that does not show all of it: 1.23457E+14.
func shortened(value string) string {
	if tiny(value) {
		return "0"
	}
	exact, _, err := big.ParseFloat(value, 10, 64, big.ToNearestEven)
	if err != nil {
		return value
	}
	digits, power, _ := strings.Cut(exact.Text('E', 5), "E")
	if strings.Contains(digits, ".") {
		digits = strings.TrimSuffix(strings.TrimRight(digits, "0"), ".")
	}
	return digits + "E" + power
}

// inDigits writes a number of a spreadsheet out. It counts in fifteen digits, and stores 0.1+0.2 as 0.30000000000000004.
func inDigits(stored string) (string, bool) {
	if tiny(stored) {
		return "0", true
	}
	exact, _, err := big.ParseFloat(stored, 10, 64, big.ToNearestEven)
	if err != nil || exact.IsInf() || new(big.Float).Abs(exact).Cmp(big.NewFloat(1e15)) >= 0 {
		return "", false
	}
	rounded, _, _ := big.ParseFloat(exact.Text('g', 15), 10, 64, big.ToNearestEven)
	return rounded.Text('f', -1), true
}

// number reads an amount as the forms do. 30.000 is thirty thousand for one reader and thirty for another; the number
// in a cell of a spreadsheet has no such doubt.
func number(c cell, decimals, digits int, signed bool) (string, string, string) {
	value := strings.TrimSpace(c.text)
	switch {
	case c.truth:
		return "", "selnya berisi TRUE atau FALSE", "the cell is TRUE or FALSE"
	case c.number && dateFormat(c.format):
		return "", "selnya berisi tanggal", "the cell is a date"
	case c.number && strings.Contains(c.format, "%"):
		return "", "selnya berisi persentase", "the cell is a percentage"
	case c.number:
		stored, sure := inDigits(value)
		if !sure {
			return "", fmt.Sprintf("angka %s terlalu besar", value), fmt.Sprintf("the number %s is too large", value)
		}
		value = stored
	default:
		var err error
		if value, err = shared.ParseMoneyText(value); err != nil {
			message := "tulis angka biasa, misalnya 1250.50"
			english := "write a plain number, such as 1250.50"
			if errors.Is(err, shared.ErrUnclearAmount) {
				message, english = "nilai seperti 30.000 tidak jelas: tulis 30000 atau 30.00", "an amount such as 30.000 is unclear: write 30000 or 30.00"
			}
			return "", fmt.Sprintf("%q: %s", short(c.text), message), fmt.Sprintf("%q: %s", short(c.text), english)
		}
	}
	value = Plain(value)
	if !signed && strings.HasPrefix(value, "-") {
		return "", "tidak boleh kurang dari nol", "it cannot be less than zero"
	}
	before, after, _ := strings.Cut(strings.TrimPrefix(value, "-"), ".")
	if len(after) > decimals {
		return "", fmt.Sprintf("%s: paling banyak %d angka di belakang koma", value, decimals), fmt.Sprintf("%s: at most %d decimals", value, decimals)
	}
	if len(before) > digits {
		return "", fmt.Sprintf("angka %s terlalu besar", value), fmt.Sprintf("the number %s is too large", value)
	}
	return value, "", ""
}

// Plain writes a decimal without zeros that say nothing, so that 10, 10.0 and 010 are the same.
func Plain(value string) string {
	sign := ""
	if strings.HasPrefix(value, "-") {
		sign, value = "-", value[1:]
	}
	if strings.Contains(value, ".") {
		value = strings.TrimSuffix(strings.TrimRight(value, "0"), ".")
	}
	if value = strings.TrimLeft(value, "0"); value == "" || value[0] == '.' {
		value = "0" + value
	}
	if value == "0" {
		return value
	}
	return sign + value
}

func whole(c cell) (string, string, string) {
	return number(c, 0, 9, false)
}

var (
	dayFirst  = regexp.MustCompile(`^([0-9]{1,2})[/.-]([0-9]{1,2})[/.-]([0-9]{4})$`)
	firstDay  = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	lastDay   = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
	dateParts = regexp.MustCompile(`"[^"]*"|\\.|\[[^\]]*\]`)
)

// dateFormat reports whether a format shows a number as a date.
func dateFormat(format string) bool {
	first, _, _ := strings.Cut(strings.ToLower(dateParts.ReplaceAllString(format, "")), ";")
	return !strings.HasPrefix(first, "general") && strings.ContainsAny(first, "ymd")
}

// date reads a day. In 03/04/2026 nobody knows which one is the month.
func date(c cell) (string, string, string) {
	value := strings.TrimSpace(c.text)
	wrong := func() (string, string, string) {
		return "", fmt.Sprintf("tanggal %q tidak dikenali; tulis 2026-12-31", short(value)), fmt.Sprintf("the date %q is not known; write 2026-12-31", short(value))
	}
	var day time.Time
	switch {
	case c.truth:
		return wrong()
	case c.number:
		stored, sure := inDigits(value)
		whole, _, _ := strings.Cut(stored, ".") // behind it is the time of the day
		serial, err := strconv.Atoi(whole)
		if !sure || err != nil || !dateFormat(c.format) || serial < 61 || serial > 200000 {
			return wrong()
		}
		start := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
		if c.early {
			start = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		day = start.AddDate(0, 0, serial)
	default:
		var err error
		if day, err = time.Parse(time.DateOnly, value); err == nil {
			break
		}
		parts := dayFirst.FindStringSubmatch(value)
		if parts == nil {
			return wrong()
		}
		first, _ := strconv.Atoi(parts[1])
		second, _ := strconv.Atoi(parts[2])
		if first <= 12 && second <= 12 && first != second {
			return "", fmt.Sprintf("tanggal %q dapat berarti dua hari yang berbeda; tulis 2026-12-31", value), fmt.Sprintf("the date %q can mean two different days; write 2026-12-31", value)
		}
		if first <= 12 && second > 12 { // the month comes first
			parts[1], parts[2] = parts[2], parts[1]
		}
		if day, err = time.Parse("2-1-2006", parts[1]+"-"+parts[2]+"-"+parts[3]); err != nil {
			return wrong()
		}
	}
	if day.Before(firstDay) || day.After(lastDay) {
		return wrong()
	}
	return day.Format(time.DateOnly), "", ""
}

func choice(options []Option) reader {
	known := map[string]string{}
	for _, option := range options {
		known[plain(option.Value)], known[plain(option.Label)] = option.Value, option.Value
		for _, word := range append(strings.Split(option.Label, " / "), option.Also...) {
			known[plain(word)] = option.Value
		}
	}
	return func(c cell) (string, string, string) {
		if value, found := known[plain(c.text)]; found {
			return value, "", ""
		}
		var indonesian, english []string
		for _, option := range options {
			one, two, found := strings.Cut(option.Label, " / ")
			if !found {
				two = one
			}
			indonesian, english = append(indonesian, one), append(english, two)
		}
		return "", fmt.Sprintf("%q bukan salah satu dari: %s", short(c.text), strings.Join(indonesian, ", ")), fmt.Sprintf("%q is none of: %s", short(c.text), strings.Join(english, ", "))
	}
}
