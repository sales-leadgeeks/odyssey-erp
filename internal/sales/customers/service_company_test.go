package customers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCustomerOfAnotherCompanyIsNotFound: a customer of company 2 answers
// ErrNotFound to company 1 (and to a missing company) on every verb, and an
// update never reaches the repository.
func TestCustomerOfAnotherCompanyIsNotFound(t *testing.T) {
	name := "Renamed"
	verbs := map[string]func(*Service, int64) error{
		"get": func(s *Service, company int64) error { _, err := s.Get(context.Background(), company, 1); return err },
		"update": func(s *Service, company int64) error {
			_, err := s.Update(context.Background(), company, 1, UpdateCustomerRequest{Name: &name})
			return err
		},
	}
	for verb, call := range verbs {
		for _, company := range []int64{1, 0, -1} {
			repo := newMemoryRepo()
			repo.customers[1] = &Customer{ID: 1, CompanyID: 2, Code: "C2", Name: "Company two"}
			err := call(NewService(repo), company)
			require.ErrorIs(t, err, ErrNotFound, "%s for company %d", verb, company)
			require.Zero(t, repo.updates, "%s for company %d updated a customer", verb, company)
			require.Equal(t, "Company two", repo.customers[1].Name)
		}
	}
}

// TestCustomerVerbsPassTheCompanyToTheRepository: the company scopes the SQL
// too, not only the service check.
func TestCustomerVerbsPassTheCompanyToTheRepository(t *testing.T) {
	repo := newMemoryRepo()
	repo.customers[1] = &Customer{ID: 1, CompanyID: 2, Code: "C2", Name: "Company two"}
	svc := NewService(repo)
	name := "Renamed"
	_, err := svc.Update(context.Background(), 2, 1, UpdateCustomerRequest{Name: &name})
	require.NoError(t, err)
	_, err = svc.Get(context.Background(), 2, 1)
	require.NoError(t, err)
	require.NotEmpty(t, repo.companies)
	for _, c := range repo.companies {
		require.Equal(t, int64(2), c)
	}
}
