package importfile

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

var columns = []Column{
	{Key: "code", Indonesian: "Kode", English: "Code", Needed: true, Longest: 20, Example: "P-001"},
	{Key: "name", Indonesian: "Nama", English: "Name", Needed: true, Example: "Baut / Bolt"},
	{Key: "phone", Indonesian: "Telepon", English: "Phone", Also: []string{"No. HP"}},
	{Key: "price", Indonesian: "Harga", English: "Price", Kind: Money, Example: "1250.50"},
	{Key: "stock", Indonesian: "Stok", English: "Stock", Kind: Quantity},
	{Key: "days", Indonesian: "Hari", English: "Days", Kind: Whole},
	{Key: "since", Indonesian: "Sejak", English: "Since", Kind: Date, Example: "2026-01-31"},
	{Key: "active", Indonesian: "Aktif", English: "Active", Kind: YesNo, Example: "Ya"},
	{Key: "type", Indonesian: "Tipe", English: "Type", Kind: Choice, Options: []Option{{"ASSET", "Aset / Asset", []string{"harta"}}, {"EXPENSE", "Beban / Expense", nil}}},
}

func read(t *testing.T, content string) Table {
	t.Helper()
	table, err := Read(t.Context(), []byte(content), columns, 100)
	require.NoError(t, err)
	return table
}

func TestHeadingsAreClear(t *testing.T) {
	for name, content := range map[string]string{
		"one that is not known":       "Kode;Nama;Hrga\nA;B;1\n",
		"one that is missing":         "Kode;Harga\nA;1\n",
		"the same twice":              "Kode;Nama;Kode\nA;B;C\n",
		"the same in both languages":  "Kode;Nama;Code\nA;B;C\n",
		"the same by its other name":  "Kode;Nama;No. HP;Telepon\nA;B;1;2\n",
		"nothing but headings":        "Kode;Nama\n",
		"nothing":                     "",
		"a binary file":               "Kode;Nama\nA;\x00\n",
		"an old Excel file":           "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1",
		"an archive that is no table": "PK\x03\x04nothing",
		"a quote that does not end":   "Kode;Nama\nA;\"B\n",
	} {
		_, err := Read(t.Context(), []byte(content), columns, 100)
		require.NotEmpty(t, Problems(err), name)
		for _, problem := range Problems(err) {
			require.Contains(t, problem, " / ", name)
		}
	}
	table := read(t, " KODE ;nama / name;No.  hp\nA;B;0812\n")
	require.Equal(t, []string{"A", "B", "0812"}, table.Rows[0].Values[:3])
	require.Equal(t, []string{"Harga / Price", "Stok / Stock", "Hari / Days", "Sejak / Since", "Aktif / Active", "Tipe / Type"}, table.Missing())
}

func TestValuesAreThoseOfTheForms(t *testing.T) {
	for _, test := range []struct{ column, written, want string }{
		{"price", "1250.50", "1250.5"}, {"price", "30000", "30000"}, {"price", "30.000", "!"}, {"price", "1.250,50", "!"}, {"price", "1,250.50", "!"}, {"price", "1e5", "!"},
		{"price", "1.005", "!"}, {"price", "10.123456", "!"}, {"price", "9999999999999", "!"}, {"price", "NaN", "!"}, {"price", "0.00", "0"},
		{"stock", "2.5", "2.5"}, {"stock", "2.125", "!"}, {"stock", "2.1250", "2.125"}, {"stock", "0.125", "0.125"},
		{"days", "30", "30"}, {"days", "30.5", "!"}, {"days", "-1", "!"},
		{"since", "2026-12-31", "2026-12-31"}, {"since", "31/12/2026", "2026-12-31"}, {"since", "12/31/2026", "2026-12-31"}, {"since", "3-3-2026", "2026-03-03"},
		{"since", "03/04/2026", "!"}, {"since", "31/02/2026", "!"}, {"since", "2026-02-30", "!"}, {"since", "0026-12-31", "!"}, {"since", "46022", "!"},
		{"active", "ya", "yes"}, {"active", "NO", "no"}, {"active", "mungkin", "!"},
		{"type", "aset", "ASSET"}, {"type", "Asset", "ASSET"}, {"type", "ASSET", "ASSET"}, {"type", "Harta", "ASSET"}, {"type", "Kas", "!"},
		{"phone", "0812-000", "0812-000"}, {"phone", "+62812", "+62812"}, {"phone", "=1+1", "=1+1"}, {"phone", "12\u200b3", "!"}, {"phone", "12\u00a0", "12"},
		{"code", "123456789012345678901", "!"},
	} {
		headings, values := "Kode;Nama;"+test.column, "A;B;"+test.written
		if test.column == "code" {
			headings, values = "Kode;Nama", test.written+";B"
		}
		for _, c := range columns {
			headings = strings.Replace(headings, ";"+c.Key, ";"+c.English, 1)
		}
		table := read(t, headings+"\n"+values+"\n")
		if test.want == "!" {
			require.Len(t, table.Rows[0].Problems, 1, "%s %q gave %q", test.column, test.written, table.Get(table.Rows[0], test.column))
			require.Empty(t, table.Get(table.Rows[0], test.column))
			continue
		}
		require.Empty(t, table.Rows[0].Problems, "%s %q", test.column, test.written)
		require.Equal(t, test.want, table.Get(table.Rows[0], test.column), "%s %q", test.column, test.written)
	}
}

