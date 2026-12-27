package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/httprate"
	"github.com/unrolled/secure"

	"github.com/odyssey-erp/odyssey-erp/internal/observability"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// MiddlewareConfig aggregates dependencies shared by the middleware stack.
type MiddlewareConfig struct {
	Logger         *slog.Logger
	Config         *Config
	SessionManager *shared.SessionManager
	CSRFManager    *shared.CSRFManager
	Metrics        *observability.Metrics
}

type responseWriterWithCommit struct {
	http.ResponseWriter
	sess          *shared.Session
	manager       *shared.SessionManager
	ctx           context.Context
	req           *http.Request
	headerWritten bool
}

func (w *responseWriterWithCommit) WriteHeader(statusCode int) {
	if !w.headerWritten {
		w.headerWritten = true
		_ = w.manager.Commit(w.ctx, w.ResponseWriter, w.req, w.sess)
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *responseWriterWithCommit) Write(data []byte) (int, error) {
	if !w.headerWritten {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

// SetWriteDeadline is for http.ResponseController: an answer that takes long, such as a large file, can have more time than
// a page. There is no Unwrap, with which others could write past the session.
func (w *responseWriterWithCommit) SetWriteDeadline(deadline time.Time) error {
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline)
}

// MiddlewareStack installs the Odyssey middleware chain.
func MiddlewareStack(cfg MiddlewareConfig) []func(http.Handler) http.Handler {
	// CSP allows:
	// - 'self' for scripts, styles, images, etc.
	// - fonts.googleapis.com and fonts.gstatic.com for Google Fonts
	// - 'unsafe-inline' for styles (needed for inline style attributes in templates)
	csp := "default-src 'self'; " +
		"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
		"font-src 'self' https://fonts.gstatic.com; " +
		"img-src 'self' data:; " +
		"script-src 'self'"

	secureMiddleware := secure.New(secure.Options{
		FrameDeny:             true,
		ContentTypeNosniff:    true,
		BrowserXssFilter:      true,
		ReferrerPolicy:        "strict-origin-when-cross-origin",
		FeaturePolicy:         "none",
		ContentSecurityPolicy: csp,
		SSLRedirect:           cfg.Config != nil && cfg.Config.IsProduction(),
		SSLProxyHeaders:       map[string]string{"X-Forwarded-Proto": "https"},
	})

	sessionMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Provider callbacks are authenticated by the bank-feed adapter's
			// signature verifier, not by a browser session. Keep them outside the
			// session lifecycle so an external provider does not need Redis or a
			// session cookie just to deliver an event.
			if isBankFeedWebhookPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			ctx := r.Context()
			sess, err := cfg.SessionManager.Load(ctx, r)
			if err != nil {
				cfg.Logger.Error("failed to load session", slog.Any("error", err))
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
			ctx = shared.ContextWithSession(ctx, sess)

			// Wrap to intercept WriteHeader
			wrapped := &responseWriterWithCommit{
				ResponseWriter: w,
				sess:           sess,
				manager:        cfg.SessionManager,
				ctx:            ctx,
				req:            r.WithContext(ctx),
			}

			next.ServeHTTP(wrapped, r.WithContext(ctx))
		})
	}

	csrfMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Machine callers prove who they are with a signature or a key, which
			// their handlers verify.
			if isMachineRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
				next.ServeHTTP(w, r)
				return
			}
			sess := shared.SessionFromContext(r.Context())
			if sess == nil {
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			defer shared.RemoveUploads(r)
			// Parsed here for the token, before which nobody else could tell that a
			// body of unannounced size was cut off.
			var tooLarge *http.MaxBytesError
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") && errors.As(r.ParseMultipartForm(32<<20), &tooLarge) {
				shared.RefuseUpload(w)
				return
			}
			token := r.PostFormValue(shared.CSRFFormField)
			if token == "" {
				token = r.Header.Get("X-CSRF-Token")
			}
			if err := cfg.CSRFManager.VerifyToken(r.Context(), sess, token); err != nil {
				cfg.Logger.Warn("csrf validation failed", slog.String("path", r.URL.Path))
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}

	timeout := 30 * time.Second
	if cfg.Config != nil && cfg.Config.AppRequestTimeout > 0 {
		timeout = cfg.Config.AppRequestTimeout
	}

	var trusted []netip.Prefix
	if cfg.Config != nil {
		var err error
		if trusted, err = parseTrustedProxies(cfg.Config.TrustedProxies); err != nil {
			// LoadConfig refuses such a list. Here nobody is trusted: this is the
			// address of no peer, and an empty list would be the built-in one.
			cfg.Logger.Error("read trusted proxies; none is trusted", slog.Any("error", err))
			trusted = []netip.Prefix{netip.MustParsePrefix("0.0.0.0/32")}
		}
	}
	signedInRequests := 300
	if cfg.Config != nil && cfg.Config.SignedInRequests > 0 {
		signedInRequests = cfg.Config.SignedInRequests
	}
	uploads := int64(50)
	if cfg.Config != nil && cfg.Config.MaxUploadMB > 0 {
		uploads = cfg.Config.MaxUploadMB
	}
	middlewares := []func(http.Handler) http.Handler{
		clientAddress(trusted, cfg.Logger),
		middleware.RequestID,
		sessionMiddleware,
		middleware.Recoverer,
		middleware.Timeout(timeout),
		func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := secureMiddleware.Process(w, r); err != nil {
					cfg.Logger.Warn("secure headers blocked request", slog.Any("error", err))
					http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
					return
				}
				next.ServeHTTP(w, r)
			})
		},
		middleware.Compress(5),
		conditionalRateLimiter(anonymousRequests, signedInRequests, time.Minute),
		shared.LimitUploads(uploads << 20),
		csrfMiddleware,
	}
	if cfg.Metrics != nil {
		middlewares = append(middlewares, func(next http.Handler) http.Handler {
			return cfg.Metrics.Middleware(next)
		})
	}
	return middlewares
}

