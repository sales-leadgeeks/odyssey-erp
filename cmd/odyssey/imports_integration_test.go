//go:build integration

package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/imports"
)

// importSuite sends files as the page does.
type importSuite struct {
	*httpSuite
	company int64
}

var everyImport = []string{"master.import", "master.view", "master.edit", "finance.gl.view", "finance.gl.edit", "sales.customer.view", "sales.customer.create", "sales.customer.edit", "hr.employee.view", "hr.employee.admin", "hr.employee.sensitive", "hr.compensation.view", "hr.compensation.admin", "wms.manage"}

func newImportSuite(f *httpSuite) *importSuite {
	w := &importSuite{httpSuite: f}
	w.company, _, _ = f.company("A")
	return w
}

// send uploads a file and returns the answer, which leads to the preview if the file could be read.
func (w *importSuite) send(c *sweepClient, kind, name string, content []byte) *httptest.ResponseRecorder {
	w.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(w.t, form.WriteField("csrf_token", c.csrf))
	require.NoError(w.t, form.WriteField("kind", kind))
	part, err := form.CreateFormFile("file", name)
	require.NoError(w.t, err)
	_, _ = part.Write(content)
	require.NoError(w.t, form.Close())
	return c.sendAs(form.FormDataContentType(), http.MethodPost, "/masterdata/import", body.String())
}

func (w *importSuite) page(c *sweepClient, path string, want int) string {
	w.t.Helper()
	answer := c.do(http.MethodGet, path, nil, nil)
	require.Equal(w.t, want, answer.Code, "%s: %.300s", path, answer.Body)
	return answer.Body.String()
}

// preview sends lines of CSV and returns where the preview is, and the page.
func (w *importSuite) preview(c *sweepClient, kind string, lines ...string) (path, page string) {
	w.t.Helper()
	answer := w.send(c, kind, kind+".csv", []byte(strings.Join(lines, "\n")+"\n"))
	require.Equal(w.t, http.StatusSeeOther, answer.Code, answer.Body)
	path = answer.Header().Get("Location")
	return path, w.page(c, path, http.StatusOK)
}

var importCounts = regexp.MustCompile(`<span>[^<]+ / (New|Changed|The same|Wrong)</span> (\d+)</a>`)

// counts are the numbers on a preview: new, changed, the same and wrong.
func counts(page string) string {
	var out []string
	for _, m := range importCounts.FindAllStringSubmatch(page, -1) {
		out = append(out, m[2])
	}
	return strings.Join(out, " ")
}

func (w *importSuite) take(c *sweepClient, path, page string) *httptest.ResponseRecorder {
	w.t.Helper()
	form, found := formTo(w.t, page, path)
	require.True(w.t, found, "it cannot be taken over: %s", counts(page))
	return c.do(http.MethodPost, path, form, nil)
}

// bring takes a file over that has nothing wrong.
func (w *importSuite) bring(c *sweepClient, kind, want string, lines ...string) string {
	w.t.Helper()
	path, page := w.preview(c, kind, lines...)
	require.Equal(w.t, want, counts(page), page)
	answer := w.take(c, path, page)
	require.Equal(w.t, http.StatusSeeOther, answer.Code, answer.Body)
	require.Contains(w.t, w.page(c, path, http.StatusOK), "This file has been taken over")
	// The same file once more has nothing to say.
	_, page = w.preview(c, kind, lines...)
	n := len(lines) - 1
	require.Equal(w.t, fmt.Sprintf("0 0 %d 0", n), counts(page), page)
	require.Contains(w.t, page, "there is nothing to take over")
	return path
}

