package units

import (
	"errors"
	"strings"
)

// Validate says what is wrong with a unit, wherever it comes from.
func Validate(u Unit) error {
	if strings.TrimSpace(u.Code) == "" {
		return errors.New("unit code is required")
	}
	if strings.TrimSpace(u.Name) == "" {
		return errors.New("unit name is required")
	}
	return nil
}
