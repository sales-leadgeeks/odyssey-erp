package portal

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// portalCompanyKey holds the company whose portal the account is looking at.
// It is not the session's company_id, on purpose: that one opens internal
// pages, where roles held elsewhere would then count. Being someone's customer
// must never lead there.
const portalCompanyKey = "portal_company_id"

type membership struct {
	CompanyID int64
	Company   string
}

func (h *Handler) memberships(r *http.Request, userID int64) ([]membership, error) {
	if h.pool == nil {
		return nil, nil
	}
	rows, err := h.pool.Query(r.Context(), `SELECT DISTINCT c.id, c.name FROM portal_users pu JOIN companies c ON c.id=pu.company_id WHERE pu.user_id=$1 AND pu.active ORDER BY c.name, c.id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[membership])
}

// partyUser returns the signed-in user and the company whose portal they use:
// the one they picked, while they still belong to it; else the company they
// work in; else the first that invited them.
func (h *Handler) partyUser(r *http.Request) (userID, companyID int64, err error) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0, 0, shared.ErrUnauthorized
	}
	userID, err = strconv.ParseInt(sess.User(), 10, 64)
	if err != nil || userID <= 0 {
		return 0, 0, shared.ErrUnauthorized
	}
	member, err := h.memberships(r, userID)
	if err != nil {
		return 0, 0, err
	}
	picked, _ := strconv.ParseInt(sess.Get(portalCompanyKey), 10, 64)
	if slices.ContainsFunc(member, func(m membership) bool { return m.CompanyID == picked }) {
		return userID, picked, nil
	}
	if working, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64); working > 0 {
		return userID, working, nil
	}
	if len(member) > 0 {
		return userID, member[0].CompanyID, nil
	}
	return 0, 0, shared.ErrUnauthorized
}

// selectCompany picks which company's portal to use.
func (h *Handler) selectCompany(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil || sess.User() == "" {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return
	}
	userID, _ := strconv.ParseInt(sess.User(), 10, 64)
	wanted, _ := strconv.ParseInt(r.PostFormValue("company_id"), 10, 64)
	member, err := h.memberships(r, userID)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	if !slices.ContainsFunc(member, func(m membership) bool { return m.CompanyID == wanted }) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	sess.Set(portalCompanyKey, strconv.FormatInt(wanted, 10))
	http.Redirect(w, r, "/portal/app", http.StatusSeeOther)
}
