package app

import (
	"html/template"
	"net/http"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// The script keeps what stands behind a #, such as an invitation, which a refresh would lose.
var arrival = template.Must(template.New("arrival").Parse(`<!DOCTYPE html>
<html lang="id"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Odyssey ERP</title>
<script src="/static/js/pages/arrive.js"></script><noscript><meta http-equiv="refresh" content="0;url={{ . }}"></noscript></head>
<body><p><a id="arrive" href="{{ . }}">Lanjut / Continue</a></p></body></html>
`))

// arrivedParam marks an address that was opened again. It is also what makes the browser load an address that differs
// in nothing else but what stands behind the #.
const arrivedParam = "arrived"

// arrive lets somebody in who follows a link from an email or comes back from a provider. The browser leaves the cookie
// of the session out then, because it is SameSite=Strict, and the form that they would see replaces their session. The
// answer is a page of ours that opens the same address again, once, and this time with the cookie.
func arrive(sessions *shared.SessionManager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header
			if r.Method != http.MethodGet || header.Get("Sec-Fetch-Site") != "cross-site" || header.Get("Sec-Fetch-Mode") != "navigate" || header.Get("Sec-Fetch-Dest") != "document" ||
				strings.HasPrefix(r.URL.Path, "//") || r.URL.Query().Has(arrivedParam) {
				next.ServeHTTP(w, r)
				return
			}
			if _, err := r.Cookie(sessions.CookieName()); err == nil {
				next.ServeHTTP(w, r)
				return
			}
			address := *r.URL
			if address.RawQuery != "" {
				address.RawQuery += "&"
			}
			address.RawQuery += arrivedParam + "=1"
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			_ = arrival.Execute(w, address.RequestURI())
		})
	}
}
