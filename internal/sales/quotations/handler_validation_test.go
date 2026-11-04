package quotations

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// validQuotationForm is a complete one-line quotation form; tests override
// fields to break one thing at a time.
func validQuotationForm() url.Values {
	return url.Values{
		"customer_id": {"5"}, "quote_date": {"2100-01-01"}, "valid_until": {"2100-02-01"}, "currency": {"IDR"},
		"product_id": {"1"}, "quantity": {"2"}, "uom": {"PCS"}, "unit_price": {"10"}, "discount_percent": {"0"}, "tax_percent": {"0"},
	}
}

func postQuotation(t *testing.T, repo *memoryRepo, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	quotationRouter(t, repo).ServeHTTP(rec, sessionRequest(t, http.MethodPost, target, strings.NewReader(form.Encode()), "7", "1"))
	return rec
}

// formError returns the rendered form error (or a body prefix) so failures
// stay readable.
func formError(rec *httptest.ResponseRecorder) string {
	b := html.UnescapeString(rec.Body.String())
	for _, marker := range []string{"Error:</strong>", "Please correct the following errors:"} {
		if i := strings.Index(b, marker); i >= 0 {
			end := i + 400
			if end > len(b) {
				end = len(b)
			}
			return strings.Join(strings.Fields(b[i:end]), " ")
		}
	}
	if len(b) > 300 {
		return b[:300]
	}
	return b
}

// TestQuotationCreateRejectsIncompleteLines: two product_id values with one
// quantity used to index past the quantity slice and panic; it is a 400
// naming the incomplete line, and nothing is written.
func TestQuotationCreateRejectsIncompleteLines(t *testing.T) {
	form := validQuotationForm()
	form["product_id"] = []string{"1", "2"}
	repo := newMemoryRepo()
	rec := postQuotation(t, repo, "/quotations", form)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, formError(rec), "line 2 is incomplete")
	require.Empty(t, repo.quotations)
}

// TestQuotationCreateBlankPercentsMeanZero: blank discount/tax percent post as
// 0 (the form default), as before.
func TestQuotationCreateBlankPercentsMeanZero(t *testing.T) {
	form := validQuotationForm()
	form.Set("discount_percent", "")
	form.Set("tax_percent", "")
	repo := newMemoryRepo()
	rec := postQuotation(t, repo, "/quotations", form)
	require.Equal(t, http.StatusSeeOther, rec.Code, formError(rec))
	require.Len(t, repo.lines, 1)
	require.Zero(t, repo.lines[0].DiscountPercent)
	require.Zero(t, repo.lines[0].TaxPercent)
}

// TestQuotationCreateRejectsUnparsableValues: every other unparsable value is
// a 400 that names the field (and the line for line fields).
func TestQuotationCreateRejectsUnparsableValues(t *testing.T) {
	cases := map[string]struct {
		mutate func(url.Values)
		want   string
	}{
		"discount abc on line 2": {func(f url.Values) {
			f["product_id"] = []string{"1", "2"}
			f["quantity"] = []string{"1", "1"}
			f["uom"] = []string{"PCS", "PCS"}
			f["unit_price"] = []string{"10", "10"}
			f["discount_percent"] = []string{"0", "abc"}
			f["tax_percent"] = []string{"0", "0"}
		}, "line 2: discount_percent is not a number"},
		"unit price":     {func(f url.Values) { f.Set("unit_price", "ten") }, "line 1: unit_price is not a number"},
		"quantity blank": {func(f url.Values) { f.Set("quantity", "") }, "line 1: quantity is not a number"},
		"product id":     {func(f url.Values) { f.Set("product_id", "x") }, "line 1: product_id is not a valid id"},
		"customer id":    {func(f url.Values) { f.Set("customer_id", "five") }, "customer_id"},
		"quote date":     {func(f url.Values) { f.Set("quote_date", "01/01/2100") }, "quote_date"},
		"valid until":    {func(f url.Values) { f.Set("valid_until", "") }, "valid_until"},
		"negative qty":   {func(f url.Values) { f.Set("quantity", "-1") }, "quantity must be greater than 0"},
		"no lines": {func(f url.Values) {
			for _, k := range []string{"product_id", "quantity", "uom", "unit_price", "discount_percent", "tax_percent"} {
				f.Del(k)
			}
		}, "at least one line is required"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			form := validQuotationForm()
			tc.mutate(form)
			repo := newMemoryRepo()
			rec := postQuotation(t, repo, "/quotations", form)
			require.Equal(t, http.StatusBadRequest, rec.Code, formError(rec))
			require.Contains(t, formError(rec), tc.want)
			require.Empty(t, repo.quotations)
		})
	}
}

// TestQuotationUpdateValidatesLinesAndDates: Update without product_id is a
// header-only update; a bad date or an incomplete line is a 400 and nothing
// is written.
func TestQuotationUpdateValidatesLinesAndDates(t *testing.T) {
	cases := map[string]struct {
		form url.Values
		want string
	}{
		"bad quote date":   {url.Values{"quote_date": {"tomorrow"}}, "quote_date"},
		"bad valid until":  {url.Values{"valid_until": {"2100-13-01"}}, "valid_until"},
		"incomplete line":  {url.Values{"product_id": {"1"}, "quantity": {"1"}}, "line 1 is incomplete"},
		"negative price":   {url.Values{"product_id": {"1"}, "quantity": {"1"}, "uom": {"PCS"}, "unit_price": {"-5"}, "discount_percent": {""}, "tax_percent": {""}}, "unit_price must be at least 0"},
		"blank product id": {url.Values{"product_id": {""}, "quantity": {""}, "uom": {""}, "unit_price": {""}, "discount_percent": {""}, "tax_percent": {""}}, "line 1: product_id is not a valid id"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newMemoryRepo()
			seedQuotation(repo, QuotationStatusDraft)
			rec := postQuotation(t, repo, "/quotations/1/edit", tc.form)
			require.Equal(t, http.StatusBadRequest, rec.Code, formError(rec))
			require.Contains(t, formError(rec), tc.want)
			require.Zero(t, repo.writes)
			require.Zero(t, repo.deleteLines)
		})
	}

	repo := newMemoryRepo()
	seedQuotation(repo, QuotationStatusDraft)
	rec := postQuotation(t, repo, "/quotations/1/edit", url.Values{"notes": {"header only"}})
	require.Equal(t, http.StatusSeeOther, rec.Code, formError(rec))
	require.Zero(t, repo.deleteLines, "lines omitted means header-only")
}

// TestQuotationActionsRejectBadID: a non-numeric id is a 400 (it used to
// become id 0 and a not-found flash).
func TestQuotationActionsRejectBadID(t *testing.T) {
	for _, action := range []string{"submit", "approve", "reject"} {
		repo := newMemoryRepo()
		rec := postQuotation(t, repo, "/quotations/abc/"+action, url.Values{})
		require.Equal(t, http.StatusBadRequest, rec.Code, action)
		require.Empty(t, repo.companies, "%s reached the repository", action)
	}
}
