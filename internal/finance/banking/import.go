package banking

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/banks"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// NormalizedStatementEntry is a normalized statement row ready for persistence. A feed
// tells its rows apart by External, a number that the provider gives out once, or by
// Fingerprint. Those of a file are compared with what the account has, see known.
type NormalizedStatementEntry struct {
	Date        time.Time
	Amount      automation.ExactAmount
	Description string
	Reference   string
	External    string
	Fingerprint string
	numbered    bool // the bank gives out Reference once
}

// StatementError says what is wrong with a file, by line where there is one. A file with
// any mistake is not imported at all.
type StatementError struct{ Problems []string }

func (e *StatementError) Error() string {
	return "banking: statement: " + strings.Join(e.Problems, "; ")
}

func refuseFile(text string) error { return &StatementError{Problems: []string{text}} }

const mostProblems = 20

func (e *StatementError) add(line int, indonesian, english string) {
	switch {
	case len(e.Problems) < mostProblems:
		e.Problems = append(e.Problems, fmt.Sprintf("Baris %d: %s / Line %d: %s", line, indonesian, line, english))
	case len(e.Problems) == mostProblems:
		e.Problems = append(e.Problems, "Dan baris lain / And other lines")
	}
}

// ParseStatement normalizes a CSV, OFX, or QFX statement artifact without
// persisting anything. Feed adapters use this same parser as manual imports so
// automated transport cannot introduce a second amount/date interpretation.
func ParseStatement(filename string, content []byte, currency string) ([]NormalizedStatementEntry, error) {
	if bytes.ContainsRune(content, 0) {
		return nil, refuseFile("Berkas ini bukan teks biasa; simpan sebagai CSV UTF-8 / This file is not plain text; save it as CSV UTF-8")
	}
	if !utf8.Valid(content) {
		if hasUTF8(content) {
			return nil, refuseFile("Berkas ini berisi karakter yang rusak; simpan lagi sebagai CSV UTF-8 / This file has broken characters; save it again as CSV UTF-8")
		}
		// Older programs of Windows write Western text in one byte per character.
		decoded, err := charmap.Windows1252.NewDecoder().Bytes(content)
		if err != nil {
			return nil, refuseFile("Berkas ini tidak dapat dibaca; simpan sebagai CSV UTF-8 / This file cannot be read; save it as CSV UTF-8")
		}
		content = decoded
	}
	name := strings.ToLower(filename)
	if strings.HasSuffix(name, ".ofx") || strings.HasSuffix(name, ".qfx") {
		return parseOFX(content, currency)
	}
	return parseCSV(content, currency)
}

// hasUTF8 reports whether a text has characters that only UTF-8 writes so. It is then not
// one of an older encoding.
func hasUTF8(content []byte) bool {
	for len(content) > 0 {
		char, size := utf8.DecodeRune(content)
		if size > 1 && char != utf8.RuneError {
			return true
		}
		content = content[size:]
	}
	return false
}

// The columns of a statement, by the names that banks give them.
var columnNames = map[string][]string{
	"date":        {"date", "tanggal", "transaction date", "tanggal transaksi"},
	"amount":      {"amount", "jumlah", "nominal"},
	"debit":       {"debit", "debet", "withdrawal"},
	"credit":      {"credit", "kredit", "deposit"},
	"sign":        {"d/k", "d/c", "db/cr", "dr/cr", "dk", "debit/kredit", "debit/credit", "debet/kredit"},
	"description": {"description", "deskripsi", "memo", "narration", "keterangan"},
	"reference":   {"reference", "referensi", "fitid", "id", "no. referensi"},
}

// findColumns returns the place of each column, -1 for one that is not there. A name that
// appears twice is refused: either could be meant.
func findColumns(header []string) (map[string]int, error) {
	places := map[string]int{}
	for column, names := range columnNames {
		places[column] = -1
		for place, name := range header {
			if !slices.Contains(names, strings.ToLower(strings.TrimSpace(name))) {
				continue
			}
			if places[column] >= 0 {
				return nil, refuseFile(fmt.Sprintf("Ada dua kolom untuk hal yang sama: %q dan %q / Two columns mean the same: %q and %q", header[places[column]], name, header[places[column]], name))
			}
			places[column] = place
		}
	}
	switch {
	case places["date"] < 0:
		return nil, refuseFile("Kolom tanggal (tanggal atau date) tidak ada / There is no column for the date (tanggal or date)")
	case places["amount"] >= 0 && (places["debit"] >= 0 || places["credit"] >= 0):
		return nil, refuseFile("Ada kolom jumlah dan juga kolom debit atau kredit; hapus salah satunya / There is a column for the amount and also one for debit or credit; remove one of them")
	case places["amount"] < 0 && (places["debit"] < 0 || places["credit"] < 0):
		return nil, refuseFile("Kolom jumlah tidak ada: jumlah atau amount, atau debit dan kredit / There is no column for the amount: jumlah or amount, or debit and credit")
	}
	return places, nil
}

