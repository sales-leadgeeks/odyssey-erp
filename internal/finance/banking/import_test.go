package banking

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// read returns the rows of a statement as text, or what is wrong with it.
func read(t *testing.T, name, content string) string {
	t.Helper()
	entries, err := ParseStatement(name, []byte(content), "IDR", 1)
	var wrong *StatementError
	if errors.As(err, &wrong) {
		return "refused: " + strings.Join(wrong.Problems, "; ")
	}
	require.NoError(t, err)
	var rows []string
	for _, entry := range entries {
		require.Equal(t, "IDR", entry.Amount.Currency)
		rows = append(rows, entry.Date.Format(time.DateOnly)+" "+entry.Amount.Amount.Amount+" "+entry.Description+" "+entry.Reference)
	}
	return strings.Join(rows, "\n")
}

func TestStatementsInCSV(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"plain":            {"date,amount,description,reference\n2026-07-01,150000,Customer payment,REF-1\n2026-07-02,-25000,Bank fee,REF-2\n", "2026-07-01 150000 Customer payment REF-1\n2026-07-02 -25000 Bank fee REF-2"},
		"other order":      {"Referensi,Keterangan,Jumlah,Tanggal\nA,Gaji Ibu Sri Wahyuni – Juli,\"1.250,50\",31/07/2026\n", "2026-07-31 1250.50 Gaji Ibu Sri Wahyuni – Juli A"},
		"semicolons":       {"\xef\xbb\xbfTanggal;Keterangan;Jumlah\r\n01/07/2026;Setoran, tunai;1000,5\r\n", "2026-07-01 1000.5 Setoran, tunai "},
		"decimal comma":    {"date,amount\n2026-07-01,\"1234,56\"\n", "2026-07-01 1234.56 Imported bank statement "},
		"thousands":        {"date,amount\n2026-07-01,\"1,234\"\n2026-07-01,\"1.234.567\"\n2026-07-01,\"1,234,567.89\"\n", "2026-07-01 1234 Imported bank statement \n2026-07-01 1234567 Imported bank statement \n2026-07-01 1234567.89 Imported bank statement "},
		"a word for it":    {"date,amount\n2026-07-01,\"100,000.00 DB\"\n2026-07-01,\"5,000.00 CR\"\n", "2026-07-01 -100000.00 Imported bank statement \n2026-07-01 5000.00 Imported bank statement "},
		"two columns":      {"date,description,debit,credit\n2026-07-01,Fee,2500,\n2026-07-02,Deposit,0,9000\n", "2026-07-01 -2500 Fee \n2026-07-02 9000 Deposit "},
		"months first":     {"date,amount\n03/04/2026,1\n03/25/2026,2\n", "2026-03-04 1 Imported bank statement \n2026-03-25 2 Imported bank statement "},
		"days first":       {"date,amount\n03/04/2026,1\n25/03/2026,2\n", "2026-04-03 1 Imported bank statement \n2026-03-25 2 Imported bank statement "},
		"empty line":       {"date,amount\n2026-07-01,1\n,\n\n2026-07-02,2\n", "2026-07-01 1 Imported bank statement \n2026-07-02 2 Imported bank statement "},
		"like a formula":   {"date,amount,description\n2026-07-01,1,=1+1\n", "2026-07-01 1 =1+1 "},
		"two dates":        {"date,tanggal,amount\n2026-07-01,2026-07-02,1\n", "refused: Ada dua kolom"},
		"no date":          {"day,amount\n2026-07-01,1\n", "refused: Kolom tanggal"},
		"no amount":        {"date,debit\n2026-07-01,1\n", "refused: Kolom jumlah"},
		"nothing":          {"date,amount\n", "refused: Berkas tidak memiliki transaksi"},
		"one or thousand":  {"date,amount\n2026-07-01,1.000\n", "refused: Baris 2"},
		"zero":             {"date,amount\n2026-07-01,0.00\n", "refused: Baris 2"},
		"three decimals":   {"date,amount\n2026-07-01,1.2345\n", "refused: Baris 2"},
		"not a number":     {"date,amount\n2026-07-01,NaN\n", "refused: Baris 2"},
		"minus and DB":     {"date,amount\n2026-07-01,-5 DB\n", "refused: Baris 2"},
		"both columns":     {"date,debit,credit\n2026-07-01,1,2\n", "refused: Baris 2"},
		"mixed dates":      {"date,amount\n2026-07-01,1\n2026-07-02,1\n03/07/2026,1\n", "refused: Baris 4: tanggal \"03/07/2026\" tidak dikenali / Line 4: the date \"03/07/2026\" is not known"},
		"every bad line":   {"date,amount\n2026-07-01,x\n2026-07-02,1\n2026-07-03,y\n", "Baris 4"},
		"too short a line": {"date,amount,description\n2026-07-01\n", "refused: Baris 2"},
	} {
		t.Run(name, func(t *testing.T) {
			got := read(t, "statement.csv", tc.content)
			if strings.HasPrefix(tc.want, "refused") || name == "every bad line" {
				require.Contains(t, got, tc.want)
				return
			}
			require.Equal(t, tc.want, got)
		})
	}
	long := read(t, "statement.csv", "date,amount\n"+strings.Repeat("x,y\n", 5000))
	require.Less(t, len(long), 5000, "not every mistake of a file that is all wrong")
}

