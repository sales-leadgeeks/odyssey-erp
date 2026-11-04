//go:build integration

package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
)

// The TestSalesScopeCustomerCode suites check S17 against the real SQL: the
// suggested customer code is max(numeric suffix)+1 within the company, and a
// duplicate that slips past the service pre-check maps to ErrAlreadyExists.
// They must not call t.Parallel() and run with -p 1.

// raceRepo hides existing codes from the service pre-check, as if a
// concurrent request inserted the code after the check ran.
type raceRepo struct{ customers.Repository }

func (raceRepo) GetByCode(context.Context, int64, string) (*customers.Customer, error) {
	return nil, customers.ErrNotFound
}

func TestSalesScopeCustomerCodeSuggestion(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := customers.NewRepository(p)

	insert := func(companyID, userID int64, code string) {
		t.Helper()
		_, err := repo.Create(ctx, customers.Customer{Code: code, Name: "code " + code, CompanyID: companyID, Country: "ID", IsActive: true, CreatedBy: userID})
		require.NoError(t, err)
	}

	// The fixture customers (C-*, O2CC-*) do not match CUST-<digits>.
	got, err := repo.GenerateCode(ctx, f.A.ID)
	require.NoError(t, err)
	require.Equal(t, "CUST-00001", got)

	insert(f.A.ID, f.A.UserID, "CUST-00007")
	insert(f.A.ID, f.A.UserID, "CUST-00003")
	insert(f.A.ID, f.A.UserID, "ACME")
	insert(f.B.ID, f.B.UserID, "CUST-00500")

	got, err = repo.GenerateCode(ctx, f.A.ID)
	require.NoError(t, err)
	require.Equal(t, "CUST-00008", got, "max+1 over A's numeric codes, ignoring ACME and company B")

	got, err = repo.GenerateCode(ctx, f.B.ID)
	require.NoError(t, err)
	require.Equal(t, "CUST-00501", got)
}

func TestSalesScopeCustomerCodeDuplicateMapsToErrAlreadyExists(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := customers.NewRepository(p)

	_, err := repo.Create(ctx, customers.Customer{Code: "RACE-1", Name: "first", CompanyID: f.A.ID, Country: "ID", IsActive: true, CreatedBy: f.A.UserID})
	require.NoError(t, err)

	svc := customers.NewService(raceRepo{repo})
	_, err = svc.Create(ctx, customers.CreateCustomerRequest{CompanyID: f.A.ID, Code: "RACE-1", Name: "second", Country: "ID"}, f.A.UserID)
	require.ErrorIs(t, err, customers.ErrAlreadyExists)

	// The same code in another company is not a duplicate.
	_, err = svc.Create(ctx, customers.CreateCustomerRequest{CompanyID: f.B.ID, Code: "RACE-1", Name: "other company", Country: "ID"}, f.B.UserID)
	require.NoError(t, err)
}
