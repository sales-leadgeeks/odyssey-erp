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
				return nil, fmt.Errorf("invalid date format %q: %w", dateStr, err)
			}
		}

		desc := strings.TrimSpace(record[1])
		amount, err := statementAmount(record[2])
		if err != nil {
			row, _ := reader.FieldPos(2)
			return nil, fmt.Errorf("line %d: amount %q: %w", row, record[2], err)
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
	groupedByComma = regexp.MustCompile(`^\d{1,3}(,\d{3})+(\.\d*)?$`)
	groupedByDot   = regexp.MustCompile(`^\d{1,3}(\.\d{3})+,\d*$|^\d{1,3}(\.\d{3}){2,}$`)
	commaDecimal   = regexp.MustCompile(`^\d+,\d{1,2}$`)
	eitherMeaning  = regexp.MustCompile(`^[1-9]\d{0,2}\.\d{3}$`)
)

// statementAmount reads an amount as banks write it: 1,000.50 and 1.000,50, with
// or without a sign. What could be a thousand or one is refused, for a guess
// would be wrong by a thousand.
func statementAmount(raw string) (float64, error) {
	text := strings.ReplaceAll(strings.TrimSpace(raw), " ", "")
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign = "-"
	}
	text = strings.TrimLeft(text, "+-")
	switch {
	case groupedByComma.MatchString(text):
		text = strings.ReplaceAll(text, ",", "")
	case groupedByDot.MatchString(text):
		text = strings.ReplaceAll(strings.ReplaceAll(text, ".", ""), ",", ".")
	case commaDecimal.MatchString(text):
		text = strings.ReplaceAll(text, ",", ".")
	case eitherMeaning.MatchString(text):
		return 0, errAmbiguousAmount
	}
	text = strings.TrimSuffix(text, ".")
	if strings.HasPrefix(text, ".") {
		text = "0" + text
	}
	return shared.ParseAmount(sign + text)
}

var errAmbiguousAmount = errors.New("banks: amount could be thousands or decimals")

func init() {
	shared.RegisterUserSafeMessage(errAmbiguousAmount, "Jumlah seperti 1.000 dapat berarti seribu atau satu; tulis 1000 atau 1000.00 di berkas / An amount such as 1.000 could be a thousand or one; write 1000 or 1000.00 in the file")
}