func TestRowsHaveTheNumbersOfTheSpreadsheet(t *testing.T) {
	table := read(t, "Kode,Nama,Harga\nA,B,1\n\n\"C\",\"D\",2\nE,F,\"30.000\"\nG,H,1,500\n")
	require.Equal(t, []int{2, 4, 5, 6}, []int{table.Rows[0].Line, table.Rows[1].Line, table.Rows[2].Line, table.Rows[3].Line})
	require.Equal(t, 2, table.Wrong())
	require.Contains(t, table.Rows[3].Problems[0], "500")
	_, err := Read(t.Context(), []byte("Kode;Nama\nA;B\nC;D\nE;F\n"), columns, 2)
	require.Contains(t, Problems(err)[0], "paling banyak 2 baris")
	_, err = Read(t.Context(), bytes.Repeat([]byte("a"), Largest+1), columns, 2)
	require.Contains(t, Problems(err)[0], "10 MB")
}

// workbook makes a file as a spreadsheet writes it, with cells such as `<c r="A2" s="1"><v>1</v></c>`.
func book(t *testing.T, sheets ...string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	add := func(name, content string) {
		part, err := archive.Create(name)
		require.NoError(t, err)
		_, err = part.Write([]byte(content))
		require.NoError(t, err)
	}
	names, links := "", ""
	for i, sheet := range sheets {
		names += fmt.Sprintf(`<sheet name="Sheet%d" sheetId="%d" r:id="rId%d"/>`, i+1, i+1, i+1)
		links += fmt.Sprintf(`<Relationship Id="rId%d" Target="worksheets/sheet%d.xml"/>`, i+1, i+1)
		add(fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), `<worksheet><sheetData>`+sheet+`</sheetData></worksheet>`)
	}
	add("xl/workbook.xml", `<workbook><sheets>`+names+`</sheets></workbook>`)
	add("xl/_rels/workbook.xml.rels", `<Relationships>`+links+`</Relationships>`)
	add("xl/sharedStrings.xml", `<sst><si><t>Kode</t></si><si><r><t>Na</t></r><r><t>ma</t></r><rPh><t>x</t></rPh></si><si><t>Telepon</t></si><si><t>Harga</t></si><si><t>Sejak</t></si><si><t>0812 &amp; 0813</t></si></sst>`)
	add("xl/styles.xml", `<styleSheet><numFmts><numFmt numFmtId="164" formatCode="00000"/><numFmt numFmtId="165" formatCode="dd/mm/yyyy;@"/><numFmt numFmtId="166" formatCode="&quot;Rp&quot;#,##0"/></numFmts><cellStyleXfs><xf numFmtId="9"/></cellStyleXfs>
		<cellXfs><xf numFmtId="0"/><xf numFmtId="164"/><xf numFmtId="165"/><xf numFmtId="1"/><xf numFmtId="166"/><xf numFmtId="9"/></cellXfs></styleSheet>`)
	require.NoError(t, archive.Close())
	return buffer.Bytes()
}

const titles = `<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c><c r="C1" t="s"><v>2</v></c><c r="D1" t="s"><v>3</v></c><c r="E1" t="s"><v>4</v></c></row>`

