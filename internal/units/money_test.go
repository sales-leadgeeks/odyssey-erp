package units

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Where a line has a further unit, its quantity and price in the base unit are only to compare with: the price is rounded.
// So whatever multiplies the two also has to know what was written, or say here why it need not.
var knowsBetter = map[string]string{
	"internal/reporting/sql.go m.qty * m.cost":                                 "stock, which is in the base unit",
	"internal/procurement/sourcing_repository.go l.quantity*l.unit_price_base": "compares offers of the pages before the present ones, which have no units",
	"internal/reporting/sql.go l.quantity * l.unit_price":                      "the till, which sells in the base unit",
	"internal/tax/repository.go l.quantity*l.unit_price":                       "the till",
	"internal/pos/history.go l.quantity*l.unit_price":                          "the till",
	"internal/pos/refund.go l.quantity*l.unit_price":                           "the till",
}

func TestMoneyIsMadeOfWhatWasWritten(t *testing.T) {
	product := regexp.MustCompile(`\b(?:\w+\.)?(?:qty|quantity|line_ordered_qty)\s*\*\s*(?:\w+\.)?(?:unit_)?(?:price|cost)(?:_base)?\b`)
	used := map[string]bool{}
	for _, dir := range []string{"internal", "jobs", "cmd", "report", "sql/queries"} {
		require.NoError(t, filepath.WalkDir("../../"+dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() && entry.Name() == "sqlc" {
				return errOr(err, fs.SkipDir)
			}
			if entry.IsDir() || strings.HasSuffix(path, "_test.go") || !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".sql") {
				return nil
			}
			content, err := os.ReadFile(path) // #nosec G304 -- of this repository
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(content), "\n") {
				for _, at := range product.FindAllStringIndex(line, -1) {
					found, before := line[at[0]:at[1]], strings.TrimRight(line[:at[0]], " (")
					if regexp.MustCompile(`(?:written_price(?:, 2\))?|value),$`).MatchString(before) {
						continue // COALESCE(what was written, this)
					}
					name := strings.TrimPrefix(filepath.ToSlash(path), "../../") + " " + found
					if knowsBetter[name] == "" {
						t.Errorf("%s, line %d: %s is not what a line in a further unit costs; see written_qty and written_price", path, i+1, found)
					}
					used[name] = true
				}
			}
			return nil
		}))
	}
	for name := range knowsBetter {
		require.True(t, used[name], "%s is not there any more", name)
	}
}

func errOr(err, other error) error {
	if err != nil {
		return err
	}
	return other
}
