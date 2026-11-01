package migrations_test

import (
	"os"
	"path/filepath"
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

func TestARCreditNoteReturnUniqueNonVoidMigration(t *testing.T) {
	up := readMigration(t, "000136_ar_credit_note_return_unique_nonvoid.up.sql")
	for _, want := range []string{
		"RAISE EXCEPTION",
		"FROM ar_credit_notes",
		"GROUP BY return_delivery_order_id HAVING COUNT(*) > 1",
		"DROP INDEX uq_ar_credit_notes_return_delivery;",
		"CREATE UNIQUE INDEX uq_ar_credit_notes_return_delivery_live",
		"ON ar_credit_notes(return_delivery_order_id) WHERE return_delivery_order_id IS NOT NULL AND status <> 'VOID'",
		"force 135",
		"implicit transaction",
		"make migrate-up",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("000136 up missing %q", want)
		}
	}
	down := readMigration(t, "000136_ar_credit_note_return_unique_nonvoid.down.sql")
	for _, want := range []string{
		"DROP INDEX uq_ar_credit_notes_return_delivery_live;",
		"CREATE UNIQUE INDEX uq_ar_credit_notes_return_delivery\n  ON ar_credit_notes(return_delivery_order_id) WHERE return_delivery_order_id IS NOT NULL;",
		"FAILS",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("000136 down missing %q", want)
		}
	}
}

func TestARUniqueMigrationsAvoidForbiddenClauses(t *testing.T) {
	files, err := filepath.Glob("00013[5-7]*")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.Contains(readMigration(t, f), "CONCURRENTLY") {
			t.Errorf("%s must not use CONCURRENTLY (implicit transaction)", f)
		}
	}
	files, _ = filepath.Glob("000136*")
	if len(files) != 2 {
		t.Fatalf("expected 2 000136 files, got %v", files)
	}
	for _, f := range files {
		c := readMigration(t, f)
		for _, bad := range []string{"IF NOT EXISTS", "IF EXISTS"} {
			if strings.Contains(c, bad) {
				t.Errorf("%s must not contain %q", f, bad)
			}
		}
	}
}
