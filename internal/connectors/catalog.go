package connectors

import "strings"

// CatalogEntry describes one integration offered on the settings page. Key is
// the lowercase name the provider adapter is registered under in the live
// registry (cmd/odyssey/main.go), so a catalog entry is only usable when
// DefaultRegistry.GetAdapter(Key) succeeds.
type CatalogEntry struct {
	Key         string
	Provider    string // display name
	Type        string
	Icon        string
	Description string
	// Disabled keeps the entry visible but not selectable and rejects creation
	// in Service.CreateConnection, even when the adapter is registered.
	Disabled bool
}

// Catalog is the fixed list of integrations the settings page offers.
// Adapters registered without a catalog entry (awss3, midtrans,
// midtransiris) are intentionally not offered here.
var Catalog = []CatalogEntry{
	{Key: "stripe", Provider: "Stripe", Type: "payment", Icon: "credit-card", Description: "Process payments and subscriptions."},
	{Key: "mockpay", Provider: "MockPay", Type: "payment", Icon: "banknote", Description: "Test payment gateway for sandbox environments."},
	{Key: "shopify", Provider: "Shopify", Type: "marketplace", Icon: "shopping-bag", Description: "Sync products, orders, and customers."},
	{Key: "whatsapp", Provider: "WhatsApp", Type: "messaging", Icon: "message-circle", Description: "Send notifications and chat with customers."},
	{Key: "openai", Provider: "OpenAI", Type: "ai", Icon: "cpu", Description: "AI generation and automation features."},
	{Key: "dhl", Provider: "DHL", Type: "shipping", Icon: "truck", Description: "Book shipments and track deliveries."},
	{Key: "oidc", Provider: "OIDC/SSO", Type: "identity", Icon: "shield-check", Description: "Single Sign-On and directory sync.", Disabled: true},
}

// ProviderDisabled reports whether key names a catalog entry that is
// intentionally not creatable. OIDC stays disabled until the SSO flow enforces
// connection status and company binding.
func ProviderDisabled(key string) bool {
	entry, ok := LookupCatalog(key)
	return ok && entry.Disabled
}

// LookupCatalog returns the catalog entry for key (case-insensitive, trimmed).
func LookupCatalog(key string) (CatalogEntry, bool) {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return CatalogEntry{}, false
	}
	for _, entry := range Catalog {
		if entry.Key == key {
			return entry, true
		}
	}
	return CatalogEntry{}, false
}
