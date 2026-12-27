package portal

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Mailer sends invitations. notifications.EmailQueue is one.
type Mailer interface {
	EnqueueEmail(context.Context, notifications.Email) error
}

// SetStaff connects what the pages for staff need: mail, the public address for links in it, and the
// names of customers and suppliers. served says whether the release profile has these pages; without them
// nobody would read what a customer writes or a supplier offers.
func (h *Handler) SetStaff(mailer Mailer, publicURL string, options *choices.Service, served bool) {
	h.mailer, h.publicURL, h.choices, h.staffed = mailer, strings.TrimRight(publicURL, "/"), options, served
}

// SetPayslips connects what prints a payslip of a user, or answers shared.ErrNotFound.
func (h *Handler) SetPayslips(print func(ctx context.Context, companyID, payslipID, userID int64) ([]byte, error)) {
	h.payslip = print
}

// mountStaff serves the pages for those who manage the portal of their company.
func (h *Handler) mountStaff(r chi.Router) {
	r.Use(h.rbac.RequireAny(permPortalManage))
	r.Get("/admin", func(w http.ResponseWriter, r *http.Request) { h.admin(w, r, once{}, nil) })
	r.Post("/admin/invite", h.invite)
	r.Post("/admin/invitations/{id}/revoke", h.revoke)
	r.Post("/admin/members/{id}/access", h.setMember)
	r.Post("/admin/members/{id}/password", h.newPassword)
	r.Get("/admin/conversations/{kind}/{party}", h.conversation)
	r.Post("/admin/conversations/{kind}/{party}", h.reply)
}

// invitation is somebody who was asked in.
type invitation struct {
	ID                       int64
	Email, Name, Kind, Party string
	Expires                  time.Time
	Waiting                  bool
}

// member is somebody who uses the portal of a company as a customer or supplier.
type member struct {
	ID                       int64
	Name, Email, Kind, Party string
	PartyID                  int64
	Active                   bool
	Ours                     bool // the account opens nothing but the portal of this company
}

// talk is a conversation with a customer or supplier.
type talk struct {
	Kind        string
	ID          int64
	Party, Last string
	At          time.Time
	Unanswered  bool
}

// proposal is what a supplier has offered in the portal.
type proposal struct {
	Number, Supplier, Currency string
	Price                      float64
	At                         time.Time
}

const partyName = `COALESCE((SELECT c.name FROM customers c WHERE c.id=x.customer_id),(SELECT s.name FROM suppliers s WHERE s.id=x.supplier_id),'')`

