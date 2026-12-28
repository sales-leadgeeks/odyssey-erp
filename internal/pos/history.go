package pos

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const historyPath = "/pos/history"

// SetPages gives the handler what its pages need; without it there is only the till.
func (h *Handler) SetPages(templates *view.Engine, csrf *shared.CSRFManager) {
	h.templates, h.csrf = templates, csrf
}

func (h *Handler) mountPages(r chi.Router) {
	r.Route("/history", func(r chi.Router) {
		look, manage := h.rbac.RequireAny(shared.PermPOSView, shared.PermPOSManage), h.rbac.RequireAny(shared.PermPOSManage)
		r.With(look).Get("/", h.sessions)
		r.With(look).Get("/sessions/{id}", h.session)
		r.With(look).Get("/tickets/{id}", h.ticket)
		r.With(manage).Post("/sessions/{id}/accept", h.accept)
		r.With(manage).Post("/tickets/{id}/return", h.giveBack)
	})
}

// SessionRow is a session with what it took. Expected, Counted and Difference are empty while it is open: the
// cashier counts first.
type SessionRow struct {
	ID                            int64
	Terminal, Cashier, Status     string
	Opened                        time.Time
	Closed                        *time.Time
	Tickets                       int
	Sales                         string
	Float                         string
	Expected, Counted, Difference *string
	AcceptedBy, AcceptedNote      string
	AcceptedAt                    *time.Time
	Own                           bool // of whoever looks, or counted by them
}

// Differs says that a drawer had too much or too little.
func (s SessionRow) Differs() bool { return s.Difference != nil && *s.Difference != "0.00" }

const sessionsPerPage = 50

const sessionQuery = ` s.id,t.code||' '||t.name,COALESCE(NULLIF(u.name,''),u.email),s.status,s.opened_at,s.closed_at,
		(SELECT COUNT(*)::int FROM pos_tickets k WHERE k.session_id=s.id AND k.status IN ('COMPLETED','REFUNDED')),
		(SELECT COALESCE(SUM(k.total),0)::text FROM pos_tickets k WHERE k.session_id=s.id AND k.status IN ('COMPLETED','REFUNDED')),
		s.opening_float::text,(s.closing_amount-s.variance)::text,s.closing_amount::text,s.variance::text,
		COALESCE(NULLIF(a.name,''),a.email,''),COALESCE(s.accepted_note,''),s.accepted_at,$2 IN (s.cashier_id,COALESCE(s.closed_by,s.cashier_id))
	FROM pos_sessions s JOIN pos_terminals t ON t.id=s.terminal_id JOIN users u ON u.id=s.cashier_id LEFT JOIN users a ON a.id=s.accepted_by WHERE s.company_id=$1 AND `

func (h *Handler) sessions(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	number := strings.TrimSpace(r.URL.Query().Get("number"))
	var tickets []TicketRow
	if number != "" {
		var err error
		if tickets, err = ticketRows(h.pool.Query(r.Context(), `SELECT`+ticketQuery+`POSITION(UPPER($2::text) IN k.number)>0 ORDER BY k.id DESC LIMIT 50`, c.CompanyID, number)); err != nil {
			h.fail(w, r, err)
			return
		}
		if len(tickets) == 1 {
			http.Redirect(w, r, ticketPath(tickets[0].ID), http.StatusSeeOther)
			return
		}
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 100000)
	differences := r.URL.Query().Get("differences") == "1"
	rows, err := h.pool.Query(r.Context(), `SELECT`+sessionQuery+`(NOT $3 OR s.status='CLOSED' AND s.variance<>0 AND s.accepted_at IS NULL) ORDER BY s.id DESC LIMIT $4 OFFSET $5`, c.CompanyID, c.UserID, differences, sessionsPerPage+1, (page-1)*sessionsPerPage)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	sessions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[SessionRow])
	if err != nil {
		h.fail(w, r, err)
		return
	}
	more := len(sessions) > sessionsPerPage
	if more {
		sessions = sessions[:sessionsPerPage]
	}
	h.page(w, r, c, "pages/pos/history.html", "Sesi dan tiket kasir / Till sessions and tickets", map[string]any{"Sessions": sessions, "Tickets": tickets, "Number": number, "Differences": differences, "Newer": page - 1, "Older": page + 1, "More": more})
}

// MethodRow is what a session took and gave back by one method.
type MethodRow struct{ Method, Taken, GivenBack, Left string }

