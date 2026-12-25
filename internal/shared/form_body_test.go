package shared

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFormBodyReadsJSONAsAForm(t *testing.T) {
	body := FormBody{
		Names:   []string{"product_id", "quantity", "short", "idempotency_key", "line_product_id", "line_quantity", "line_note"},
		Amounts: []string{"quantity", "line_quantity"},
		Lists:   map[string]string{"lines": "line_"},
	}
	read := func(kind, sent string) (url.Values, int) {
		var got url.Values
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(sent))
		r.Header.Set("Content-Type", kind)
		r.Header.Set("Idempotency-Key", "k")
		w := httptest.NewRecorder()
		body.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.PostForm })).ServeHTTP(w, r)
		return got, w.Code
	}
	const isJSON, isForm = "application/json", "application/x-www-form-urlencoded"
	for sent, want := range map[string]url.Values{
		``: {"idempotency_key": {"k"}},
		`{"product_id":5,"quantity":3e0,"short":true,"unknown":1}`:      {"product_id": {"5"}, "quantity": {"3"}, "short": {"true"}, "idempotency_key": {"k"}},
		`{"ProductID":5,"Quantity":0.30000000000000004,"product":null}`: {"product_id": {"5"}, "quantity": {"0.3"}, "idempotency_key": {"k"}},
		`{"line_note":{"a":[1,"b"]},"product_id":null}`:                 {"idempotency_key": {"k"}, "line_note": {`{"a":[1,"b"]}`}},
		`{"idempotency_key":"mine","Lines":[{"ProductID":1,"quantity":2},{"product_id":3,"note":"x"}]}`: {"idempotency_key": {"mine"},
			"line_product_id": {"1", "3"}, "line_quantity": {"2", ""}, "line_note": {"", "x"}},
	} {
		got, code := read(isJSON, sent)
		require.Equal(t, http.StatusOK, code, sent)
		require.Equal(t, want, got, sent)
	}
	got, _ := read(isForm, "product_id=5&quantity=1&line_product_id=1&line_product_id=3")
	require.Equal(t, []string{"1", "3"}, got["line_product_id"])
	for _, sent := range []string{`[1]`, `{"lines":[1]}`, `{"product_id":5.0}`, `{"product_id":"x"}`, `{"lines":[{"product_id":1},{"product_id":2e0}]}`} {
		_, code := read(isJSON, sent)
		require.Equal(t, http.StatusBadRequest, code, sent)
	}
	_, code := read(isForm, "line_product_id=1&line_product_id=x")
	require.Equal(t, http.StatusBadRequest, code)
}
