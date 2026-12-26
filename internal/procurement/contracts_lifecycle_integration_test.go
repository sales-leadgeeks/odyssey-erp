//go:build integration

package procurement

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
)

// TestContractLifecycle tests the full contract lifecycle: DRAFT → APPROVAL → ACTIVE → TERMINATED
func TestContractLifecycle(t *testing.T) {
	f := setupContractFixture(t)
	db := f.db
	ctx := context.Background()

	service := NewContractService(db)
	companyID := f.companyID
	supplierID := f.supplierID
	createdBy := f.userID

	// Create contract in DRAFT status
	input := CreateContractInput{
		CompanyID:         companyID,
		SupplierID:        supplierID,
		Currency:          "USD",
		EffectiveFrom:     time.Now(),
		EffectiveTo:       nil,
		PaymentTerms:      "Net 30",
		Incoterms:         "FOB",
		RenewalNoticeDays: 30,
		CreatedBy:         createdBy,
		Note:              "Test contract",
	}

	contract, err := service.CreateContractDraft(ctx, input)
	if err != nil {
		t.Fatalf("CreateContractDraft failed: %v", err)
	}

	if contract.Status != ContractStatusDraft {
		t.Errorf("Expected status DRAFT, got %s", contract.Status)
	}

	// v0.10-core never had a way to submit one: they come from another release, or by hand.
	if err := service.repo.UpdateContractStatus(ctx, companyID, contract.ID, ContractStatusDraft, ContractStatusApproval); err != nil {
		t.Fatalf("UpdateContractStatus failed: %v", err)
	}

	// Verify status changed to APPROVAL
	contract, err = service.repo.GetContract(ctx, companyID, contract.ID)
	if err != nil {
		t.Fatalf("GetContract failed: %v", err)
	}
	if contract.Status != ContractStatusApproval {
		t.Errorf("Expected status APPROVAL, got %s", contract.Status)
	}

	// Approve contract
	err = service.ApproveContract(ctx, companyID, contract.ID, createdBy)
	if err != nil {
		t.Fatalf("ApproveContract failed: %v", err)
	}

	// Verify status changed to ACTIVE
	contract, err = service.repo.GetContract(ctx, companyID, contract.ID)
	if err != nil {
		t.Fatalf("GetContract failed: %v", err)
	}
	if contract.Status != ContractStatusActive {
		t.Errorf("Expected status ACTIVE, got %s", contract.Status)
	}

	// Terminate contract
	err = service.TerminateContract(ctx, companyID, contract.ID)
	if err != nil {
		t.Fatalf("TerminateContract failed: %v", err)
	}

	// Verify status changed to TERMINATED
	contract, err = service.repo.GetContract(ctx, companyID, contract.ID)
	if err != nil {
		t.Fatalf("GetContract failed: %v", err)
	}
	if contract.Status != ContractStatusTerminated {
		t.Errorf("Expected status TERMINATED, got %s", contract.Status)
	}
}

// TestContractDraftVersionsAndOwnership covers what the first version of the
// draft query got wrong: a supplier can have more than one contract, and the
// supplier and products must be the company's own or shared.
func TestContractDraftVersionsAndOwnership(t *testing.T) {
	f, other := setupContractFixture(t), setupContractFixture(t)
	ctx := context.Background()
	service := NewContractService(f.db)
	draft := func(supplierID, productID int64) CreateContractInput {
		return CreateContractInput{
			CompanyID: f.companyID, SupplierID: supplierID, Currency: "IDR", EffectiveFrom: time.Now(), CreatedBy: f.userID,
			PriceLines: []ContractPriceLineInput{{ProductID: productID, MinQuantity: accountingmoney.Must("1", 4), UnitPrice: accountingmoney.Must("12.3456", 4)}},
		}
	}

	const drafts = 6
	var wg sync.WaitGroup
	versions := make([]int, drafts)
	errs := make([]error, drafts)
	for i := range drafts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := service.CreateContractDraft(ctx, draft(f.supplierID, f.productID))
			if err != nil {
				errs[i] = err
				return
			}
			versions[i] = c.Version
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("draft %d: %v", i, err)
		}
	}
	sort.Ints(versions)
	for i, v := range versions {
		if v != i+1 {
			t.Fatalf("versions = %v, want 1..%d", versions, drafts)
		}
	}

	for name, input := range map[string]CreateContractInput{
		"foreign supplier": draft(other.supplierID, f.productID),
		"foreign product":  draft(f.supplierID, other.productID),
	} {
		if _, err := service.CreateContractDraft(ctx, input); !errors.Is(err, ErrContractReference) {
			t.Errorf("%s: err = %v, want ErrContractReference", name, err)
		}
	}
	var headers int
	if err := f.db.QueryRow(ctx, `SELECT COUNT(*) FROM supplier_contracts WHERE company_id=$1`, f.companyID).Scan(&headers); err != nil {
		t.Fatal(err)
	}
	if headers != drafts {
		t.Errorf("contracts = %d, want %d: a refused draft must not leave a header behind", headers, drafts)
	}
}