func (h *Handler) session(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	id := pageID(r)
	rows, err := h.pool.Query(r.Context(), `SELECT`+sessionQuery+`s.id=$3`, c.CompanyID, c.UserID, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	session, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[SessionRow])
	if err != nil {
		h.fail(w, r, err)
		return
	}
	// Money comes in with the tickets of the session, and goes out of the drawer that gave it back.
	if rows, err = h.pool.Query(r.Context(), `SELECT method,SUM(taken)::text,SUM(back)::text,SUM(taken-back)::text FROM (
			SELECT p.method,p.amount AS taken,0::numeric(20,2) AS back FROM pos_payments p JOIN pos_tickets k ON k.id=p.ticket_id WHERE k.session_id=$1 AND k.company_id=$3
			UNION ALL SELECT b.method,0::numeric(20,2),b.amount FROM pos_refund_payments b JOIN pos_refunds r ON r.id=b.refund_id WHERE r.session_id=$1) m
		GROUP BY method ORDER BY ARRAY_POSITION($2::text[],method)`, id, methods, c.CompanyID); err != nil {
		h.fail(w, r, err)
		return
	}
	money, err := pgx.CollectRows(rows, pgx.RowToStructByPos[MethodRow])
	if err != nil {
		h.fail(w, r, err)
		return
	}
	open := session.Closed == nil
	if open { // the cashier counts before anybody can tell them
		money = slices.DeleteFunc(money, func(m MethodRow) bool { return m.Method == "CASH" })
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 100000)
	tickets, err := ticketRows(h.pool.Query(r.Context(), `SELECT`+ticketQuery+`k.session_id=$2 ORDER BY k.id DESC LIMIT $3 OFFSET $4`, c.CompanyID, id, ticketsPerPage+1, (page-1)*ticketsPerPage))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	more := len(tickets) > ticketsPerPage
	if more {
		tickets = tickets[:ticketsPerPage]
	}
	day := shared.BusinessToday()
	if session.Closed != nil {
		day = shared.BusinessDate(*session.Closed)
	}
	h.page(w, r, c, "pages/pos/session.html", "Sesi kasir / Till session", map[string]any{"Session": session, "Money": money, "Open": open, "Tickets": tickets, "Day": day, "Newer": page - 1, "Older": page + 1, "More": more})
}

// TicketRow is a ticket in a list.
type TicketRow struct {
	ID                                      int64
	Number, Status, Currency, Total, Return string
	Created                                 time.Time
	Methods                                 string
	SessionID                               int64
	Terminal, Cashier                       string
}

const ticketsPerPage = 100

const ticketQuery = ` k.id,k.number,k.status,k.currency::text,k.total::text,COALESCE((SELECT SUM(b.amount) FROM pos_refund_payments b JOIN pos_refunds r ON r.id=b.refund_id WHERE r.ticket_id=k.id),0)::text,COALESCE(k.completed_at,k.created_at),
			COALESCE((SELECT STRING_AGG(DISTINCT method,' ') FROM pos_payments WHERE ticket_id=k.id),''),k.session_id,t.code||' '||t.name,COALESCE(NULLIF(u.name,''),u.email)
		FROM pos_tickets k JOIN pos_sessions s ON s.id=k.session_id JOIN pos_terminals t ON t.id=s.terminal_id JOIN users u ON u.id=k.created_by
		WHERE k.company_id=$1 AND `

func ticketRows(rows pgx.Rows, err error) ([]TicketRow, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TicketRow])
}

// LineRow is a line of a ticket, and how much of it has not come back.
type LineRow struct {
	ID                                             int64
	Product, Quantity, Price, Discount, Tax, Total string
	Back, Left                                     string
	List                                           string // the price list that the price is from
	Unit, Pieces                                   string // of a line in a further unit: its name, and the quantity in the base unit
}

// RefundRow is what went back at once.
type RefundRow struct {
	ID                          int64
	At                          time.Time
	By, Reason, Amount, Methods string // CASH=7.00 CARD=13.00
	Goods                       string
	SessionID                   int64
}

// Way is money that goes back by one method.
type Way struct{ Method, Amount string }

// Ways says how much went back by which method.
func (r RefundRow) Ways() []Way {
	var out []Way
	for _, part := range strings.Fields(r.Methods) {
		method, amount, _ := strings.Cut(part, "=")
		out = append(out, Way{method, amount})
	}
	return out
}

