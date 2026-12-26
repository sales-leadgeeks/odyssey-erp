package bankfeeds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
)

type Handler struct {
	service *Service
	logger  *slog.Logger
	enqueue func(ctx context.Context, companyID, eventID int64) error
	pages   *Pages
}

// SetPages adds the pages on which people connect their bank accounts.
func (h *Handler) SetPages(pages *Pages) { h.pages = pages }

func NewHandler(service *Service, logger *slog.Logger) *Handler {
	return &Handler{
		service: service,
		logger:  logger,
	}
}

// SetEventEnqueuer connects the HTTP inbox to the worker queue after both
// application dependencies have been initialized.
func (h *Handler) SetEventEnqueuer(enqueue func(ctx context.Context, companyID, eventID int64) error) {
	h.enqueue = enqueue
}

// MountRoutes adds the inbox for notices of providers.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Post("/webhooks/{provider}", h.handleWebhook)
}

// MountPages adds what people use.
func (h *Handler) MountPages(r chi.Router) {
	if h != nil && h.pages != nil {
		h.pages.mount(r)
	}
}

func (h *Handler) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if h == nil || h.service == nil {
		http.Error(w, "bank-feed webhook service is not configured", http.StatusServiceUnavailable)
		return
	}
	provider := chi.URLParam(r, "provider")
	if provider == "" {
		http.Error(w, "missing provider", http.StatusBadRequest)
		return
	}

	connectionID, err := webhookConnectionID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	payloadBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}
	var payload struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}
	eventType := payload.Type
	if eventType == "" {
		eventType = "unknown"
	}

	headers := make(map[string]string, len(r.Header))
	for key, values := range r.Header {
		if len(values) > 0 {
			headers[key] = values[0]
		}
	}
	// A verified event without a worker task is a durable inbox entry that can
	// never converge. Refuse the request before persistence so providers retry
	// while the application wiring is repaired.
	if h.enqueue == nil {
		http.Error(w, "bank-feed webhook queue is not configured", http.StatusServiceUnavailable)
		return
	}
	event, err := h.service.SaveWebhookEvent(r.Context(), connectionID, provider, eventType, headers, payloadBytes)
	if err != nil {
		if h.logger != nil {
			h.logger.Error("failed to save webhook event", "error", err)
		}
		switch { // also of a connection that does not exist: who asks is not known yet
		case errors.Is(err, ErrProviderUnavailable), errors.Is(err, errNoNotices), errors.Is(err, pgx.ErrNoRows):
			http.Error(w, "not found", http.StatusNotFound)
		case errors.Is(err, errSignature):
			http.Error(w, "invalid signature", http.StatusUnauthorized)
		default:
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}
	if err := h.enqueue(r.Context(), event.CompanyID, event.ID); err != nil {
		if h.logger != nil {
			h.logger.Error("failed to enqueue webhook event", "event_id", event.ID, "error", err)
		}
		// The inbox row remains pending and a provider retry can enqueue the
		// same idempotent event again. Signal temporary unavailability rather
		// than acknowledging a callback that has not reached a worker.
		http.Error(w, "bank-feed webhook queue unavailable", http.StatusServiceUnavailable)
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

func webhookConnectionID(r *http.Request) (int64, error) {
	value := r.Header.Get("X-Bank-Connection-ID")
	if value == "" {
		value = r.URL.Query().Get("connection_id")
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("valid connection_id is required")
	}
	return id, nil
}