func TestCellsAreWhatTheSpreadsheetShows(t *testing.T) {
	for _, test := range []struct{ column, cell, want string }{
		{"C", `t="s"><v>5</v>`, "0812 & 0813"},
		{"C", `t="inlineStr"><is><t>0812</t></is>`, "0812"},
		{"C", `t="str"><f>B2</f><v>=1</v>`, "=1"},
		{"C", `><v>812</v>`, "812"},
		{"C", `s="1"><v>812</v>`, "00812"},
		{"C", `><v>8.12E10</v>`, "81200000000"},
		{"C", `><v>6281234567890</v>`, "!"}, // shown as 6.28123E+12
		{"C", `s="3"><v>6281234567890</v>`, "6281234567890"},
		{"C", `><v>1.2E+15</v>`, "!"},
		{"C", `s="3"><v>1234567890123456</v>`, "!"}, // the last digit is not what was typed
		{"C", `><v>1.5</v>`, "!"},
		{"C", `s="2"><v>46022</v>`, "!"},
		{"C", `t="b"><v>1</v>`, "!"},
		{"C", `t="e"><v>#N/A</v>`, "!"},
		{"D", `><v>30.125</v>`, "!"},
		{"D", `s="4"><v>30000</v>`, "30000"},
		{"D", `><v>0.30000000000000004</v>`, "0.3"},
		{"D", `s="5"><v>0.11</v>`, "!"},
		{"D", `s="2"><v>46022</v>`, "!"},
		{"D", `t="str"><v>30.000</v>`, "!"},
		{"E", `s="2"><v>46022</v>`, "2025-12-31"},
		{"E", `s="2"><v>46022.75</v>`, "2025-12-31"},
		{"E", `><v>46022</v>`, "!"},
		{"E", `t="d"><v>2025-12-31T00:00:00</v>`, "2025-12-31"},
	} {
		content := book(t, titles+`<row r="7"><c r="A7" t="inlineStr"><is><t>A</t></is></c><c r="B7" t="inlineStr"><is><t>B</t></is></c><c r="`+test.column+`7" `+test.cell+`</c></row>`)
		table, err := Read(t.Context(), content, columns, 100)
		require.NoError(t, err)
		require.Len(t, table.Rows, 1)
		require.Equal(t, 7, table.Rows[0].Line)
		value := table.Get(table.Rows[0], map[string]string{"C": "phone", "D": "price", "E": "since"}[test.column])
		if test.want == "!" {
			require.Len(t, table.Rows[0].Problems, 1, "%s gave %q", test.cell, value)
			continue
		}
		require.Empty(t, table.Rows[0].Problems, test.cell)
		require.Equal(t, test.want, value, test.cell)
	}
}

func TestOneSheet(t *testing.T) {
	row := `<row r="2"><c r="A2" t="inlineStr"><is><t>A</t></is></c><c r="B2" t="inlineStr"><is><t>B</t></is></c></row>`
	table, err := Read(t.Context(), book(t, titles+row, `<row r="1"><c r="A1" s="1"/></row>`), columns, 100)
	require.NoError(t, err, "an empty sheet does not matter")
	require.Len(t, table.Rows, 1)
	_, err = Read(t.Context(), book(t, titles+row, titles+row), columns, 100)
	require.Contains(t, Problems(err)[0], "Sheet2")
	_, err = Read(t.Context(), book(t, titles+strings.Repeat(row, 101)), columns, 100)
	require.Contains(t, Problems(err)[0], "100 baris")
	_, err = Read(t.Context(), book(t, titles+`<row r="2"><c r="ZZZ2" t="inlineStr"><is><t>far</t></is></c></row>`), columns, 100)
	require.Contains(t, Problems(err)[0], "200 kolom")
}

func TestATemplateCanBeFilledIn(t *testing.T) {
	for _, spreadsheet := range []bool{false, true} {
		var file bytes.Buffer
		require.NoError(t, WriteTemplate(&file, spreadsheet, columns))
		table, err := Read(t.Context(), file.Bytes(), columns, 100)
		require.NoError(t, err)
		require.Empty(t, table.Missing())
		require.Len(t, table.Rows, 1)
		require.Len(t, table.Rows[0].Problems, 1, "the example is not a record")
		require.Contains(t, table.Rows[0].Problems[0], "contoh")
	}
	var file bytes.Buffer
	require.NoError(t, WriteTemplate(&file, true, columns))
	filled, err := excelize.OpenReader(&file)
	require.NoError(t, err)
	kind, err := filled.GetCellType("Data", "D2")
	require.NoError(t, err)
	require.Contains(t, []excelize.CellType{excelize.CellTypeUnset, excelize.CellTypeNumber}, kind, "an amount is a number, whatever language the spreadsheet has")
	require.NoError(t, filled.SetCellStr("Data", "A2", "007"))
	require.NoError(t, filled.SetCellValue("Data", "G2", time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC)))
	file.Reset()
	require.NoError(t, filled.Write(&file))
	table, err := Read(t.Context(), file.Bytes(), columns, 100)
	require.NoError(t, err)
	require.Empty(t, table.Rows[0].Problems)
	require.Equal(t, []string{"007", "Baut / Bolt", "", "1250.5", "", "", "2026-04-03", "yes", ""}, table.Rows[0].Values)
}

