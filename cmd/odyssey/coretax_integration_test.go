//go:build integration

package main

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// TestInvoicesGoToCoretaxAndComeBackWithNumbers: a company that lets Coretax give its numbers writes a file of its
// invoices like the official template, and enters the numbers that come back.
func TestInvoicesGoToCoretaxAndComeBackWithNumbers(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, customer, _ := f.company("A")
		other, _, _ := f.company("B")
		clerk, c := f.everything("clerk", company)
		for _, name := range []string{"chief", "reviewer"} {
			f.user(name, company, "org.edit", "tax.view", "tax.config.manage", "tax.report.export")
		}
		chief, reviewer := f.signIn("chief"), f.signIn("reviewer")
		_, stranger := f.everything("stranger", other)
		f.user("reader", company, "tax.view")
		f.user("local", company, "tax.view", "tax.config.manage", "tax.report.export")
		reader, local := f.signIn("reader"), f.signIn("local")
		f.taxed(company, clerk)
		f.controlAccounts()
		const page = "/tax/coretax"
		f.exec(`UPDATE tax_export_schemas SET effective_to=effective_from WHERE export_kind='CORETAX_TAX_INVOICE'`) // of the other profile
		f.exec(`UPDATE company_tax_identities SET npwp='9876543210987654',nitku='9876543210987654000000',coretax_numbers=TRUE WHERE company_id=$1`, company)
		f.exec(`UPDATE customers SET address_line1='Jl. Satu 1',city='Jakarta',name='PT <Beli>' WHERE id=$1`, customer)
		did := func(c *sweepClient, path string, form url.Values, says string) {
			t.Helper()
			for strings.Contains(c.do(http.MethodGet, page, nil, nil).Body.String(), "data-flash-message") { // of what was done before
			}
			w := c.do(http.MethodPost, page+path, form, nil)
			body := w.Body.String()
			if w.Code == http.StatusSeeOther {
				body = c.do(http.MethodGet, w.Header().Get("Location"), nil, nil).Body.String()
			}
			require.Contains(t, body, says)
		}
		upload := func(c *sweepClient, version, content string) *httptest.ResponseRecorder {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			for name, value := range map[string]string{"csrf_token": c.csrf, "version": version + f.suffix, "source_url": "https://pajak.example.test/faktur", "vat_rate": "12", "template_from": "2020-01-01"} {
				require.NoError(t, form.WriteField(name, value))
			}
			part, err := form.CreateFormFile("template", "faktur.xml")
			require.NoError(t, err)
			_, _ = part.Write([]byte(content))
			require.NoError(t, form.Close())
			return c.sendAs(form.FormDataContentType(), http.MethodPost, page+"/templates", body.String())
		}

		// Two invoices: one with a line, one without.
		unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Buah') RETURNING id`, "U"+f.suffix)
		category := f.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'x',$2) RETURNING id`, "K"+f.suffix, company)
		product := f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'Baut',$2,$3,1,$4) RETURNING id`, "P"+f.suffix, category, unit, company)
		invoice := func(name string, line bool, amounts ...string) int64 {
			number := name + f.suffix
			if amounts == nil {
				amounts = []string{"300000", "33000", "333000"}
			}
			c.do(http.MethodPost, "/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {number}, "subtotal": {amounts[0]}, "tax_amount": {amounts[1]}, "total": {amounts[2]}, "due_date": {"2027-01-31"}, "currency": {"IDR"}}, nil)
			id := f.id(`SELECT id FROM ar_invoices WHERE number=$1`, number)
			if line {
				f.exec(`INSERT INTO ar_invoice_lines(ar_invoice_id,product_id,quantity,unit_price,tax_pct,subtotal,tax_amount,total) VALUES($1,$2,3,100000,11,300000,33000,333000)`, id, product)
			}
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/post", id), nil, nil).Code)
			return id
		}
		lined, bare := invoice("L", true), invoice("B", false)
		require.Equal(t, "L"+f.suffix+" -,B"+f.suffix+" -", f.text(`SELECT STRING_AGG(source_number||' '||COALESCE(tax_number,'-'),',' ORDER BY id) FROM v_tax_document_status WHERE company_id=$1 AND source_type='AR_INVOICE'`, company), "no number of ours is used")
		require.EqualValues(t, 1, f.id(`SELECT next_number FROM tax_invoice_number_ranges WHERE company_id=$1`, company))
		period := f.id(`SELECT tax_period_id FROM tax_documents WHERE company_id=$1 LIMIT 1`, company)
		in := func(form url.Values) url.Values {
			form.Set("period_id", fmt.Sprint(period))
			return form
		}

		body := reader.do(http.MethodGet, page, nil, nil).Body.String()
		for _, says := range []string{"No official template has been reviewed", "Complete the data of the buyer", "The unit Buah has no code yet", "describe what it is for", "PT &lt;Beli&gt;"} {
			require.Contains(t, body, says)
		}
		require.NotContains(t, body, `method="post" action="/tax/coretax`)
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, page+"/files", in(url.Values{}), nil).Code)
		did(c, "/files", in(url.Values{}), "Upload the official template of Coretax first")

		// The template: compared, and reviewed by somebody else.
		sample, err := os.ReadFile("testdata/coretax_tax_invoice.xml")
		require.NoError(t, err)
		require.Contains(t, upload(chief, "V1", strings.Replace(string(sample), "<BuyerEmail>", "<BuyerFax/><BuyerEmail>", 1)).Body.String(), "does not know yet: BuyerFax")
		require.Contains(t, upload(local, "V1", string(sample)).Body.String(), "only an organization administrator")
		require.Contains(t, upload(chief, "V1", `<schema><element name="r" type="T"/></schema>`).Body.String(), "does not know yet: r")
		require.Equal(t, http.StatusSeeOther, upload(chief, "V1", string(sample)).Code)
		require.Contains(t, chief.do(http.MethodGet, page, nil, nil).Body.String(), "somebody else has to review it")
		template := f.id(`SELECT id FROM tax_export_schemas WHERE version_code=$1`, "V1"+f.suffix)
		did(c, "/files", in(url.Values{}), "Upload the official template of Coretax first")
		did(chief, fmt.Sprintf("/templates/%d/review", template), nil, "Somebody else has to review the rule")
		looked := reviewer.do(http.MethodGet, fmt.Sprintf("%s/templates/%d", page, template), nil, nil)
		require.Equal(t, string(sample), looked.Body.String(), "whoever reviews it can look at it")
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodGet, fmt.Sprintf("%s/templates/%d", page, template), nil, nil).Code)
		did(reviewer, fmt.Sprintf("/templates/%d/review", template), nil, "The template holds now")

		// What is missing.
		did(c, "/files", in(url.Values{}), "No invoice is complete")
		buyer := url.Values{"customer_id": {fmt.Sprint(customer)}, "kind": {"TIN"}, "identity_number": {"01.234"}, "nitku": {"0123456789012345000000"}, "country": {"idn"}}
		did(c, "/buyers", in(buyer), "have 16 digits")
		buyer.Set("identity_number", "0123.4567.8901.2345")
		did(c, "/buyers", in(buyer), "The data of the buyer was saved")
		require.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, stranger.do(http.MethodPost, page+"/buyers", buyer, nil).Code)
		did(local, "/units", in(url.Values{"unit_id": {fmt.Sprint(unit)}, "code": {"UM.0021"}}), "only an organization administrator")
		did(chief, "/units", in(url.Values{"unit_id": {fmt.Sprint(unit)}, "code": {"21"}}), "is written UM.0001")
		did(chief, "/units", in(url.Values{"unit_id": {fmt.Sprint(unit)}, "code": {"um.0021"}}), "codes of the units were saved")
		did(c, "/products", in(url.Values{"product_id": {fmt.Sprint(product)}, "service": {"1"}, "code": {"123456"}}), "codes of the products were saved")

		// A file with the one that is complete, and then another with the other.
		did(c, "/files", in(url.Values{}), "The file was written")
		did(c, "/files", in(url.Values{}), "No invoice is complete and not in a file yet")
		first := f.id(`SELECT id FROM tax_invoice_files WHERE company_id=$1`, company)
		file := c.do(http.MethodGet, fmt.Sprintf("%s/files/%d", page, first), nil, nil)
		require.Equal(t, http.StatusOK, file.Code)
		require.Contains(t, file.Header().Get("Content-Disposition"), "attachment")
		var read struct {
			TIN  string
			List []struct {
				TrxCode, RefDesc, BuyerTin, BuyerName, SellerIDTKU string
				Goods                                              []struct{ Opt, Code, Unit, Qty, TaxBase, OtherTaxBase, VATRate, VAT string } `xml:"ListOfGoodService>GoodService"`
			} `xml:"ListOfTaxInvoice>TaxInvoice"`
		}
		require.NoError(t, xml.Unmarshal(file.Body.Bytes(), &read))
		require.Equal(t, "9876543210987654", read.TIN)
		require.Len(t, read.List, 1)
		require.Equal(t, []string{"04", "L" + f.suffix, "0123456789012345", "PT <Beli>", "9876543210987654000000"}, []string{read.List[0].TrxCode, read.List[0].RefDesc, read.List[0].BuyerTin, read.List[0].BuyerName, read.List[0].SellerIDTKU})
		require.Equal(t, "{B 123456 UM.0021 3 300000.00 275000.00 12 33000.00}", fmt.Sprint(read.List[0].Goods[0]))
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, fmt.Sprintf("%s/files/%d", page, first), nil, nil).Code)
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodGet, fmt.Sprintf("%s/files/%d", page, first), nil, nil).Code)
		did(c, "/invoices", in(url.Values{"invoice_id": {fmt.Sprint(bare)}, "transaction_code": {"01"}, "description": {"Sewa"}}), "The invoice was saved")
		require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "does not go with transaction code 01")
		did(c, "/invoices", in(url.Values{"invoice_id": {fmt.Sprint(bare)}, "transaction_code": {""}, "description": {"Sewa"}, "service": {"1"}}), "The invoice was saved")

		// Refused by Coretax: withdrawn, and both go into the next.
		did(c, fmt.Sprintf("/files/%d/withdraw", first), in(url.Values{}), "Enter the reason")
		did(c, fmt.Sprintf("/files/%d/withdraw", first), in(url.Values{"reason": {"wrong unit"}}), "The file was withdrawn")
		did(c, fmt.Sprintf("/files/%d/withdraw", first), in(url.Values{"reason": {"again"}}), "withdrawn before")
		did(c, "/files", in(url.Values{}), "The file was written")
		require.EqualValues(t, 2, f.id(`SELECT invoices FROM tax_invoice_files WHERE company_id=$1 AND withdrawn_at IS NULL`, company))

		// The numbers: all lines or none.
		one, two := "04002600"+f.suffix[len(f.suffix)-8:]+"1", "04002600"+f.suffix[len(f.suffix)-8:]+"2"
		numbers := func(replace string, lines ...string) url.Values {
			return in(url.Values{"numbers": {strings.Join(lines, "\r\n")}, "replace": {replace}})
		}
		did(c, "/numbers", numbers("", "L"+f.suffix+";"+one, "", "nobody;"+two, "B"+f.suffix+"\t123", "alone"), "Nothing was stored")
		wrong := c.do(http.MethodPost, page+"/numbers", numbers("", "L"+f.suffix+";"+one, "", "nobody;"+two, "B"+f.suffix+"\t123", "alone"), nil).Body.String()
		for _, says := range []string{"Line 3: there is no invoice nobody", "Line 4: a number of Coretax has 16 or 17 digits", "Line 5: write our number", "nobody;"} {
			require.Contains(t, wrong, says)
		}
		require.Zero(t, f.id(`SELECT COUNT(*) FROM tax_document_numbers n JOIN tax_documents d ON d.id=n.tax_document_id WHERE d.company_id=$1`, company))
		did(c, "/numbers", numbers("", "L"+f.suffix+";"+one, "B"+f.suffix+";"+one), "belongs to another invoice")
		did(c, "/numbers", numbers("", `"L`+f.suffix+`";"`+one+`"`), "1 numbers were stored")
		did(c, "/numbers", numbers("", "L"+f.suffix+";"+one), "0 numbers were stored")
		did(c, "/numbers", numbers("", "L"+f.suffix+";"+two), "has number "+one+" already")
		did(c, "/numbers", numbers("1", "L"+f.suffix+";"+two), "1 numbers were stored")
		require.Equal(t, two, f.text(`SELECT faktur_number FROM ar_invoices WHERE id=$1`, lined))
		second := f.id(`SELECT MAX(id) FROM tax_invoice_files WHERE company_id=$1`, company)
		did(c, fmt.Sprintf("/files/%d/withdraw", second), in(url.Values{"reason": {"x"}}), "have their number already")
		require.NotContains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "L"+f.suffix+"</a>")

		// Two that were swapped, and one that was voided after its file was written.
		free := invoice("N", false, "1000", "0", "1000")
		body = c.do(http.MethodGet, page, nil, nil).Body.String()
		require.NotContains(t, body, "N"+f.suffix+"</a>", "without VAT there is nothing to number")
		require.Regexp(t, `which are not listed here</span>: 1\.`, body)
		did(c, "/invoices", in(url.Values{"invoice_id": {fmt.Sprint(invoice("V", false))}, "transaction_code": {""}, "description": {"Sewa"}}), "The invoice was saved")
		did(c, "/files", in(url.Values{}), "The file was written")
		c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/void", f.id(`SELECT id FROM ar_invoices WHERE number=$1`, "V"+f.suffix)), url.Values{"reason": {"mistake"}}, nil)
		require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "Voided after the file was written</span> V"+f.suffix+"<br>")
		three := "04002600" + f.suffix[len(f.suffix)-8:] + "3"
		did(c, "/numbers", numbers("", "V"+f.suffix+";"+three, "B"+f.suffix+";"+one), "2 numbers were stored. Voided here, so cancel them in Coretax as well: V"+f.suffix)
		require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "V"+f.suffix+" ("+three+")")
		did(c, "/numbers", numbers("1", "L"+f.suffix+";"+one, "B"+f.suffix+";"+two), "2 numbers were stored")
		require.Equal(t, one+" "+two, f.text(`SELECT (SELECT faktur_number FROM ar_invoices WHERE id=$1)||' '||(SELECT faktur_number FROM ar_invoices WHERE id=$2)`, lined, bare))
		did(c, "/numbers", numbers("1", "L"+f.suffix+";"+two, "B"+f.suffix+";x"), "Nothing was stored")
		require.Equal(t, one, f.text(`SELECT number FROM tax_document_numbers n JOIN tax_documents d ON d.id=n.tax_document_id WHERE d.source_id=$1 AND d.source_type='AR_INVOICE'`, lined), "all or none")
		require.NotZero(t, free)
		late := invoice("T", false)
		require.NotZero(t, late)

		// Two that differ in capital letters alone.
		invoice("dua", false)
		invoice("DUA", false)
		small, large := strings.TrimSuffix(three, "3")+"5", strings.TrimSuffix(three, "3")+"6"
		did(c, "/numbers", numbers("", "Dua"+f.suffix+";"+small), "some invoices differ only in capital letters")
		did(c, "/numbers", numbers("", "dua"+f.suffix+";"+small, "DUA"+f.suffix+";"+large), "2 numbers were stored")
		require.Equal(t, small, f.text(`SELECT faktur_number FROM ar_invoices WHERE number=$1`, "dua"+f.suffix))

		// A company that stops using it still sees what waits.
		f.exec(`UPDATE company_tax_identities SET coretax_numbers=FALSE WHERE company_id=$1`, company)
		require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "T"+f.suffix+"</a>")

		// A month is not locked while a number is missing. This one is over for a moment; other suites use it too.
		calendar, ends := f.id(`SELECT accounting_period_id FROM tax_periods WHERE id=$1`, period), f.text(`SELECT end_date::text FROM accounting_periods WHERE id=(SELECT accounting_period_id FROM tax_periods WHERE id=$1)`, period)
		f.exec(`UPDATE accounting_periods SET end_date=start_date WHERE id=$1`, calendar)
		defer f.exec(`UPDATE accounting_periods SET end_date=$2::date WHERE id=$1`, calendar, ends)
		repository := tax.NewRepository(f.pool)
		if f.id(`SELECT EXTRACT(DAY FROM CURRENT_DATE)::bigint`) > 1 {
			require.ErrorIs(t, repository.LockPeriod(t.Context(), company, period, clerk), tax.ErrNoNumber)
			did(c, "/numbers", numbers("", "T"+f.suffix+";"+strings.TrimSuffix(three, "3")+"4"), "1 numbers were stored")
			require.NoError(t, repository.LockPeriod(t.Context(), company, period, clerk))
			did(c, "/numbers", numbers("1", "B"+f.suffix+";"+two), "locked")
		}
	})
}
