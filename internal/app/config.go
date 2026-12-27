package app

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/kelseyhightower/envconfig"
)

// Config holds runtime configuration for the application.
type Config struct {
	AppEnv            string        `envconfig:"APP_ENV" default:"development"`
	AppAddr           string        `envconfig:"APP_ADDR" default:":8080"`
	AppReadTimeout    time.Duration `envconfig:"APP_READ_TIMEOUT" default:"15s"`
	AppWriteTimeout   time.Duration `envconfig:"APP_WRITE_TIMEOUT" default:"15s"`
	AppRequestTimeout time.Duration `envconfig:"APP_REQUEST_TIMEOUT" default:"30s"`
	WorkerMetricsAddr string        `envconfig:"WORKER_METRICS_ADDR" default:":9091"`
	// AppBaseURL is the public address of the application, for links in emails.
	AppBaseURL string `envconfig:"APP_BASE_URL" default:""`
	// MetricsToken is the bearer token a scraper sends to /metrics/prometheus.
	// Empty means only signed-in operators can read it.
	MetricsToken string `envconfig:"METRICS_TOKEN" default:""`

	LogFormat string `envconfig:"LOG_FORMAT" default:"pretty"`

	// ReleaseProfile controls which capability set is exposed by the HTTP
	// application. Development defaults to the complete local surface;
	// staging, finance-sandbox, and production must set the profile explicitly
	// so certification cannot silently run against a different route set.
	ReleaseProfile string `envconfig:"RELEASE_PROFILE" default:"full"`

	// RBACGlobalRoles lists role names (comma separated, case-insensitive)
	// whose holders see every company in the workspace. Everyone else sees
	// only the companies of their active rbac_user_role_assignments rows.
	// Empty by default: no role is cross-company unless configured.
	RBACGlobalRoles []string `envconfig:"RBAC_GLOBAL_ROLES" default:""`

	PGDSN string `envconfig:"PG_DSN" default:"postgres://odyssey:odyssey@localhost:5432/odyssey?sslmode=disable"`
	// PGMaxConns sets the worker's PostgreSQL pool size. Zero means unset: the
	// worker then honors pool_max_conns in its PG_DSN and finally its built-in
	// default (16). The web process ignores it. Prefer this over putting
	// pool_max_conns into a PG_DSN that is shared with the migrate step.
	PGMaxConns int32 `envconfig:"PG_MAX_CONNS" default:"0"`

	RedisAddr     string        `envconfig:"REDIS_ADDR" default:"127.0.0.1:6379"`
	SessionSecret string        `envconfig:"SESSION_SECRET" required:"true"`
	SessionTTL    time.Duration `envconfig:"SESSION_TTL" default:"720h"`

	CSRFSecret string `envconfig:"CSRF_SECRET" required:"true"`

	// SignedInRequests is how many requests a minute one signed-in user may make.
	SignedInRequests int `envconfig:"REQUESTS_PER_USER_MINUTE" default:"300"`

	// MaxUploadMB is the largest form with files that is read.
	MaxUploadMB int64 `envconfig:"MAX_UPLOAD_MB" default:"50"`

	// TrustedProxies are the networks of our own reverse proxies. Only their
	// forwarding headers are believed, and entries of theirs are passed over.
	// Empty means one proxy on this host or in a private network.
	TrustedProxies []string `envconfig:"TRUSTED_PROXIES"`

	// ConnectorDevelopmentMode must be explicitly enabled before provider
	// adapters may use local/test fakes. It defaults to false so production
	// cannot silently accept simulated credentials or no-op success paths.
	ConnectorDevelopmentMode bool `envconfig:"CONNECTORS_DEVELOPMENT_MODE" default:"false"`

	SMTPHost     string `envconfig:"SMTP_HOST" default:"127.0.0.1"`
	SMTPPort     int    `envconfig:"SMTP_PORT" default:"1025"`
	SMTPFrom     string `envconfig:"SMTP_FROM" default:"no-reply@odyssey.local"`
	SMTPUsername string `envconfig:"SMTP_USERNAME"`
	SMTPPassword string `envconfig:"SMTP_PASSWORD"`

	// CMMSSystemUserID is the users.id the worker's hourly PM scan records
	// as requester and actor of generated work orders. With 0 it is
	// WorkerSystemUserID; under v0.10-core, 0 disables the scan with a logged
	// warning.
	CMMSSystemUserID int64 `envconfig:"CMMS_SYSTEM_USER_ID" default:"0"`

	// WorkerSystemUserID is the users.id every worker-originated business
	// write records as its actor (AR online payments today, the marketplace
	// order import once it is re-enabled). The worker refuses to start when
	// it is unset or does not name an existing, active user.
	WorkerSystemUserID int64 `envconfig:"WORKER_SYSTEM_USER_ID" default:"0"`

	// DocumentStorageDriver selects the documents blob backend. Only "local"
	// is supported for documents; board packs keep BOARD_PACK_STORAGE_DRIVER.
	DocumentStorageDriver string `envconfig:"DOCUMENT_STORAGE_DRIVER" default:"local"`
	// DocumentStorageDir is the directory both the web process and the
	// worker read and write document blobs in. Empty means the APP_ENV
	// default resolved by DocumentStorageDir.
	DocumentStorageDir string `envconfig:"DOCUMENT_STORAGE_DIR" default:""`

	// DocumentText says how the worker reads the text of documents. The web
	// process needs only the first: without it no file waits to be read.
	DocumentText          bool          `envconfig:"DOCUMENT_TEXT" default:"true"`
	DocumentTextLanguages string        `envconfig:"DOCUMENT_TEXT_LANGUAGES" default:"ind+eng"`
	DocumentTextTimeout   time.Duration `envconfig:"DOCUMENT_TEXT_TIMEOUT" default:"5m"`
	DocumentTextMaxPages  int           `envconfig:"DOCUMENT_TEXT_MAX_PAGES" default:"50"`
	DocumentTextMaxMB     int64         `envconfig:"DOCUMENT_TEXT_MAX_MB" default:"50"`
	DocumentTextMemoryMB  int           `envconfig:"DOCUMENT_TEXT_MEMORY_MB" default:"1024"`
	DocumentTextAtOnce    int           `envconfig:"DOCUMENT_TEXT_AT_ONCE" default:"1"`

	GotenbergURL        string `envconfig:"GOTENBERG_URL" default:"http://127.0.0.1:3000"`
	BoardPackStorageDir string `envconfig:"BOARD_PACK_STORAGE" default:"./var/boardpacks"`

	BoardPackStorageDriver     string `envconfig:"BOARD_PACK_STORAGE_DRIVER" default:"local"`
	BoardPackS3Endpoint        string `envconfig:"BOARD_PACK_S3_ENDPOINT"`
	BoardPackS3Region          string `envconfig:"BOARD_PACK_S3_REGION" default:"us-east-1"`
	BoardPackS3Bucket          string `envconfig:"BOARD_PACK_S3_BUCKET" default:"odyssey-boardpacks"`
	BoardPackS3AccessKeyID     string `envconfig:"BOARD_PACK_S3_ACCESS_KEY_ID"`
	BoardPackS3SecretAccessKey string `envconfig:"BOARD_PACK_S3_SECRET_ACCESS_KEY"`
	BoardPackS3UsePathStyle    bool   `envconfig:"BOARD_PACK_S3_USE_PATH_STYLE" default:"true"`
	BoardPackS3AutoCreate      bool   `envconfig:"BOARD_PACK_S3_AUTO_CREATE_BUCKET" default:"false"`

	FXProvider     string        `envconfig:"FX_PROVIDER" default:"exchangerate-api"`
	FXAPIBaseURL   string        `envconfig:"FX_API_BASE_URL" default:"https://open.er-api.com/v6"`
	FXAPIKey       string        `envconfig:"FX_API_KEY"`
	FXBaseCurrency string        `envconfig:"FX_BASE_CURRENCY" default:"IDR"`
	FXFetchTimeout time.Duration `envconfig:"FX_FETCH_TIMEOUT" default:"10s"`
	FXMaxRateAge   time.Duration `envconfig:"FX_MAX_RATE_AGE" default:"48h"`
}

