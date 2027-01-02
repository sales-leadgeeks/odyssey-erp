package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrUnauthorized = errors.New("api: unauthorized")
	ErrForbidden    = errors.New("api: forbidden")
)

type Handler struct {
	pool      *pgxpool.Pool
	vault     *shared.Vault
	before    []byte // the key of secrets of an earlier release
	rights    RightsReader
	sensors   *cmms.Service
	equipment *qms.Service
	devices   *rateLimiter
}
type apiKey struct {
	ID, CompanyID, CreatedBy int64
	Hash                     string
	ExpiresAt                *time.Time
}

// RightsReader says what somebody may do in a company.
type RightsReader interface {
	EffectivePermissionsInScope(ctx context.Context, userID int64, scope rbac.AccessScope, at time.Time) ([]string, error)
}

// SetRights is needed for subscriptions: a key may send elsewhere what the person who made it may see here.
func (h *Handler) SetRights(rights RightsReader) { h.rights = rights }

// NewHandler returns the API. Secrets are sealed with the vault; before is what an earlier release sealed them with, the
// secret of sessions.
func NewHandler(pool *pgxpool.Pool, vault *shared.Vault, before []byte) *Handler {
	return &Handler{pool: pool, vault: vault, before: before, devices: newRateLimiter(deviceCallsPerSec, deviceCallsBurst)}
}

func HashKey(key string) string { sum := sha256.Sum256([]byte(key)); return hex.EncodeToString(sum[:]) }

func GenerateKey() (plain, hash string, err error) {
	buf := make([]byte, 32)
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	plain = "odk_" + hex.EncodeToString(buf)
	return plain, HashKey(plain), nil
}

func SignWebhook(secret string, payload []byte, timestamp string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + "."))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func VerifyWebhookSignature(secret string, payload []byte, timestamp, signature string) bool {
	want := SignWebhook(secret, payload, timestamp)
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(want)), []byte(strings.ToLower(signature))) == 1
}

func (h *Handler) MountRoutes(r chi.Router) {
	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/openapi.json", h.openapiV1)
		r.Post("/cmms/readings", h.takeReadings)
		r.Post("/qms/results", h.takeResults)
		r.Get("/me", h.me)
		r.Get("/projects", h.listProjects)
		r.Post("/projects", h.createProject)
		r.Post("/keys", h.createKey)
		r.Post("/keys/bootstrap", h.bootstrapKey)
		r.Post("/keys/{id}/revoke", h.revokeKey)
		r.Post("/webhooks", h.createWebhook)
		r.Get("/webhooks", h.listWebhooks)
		r.Post("/webhooks/{id}/replay", h.replayWebhook)
	})

	// Public API v2 with robust rate limiting (60 requests/sec, burst 100)
	r.Route("/api/v2", func(r chi.Router) {
		r.Use(RateLimitMiddleware(60, 100))

		r.Get("/openapi.json", h.openapiV2)

		r.Get("/me", h.me)
		r.Get("/projects", h.listProjects)
		r.Post("/projects", h.createProject)
		r.Post("/keys", h.createKey)
		r.Post("/keys/bootstrap", h.bootstrapKey)
		r.Post("/keys/{id}/revoke", h.revokeKey)
		r.Post("/webhooks", h.createWebhook)
		r.Get("/webhooks", h.listWebhooks)
		r.Post("/webhooks/{id}/replay", h.replayWebhook)
		for _, k := range kinds {
			if k.list != "" {
				r.Get(k.Path, h.readList(k))
			}
			r.Get(k.Path+"/{id}", h.readOne(k))
		}
	})
}

