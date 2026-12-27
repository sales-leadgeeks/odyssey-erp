package categories

import (
	"errors"
	"strings"
)

// Validate says what is wrong with a category, wherever it comes from.
func Validate(c Category) error {
	if strings.TrimSpace(c.Code) == "" {
		return errors.New("category code is required")
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("category name is required")
	}
	return nil
}
