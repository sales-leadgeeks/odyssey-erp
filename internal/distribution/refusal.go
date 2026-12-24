package distribution

import (
	"fmt"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Refusal is an answer that the user can act on. Its text is shown as it is, so it holds
// nothing but what they asked about.
type Refusal struct {
	Kind    error // of internal/shared, which decides the status
	Text    string
	Details map[string]any // further fields of the answer
}

func (r *Refusal) Error() string { return "distribution: " + r.Text }

func (r *Refusal) Unwrap() error { return r.Kind }

// refusef refuses an entry, or, when the text speaks of a status, a change that has come
// too early or too late.
func refusef(format string, args ...any) error {
	kind := shared.ErrInvalidInput
	if strings.Contains(format, "status") {
		kind = shared.ErrConflict
	}
	return &Refusal{Kind: kind, Text: fmt.Sprintf(format, args...)}
}
