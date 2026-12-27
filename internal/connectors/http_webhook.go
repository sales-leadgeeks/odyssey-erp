package connectors

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

// maxWebhookBody bounds what an unauthenticated caller can make us read.
const maxWebhookBody = 2 << 20

// WebhookHandler exposes the HTTP endpoint for incoming webhooks.
type WebhookHandler struct {
	processor *InboxProcessor
}

// NewWebhookHandler creates a new handler.
func NewWebhookHandler(processor *InboxProcessor) *WebhookHandler {
	return &WebhookHandler{
		processor: processor,
	}
}

// MountRoutes attaches the webhook receiving routes.
func (h *WebhookHandler) MountRoutes(r chi.Router) {
	// The route includes the companyID and connectionID to map the request directly to a tenant connection.
	r.Post("/{companyID}/{connectionID}", h.handleWebhook)
	r.Get("/{companyID}/{connectionID}", h.checkAddress)
}

// checkAddress answers a provider that asks whether an address is ours, as WhatsApp does before it sends anything there.
func (h *WebhookHandler) checkAddress(w http.ResponseWriter, r *http.Request) {
	company, connection := number(r, "companyID"), number(r, "connectionID")
	answer, err := h.processor.CheckAddress(r.Context(), connection, company, r.URL.Query())
	switch {
	case errors.Is(err, ErrConnectionNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, ErrInvalidSignature):
		http.Error(w, "not verified", http.StatusForbidden)
	case err != nil:
		h.processor.logger.Error("check of a webhook address failed", slog.Int64("connection_id", connection), slog.Any("error", err))
		http.Error(w, "not verified", http.StatusInternalServerError)
	default:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = io.WriteString(w, answer)
	}
}

func (h *WebhookHandler) handleWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	companyIDStr := chi.URLParam(r, "companyID")
	connectionIDStr := chi.URLParam(r, "connectionID")

	companyID, err := strconv.ParseInt(companyIDStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid company ID", http.StatusBadRequest)
		return
	}

	connectionID, err := strconv.ParseInt(connectionIDStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid connection ID", http.StatusBadRequest)
		return
	}

	// Read the raw payload for signature verification
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() { _ = r.Body.Close() }()

	headers := make(map[string]string)
	for k, v := range r.Header {
		if len(v) > 0 {
			headers[k] = v[0]
		}
	}

	// Process the webhook
	err = h.processor.ProcessWebhook(ctx, connectionID, companyID, headers, payload)
	if err != nil {
		h.processor.logger.Error("webhook processing failed", slog.Int64("connection_id", connectionID), slog.Any("error", err))
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrConnectionNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ErrInvalidSignature):
			status = http.StatusUnauthorized
		case errors.Is(err, ErrUnreadableWebhook):
			status = http.StatusBadRequest
		case errors.Is(err, ErrConnectionDisabled), errors.Is(err, ErrRefundBeforePayment), errors.Is(err, ErrProviderFailed):
			// The provider sends it again later.
			w.Header().Set("Retry-After", "600")
			status = http.StatusServiceUnavailable
		}
		http.Error(w, "webhook processing failed", status)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"status":"accepted"}`))
}