func (h *Handler) openapiV1(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"openapi": "3.0.3", "info": map[string]string{"title": "Odyssey Public API", "version": "1.0.0"},
		"security":   []map[string][]string{{"apiKey": {}}},
		"components": map[string]any{"securitySchemes": map[string]any{"apiKey": map[string]string{"type": "apiKey", "in": "header", "name": "X-API-Key"}}},
		"paths": map[string]any{
			"/api/v1/me":       map[string]any{"get": map[string]any{"responses": map[string]any{"200": map[string]string{"description": "Authenticated integration"}}}},
			"/api/v1/projects": map[string]any{"get": map[string]any{"responses": map[string]any{"200": map[string]string{"description": "Company projects"}}}, "post": map[string]any{"parameters": []map[string]any{{"name": "Idempotency-Key", "in": "header", "required": true}}, "responses": map[string]any{"201": map[string]string{"description": "Created project"}}}},
			"/api/v1/keys":     map[string]any{"post": map[string]any{"responses": map[string]any{"201": map[string]string{"description": "Created API key; plaintext returned once"}}}},
			"/api/v1/webhooks": map[string]any{"post": map[string]any{"description": webhookHelp(), "responses": map[string]any{"201": map[string]string{"description": "Created webhook subscription"}}}},
			"/api/v1/cmms/readings": deviceOperation(ScopeReadings, "readings", "Readings of sensors", []string{"sensor", "key", "at", "value"}, map[string]any{
				"sensor": map[string]any{"type": "string", "description": "Code of the sensor"},
				"value":  map[string]any{"type": "number", "description": "Finite, with four decimals"},
			}),
			"/api/v1/qms/results": deviceOperation(ScopeResults, "results", "Results of test equipment", []string{"equipment", "key", "at", "serial", "test", "pass"}, map[string]any{
				"equipment": map[string]any{"type": "integer", "description": "Number of the equipment"},
				"serial":    map[string]any{"type": "string", "maxLength": 255, "description": "Serial number of the piece"},
				"test":      map[string]any{"type": "string", "maxLength": 255},
				"pass":      map[string]any{"type": "boolean"},
				"data":      map[string]any{"description": "Anything else, kept as it is"},
			}),
		},
	})
}

func (h *Handler) openapiV2(w http.ResponseWriter, r *http.Request) {
	paths, schemas := described()
	maps.Copy(paths, map[string]any{
		"/api/v2/me":       map[string]any{"get": map[string]any{"responses": map[string]any{"200": map[string]string{"description": "Authenticated integration"}}}},
		"/api/v2/projects": map[string]any{"get": map[string]any{"responses": map[string]any{"200": map[string]string{"description": "Company projects"}}}, "post": map[string]any{"parameters": []map[string]any{{"name": "Idempotency-Key", "in": "header", "required": true}}, "responses": map[string]any{"201": map[string]string{"description": "Created project"}}}},
		"/api/v2/keys":     map[string]any{"post": map[string]any{"description": "A name, scopes that this key has itself, and expires_at, at the latest when this key ends. Revoking a key revokes those that it has made.", "responses": map[string]any{"201": map[string]string{"description": "Created API key; plaintext returned once"}}}},
		"/api/v2/webhooks": map[string]any{"post": map[string]any{"description": webhookHelp(), "responses": map[string]any{"201": map[string]string{"description": "Created webhook subscription"}}}},
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"openapi": "3.1.0",
		"info": map[string]string{
			"title":       "Odyssey Public API v2",
			"version":     "2.0.0",
			"description": "Rate-limited Odyssey ERP API. Money and quantities are text, because JSON has no exact numbers.",
		},
		"security":   []map[string][]string{{"apiKey": {}}},
		"components": map[string]any{"schemas": schemas, "securitySchemes": map[string]any{"apiKey": map[string]string{"type": "apiKey", "in": "header", "name": "X-API-Key"}}},
		"paths":      paths,
	})
}

