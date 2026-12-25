package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/httprate"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

const (
	permPortalManage  = "portal.manage"
	maxPortalMessage  = 4000
	maxPortalMetadata = 4096

	maxInvitationAttempts = 5
	maxPassword           = 72 // bytes, what bcrypt reads
)

// invitationRateLimiter is as strict as the one on sign-in: accepting an
// invitation can check a password too.
func invitationRateLimiter() func(http.Handler) http.Handler {
	return httprate.Limit(5, time.Minute, httprate.WithKeyFuncs(httprate.KeyByIP))
}

var (
	errInvitedAccount = errors.New("portal: invited email has an account with another password")
	errChooseFirst    = errors.New("portal: the password of the account was made by somebody else")
)

// invitedUser returns the account an accepted invitation is attached to. A new
// email gets an account with the chosen password. An existing one is only
// linked when the caller knows its password: the invitation proves that a
// company invited the address, not that the caller owns the account.
func (h *Handler) invitedUser(ctx context.Context, tx pgx.Tx, email, name, password, network string) (int64, error) {
	var id int64
	var hash string
	var active, choose bool
	err := tx.QueryRow(ctx, `SELECT id,password_hash,is_active,password_change_required FROM users WHERE LOWER(email)=LOWER($1) ORDER BY id LIMIT 1 FOR NO KEY UPDATE`, email).Scan(&id, &hash, &active, &choose)
	switch {
	case err == nil:
		if !active {
			hash = ""
		}
		if h.signIn == nil {
			return 0, errors.New("portal: sign-in check is not connected")
		}
		// Counted with the passwords tried at the sign-in form.
		if err := h.signIn.SignIn(ctx, email, network, hash, password); errors.Is(err, signin.ErrWrongPassword) {
			return 0, errInvitedAccount
		} else if err != nil {
			return 0, err
		}
		if choose {
			return 0, errChooseFirst // somebody else knows this password
		}
		return id, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return 0, err
	}
	created, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return 0, err
	}
	// A concurrent insert of the same address fails here on the unique key.
	err = tx.QueryRow(ctx, `INSERT INTO users(email,password_hash,name,is_active) VALUES(LOWER($1),$2,$3,TRUE) RETURNING id`, email, string(created), name).Scan(&id)
	return id, err
}

func (h *Handler) updateProfile(w http.ResponseWriter, r *http.Request) {
	uid, err := portalUserID(r)
	if err != nil {
		shared.WriteError(w, err)
		return
	}
	var in struct {
		DisplayName string `json:"display_name"`
		Phone       string `json:"phone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	in.DisplayName, in.Phone = strings.TrimSpace(in.DisplayName), strings.TrimSpace(in.Phone)
	if in.DisplayName == "" || len(in.DisplayName) > 200 || len(in.Phone) > 40 {
		http.Error(w, "Isi nama; telepon paling banyak 40 karakter / Enter a name; the phone has 40 characters at most (display_name, phone)", http.StatusBadRequest)
		return
	}
	if _, err := h.pool.Exec(r.Context(), `UPDATE users SET name=$1, phone=NULLIF($2,''), updated_at=NOW() WHERE id=$3`, in.DisplayName, in.Phone, uid); err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// chat is one conversation between a company and a customer or supplier.
type chat struct {
	company int64
	thread  string
}

// chatThread returns the conversation the caller takes part in. A customer or
// supplier has one with the company and need not name it; an account that is
// both may. Asking for one the caller has no part in is refused, never answered
// with another.
// Staff who manage the portal choose one of the company they work in, by naming
// the customer or supplier.
func (h *Handler) chatThread(r *http.Request, requested string) (chat, error) {
	if requested == "general" {
		requested = "" // what the page script of earlier releases sends, and browsers keep
	}
	var own []chat
	for _, kind := range []string{"CUSTOMER", "SUPPLIER"} {
		_, cid, id, err := h.access(r, kind)
		if err == nil && id > 0 {
			own = append(own, chat{cid, fmt.Sprintf("%s:%d", strings.ToLower(kind), id)})
		}
		if err != nil && !errors.Is(err, shared.ErrUnauthorized) {
			return chat{}, err
		}
	}
	for _, c := range own {
		if requested == "" || requested == c.thread {
			return c, nil
		}
	}
	_, company, ok := portalUser(r)
	if !ok {
		if sess := shared.SessionFromContext(r.Context()); sess == nil || sess.User() == "" {
			return chat{}, shared.ErrUnauthorized
		}
		return chat{}, shared.ErrForbidden
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		return chat{}, err
	}
	if !slices.Contains(granted, permPortalManage) {
		return chat{}, shared.ErrForbidden
	}
	kind, raw, _ := strings.Cut(requested, ":")
	id, err := strconv.ParseInt(raw, 10, 64)
	table := map[string]string{"customer": "customers", "supplier": "suppliers"}[kind]
	if err != nil || table == "" {
		return chat{}, shared.ErrInvalidInput
	}
	var ours bool
	if err := h.pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id=$1 AND company_id=$2)`, id, company).Scan(&ours); err != nil {
		return chat{}, err
	}
	if !ours {
		return chat{}, shared.ErrNotFound
	}
	return chat{company, fmt.Sprintf("%s:%d", kind, id)}, nil
}

