package portal

import (
	"errors"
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

// portalUserID returns the signed-in user.
func portalUserID(r *http.Request) (int64, error) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0, shared.ErrUnauthorized
	}
	id, err := strconv.ParseInt(sess.User(), 10, 64)
	if err != nil || id <= 0 {
		return 0, shared.ErrUnauthorized
	}
	return id, nil
}

// portalCompanies returns the companies in which to look for the user as a
// customer, supplier or employee, in this order. The company they picked is
// the only one where they are a customer or supplier; without a pick it is the
// one they work in, then the ones that invited them, and of these first one
// where they are either: page and actions then speak of the same company. Employees are found where
// they are employed, first in the company they work in, whichever portal they
// picked.
func (h *Handler) portalCompanies(r *http.Request, userID int64, kind string) ([]int64, error) {
	member, err := h.memberships(r, userID)
	if err != nil {
		return nil, err
	}
	sess := shared.SessionFromContext(r.Context())
	picked, _ := strconv.ParseInt(sess.Get(portalCompanyKey), 10, 64)
	working, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	if kind != "EMPLOYEE" && slices.ContainsFunc(member, func(m membership) bool { return m.CompanyID == picked }) {
		return []int64{picked}, nil
	}
	if kind == "EMPLOYEE" && h.pool != nil {
		rows, err := h.pool.Query(r.Context(), `SELECT company_id FROM hr_employees WHERE user_id=$1 AND status='ACTIVE' ORDER BY company_id<>$2, company_id`, userID, working)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[int64])
	}
	var companies []int64
	if working > 0 {
		companies = append(companies, working)
	}
	for _, m := range member {
		if m.CompanyID != working {
			companies = append(companies, m.CompanyID)
		}
	}
	for i, company := range companies {
		for _, kind := range []string{"CUSTOMER", "SUPPLIER"} {
			party, err := h.partyIn(r.Context(), userID, company, kind)
			if err != nil {
				return nil, err
			}
			if party > 0 {
				return append([]int64{company}, slices.Delete(slices.Clone(companies), i, i+1)...), nil
			}
		}
	}
	return companies, nil
}

// OnlyHere reports whether somebody has a portal, as a customer, supplier or employee, and no role in the
// application itself. The start page would show them a menu of things they cannot open.
func (h *Handler) OnlyHere(r *http.Request) (only bool, err error) {
	user, err := portalUserID(r)
	if err != nil || h.pool == nil {
		return false, nil
	}
	err = h.pool.QueryRow(r.Context(), `SELECT (EXISTS (SELECT 1 FROM portal_users WHERE user_id=$1 AND active) OR EXISTS (SELECT 1 FROM hr_employees WHERE user_id=$1 AND status='ACTIVE'))
		AND NOT EXISTS (SELECT 1 FROM user_roles WHERE user_id=$1) AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments WHERE user_id=$1)`, user).Scan(&only)
	return only, err
}

// openPortal returns the company whose portal the page shows, 0 for none.
func (h *Handler) openPortal(r *http.Request) (int64, error) {
	for _, kind := range []string{"CUSTOMER", "SUPPLIER", "EMPLOYEE"} {
		_, company, _, err := h.access(r, kind)
		if err == nil {
			return company, nil
		}
		if !errors.Is(err, shared.ErrUnauthorized) {
			return 0, err
		}
	}
	return 0, nil
}

// selectCompany picks which company's portal to use.
func (h *Handler) selectCompany(w http.ResponseWriter, r *http.Request) {
	userID, err := portalUserID(r)
	if err != nil {
		shared.WriteError(w, err)
		return
	}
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
	shared.SessionFromContext(r.Context()).Set(portalCompanyKey, strconv.FormatInt(wanted, 10))
	http.Redirect(w, r, "/portal/app", http.StatusSeeOther)
}
