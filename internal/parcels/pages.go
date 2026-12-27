package parcels

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Pages are the form for parcels, their papers, and the buttons on the page of a load.
type Pages struct {
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	logger    *slog.Logger
}

var _ distribution.Bookings = (*Pages)(nil)

// NewPages returns the pages.
func NewPages(service *Service, templates *view.Engine, csrf *shared.CSRFManager, permissions rbac.Middleware, logger *slog.Logger) *Pages {
	return &Pages{service: service, templates: templates, csrf: csrf, rbac: permissions, logger: logger}
}

func loadPath(r *http.Request) string {
	return "/distribution/loads/" + strconv.FormatInt(shared.FormID(chi.URLParam(r, "id")), 10)
}

// MountRoutes adds the routes below /distribution/loads/{id}/parcels. Whoever can choose the carrier of a load can book.
func (p *Pages) MountRoutes(r chi.Router) {
	r.With(p.rbac.RequireAny(shared.LoadReaders()...)).Get("/{bookingID}/papers/{kind}", p.paper)
	r = r.With(p.rbac.RequireAny(shared.PermDistributionLoadsCreate, shared.PermDistributionLoadsDispatch))
	r.Get("/new", p.form)
	r.Post("/", p.book)
	press := func(path, done string, do func(r *http.Request, by distribution.Actor, load, id int64) error) {
		r.Post("/{bookingID}/"+path, func(w http.ResponseWriter, r *http.Request) {
			_ = r.PostFormValue("") // parses the form
			err := do(r.WithContext(shared.OnceOnly(r, "parcels "+path)), actorOf(r), shared.FormID(chi.URLParam(r, "id")), shared.FormID(chi.URLParam(r, "bookingID")))
			p.outcome(w, r, done, err)
		})
	}
	press("cancel", "Pemesanan dibatalkan; jangan pakai labelnya / The booking is cancelled; do not use its label", func(r *http.Request, by distribution.Actor, load, id int64) error {
		return p.service.Cancel(r.Context(), by, load, id, r.PostFormValue("reason"))
	})
	press("found", "Dicatat / Noted", func(r *http.Request, by distribution.Actor, load, id int64) error {
		if strings.TrimSpace(r.PostFormValue("number")) == "" {
			return invalid("Isi nomor resinya", "Enter the tracking number")
		}
		return p.service.Settle(r.Context(), by, load, id, r.PostFormValue("number"))
	})
	press("missing", "Dicatat; dapat dipesan lagi / Noted; it can be booked again", func(r *http.Request, by distribution.Actor, load, id int64) error {
		return p.service.Settle(r.Context(), by, load, id, "")
	})
	press("take-up", "Dipakai / It is used", func(r *http.Request, by distribution.Actor, load, id int64) error {
		return p.service.TakeUp(r.Context(), by, load, id)
	})
	press("settled", "Dicatat / Noted", func(r *http.Request, by distribution.Actor, load, id int64) error {
		return p.service.DealtWith(r.Context(), by, load, id)
	})
	press("pickup", "Penjemputan diminta dalam semenit / A pickup is asked for within a minute", func(r *http.Request, by distribution.Actor, load, id int64) error {
		return p.service.Fetch(r.Context(), by, load, id, r.PostForm)
	})
	press("pickup/cancel", "Penjemputan dibatalkan dalam semenit / The pickup is cancelled within a minute", func(r *http.Request, by distribution.Actor, load, id int64) error {
		return p.service.DoNotFetch(r.Context(), by, load, id, r.PostFormValue("reason"))
	})
	press("pickup/found", "Dicatat / Noted", func(r *http.Request, by distribution.Actor, load, id int64) error {
		if strings.TrimSpace(r.PostFormValue("number")) == "" {
			return invalid("Isi nomor penjemputannya", "Enter the number of the pickup")
		}
		return p.service.SettlePickup(r.Context(), by, load, id, r.PostFormValue("number"))
	})
	press("pickup/missing", "Dicatat; dapat diminta lagi / Noted; it can be asked for again", func(r *http.Request, by distribution.Actor, load, id int64) error {
		return p.service.SettlePickup(r.Context(), by, load, id, "")
	})
}

func actorOf(r *http.Request) distribution.Actor {
	who, _ := shared.IdentityFromContext(r.Context())
	return distribution.Actor{UserID: who.UserID, CompanyID: who.CompanyID}
}

// Row is a booking on the page of a load.
type Row struct {
	sqlc.BookingsOfLoadRow
	News []sqlc.NewsOfLoadRow
}

// Open says whether it takes its documents.
func (r Row) Open() bool { return r.State != Refused && r.State != Cancelled }

// CanCancel, and the others below, say which buttons there are.
func (r Row) CanCancel() bool {
	return (r.State == Waiting || r.State == Booked) && r.Standing != Delivered && r.Pickup != Asking && r.Pickup != Unclear
}

// CanCorrect says whether somebody may have entered the number of other parcels.
func (r Row) CanCorrect() bool { return r.State == Booked && r.Typed && !r.Proven }

// TurnedUp says whether the carrier has it although somebody has said that it does not.
func (r Row) TurnedUp() bool {
	return r.State == Refused && r.MissingAt.Valid && r.TrackingNumber != ""
}

// CanFetch says whether nobody comes for the parcels yet.
func (r Row) CanFetch() bool {
	return r.State == Booked && r.Standing == "" && (r.Pickup == "" || r.Pickup == Refused || r.Pickup == Cancelled)
}