func (h *Handler) sendChatMessage(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Context string `json:"context"`
		Message string `json:"message"`
	}
	// Access is decided before the body is judged: a body that does not parse
	// leaves the context empty, which names no thread.
	decodeErr := json.NewDecoder(r.Body).Decode(&in)
	conversation, err := h.chatThread(r, in.Context)
	if err != nil {
		shared.WriteError(w, err)
		return
	}
	if decodeErr != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, decodeErr)
		return
	}
	uid, _ := strconv.ParseInt(shared.SessionFromContext(r.Context()).User(), 10, 64)
	if err := h.say(r.Context(), conversation, uid, in.Message); errors.Is(err, errMessage) {
		http.Error(w, shared.UserMessage(err), http.StatusBadRequest)
		return
	} else if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

var errMessage = shared.NewValidationError("", "Pesan 1 sampai 4000 karakter / message must have 1 to 4000 characters")

// say adds a message to a conversation.
func (h *Handler) say(ctx context.Context, conversation chat, user int64, message string) error {
	message = strings.TrimSpace(message)
	if message == "" || len(message) > maxPortalMessage {
		return errMessage
	}
	_, err := h.pool.Exec(ctx, `INSERT INTO portal_chat_messages(company_id, sender_id, context, message) VALUES($1,$2,$3,$4)`, conversation.company, user, conversation.thread, message)
	return err
}

// chatMessage is a message of a conversation.
type chatMessage struct {
	SenderID  int64     `json:"sender_id"`
	Mine      bool      `json:"mine"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
	Sender    string    `json:"sender"`
	Staff     bool      `json:"staff"` // written by the company that runs the portal
}

// messages returns the last messages of a conversation, the newest at the end.
func (h *Handler) messages(ctx context.Context, conversation chat, user int64) ([]chatMessage, error) {
	rows, err := h.pool.Query(ctx, `SELECT m.sender_id, m.sender_id=$3, m.message, m.created_at, COALESCE(u.name,''),
			NOT EXISTS (SELECT 1 FROM portal_users p WHERE p.user_id=m.sender_id AND p.company_id=$1 AND $2 IN ('customer:'||p.customer_id,'supplier:'||p.supplier_id))
		FROM (SELECT id, sender_id, message, created_at FROM portal_chat_messages WHERE company_id=$1 AND context=$2 ORDER BY id DESC LIMIT 200) m LEFT JOIN users u ON u.id=m.sender_id ORDER BY m.id`, conversation.company, conversation.thread, user)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[chatMessage])
}

func (h *Handler) getChatMessages(w http.ResponseWriter, r *http.Request) {
	conversation, err := h.chatThread(r, r.URL.Query().Get("context"))
	if err != nil {
		shared.WriteError(w, err)
		return
	}
	uid, _ := strconv.ParseInt(shared.SessionFromContext(r.Context()).User(), 10, 64)
	messages, err := h.messages(r.Context(), conversation, uid)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	portalJSON(w, messages)
}

// negotiateRFQ records a supplier's price proposal. The supplier is the one
// the portal account belongs to, and only an open RFQ it was invited to
// accepts one.
func (h *Handler) negotiateRFQ(w http.ResponseWriter, r *http.Request) {
	_, cid, supplierID, err := h.access(r, "SUPPLIER")
	if err != nil {
		if errors.Is(err, shared.ErrUnauthorized) {
			err = shared.ErrForbidden
		}
		shared.WriteError(w, err)
		return
	}
	var in struct {
		RFQID         int64       `json:"rfq_id"`
		ProposedPrice json.Number `json:"proposed_price"`
		Price         string      `json:"price"` // as a person typed it
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	offered := in.ProposedPrice.String()
	if in.Price != "" {
		if offered, err = shared.ParseMoneyText(in.Price); err != nil {
			offered = ""
		}
	}
	price, err := accountingmoney.Parse(offered, 4)
	if err != nil || price.Cmp(accountingmoney.Must("0", 4)) <= 0 {
		http.Error(w, "Isi harga lebih dari nol, misalnya 1500000.50 / proposed_price must be a positive amount, such as 1500000.50", http.StatusBadRequest)
		return
	}
	tag, err := h.pool.Exec(r.Context(), `INSERT INTO portal_rfq_negotiations(company_id, rfq_id, supplier_id, proposed_price)
		SELECT q.company_id, q.id, s.supplier_id, $4::numeric
		FROM rfqs q JOIN rfq_suppliers s ON s.rfq_id=q.id AND s.supplier_id=$3
		WHERE q.id=$1 AND q.company_id=$2 AND q.status='ISSUED' AND q.response_due_at>NOW() AND s.status<>'DECLINED'`, in.RFQID, cid, supplierID, price.String())
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	if tag.RowsAffected() == 0 {
		shared.WriteError(w, shared.ErrNotFound)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) recordAnalyticsEvent(w http.ResponseWriter, r *http.Request) {
	uid, err := portalUserID(r)
	if err != nil {
		shared.WriteError(w, err)
		return
	}
	cid, err := h.openPortal(r)
	if err == nil && cid == 0 {
		err = shared.ErrForbidden // belongs to no portal, so there is nothing to count
	}
	if err != nil {
		shared.WriteError(w, err)
		return
	}
	var in struct {
		EventType string         `json:"event_type"`
		Metadata  map[string]any `json:"metadata"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*maxPortalMetadata)).Decode(&in); err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	meta, err := json.Marshal(in.Metadata)
	if err != nil || in.EventType == "" || len(in.EventType) > 100 || len(meta) > maxPortalMetadata {
		http.Error(w, "event_type is required and metadata must be small", http.StatusBadRequest)
		return
	}
	if _, err := h.pool.Exec(r.Context(), `INSERT INTO portal_analytics_events(company_id, user_id, event_type, metadata) VALUES($1,$2,$3,$4)`, cid, uid, in.EventType, meta); err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}
