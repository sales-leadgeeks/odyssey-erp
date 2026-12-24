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
		if entry.Date.After(tomorrow()) {
			problems.add(r.line, fmt.Sprintf("tanggal %q belum terjadi; tulis 2026-12-31", field(r, "date")), fmt.Sprintf("the date %q is in the future; write 2026-12-31", field(r, "date")))
			continue
		}
		amount := field(r, "amount")
		if places["sign"] >= 0 {
			amount += field(r, "sign")
			if _, known := signs[strings.ToUpper(field(r, "sign"))]; !known {
				problems.add(r.line, "tidak jelas apakah uangnya masuk atau keluar (DB atau CR)", "it does not say whether the money came in or went out (DB or CR)")
				continue
			}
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

// signs are the words for money that went out or came in.
var signs = map[string]bool{"DB": true, "DR": true, "D": true, "CR": true, "K": true, "C": true}

// findSign finds the column that says whether money went out or came in. Banks often give
// it no name. A column with a name that is not known is not taken for one: guessing would
// turn payments around, and passing over it as well.
func findSign(header []string, places map[string]int, rows [][]string) error {
	if places["amount"] < 0 {
		places["sign"] = -1 // the columns for debit and credit say it
		return nil
	}
	taken := map[int]bool{}
	for _, place := range places {
		taken[place] = true
	}
	for place, name := range header {
		if taken[place] {
			continue
		}
		words := 0
		for _, row := range rows {
			if place >= len(row) || strings.TrimSpace(row[place]) == "" {
				continue
			}
			if !signs[strings.ToUpper(strings.TrimSpace(row[place]))] {
				words = 0
				break
			}
			words++
		}
		if words == 0 {
			continue
		}
		if strings.TrimSpace(name) != "" || places["sign"] >= 0 {
			return refuseFile(fmt.Sprintf("Kolom %q berisi DB atau CR; beri judul D/K, atau hapus kolomnya / The column %q says DB or CR; give it the title D/K, or remove it", name, name))
		}
		places["sign"] = place
	}
	return nil
}

// tomorrow is the last day a statement can have, wherever its bank is.
func tomorrow() time.Time { return time.Now().Add(24 * time.Hour) }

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

// dateLayout finds the one way in which all dates of a file are written. Days come before
// months unless a date would then not exist or not have come yet. Reading every date on
// its own would take 03/04 and 03/25 of one file differently.
func dateLayout(dates []string) string {
	layouts := []string{"2006-01-02", "20060102", "02/01/2006", "02-01-2006", "02.01.2006", "02/01/06", "2 Jan 2006", "01/02/2006"}
	future := ""
	for _, layout := range layouts {
		all, past := true, true
		for _, text := range dates {
			date, err := time.Parse(layout, text)
			all, past = all && err == nil, past && !date.After(tomorrow())
		}
		if all && past {
			return layout
		}
		if all && future == "" {
			future = layout
		}
	}
	if future != "" {
		return future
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
		if date.After(tomorrow()) {
			problems.add(i+1, fmt.Sprintf("tanggal %q belum terjadi", posted), fmt.Sprintf("the date %q is in the future", posted))
			continue
		}
		amount, err := parseStatementAmount(fields["TRNAMT"], currency)
		if err != nil {
			indonesian, english, _ := strings.Cut(amountProblem(err), " / ")
			problems.add(i+1, fmt.Sprintf("%q: %s", fields["TRNAMT"], indonesian), fmt.Sprintf("%q: %s", fields["TRNAMT"], english))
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