func parseCSV(content []byte, currency string) ([]NormalizedStatementEntry, error) {
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	first, _, _ := bytes.Cut(content, []byte("\n"))
	reader := csv.NewReader(bytes.NewReader(content))
	reader.FieldsPerRecord = -1
	for _, separator := range ";\t" { // spreadsheets write these where the comma is decimal
		if bytes.Count(first, []byte(string(separator))) > bytes.Count(first, []byte(string(reader.Comma))) {
			reader.Comma = separator
		}
	}
	reader.TrimLeadingSpace = reader.Comma != '\t' // it would skip empty fields between tabs
	header, err := reader.Read()
	if err != nil {
		return nil, refuseFile("Berkas CSV kosong atau tidak dapat dibaca / The CSV file is empty or cannot be read")
	}
	places, err := findColumns(header)
	if err != nil {
		return nil, err
	}
	type row struct {
		line   int
		fields []string
	}
	var rows []row
	for {
		record, err := reader.Read()
		if err != nil {
			var broken *csv.ParseError
			if errors.As(err, &broken) {
				return nil, refuseFile(fmt.Sprintf("Baris %d tidak dapat dibaca / Line %d cannot be read", broken.Line, broken.Line))
			}
			break
		}
		line, _ := reader.FieldPos(0)
		if strings.TrimSpace(strings.Join(record, "")) != "" {
			rows = append(rows, row{line, record})
		}
	}
	if len(rows) == 0 {
		return nil, refuseFile("Berkas tidak memiliki transaksi / The file has no transactions")
	}
	field := func(r row, column string) string {
		if place := places[column]; place >= 0 && place < len(r.fields) {
			return strings.TrimSpace(r.fields[place])
		}
		return ""
	}
	all := make([][]string, len(rows))
	for i, r := range rows {
		all[i] = r.fields
	}
	if err := findSign(header, places, all); err != nil {
		return nil, err
	}
	dates := make([]string, len(rows))
	for i, r := range rows {
		dates[i] = field(r, "date")
	}
	layout := dateLayout(dates)
	twoDays := layout == shortYear && yearFirst(dates)
	problems := &StatementError{}
	entries := make([]NormalizedStatementEntry, 0, len(rows))
	for _, r := range rows {
		entry := NormalizedStatementEntry{Description: field(r, "description"), Reference: field(r, "reference")}
		if len(r.fields) < len(header) {
			problems.add(r.line, "kolomnya kurang", "columns are missing")
			continue
		}
		// An amount such as 1,500.00 without quotes is two fields.
		if strings.TrimSpace(strings.Join(r.fields[len(header):], "")) != "" {
			problems.add(r.line, "kolomnya lebih banyak dari judulnya; beri tanda kutip pada jumlah yang memakai koma", "it has more fields than the header; put quotes around amounts with a comma")
			continue
		}
		if entry.Date, err = time.Parse(layout, field(r, "date")); err != nil {
			problems.add(r.line, fmt.Sprintf("tanggal %q tidak dikenali", field(r, "date")), fmt.Sprintf("the date %q is not known", field(r, "date")))
			continue
		}
		indonesian, english := oddDate(entry.Date)
		if twoDays || layout == shortYear && entry.Date.Before(time.Now().AddDate(-2, 0, 0)) {
			indonesian, english = "dapat berarti dua hari yang berbeda", "can mean two different days"
		}
		if english != "" {
			problems.add(r.line, fmt.Sprintf("tanggal %q %s; tulis 2026-12-31", field(r, "date"), indonesian), fmt.Sprintf("the date %q %s; write 2026-12-31", field(r, "date"), english))
			continue
		}
		if reader.Comma == ',' && (splitAmount(r.fields, places["amount"]) || splitAmount(r.fields, places["credit"]) || places["credit"] != places["debit"]+1 && splitAmount(r.fields, places["debit"])) {
			problems.add(r.line, "jumlahnya terpotong oleh koma; beri tanda kutip, misalnya \"1,500.00\", atau tulis 1.00 bila memang satu", "a comma seems to cut the amount in two; put it in quotes, as \"1,500.00\", or write 1.00 if it is one")
			continue
		}
		amount := field(r, "amount")
		if places["sign"] >= 0 {
			word, known := signOf(field(r, "sign"))
			if !known {
				problems.add(r.line, "tidak jelas apakah uangnya masuk atau keluar (DB atau CR)", "it does not say whether the money came in or went out (DB or CR)")
				continue
			}
			// An amount with a sign of its own has to agree.
			if negative := strings.HasPrefix(amount, "-"); negative && word == "CR" || strings.HasPrefix(amount, "+") && word == "DB" {
				problems.add(r.line, fmt.Sprintf("tanda jumlah %s bertentangan dengan %s", amount, field(r, "sign")), fmt.Sprintf("the sign of %s contradicts %s", amount, field(r, "sign")))
				continue
			}
			amount = strings.TrimLeft(amount, "+-") + word
		}
		if places["amount"] < 0 {
			if amount, err = inOrOut(field(r, "debit"), field(r, "credit")); err != nil {
				problems.add(r.line, "isi salah satu saja: debit atau kredit", "fill in one of debit and credit")
				continue
			}
		}
		if entry.Amount, err = parseStatementAmount(amount, currency); err != nil {
			indonesian, english, _ := strings.Cut(amountProblem(err), " / ")
			problems.add(r.line, fmt.Sprintf("%q: %s", amount, indonesian), fmt.Sprintf("%q: %s", amount, english))
			continue
		}
		if entry.Description == "" {
			entry.Description = noDescription
		}
		entries = append(entries, entry)
	}
	if len(problems.Problems) > 0 {
		return nil, problems
	}
	return entries, nil
}

