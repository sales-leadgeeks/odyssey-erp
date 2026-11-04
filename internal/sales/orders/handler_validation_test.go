package orders

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func validOrderForm() url.Values {
	return url.Values{
		"customer_id": {"5"}, "order_date": {"2100-01-01"}, "currency": {"IDR"},
		"product_id": {"1"}, "fulfillment_warehouse_id": {"3"}, "quantity": {"2"}, "uom": {"PCS"}, "unit_price": {"10"}, "discount_percent": {"0"}, "tax_percent": {"0"},
	}
}

func postOrder(t *testing.T, repo *memoryRepo, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	orderRouter(t, repo, &mockQuoteRepo{}).ServeHTTP(rec, sessionRequest(t, http.MethodPost, target, strings.NewReader(form.Encode()), "7", "1"))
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

func TestOrderCreateValidatesForm(t *testing.T) {
	cases := map[string]struct {
		mutate func(url.Values)
		want   string
	}{
		"incomplete line": {func(f url.Values) { f["product_id"] = []string{"1", "2"} }, "line 2 is incomplete"},
		"discount abc":    {func(f url.Values) { f.Set("discount_percent", "abc") }, "line 1: discount_percent is not a number"},
		"warehouse id":    {func(f url.Values) { f.Set("fulfillment_warehouse_id", "w") }, "line 1: fulfillment_warehouse_id is not a valid id"},
		"customer id":     {func(f url.Values) { f.Set("customer_id", "") }, "customer_id"},
		"order date":      {func(f url.Values) { f.Set("order_date", "2100-02-30") }, "order_date"},
		"expected date":   {func(f url.Values) { f.Set("expected_delivery_date", "soon") }, "expected_delivery_date"},
		"negative qty":    {func(f url.Values) { f.Set("quantity", "-3") }, "quantity must be greater than 0"},
		"no lines": {func(f url.Values) {
			for _, k := range []string{"product_id", "fulfillment_warehouse_id", "quantity", "uom", "unit_price", "discount_percent", "tax_percent"} {
				f.Del(k)
			}
		}, "at least one line is required"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			form := validOrderForm()
			tc.mutate(form)
			repo := newMemoryRepo()
			rec := postOrder(t, repo, "/orders", form)
			require.Equal(t, http.StatusBadRequest, rec.Code, formError(rec))
			require.Contains(t, formError(rec), tc.want)
			require.Empty(t, repo.orders)
		})
	}

	repo := newMemoryRepo()
	rec := postOrder(t, repo, "/orders", validOrderForm())
	require.Equal(t, http.StatusSeeOther, rec.Code, formError(rec))
	require.Len(t, repo.orders, 1)
}

func TestOrderUpdateValidatesForm(t *testing.T) {
	cases := map[string]struct {
		form url.Values
		want string
	}{
		"bad order date":    {url.Values{"order_date": {"x"}}, "order_date"},
		"bad expected date": {url.Values{"expected_delivery_date": {"x"}}, "expected_delivery_date"},
		"incomplete line":   {url.Values{"product_id": {"1"}}, "line 1 is incomplete"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newMemoryRepo()
			draftOrder(repo, SalesOrderStatusDraft)
			rec := postOrder(t, repo, "/orders/1/edit", tc.form)
			require.Equal(t, http.StatusBadRequest, rec.Code, formError(rec))
			require.Contains(t, formError(rec), tc.want)
			require.Zero(t, repo.writes)
			require.Zero(t, repo.deleteLines)
		})
	}
}

// TestOrderActionsRejectBadID: a non-numeric id is a 400, not id 0.
func TestOrderActionsRejectBadID(t *testing.T) {
	for _, action := range []string{"confirm", "cancel"} {
		repo := newMemoryRepo()
		rec := postOrder(t, repo, "/orders/abc/"+action, url.Values{})
		require.Equal(t, http.StatusBadRequest, rec.Code, action)
		require.Empty(t, repo.companies, "%s reached the repository", action)
	}
}
