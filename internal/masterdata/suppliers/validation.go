package suppliers

import (
	"errors"
	"regexp"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Validate says what is wrong with a supplier, wherever it comes from.
func Validate(sup Supplier) error {
	if strings.TrimSpace(sup.Code) == "" {
		return errors.New("supplier code is required")
	}
	if strings.TrimSpace(sup.Name) == "" {
		return errors.New("supplier name is required")
	}
	if sup.TaxID != "" && !taxNumber.MatchString(sup.TaxID) {
		return &shared.ValidationError{Message: "NPWP terdiri dari 15 atau 16 angka / A tax number has 15 or 16 digits"}
	}
	return nil
}

// taxNumber is an NPWP of the old or the new kind, or a national identity number.
var taxNumber = regexp.MustCompile(`^[0-9]{15,16}$`)
