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
	entries, err := ParseStatement(name, []byte(content), "IDR")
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
		"plain":              {"date,amount,description,reference\n2026-07-01,150000,Customer payment,REF-1\n2026-07-02,-25000,Bank fee,REF-2\n", "2026-07-01 150000 Customer payment REF-1\n2026-07-02 -25000 Bank fee REF-2"},
		"other order":        {"Referensi,Keterangan,Jumlah,Tanggal\nA,Gaji Ibu Sri Wahyuni – Juli,\"1.250,50\",31/07/2026\n", "2026-07-31 1250.50 Gaji Ibu Sri Wahyuni – Juli A"},
		"semicolons":         {"\xef\xbb\xbfTanggal;Keterangan;Jumlah\r\n01/07/2026;Setoran, tunai;1000,5\r\n", "2026-07-01 1000.5 Setoran, tunai "},
		"decimal comma":      {"date,amount\n2026-07-01,\"1234,56\"\n", "2026-07-01 1234.56 Imported bank statement "},
		"thousands":          {"date,amount\n2026-07-01,\"1,234\"\n2026-07-01,\"1.234.567\"\n2026-07-01,\"1,234,567.89\"\n", "2026-07-01 1234 Imported bank statement \n2026-07-01 1234567 Imported bank statement \n2026-07-01 1234567.89 Imported bank statement "},
		"a word for it":      {"date,amount\n2026-07-01,\"100,000.00 DB\"\n2026-07-01,\"5,000.00 CR\"\n", "2026-07-01 -100000.00 Imported bank statement \n2026-07-01 5000.00 Imported bank statement "},
		"two columns":        {"date,description,debit,credit\n2026-07-01,Fee,2500,\n2026-07-02,Deposit,0,9000\n", "2026-07-01 -2500 Fee \n2026-07-02 9000 Deposit "},
		"months first":       {"date,amount\n03/04/2026,1\n03/25/2026,2\n", "2026-03-04 1 Imported bank statement \n2026-03-25 2 Imported bank statement "},
		"days first":         {"date,amount\n03/04/2026,1\n25/03/2026,2\n", "2026-04-03 1 Imported bank statement \n2026-03-25 2 Imported bank statement "},
		"empty line":         {"date,amount\n2026-07-01,1\n,\n\n2026-07-02,2\n", "2026-07-01 1 Imported bank statement \n2026-07-02 2 Imported bank statement "},
		"like a formula":     {"date,amount,description\n2026-07-01,1,=1+1\n", "2026-07-01 1 =1+1 "},
		"two dates":          {"date,tanggal,amount\n2026-07-01,2026-07-02,1\n", "refused: Ada dua kolom"},
		"no date":            {"day,amount\n2026-07-01,1\n", "refused: Kolom tanggal"},
		"no amount":          {"date,debit\n2026-07-01,1\n", "refused: Kolom jumlah"},
		"nothing":            {"date,amount\n", "refused: Berkas tidak memiliki transaksi"},
		"one or thousand":    {"date,amount\n2026-07-01,1.000\n", "refused: Baris 2"},
		"zero":               {"date,amount\n2026-07-01,0.00\n", "refused: Baris 2"},
		"three decimals":     {"date,amount\n2026-07-01,1.2345\n", "refused: Baris 2"},
		"not a number":       {"date,amount\n2026-07-01,NaN\n", "refused: Baris 2"},
		"minus and DB":       {"date,amount\n2026-07-01,-5 DB\n", "refused: Baris 2"},
		"both columns":       {"date,debit,credit\n2026-07-01,1,2\n", "refused: Baris 2"},
		"mixed dates":        {"date,amount\n2026-07-01,1\n2026-07-02,1\n03/07/2026,1\n", "refused: Baris 4: tanggal \"03/07/2026\" tidak dikenali / Line 4: the date \"03/07/2026\" is not known"},
		"every bad line":     {"date,amount\n2026-07-01,x\n2026-07-02,1\n2026-07-03,y\n", "Baris 4"},
		"unquoted":           {"date,amount,description\n2026-07-01,1,500.00,Payment\n", "refused: Baris 2: kolomnya lebih banyak"},
		"unquoted decimal":   {"tanggal,keterangan,jumlah\n01/07/2026,Bayar,-1,500,000.00\n", "refused: Baris 2: kolomnya lebih banyak"},
		"empty at the end":   {"date,amount\n2026-07-01,1,,\n", "2026-07-01 1 Imported bank statement "},
		"unnamed sign":       {"Tanggal Transaksi,Keterangan,Cabang,Jumlah,,Saldo\n01/07/2026,TRSF,0000,\"100,000.00\",DB,\"900,000.00\"\n02/07/2026,GAJI,0000,\"5,000.00\",CR,\"905,000.00\"\n", "2026-07-01 -100000.00 TRSF \n2026-07-02 5000.00 GAJI "},
		"named sign":         {"Tanggal,Keterangan,Jumlah,D/K\n01/07/2026,x,5,D\n01/07/2026,y,6,K\n", "2026-07-01 -5 x \n2026-07-01 6 y "},
		"sign left out":      {"Tanggal,Jumlah,D/K\n01/07/2026,5,D\n01/07/2026,6,\n", "refused: Baris 3"},
		"sign with a name":   {"Tanggal,Jumlah,Cabang\n01/07/2026,5,DB\n", "refused: Kolom \"Cabang\" mungkin menyatakan"},
		"sign in words":      {"Date,Description,Amount,Type\n2026-07-01,x,5,Debit\n2026-07-01,y,6,CREDIT\n", "2026-07-01 -5 x \n2026-07-01 6 y "},
		"sign in Indonesian": {"Tanggal,Keterangan,Jumlah,Jenis\n01/07/2026,x,5,Keluar\n01/07/2026,y,6,Masuk\n", "2026-07-01 -5 x \n2026-07-01 6 y "},
		"plus and minus":     {"Tanggal,Keterangan,Jumlah,\n01/07/2026,x,5,-\n01/07/2026,y,6,+\n", "2026-07-01 -5 x \n2026-07-01 6 y "},
		"only dashes":        {"Tanggal,Jumlah,\n01/07/2026,5,-\n", "refused: Kolom \"\" mungkin menyatakan"},
		"sign and others":    {"Tanggal,Jumlah,\n01/07/2026,5,DB\n01/07/2026,5,PEND\n", "refused: Kolom \"\" mungkin menyatakan"},
		"a kind, no sign":    {"date,amount,type,branch\n2026-07-01,-5,Transfer,D\n2026-07-01,6,Fee,X\n", "2026-07-01 -5 Imported bank statement \n2026-07-01 6 Imported bank statement "},
		"a kind, unsigned":   {"Tanggal,Jumlah,Jenis\n01/07/2026,5,Uang Keluar\n", "refused: Kolom \"Jenis\" mungkin menyatakan"},
		"signs that agree":   {"Date,Description,Amount,Type\n2026-07-01,x,-100.00,Debit\n2026-07-01,y,+7,Credit\n2026-07-01,z,8,Cr.\n", "2026-07-01 -100.00 x \n2026-07-01 7 y \n2026-07-01 8 z "},
		"signs that do not":  {"Date,Amount,Type\n2026-07-01,-100.00,Credit\n", "refused: Baris 2: tanda jumlah"},
		"letters say out":    {"Date,Amount,Channel\n2026-07-01,100000,D\n2026-07-01,50000,K\n", "refused: Kolom \"Channel\" mungkin menyatakan"},
		"a new title":        {"Date,Amount,Arah\n2026-07-01,100000,OUT\n2026-07-01,50000,IN\n", "2026-07-01 -100000 Imported bank statement \n2026-07-01 50000 Imported bank statement "},
		"signs alone":        {"Date,Amount,Tanda\n2026-07-01,100000,-\n2026-07-01,50000,+\n", "2026-07-01 -100000 Imported bank statement \n2026-07-01 50000 Imported bank statement "},
		"a zero credit":      {"date,debit,credit,balance\n2026-07-01,100.50,0,900.50\n", "2026-07-01 -100.50 Imported bank statement "},
		"cut in three":       {"Date,Amount,Description,Reference\n2026-07-01,1,500,000.00\n", "refused: Baris 2: jumlahnya terpotong"},
		"dashes elsewhere":   {"Date,Amount,No. Cek,Status\n2026-07-01,5,-,C\n", "2026-07-01 5 Imported bank statement "},
		"small amounts":      {"Date,Amount,Balance\n2026-07-01,-100,900\n2026-07-01,-500,014\n", "2026-07-01 -100 Imported bank statement \n2026-07-01 -500 Imported bank statement "},
		"cut credit":         {"date,debit,credit,reference\n2026-07-01,,1,500.00\n", "refused: Baris 2: jumlahnya terpotong"},
		"two digits":         {"date,amount\n26/07/20,5\n", "refused: Baris 2"},
		"cut in two":         {"date,description,amount,reference\n2026-07-01,Payment,1,500.00\n", "refused: Baris 2: jumlahnya terpotong"},
		"small and a number": {"date,description,amount,reference\n2026-07-01,Payment,1.00,500\n", "2026-07-01 1.00 Payment 500"},
		"years ago":          {"date,amount\n26/07/01,5\n", "refused: Baris 2"},
		"a broken byte":      {"date,amount,description\n2026-07-01,1,Caf\xc3\xa9\n2026-07-01,1,x\xff\n", "refused: Berkas ini berisi karakter yang rusak"},
		"three amounts":      {"date,amount,debit,credit\n2026-07-01,2500,2500,0\n", "refused: Ada kolom jumlah dan juga"},
		"tabs":               {"date\tdescription\tdebit\tcredit\n2026-07-01\tFee\t5\t\n2026-07-02\tIn\t\t7\n", "2026-07-01 -5 Fee \n2026-07-02 7 In "},
		"older Windows":      {"date,amount,description\n2026-07-01,1,Caf\xe9\n", "2026-07-01 1 Café "},
		"UTF-16":             {"d\x00a\x00t\x00e\x00", "refused: Berkas ini bukan teks biasa"},
		"grouped zero":       {"date,amount\n2026-07-01,\"0,500\"\n", "refused: Baris 2"},
		"too short a line":   {"date,amount,description\n2026-07-01\n", "refused: Baris 2"},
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

