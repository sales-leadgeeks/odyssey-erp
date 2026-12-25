package app

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// otherCompany answers a page view of a record of another company, or returns false.
type otherCompany func(w http.ResponseWriter, r *http.Request, company int64) bool

// ownPage reports an address of ours without a host, which a browser cannot take for another site.
func ownPage(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && !strings.ContainsAny(path, "\\\r\n\t")
}

// offerOtherCompany lets somebody who works in several companies go to the one whose record a link names, such as in
// an email. Whoever does not work there gets the same answer as for a record that does not exist.
func (p RouterParams) offerOtherCompany(globalRoles []string) otherCompany {
	return func(w http.ResponseWriter, r *http.Request, company int64) bool {
		sess := shared.SessionFromContext(r.Context())
		if company <= 0 || r.Method != http.MethodGet || !isPageView(r) || sess == nil || p.Templates == nil || p.CSRFManager == nil {
			return false
		}
		userID, _ := strconv.ParseInt(sess.User(), 10, 64)
		companies, err := loadWorkspaceCompanies(r.Context(), p.Pool, userID, globalRoles)
		if err != nil {
			p.Logger.Error("list the companies of a user", slog.Any("error", err))
			return false
		}
		for _, c := range companies {
			if c.ID != company {
				continue
			}
			token, _ := p.CSRFManager.EnsureToken(r.Context(), sess)
			if err := p.Templates.RenderStatus(w, "pages/other_company.html", view.TemplateData{Title: "Perusahaan lain / Another company", CSRFToken: token, CurrentPath: r.URL.Path,
				Data: map[string]any{"ID": c.ID, "Name": c.Name, "Open": r.URL.RequestURI()}}, http.StatusNotFound); err != nil {
				p.Logger.Error("render other company", slog.Any("error", err))
			}
			return true
		}
		return false
	}
}