// giveOut says what to hand out, and by which method: the machine for cards has to be told.
func giveOut(currency string, money []MethodCents) string {
	if len(money) == 0 {
		return "Pengembalian dicatat; tidak ada uang yang kembali / The return was recorded; no money goes back"
	}
	var indonesian, english []string
	for _, part := range money {
		names := map[string][2]string{"CASH": {"tunai", "cash"}, "CARD": {"kartu", "card"}, "BANK": {"QRIS atau transfer", "QRIS or transfer"}}[part.Method]
		amount := message.NewPrinter(language.Indonesian).Sprintf("%s %.2f", currency, float64(part.Cents)/100)
		indonesian, english = append(indonesian, names[0]+" "+amount), append(english, names[1]+" "+amount)
	}
	return "Pengembalian dicatat. Kembalikan " + strings.Join(indonesian, ", ") + " / The return was recorded. Give back " + strings.Join(english, ", ")
}

func (h *Handler) ticket(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	id := pageID(r)
	found, err := ticketRows(h.pool.Query(r.Context(), `SELECT`+ticketQuery+`k.id=$2`, c.CompanyID, id))
	if err == nil && len(found) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Ticket": found[0], "Request": uuid.NewString(), "Methods": strings.Fields(found[0].Methods)}
	rows, err := h.pool.Query(r.Context(), `SELECT l.id,p.sku||' — '||p.name,TRIM_SCALE(COALESCE(l.written_qty,l.quantity))::text,COALESCE(l.written_price,l.unit_price)::text,l.discount::text,l.tax_amount::text,(COALESCE(l.written_qty*l.written_price,l.quantity*l.unit_price)-l.discount+l.tax_amount)::numeric(20,2)::text,TRIM_SCALE(b.quantity*f.den/f.num)::text,TRIM_SCALE((l.quantity-b.quantity)*f.den/f.num)::text,COALESCE(x.name,''),
			COALESCE(l.written_unit,''),TRIM_SCALE(l.quantity)::text||' '||n.code
		FROM pos_ticket_lines l JOIN products p ON p.id=l.product_id JOIN units n ON n.id=p.unit_id CROSS JOIN LATERAL (SELECT COALESCE(l.written_num,1)::numeric AS num,COALESCE(l.written_den,1) AS den) f LEFT JOIN price_list_periods v ON v.id=l.price_list_period_id LEFT JOIN price_lists x ON x.id=v.price_list_id CROSS JOIN LATERAL (SELECT COALESCE(SUM(quantity),0) AS quantity FROM pos_refund_lines WHERE ticket_line_id=l.id) b WHERE l.ticket_id=$1 ORDER BY l.id`, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if data["Lines"], err = pgx.CollectRows(rows, pgx.RowToStructByPos[LineRow]); err != nil {
		h.fail(w, r, err)
		return
	}
	if rows, err = h.pool.Query(r.Context(), `SELECT r.id,r.created_at,COALESCE(NULLIF(u.name,''),u.email),r.reason,COALESCE((SELECT SUM(amount) FROM pos_refund_payments WHERE refund_id=r.id),0)::text,COALESCE((SELECT STRING_AGG(method||'='||amount,' ' ORDER BY method DESC) FROM pos_refund_payments WHERE refund_id=r.id),''),
			COALESCE((SELECT STRING_AGG(TRIM_SCALE(b.quantity*COALESCE(l.written_den,1)/COALESCE(l.written_num,1))||COALESCE(' '||l.written_unit,'')||' × '||p.sku,', ' ORDER BY l.id) FROM pos_refund_lines b JOIN pos_ticket_lines l ON l.id=b.ticket_line_id JOIN products p ON p.id=l.product_id WHERE b.refund_id=r.id),''),r.session_id
		FROM pos_refunds r JOIN users u ON u.id=r.created_by WHERE r.ticket_id=$1 ORDER BY r.id`, id); err != nil {
		h.fail(w, r, err)
		return
	}
	if data["Refunds"], err = pgx.CollectRows(rows, pgx.RowToStructByPos[RefundRow]); err != nil {
		h.fail(w, r, err)
		return
	}
	if h.lots != nil {
		lines := data["Lines"].([]LineRow)
		sold := make([]inventory.TakenLine, len(lines))
		for i, line := range lines {
			sold[i].Code = saleCode(id, line.ID)
		}
		taken, err := h.lots.Taken(r.Context(), c.CompanyID, 0, sold)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		granted, _ := h.rbac.Granted(r)
		taken.Back, taken.Names = fmt.Sprintf("/pos/history/tickets/%d", id), slices.Contains(granted, shared.PermInventoryEdit)
		data["Taken"] = taken
	}
	h.page(w, r, c, "pages/pos/ticket.html", "Tiket / Ticket "+found[0].Number, data)
}

func ticketPath(id int64) string  { return historyPath + "/tickets/" + strconv.FormatInt(id, 10) }
func sessionPath(id int64) string { return historyPath + "/sessions/" + strconv.FormatInt(id, 10) }

func pageID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

// giveBack takes the quantities of the form. All of them empty is a mistake and not a return of everything.
func (h *Handler) giveBack(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	in := Return{Reason: r.PostFormValue("reason"), Method: r.PostFormValue("method"), Request: r.PostFormValue("request"), Lines: map[int64]int64{0: 0}}
	var err error
	if r.PostFormValue("all") == "1" {
		in.Lines = nil
	} else {
		quantities := r.PostForm["quantity"]
		for i, text := range r.PostForm["ticket_line_id"] {
			line, lineErr := strconv.ParseInt(text, 10, 64)
			if i >= len(quantities) || strings.TrimSpace(quantities[i]) == "" {
				continue
			}
			quantity, quantityErr := strconv.ParseInt(strings.TrimSpace(quantities[i]), 10, 64)
			if lineErr != nil || quantityErr != nil || quantity < 0 {
				if err = ErrInvalidAmount; lineErr == nil {
					err = h.partOf(r.Context(), c.CompanyID, line, quantities[i])
				}
			}
			in.Lines[line] = quantity
		}
	}
	id := pageID(r)
	var returned Ticket
	if err == nil {
		returned, err = h.till.Refund(r.Context(), c, id, in)
	}
	h.outcome(w, r, ticketPath(id), giveOut(returned.Currency, returned.Returned), err)
}

// partOf says why a quantity such as 0.25 of a line is not taken.
func (h *Handler) partOf(ctx context.Context, companyID, line int64, text string) error {
	var further bool
	err := h.pool.QueryRow(ctx, `SELECT l.written_unit_id IS NOT NULL FROM pos_ticket_lines l JOIN pos_tickets t ON t.id=l.ticket_id WHERE l.id=$1 AND t.company_id=$2`, line, companyID).Scan(&further)
	if quantity, parsed := shared.ParseAmount(text); err == nil && parsed == nil && quantity > 0 && further {
		return ErrPartOfUnit
	}
	return ErrInvalidAmount
}

func (h *Handler) accept(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	id := pageID(r)
	day, err := shared.DayOr(r.PostFormValue("date"), shared.BusinessToday())
	if err == nil {
		err = h.till.Accept(r.Context(), c, id, day, r.PostFormValue("note"), r.PostFormValue("booked") == "1")
	}
	h.outcome(w, r, sessionPath(id), "Selisih diterima / The difference was accepted", err)
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	slog.ErrorContext(r.Context(), "till history", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// outcome goes to a page with what happened.
func (h *Handler) outcome(w http.ResponseWriter, r *http.Request, path, success string, err error) {
	message := shared.FlashMessage{Kind: "success", Message: success}
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, err)
		return
	}
	if err != nil {
		slog.WarnContext(r.Context(), "till refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		text := shared.UserSafeMessage(err)
		var hold *inventory.QualityHoldError
		if errors.As(err, &hold) {
			text = "Barang ditahan mutu / The goods are on a quality hold: " + hold.Reason
		}
		message = shared.FlashMessage{Kind: "danger", Message: text}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request, c Cashier, name, title string, data map[string]any) {
	var currency string
	if err := h.pool.QueryRow(r.Context(), `SELECT base_currency::text FROM companies WHERE id=$1`, c.CompanyID).Scan(&currency); err != nil {
		h.fail(w, r, err)
		return
	}
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	data["Manages"], data["Currency"] = c.Manages, currency
	if err := h.templates.Render(w, name, view.TemplateData{Title: title, CSRFToken: token, Flash: sess.PopFlash(), CurrentPath: historyPath, Data: data}); err != nil {
		h.fail(w, r, err)
	}
}
