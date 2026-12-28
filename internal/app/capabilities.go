package app

import (
	_ "embed"
	"errors"
	"net/http"
	pathpkg "path"
	"regexp"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
)

// ReleaseProfile identifies the bounded route surface enabled by a deployment.
type ReleaseProfile string

const (
	ReleaseProfileV010Core    ReleaseProfile = "v0.10-core"
	ReleaseProfileV011Finance ReleaseProfile = "v0.11-finance"
	ReleaseProfileFull        ReleaseProfile = "full"
)

var ErrInvalidReleaseProfile = errors.New("invalid release profile")

// ParseReleaseProfile validates and normalizes RELEASE_PROFILE.
func ParseReleaseProfile(value string) (ReleaseProfile, error) {
	switch ReleaseProfile(strings.ToLower(strings.TrimSpace(value))) {
	case ReleaseProfileV010Core:
		return ReleaseProfileV010Core, nil
	case ReleaseProfileV011Finance:
		return ReleaseProfileV011Finance, nil
	case ReleaseProfileFull:
		return ReleaseProfileFull, nil
	default:
		return "", ErrInvalidReleaseProfile
	}
}

// Capability names the release-scoped workflow families.
type Capability string

const (
	CapabilityARAP          Capability = "ar-ap"
	CapabilitySalesDelivery Capability = "sales-delivery"
	CapabilityInventory     Capability = "inventory"
	CapabilityDocuments     Capability = "documents"
	CapabilityCMMS          Capability = "cmms"
)

var coreCapabilities = []Capability{
	CapabilityARAP,
	CapabilitySalesDelivery,
	CapabilityInventory,
	CapabilityDocuments,
	CapabilityCMMS,
}

// CoreCapabilities returns a copy so callers cannot mutate the registry.
func CoreCapabilities() []Capability {
	return append([]Capability(nil), coreCapabilities...)
}

// These prefixes cover the bounded v0.10-core journeys and their shared support
// surfaces. More specialized routes remain unavailable until separately certified.
var coreRoutePrefixes = []string{
	"/auth",
	"/finance/ar",
	"/finance/ap",
	"/finance/banking",
	"/finance/consol",
	"/sales",
	"/delivery",
	"/inventory",
	"/documents",
	"/cmms",
	"/accounting",
	"/masterdata",
	"/approvals",
	"/users",
	"/roles",
	"/permissions",
	"/audit",
	"/api/dashboard",
	"/api/notifications",
	"/api/search",
	"/legal",
	"/static",
	"/hr",
	"/payroll",
	"/procurement",
	"/logistics",
	"/freight",
	"/consol",
	"/eliminations",
	"/variance",
	"/crm",
	"/pos",
	"/mrp",
	"/wms",
	"/projects",
	"/tax",
	"/analytics",
	"/insights",
	"/board-packs",
	"/jobs",
	"/metrics",
	"/portal",
	"/report",
	"/settings/integrations",
}

// v0.11-finance is cumulative: every v0.10-core route plus the bounded
// treasury/P2P automation surfaces below, so a v0.11 release cannot drop a
// v0.10 feature.
var financeAutomationRoutePrefixes = []string{
	"/access",
	"/close-runs",
	"/files",
	"/finance/bankfeeds",
	"/finance/forecasting",
	"/finance/treasury",
	"/getting-started",
	"/notices",
	"/reports",
	"/settings/modules",
	"/settings/notices",
}

var coreRouteExact = []string{
	"/",
	"/healthz",
	"/welcome",
	"/profile",
	"/settings",
	"/settings/security/password",
	"/company/select",
	"/api/me",
}

var coreRouteBlockedPrefixes = []string{
	"/documents/search",
	"/cmms/iot",
	"/cmms/predictive",
	"/cmms/sensors",               // which send their readings to /cmms/iot
	"/finance/ar/online-payments", // no provider sends its notices there
	"/sales/shop-orders",          // nor any shop
}

// v0.11-only surfaces that live under prefixes the v0.10-core profile
// otherwise admits (/accounting, /finance/ap, /permissions). They stay unavailable under
// v0.10-core and are served by v0.11-finance and full.
var coreOnlyBlockedPrefixes = []string{
	"/accounting/budgets",
	"/documents/control",
	"/accounting/account-mappings",
	"/accounting/advances",
	"/accounting/exchange-rates",
	"/accounting/opening",
	"/accounting/revaluations",
	"/finance/ap/advances",
	"/finance/ar/advances",
	"/finance/ap/exceptions",
	"/finance/ap/matching",
	"/finance/ap/matching-policies",
	"/finance/ap/payment-reversals",
	"/finance/ap/received",
	"/finance/ar/payment-reversals",
	"/finance/banking/imports",
	"/finance/banking/pending",
	"/finance/banking/till",
	"/masterdata/import",
	"/pos/history",
	"/projects/hours",
	"/projects/workspace",
	"/sales/customer-groups",
	"/sales/price-lists",
	"/sales/prices",
	"/tax/settings",
	"/tax/coretax",
	"/auth/provider",
	"/auth/forgotten",
	"/auth/new-password",
	"/permissions/scoped-assignments",
	"/permissions/access-reviews",
}

