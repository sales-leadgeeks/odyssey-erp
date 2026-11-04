package customers

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
)

// memoryRepo stores customers with their company. Like the pre-S2 SQL it
// does not filter reads or writes by company; it records the company each
// call received in companies so tests can check what the service passed.
type memoryRepo struct {
	customers map[int64]*Customer
	nextID    int64
	companies []int64
	updates   int
	createErr error
}

func newMemoryRepo() *memoryRepo {
	return &memoryRepo{
		customers: make(map[int64]*Customer),
		nextID:    1,
	}
}

func (m *memoryRepo) WithTx(ctx context.Context, fn func(context.Context, Repository) error) error {
	return fn(ctx, m)
}

func (m *memoryRepo) Create(ctx context.Context, c Customer) (int64, error) {
	if m.createErr != nil {
		return 0, m.createErr
	}
	id := m.nextID
	m.nextID++
	c.ID = id
	m.customers[id] = &c
	return id, nil
}

func (m *memoryRepo) Update(ctx context.Context, companyID, id int64, updates map[string]interface{}) error {
	m.companies = append(m.companies, companyID)
	m.updates++
	c, ok := m.customers[id]
	if !ok {
		return ErrNotFound
	}
	if v, ok := updates["name"].(string); ok {
		c.Name = v
	}
	if v, ok := updates["email"].(string); ok {
		c.Email = &v
	}
	if v, ok := updates["is_active"].(bool); ok {
		c.IsActive = v
	}
	return nil
}

func (m *memoryRepo) Get(ctx context.Context, companyID, id int64) (*Customer, error) {
	m.companies = append(m.companies, companyID)
	c, ok := m.customers[id]
	if !ok {
		return nil, ErrNotFound
	}
	return c, nil
}

func (m *memoryRepo) GetByCode(ctx context.Context, companyID int64, code string) (*Customer, error) {
	for _, c := range m.customers {
		if c.CompanyID == companyID && c.Code == code {
			return c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *memoryRepo) List(ctx context.Context, req ListCustomersRequest) ([]Customer, int, error) {
	return nil, 0, nil
}

func (m *memoryRepo) GenerateCode(ctx context.Context, companyID int64) (string, error) {
	return "CUST-001", nil
}

func TestCreateCustomer(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo)

	req := CreateCustomerRequest{
		CompanyID: 1,
		Code:      "C001",
		Name:      "Test Customer",
		Country:   "ID",
	}

	cust, err := svc.Create(context.Background(), req, 1)
	require.NoError(t, err)
	require.Equal(t, "C001", cust.Code)
	require.Equal(t, int64(1), cust.ID)

	// Test duplicate code
	_, err = svc.Create(context.Background(), req, 1)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrAlreadyExists)
}

func TestUpdateCustomer(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo)

	cust, _ := svc.Create(context.Background(), CreateCustomerRequest{
		CompanyID: 1,
		Code:      "C001",
		Name:      "Original",
		Country:   "ID",
	}, 1)

	newName := "Updated"
	updated, err := svc.Update(context.Background(), 1, cust.ID, UpdateCustomerRequest{
		Name: &newName,
	})
	require.NoError(t, err)
	require.Equal(t, "Updated", updated.Name)
}

func TestCreateMapsCustomerCodeUniqueViolationToErrAlreadyExists(t *testing.T) {
	repo := newMemoryRepo()
	repo.createErr = &pgconn.PgError{Code: "23505", ConstraintName: "uq_customer_code_company"}
	svc := NewService(repo)

	_, err := svc.Create(context.Background(), CreateCustomerRequest{CompanyID: 1, Code: "C001", Name: "Racer", Country: "ID"}, 1)
	require.ErrorIs(t, err, ErrAlreadyExists)
	require.Contains(t, err.Error(), "customer code already exists")
}

func TestCreateDoesNotMapOtherUniqueViolations(t *testing.T) {
	other := &pgconn.PgError{Code: "23505", ConstraintName: "uq_customer_other"}
	repo := newMemoryRepo()
	repo.createErr = other
	svc := NewService(repo)

	_, err := svc.Create(context.Background(), CreateCustomerRequest{CompanyID: 1, Code: "C001", Name: "Racer", Country: "ID"}, 1)
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrAlreadyExists))
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "uq_customer_other", pgErr.ConstraintName)
}

func TestNextCustomerCode(t *testing.T) {
	cases := []struct {
		name  string
		codes []string
		want  string
	}{
		{"no codes", nil, "CUST-00001"},
		{"max plus one over gaps and manual codes", []string{"CUST-00007", "CUST-00003", "ACME"}, "CUST-00008"},
		{"non matching shapes are ignored", []string{"CUST-1-2", "cust-00009", "CUST-", "XCUST-00050"}, "CUST-00001"},
		{"wider numbers keep counting", []string{"CUST-123456"}, "CUST-123457"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, nextCustomerCode(tc.codes))
		})
	}
}

func TestDuplicateCodeMessageIsUserSafe(t *testing.T) {
	repo := newMemoryRepo()
	repo.createErr = &pgconn.PgError{Code: "23505", ConstraintName: "uq_customer_code_company"}
	_, err := NewService(repo).Create(context.Background(), CreateCustomerRequest{CompanyID: 1, Code: "C001", Name: "Racer", Country: "ID"}, 1)
	require.Equal(t, "Customer code already exists.", salesshared.UserMessage(err))
}
