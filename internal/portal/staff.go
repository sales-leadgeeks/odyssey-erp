package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Mailer sends invitations. notifications.EmailQueue is one.
type Mailer interface {
	EnqueueEmail(context.Context, notifications.Email) error
}

// SetStaff connects what the pages for staff need: mail, the public address for links in it, and the
// names of customers and suppliers.
func (h *Handler) SetStaff(mailer Mailer, publicURL string, options *choices.Service) {
	h.mailer, h.publicURL, h.choices = mailer, strings.TrimRight(publicURL, "/"), options
}

// mountStaff serves the pages for those who manage the portal of their company.
func (h *Handler) mountStaff(r chi.Router) {
	r.Use(h.rbac.RequireAny(permPortalManage))
	r.Get("/admin", func(w http.ResponseWriter, r *http.Request) { h.admin(w, r, "", nil) })
	r.Post("/admin/invite", h.invite)
	r.Post("/admin/invitations/{id}/revoke", h.revoke)
	r.Post("/admin/members/{id}/access", h.setMember)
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

// admin shows who uses the portal, what they say and what they offer. link is that of an invitation that
// could not be sent; the page shows it once.
func (h *Handler) admin(w http.ResponseWriter, r *http.Request, link string, problem error) {
	_, company, ok := portalUser(r)
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	ctx := r.Context()
	invitations, err := collect[invitation](ctx, h, `SELECT x.id,x.email,COALESCE(x.display_name,''),x.portal_type,`+partyName+`,x.expires_at,x.expires_at>NOW() AND x.failed_attempts<$2 FROM portal_invitations x WHERE x.company_id=$1 AND x.accepted_at IS NULL ORDER BY x.id DESC LIMIT 100`, company, maxInvitationAttempts)
	members, err2 := collect[member](ctx, h, `SELECT x.id,COALESCE(u.name,''),u.email,x.portal_type,`+partyName+`,COALESCE(x.customer_id,x.supplier_id,0),x.active FROM portal_users x JOIN users u ON u.id=x.user_id WHERE x.company_id=$1 ORDER BY LOWER(u.email),x.id LIMIT 1000`, company)
	talks, err3 := collect[talk](ctx, h, `SELECT SPLIT_PART(m.context,':',1),SPLIT_PART(m.context,':',2)::bigint,
			COALESCE(CASE SPLIT_PART(m.context,':',1) WHEN 'customer' THEN (SELECT c.name FROM customers c WHERE c.id=SPLIT_PART(m.context,':',2)::bigint) ELSE (SELECT s.name FROM suppliers s WHERE s.id=SPLIT_PART(m.context,':',2)::bigint) END,''),m.message,m.created_at,
			EXISTS (SELECT 1 FROM portal_users p WHERE p.user_id=m.sender_id AND p.company_id=m.company_id AND p.portal_type<>'EMPLOYEE')
		FROM (SELECT DISTINCT ON (context) * FROM portal_chat_messages WHERE company_id=$1 AND context ~ '^(customer|supplier):[0-9]+$' ORDER BY context,id DESC) m ORDER BY m.id DESC LIMIT 200`, company)
	offers, err4 := collect[proposal](ctx, h, `SELECT q.number,s.name,q.currency::text,n.proposed_price::float8,n.created_at FROM portal_rfq_negotiations n JOIN rfqs q ON q.id=n.rfq_id JOIN suppliers s ON s.id=n.supplier_id WHERE n.company_id=$1 ORDER BY n.id DESC LIMIT 100`, company)
	data := map[string]any{"Invitations": invitations, "Members": members, "Talks": talks, "Offers": offers, "Link": link, "Form": r.PostForm, "Mails": h.mails()}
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
	status := http.StatusOK
	if problem != nil {
		status, data["Problem"] = http.StatusBadRequest, explain(problem)
	}
	h.show(w, r, "pages/portal/admin.html", "Portal", data, status)
}

// explain is what a user reads about an error.
func explain(err error) string {
	var invalid *shared.ValidationError
	if errors.As(err, &invalid) {
		return invalid.Error()
	}
	return shared.UserSafeMessage(err)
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
		kind, message = "error", explain(err)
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
		h.admin(w, r, "", errNoParty)
		return
	}
	// asked looks at the one that goes with the kind.
	in := newInvitation{Email: strings.TrimSpace(r.PostFormValue("email")), DisplayName: r.PostFormValue("display_name"), PortalType: kind, CustomerID: &party, SupplierID: &party}
	id, token, err := h.asked(r.Context(), company, user, in)
	if err != nil {
		h.admin(w, r, "", err)
		return
	}
	if h.mails() {
		if err = h.send(r.Context(), company, id, in, token); err == nil {
			done(w, r, "/portal/admin", "Undangan dikirim / The invitation was sent", nil)
			return
		}
		slog.Error("send a portal invitation", slog.Int64("invitation_id", id), slog.Any("error", err))
	}
	h.admin(w, r, acceptPath+url.QueryEscape(token), nil)
}

// acceptPath leads to the sign-in page, whose script shows an invitation. The token stands behind the #,
// so that no server writes it into its log.
const acceptPath = "/auth/login#invitation="

// send mails an invitation to the person whom it is for.
func (h *Handler) send(ctx context.Context, company, id int64, in newInvitation, token string) error {
	var sender string
	if err := h.pool.QueryRow(ctx, `SELECT name FROM companies WHERE id=$1`, company).Scan(&sender); err != nil {
		return err
	}
	return h.mailer.EnqueueEmail(ctx, notifications.Email{To: in.Email, CorrelationID: fmt.Sprintf("portal-invitation-%d", id),
		Subject: "Undangan ke portal " + sender + " / Invitation to the portal of " + sender,
		Body: fmt.Sprintf("%[1]s mengundang Anda ke portalnya untuk melihat faktur, pesanan dan pesan. Buka tautan ini dalam %[2]d jam:\n\n%[3]s\n\n%[1]s invites you to its portal, to see invoices, orders and messages. Open the link within %[2]d hours.",
			sender, in.hours(), h.publicURL+acceptPath+url.QueryEscape(token))})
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

// setMember closes the portal of the company to somebody, or opens it again.
func (h *Handler) setMember(w http.ResponseWriter, r *http.Request) {
	user, company, _ := portalUser(r)
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	active := r.PostFormValue("active") == "true"
	err := pgx.BeginFunc(r.Context(), h.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(r.Context(), `UPDATE portal_users SET active=$3 WHERE id=$1 AND company_id=$2`, id, company, active)
		if err == nil && tag.RowsAffected() == 0 {
			err = shared.ErrNotFound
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
	if address, err := mail.ParseAddress(in.Email); err != nil || address.Address != in.Email {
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
		if err := tx.QueryRow(ctx, `INSERT INTO portal_invitations(company_id,email,display_name,portal_type,customer_id,supplier_id,token_hash,expires_at,created_by) VALUES($1,$2,$3,$4,$5,$6,$7,NOW()+make_interval(hours => $8),$9) RETURNING id`, company, in.Email, strings.TrimSpace(in.DisplayName), in.PortalType, customer, supplier, hash, in.hours(), actor).Scan(&id); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: company, ActorID: actor, Action: "portal.invited", Entity: "portal_invitation", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"kind": in.PortalType, "customer_id": customer, "supplier_id": supplier}})
	})
	return id, token, err
}
