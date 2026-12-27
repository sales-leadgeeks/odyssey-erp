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
	SignIn      bool   // people sign in with it, for which it needs our address
	Quiet       bool   // is not mentioned where nothing can use it
}

// MarketplaceType is the type of connections whose records have numbers of their own.
const MarketplaceType = "marketplace"

// StorageType is the type of connections that keep files, see FileStore.
const StorageType = "storage"

// ShippingType is the type of connections to carriers, see Carrier.
const ShippingType = "shipping"

// Catalog is the fixed list of integrations the settings page offers.
var Catalog = []CatalogEntry{
	{Key: "midtrans", Provider: "Midtrans", Type: "payment", Icon: "credit-card", Description: "Customers pay invoices in rupiah.", Callbacks: true,
		Secret: `{"server_key": "…", "is_prod": true}`},
	{Key: "stripe", Provider: "Stripe", Type: "payment", Icon: "credit-card", Description: "Customers pay invoices by card.", Callbacks: true,
		Secret: `{"api_key": "sk_live_…", "webhook_secret": "whsec_…"}`},
	{Key: "midtrans_iris", Provider: "Midtrans Payouts (Iris)", Type: "payout", Icon: "banknote", Description: "Pay suppliers in rupiah from payment batches.",
		Secret: `{"api_key": "IRIS-…", "is_prod": true}`},
	{Key: "snap_bank", Provider: "Bank (SNAP BI)", Type: "bank", Icon: "landmark", Description: "Fetch the transactions of bank accounts from any bank that offers the bank statement of the national standard.",
		Secret: `{"base_url": "https://…", "client_key": "…", "client_secret": "…", "private_key": "-----BEGIN PRIVATE KEY-----\n…", "partner_id": "…", "channel_id": "…"}`},
	{Key: "mockpay", Provider: "MockPay", Type: "payment", Icon: "banknote", Description: "Test payment gateway for sandbox environments.", Callbacks: true},
	{Key: "shopify", Provider: "Shopify", Type: MarketplaceType, Icon: "shopping-bag", Description: "Take over the orders of a web shop, and tell it what was shipped and what is in stock.", Callbacks: true,
		Secret: `{"shop_url": "https://….myshopify.com", "access_token": "…", "webhook_secret": "…"}`},
	{Key: "whatsapp", Provider: "WhatsApp", Type: "messaging", Icon: "message-circle", Description: "Take notices to the phones of the people who work here.", Callbacks: true,
		Secret: `{"access_token": "…", "phone_number_id": "…", "business_account_id": "…", "app_secret": "…"}`},
	{Key: "dhl", Provider: "DHL", Type: ShippingType, Icon: "truck", Description: "Have DHL Express take the parcels of a load, print its label, and follow them.", Callbacks: true,
		Secret: `{"api_key": "…", "api_secret": "…", "account_number": "…", "test": true}`},
	{Key: "awss3", Provider: "Amazon S3", Type: StorageType, Icon: "archive", Description: "Scheduled reports are put into a bucket, of Amazon or of storage that works like it.", Quiet: true,
		Secret: `{"access_key_id": "…", "secret_access_key": "…", "region": "ap-southeast-3", "bucket": "…"}`},
	{Key: "oidc", Provider: "OIDC/SSO", Type: "identity", Icon: "shield-check", Description: "People sign in with the identity provider of the company.", SignIn: true, Callbacks: true,
		Secret: `{"issuer": "https://…", "client_id": "…", "client_secret": "…"}`},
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
