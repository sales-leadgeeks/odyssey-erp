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
	Secret      string // what the secret looks like
	Callbacks   bool   // the provider sends notices to an address of ours
	// Disabled keeps the entry visible but not selectable and rejects creation
	// in Service.CreateConnection, even when the adapter is registered.
	Disabled bool
}

// Catalog is the fixed list of integrations the settings page offers.
// Adapters registered without a catalog entry (awss3, midtransiris) are
// intentionally not offered here.
var Catalog = []CatalogEntry{
	{Key: "midtrans", Provider: "Midtrans", Type: "payment", Icon: "credit-card", Description: "Customers pay invoices in rupiah.", Callbacks: true,
		Secret: `{"server_key": "…", "is_prod": true}`},
	{Key: "stripe", Provider: "Stripe", Type: "payment", Icon: "credit-card", Description: "Customers pay invoices by card.", Callbacks: true,
		Secret: `{"api_key": "sk_live_…", "webhook_secret": "whsec_…"}`},
	{Key: "mockpay", Provider: "MockPay", Type: "payment", Icon: "banknote", Description: "Test payment gateway for sandbox environments.", Callbacks: true},
	{Key: "shopify", Provider: "Shopify", Type: "marketplace", Icon: "shopping-bag", Description: "Sync products, orders, and customers.", Callbacks: true,
		Secret: `{"shop_url": "https://….myshopify.com", "access_token": "…", "webhook_secret": "…"}`},
	{Key: "whatsapp", Provider: "WhatsApp", Type: "messaging", Icon: "message-circle", Description: "Send notifications and chat with customers.", Callbacks: true,
		Secret: `{"access_token": "…", "phone_number_id": "…", "app_secret": "…"}`},
	{Key: "openai", Provider: "OpenAI", Type: "ai", Icon: "cpu", Description: "AI generation and automation features."},
	{Key: "dhl", Provider: "DHL", Type: "shipping", Icon: "truck", Description: "Book shipments and track deliveries.", Callbacks: true,
		Secret: `{"api_key": "…", "api_secret": "…", "account_number": "…", "webhook_secret": "…"}`},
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
