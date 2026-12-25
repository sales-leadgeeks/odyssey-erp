package shared

import (
	"net/http"
	"net/url"
	"strings"
)

// OwnPage reports an address of ours without a host, which a browser cannot take for another site.
func OwnPage(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && len(path) <= 2000 && !strings.ContainsFunc(path, func(r rune) bool { return r == '\\' || r <= ' ' })
}

// SignInPage is where a visitor signs in who has opened a page, and goes on to it afterwards.
func SignInPage(r *http.Request) string {
	page := r.URL.RequestURI()
	if r.Method != http.MethodGet || page == "/" || !OwnPage(page) {
		return "/auth/login"
	}
	return "/auth/login?open=" + url.QueryEscape(page)
}