// splitAmount reports whether a comma without quotes seems to have cut the amount at a
// place, such as 1,500.00, into several fields. Without decimals nobody can tell.
func splitAmount(fields []string, place int) bool {
	if place < 0 || place >= len(fields) || !cutBefore.MatchString(strings.TrimSpace(fields[place])) {
		return false
	}
	for _, next := range fields[place+1:] {
		if next = strings.TrimSpace(next); cutAfter.MatchString(next) {
			return true
		} else if !cutBetween.MatchString(next) {
			break
		}
	}
	return false
}

var (
	cutBefore  = regexp.MustCompile(`^[-+]?[1-9]\d{0,2}$`)
	cutBetween = regexp.MustCompile(`^\d{3}$`)
	cutAfter   = regexp.MustCompile(`^\d{3}\.\d{1,2}$`)
)

// signs are the words for money that went out (DB) or came in (CR).
var signs = map[string]string{
	"DB": "DB", "DR": "DB", "DEBIT": "DB", "DEBET": "DB", "KELUAR": "DB", "CR": "CR", "CREDIT": "CR", "KREDIT": "CR", "MASUK": "CR",
	"D": "DB", "OUT": "DB", "-": "DB", "K": "CR", "C": "CR", "IN": "CR", "+": "CR",
}

// plainSigns are the words that say nothing else than that.
var plainSigns = map[string]bool{"DB": true, "DR": true, "DEBIT": true, "DEBET": true, "KELUAR": true, "CR": true, "CREDIT": true, "KREDIT": true, "MASUK": true}

// signOf reads a word for money that went out (DB) or came in (CR).
func signOf(word string) (string, bool) {
	sign, known := signs[strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(word), "."))]
	return sign, known
}

// signTitles are other titles under which banks say it, or something else.
var signTitles = []string{"", "type", "tipe", "jenis", "mutasi", "transaction type", "jenis transaksi", "tipe transaksi", "jenis mutasi",
	"posisi", "arah", "direction", "tanda", "sign", "k/d", "c/d", "d/c indicator", "debit/credit indicator"}