// CanStopFetching says whether somebody comes who can still be told not to.
func (r Row) CanStopFetching() bool {
	return r.State == Booked && r.Pickup == Waiting || (r.State == Booked || r.State == Cancelled) && r.Pickup == Booked && r.Standing == ""
}

// Troubles are the lines of what went wrong.
func (r Row) Troubles() []string { return lines(r.Trouble) }

// PickupTroubles are those of the pickup.
func (r Row) PickupTroubles() []string { return lines(r.PickupTrouble) }

func lines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// OnLoad is what the page of a load shows.
type OnLoad struct {
	Rows    []Row
	Stops   []Place // that can be booked
	Changes bool
	Ready   string // proposed for a pickup
}

// Place is one that is left to book.
type Place struct {
	Stop  int
	Party string
}

// OfLoad implements distribution.Bookings.
func (p *Pages) OfLoad(ctx context.Context, companyID int64, l distribution.Load, changes bool) (any, error) {
	q := p.service.queries
	rows, err := q.BookingsOfLoad(ctx, sqlc.BookingsOfLoadParams{LoadID: l.ID, CompanyID: companyID})
	if err != nil {
		return nil, err
	}
	news, err := q.NewsOfLoad(ctx, sqlc.NewsOfLoadParams{LoadID: l.ID, CompanyID: companyID})
	if err != nil {
		return nil, err
	}
	shown := OnLoad{Changes: changes, Ready: soon()}
	for _, row := range rows {
		one := Row{BookingsOfLoadRow: row}
		for _, n := range news {
			if n.BookingID == row.ID {
				one.News = append(one.News, n)
			}
		}
		shown.Rows = append(shown.Rows, one)
	}
	if changes && l.Is(distribution.LoadPlanned) {
		_, err := q.CarrierOfLoad(ctx, sqlc.CarrierOfLoadParams{LoadID: l.ID, CompanyID: companyID})
		if err == nil {
			left, err := q.LoadDocumentsToBook(ctx, sqlc.LoadDocumentsToBookParams{LoadID: l.ID, CompanyID: companyID})
			if err != nil {
				return nil, err
			}
			for _, stop := range l.Stops() {
				if slices.ContainsFunc(left, func(d sqlc.LoadDocumentsToBookRow) bool { return int(d.Stop) == stop.Stop }) {
					shown.Stops = append(shown.Stops, Place{stop.Stop, stop.Party})
				}
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if len(shown.Rows) == 0 && len(shown.Stops) == 0 {
		return nil, nil
	}
	return shown, nil
}

func (p *Pages) form(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	stop, _ := strconv.ParseInt(query.Get("stop"), 10, 32)
	d, err := p.service.Draft(r.Context(), actorOf(r).CompanyID, shared.FormID(chi.URLParam(r, "id")), int32(stop), shared.FormID(query.Get("again")))
	if err != nil {
		p.outcome(w, r, "", err)
		return
	}
	p.show(w, r, d, http.StatusOK, nil)
}

func (p *Pages) book(w http.ResponseWriter, r *http.Request) {
	_ = r.PostFormValue("") // parses the form
	stop, _ := strconv.ParseInt(r.PostFormValue("stop"), 10, 32)
	d, err := p.service.Book(shared.OnceOnly(r, "parcels"), actorOf(r), shared.FormID(chi.URLParam(r, "id")), int32(stop), r.PostForm)
	var wrong *shared.ValidationError
	if errors.As(err, &wrong) && len(d.Documents) > 0 {
		p.show(w, r, d, http.StatusUnprocessableEntity, err)
		return
	}
	p.outcome(w, r, "Ekspedisi ditanya dalam semenit; label muncul di sini / The carrier is asked within a minute; the label appears here", err)
}

func (p *Pages) show(w http.ResponseWriter, r *http.Request, d Draft, status int, problem error) {
	data := map[string]any{"D": d, "Terms": terms}
	if problem != nil {
		data["Problem"] = shared.UserMessage(problem)
	}
	sess := shared.SessionFromContext(r.Context())
	token, _ := p.csrf.EnsureToken(r.Context(), sess)
	if err := p.templates.RenderStatus(w, "pages/distribution/parcels.html", view.TemplateData{Title: "Pesan ekspedisi / Book the carrier", CSRFToken: token, Flash: sess.PopFlash(), CurrentPath: "/distribution/loads", Data: data}, status); err != nil {
		p.logger.ErrorContext(r.Context(), "render parcels", slog.Any("error", err))
	}
}

func (p *Pages) outcome(w http.ResponseWriter, r *http.Request, done string, err error) {
	if errors.Is(err, distribution.ErrLoadNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	message := shared.FlashMessage{Kind: "success", Message: done}
	if err != nil {
		p.logger.WarnContext(r.Context(), "parcels: refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: shared.UserMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, loadPath(r), http.StatusSeeOther)
}

// paper sends a label or another paper.
func (p *Pages) paper(w http.ResponseWriter, r *http.Request) {
	paper, err := p.service.queries.BookingPaper(r.Context(), sqlc.BookingPaperParams{ID: shared.FormID(chi.URLParam(r, "bookingID")), CompanyID: actorOf(r).CompanyID, LoadID: shared.FormID(chi.URLParam(r, "id")), Kind: chi.URLParam(r, "kind")})
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		p.logger.ErrorContext(r.Context(), "read a paper of parcels", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	kind, name := "application/octet-stream", paper.Reference+"-"+chi.URLParam(r, "kind")
	if paper.Format == "PDF" {
		kind, name = "application/pdf", name+".pdf"
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	_, _ = w.Write(paper.Content)
}
