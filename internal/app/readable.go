package app

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// readable reports whether PostgreSQL can store a text. It refuses zero bytes and what is
// not UTF-8, and a query with such a value would fail as if the server were at fault.
func readable(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}

// refuseUnreadable answers a request whose address has such a text. Those in a body are
// refused by requestFields.
func refuseUnreadable(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok := readable(r.URL.Path)
		for name, values := range r.URL.Query() {
			ok = ok && readable(name) && readable(strings.Join(values, ""))
		}
		if !ok {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		next.ServeHTTP(w, r)
	})
}