func (h *Handler) authenticate(r *http.Request, scope string) (apiKey, error) {
	if h == nil || h.pool == nil {
		return apiKey{}, ErrUnauthorized
	}
	plain := strings.TrimSpace(r.Header.Get("X-API-Key"))
	if plain == "" {
		return apiKey{}, ErrUnauthorized
	}
	var key apiKey
	err := h.pool.QueryRow(r.Context(), `SELECT id, company_id, created_by, key_hash, expires_at FROM api_keys WHERE key_hash=$1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > NOW())`, HashKey(plain)).Scan(&key.ID, &key.CompanyID, &key.CreatedBy, &key.Hash, &key.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return apiKey{}, ErrUnauthorized
	}
	if err != nil {
		return apiKey{}, err
	}
	var allowed bool
	err = h.pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM api_key_scopes WHERE api_key_id=$1 AND scope=$2)`, key.ID, scope).Scan(&allowed)
	if err != nil {
		return apiKey{}, err
	}
	if !allowed {
		return apiKey{}, ErrForbidden
	}
	_, err = h.pool.Exec(r.Context(), `UPDATE api_keys SET last_used_at=NOW() WHERE id=$1 AND company_id=$2 AND (last_used_at IS NULL OR last_used_at<NOW()-INTERVAL '1 hour')`, key.ID, key.CompanyID)
	return key, err
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func apiError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var invalid *shared.ValidationError
	if errors.As(err, &invalid) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": http.StatusText(http.StatusBadRequest), "message": invalid.Error()}})
		return
	}
	switch {
	case errors.Is(err, shared.ErrNotFound), errors.Is(err, errNoProjects):
		status = http.StatusNotFound
	case errors.Is(err, errNotNow):
		w.Header().Set("Retry-After", "10")
		status = http.StatusServiceUnavailable
	case errors.Is(err, ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, ErrForbidden):
		status = http.StatusForbidden
	case strings.HasPrefix(err.Error(), "api: ") || errors.Is(err, pgx.ErrNoRows):
		status = http.StatusBadRequest
	}
	publicErr := err
	switch {
	case errors.Is(err, ErrUnauthorized):
		publicErr = shared.ErrUnauthorized
	case errors.Is(err, ErrForbidden):
		publicErr = shared.ErrForbidden
	case status == http.StatusBadRequest:
		publicErr = shared.ErrInvalidInput
	}
	if status == http.StatusInternalServerError {
		slog.Error("public API", slog.Any("error", err))
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": http.StatusText(status), "message": shared.UserSafeMessage(publicErr)}})
}

func (h *Handler) createKey(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "api.manage")
	if err != nil {
		apiError(w, err)
		return
	}
	h.provisionKey(w, r, key)
}

func (h *Handler) bootstrapKey(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		apiError(w, ErrUnauthorized)
		return
	}
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		apiError(w, ErrUnauthorized)
		return
	}
	userID, err := strconv.ParseInt(sess.User(), 10, 64)
	if err != nil || userID <= 0 {
		apiError(w, ErrUnauthorized)
		return
	}
	companyID, err := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	if err != nil || companyID <= 0 {
		apiError(w, ErrUnauthorized)
		return
	}
	var allowed bool
	err = h.pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id=a.role_id JOIN permissions p ON p.id=rp.permission_id
		WHERE a.user_id=$1 AND a.company_id=$2 AND a.branch_id IS NULL AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()) AND p.name='api.manage')`, userID, companyID).Scan(&allowed)
	if err != nil || !allowed {
		apiError(w, ErrForbidden)
		return
	}
	h.provisionKey(w, r, apiKey{CompanyID: companyID, CreatedBy: userID})
}

