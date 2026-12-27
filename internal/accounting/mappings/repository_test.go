package mappings

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	pgxmock "github.com/pashagolub/pgxmock/v5"
)

func TestGetRejectsIncompleteMappingKeyBeforeDatabase(t *testing.T) {
	repo := &repository{}
	for _, tc := range []struct {
		module string
		key    string
	}{
		{module: "", key: "invoice"},
		{module: "sales", key: ""},
	} {
		if _, err := repo.Get(context.Background(), 7, tc.module, tc.key); err == nil {
			t.Fatalf("Get(%q, %q) accepted an incomplete key", tc.module, tc.key)
		}
	}
}

func TestGetNormalizesModuleAndMapsRows(t *testing.T) {
	db, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo, now := &repository{db: db}, time.Now() // the columns are never empty
	db.ExpectQuery("company_id NULLS LAST LIMIT 1\\) m JOIN accounts a ON a.id=m.account_id AND a.is_active").
		WithArgs("SALES", "invoice", int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"module", "key", "account_id", "created_at", "updated_at"}).
			AddRow("SALES", "invoice", int64(12), now, now))
	mapping, err := repo.Get(context.Background(), 7, "sales", "invoice")
	if err != nil || mapping.Module != "SALES" || mapping.AccountID != 12 {
		t.Fatalf("Get() = %#v, %v", mapping, err)
	}
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGetMapsMissingRowsToDomainError(t *testing.T) {
	db, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := &repository{db: db}
	db.ExpectQuery("company_id NULLS LAST LIMIT 1\\) m JOIN accounts a ON a.id=m.account_id AND a.is_active").
		WithArgs("SALES", "missing", int64(7)).WillReturnRows(pgxmock.NewRows([]string{"module", "key", "account_id", "created_at", "updated_at"}))
	_, err = repo.Get(context.Background(), 7, "SALES", "missing")
	if !errors.Is(err, shared.ErrMappingNotFound) {
		t.Fatalf("Get() error = %v", err)
	}
}