// TestMasterDataComesFromFiles in the order in which a company begins, and is what the forms show afterwards.
func TestMasterDataComesFromFiles(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		w := newImportSuite(f)
		w.httpSuite.user("clerk", w.company, append(everyImport, "org.edit")...)
		c, x := w.signIn("clerk"), w.suffix
		for _, kind := range []string{"accounts", "units", "categories", "products", "customers", "suppliers", "employees"} {
			for _, format := range []string{"csv", "xlsx"} { // a template is refused as it is, for its example
				answer := c.do(http.MethodGet, "/masterdata/import/template?kind="+kind+"&format="+format, nil, nil)
				require.Equal(t, http.StatusOK, answer.Code)
				sent := w.send(c, kind, "template."+format, answer.Body.Bytes())
				require.Equal(t, http.StatusSeeOther, sent.Code, sent.Body)
				page := w.page(c, sent.Header().Get("Location"), http.StatusOK)
				require.Equal(t, "0 0 0 1", counts(page), kind)
				require.Contains(t, page, "This is the example of the template; delete it")
			}
		}
		w.bring(c, "accounts", "3 0 0 0", "Kode;Nama;Tipe;Kode induk", "1101-"+x[10:]+";Kas;Aset;1100-"+x[10:], "1100-"+x[10:]+";Aset lancar;Aset;", "4000-"+x[10:]+";Penjualan;Pendapatan;")
		require.Equal(t, "Kas ASSET Aset lancar true", w.text(`SELECT a.name||' '||a.type||' '||p.name||' '||a.is_active FROM accounts a JOIN accounts p ON p.id=a.parent_id WHERE a.company_id=$1 AND a.code LIKE '1101%'`, w.company))
		require.Contains(t, w.page(c, "/accounting/coa", http.StatusOK), "4000-"+x[10:])
		w.bring(c, "units", "1 0 0 0", "Code,Name", "U"+x+",\"Pieces / Buah\"")
		w.bring(c, "categories", "1 0 0 0", "Code,Name", "K"+x+",Parts")
		w.bring(c, "suppliers", "2 0 0 0", "Code,Name,Phone,Tax number,Active", "S1"+x+",Bolts Ltd,+62 21 555,0123456789012000,yes", "S2"+x+",=1+1,,,no")
		require.Equal(t, "+62 21 555 0123456789012000 true", w.text(`SELECT phone||' '||tax_id||' '||is_active FROM suppliers WHERE company_id=$1 AND code=$2`, w.company, "S1"+x))
		products := []string{"SKU,Name,Category,Unit,Barcode,Price,Minimum stock,Tracking,Preferred supplier",
			"007" + x + ",Nut,K" + x + ",U" + x + ",0899" + x + ",1250.50,2.5,Lot,S1" + x, "008" + x + ",Bolt,K" + x + ",U" + x + ",,30000,,Nomor seri,"}
		w.bring(c, "products", "2 0 0 0", products...)
		require.Equal(t, "1250.50 2.5000 true false true AVG", w.text(`SELECT price||' '||min_stock||' '||track_batch||' '||track_serial||' '||is_active||' '||cost_method FROM products WHERE company_id=$1 AND sku=$2`, w.company, "007"+x))
		product := w.id(`SELECT id FROM products WHERE company_id=$1 AND sku=$2`, w.company, "007"+x)
		require.Equal(t, product, w.id(`SELECT product_id FROM wms_barcode_aliases WHERE company_id=$1 AND barcode=$2`, w.company, "0899"+x))
		require.Contains(t, w.page(c, fmt.Sprintf("/masterdata/products/%d", product), http.StatusOK), "Nut")

		// Only what the file says changes, and the page says from what to what. An empty cell and a column that is not there leave the rest.
		path, page := w.preview(c, "products", "SKU,Name,Category,Unit,Barcode,Price", "007"+x+",,,,0900"+x+",1300", "008"+x+",,,,,30000")
		require.Equal(t, "0 1 1 0", counts(page))
		require.Contains(t, page, "Harga jual / Price")
		require.Regexp(t, `1250\.5</span>\s*→ <span data-verbatim>1300<`, page)
		require.Contains(t, page, "Not in the file, so left as they are")
		require.Equal(t, http.StatusSeeOther, w.take(c, path, page).Code)
		require.Equal(t, "Nut 1300.00 2.5000 0899"+x+" 0900"+x, w.text(`SELECT p.name||' '||price||' '||min_stock||' '||(SELECT STRING_AGG(barcode,' ' ORDER BY barcode) FROM wms_barcode_aliases b WHERE b.product_id=p.id) FROM products p WHERE id=$1`, product))

		w.bring(c, "customers", "2 0 0 0", "Kode;Nama;Email;Batas kredit;Termin (hari);Kota;Catatan", "C1"+x+";Toko A;a@example.test;2500000;14;Bandung;\"one\ntwo\"", "C2"+x+";@Toko B;;;;;")
		require.Equal(t, "2500000.00 14 ID true", w.text(`SELECT credit_limit||' '||payment_terms_days||' '||country||' '||is_active FROM customers WHERE company_id=$1 AND code=$2`, w.company, "C1"+x))
		require.Equal(t, "0.00 30 true", w.text(`SELECT credit_limit||' '||payment_terms_days||' '||(email IS NULL) FROM customers WHERE company_id=$1 AND code=$2`, w.company, "C2"+x))

		for _, path := range []string{"/hr/employees/departments", "/hr/employees/positions"} {
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, path, url.Values{"code": {"SALES"}, "name": {"Sales"}}, nil).Code)
		}
		w.bring(c, "employees", "2 0 0 0", "Employee number,Name,Email,Hire date,Department,Position,Manager,NIK,Base salary,PTKP,Bank,Bank account number",
			"K2,Sri,sri@example.test,2024-02-01,SALES,SALES,K1,0123,8500000.50,TK/0,BCA,00123", "K1,Budi,budi@example.test,31/12/2020,SALES,,,,,,,")
		require.Equal(t, "Budi 0123 8500000.50 00123 2024-02-01 1", w.text(`SELECT m.name||' '||e.national_id||' '||a.base_salary||' '||a.bank_account_number||' '||a.effective_from||' '||(SELECT COUNT(*) FROM hr_employee_job_history h WHERE h.employee_id=e.id AND h.manager_id=m.id)
			FROM hr_employees e JOIN hr_employees m ON m.id=e.manager_id JOIN payroll_compensation_assignments a ON a.employee_id=e.id WHERE e.company_id=$1 AND e.employee_number='K2'`, w.company))
		require.Contains(t, w.page(c, "/hr/employees", http.StatusOK), "Sri")

		require.EqualValues(t, 8, w.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='data_import.take' AND entity='data_import'`, w.company))
		require.Equal(t, "products products.csv 0 1 1", w.text(`SELECT (meta->>'kind')||' '||(meta->>'file')||' '||(meta->>'new')||' '||(meta->>'changed')||' '||(meta->>'same') FROM audit_logs WHERE company_id=$1 AND action='data_import.take' AND meta->>'changed'='1'`, w.company))
		require.EqualValues(t, 8, w.id(`SELECT COUNT(*) FROM data_imports WHERE company_id=$1 AND content IS NULL AND taken_at IS NOT NULL`, w.company), "the content of a file that was taken over is not kept")
		list := w.page(c, "/masterdata/import", http.StatusOK)
		require.Equal(t, 2, strings.Count(list, "products.csv"))
	})
}

// TestWrongRowsAreNamed with their number and why, and nothing of such a file is taken over.
func TestWrongRowsAreNamed(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	w.httpSuite.user("clerk", w.company, append(everyImport, "org.edit")...)
	c, x := w.signIn("clerk"), w.suffix
	w.bring(c, "units", "1 0 0 0", "Code,Name", "U"+x+",Pieces")
	w.bring(c, "categories", "1 0 0 0", "Code,Name", "K"+x+",Parts")
	w.bring(c, "products", "2 0 0 0", "Code,Name,Category,Unit,Barcode,Price", "P1"+x+",One,K"+x+",U"+x+",B1"+x+",1", "P2"+x+",Two,K"+x+",U"+x+",,2")

	// A file whose headings are not clear is not kept.
	waiting := func() int64 {
		return w.id(`SELECT COUNT(*) FROM data_imports WHERE company_id=$1 AND taken_at IS NULL`, w.company)
	}
	before := waiting()
	for content, why := range map[string]string{
		"Code,Name\nA,B\n": "There is no column",
		"Code,Name,Category,Unit,Price,Colour\nA,B,C,D,1,x\n": "is not known",
		"Code,Name,Category,Unit,Price,Harga\nA,B,C,D,1,1\n":  "Two columns mean the same",
		"Code,Name,Category,Unit,Price\n":                     "headings and nothing else",
	} {
		answer := w.send(c, "products", "x.csv", []byte(content))
		require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
		require.Contains(t, answer.Body.String(), why)
	}
	require.Equal(t, before, waiting())

	head := "Code,Name,Category,Unit,Barcode,Price,Minimum stock"
	path, page := w.preview(c, "products", head,
		"P3"+x+",Three,K"+x+",U"+x+",,3,",        // 2, the only good one
		"P4"+x+",Four,none,U"+x+",,3,",           // 3
		"P5"+x+",Five,K"+x+",U"+x+",,30.000,",    // 4
		"P3"+x+",Again,K"+x+",U"+x+",,3,",        // 5
		"P6"+x+",,K"+x+",U"+x+",,3,",             // 6
		"P7"+x+",Seven,K"+x+",U"+x+",B1"+x+",3,", // 7
		"P1"+x+",,,,,-1,",                        // 8
		"=2+2"+x+",=1+1,none,U"+x+",,3,")         // 9
	require.Equal(t, "1 0 0 7", counts(page))
	_, offered := formTo(t, page, path)
	require.False(t, offered)
	for _, line := range []string{"Category: there is no &#34;none&#34;", "is unclear: write 30000 or 30.00", "Row 2 has this one already", "Name is needed for a new record", "is that of product P1" + x, "it cannot be less than zero"} {
		require.Contains(t, page, line)
	}
	require.Equal(t, http.StatusConflict, c.do(http.MethodPost, path, url.Values{"preview": {"x"}}, nil).Code)
	// Nor with the right word for this preview, which the page does not say.
	id, err := strconv.ParseInt(path[strings.LastIndex(path, "/")+1:], 10, 64)
	require.NoError(t, err)
	who := imports.Who{UserID: w.id(`SELECT id FROM users WHERE email=$1`, w.email("clerk")), CompanyID: w.company, Shared: true, Granted: everyImport}
	_, plan, err := imports.NewService(w.pool, nil, nil, func(string) bool { return true }).Preview(t.Context(), who, id)
	require.NoError(t, err)
	refused := c.do(http.MethodPost, path, url.Values{"preview": {plan.Digest}}, nil)
	require.GreaterOrEqual(t, refused.Code, http.StatusBadRequest)
	require.Contains(t, refused.Body.String(), "Correct the wrong rows first")
	require.Zero(t, w.id(`SELECT COUNT(*) FROM products WHERE company_id=$1 AND name IN ('Three','=1+1')`, w.company))

	// The wrong ones to correct, in which a spreadsheet calculates nothing. They come back with their numbers and reasons.
	list := w.page(c, path+"/wrong?format=csv", http.StatusOK)
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(list, "\ufeff"))).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 8)
	require.Equal(t, "3", rows[1][0])
	require.Contains(t, rows[1][1], "there is no")
	require.Equal(t, []string{"'=2+2" + x, "'=1+1"}, rows[7][2:4])
	answer := w.send(c, "products", "wrong.csv", []byte(strings.NewReplacer("none", "K"+x, "30.000", "30000").Replace(list)))
	require.Equal(t, http.StatusSeeOther, answer.Code, answer.Body)
	page = w.page(c, answer.Header().Get("Location")+"?show=new", http.StatusOK)
	require.Contains(t, page, `<td data-verbatim>=2&#43;2`+x+`</td>`)
	book := c.do(http.MethodGet, path+"/wrong", nil, nil)
	require.Equal(t, http.StatusOK, book.Code)
	sheet, err := excelize.OpenReader(book.Body)
	require.NoError(t, err)
	value, err := sheet.GetCellValue("Data", "C8")
	require.NoError(t, err)
	require.Equal(t, "=2+2"+x, value)

	// The chart: a parent of another type, one below itself, and a type that has been posted to.
	account := func(code string) string { return code + x[12:] }
	w.bring(c, "accounts", "2 0 0 0", "Code,Name,Type,Parent code", account("10")+",Cash,Asset,", account("11")+",Petty cash,Asset,"+account("10"))
	_, page = w.preview(c, "accounts", "Code,Name,Type,Parent code", account("10")+",,,"+account("11"), account("12")+",Loan,Liability,"+account("10"), account("13")+",Other,Asset,"+account("99"))
	require.Equal(t, "0 0 0 3", counts(page))
	require.Equal(t, 2, strings.Count(page, "The parent must have the same type"))
	require.Contains(t, page, "Parent code: there is no")

	// People who would manage each other, and a job that changes on a certain day.
	w.bring(c, "employees", "1 0 0 0", "Employee number,Name,Email,Hire date,Base salary,PTKP", "K1,Budi,budi@example.test,2020-12-31,1000,K/1")
	_, page = w.preview(c, "employees", "Employee number,Name,Email,Hire date,Manager,Employment type,Base salary,PTKP", "K2,A,a@example.test,2024-01-01,K3,,,", "K3,B,b@example.test,2024-01-01,K2,,,", "K4,C,c@example.test,2024-01-01,,,5000,", "K1,,,,,Contract,2000,")
	require.Equal(t, "0 0 0 4", counts(page))
	require.Equal(t, 2, strings.Count(page, "this employee would manage their own manager"))
	require.Contains(t, page, "Base salary and PTKP go together")
	require.Contains(t, page, "Employment type changes on a certain day")
	require.Contains(t, page, "Base salary changes on a certain day")
}