func TestStatementsInOFX(t *testing.T) {
	file := func(head, rows string) string {
		return "<OFX><CURDEF>" + head + "<BANKTRANLIST>" + rows + "</BANKTRANLIST></OFX>"
	}
	require.Equal(t, "2026-07-03 12000.50 Interest OFX-1\n2026-07-04 -5 Fee OFX-2", read(t, "statement.ofx", file("IDR", "<STMTTRN><DTPOSTED>20260703<TRNAMT>12000.50<FITID>OFX-1<NAME>Interest</STMTTRN><STMTTRN><DTPOSTED>20260704120000[+7:WIB]<TRNAMT>-5<FITID>OFX-2<MEMO>Fee</STMTTRN>")))
	require.Contains(t, read(t, "statement.qfx", file("USD", "<STMTTRN><DTPOSTED>20260703<TRNAMT>1<FITID>A</STMTTRN>")), "This file is in USD, the account in IDR")
	require.Contains(t, read(t, "statement.ofx", file("IDR", "<STMTTRN><DTPOSTED>2026<TRNAMT>1<FITID>A</STMTTRN>")), "refused: Baris 1")
	require.Contains(t, read(t, "statement.ofx", "<OFX></OFX>"), "refused: Berkas OFX")
}

// Rows are the same when they come again, and two equal rows of one statement are two.
func TestRowsAreToldApart(t *testing.T) {
	const file = "date,amount,description\n2026-07-01,-100000,ATM\n2026-07-01,-100000,ATM\n2026-07-01,-50000,ATM\n"
	prints := func() (found []string) {
		entries, err := ParseStatement("s.csv", []byte(file), "IDR", 1)
		require.NoError(t, err)
		for _, entry := range entries {
			found = append(found, entry.Fingerprint)
		}
		return found
	}
	first := prints()
	require.Equal(t, first, prints())
	require.NotEqual(t, first[0], first[1])
	require.NotEqual(t, first[0], first[2])
	padded, err := ParseStatement("s.csv", []byte(strings.ReplaceAll(file, "0,ATM", "0.00,ATM")), "IDR", 1)
	require.NoError(t, err)
	require.Equal(t, first[1], padded[1].Fingerprint, "the same amount, written in another way")
	other, err := ParseStatement("s.csv", []byte(file), "IDR", 2)
	require.NoError(t, err)
	require.NotEqual(t, first[0], other[0].Fingerprint, "another account")
}