// TestScorecardLifecycle tests scorecard creation and publication
func TestScorecardLifecycle(t *testing.T) {
	f := setupContractFixture(t)
	db := f.db
	ctx := context.Background()

	service := NewScorecardService(db)
	companyID := f.companyID
	supplierID := f.supplierID
	createdBy := f.userID

	// Create draft scorecard
	input := CreateScorecardInput{
		CompanyID:   companyID,
		SupplierID:  supplierID,
		PeriodStart: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		PeriodEnd:   time.Date(2026, 7, 31, 23, 59, 59, 0, time.UTC),
		CreatedBy:   createdBy,
		Note:        "July 2026 performance",
	}

	scorecard, err := service.CreateDraftScorecard(ctx, input)
	if err != nil {
		t.Fatalf("CreateDraftScorecard failed: %v", err)
	}

	if scorecard.Status != ScorecardStatusDraft {
		t.Errorf("Expected status DRAFT, got %s", scorecard.Status)
	}

	// Publish scorecard
	err = service.PublishScorecard(ctx, companyID, scorecard.ID, createdBy)
	if err != nil {
		t.Fatalf("PublishScorecard failed: %v", err)
	}

	// Verify status changed to PUBLISHED
	scorecard, err = service.repo.GetScorecard(ctx, companyID, scorecard.ID)
	if err != nil {
		t.Fatalf("GetScorecard failed: %v", err)
	}

	if scorecard.Status != ScorecardStatusPublished {
		t.Errorf("Expected status PUBLISHED, got %s", scorecard.Status)
	}

	if scorecard.PublishedBy == nil || *scorecard.PublishedBy != createdBy {
		t.Errorf("Expected published_by to be set to %d", createdBy)
	}
}

// contractFixture is a company, supplier, product and user of their own, so
// the suite neither depends on nor disturbs seeded rows.
type contractFixture struct {
	db         *pgxpool.Pool
	companyID  int64
	supplierID int64
	productID  int64
	userID     int64
}

func setupContractFixture(t *testing.T) contractFixture {
	t.Helper()
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN is required for the procurement contract suite")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(db.Close)
	f := contractFixture{db: db}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	scan := func(dst *int64, query string, args ...any) {
		t.Helper()
		if err := db.QueryRow(ctx, query, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	scan(&f.companyID, `INSERT INTO companies(code,name) VALUES($1,'Contract suite') RETURNING id`, "CTR-"+suffix)
	scan(&f.userID, `INSERT INTO users(email,password_hash) VALUES($1,'integration') RETURNING id`, "contract-"+suffix+"@example.test")
	scan(&f.supplierID, `INSERT INTO suppliers(code,name,company_id) VALUES($1,'Contract supplier',$2) RETURNING id`, "S-"+suffix, f.companyID)
	var categoryID, unitID int64
	scan(&categoryID, `INSERT INTO categories(code,name,company_id) VALUES($1,'Contract cat',$2) RETURNING id`, "CAT-"+suffix, f.companyID)
	scan(&unitID, `INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "U-"+suffix)
	scan(&f.productID, `INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'Contract product',$2,$3,10,$4) RETURNING id`, "SKU-"+suffix, categoryID, unitID, f.companyID)
	return f
}
