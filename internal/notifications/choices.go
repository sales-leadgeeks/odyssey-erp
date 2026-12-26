package notifications

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// ChoicesPage is where people choose how they get each kind of notice.
const ChoicesPage = "/settings/notices"

// DaysAhead is how many days before something is due people hear of it, unless their company has chosen otherwise.
const DaysAhead = 3

// Inbox is where people find all notices that they have got in the app.
const Inbox = "/notices"

// Choices is the page on which people choose how they get each kind of notice, and on which those who manage a company say
// how early its people hear of what is due; and the page with the notices themselves.
type Choices struct {
	pool      *pgxpool.Pool
	logger    *slog.Logger
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	groups    []Group // that this release sends
}

// NewChoices builds the page for the kinds that a release sends.
func NewChoices(pool *pgxpool.Pool, logger *slog.Logger, templates *view.Engine, csrf *shared.CSRFManager, access rbac.Middleware, served func(route string) bool) *Choices {
	c := &Choices{pool: pool, logger: logger, templates: templates, csrf: csrf, rbac: access}
	for _, group := range Kinds {
		kinds := slices.DeleteFunc(slices.Clone(group.Kinds), func(k Kind) bool { return !served(k.Route) })
		if len(kinds) > 0 {
			c.groups = append(c.groups, Group{group.Name, kinds})
		}
	}
	return c
}

// MountRoutes mounts the page. inCompany guards what concerns a company.
func (c *Choices) MountRoutes(r chi.Router, inCompany ...func(http.Handler) http.Handler) {
	r.Get(ChoicesPage, c.show)
	r.Post(ChoicesPage, c.save)
	r.Get(Inbox, c.inbox)
	r.Post(Inbox+"/read", c.read)
	r.With(inCompany...).With(c.rbac.RequireAny(shared.PermOrgEdit)).Post(ChoicesPage+"/company", c.saveCompany)
}

// choice is a kind with what somebody has chosen. Without a choice they get it both ways.
type choice struct {
	Kind
	InApp, Email bool
}

func (c *Choices) show(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	person, ok := recipientID(r)
	if !ok {
		http.Redirect(w, r, shared.SignInPage(r), http.StatusSeeOther)
		return
	}
	chosen, err := c.chosen(ctx, person)
	if err != nil {
		c.failed(w, r, err)
		return
	}
	type group struct {
		Name    string
		Choices []choice
	}
	groups := make([]group, len(c.groups))
	for i, g := range c.groups {
		groups[i].Name = g.Name
		for _, kind := range g.Kinds {
			way, made := chosen[kind.Type]
			if !made || kind.Always {
				way = Channels{InApp: true, Email: true}
			}
			groups[i].Choices = append(groups[i].Choices, choice{kind, way.InApp, way.Email})
		}
	}
	data := map[string]any{"Groups": groups}
	if company, _ := shared.CompanyIDFromContext(ctx); company > 0 {
		granted, err := c.rbac.Granted(r.WithContext(rbac.InCompany(ctx)))
		if err != nil {
			c.failed(w, r, err)
			return
		}
		days := DaysAhead
		if err := c.pool.QueryRow(ctx, `SELECT COALESCE((SELECT days_ahead FROM notice_settings WHERE company_id=$1),$2)`, company, days).Scan(&days); err != nil {
			c.failed(w, r, err)
			return
		}
		data["Days"], data["Manages"] = strconv.Itoa(days), slices.Contains(granted, shared.PermOrgEdit)
	}
	c.render(w, r, "settings_notices", "Pilihan notifikasi / Choices of notices", data)
}

func (c *Choices) render(w http.ResponseWriter, r *http.Request, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := c.csrf.EnsureToken(r.Context(), sess)
	if err := c.templates.Render(w, "pages/"+page+".html", view.TemplateData{Title: title, CSRFToken: token, Flash: sess.PopFlash(), CurrentPath: r.URL.Path, Data: data}); err != nil {
		c.failed(w, r, err)
	}
}

const inboxRows = 50

// inbox shows the notices of somebody, the newest first: those that they have not read, those that they have, or all.
func (c *Choices) inbox(w http.ResponseWriter, r *http.Request) {
	person, ok := recipientID(r)
	if !ok {
		http.Redirect(w, r, shared.SignInPage(r), http.StatusSeeOther)
		return
	}
	state := r.URL.Query().Get("show")
	if state != "UNREAD" && state != "READ" {
		state = ""
	}
	repo := NewRepository(c.pool)
	found, err := repo.List(r.Context(), person, state, shared.FormID(r.URL.Query().Get("before")), inboxRows+1)
	if err != nil {
		c.failed(w, r, err)
		return
	}
	unread, err := repo.UnreadCount(r.Context(), person)
	if err != nil {
		c.failed(w, r, err)
		return
	}
	type notice struct {
		Notification
		Lines []string // each in both languages, or a name
	}
	notices := make([]notice, min(len(found), inboxRows))
	for i := range notices {
		notices[i] = notice{found[i], strings.Split(found[i].Body, "\n")}
		if !strings.HasPrefix(found[i].URL, "/") || strings.HasPrefix(found[i].URL, "//") {
			notices[i].URL = "" // as the bell does
		}
	}
	data := map[string]any{"Notices": notices, "Show": state, "Unread": unread, "Chooses": len(c.groups) > 0, "From": r.URL.Query().Get("before") != ""}
	if len(found) > inboxRows {
		data["Older"] = notices[inboxRows-1].ID
	}
	c.render(w, r, "notices", "Notifikasi / Notices", data)
}