// TestAFileIsTakenOverAsItWasLookedAt: somebody changes a record in between, or two people take over the same.
func TestAFileIsTakenOverAsItWasLookedAt(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	w.httpSuite.user("clerk", w.company, append(everyImport, "org.edit")...)
	c, x := w.signIn("clerk"), w.suffix
	w.bring(c, "suppliers", "1 0 0 0", "Code,Name,Phone", "S1"+x+",Bolts,1")
	path, page := w.preview(c, "suppliers", "Code,Name,Phone", "S1"+x+",Bolts Ltd,", "S2"+x+",New,2")
	supplier := w.id(`SELECT id FROM suppliers WHERE company_id=$1 AND code=$2`, w.company, "S1"+x)
	edit := fmt.Sprintf("/masterdata/suppliers/%d/edit", supplier)
	form, _ := formTo(t, w.page(c, edit, http.StatusOK), edit)
	form.Set("name", "Nuts")
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, edit, form, nil).Code)
	answer := w.take(c, path, page)
	require.Equal(t, http.StatusConflict, answer.Code)
	require.Contains(t, answer.Body.String(), "Some data have changed since this preview was made")
	require.Contains(t, answer.Body.String(), "Nuts", "the new preview says from what")
	require.Equal(t, "Nuts 2", w.text(`SELECT name||' '||(SELECT COUNT(*) FROM suppliers s WHERE s.company_id=$1) FROM suppliers WHERE id=$2`, w.company, supplier))
	require.Equal(t, http.StatusSeeOther, w.take(c, path, answer.Body.String()).Code)
	require.Equal(t, "Bolts Ltd 1", w.text(`SELECT name||' '||phone FROM suppliers WHERE id=$1`, supplier))
	require.Equal(t, http.StatusConflict, c.do(http.MethodPost, path, url.Values{"preview": {"x"}}, nil).Code, "once")

	// The same file by two people at the same moment, each from a preview of their own.
	w.httpSuite.user("other", w.company, everyImport...)
	o := w.signIn("other")
	lines := []string{"Code,Name,Phone"}
	for n := range 300 {
		lines = append(lines, fmt.Sprintf("T%d%s,Supplier %d,%d", n, x, n, n))
	}
	var group sync.WaitGroup
	codes := make([]int, 2)
	for i, one := range []*sweepClient{c, o} {
		path, page := w.preview(one, "suppliers", lines...)
		copied, peer := *one, 5000*(i+1)
		copied.peer = &peer
		group.Go(func() { codes[i] = w.take(&copied, path, page).Code })
	}
	group.Wait()
	require.ElementsMatch(t, []int{http.StatusSeeOther, http.StatusConflict}, codes)
	require.EqualValues(t, 303, w.id(`SELECT COUNT(*) FROM suppliers WHERE company_id=$1`, w.company))

	// Thrown away.
	path, page = w.preview(c, "suppliers", "Code,Name", "Z"+x+",Z")
	form, _ = formTo(t, page, path+"/drop")
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, path+"/drop", form, nil).Code)
	w.page(c, path, http.StatusNotFound)
}

