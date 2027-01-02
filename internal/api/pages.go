package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// PagePath is where people manage keys and webhooks.
const PagePath = "/settings/api"

// Pages is where people manage the keys of programs, and who is told what.
type Pages struct {
	api       *Handler
	logger    *slog.Logger
	templates *view.Engine
	rbac      rbac.Middleware
}

// NewPages builds the pages for an API.
func NewPages(api *Handler, logger *slog.Logger, templates *view.Engine, rbac rbac.Middleware) *Pages {
	return &Pages{api: api, logger: logger, templates: templates, rbac: rbac}
}

// MountRoutes registers the routes below PagePath.
func (p *Pages) MountRoutes(r chi.Router) {
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { p.page(w, r, http.StatusOK, nil) })
	r.Post("/keys", p.createKey)
	r.Post("/keys/{id}/revoke", p.act("Kunci dicabut / The key was revoked", revokeKeys, "revoke", "api_key"))
	r.Post("/webhooks", p.createWebhooks)
	r.Post("/webhooks/{id}/pause", p.act("Webhook dihentikan sementara / The webhook is paused", `UPDATE webhook_subscriptions SET active=FALSE WHERE id=$1 AND company_id=$2 AND active`, "pause", "webhook"))
	r.Post("/webhooks/{id}/resume", p.act("Webhook berjalan lagi / The webhook goes on", `UPDATE webhook_subscriptions SET active=TRUE,failures=0,quiet_until=NULL,failing_since=NULL WHERE id=$1 AND company_id=$2 AND NOT active`, "resume", "webhook"))
	r.Post("/webhooks/{id}/remove", p.act("Webhook dihapus / The webhook was removed", `DELETE FROM webhook_subscriptions WHERE id=$1 AND company_id=$2`, "remove", "webhook"))
	r.Post("/webhooks/{id}/test", p.act("Percobaan dikirim dalam semenit / A test is sent within a minute", `WITH s AS (UPDATE webhook_subscriptions SET quiet_until=NULL WHERE id=$1 AND company_id=$2 AND active RETURNING id,company_id)
		INSERT INTO webhook_deliveries(subscription_id,event_id,payload,next_attempt_at)
		SELECT s.id,x.event,jsonb_build_object('event_id',x.event,'event_type','`+testEvent+`','occurred_at',NOW(),'company_id',s.company_id,'schema_version','1.0','aggregate','{}'::jsonb),NOW()-INTERVAL '1 year' -- before all that waits
		FROM s CROSS JOIN (SELECT gen_random_uuid() AS event) x`, "test", "webhook"))
	r.Post("/deliveries/{id}/repeat", p.act("Dikirim lagi dalam semenit / It is sent again within a minute", `WITH s AS (UPDATE webhook_subscriptions w SET failures=0,quiet_until=NULL,failing_since=NULL FROM webhook_deliveries x WHERE x.id=$1 AND w.id=x.subscription_id AND w.company_id=$2 RETURNING w.id)
		UPDATE webhook_deliveries d SET next_attempt_at=NOW(),dead_lettered_at=NULL,attempt_count=0 FROM s WHERE d.id=$1 AND d.subscription_id=s.id AND d.delivered_at IS NULL`, "repeat", "webhook_delivery"))
}

func audit(ctx context.Context, tx pgx.Tx, companyID, userID int64, action, entity string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: userID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// revokeKeys revokes a key and those that it has made. It is repeated until it finds nothing: while it waits for a key that
// is making another one, it does not see the new one.
const revokeKeys = `WITH RECURSIVE family AS (SELECT id FROM api_keys WHERE id=$1 AND company_id=$2 UNION SELECT k.id FROM api_keys k JOIN family f ON k.parent_id=f.id)
	UPDATE api_keys SET revoked_at=NOW() WHERE id IN (SELECT id FROM family) AND company_id=$2 AND revoked_at IS NULL`

// act changes records of a company, which are named by an id, and notes who did it. The query takes that and the company.
func (h *Handler) act(ctx context.Context, companyID, userID int64, query, action, entity string, id int64, meta map[string]any) (changed int64, err error) {
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		result, err := tx.Exec(ctx, query, id, companyID)
		if err != nil {
			return err
		}
		if changed = result.RowsAffected(); changed == 0 {
			return pgx.ErrNoRows
		}
		for query == revokeKeys && result.RowsAffected() > 0 {
			if result, err = tx.Exec(ctx, query, id, companyID); err != nil {
				return err
			}
			changed += result.RowsAffected()
		}
		return audit(ctx, tx, companyID, userID, action, entity, id, meta)
	})
	return changed, err
}

