package orders

import (
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// TestCreateRejectsIncompleteOrUnparsableLines: line arrays of unequal length
// used to index past the shorter slice and panic; they and unparsable values
// are a 400 naming the line (and field), and nothing is created.
func TestCreateRejectsIncompleteOrUnparsableLines(t *testing.T) {
	cases := map[string]struct {
		lines url.Values
		want  string
	}{
		"short product ids": {url.Values{"so_line_id[]": {"1", "2"}, "product_id[]": {"3"}, "quantity[]": {"1", "1"}}, "line 2 is incomplete"},
		"short quantities":  {url.Values{"so_line_id[]": {"1", "2"}, "product_id[]": {"3", "4"}, "quantity[]": {"1"}}, "line 2 is incomplete"},
		"bad quantity":      {url.Values{"so_line_id[]": {"1"}, "product_id[]": {"3"}, "quantity[]": {"one"}}, "line 1: quantity is not a number"},
		"nan quantity":      {url.Values{"so_line_id[]": {"1"}, "product_id[]": {"3"}, "quantity[]": {"NaN"}}, "line 1: quantity is not a number"},
		"inf quantity":      {url.Values{"so_line_id[]": {"1"}, "product_id[]": {"3"}, "quantity[]": {"Inf"}}, "line 1: quantity is not a number"},
		"minus inf":         {url.Values{"so_line_id[]": {"1"}, "product_id[]": {"3"}, "quantity[]": {"-Inf"}}, "line 1: quantity is not a number"},
		"exponent overflow": {url.Values{"so_line_id[]": {"1"}, "product_id[]": {"3"}, "quantity[]": {"1e999"}}, "line 1: quantity is not a number"},
		"huge quantity":     {url.Values{"so_line_id[]": {"1"}, "product_id[]": {"3"}, "quantity[]": {"10000000000"}}, "line 1: quantity is too large"},
		"bad so line id":    {url.Values{"so_line_id[]": {"x"}, "product_id[]": {"3"}, "quantity[]": {"1"}}, "line 1: so_line_id is not a valid id"},
		"bad product id":    {url.Values{"so_line_id[]": {"1"}, "product_id[]": {""}, "quantity[]": {"1"}}, "line 1: product_id is not a valid id"},
	}
	templates, err := view.NewEngine()
	require.NoError(t, err)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := &createCountingRepo{}
			h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), NewService(repo), templates, shared.NewCSRFManager("secret"), rbac.Middleware{})
			form := url.Values{"sales_order_id": {"1"}, "warehouse_id": {"12"}, "delivery_date": {"2100-01-01"}}
			for k, v := range tc.lines {
				form[k] = v
			}
			req := companyTestRequest(t, http.MethodPost, "/delivery/orders", strings.NewReader(form.Encode()), "7", "1")
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			require.NotPanics(t, func() { h.create(rec, req) })
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, formError(rec), tc.want)
			require.Zero(t, repo.created)
		})
	}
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
