package shared

import (
	"encoding/csv"
	"strings"
)

// CSVSafeCell neutralises spreadsheet formula injection (OWASP "CSV
// Injection"). When the cell, after trimming leading spaces, starts with one
// of = + - @ TAB or CR, the original value is prefixed with a single quote so
// spreadsheet applications treat it as text. Other values are returned
// unchanged, and so is a plain negative number: it computes nothing, and as text
// it would be missing from every sum.
func CSVSafeCell(s string) string {
	trimmed := strings.TrimLeft(s, " ")
	if trimmed == "" || plainDecimal.MatchString(s) {
		return s
	}
	switch trimmed[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// WriteCSVRow writes one record with every cell passed through CSVSafeCell.
func WriteCSVRow(w *csv.Writer, cells ...string) error {
	safe := make([]string, len(cells))
	for i, c := range cells {
		safe[i] = CSVSafeCell(c)
	}
	return w.Write(safe)
}
