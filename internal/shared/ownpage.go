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
// there is nothing to see, and what a provider sends back is in their address. A download is none either: the browser
// would stay on the form without a word.
func ReturnPage(page string) bool {
	where, _, _ := strings.Cut(page, "?")
	where, _, _ = strings.Cut(where, "#")
	where = path.Clean(where)
	last := path.Base(where)
	return OwnPage(page) && where != "/" && where != "/auth" && !strings.HasPrefix(where, "/auth/") && !strings.Contains(last, ".") && !downloads[last]
}

// downloads are the last parts of addresses that answer with a file.
var downloads = map[string]bool{"download": true, "export": true, "pdf": true, "csv": true, "xlsx": true}

// SignInPage is where a visitor signs in who has opened a page, and goes on to it afterwards.
func SignInPage(r *http.Request) string {
	if r.Method != http.MethodGet {
		return "/auth/login"
	}
	return SignInFor(r.URL.RequestURI())
}

// SignInFor is SignInPage for an address.
func SignInFor(page string) string {
	if !ReturnPage(page) {
		return "/auth/login"
	}
	return "/auth/login?open=" + url.QueryEscape(page)
}