func TestTheListOfWrongRowsComesBack(t *testing.T) {
	table := read(t, "Kode;Nama;Telepon;Harga\nA;fine;1;1\n=1+1;@name;+62812;30.000\nB;-5;'tis;x\n")
	require.Equal(t, 2, table.Wrong())
	for _, spreadsheet := range []bool{false, true} {
		var file bytes.Buffer
		require.NoError(t, WriteWrong(&file, spreadsheet, table))
		if !spreadsheet {
			for line := range strings.Lines(file.String()) {
				for _, start := range []string{"=", "+", "@"} {
					require.NotContains(t, line, ","+start, "a spreadsheet would calculate it")
				}
			}
		}
		again, err := Read(t.Context(), file.Bytes(), columns, 100)
		require.NoError(t, err)
		require.Len(t, again.Rows, 2)
		for i, row := range again.Rows {
			require.Equal(t, table.Rows[i+1].Written, row.Written)
			require.Equal(t, table.Rows[i+1].Values, row.Values)
		}
	}
}

func TestAFormulaInAListOfWrongRowsIsText(t *testing.T) {
	var file bytes.Buffer
	require.NoError(t, WriteWrong(&file, true, read(t, "Kode;Nama;Harga\n=1+1;B;x\n")))
	made, err := excelize.OpenReader(&file)
	require.NoError(t, err)
	formula, err := made.GetCellFormula("Data", "C2")
	require.NoError(t, err)
	require.Empty(t, formula)
	value, err := made.GetCellValue("Data", "C2")
	require.NoError(t, err)
	require.Equal(t, "=1+1", value)
}

func TestTwentyThousandRowsTakeSeconds(t *testing.T) {
	book := excelize.NewFile()
	stream, err := book.NewStreamWriter("Sheet1")
	require.NoError(t, err)
	require.NoError(t, stream.SetRow("A1", []any{"Kode", "Nama", "Telepon", "Harga", "Stok", "Hari", "Aktif"}))
	const rows = 20000
	for i := range rows {
		require.NoError(t, stream.SetRow(fmt.Sprintf("A%d", i+2), []any{fmt.Sprintf("P-%05d", i), fmt.Sprintf("Product %d", i), "0812", 1250.5, i, 30, "Ya"}))
	}
	require.NoError(t, stream.Flush())
	var file bytes.Buffer
	require.NoError(t, book.Write(&file))
	started := time.Now()
	table, err := Read(t.Context(), file.Bytes(), columns, rows)
	require.NoError(t, err)
	require.Len(t, table.Rows, rows)
	require.Zero(t, table.Wrong())
	t.Logf("%d bytes in %s", file.Len(), time.Since(started))
	require.Less(t, time.Since(started), 20*time.Second)
}

// TestAShortenedNumberIsNoText: a spreadsheet writes 123456789012345 as 1.23457E+14 into a CSV file, and what is left is
// neither an account nor a phone number.
func TestAShortenedNumberIsNoText(t *testing.T) {
	for _, value := range []string{"1.23457E+14", "1,23457E+14", "8.12e+10", "1E+15", " 1.23457E+014 "} {
		table := read(t, "Kode;Nama;Telepon\nA;B;"+value+"\n")
		require.Len(t, table.Rows[0].Problems, 1, value)
		require.Contains(t, table.Rows[0].Problems[0], "a number that a spreadsheet has shortened")
		content := book(t, titles+`<row r="2"><c r="A2" t="inlineStr"><is><t>`+value+`</t></is></c><c r="B2" t="inlineStr"><is><t>B</t></is></c></row>`)
		table, err := Read(t.Context(), content, columns, 100)
		require.NoError(t, err)
		require.Len(t, table.Rows[0].Problems, 1, "as text in a workbook: %s", value)
	}
	for _, code := range []string{"12E3", "1E5", "E+14", "1.2.3E+14", "A1E+14", "12.5E+14"} { // codes that people make
		require.Empty(t, read(t, "Kode;Nama\n"+code+";B\n").Rows[0].Problems, code)
	}
}