const financeSandboxEnvironment = "finance-sandbox"

// LoadConfig reads configuration from environment variables.
func LoadConfig() (*Config, error) {
	var cfg Config
	if err := envconfig.Process("", &cfg); err != nil {
		return nil, err
	}
	if cfg.SessionSecret == "" {
		return nil, errors.New("session secret must be provided")
	}
	if cfg.CSRFSecret == "" {
		return nil, errors.New("csrf secret must be provided")
	}
	if (cfg.AppEnv == "staging" || cfg.IsFinanceSandbox() || cfg.IsProduction()) && strings.TrimSpace(os.Getenv("RELEASE_PROFILE")) == "" {
		return nil, errors.New("RELEASE_PROFILE must be set explicitly for staging, finance-sandbox, or production")
	}
	releaseProfile, err := ParseReleaseProfile(cfg.ReleaseProfile)
	if err != nil {
		return nil, err
	}
	if cfg.IsFinanceSandbox() && releaseProfile != ReleaseProfileV011Finance {
		return nil, errors.New("finance-sandbox requires RELEASE_PROFILE=v0.11-finance")
	}
	// Its provider doubles accept webhooks that nobody signed.
	if cfg.ConnectorDevelopmentMode && (cfg.AppEnv == "staging" || cfg.IsFinanceSandbox() || cfg.IsProduction()) {
		return nil, errors.New("CONNECTORS_DEVELOPMENT_MODE must be false for staging, finance-sandbox, or production")
	}
	// A list with a mistake in it must not fall back to the built-in one.
	if _, err := parseTrustedProxies(cfg.TrustedProxies); err != nil {
		return nil, err
	}
	if err := cfg.checkDocumentText(); err != nil {
		return nil, err
	}
	if cfg.MaxUploadMB < 1 || cfg.MaxUploadMB > 10240 {
		return nil, errors.New("MAX_UPLOAD_MB must be between 1 and 10240")
	}
	if cfg.PGMaxConns < 0 {
		return nil, errors.New("PG_MAX_CONNS must not be negative")
	}
	if cfg.GotenbergURL != "" && !strings.Contains(cfg.GotenbergURL, "://") {
		cfg.GotenbergURL = "http://" + cfg.GotenbergURL
	}
	return &cfg, nil
}