// collect reads rows into structs by the order of their fields.
func collect[T any](ctx context.Context, h *Handler, query string, args ...any) ([]T, error) {
	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// once is what a page shows a single time: the link of an invitation that could not be sent, or the new
// password of somebody who forgot theirs.
type once struct{ Link, Password, For string }

// ours is the condition that account x.user_id opens nothing but the portal of company $1: no role and no
// employment, now or before, and no portal of another company.
const ours = `NOT EXISTS (SELECT 1 FROM user_roles o WHERE o.user_id=x.user_id) AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments o WHERE o.user_id=x.user_id)
	AND NOT EXISTS (SELECT 1 FROM hr_employees o WHERE o.user_id=x.user_id) AND NOT EXISTS (SELECT 1 FROM portal_users o WHERE o.user_id=x.user_id AND o.company_id<>$1)`

// admin shows who uses the portal, what they say and what they offer.
func (h *Handler) admin(w http.ResponseWriter, r *http.Request, shown once, problem error) {
	_, company, ok := portalUser(r)
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	ctx := r.Context()
	invitations, err := collect[invitation](ctx, h, `SELECT x.id,x.email,COALESCE(x.display_name,''),x.portal_type,`+partyName+`,x.expires_at,x.expires_at>NOW() AND x.failed_attempts<$2 FROM portal_invitations x WHERE x.company_id=$1 AND x.accepted_at IS NULL ORDER BY x.id DESC LIMIT 100`, company, maxInvitationAttempts)
	members, err2 := collect[member](ctx, h, `SELECT x.id,COALESCE(u.name,''),u.email,x.portal_type,`+partyName+`,COALESCE(x.customer_id,x.supplier_id,0),x.active,`+ours+` FROM portal_users x JOIN users u ON u.id=x.user_id WHERE x.company_id=$1 ORDER BY LOWER(u.email),x.id LIMIT 1000`, company)
	talks, err3 := collect[talk](ctx, h, `SELECT SPLIT_PART(m.context,':',1),SPLIT_PART(m.context,':',2)::bigint,
			COALESCE(CASE SPLIT_PART(m.context,':',1) WHEN 'customer' THEN (SELECT c.name FROM customers c WHERE c.id=SPLIT_PART(m.context,':',2)::bigint) ELSE (SELECT s.name FROM suppliers s WHERE s.id=SPLIT_PART(m.context,':',2)::bigint) END,''),m.message,m.created_at,
			EXISTS (SELECT 1 FROM portal_users p WHERE p.user_id=m.sender_id AND p.company_id=m.company_id AND p.portal_type<>'EMPLOYEE')
		FROM (SELECT DISTINCT ON (context) * FROM portal_chat_messages WHERE company_id=$1 AND context ~ '^(customer|supplier):[0-9]+$' ORDER BY context,id DESC) m ORDER BY m.id DESC LIMIT 200`, company)
	offers, err4 := collect[proposal](ctx, h, `SELECT q.number,s.name,q.currency::text,n.proposed_price::float8,n.created_at FROM portal_rfq_negotiations n JOIN rfqs q ON q.id=n.rfq_id JOIN suppliers s ON s.id=n.supplier_id WHERE n.company_id=$1 ORDER BY n.id DESC LIMIT 100`, company)
	data := map[string]any{"Invitations": invitations, "Members": members, "Talks": talks, "Offers": offers, "Once": shown, "Form": r.PostForm, "Mails": h.mails()}
	if h.choices != nil {
		customers, err := h.choices.Customers(ctx, company)
		suppliers, err2 := h.choices.Suppliers(ctx, company)
		if err := errors.Join(err, err2); err != nil {
			slog.Error("choices of the portal", slog.Any("error", err))
		}
		data["Customers"], data["Suppliers"] = customers, suppliers
	}
	if err := errors.Join(err, err2, err3, err4); err != nil {
		slog.Error("portal administration", slog.Any("error", err))
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	if shown != (once{}) {
		w.Header().Set("Cache-Control", "no-store")
	}
	status := http.StatusOK
	if problem != nil {
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	h.show(w, r, "pages/portal/admin.html", "Portal", data, status)
}

// show renders a page for staff.
func (h *Handler) show(w http.ResponseWriter, r *http.Request, page, title string, data any, status int) {
	content := view.TemplateData{Title: title, CurrentPath: r.URL.Path, Data: data}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		content.Flash = sess.PopFlash()
		if h.csrf != nil {
			content.CSRFToken, _ = h.csrf.EnsureToken(r.Context(), sess)
		}
	}
	if err := h.templates.RenderStatus(w, page, content, status); err != nil {
		slog.Error("render portal", slog.String("page", page), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

func (h *Handler) mails() bool { return h.mailer != nil && h.publicURL != "" }

// done goes back to a page with a message, or with what went wrong.
func done(w http.ResponseWriter, r *http.Request, target, message string, err error) {
	kind := "success"
	if err != nil {
		slog.Warn("portal action refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		kind, message = "error", shared.UserMessage(err)
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// invite asks a customer or supplier in, by email if the installation sends any.
func (h *Handler) invite(w http.ResponseWriter, r *http.Request) {
	user, company, ok := portalUser(r)
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	kind, number, _ := strings.Cut(r.PostFormValue("party"), ":")
	party, err := strconv.ParseInt(number, 10, 64)
	if err != nil || kind != "CUSTOMER" && kind != "SUPPLIER" {
		h.admin(w, r, once{}, errNoParty)
		return
	}
	// asked looks at the one that goes with the kind.
	in := newInvitation{Email: r.PostFormValue("email"), DisplayName: r.PostFormValue("display_name"), PortalType: kind, CustomerID: &party, SupplierID: &party}
	id, token, err := h.asked(r.Context(), company, user, in)
	if err != nil {
		h.admin(w, r, once{}, err)
		return
	}
	if h.mails() {
		if err = h.send(r.Context(), company, id, in, token); err == nil {
			done(w, r, "/portal/admin", "Undangan dikirim / The invitation was sent", nil)
			return
		}
		slog.Error("send a portal invitation", slog.Int64("invitation_id", id), slog.Any("error", err))
	}
	h.admin(w, r, once{Link: acceptPath + url.QueryEscape(token), For: in.Email}, nil)
}

// acceptPath leads to the sign-in page, whose script shows an invitation. The token stands behind the #,
// so that no server writes it into its log.
const acceptPath = "/auth/login#invitation="

// send mails an invitation to the person whom it is for. Mails are HTML.
func (h *Handler) send(ctx context.Context, company, id int64, in newInvitation, token string) error {
	var sender string
	if err := h.pool.QueryRow(ctx, `SELECT name FROM companies WHERE id=$1`, company).Scan(&sender); err != nil {
		return err
	}
	link := html.EscapeString(h.publicURL + acceptPath + url.QueryEscape(token))
	return h.mailer.EnqueueEmail(ctx, notifications.Email{To: in.address(), CorrelationID: fmt.Sprintf("portal-invitation-%d", id),
		Subject: "Undangan ke portal " + sender + " / Invitation to the portal of " + sender,
		Body: fmt.Sprintf(`<p>%[1]s mengundang Anda ke portalnya untuk melihat faktur, pesanan dan pesan. Buka tautan ini dalam %[2]d jam:</p>
<p><a href="%[3]s">%[3]s</a></p>
<p>%[1]s invites you to its portal, to see invoices, orders and messages. Open the link within %[2]d hours.</p>`, html.EscapeString(sender), in.hours(), link)})
}

// dropInvitations withdraws what is still open for an address in a company, as a customer or as a supplier.
func dropInvitations(ctx context.Context, tx pgx.Tx, company int64, kind, address string) error {
	_, err := tx.Exec(ctx, `DELETE FROM portal_invitations WHERE company_id=$1 AND portal_type=$2 AND LOWER(email)=LOWER($3) AND accepted_at IS NULL`, company, kind, address)
	return err
}

// revoke takes an invitation back that nobody has accepted.
func (h *Handler) revoke(w http.ResponseWriter, r *http.Request) {
	user, company, _ := portalUser(r)
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := pgx.BeginFunc(r.Context(), h.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(r.Context(), `DELETE FROM portal_invitations WHERE id=$1 AND company_id=$2 AND accepted_at IS NULL`, id, company)
		if err == nil && tag.RowsAffected() == 0 {
			err = shared.ErrNotFound
		}
		if err != nil {
			return err
		}
		return shared.RecordAudit(r.Context(), tx, shared.AuditLog{CompanyID: company, ActorID: user, Action: "portal.invitation.revoked", Entity: "portal_invitation", EntityID: strconv.FormatInt(id, 10)})
	})
	done(w, r, "/portal/admin", "Undangan ditarik / The invitation was taken back", err)
}

// setMember closes the portal of the company to somebody, or opens it again. Closing withdraws their open
// invitations, with which they could open it themselves.
func (h *Handler) setMember(w http.ResponseWriter, r *http.Request) {
	user, company, _ := portalUser(r)
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	active := r.PostFormValue("active") == "true"
	err := pgx.BeginFunc(r.Context(), h.pool, func(tx pgx.Tx) error {
		var kind, address string
		var account int64
		err := tx.QueryRow(r.Context(), `SELECT user_id FROM portal_users WHERE id=$1 AND company_id=$2`, id, company).Scan(&account)
		if err == nil && active { // asked before it counts
			err = h.mayJoin(r.Context(), tx, account, company)
		}
		if err == nil {
			err = tx.QueryRow(r.Context(), `UPDATE portal_users x SET active=$3 FROM users u WHERE x.id=$1 AND x.company_id=$2 AND u.id=x.user_id RETURNING x.portal_type,u.email`, id, company, active).Scan(&kind, &address)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			err = shared.ErrNotFound
		}
		if err == nil && !active {
			err = dropInvitations(r.Context(), tx, company, kind, address)
		}
		if err != nil {
			return err
		}
		return shared.RecordAudit(r.Context(), tx, shared.AuditLog{CompanyID: company, ActorID: user, Action: "portal.member.access", Entity: "portal_user", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"active": active}})
	})
	message := "Aksesnya ditutup / Their access was closed"
	if active {
		message = "Aksesnya dibuka / Their access was opened"
	}
	done(w, r, "/portal/admin", message, err)
}

// newPassword gives somebody who has forgotten theirs a new password, which they have to change after
// signing in. Only for accounts that open nothing but the portal of the company: any other belongs to more
// than those who manage it.
func (h *Handler) newPassword(w http.ResponseWriter, r *http.Request) {
	user, company, _ := portalUser(r)
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	code := rand.Text()
	password := code[:5] + "-" + code[5:10] + "-" + code[10:15] + "-" + code[15:20]
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	var address string
	var account int64
	if err == nil {
		err = pgx.BeginFunc(r.Context(), h.pool, func(tx pgx.Tx) error {
			// Locked first and judged afterwards: they may be accepting an invitation of another company.
			if _, err := tx.Exec(r.Context(), `SELECT 1 FROM users u JOIN portal_users x ON x.user_id=u.id WHERE x.id=$1 AND x.company_id=$2 FOR UPDATE OF u`, id, company); err != nil {
				return err
			}
			err := tx.QueryRow(r.Context(), `UPDATE users u SET password_hash=$3,password_change_required=TRUE,session_epoch=u.session_epoch+1,updated_at=NOW()
				FROM portal_users x WHERE x.id=$2 AND x.company_id=$1 AND u.id=x.user_id AND `+ours+` RETURNING u.id,u.email`, company, id, string(hash)).Scan(&account, &address)
			if errors.Is(err, pgx.ErrNoRows) {
				return shared.NewValidationError("", "Akun ini juga dipakai di luar portal ini. Administrator tempat ia bekerja, atau pengelola sistem, yang harus membantu / This account is used beyond this portal. The administrator where they work has to help, or the operator of the system")
			}
			if err != nil {
				return err
			}
			if err := shared.RecordAudit(r.Context(), tx, shared.AuditLog{CompanyID: company, ActorID: user, Action: "portal.member.password", Entity: "portal_user", EntityID: strconv.FormatInt(id, 10)}); err != nil {
				return err
			}
			return shared.RecordAudit(r.Context(), tx, shared.AuditLog{CompanyID: company, ActorID: account, Action: "password.reset_by_administrator", Entity: signin.AuditEntity, EntityID: strconv.FormatInt(account, 10), Meta: map[string]any{"by": user}})
		})
	}
	if err != nil {
		done(w, r, "/portal/admin", "", err)
		return
	}
	if h.given != nil {
		h.given(context.WithoutCancel(r.Context()), account)
	}
	h.admin(w, r, once{Password: password, For: address}, nil) // in no session or log
}

// conversation shows the messages of a customer or supplier.
func (h *Handler) conversation(w http.ResponseWriter, r *http.Request) {
	kind, party := chi.URLParam(r, "kind"), chi.URLParam(r, "party")
	conversation, err := h.chatThread(r, kind+":"+party)
	if err != nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	user, _, _ := portalUser(r)
	messages, err := h.messages(r.Context(), conversation, user)
	var name string
	if err == nil {
		err = h.pool.QueryRow(r.Context(), `SELECT COALESCE(CASE $1 WHEN 'customer' THEN (SELECT name FROM customers WHERE id=$2::bigint AND company_id=$3) ELSE (SELECT name FROM suppliers WHERE id=$2::bigint AND company_id=$3) END,'')`, kind, party, conversation.company).Scan(&name)
	}
	if err != nil {
		slog.Error("portal conversation", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.show(w, r, "pages/portal/conversation.html", "Portal", map[string]any{"Name": name, "Messages": messages, "Path": r.URL.Path}, http.StatusOK)
}

func (h *Handler) reply(w http.ResponseWriter, r *http.Request) {
	conversation, err := h.chatThread(r, chi.URLParam(r, "kind")+":"+chi.URLParam(r, "party"))
	if err != nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	user, _, _ := portalUser(r)
	done(w, r, r.URL.Path, "Pesan dikirim / The message was sent", h.say(r.Context(), conversation, user, r.PostFormValue("message")))
}

// newInvitation is whom a company asks in.
type newInvitation struct {
	Email        string `json:"email"`
	DisplayName  string `json:"display_name"`
	PortalType   string `json:"portal_type"`
	CustomerID   *int64 `json:"customer_id"`
	SupplierID   *int64 `json:"supplier_id"`
	ExpiresHours int    `json:"expires_hours"`
}

// address is how an email is stored: signing in tells capitals apart.
func (in newInvitation) address() string { return strings.ToLower(strings.TrimSpace(in.Email)) }

// hours is how long an invitation holds.
func (in newInvitation) hours() int {
	if in.ExpiresHours <= 0 || in.ExpiresHours > 168 {
		return 72
	}
	return in.ExpiresHours
}

// errNoParty refuses a customer or supplier who is not one of the company.
var errNoParty = shared.NewValidationError("", "Pelanggan atau pemasok ini tidak ada / customer or supplier not found")

// asked stores an invitation and returns the token that opens it.
func (h *Handler) asked(ctx context.Context, company, actor int64, in newInvitation) (id int64, token string, err error) {
	if address, err := mail.ParseAddress(in.address()); err != nil || address.Address != in.address() {
		return 0, "", shared.NewValidationError("", "Isi alamat email yang benar / a valid email is required")
	}
	// The party must be the inviting company's own, and only the one that has been checked is stored.
	var customer, supplier *int64
	own := in.PortalType == "EMPLOYEE"
	switch {
	case in.PortalType == "CUSTOMER" && in.CustomerID != nil:
		customer = in.CustomerID
		err = h.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM customers WHERE id=$1 AND company_id=$2)`, *customer, company).Scan(&own)
	case in.PortalType == "SUPPLIER" && in.SupplierID != nil:
		supplier = in.SupplierID
		err = h.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM suppliers WHERE id=$1 AND company_id=$2)`, *supplier, company).Scan(&own)
	}
	if err != nil {
		return 0, "", err
	}
	if !own {
		return 0, "", errNoParty
	}
	token, hash, err := invitationToken()
	if err != nil {
		return 0, "", err
	}
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO portal_invitations(company_id,email,display_name,portal_type,customer_id,supplier_id,token_hash,expires_at,created_by) VALUES($1,$2,$3,$4,$5,$6,$7,NOW()+make_interval(hours => $8),$9) RETURNING id`, company, in.address(), strings.TrimSpace(in.DisplayName), in.PortalType, customer, supplier, hash, in.hours(), actor).Scan(&id); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: company, ActorID: actor, Action: "portal.invited", Entity: "portal_invitation", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"kind": in.PortalType, "customer_id": customer, "supplier_id": supplier}})
	})
	return id, token, err
}