func TestADateIsNotInTheFuture(t *testing.T) {
	coming := time.Now().AddDate(0, 0, 40)
	for name, content := range map[string]string{
		"s.csv": "date,amount\n" + coming.Format(time.DateOnly) + ",1\n",
		"m.csv": "date,amount\n" + coming.Format("02/01/2006") + ",1\n",
		"s.ofx": "<OFX><STMTTRN><DTPOSTED>" + coming.Format("20060102") + "<TRNAMT>1</STMTTRN></OFX>",
	} {
		require.Contains(t, read(t, name, content), "is in the future", "it is not read as another day either")
	}
}

func TestStatementsInOFX(t *testing.T) {
	file := func(head, rows string) string {
		return "<OFX><CURDEF>" + head + "<BANKTRANLIST>" + rows + "</BANKTRANLIST></OFX>"
	}
	require.Equal(t, "2026-07-03 12000.50 Interest OFX-1\n2026-07-04 -5 Fee OFX-2", read(t, "statement.ofx", file("IDR", "<STMTTRN><DTPOSTED>20260703<TRNAMT>12000.50<FITID>OFX-1<NAME>Interest</STMTTRN><STMTTRN><DTPOSTED>20260704120000[+7:WIB]<TRNAMT>-5<FITID>OFX-2<MEMO>Fee</STMTTRN>")))
	require.Contains(t, read(t, "statement.qfx", file("USD", "<STMTTRN><DTPOSTED>20260703<TRNAMT>1<FITID>A</STMTTRN>")), "This file is in USD, the account in IDR")
	require.Contains(t, read(t, "statement.ofx", file("IDR", "<STMTTRN><DTPOSTED>2026<TRNAMT>1<FITID>A</STMTTRN>")), "refused: Baris 1")
	require.Contains(t, read(t, "statement.ofx", "<OFX></OFX>"), "refused: Berkas OFX")
	require.Contains(t, read(t, "statement.ofx", file("IDR", "<STMTTRN><TRNTYPE>DEBIT<DTPOSTED>20260703<TRNAMT>5<FITID>A</STMTTRN>")), "its type is DEBIT")
	require.Equal(t, "2026-07-03 5 Back A", read(t, "statement.ofx", file("IDR", "<STMTTRN><TRNTYPE>FEE<DTPOSTED>20260703<TRNAMT>5<FITID>A<NAME>Back</STMTTRN>")), "a fee can come back")
	one := "<STMTRS><CURDEF>IDR<BANKTRANLIST><STMTTRN><DTPOSTED>20260703<TRNAMT>1<FITID>A</STMTTRN></BANKTRANLIST></STMTRS>"
	require.Contains(t, read(t, "statement.ofx", "<OFX>"+one+"</OFX>"), "2026-07-03 1")
	require.Contains(t, read(t, "statement.ofx", "<OFX>"+one+strings.ReplaceAll(one, "IDR", "USD")+"</OFX>"), "several accounts")
}

// TestTheYearMayStandInFront: 26/07/01 is the first of July 2026 for some banks. Whole files
// that read well both ways are refused.
func TestTheYearMayStandInFront(t *testing.T) {
	for _, day := range []time.Time{time.Now().AddDate(0, 0, -1), time.Now().AddDate(0, -5, 0)} {
		if text := day.Format("06/01/02"); !strings.HasPrefix(read(t, "s.csv", "date,amount\n"+text+",1\n"), "refused") {
			t.Errorf("%s is taken for another day", text)
		}
		other := day.AddDate(0, 0, 10-day.Day()) // no year begins with 10
		if other.After(time.Now()) {
			other = other.AddDate(0, -1, 0)
		}
		require.Equal(t, other.Format(time.DateOnly)+" 1 Imported bank statement ", read(t, "s.csv", "date,amount\n"+other.Format("02/01/06")+",1\n"))
	}
}