// TestImportsAskForTheRightsOfTheRecord besides their own, and reach nothing of another company.
func TestImportsAskForTheRightsOfTheRecord(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	other, _, _ := w.httpSuite.company("B")
	x := w.suffix
	w.httpSuite.user("clerk", w.company, append(everyImport, "org.edit")...)
	w.httpSuite.user("buyer", w.company, "master.import", "master.view", "master.edit")
	w.httpSuite.user("viewer", w.company, "master.import", "master.view")
	w.httpSuite.user("editor", w.company, "master.view", "master.edit", "finance.gl.edit")
	w.httpSuite.user("personnel", w.company, "master.import", "hr.employee.admin")
	w.httpSuite.user("elsewhere", other, everyImport...)
	c, buyer, viewer, editor, personnel, elsewhere := w.signIn("clerk"), w.signIn("buyer"), w.signIn("viewer"), w.signIn("editor"), w.signIn("personnel"), w.signIn("elsewhere")

	w.page(editor, "/masterdata/import", http.StatusForbidden)
	require.Equal(t, http.StatusForbidden, w.send(editor, "suppliers", "x.csv", []byte("Code,Name\nA,B\n")).Code)
	require.Contains(t, w.page(viewer, "/masterdata/import", http.StatusOK), "have no permission yet to change any of these data")
	for kind, may := range map[string]*sweepClient{"suppliers": buyer, "accounts": c, "customers": c, "employees": personnel} {
		w.page(may, "/masterdata/import/template?kind="+kind, http.StatusOK)
		w.page(viewer, "/masterdata/import/template?kind="+kind, http.StatusNotFound)
		if may != buyer {
			require.Equal(t, http.StatusNotFound, w.send(buyer, kind, "x.csv", []byte("Code,Name\nA,B\n")).Code, kind)
		}
	}

	// Personal data and salaries are not known to somebody who may not change them.
	w.bring(c, "employees", "1 0 0 0", "Employee number,Name,Email,Hire date,NIK,Base salary,PTKP,Bank account number", "K1,Budi,budi@example.test,2020-12-31,3174secret,9999999,K/1,555444")
	head := "Employee number,Name,Email,Hire date,Phone"
	for _, column := range []string{"NIK", "Base salary", "Bank account number"} {
		require.Equal(t, http.StatusUnprocessableEntity, w.send(personnel, "employees", "x.csv", []byte(head+","+column+"\nK1,Budi,budi@example.test,2020-12-31,1,2\n")).Code, column)
	}
	path, page := w.preview(personnel, "employees", head, "K1,Budi,budi@example.test,2020-12-31,0812")
	require.Equal(t, "0 1 0 0", counts(page))
	require.NotContains(t, page, "3174secret")
	require.Equal(t, http.StatusSeeOther, w.take(personnel, path, page).Code)
	require.Equal(t, "0812 3174secret 1", w.text(`SELECT phone||' '||national_id||' '||(SELECT COUNT(*) FROM payroll_compensation_assignments a WHERE a.employee_id=e.id) FROM hr_employees e WHERE company_id=$1`, w.company), "what they do not see stays")

	// A preview is for whoever sent the file, and the right is asked again.
	path, page = w.preview(buyer, "suppliers", "Code,Name", "S1"+x+",Bolts")
	for _, someone := range []*sweepClient{c, elsewhere} {
		w.page(someone, path, http.StatusNotFound)
		w.page(someone, path+"/wrong", http.StatusNotFound)
		require.Equal(t, http.StatusNotFound, someone.do(http.MethodPost, path, url.Values{"preview": {"x"}}, nil).Code)
		require.Equal(t, http.StatusNotFound, someone.do(http.MethodPost, path+"/drop", nil, nil).Code)
	}
	w.exec(`DELETE FROM role_permissions rp USING permissions p WHERE p.id=rp.permission_id AND p.name='master.edit' AND rp.role_id=(SELECT id FROM roles WHERE name=$1)`, "buyer-"+x)
	form, _ := formTo(t, page, path)
	require.Equal(t, http.StatusNotFound, buyer.do(http.MethodPost, path, form, nil).Code)
	require.Zero(t, w.id(`SELECT COUNT(*) FROM suppliers WHERE code=$1`, "S1"+x))

	// Another company with the same code has a record of its own, and cannot name what belongs to the first.
	w.bring(c, "suppliers", "1 0 0 0", "Code,Name", "S1"+x+",Bolts")
	w.bring(c, "units", "1 0 0 0", "Code,Name", "U"+x+",Pieces")
	w.bring(c, "categories", "1 0 0 0", "Code,Name", "K"+x+",Parts")
	w.bring(elsewhere, "suppliers", "1 0 0 0", "Code,Name", "S1"+x+",Theirs")
	require.Equal(t, "Bolts", w.text(`SELECT name FROM suppliers WHERE company_id=$1 AND code=$2`, w.company, "S1"+x))
	_, page = w.preview(elsewhere, "products", "Code,Name,Category,Unit,Price", "P"+x+",A,K"+x+",U"+x+",1")
	require.Contains(t, page, "Category: there is no")
	require.NotContains(t, page, "Unit: there is no")

	// What every company uses is changed by whoever may do that.
	w.exec(`INSERT INTO suppliers(code,name) VALUES($1,'Everybody')`, "E"+x)
	for _, lines := range [][]string{{"suppliers", "E" + x + ",Mine"}, {"units", "V" + x + ",New"}, {"units", "U" + x + ",Mine"}} {
		_, page = w.preview(elsewhere, lines[0], "Code,Name", lines[1])
		require.Equal(t, "0 0 0 1", counts(page))
		require.Contains(t, page, "only an organization administrator can change or add it")
	}
	path, page = w.preview(c, "suppliers", "Code,Name", "E"+x+",Everyone")
	require.Contains(t, page, "Used by every company")
	require.Equal(t, http.StatusSeeOther, w.take(c, path, page).Code)
	require.Equal(t, "Everyone true", w.text(`SELECT name||' '||(company_id IS NULL) FROM suppliers WHERE code=$1`, "E"+x))
}