// read marks one notice as read, or all of them.
func (c *Choices) read(w http.ResponseWriter, r *http.Request) {
	person, ok := recipientID(r)
	if !ok {
		http.Redirect(w, r, shared.SignInPage(r), http.StatusSeeOther)
		return
	}
	repo, now, id := NewRepository(c.pool), time.Now(), shared.FormID(r.PostFormValue("id"))
	var err error
	switch {
	case id > 0:
		_, err = repo.MarkRead(r.Context(), person, id, now) // one that is not theirs, or was read before, changes nothing
	case r.PostFormValue("all") == "yes" && r.PostFormValue("id") == "":
		_, err = repo.MarkAllRead(r.Context(), person, now)
	default:
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	if err != nil {
		c.failed(w, r, err)
		return
	}
	back := Inbox
	if show := r.PostFormValue("show"); show == "UNREAD" || show == "READ" {
		back += "?show=" + show
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (c *Choices) chosen(ctx context.Context, person int64) (map[string]Channels, error) {
	rows, err := c.pool.Query(ctx, `SELECT notification_type,in_app_enabled,email_enabled FROM notification_preferences WHERE user_id=$1`, person)
	if err != nil {
		return nil, err
	}
	chosen := map[string]Channels{}
	var kind string
	var way Channels
	_, err = pgx.ForEachRow(rows, []any{&kind, &way.InApp, &way.Email}, func() error { chosen[kind] = way; return nil })
	return chosen, err
}

// save stores the choices of the kinds that the page showed. What somebody gets by phone is not on it and stays.
func (c *Choices) save(w http.ResponseWriter, r *http.Request) {
	person, ok := recipientID(r)
	if !ok {
		http.Redirect(w, r, shared.SignInPage(r), http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	var kinds []string
	var inApp, email []bool
	for _, group := range c.groups {
		for _, kind := range group.Kinds {
			if !kind.Always && slices.Contains(r.PostForm["kind"], kind.Type) {
				kinds, inApp, email = append(kinds, kind.Type), append(inApp, slices.Contains(r.PostForm["in_app"], kind.Type)), append(email, slices.Contains(r.PostForm["email"], kind.Type))
			}
		}
	}
	if _, err := c.pool.Exec(r.Context(), `INSERT INTO notification_preferences(user_id,notification_type,in_app_enabled,email_enabled) SELECT $1,k,a,e FROM UNNEST($2::text[],$3::boolean[],$4::boolean[]) x(k,a,e)
		ON CONFLICT (user_id,notification_type) DO UPDATE SET in_app_enabled=EXCLUDED.in_app_enabled,email_enabled=EXCLUDED.email_enabled,updated_at=NOW()`, person, kinds, inApp, email); err != nil {
		c.failed(w, r, err)
		return
	}
	c.done(w, r, "success", "Pilihan Anda disimpan / Your choices were saved")
}

func (c *Choices) saveCompany(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	identity, _ := shared.IdentityFromContext(ctx)
	days, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("days")))
	if err != nil || days < 0 || days > 60 {
		c.done(w, r, "danger", "Isi 0 sampai 60 hari / Enter 0 to 60 days")
		return
	}
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO notice_settings(company_id,days_ahead,changed_by) VALUES($1,$2,$3)
			ON CONFLICT (company_id) DO UPDATE SET days_ahead=EXCLUDED.days_ahead,changed_by=EXCLUDED.changed_by,changed_at=NOW()`, identity.CompanyID, days, identity.UserID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: identity.CompanyID, ActorID: identity.UserID, Action: "notices.days_ahead", Entity: "notice_settings", EntityID: strconv.FormatInt(identity.CompanyID, 10), Meta: map[string]any{"days": days}})
	})
	if err != nil {
		c.failed(w, r, err)
		return
	}
	c.done(w, r, "success", "Tersimpan / Saved")
}

func (c *Choices) done(w http.ResponseWriter, r *http.Request, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, ChoicesPage, http.StatusSeeOther)
}

func (c *Choices) failed(w http.ResponseWriter, r *http.Request, err error) {
	c.logger.Error("choices of notices", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}