// TestBlanksAreFolded, so that a code from a web page is the code.
func TestBlanksAreFolded(t *testing.T) {
	table := read(t, "Kode;Nama\n\u00a0A\u00a0\u202f 1 ;Baut   \u00a0M8\n")
	require.Empty(t, table.Rows[0].Problems)
	require.Equal(t, []string{"A 1", "Baut M8"}, table.Rows[0].Values[:2])
	notes, err := Read(t.Context(), []byte("Notes\n\"one  two \r\n  three\"\n"), []Column{{Key: "notes", Indonesian: "Catatan", English: "Notes", Lines: true}}, 10)
	require.NoError(t, err)
	require.Equal(t, "one two\n three", notes.Rows[0].Values[0])
}

// TestRowsAfterACellWithSeveralLines have the numbers that a spreadsheet gives them.
func TestRowsAfterACellWithSeveralLines(t *testing.T) {
	table := read(t, "Kode,Nama\nA,\"one\ntwo\r\nthree\"\nB,C\n\nD,E\n")
	require.Equal(t, []int{2, 3, 5}, []int{table.Rows[0].Line, table.Rows[1].Line, table.Rows[2].Line})
	_, err := Read(t.Context(), []byte("Kode,Nama\nA,\"one\ntwo\"\nB,C\"D\n"), columns, 10)
	require.Contains(t, Problems(err)[0], "Row 3 cannot be read")
}

// TestAFormulaNeedsItsResult: a program that writes a formula and does not calculate it leaves none.
func TestAFormulaNeedsItsResult(t *testing.T) {
	cells := func(phone string) Table {
		table, err := Read(t.Context(), book(t, titles+`<row r="2"><c r="A2" t="inlineStr"><is><t>A</t></is></c><c r="B2" t="inlineStr"><is><t>B</t></is></c><c r="C2"`+phone+`</c></row>`), columns, 100)
		require.NoError(t, err)
		return table
	}
	for _, without := range []string{`><f>B1&amp;"1"</f>`, ` t="str"><f>B1</f>`, `><f/>`} {
		table := cells(without)
		require.Len(t, table.Rows[0].Problems, 1, without)
		require.Contains(t, table.Rows[0].Problems[0], "a formula without a result")
	}
	require.Empty(t, cells(` t="str"><f>IF(B1="","","x")</f><v></v>`).Rows[0].Problems, "its result is empty")
}

// TestTheListOfWrongRowsHasWhatTheCellsShow, and not what is stored behind it.
func TestTheListOfWrongRowsHasWhatTheCellsShow(t *testing.T) {
	table, err := Read(t.Context(), book(t, titles+`<row r="2"><c r="A2" s="1"><v>123</v></c><c r="C2"><v>123457000000000</v></c><c r="D2"><v>123456789012.5</v></c><c r="E2" t="str"><v>x</v></c></row>`), columns, 100)
	require.NoError(t, err)
	require.Equal(t, []string{"00123", "", "1.23457E+14", "123456789012.5"}, table.Rows[0].Written[:4])
	var file bytes.Buffer
	require.NoError(t, WriteWrong(&file, true, table))
	again, err := Read(t.Context(), file.Bytes(), columns, 100)
	require.NoError(t, err)
	require.Equal(t, "00123", again.Rows[0].Values[0])
	require.Contains(t, strings.Join(again.Rows[0].Problems, " "), "shortened", "it does not come back as a number that somebody has typed")
}

// archive makes a workbook of the given parts, each written as often as it says.
func archive(t *testing.T, parts map[string][3]any) []byte {
	t.Helper()
	var buffer bytes.Buffer
	file := zip.NewWriter(&buffer)
	for name, part := range parts {
		w, err := file.Create(name)
		require.NoError(t, err)
		block := []byte(strings.Repeat(part[1].(string), 1000))
		before, after, _ := strings.Cut(part[0].(string), "|")
		_, _ = w.Write([]byte(before))
		for range part[2].(int) / 1000 {
			_, _ = w.Write(block)
		}
		_, _ = w.Write([]byte(after))
	}
	require.NoError(t, file.Close())
	return buffer.Bytes()
}

