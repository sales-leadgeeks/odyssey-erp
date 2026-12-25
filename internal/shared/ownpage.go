package shared

import (
	"net/http"
	"net/url"
	"path"
	"strings"
)

// OwnPage reports an address of ours without a host, which a browser cannot take for another site.
func OwnPage(page string) bool {
	return strings.HasPrefix(page, "/") && !strings.HasPrefix(page, "//") && len(page) <= 2000 && !strings.ContainsFunc(page, func(r rune) bool { return r == '\\' || r <= ' ' })
}

// ReturnPage reports a page of ours to which somebody goes on after signing in. Those of signing in itself are none:
// there is nothing to see, and what a provider sends back is in their address.
func ReturnPage(page string) bool {
	where, _, _ := strings.Cut(page, "?")
	where, _, _ = strings.Cut(where, "#")
	where = path.Clean(where)
	return OwnPage(page) && where != "/" && where != "/auth" && !strings.HasPrefix(where, "/auth/")
}

// SignInPage is where a visitor signs in who has opened a page, and goes on to it afterwards.
func SignInPage(r *http.Request) string {
	page := r.URL.RequestURI()
	if r.Method != http.MethodGet || !ReturnPage(page) {
		return "/auth/login"
	}
	return "/auth/login?open=" + url.QueryEscape(page)
}