// TestTwentyThousandProducts are looked at and taken over in seconds.
func TestTwentyThousandProducts(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	w.httpSuite.user("clerk", w.company, append(everyImport, "org.edit")...)
	c, x := w.signIn("clerk"), w.suffix
	w.bring(c, "units", "1 0 0 0", "Code,Name", "U"+x+",Pieces")
	w.bring(c, "categories", "1 0 0 0", "Code,Name", "K"+x+",Parts")
	book := excelize.NewFile()
	stream, err := book.NewStreamWriter("Sheet1")
	require.NoError(t, err)
	require.NoError(t, stream.SetRow("A1", []any{"Kode", "Nama", "Kategori", "Satuan", "Barcode", "Harga", "Stok minimum"}))
	const rows = 20000
	for i := range rows {
		require.NoError(t, stream.SetRow(fmt.Sprintf("A%d", i+2), []any{fmt.Sprintf("%05d-%s", i, x), fmt.Sprintf("Product %d", i), "K" + x, "U" + x, fmt.Sprintf("0%d%s", i, x), 1250.5, 2}))
	}
	require.NoError(t, stream.Flush())
	var file bytes.Buffer
	require.NoError(t, book.Write(&file))
	timed := func(what string, do func()) {
		started := time.Now()
		do()
		t.Logf("%s: %s", what, time.Since(started))
		require.Less(t, time.Since(started), 14*time.Second, "a request is cut off after 15")
	}
	var path, page string
	timed("send", func() { path = w.send(c, "products", "large.xlsx", file.Bytes()).Header().Get("Location") })
	timed("preview", func() { page = w.page(c, path, http.StatusOK) })
	require.Equal(t, "20000 0 0 0", counts(page))
	require.Less(t, len(page), 300_000, "a page has a hundred rows")
	require.Contains(t, w.page(c, path+"?show=new&page=200", http.StatusOK), "19999-"+x)
	timed("take over", func() { require.Equal(t, http.StatusSeeOther, w.take(c, path, page).Code) })
	require.EqualValues(t, rows, w.id(`SELECT COUNT(*) FROM products p JOIN wms_barcode_aliases b ON b.product_id=p.id WHERE p.company_id=$1`, w.company))
	require.NoError(t, stream.Flush())
	file.WriteString("")
	require.Equal(t, http.StatusUnprocessableEntity, w.send(c, "units", "large.xlsx", file.Bytes()).Code)
}