// SecureCookies reports whether cookies are only sent over HTTPS: in production,
// and wherever the public address is an HTTPS one.
func (c *Config) SecureCookies() bool {
	return c.IsProduction() || strings.HasPrefix(strings.ToLower(c.AppBaseURL), "https://")
}

// LongestRequest is after how long a request is cut off, 0 for never: the server closes the connection, or its work is told
// to stop.
func (c *Config) LongestRequest() time.Duration {
	if c.AppWriteTimeout > 0 && (c.AppRequestTimeout <= 0 || c.AppWriteTimeout < c.AppRequestTimeout) {
		return c.AppWriteTimeout
	}
	return max(c.AppRequestTimeout, 0)
}

// GlobalRoleNames returns RBAC_GLOBAL_ROLES trimmed, lower-cased and
// de-duplicated: the role names whose holders see every company.
func (c *Config) GlobalRoleNames() []string {
	if c == nil {
		return nil
	}
	return normalizeGlobalRoles(c.RBACGlobalRoles)
}

// IsProduction returns true when the application runs in production.
func (c *Config) IsProduction() bool {
	return c != nil && c.AppEnv == "production"
}

// PaysThroughProviders reports whether suppliers can be paid through a connected provider: everywhere in the full
// product, where each company decides about it, and in the sandbox of v0.11-finance.
func (c *Config) PaysThroughProviders() bool {
	profile, err := ParseReleaseProfile(c.ReleaseProfile)
	return err == nil && (profile == ReleaseProfileFull || profile == ReleaseProfileV011Finance && c.IsFinanceSandbox())
}

var textLanguages = regexp.MustCompile(`^[a-zA-Z_]+(\+[a-zA-Z_]+)*$`)

// checkDocumentText refuses limits that are none. A task of the queue ends after 30 minutes, and so before one of the
// longest files would.
func (c *Config) checkDocumentText() error {
	switch {
	case !textLanguages.MatchString(c.DocumentTextLanguages):
		return errors.New("DOCUMENT_TEXT_LANGUAGES must be codes of Tesseract such as ind+eng")
	case c.DocumentTextTimeout < 10*time.Second || c.DocumentTextTimeout > 25*time.Minute:
		return errors.New("DOCUMENT_TEXT_TIMEOUT must be between 10s and 25m")
	case c.DocumentTextMaxPages < 1 || c.DocumentTextMaxPages > 1000:
		return errors.New("DOCUMENT_TEXT_MAX_PAGES must be between 1 and 1000")
	case c.DocumentTextMaxMB < 1 || c.DocumentTextMaxMB > 1024:
		return errors.New("DOCUMENT_TEXT_MAX_MB must be between 1 and 1024")
	case c.DocumentTextMemoryMB < 256 || c.DocumentTextMemoryMB > 16384:
		return errors.New("DOCUMENT_TEXT_MEMORY_MB must be between 256 and 16384")
	case c.DocumentTextAtOnce < 1 || c.DocumentTextAtOnce > 16:
		return errors.New("DOCUMENT_TEXT_AT_ONCE must be between 1 and 16")
	}
	return nil
}

// IsFinanceSandbox reports whether the process is running in the isolated
// finance-automation certification environment. The environment is kept
// distinct from staging so a v0.11 profile cannot be mistaken for the bounded
// v0.10-core release contract.
func (c *Config) IsFinanceSandbox() bool {
	return c != nil && c.AppEnv == financeSandboxEnvironment
}