// findSign finds the column that says whether money went out or came in. Passing over one
// would turn payments into receipts, so a column that may be one is used or refused, never
// ignored: used when it has a fitting title and nothing but words for it, refused when it
// has another title, other words as well, or a fitting title above words that are not known
// next to amounts without any sign. Letters and dashes under another title mean anything;
// they are refused only when they would say that money went out and nothing else does.
func findSign(header []string, places map[string]int, rows [][]string) error {
	if places["amount"] < 0 {
		places["sign"] = -1 // the columns for debit and credit say it
		return nil
	}
	signed := false
	for _, row := range rows {
		if place := places["amount"]; place < len(row) {
			amount := strings.ToUpper(strings.TrimSpace(row[place]))
			signed = signed || strings.HasPrefix(amount, "-") || strings.HasSuffix(amount, "DB") || strings.HasSuffix(amount, "DR")
		}
	}
	taken := map[int]bool{}
	for _, place := range places {
		taken[place] = true
	}
	for place, name := range header {
		if taken[place] {
			continue
		}
		words, others, plain := map[string]bool{}, false, false
		for _, row := range rows {
			if place >= len(row) || strings.TrimSpace(row[place]) == "" {
				continue
			}
			word := strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(row[place]), "."))
			if signs[word] == "" {
				others = true
				continue
			}
			words[word] = true
			plain = plain || plainSigns[word]
		}
		out := words["D"] || words["OUT"] || words["-"] && len(words) > 1
		fits := slices.Contains(signTitles, strings.ToLower(strings.TrimSpace(name)))
		switch {
		case len(words) == 0 && !others, // empty
			!fits && !plain && (signed || others || !out),
			len(words) == 0 && (signed || !fits), // a kind of transaction
			fits && others && !plain && signed:   // the same, with a letter among them
			continue
		case fits && !others && (len(words) > 1 || !words["-"]) && places["sign"] < 0:
			places["sign"] = place
			continue
		}
		return refuseFile(fmt.Sprintf("Kolom %q mungkin menyatakan uang masuk atau keluar. Isi seluruhnya dengan DB atau CR dan beri judul D/K, atau hapus kolomnya / The column %q may say whether money came in or went out. Fill all of it with DB or CR under the title D/K, or remove it", name, name))
	}
	return nil
}

// oddDate says what is wrong with a date that no current statement has: one in the future,
// wherever the bank is, or many years ago. Either shows that day, month and year were
// taken for each other.
func oddDate(date time.Time) (indonesian, english string) {
	switch today := shared.BusinessToday(); {
	case date.After(today.AddDate(0, 0, 1)):
		return "belum terjadi", "is in the future"
	case date.Before(today.AddDate(-10, 0, 0)):
		return "sudah lebih dari sepuluh tahun", "is more than ten years ago"
	}
	return "", ""
}

// inOrOut makes one amount of two columns, of which the bank fills one: debit is money
// that left the account.
func inOrOut(debit, credit string) (string, error) {
	empty := func(text string) bool { return strings.Trim(text, "0.,- ") == "" }
	switch {
	case empty(debit) && !empty(credit):
		return credit, nil
	case !empty(debit) && empty(credit):
		return strings.TrimPrefix(debit, "-") + "DB", nil
	}
	return "", ErrAmount
}

const shortYear = "02/01/06"

// dateLayout finds the one way in which all dates of a file are written. Days come before
// months unless one of the dates would then not exist. Reading every date on its own would
// take 03/04 and 03/25 of one file differently.
func dateLayout(dates []string) string {
	layouts := []string{"2006-01-02", "20060102", "02/01/2006", "02-01-2006", "02.01.2006", shortYear, "2 Jan 2006", "01/02/2006"}
	for _, layout := range layouts {
		if !slices.ContainsFunc(dates, func(text string) bool { _, err := time.Parse(layout, text); return err != nil }) {
			return layout
		}
	}
	// Nothing fits all: the lines that do not fit the best one are named.
	best, most := layouts[0], -1
	for _, layout := range layouts {
		fitting := 0
		for _, text := range dates {
			if _, err := time.Parse(layout, text); err == nil {
				fitting++
			}
		}
		if fitting > most {
			best, most = layout, fitting
		}
	}
	return best
}

// yearFirst reports whether dates such as 26/07/01 all read as recent days with the year in
// front: the first of July 2026 for some, and the 26th of July 2001 for others.
func yearFirst(dates []string) bool {
	return !slices.ContainsFunc(dates, func(text string) bool {
		date, err := time.Parse("06/01/02", text)
		_, odd := oddDate(date)
		return err != nil || odd != "" || date.Before(time.Now().AddDate(-2, 0, 0))
	})
}

