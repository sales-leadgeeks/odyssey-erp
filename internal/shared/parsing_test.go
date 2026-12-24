package shared

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sources returns the Go files of the modules, without tests and generated code.
func sources(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "sqlc/") {
			return err
		}
		source, err := os.ReadFile(path)
		files[filepath.ToSlash(strings.TrimPrefix(path, "../"))] = string(source)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestNumbersAreParsedInOnePlace: strconv.ParseFloat reads NaN and infinities,
// and NaN passes every comparison that is meant to refuse a wrong amount.
func TestNumbersAreParsedInOnePlace(t *testing.T) {
	allowed := map[string]string{
		"shared/amount.go":              "is that place",
		"sales/shared/validate.go":      "refuses what is not finite, with the line in its message",
		"sales/orders/marketplace.go":   "refuses what is not finite, permanently",
		"hr/overtime/handler.go":        "refuses what is not finite",
		"payroll/calculator.go":         "refuses what is not finite",
		"connectors/repository.go":      "refuses what is not finite, and reads a NUMERIC",
		"hr/expenses/service.go":        "the text has been validated",
		"hr/performance/reviews.go":     "the text matches a pattern of digits",
		"app/distribution.go":           "reads a NUMERIC",
		"finance/banking/service.go":    "reads an exact amount",
		"finance/forecasting/domain.go": "reads an exact amount",
	}
	call := regexp.MustCompile(`strconv\.ParseFloat\(([^\n]*)`)
	for path, source := range sources(t) {
		for _, m := range call.FindAllStringSubmatch(source, -1) {
			if allowed[path] == "" && !strings.Contains(m[1], ".String(), 64)") {
				t.Errorf("%s: strconv.ParseFloat(%s: use ParseAmount or ParseOptionalAmount", path, m[1])
			}
		}
	}
}

// TestCSVCellsAreNeutralised: text that people enter must not become a formula
// in the spreadsheet of whoever opens the file.
func TestCSVCellsAreNeutralised(t *testing.T) {
	allowed := map[string]string{
		"analytics/export/csv.go": "periods and numbers only",
		"hr/reports/handler.go":   "a closure passes every cell on; the other Write sends the file",
	}
	write := regexp.MustCompile(`(?:writer|csv|w)\.Write\((\[\]string\{[^"]|[a-z])`)
	for path, source := range sources(t) {
		if path == "shared/csvsafe.go" || !strings.Contains(source, "csv.NewWriter(") {
			continue
		}
		if allowed[path] == "" && write.MatchString(strings.ReplaceAll(source, "Write(header)", "")) {
			t.Errorf("%s writes cells without shared.WriteCSVRow", path)
		}
	}
}
