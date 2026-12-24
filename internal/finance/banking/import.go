package banking

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/banks"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// NormalizedStatementEntry is a normalized statement row ready for persistence. Rows are
// told apart by External, a number that the bank gives out once, or by Fingerprint.
type NormalizedStatementEntry struct {
	Date        time.Time
	Amount      automation.ExactAmount
	Description string
	Reference   string
	External    string
	Fingerprint string
	earlier     string // the fingerprint that earlier releases gave it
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
func ParseStatement(filename string, content []byte, currency string, accountID int64) ([]NormalizedStatementEntry, error) {
	name := strings.ToLower(filename)
	if strings.HasSuffix(name, ".ofx") || strings.HasSuffix(name, ".qfx") {
		return parseOFX(content, currency, accountID)
	}
	return parseCSV(content, currency, accountID)
}

// The columns of a statement, by the names that banks give them.
var columnNames = map[string][]string{
	"date":        {"date", "tanggal", "transaction date", "tanggal transaksi"},
	"amount":      {"amount", "jumlah", "nominal"},
	"debit":       {"debit", "debet", "withdrawal"},
	"credit":      {"credit", "kredit", "deposit"},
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
	case places["amount"] < 0 && (places["debit"] < 0 || places["credit"] < 0):
		return nil, refuseFile("Kolom jumlah tidak ada: jumlah atau amount, atau debit dan kredit / There is no column for the amount: jumlah or amount, or debit and credit")
	}
	return places, nil
}

func parseCSV(content []byte, currency string, accountID int64) ([]NormalizedStatementEntry, error) {
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	first, _, _ := bytes.Cut(content, []byte("\n"))
	reader := csv.NewReader(bytes.NewReader(content))
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	for _, separator := range ";\t" { // spreadsheets write these where the comma is decimal
		if bytes.Count(first, []byte(string(separator))) > bytes.Count(first, []byte(string(reader.Comma))) {
			reader.Comma = separator
		}
	}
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
	dates := make([]string, len(rows))
	for i, r := range rows {
		dates[i] = field(r, "date")
	}
	layout := dateLayout(dates)
	problems := &StatementError{}
	entries := make([]NormalizedStatementEntry, 0, len(rows))
	seen := map[string]int{}
	for _, r := range rows {
		entry := NormalizedStatementEntry{Description: field(r, "description"), Reference: field(r, "reference")}
		if len(r.fields) < len(header) {
			problems.add(r.line, "kolomnya kurang", "columns are missing")
			continue
		}
		if entry.Date, err = time.Parse(layout, field(r, "date")); err != nil {
			problems.add(r.line, fmt.Sprintf("tanggal %q tidak dikenali", field(r, "date")), fmt.Sprintf("the date %q is not known", field(r, "date")))
			continue
		}
		amount := field(r, "amount")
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
			entry.Description = "Imported bank statement"
		}
		fingerprint(seen, accountID, &entry)
		entries = append(entries, entry)
	}
	if len(problems.Problems) > 0 {
		return nil, problems
	}
	return entries, nil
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

// dateLayout finds the one way in which all dates of a file are written. Days come before
// months unless that is impossible. Reading every date on its own would take 03/04 and
// 03/25 of one file differently.
func dateLayout(dates []string) string {
	layouts := []string{"2006-01-02", "20060102", "02/01/2006", "02-01-2006", "02.01.2006", "02/01/06", "2 Jan 2006", "01/02/2006"}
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

// fingerprint tells rows apart for which the bank gives no number of its own. The second
// of two equal rows of a statement is another transaction: two withdrawals of the same
// amount on one day. 1000 and 1000.00 are the same amount.
func fingerprint(seen map[string]int, accountID int64, entry *NormalizedStatementEntry) {
	raw := entry.Amount.Amount.Amount
	print := func(amount, reference string) string {
		return generateFingerprint(accountID, entry.Date, amount, reference)
	}
	amount := fx.MustDecimal(raw).Round(2).String()
	entry.Fingerprint = print(amount, entry.Reference)
	seen[entry.Fingerprint]++
	if n := seen[entry.Fingerprint]; n > 1 {
		entry.Fingerprint = print(amount, fmt.Sprintf("%s#%d", entry.Reference, n))
	} else if entry.Reference == "" {
		entry.earlier = print(raw, "")
	}
}

var ofxField = regexp.MustCompile(`(?is)<([A-Z0-9]+)>([^<\r\n]+)`)

func ofxFields(part []byte) map[string]string {
	fields := make(map[string]string)
	for _, match := range ofxField.FindAllSubmatch(part, -1) {
		fields[strings.ToUpper(string(match[1]))] = strings.TrimSpace(string(match[2]))
	}
	return fields
}

func parseOFX(content []byte, currency string, accountID int64) ([]NormalizedStatementEntry, error) {
	parts := bytes.Split(content, []byte("<STMTTRN>"))
	if len(parts) < 2 {
		return nil, refuseFile("Berkas OFX tidak memiliki transaksi / The OFX file has no transactions")
	}
	if own := ofxFields(parts[0])["CURDEF"]; own != "" && !strings.EqualFold(own, currency) {
		return nil, refuseFile(fmt.Sprintf("Berkas ini dalam %s, rekening ini dalam %s / This file is in %s, the account in %s", own, currency, own, currency))
	}
	entries := make([]NormalizedStatementEntry, 0, len(parts)-1)
	seen := map[string]int{}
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
			description = "Imported bank statement"
		}
		entry := NormalizedStatementEntry{Date: date, Amount: amount, Description: description, Reference: fields["FITID"], External: fields["FITID"]}
		if entry.External == "" {
			fingerprint(seen, accountID, &entry)
		}
		entries = append(entries, entry)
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

func generateFingerprint(accountID int64, date time.Time, amount string, reference string) string {
	data := fmt.Sprintf("%d|%s|%s|%s", accountID, date.Format("2006-01-02"), amount, reference)
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}