// ofxStatement is the start of the statement of one account.
var ofxStatement = regexp.MustCompile(`(?i)<(CC)?STMTRS>`)

var ofxField = regexp.MustCompile(`(?is)<([A-Z0-9]+)>([^<\r\n]+)`)

func ofxFields(part []byte) map[string]string {
	fields := make(map[string]string)
	for _, match := range ofxField.FindAllSubmatch(part, -1) {
		fields[strings.ToUpper(string(match[1]))] = strings.TrimSpace(string(match[2]))
	}
	return fields
}

func parseOFX(content []byte, currency string) ([]NormalizedStatementEntry, error) {
	parts := bytes.Split(content, []byte("<STMTTRN>"))
	if len(parts) < 2 {
		return nil, refuseFile("Berkas OFX tidak memiliki transaksi / The OFX file has no transactions")
	}
	if len(ofxStatement.FindAll(content, -1)) > 1 {
		return nil, refuseFile("Berkas ini berisi mutasi beberapa rekening; unduh satu berkas per rekening / This file has the statements of several accounts; download one file per account")
	}
	for _, field := range ofxField.FindAllSubmatch(content, -1) {
		if own := strings.TrimSpace(string(field[2])); strings.EqualFold(string(field[1]), "CURDEF") && !strings.EqualFold(own, currency) {
			return nil, refuseFile(fmt.Sprintf("Berkas ini dalam %s, rekening ini dalam %s / This file is in %s, the account in %s", own, currency, own, currency))
		}
	}
	entries := make([]NormalizedStatementEntry, 0, len(parts)-1)
	problems := &StatementError{}
	for i, body := range parts[1:] {
		for _, end := range []string{"</STMTTRN>", "</BANKTRANLIST>"} {
			body, _, _ = bytes.Cut(body, []byte(end))
		}
		fields := ofxFields(body)
		posted := fields["DTPOSTED"] // 20260703, or with a time and zone behind
		date, err := time.Parse("20060102", posted[:min(8, len(posted))])
		if err != nil {
			problems.add(i+1, fmt.Sprintf("tanggal %q tidak dikenali", posted), fmt.Sprintf("the date %q is not known", posted))
			continue
		}
		if indonesian, english := oddDate(date); english != "" {
			problems.add(i+1, fmt.Sprintf("tanggal %q %s", posted, indonesian), fmt.Sprintf("the date %q %s", posted, english))
			continue
		}
		amount, err := parseStatementAmount(fields["TRNAMT"], currency)
		if err != nil {
			indonesian, english, _ := strings.Cut(amountProblem(err), " / ")
			problems.add(i+1, fmt.Sprintf("%q: %s", fields["TRNAMT"], indonesian), fmt.Sprintf("%q: %s", fields["TRNAMT"], english))
			continue
		}
		out := strings.HasPrefix(amount.Amount.Amount, "-")
		if kind := strings.ToUpper(fields["TRNTYPE"]); kind == "DEBIT" && !out || kind == "CREDIT" && out {
			problems.add(i+1, fmt.Sprintf("jenisnya %s tetapi jumlahnya %s", kind, fields["TRNAMT"]), fmt.Sprintf("its type is %s but its amount is %s", kind, fields["TRNAMT"]))
			continue
		}
		description := fields["NAME"]
		if description == "" {
			description = fields["MEMO"]
		}
		if description == "" {
			description = noDescription
		}
		// Some banks start their numbers again with every file, so a number alone does
		// not tell which row it is.
		entries = append(entries, NormalizedStatementEntry{Date: date, Amount: amount, Description: description, Reference: fields["FITID"], numbered: fields["FITID"] != ""})
	}
	if len(problems.Problems) > 0 {
		return nil, problems
	}
	return entries, nil
}

func parseStatementAmount(value string, currency string) (automation.ExactAmount, error) {
	text, err := banks.StatementAmount(value)
	if err != nil {
		return automation.ExactAmount{}, err
	}
	if value, err := amountOf(text); err != nil || value.IsZero() {
		return automation.ExactAmount{}, ErrAmount
	}
	amount, err := money.Parse(text, 2)
	if err != nil {
		return automation.ExactAmount{}, ErrAmount
	}
	return automation.ExactAmount{Amount: amount, Currency: currency}, nil
}

func amountProblem(err error) string { return shared.UserSafeMessage(err) }
