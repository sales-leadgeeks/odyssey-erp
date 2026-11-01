package migrations_test

import (
	"os"
	"strings"
	"testing"
)

func readMigration(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestARInvoiceDeliveryUniqueMigration(t *testing.T) {
	up := readMigration(t, "000135_ar_invoice_delivery_unique.up.sql")
	for _, want := range []string{
		"RAISE EXCEPTION",
		"GROUP BY delivery_order_id HAVING COUNT(*) > 1",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_ar_invoices_delivery_live",
		"ON ar_invoices(delivery_order_id) WHERE delivery_order_id IS NOT NULL AND status <> 'VOID'",
		"force 134",
		"implicit transaction",
		"make migrate-up",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("000135 up missing %q", want)
		}
	}
	down := readMigration(t, "000135_ar_invoice_delivery_unique.down.sql")
	if !strings.Contains(down, "DROP INDEX IF EXISTS uq_ar_invoices_delivery_live;") {
		t.Errorf("000135 down must drop uq_ar_invoices_delivery_live")
	}
}

func TestARInvoiceUniqueMigrationAvoidsConcurrently(t *testing.T) {
	for _, f := range []string{"000135_ar_invoice_delivery_unique.up.sql", "000135_ar_invoice_delivery_unique.down.sql"} {
		if strings.Contains(readMigration(t, f), "CONCURRENTLY") {
			t.Errorf("%s must not use CONCURRENTLY (implicit transaction)", f)
		}
	}
}