// newKey makes a key. Its text is known to nobody afterwards. One that another key makes can do nothing that this one
// cannot, and ends with it at the latest: otherwise a key that was given away for a day would last for ever.
func (h *Handler) newKey(ctx context.Context, by apiKey, name string, scopes []string, expires *time.Time) (id int64, plain string, ends *time.Time, err error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "" || len(name) > 200:
		return 0, "", nil, shared.NewValidationError("", "Isi nama kunci / Enter a name for the key")
	case len(scopes) == 0 || !slices.ContainsFunc(scopes, knownScope) || slices.ContainsFunc(scopes, func(s string) bool { return !knownScope(s) }):
		return 0, "", nil, shared.NewValidationError("", "Pilih apa yang boleh dilakukan kunci ini / Choose what this key may do")
	case expires != nil && !expires.After(time.Now()):
		return 0, "", nil, shared.NewValidationError("", "Hari berakhirnya sudah lewat / The day on which it ends is over")
	}
	plain, hash, err := GenerateKey()
	if err != nil {
		return 0, "", nil, err
	}
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		if by.ID > 0 {
			var whole bool
			err := tx.QueryRow(ctx, `SELECT LEAST(k.expires_at,$2),$3::text[] <@ ARRAY(SELECT s.scope FROM api_key_scopes s WHERE s.api_key_id=k.id) FROM api_keys k
				WHERE k.id=$1 AND k.revoked_at IS NULL FOR SHARE OF k`, by.ID, expires, scopes).Scan(&expires, &whole)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUnauthorized
			}
			if err != nil {
				return err
			}
			if !whole {
				return shared.NewValidationError("", "Sebuah kunci tidak dapat memberi lebih dari yang ia miliki / A key cannot give more than it has")
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO api_keys(company_id,name,key_hash,expires_at,created_by,parent_id) VALUES($1,$2,$3,$4,$5,NULLIF($6,0)) RETURNING id`, by.CompanyID, name, hash, expires, by.CreatedBy, by.ID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO api_key_scopes(api_key_id,scope) SELECT $1,s FROM unnest($2::text[]) s ON CONFLICT DO NOTHING`, id, scopes); err != nil {
			return err
		}
		return audit(ctx, tx, by.CompanyID, by.CreatedBy, "create", "api_key", id, map[string]any{"name": name, "scopes": scopes, "expires_at": expires, "by_key": by.ID})
	})
	return id, plain, expires, err
}

type keyRow struct {
	ID                  int64
	Name                string
	Scopes              []string
	By                  string
	CreatedAt           time.Time
	Expires, Used, Gone *time.Time
	Over, Closed        bool // the account of who made it
}

// Labels are the scopes in words. One that no longer exists keeps its name.
func (k keyRow) Labels() []string {
	labels := slices.Clone(k.Scopes)
	for i, scope := range labels {
		if at := slices.IndexFunc(Scopes, func(s Scope) bool { return s.Name == scope }); at >= 0 {
			labels[i] = Scopes[at].Label
		}
	}
	return labels
}

type webhookRow struct {
	ID              int64
	Event, Endpoint string
	Active          bool
	FailingSince    *time.Time
	By              string
	CreatedAt       time.Time
	Waiting, Failed int64
	Closed          bool   // the account of who made it
	Label           string `db:"-"`
}

type deliveryRow struct {
	ID                 int64
	Event, Endpoint    string
	CreatedAt          time.Time
	Attempts           int
	Status             *int
	Problem            string
	Delivered, GivenUp *time.Time
}