// provisionKey makes a key, for somebody who is signed in or for another key.
func (h *Handler) provisionKey(w http.ResponseWriter, r *http.Request, by apiKey) {
	var in struct {
		Name      string     `json:"name"`
		Scopes    []string   `json:"scopes"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		apiError(w, errors.New("api: name is required"))
		return
	}
	id, plain, expires, err := h.newKey(r.Context(), by, in.Name, in.Scopes, in.ExpiresAt)
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": in.Name, "key": plain, "scopes": in.Scopes, "expires_at": expires, "warning": "The plaintext key is shown only once."})
}

func (h *Handler) revokeKey(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "api.manage")
	if err != nil {
		apiError(w, err)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		apiError(w, errors.New("api: invalid key id"))
		return
	}
	if _, err := h.act(r.Context(), key.CompanyID, key.CreatedBy, revokeKeys, "revoke", "api_key", id, map[string]any{"by_key": key.ID}); err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "revoked": true})
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "api.read")
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"company_id": key.CompanyID, "key_id": key.ID})
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "projects.read")
	if err == nil {
		err = h.usesProjects(r.Context(), key.CompanyID)
	}
	if err != nil {
		apiError(w, err)
		return
	}
	limit, offset := 100, 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, e := strconv.Atoi(raw); e == nil && n > 0 && n <= 100 {
			limit = n
		}
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if n, e := strconv.Atoi(raw); e == nil && n >= 0 {
			offset = n
		}
	}
	rows, err := h.pool.Query(r.Context(), `SELECT id, code, name, currency, status FROM projects WHERE company_id=$1 ORDER BY id DESC LIMIT $2 OFFSET $3`, key.CompanyID, limit, offset)
	if err != nil {
		apiError(w, err)
		return
	}
	defer rows.Close()
	type item struct {
		ID                           int64 `json:"id"`
		Code, Name, Currency, Status string
	}
	items := []item{}
	for rows.Next() {
		var x item
		if err := rows.Scan(&x.ID, &x.Code, &x.Name, &x.Currency, &x.Status); err != nil {
			apiError(w, err)
			return
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items, "pagination": map[string]int{"limit": limit, "offset": offset, "count": len(items)}})
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "projects.write")
	if err == nil {
		err = h.usesProjects(r.Context(), key.CompanyID)
	}
	if err != nil {
		apiError(w, err)
		return
	}
	idempotency := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotency == "" {
		apiError(w, errors.New("api: Idempotency-Key is required"))
		return
	}
	var input struct{ Code, Name, Currency string }
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		apiError(w, err)
		return
	}
	if input.Code == "" || input.Name == "" {
		apiError(w, errors.New("api: code and name are required"))
		return
	}
	if input.Currency == "" {
		input.Currency = "IDR"
	}
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		apiError(w, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var claimed bool
	err = tx.QueryRow(r.Context(), `INSERT INTO horizon_idempotency_keys(company_id,actor_id,idempotency_key,operation,response) VALUES($1,$2,$3,'api.projects.create','{}'::jsonb) ON CONFLICT DO NOTHING RETURNING TRUE`, key.CompanyID, key.CreatedBy, idempotency).Scan(&claimed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		apiError(w, err)
		return
	}
	if !claimed {
		var cached []byte
		if err = tx.QueryRow(r.Context(), `SELECT response FROM horizon_idempotency_keys WHERE company_id=$1 AND operation='api.projects.create' AND idempotency_key=$2`, key.CompanyID, idempotency).Scan(&cached); err != nil {
			apiError(w, err)
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			apiError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		return
	}
	var project struct {
		ID                           int64 `json:"id"`
		Code, Name, Currency, Status string
	}
	err = tx.QueryRow(r.Context(), `INSERT INTO projects(company_id,code,name,currency,status,created_by) VALUES($1,$2,$3,$4,'OPEN',$5) RETURNING id,code,name,currency,status`, key.CompanyID, input.Code, input.Name, input.Currency, key.CreatedBy).Scan(&project.ID, &project.Code, &project.Name, &project.Currency, &project.Status)
	if err != nil {
		apiError(w, err)
		return
	}
	body, _ := json.Marshal(map[string]any{"data": project})
	_, err = tx.Exec(r.Context(), `UPDATE horizon_idempotency_keys SET response=$1 WHERE company_id=$2 AND operation='api.projects.create' AND idempotency_key=$3`, body, key.CompanyID, idempotency)
	if err != nil {
		apiError(w, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		apiError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(body)
}

func (h *Handler) createWebhook(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "webhooks.write")
	if err != nil {
		apiError(w, err)
		return
	}
	var input struct {
		EventType string `json:"event_type"`
		Endpoint  string `json:"endpoint"`
		Secret    string `json:"secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		apiError(w, err)
		return
	}
	var rights []string
	if h.rights != nil {
		if rights, err = h.rights.EffectivePermissionsInScope(r.Context(), key.CreatedBy, rbac.AccessScope{CompanyID: key.CompanyID}, time.Now().UTC()); err != nil {
			apiError(w, err)
			return
		}
	}
	id, err := h.subscribe(r.Context(), key.CompanyID, key.CreatedBy, rights, []string{input.EventType}, input.Endpoint, input.Secret)
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "event_type": input.EventType, "endpoint": input.Endpoint, "created_at": time.Now().UTC().Format(time.RFC3339)})
}

func (h *Handler) listWebhooks(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "webhooks.manage")
	if err != nil {
		apiError(w, err)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT id,event_type,endpoint,active,created_at FROM webhook_subscriptions WHERE company_id=$1 ORDER BY id DESC LIMIT 100`, key.CompanyID)
	if err != nil {
		apiError(w, err)
		return
	}
	defer rows.Close()
	type item struct {
		ID                  int64 `json:"id"`
		EventType, Endpoint string
		Active              bool
		CreatedAt           time.Time `json:"created_at"`
	}
	items := []item{}
	for rows.Next() {
		var x item
		if err := rows.Scan(&x.ID, &x.EventType, &x.Endpoint, &x.Active, &x.CreatedAt); err != nil {
			apiError(w, err)
			return
		}
		items = append(items, x)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) replayWebhook(w http.ResponseWriter, r *http.Request) {
	key, err := h.authenticate(r, "webhooks.manage")
	if err != nil {
		apiError(w, err)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		apiError(w, errors.New("api: invalid webhook id"))
		return
	}
	replayed, err := h.act(r.Context(), key.CompanyID, key.CreatedBy, `WITH s AS (UPDATE webhook_subscriptions SET failures=0,quiet_until=NULL,failing_since=NULL WHERE id=$1 AND company_id=$2 RETURNING id)
		UPDATE webhook_deliveries d SET next_attempt_at=NOW(),dead_lettered_at=NULL,attempt_count=0 FROM s WHERE d.subscription_id=s.id AND d.delivered_at IS NULL`, "repeat", "webhook", id, map[string]any{"by_key": key.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscription_id": id, "replayed": replayed})
}

func (h *Handler) String() string { return fmt.Sprintf("api handler %p", h) }
