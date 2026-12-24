package banks

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type ParsedStatementLine struct {
	Date        time.Time
	Description string
	Amount      float64
	Reference   string
}

// ParseCSV parses a standard bank statement CSV format.
// Expected format: Date (YYYY-MM-DD), Description, Amount (positive/negative), Reference
func ParseCSV(r io.Reader) ([]ParsedStatementLine, error) {
	reader := csv.NewReader(r)

	// Read header
	if _, err := reader.Read(); err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("empty CSV file")
		}
		return nil, fmt.Errorf("failed to read header: %w", err)
	}

	var lines []ParsedStatementLine

	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read line: %w", err)
		}

		if len(record) < 4 {
			continue // Skip malformed lines
		}

		dateStr := strings.TrimSpace(record[0])
		date, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			// Try another common format DD/MM/YYYY
			date, err = time.Parse("02/01/2006", dateStr)
			if err != nil {
				return nil, lineError(reader, 0, fmt.Errorf("date %q: %w", dateStr, errStatementDate))
			}
		}

		desc := strings.TrimSpace(record[1])
		amount, err := statementAmount(record[2])
		if err != nil {
			return nil, lineError(reader, 2, fmt.Errorf("amount %q: %w", record[2], err))
		}

		ref := strings.TrimSpace(record[3])

		lines = append(lines, ParsedStatementLine{
			Date:        date,
			Description: desc,
			Amount:      amount,
			Reference:   ref,
		})
	}

	return lines, nil
}

var (
	groupedByComma = regexp.MustCompile(`^[1-9]\d{0,2}(,\d{3})+(\.\d*)?$`)
	groupedByDot   = regexp.MustCompile(`^[1-9]\d{0,2}(\.\d{3})+,\d*$|^[1-9]\d{0,2}(\.\d{3}){2,}$`)
	commaDecimal   = regexp.MustCompile(`^\d+,\d{1,2}$`)
	eitherMeaning  = regexp.MustCompile(`^[1-9]\d{0,2}\.\d{3}$`)
)

// marked matches an amount that says by a word whether money went out or came in.
var marked = regexp.MustCompile(`(?i)^([^a-z]*[0-9][^a-z]*)(DB|DR|D|CR|C|K)$`)

func statementAmount(raw string) (float64, error) {
	text, err := StatementAmount(raw)
	if err != nil {
		return 0, err
	}
	return shared.ParseAmount(text)
}

// StatementAmount reads an amount as banks write it, as exact text: 1,000.50 and
// 1.000,50, with or without a sign, or with DB for money that went out and CR for money
// that came in. What could be a thousand or one is refused, for a guess would be wrong by
// a thousand.
func StatementAmount(raw string) (string, error) {
	text := strings.ReplaceAll(strings.TrimSpace(raw), " ", "")
	sign := ""
	if word := marked.FindStringSubmatch(text); word != nil {
		if text = word[1]; text[0] == '-' || text[0] == '+' {
			return "", shared.ErrInvalidAmount // said twice, and perhaps not the same
		}
		if strings.HasPrefix(strings.ToUpper(word[2]), "D") {
			text = "-" + text
		}
	}
	if text != "" && (text[0] == '-' || text[0] == '+') {
		sign, text = strings.TrimPrefix(text[:1], "+"), text[1:]
	}
	if strings.HasPrefix(text, "-") {
		return "", shared.ErrInvalidAmount
	}
	switch {
	case groupedByComma.MatchString(text):
		text = strings.ReplaceAll(text, ",", "")
	case groupedByDot.MatchString(text):
		text = strings.ReplaceAll(strings.ReplaceAll(text, ".", ""), ",", ".")
	case commaDecimal.MatchString(text):
		text = strings.ReplaceAll(text, ",", ".")
	case eitherMeaning.MatchString(text):
		return "", errAmbiguousAmount
	}
	text = strings.TrimSuffix(text, ".")
	if strings.HasPrefix(text, ".") {
		text = "0" + text
	}
	return shared.ParseAmountText(sign + text)
}

var (
	errAmbiguousAmount = errors.New("banks: amount could be thousands or decimals")
	errStatementDate   = errors.New("banks: date is not in a known format")
)

// LineError is what is wrong with a line of a statement.
type LineError struct {
	Line int
	Err  error
}

func (e *LineError) Error() string { return fmt.Sprintf("line %d: %v", e.Line, e.Err) }
func (e *LineError) Unwrap() error { return e.Err }

func lineError(reader *csv.Reader, field int, err error) error {
	line, _ := reader.FieldPos(field)
	return &LineError{Line: line, Err: err}
}

// importMessage tells the user which line to correct.
func importMessage(err error) string {
	message := shared.UserSafeMessage(err)
	var at *LineError
	if !errors.As(err, &at) {
		return message
	}
	if indonesian, english, both := strings.Cut(message, " / "); both {
		return fmt.Sprintf("Baris %d: %s / Line %d: %s", at.Line, indonesian, at.Line, english)
	}
	return fmt.Sprintf("Baris %d / Line %d: %s", at.Line, at.Line, message)
}

func init() {
	shared.RegisterUserSafeMessage(errStatementDate, "Tanggal ditulis 2026-12-31 atau 31/12/2026 / Dates are written 2026-12-31 or 31/12/2026")
	shared.RegisterUserSafeMessage(errAmbiguousAmount, "Jumlah seperti 1.000 dapat berarti seribu atau satu; tulis 1000 atau 1000.00 di berkas / An amount such as 1.000 could be a thousand or one; write 1000 or 1000.00 in the file")
}