// TestBarcodesNeedTheRightOfTheWarehouse, as on its page. Without it the column is not known, and nothing says which
// barcodes there are.
func TestBarcodesNeedTheRightOfTheWarehouse(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	w.httpSuite.user("keeper", w.company, append([]string{"org.edit"}, everyImport...)...)
	w.httpSuite.user("buyer", w.company, "master.import", "master.view", "master.edit", "org.edit")
	keeper, buyer, x := w.signIn("keeper"), w.signIn("buyer"), w.suffix
	w.bring(keeper, "units", "1 0 0 0", "Code,Name", "U"+x+",Pieces")
	w.bring(keeper, "categories", "1 0 0 0", "Code,Name", "K"+x+",Parts")
	w.bring(keeper, "products", "1 0 0 0", "Code,Name,Category,Unit,Barcode,Price", "P1"+x+",One,K"+x+",U"+x+",B1"+x+",1")
	require.Contains(t, w.page(keeper, "/masterdata/import/template?kind=products&format=csv", http.StatusOK), "Barcode")
	require.NotContains(t, w.page(buyer, "/masterdata/import/template?kind=products&format=csv", http.StatusOK), "Barcode")
	answer := w.send(buyer, "products", "x.csv", []byte("Code,Name,Category,Unit,Barcode,Price\nP1"+x+",One,K"+x+",U"+x+",B2"+x+",1\n"))
	require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
	require.Contains(t, answer.Body.String(), "The heading &#34;Barcode&#34; is not known")
	page := w.bring(buyer, "products", "1 1 0 0", "Code,Name,Category,Unit,Price,Active", "P1"+x+",Uno,K"+x+",U"+x+",2,Yes", "P2"+x+",Two,K"+x+",U"+x+",3,Yes")
	require.NotContains(t, page, "B1"+x)
	require.Equal(t, "Uno 2.00 B1"+x, w.text(`SELECT p.name||' '||p.price||' '||(SELECT STRING_AGG(b.barcode,',') FROM wms_barcode_aliases b WHERE b.product_id=p.id) FROM products p WHERE p.sku=$1`, "P1"+x))
}

