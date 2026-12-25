package banks

import (
	"errors"
	"regexp"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	groupedByComma = regexp.MustCompile(`^[1-9]\d{0,2}(,\d{3})+(\.\d*)?$`)
	groupedByDot   = regexp.MustCompile(`^[1-9]\d{0,2}(\.\d{3})+,\d*$|^[1-9]\d{0,2}(\.\d{3}){2,}$`)
	commaDecimal   = regexp.MustCompile(`^\d+,\d{1,2}$`)
	eitherMeaning  = regexp.MustCompile(`^[1-9]\d{0,2}\.\d{3}$`)
)

// marked matches an amount that says by a word whether money went out or came in.
var marked = regexp.MustCompile(`(?i)^([^a-z]*[0-9][^a-z]*)(DB|DR|D|CR|C|K)$`)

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

var errAmbiguousAmount = errors.New("banks: amount could be thousands or decimals")

func init() {
	shared.RegisterUserSafeMessage(errAmbiguousAmount, "Jumlah seperti 1.000 dapat berarti seribu atau satu; tulis 1000 atau 1000.00 di berkas / An amount such as 1.000 could be a thousand or one; write 1000 or 1000.00 in the file")
}