// page shows everything. shown has what is shown once, and what somebody typed.
func (p *Pages) page(w http.ResponseWriter, r *http.Request, status int, shown map[string]any) {
	ctx, identity := r.Context(), identityOf(r)
	keys, err := collect[keyRow](ctx, p.api, `SELECT k.id,k.name,ARRAY(SELECT s.scope FROM api_key_scopes s WHERE s.api_key_id=k.id ORDER BY s.scope),COALESCE(NULLIF(u.name,''),u.email),k.created_at,k.expires_at,k.last_used_at,k.revoked_at,COALESCE(k.expires_at<=NOW(),FALSE),NOT u.is_active
		FROM api_keys k JOIN users u ON u.id=k.created_by WHERE k.company_id=$1 ORDER BY k.revoked_at IS NOT NULL,k.id DESC LIMIT 100`, identity.CompanyID)
	var webhooks []webhookRow
	if err == nil {
		webhooks, err = collect[webhookRow](ctx, p.api, `SELECT s.id,s.event_type,s.endpoint,s.active,s.failing_since,COALESCE(NULLIF(u.name,''),u.email),s.created_at,
			(SELECT COUNT(*) FROM webhook_deliveries d WHERE d.subscription_id=s.id AND d.delivered_at IS NULL AND d.dead_lettered_at IS NULL),(SELECT COUNT(*) FROM webhook_deliveries d WHERE d.subscription_id=s.id AND d.dead_lettered_at IS NOT NULL),NOT u.is_active
			FROM webhook_subscriptions s JOIN users u ON u.id=s.created_by WHERE s.company_id=$1 ORDER BY s.endpoint,s.event_type,s.id LIMIT 300`, identity.CompanyID)
	}
	var deliveries []deliveryRow
	if err == nil {
		deliveries, err = collect[deliveryRow](ctx, p.api, `SELECT d.id,d.payload->>'event_type',s.endpoint,d.created_at,d.attempt_count,d.response_status,COALESCE(d.last_error,''),d.delivered_at,d.dead_lettered_at
			FROM webhook_deliveries d JOIN webhook_subscriptions s ON s.id=d.subscription_id WHERE s.company_id=$1 ORDER BY d.id DESC LIMIT 50`, identity.CompanyID)
	}
	if err != nil {
		p.logger.ErrorContext(ctx, "keys and webhooks", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	for i := range webhooks {
		webhooks[i].Label = webhooks[i].Event
		if at := slices.IndexFunc(Events, func(e Event) bool { return e.Type == webhooks[i].Event }); at >= 0 {
			webhooks[i].Label = Events[at].Label
		}
	}
	rights, err := p.rbac.Granted(r)
	if err != nil {
		p.logger.WarnContext(ctx, "rights for webhooks", slog.Any("error", err))
	}
	chosen := map[string]bool{}
	for _, name := range slices.Concat(r.PostForm["scope"], r.PostForm["event"]) {
		chosen[name] = true
	}
	data := map[string]any{"Chosen": chosen, "Keys": keys, "Webhooks": webhooks, "Deliveries": deliveries, "Scopes": Scopes, "Kinds": kinds, "Events": EventsFor(rights), "Form": r.PostForm, "Sealed": p.api.vault != nil}
	for name, value := range shown {
		data[name] = value
	}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(ctx); sess != nil {
		flash = sess.PopFlash()
	}
	if status == http.StatusOK && shown != nil {
		w.Header().Set("Cache-Control", "no-store") // it has a secret
	}
	if err := p.templates.RenderStatus(w, "pages/api_access.html", view.TemplateData{Title: "API dan webhook / API and webhooks", CSRFToken: shared.CSRFTokenFromContext(ctx), Flash: flash, CurrentPath: PagePath, Data: data}, status); err != nil {
		p.logger.ErrorContext(ctx, "render keys and webhooks", slog.Any("error", err))
	}
}

func collect[T any](ctx context.Context, h *Handler, query string, args ...any) ([]T, error) {
	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

func identityOf(r *http.Request) shared.RequestIdentity {
	identity, _ := shared.IdentityFromContext(r.Context())
	return identity
}

func (p *Pages) refused(w http.ResponseWriter, r *http.Request, err error) {
	p.logger.WarnContext(r.Context(), "keys and webhooks", slog.String("path", r.URL.Path), slog.Any("error", err))
	message := shared.UserMessage(err)
	if errors.Is(err, shared.ErrSentTwice) {
		message = "Halaman ini dikirim dua kali. Yang pertama sudah dicatat, dan rahasianya hanya tampil saat itu. Bila belum disalin, hapus dan buat yang baru. / This page was sent twice. The first time was recorded, and its secret was shown only then. If nobody has copied it, remove it and make another."
	}
	p.page(w, r, http.StatusUnprocessableEntity, map[string]any{"Problem": message})
}

func (p *Pages) createKey(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	who := identityOf(r)
	var expires *time.Time
	if text := r.PostFormValue("expires"); text != "" {
		day, err := time.ParseInLocation(time.DateOnly, text, shared.BusinessLocation)
		if err != nil {
			p.refused(w, r, shared.NewValidationError("", "Isi harinya, atau kosongkan / Enter the day, or leave it empty"))
			return
		}
		end := day.AddDate(0, 0, 1) // the day itself still counts
		expires = &end
	}
	_, plain, _, err := p.api.newKey(shared.OnceOnly(r, "api key"), apiKey{CompanyID: who.CompanyID, CreatedBy: who.UserID}, r.PostFormValue("name"), r.PostForm["scope"], expires)
	if err != nil {
		p.refused(w, r, err)
		return
	}
	r.PostForm = nil
	p.page(w, r, http.StatusOK, map[string]any{"NewKey": plain})
}

func (p *Pages) createWebhooks(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		p.refused(w, r, err)
		return
	}
	secret, who := "whsec_"+hex.EncodeToString(raw), identityOf(r)
	rights, err := p.rbac.Granted(r)
	if err != nil {
		p.refused(w, r, err)
		return
	}
	if _, err := p.api.subscribe(shared.OnceOnly(r, "webhooks"), who.CompanyID, who.UserID, rights, r.PostForm["event"], r.PostFormValue("endpoint"), secret); err != nil {
		p.refused(w, r, err)
		return
	}
	r.PostForm = nil
	p.page(w, r, http.StatusOK, map[string]any{"NewSecret": secret})
}

// act changes one record of the company. The query takes its number and the company.
func (p *Pages) act(done, query, action, entity string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who := identityOf(r)
		id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		message := shared.FlashMessage{Kind: "success", Message: done}
		_, err := p.api.act(r.Context(), who.CompanyID, who.UserID, query, action, entity, id, nil)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			message = shared.FlashMessage{Kind: "danger", Message: "Sudah berubah; tidak ada yang dilakukan / It has changed already; nothing was done"}
		case err != nil:
			p.logger.ErrorContext(r.Context(), "keys and webhooks", slog.String("path", r.URL.Path), slog.Any("error", err))
			message = shared.FlashMessage{Kind: "danger", Message: shared.UserSafeMessage(err)}
		}
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			sess.AddFlash(message)
		}
		http.Redirect(w, r, PagePath, http.StatusSeeOther)
	}
}