// TestCodesInAnotherSpelling: whoever types abc 1 for ABC1 is told, and may still mean it.
func TestCodesInAnotherSpelling(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	w.httpSuite.user("clerk", w.company, append([]string{"org.edit"}, everyImport...)...)
	c, x := w.signIn("clerk"), w.suffix
	for kind, columns := range map[string][2]string{"accounts": {"Code,Name,Type", ",Kas,Asset"}, "units": {"Code,Name", ",x"}, "categories": {"Code,Name", ",x"}, "customers": {"Code,Name", ",x"}, "suppliers": {"Code,Name", ",x"},
		"employees": {"Employee number,Name,Email,Hire date", ",x,@example.test,2024-01-01"}} {
		line := func(code string) string {
			return code + strings.Replace(columns[1], "@", strings.Join(strings.Fields(code), "")+kind+"@", 1)
		}
		_, page := w.preview(c, kind, columns[0], line("AB1"+x[6:]), line("ab 1"+x[6:]))
		require.Contains(t, page, "Row 2 has &#34;AB1"+x[6:]+"&#34;, which differs only in capitals or blanks", kind)
		w.bring(c, kind, "1 0 0 0", columns[0], line("AB1"+x[6:]))
		_, page = w.preview(c, kind, columns[0], line("\u00a0ab\u00a0 1"+x[6:]+" "))
		require.Equal(t, "1 0 0 0", counts(page), kind)
		require.Contains(t, page, "There is &#34;AB1"+x[6:]+"&#34; already, which differs only in capitals or blanks", kind)
		_, page = w.preview(c, kind, columns[0], line("  AB1"+x[6:]+"\u00a0"))
		require.Equal(t, "0 0 1 0", counts(page), "blanks around it say nothing: %s", kind)
		require.NotContains(t, page, "differs only in capitals")
	}
}