// accessLog writes a line for each request. That with which a provider checks an address of ours has a secret word in it.
func accessLog(next http.Handler) http.Handler {
	logged := middleware.Logger(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" && strings.HasPrefix(r.URL.Path, "/webhooks/") {
			r = r.WithContext(r.Context()) // a copy
			r.RequestURI = r.URL.EscapedPath() + "?…"
		}
		logged.ServeHTTP(w, r)
	})
}

func isBankFeedWebhookPath(path string) bool {
	const prefix = "/finance/bankfeeds/webhooks/"
	return strings.HasPrefix(path, prefix) && strings.TrimPrefix(path, prefix) != ""
}

// anonymousRequests is how many requests a minute one address may make without
// signing in.
const anonymousRequests = 60

// providerNotices is how many a minute one address may send. A payment provider sends those of
// all customers from a few addresses, and each may be about money.
const providerNotices = 600

func isProviderNotice(path string) bool {
	return isBankFeedWebhookPath(path) || strings.HasPrefix(path, "/webhooks/connectors/")
}

// conditionalRateLimiter limits all requests but those for static files. Visitors
// are counted by address. Users who have signed in are counted by account, so that
// an office or a row of tills behind one address does not share one allowance.
func conditionalRateLimiter(anonymous, signedIn int, window time.Duration) func(http.Handler) http.Handler {
	byAddress := httprate.Limit(anonymous, window, httprate.WithKeyFuncs(httprate.KeyByIP))
	byUser := httprate.Limit(signedIn, window, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
		return shared.SessionFromContext(r.Context()).User(), nil
	}))
	byProvider := httprate.Limit(providerNotices, window, httprate.WithKeyFuncs(httprate.KeyByIP))
	return func(next http.Handler) http.Handler {
		visitors, users, providers := byAddress(next), byUser(next), byProvider(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch sess := shared.SessionFromContext(r.Context()); {
			case strings.HasPrefix(r.URL.Path, "/static"):
				next.ServeHTTP(w, r)
			case isProviderNotice(r.URL.Path):
				providers.ServeHTTP(w, r)
			case sess != nil && sess.User() != "":
				users.ServeHTTP(w, r)
			default:
				visitors.ServeHTTP(w, r)
			}
		})
	}
}
