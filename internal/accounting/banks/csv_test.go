package banks

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseCSV(t *testing.T) {
	csvData := `date,description,amount,reference
2023-10-01,Deposit from Client A,150.50,REF-001
2023-10-02,Payment to Vendor B,-50.00,REF-002
`
	reader := strings.NewReader(csvData)

	lines, err := ParseCSV(reader)
	require.NoError(t, err)
	require.Len(t, lines, 2)

	// Verify first line
	require.Equal(t, 2023, lines[0].Date.Year())
	require.Equal(t, time.Month(10), lines[0].Date.Month())
	require.Equal(t, 1, lines[0].Date.Day())
	require.Equal(t, 150.50, lines[0].Amount)
	require.Equal(t, "Deposit from Client A", lines[0].Description)
	require.Equal(t, "REF-001", lines[0].Reference)

	// Verify second line
	require.Equal(t, -50.00, lines[1].Amount)
	require.Equal(t, "Payment to Vendor B", lines[1].Description)
	require.Equal(t, "REF-002", lines[1].Reference)
}

func TestStatementAmountsAsBanksWriteThem(t *testing.T) {
	for text, want := range map[string]float64{
		"1000": 1000, "-1000.50": -1000.5, "+1000.00": 1000, ".50": 0.5, "100.": 100, "1,000,000.25": 1000000.25, "1,000": 1000,
		"1.000.000": 1000000, "-1.250,75": -1250.75, "1.000.000,5": 1000000.5, "12,5": 12.5, "0.125": 0.125, "1 500 000": 1500000,
	} {
		if got, err := statementAmount(text); err != nil || got != want {
			t.Errorf("statementAmount(%q) = %v, %v, want %v", text, got, err, want)
		}
	}
	for _, text := range []string{"", "1.000", "-25.500", "NaN", "Inf", "abc", "1,00,000", "1.00.000", "1e9", "+-500", "--500", "-", "+"} {
		if got, err := statementAmount(text); err == nil {
			t.Errorf("statementAmount(%q) = %v, want an error", text, got)
		}
	}
	_, err := ParseCSV(strings.NewReader("Date,Description,Amount,Reference\n2026-01-02,a,100,r\n2026-01-03,b,1.000,r\n"))
	if message := importMessage(err); !strings.HasPrefix(message, "Baris 3: Jumlah") || !strings.Contains(message, " / Line 3: An amount") {
		t.Errorf("message = %q, want the line in both languages", message)
	}
	_, err = ParseCSV(strings.NewReader("Date,Description,Amount,Reference\nJan 2,a,100,r\n"))
	if message := importMessage(err); !strings.Contains(message, "Line 2: Dates are written") {
		t.Errorf("message = %q, want the line of the date", message)
	}
}