// TestASmallFileDoesNotFillTheMemory: what can be packed small is counted when it is unpacked, all of it together, and
// everything is read once.
func TestATinyNumberTakesNoTime(t *testing.T) {
	begun := time.Now()
	for value, want := range map[string]string{"1e-1000000": "0", "-1E-3000000": "0", "0": "0", "1e-3": "0.001", "0.30000000000000004": "0.3", "1e-19": "0.0000000000000000001", "1e-0100": "0"} {
		digits, sure := inDigits(value)
		require.True(t, sure, value)
		require.Equal(t, want, digits, value)
		shortened(value)
	}
	for _, value := range []string{"1e1000000", "1e15", "x"} {
		_, sure := inDigits(value)
		require.False(t, sure, value)
	}
	require.Less(t, time.Since(begun), 5*time.Second)
}

func TestASmallFileDoesNotFillTheMemory(t *testing.T) {
	const relations, one = `<Relationships><Relationship Id="r1" Target="worksheets/a.xml"/></Relationships>`, `<workbook><sheets><sheet name="A" r:id="r1"/></sheets></workbook>`
	sheets := ""
	for i := range 10 {
		sheets += fmt.Sprintf(`<sheet name="S%d" r:id="r1"/>`, i)
	}
	plain := func(text string) [3]any { return [3]any{text, "", 0} }
	empty := plain(`<worksheet><sheetData></sheetData></worksheet>`)
	for name, parts := range map[string]map[string][3]any{
		"ten names for one sheet":    {"xl/workbook.xml": plain(`<workbook><sheets>` + sheets + `</sheets></workbook>`), "xl/worksheets/a.xml": {`<worksheet><sheetData>|</sheetData></worksheet>`, `<c/>`, 5_000_000}},
		"strings that say nothing":   {"xl/workbook.xml": plain(one), "xl/worksheets/a.xml": empty, "xl/sharedStrings.xml": {`<sst>|</sst>`, `<si/>`, 1_100_000}},
		"formats that say nothing":   {"xl/workbook.xml": plain(one), "xl/worksheets/a.xml": empty, "xl/styles.xml": {`<styleSheet><cellXfs>|</cellXfs></styleSheet>`, `<xf/>`, 70_000}},
		"parts of half the limit":    {"xl/workbook.xml": plain(one), "xl/worksheets/a.xml": {`<worksheet><sheetData>|</sheetData></worksheet>`, `<!--          -->`, 3_000_000}, "xl/sharedStrings.xml": {`<sst>|</sst>`, `<!--                -->`, 3_000_000}},
		"a cell of twenty megabytes": {"xl/workbook.xml": plain(one), "xl/worksheets/a.xml": {`<worksheet><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>|</t></is></c></row></sheetData></worksheet>`, `aaaaaaaaaa`, 2_000_000}},
	} {
		parts["xl/_rels/workbook.xml.rels"] = plain(relations)
		content := archive(t, parts)
		started := time.Now()
		_, err := Read(t.Context(), content, columns, 20000)
		require.NotEmpty(t, Problems(err), "%s: %v", name, err)
		require.Less(t, len(content), 1<<20, name)
		t.Logf("%s: %d KB, %s, %s", name, len(content)>>10, time.Since(started).Round(time.Millisecond), Problems(err)[0])
	}
	many := ""
	for i := range 101 {
		many += fmt.Sprintf(`<sheet name="S%d" r:id="r1"/>`, i)
	}
	_, err := Read(t.Context(), archive(t, map[string][3]any{"xl/workbook.xml": plain(`<workbook><sheets>` + many + `</sheets></workbook>`)}), columns, 10)
	require.Contains(t, Problems(err)[0], "at most 100 sheets")

	// Nobody waits for the answer any more.
	gone, stop := context.WithCancel(t.Context())
	stop()
	for _, content := range [][]byte{archive(t, map[string][3]any{"xl/workbook.xml": plain(one)}), []byte("Kode;Nama\nA;B\n")} {
		_, err = Read(gone, content, columns, 10)
		require.ErrorIs(t, err, context.Canceled)
	}
}

// TestAWideFileIsRefused before anybody writes ten sentences about each of its cells.
func TestAWideFileIsRefused(t *testing.T) {
	_, err := Read(t.Context(), []byte("Kode;Nama\nA;B"+strings.Repeat(";x", 300)+"\n"), columns, 10)
	require.Contains(t, Problems(err)[0], "at most 200 columns")
	require.Len(t, read(t, "Kode;Nama\nA;B"+strings.Repeat(";x", 100)+"\n").Rows[0].Problems, 10)
}