func (p ReleaseProfile) boundedRoutePrefixes() []string {
	switch p {
	case ReleaseProfileV010Core:
		return append([]string(nil), coreRoutePrefixes...)
	case ReleaseProfileV011Finance:
		result := append([]string(nil), coreRoutePrefixes...)
		return append(result, financeAutomationRoutePrefixes...)
	default:
		return nil
	}
}

// AllowedPathPrefixes returns a sorted copy suitable for route manifests.
func (p ReleaseProfile) AllowedPathPrefixes() []string {
	if p == ReleaseProfileFull {
		return []string{"/"}
	}
	result := p.boundedRoutePrefixes()
	if len(result) == 0 {
		return nil
	}
	sort.Strings(result)
	return result
}

// BlockedPathPrefixes returns the prefixes the profile refuses even though
// they sit under an admitted prefix. Only v0.10-core has any; it is nil for
// every other profile. The shell hides links to these paths.
func (p ReleaseProfile) BlockedPathPrefixes() []string {
	if p != ReleaseProfileV010Core {
		return nil
	}
	result := append([]string(nil), coreOnlyBlockedPrefixes...)
	sort.Strings(result)
	return result
}

// AllowedExactPaths returns exact paths admitted by a bounded profile.
func (p ReleaseProfile) AllowedExactPaths() []string {
	if p == ReleaseProfileFull {
		return []string{"/"}
	}
	if len(p.boundedRoutePrefixes()) == 0 {
		return nil
	}
	result := append([]string(nil), coreRouteExact...)
	sort.Strings(result)
	return result
}

// AllowsPath reports whether a request path belongs to the selected profile.
func (p ReleaseProfile) AllowsPath(path string) bool {
	if p == ReleaseProfileFull {
		return true
	}
	allowedPrefixes := p.boundedRoutePrefixes()
	if len(allowedPrefixes) == 0 {
		return false
	}
	path = pathpkg.Clean(strings.TrimSpace(path))
	if path == "." {
		path = "/"
	}
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		path = "/"
	}
	for _, blocked := range coreRouteBlockedPrefixes {
		if path == blocked || strings.HasPrefix(path, blocked+"/") {
			return false
		}
	}
	if strings.HasSuffix(path, "/ocr") {
		return false
	}
	if p == ReleaseProfileV010Core {
		for _, blocked := range coreOnlyBlockedPrefixes {
			if path == blocked || strings.HasPrefix(path, blocked+"/") {
				return false
			}
		}
	}
	for _, exact := range coreRouteExact {
		if path == exact {
			return true
		}
	}
	for _, prefix := range allowedPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

//go:embed core_routes.txt
var coreRoutesFile string

// coreRoutes are the routes of v0.10-core by method and pattern.
var coreRoutes = func() map[string]bool {
	routes := map[string]bool{}
	for line := range strings.Lines(coreRoutesFile) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			routes[line] = true
		}
	}
	return routes
}()

var patternParam = regexp.MustCompile(`\{[^}]+\}`)

// Serves reports whether the profile serves a route, by method and pattern. v0.10-core ends where it was
// released: later work under its prefixes belongs to the other profiles.
func (p ReleaseProfile) Serves(method, pattern string) bool {
	if !p.AllowsPath(patternParam.ReplaceAllString(pattern, "1")) {
		return false
	}
	return p != ReleaseProfileV010Core || coreRoutes[strings.ToUpper(method)+" "+pattern]
}

// Offers answers templates: about a route, such as "GET /payroll/{id}", or about a path.
func (p ReleaseProfile) Offers(route string) bool {
	if method, pattern, found := strings.Cut(route, " "); found {
		return p.Serves(method, pattern)
	}
	return p.AllowsPath(route)
}

// RequiresScopedAccess reports whether route permissions are checked in the
// active company (rbac_user_role_assignments). All profiles do but v0.10-core,
// which keeps what it was released with: there, permissions come from user_roles
// alone, and a role that somebody holds in one company counts in all where they work.
func (p ReleaseProfile) RequiresScopedAccess() bool {
	return p != ReleaseProfileV010Core
}

// ReleaseProfileMiddleware turns unsupported preview routes into ordinary 404s.
func ReleaseProfileMiddleware(profile string) func(http.Handler) http.Handler {
	parsed, err := ParseReleaseProfile(profile)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err == nil && parsed.AllowsPath(r.URL.Path) && (parsed != ReleaseProfileV010Core || servesRequest(parsed, r)) {
				next.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		})
	}
}

// servesRequest asks for the route that a request will take. One that has none is answered by the
// router.
func servesRequest(p ReleaseProfile, r *http.Request) bool {
	current := chi.RouteContext(r.Context())
	if current == nil || current.Routes == nil {
		return true
	}
	path := r.URL.RawPath // as chi does it
	if path == "" {
		path = r.URL.Path
	}
	match := chi.NewRouteContext()
	if !current.Routes.Match(match, r.Method, path) {
		return true
	}
	return p.Serves(r.Method, routePattern(match.RoutePattern()))
}