// TestAnAccountFromAFileHasItsTrail, as one from the form.
func TestAnAccountFromAFileHasItsTrail(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	clerk := w.httpSuite.user("clerk", w.company, append([]string{"org.edit"}, everyImport...)...)
	c, x := w.signIn("clerk"), w.suffix[8:]
	shared := w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Old','ASSET') RETURNING id`, "S"+x)
	w.bring(c, "accounts", "2 0 0 0", "Code,Name,Type", "A"+x+",Kas,Asset", "B"+x+",Bank,Asset")
	w.bring(c, "accounts", "0 2 1 0", "Code,Name,Type,Active", "A"+x+",Kas kecil,Asset,No", "B"+x+",Bank,Asset,Yes", "S"+x+",New,Asset,Yes")
	trail := func(code string) string {
		return w.text(`SELECT COALESCE(STRING_AGG(l.action||' '||(l.meta->>'name')||' '||(l.meta->>'active')||' '||(l.company_id=$3)::text,', ' ORDER BY l.id),'') FROM audit_logs l JOIN accounts a ON l.entity='account' AND l.entity_id=a.id::text WHERE a.code=$1 AND l.actor_id=$2`, code, clerk, w.company)
	}
	require.Equal(t, "account.create Kas true true, account.update Kas kecil false true", trail("A"+x))
	require.Equal(t, "account.create Bank true true", trail("B"+x), "nothing has changed")
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='account' AND entity_id=$1 AND company_id IS NULL`, fmt.Sprint(shared)), "it is that of every company")
}

// TestARightThatIsGoneIsNamed: between looking at a file and taking it over, somebody loses the right to salaries.
func TestARightThatIsGoneIsNamed(t *testing.T) {
	w := newImportSuite(newHTTPSuite(t))
	user := w.httpSuite.user("clerk", w.company, everyImport...)
	c, x := w.signIn("clerk"), w.suffix
	head := "Employee number,Name,Email,Hire date,Base salary,PTKP,Bank account number"
	answer := w.send(c, "employees", "x.csv", []byte(head+"\nE1"+x+",A,a@example.test,2024-01-01,5000000,TK/0,1.23457E+14\n"))
	page := w.page(c, answer.Header().Get("Location"), http.StatusOK)
	require.Equal(t, "0 0 0 1", counts(page))
	require.Contains(t, page, "1.23457E&#43;14 is a number that a spreadsheet has shortened")
	path, page := w.preview(c, "employees", head, "E1"+x+",A,a@example.test,2024-01-01,5000000,TK/0,0012345678")
	form, found := formTo(t, page, path)
	require.True(t, found)
	w.exec(`DELETE FROM role_permissions WHERE permission_id=(SELECT id FROM permissions WHERE name='hr.compensation.admin') AND role_id IN (SELECT role_id FROM user_roles WHERE user_id=$1 UNION SELECT role_id FROM rbac_user_role_assignments WHERE user_id=$1)`, user)
	for _, again := range []*httptest.ResponseRecorder{c.do(http.MethodPost, path, form, nil), c.do(http.MethodGet, path, nil, nil), c.do(http.MethodGet, path+"/wrong", nil, nil)} {
		require.Equal(t, http.StatusUnprocessableEntity, again.Code)
		require.Contains(t, again.Body.String(), "Your rights have changed since this file was sent")
		require.NotContains(t, again.Body.String(), "0012345678")
	}
	require.Zero(t, w.id(`SELECT COUNT(*) FROM hr_employees WHERE company_id=$1`, w.company))
}
