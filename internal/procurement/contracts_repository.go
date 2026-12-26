package procurement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ContractRepository holds what v0.10-core does with contracts, scorecards and differences, for programs. Every other
// release has the pages of package sourcing instead.
type ContractRepository struct {
	db *pgxpool.Pool
}

// NewContractRepository creates a new contract repository
func NewContractRepository(db *pgxpool.Pool) *ContractRepository {
	return &ContractRepository{db: db}
}

// ErrContractReference is returned when a contract names a supplier or product
// that does not exist or belongs to another company.
var ErrContractReference = errors.New("contract supplier or product is not available to this company")

// CreateContract creates a draft supplier contract with its price lines in one
// transaction. Versions count up per company and supplier; the supplier row
// lock serializes concurrent drafts so each gets its own version.
func (r *ContractRepository) CreateContract(ctx context.Context, input CreateContractInput) (int64, error) {
	var id int64
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var supplierID int64
		err := tx.QueryRow(ctx, `
			SELECT id FROM suppliers
			WHERE id = $1 AND (company_id = $2 OR company_id IS NULL)
			FOR NO KEY UPDATE
		`, input.SupplierID, input.CompanyID).Scan(&supplierID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrContractReference
		}
		if err != nil {
			return err
		}
		number, err := shared.NextDocumentNumber(ctx, tx, shared.ContractNumbers, input.CompanyID, time.Now())
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO supplier_contracts (
				company_id, supplier_id, number, version, status, currency,
				effective_from, effective_to, payment_terms, incoterms,
				renewal_notice_days, created_by, changed_by, written_by, note, created_at, updated_at
			) VALUES (
				$1, $2, $11,
				(SELECT COALESCE(MAX(version), 0) + 1 FROM supplier_contracts WHERE company_id = $1 AND supplier_id = $2),
				'DRAFT', $3, $4, $5, $6, $7, $8, $9, $9, ARRAY[$9::bigint], $10, NOW(), NOW()
			)
			RETURNING id
		`, input.CompanyID, input.SupplierID, input.Currency, input.EffectiveFrom,
			input.EffectiveTo, input.PaymentTerms, input.Incoterms,
			input.RenewalNoticeDays, input.CreatedBy, input.Note, number).Scan(&id); err != nil {
			return err
		}
		for _, line := range input.PriceLines {
			line.ContractID = id
			if err := insertContractPriceLine(ctx, tx, input.CompanyID, line); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("failed to create contract: %w", err)
	}
	return id, nil
}

// GetContract retrieves a contract by ID
func (r *ContractRepository) GetContract(ctx context.Context, companyID, contractID int64) (*SupplierContract, error) {
	contract := &SupplierContract{}
	err := r.db.QueryRow(ctx, `
		SELECT id, company_id, supplier_id, version, status, currency,
		       effective_from, effective_to, payment_terms, incoterms,
		       renewal_notice_days, COALESCE(notice_for = effective_to, FALSE),
		       created_by, approved_by, approved_at, terminated_at, note,
		       created_at, updated_at
		FROM supplier_contracts
		WHERE id = $1 AND company_id = $2
	`, contractID, companyID).Scan(
		&contract.ID, &contract.CompanyID, &contract.SupplierID, &contract.Version,
		&contract.Status, &contract.Currency, &contract.EffectiveFrom, &contract.EffectiveTo,
		&contract.PaymentTerms, &contract.Incoterms, &contract.RenewalNoticeDays,
		&contract.ExpiryNotificationSent, &contract.CreatedBy, &contract.ApprovedBy,
		&contract.ApprovedAt, &contract.TerminatedAt, &contract.Note,
		&contract.CreatedAt, &contract.UpdatedAt,
	)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get contract: %w", err)
	}

	// Load price lines
	lines, err := r.GetContractPriceLines(ctx, contractID)
	if err != nil {
		return nil, err
	}
	contract.PriceLines = lines

	return contract, nil
}

// UpdateContractStatus changes a contract from the status that was read.
func (r *ContractRepository) UpdateContractStatus(ctx context.Context, companyID, contractID int64, from, to ContractStatus) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE supplier_contracts
		SET status = $4, updated_at = NOW()
		WHERE id = $1 AND company_id = $2 AND status = $3
	`, contractID, companyID, string(from), string(to))

	if err != nil {
		return fmt.Errorf("failed to update contract status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrInvalidState
	}
	return nil
}

// ListContracts returns company-scoped contract headers for the procurement
// workbench. Optional filters use zero/empty sentinels so callers do not have
// to build SQL and tenant isolation remains part of the repository contract.
func (r *ContractRepository) ListContracts(ctx context.Context, companyID, supplierID int64, status string, limit, offset int) ([]SupplierContract, error) {
	if companyID == 0 {
		return nil, fmt.Errorf("company ID is required")
	}
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := r.db.Query(ctx, `
		SELECT id, company_id, supplier_id, version, status, currency,
		       effective_from, effective_to, payment_terms, incoterms,
		       renewal_notice_days, COALESCE(notice_for = effective_to, FALSE),
		       created_by, approved_by, approved_at, terminated_at, note,
		       created_at, updated_at
		FROM supplier_contracts
		WHERE company_id = $1
		  AND ($2 = 0 OR supplier_id = $2)
		  AND ($3 = '' OR status = $3)
		ORDER BY supplier_id, version DESC
		LIMIT $4 OFFSET $5
	`, companyID, supplierID, status, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list contracts: %w", err)
	}
	defer rows.Close()

	contracts := make([]SupplierContract, 0)
	for rows.Next() {
		contract, err := scanSupplierContract(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan contract: %w", err)
		}
		contracts = append(contracts, contract)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate contracts: %w", err)
	}
	return contracts, nil
}

// ApproveContract transitions contract to ACTIVE status
func (r *ContractRepository) ApproveContract(ctx context.Context, companyID, contractID int64, approvedBy int64) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE supplier_contracts
		SET status = 'ACTIVE', approved_by = $2, approved_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND company_id = $3 AND status = 'APPROVAL'
	`, contractID, approvedBy, companyID)

	if err != nil {
		return fmt.Errorf("failed to approve contract: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrInvalidState
	}
	return nil
}

// TerminateContract transitions contract to TERMINATED status
func (r *ContractRepository) TerminateContract(ctx context.Context, companyID, contractID int64) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE supplier_contracts
		SET status = 'TERMINATED', terminated_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND company_id = $2 AND status = 'ACTIVE'
	`, contractID, companyID)

	if err != nil {
		return fmt.Errorf("failed to terminate contract: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrInvalidState
	}
	return nil
}

// GetContractPriceLines retrieves all price tiers for a contract
func (r *ContractRepository) GetContractPriceLines(ctx context.Context, contractID int64) ([]ContractPriceLine, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, contract_id, product_id, min_quantity, unit_price, tax_rate,
		       lead_time_days, moq
		FROM contract_price_lines
		WHERE contract_id = $1
		ORDER BY product_id, min_quantity
	`, contractID)

	if err != nil {
		return nil, fmt.Errorf("failed to get contract price lines: %w", err)
	}
	defer rows.Close()

	var lines []ContractPriceLine
	for rows.Next() {
		var line ContractPriceLine
		var minQtyStr, moqStr string
		var unitPriceStr, taxRateStr string

		err := rows.Scan(
			&line.ID, &line.ContractID, &line.ProductID, &minQtyStr, &unitPriceStr, &taxRateStr,
			&line.LeadTimeDays, &moqStr,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan price line: %w", err)
		}

		// Parse Money values from NUMERIC columns
		line.MinQuantity, _ = accountingmoney.Parse(minQtyStr, 4)
		line.UnitPrice, _ = accountingmoney.Parse(unitPriceStr, 4)
		line.TaxRate, _ = accountingmoney.Parse(taxRateStr, 2)
		line.MOQ, _ = accountingmoney.Parse(moqStr, 4)

		lines = append(lines, line)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating price lines: %w", err)
	}

	return lines, nil
}

// insertContractPriceLine only accepts products the contract's company can
// use: its own or the shared ones.
func insertContractPriceLine(ctx context.Context, tx pgx.Tx, companyID int64, line ContractPriceLineInput) error {
	tag, err := tx.Exec(ctx, `
		INSERT INTO contract_price_lines (
			contract_id, product_id, min_quantity, unit_price, tax_rate,
			lead_time_days, moq
		)
		SELECT c.id, p.id, $3, $4, $5, $6, $7
		FROM supplier_contracts c
		JOIN products p ON p.id = $2 AND (p.company_id = c.company_id OR p.company_id IS NULL)
		WHERE c.id = $1 AND c.company_id = $8
	`, line.ContractID, line.ProductID, line.MinQuantity.String(), line.UnitPrice.String(),
		line.TaxRate.String(), line.LeadTimeDays, line.MOQ.String(), companyID)
	if err != nil {
		return fmt.Errorf("failed to insert price line: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrContractReference
	}
	return nil
}

// CreateScorecard creates a new supplier scorecard
func (r *ContractRepository) CreateScorecard(ctx context.Context, input CreateScorecardInput) (int64, error) {
	var id int64
	reviewerScore := "0"
	if input.ReviewerAssessmentScore != nil {
		reviewerScore = input.ReviewerAssessmentScore.String()
	}
	err := r.db.QueryRow(ctx, `
		INSERT INTO supplier_scorecards (
			company_id, supplier_id, version, period_start, period_end,
			status, reviewer_assessment_score, note, created_by, created_at
		) VALUES ($1, $2, (
				SELECT COALESCE(MAX(version), 0) + 1
				FROM supplier_scorecards
				WHERE company_id = $1 AND supplier_id = $2
		), $3, $4, 'DRAFT', $5, $6, $7, NOW())
		RETURNING id
	`, input.CompanyID, input.SupplierID, input.PeriodStart, input.PeriodEnd, reviewerScore, input.Note, input.CreatedBy).Scan(&id)

	if err != nil {
		return 0, fmt.Errorf("failed to create scorecard: %w", err)
	}
	return id, nil
}

// GetScorecard retrieves a scorecard by ID
func (r *ContractRepository) GetScorecard(ctx context.Context, companyID, scorecardID int64) (*SupplierScorecard, error) {
	sc := &SupplierScorecard{}
	var deliveryScoreStr, qualityScoreStr, priceScoreStr, rfqScoreStr, reviewerScoreStr, overallScoreStr string

	err := r.db.QueryRow(ctx, `
		SELECT id, company_id, supplier_id, version, period_start, period_end, status,
		       COALESCE(delivery_otif_score, 0), delivery_otif_weight, delivery_otif_sample_size,
		       COALESCE(quality_score, 0), quality_weight, quality_sample_size,
		       COALESCE(price_adherence_score, 0), price_adherence_weight, price_adherence_sample_size,
		       COALESCE(rfq_responsiveness_score, 0), rfq_responsiveness_weight, rfq_responsiveness_sample_size,
		       COALESCE(reviewer_assessment_score, 0), reviewer_assessment_weight,
		       COALESCE(overall_score, 0), published_by, published_at, note, COALESCE(created_by, 0), created_at
		FROM supplier_scorecards
		WHERE id = $1 AND company_id = $2
	`, scorecardID, companyID).Scan(
		&sc.ID, &sc.CompanyID, &sc.SupplierID, &sc.Version, &sc.PeriodStart, &sc.PeriodEnd,
		&sc.Status, &deliveryScoreStr, &sc.DeliveryOTIFWeight, &sc.DeliveryOTIFSampleSize,
		&qualityScoreStr, &sc.QualityWeight, &sc.QualitySampleSize,
		&priceScoreStr, &sc.PriceAdherenceWeight, &sc.PriceAdherenceSampleSize,
		&rfqScoreStr, &sc.RFQResponsivenessWeight, &sc.RFQResponsivenessSampleSize,
		&reviewerScoreStr, &sc.ReviewerAssessmentWeight,
		&overallScoreStr, &sc.PublishedBy, &sc.PublishedAt, &sc.Note, &sc.CreatedBy, &sc.CreatedAt,
	)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get scorecard: %w", err)
	}

	sc.DeliveryOTIFScore, _ = accountingmoney.Parse(deliveryScoreStr, 2)
	sc.QualityScore, _ = accountingmoney.Parse(qualityScoreStr, 2)
	sc.PriceAdherenceScore, _ = accountingmoney.Parse(priceScoreStr, 2)
	sc.RFQResponsivenessScore, _ = accountingmoney.Parse(rfqScoreStr, 2)
	sc.ReviewerAssessmentScore, _ = accountingmoney.Parse(reviewerScoreStr, 2)
	sc.OverallScore, _ = accountingmoney.Parse(overallScoreStr, 2)

	return sc, nil
}

// PublishScorecard publishes a scorecard (immutable after publication)
func (r *ContractRepository) PublishScorecard(ctx context.Context, companyID, scorecardID int64, publishedBy int64) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE supplier_scorecards
		SET status = 'PUBLISHED', published_by = $2, published_at = NOW()
		WHERE id = $1 AND company_id = $3 AND status = 'DRAFT'
	`, scorecardID, publishedBy, companyID)

	if err != nil {
		return fmt.Errorf("failed to publish scorecard: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("scorecard %d was not found or is no longer a draft", scorecardID)
	}
	return nil
}

// CreatePOVariance records a purchase order variance exception
func (r *ContractRepository) CreatePOVariance(ctx context.Context, input CreatePOVarianceInput) (int64, error) {
	var id int64
	err := r.db.QueryRow(ctx, `
		INSERT INTO po_contract_variances (
			company_id, po_id, po_line_id, contract_id,
			variance_type, variance_percentage, variance_reason, note,
			created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), NOW())
		RETURNING id
	`, input.CompanyID, input.POID, input.POLineID, input.ContractID,
		string(input.VarianceType), input.VariancePercentage, input.VarianceReason, input.Note).Scan(&id)

	if err != nil {
		return 0, fmt.Errorf("failed to create po variance: %w", err)
	}
	return id, nil
}

// GetPOVariance retrieves a variance record by ID
func (r *ContractRepository) GetPOVariance(ctx context.Context, companyID, varianceID int64) (*POContractVariance, error) {
	variance := &POContractVariance{}
	var varianceTypeStr string
	var variancePctStr *string

	err := r.db.QueryRow(ctx, `
		SELECT id, company_id, po_id, po_line_id, contract_id,
		       variance_type, variance_percentage, variance_reason,
		       approval_status, approved_by, approved_at, note,
		       created_at, updated_at
		FROM po_contract_variances
		WHERE id = $1 AND company_id = $2
	`, varianceID, companyID).Scan(
		&variance.ID, &variance.CompanyID, &variance.POID, &variance.POLineID, &variance.ContractID,
		&varianceTypeStr, &variancePctStr, &variance.VarianceReason,
		&variance.ApprovalStatus, &variance.ApprovedBy, &variance.ApprovedAt, &variance.Note,
		&variance.CreatedAt, &variance.UpdatedAt,
	)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get po variance: %w", err)
	}

	variance.VarianceType = VarianceType(varianceTypeStr)
	if variancePctStr != nil {
		pct, _ := accountingmoney.Parse(*variancePctStr, 2)
		variance.VariancePercentage = &pct
	}

	return variance, nil
}

// ApprovePOVariance approves a variance exception
func (r *ContractRepository) ApprovePOVariance(ctx context.Context, companyID, varianceID int64, approvedBy int64) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE po_contract_variances
		SET approval_status = 'APPROVED', approved_by = $2, approved_at = NOW(),
		    updated_at = NOW()
		WHERE id = $1 AND company_id = $3
	`, varianceID, approvedBy, companyID)

	if err != nil {
		return fmt.Errorf("failed to approve variance: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListPendingPOVariances returns only unresolved, company-scoped variance
// exceptions. It is the read side used by the approval workbench.
func (r *ContractRepository) ListPendingPOVariances(ctx context.Context, companyID int64, limit, offset int) ([]POContractVariance, error) {
	if companyID == 0 {
		return nil, fmt.Errorf("company ID is required")
	}
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := r.db.Query(ctx, `
		SELECT id, company_id, po_id, po_line_id, contract_id,
		       variance_type, variance_percentage, variance_reason,
		       approval_status, approved_by, approved_at, note,
		       created_at, updated_at
		FROM po_contract_variances
		WHERE company_id = $1 AND approval_status = 'PENDING'
		ORDER BY created_at DESC, id DESC
		LIMIT $2 OFFSET $3
	`, companyID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list pending variances: %w", err)
	}
	defer rows.Close()

	variances := make([]POContractVariance, 0)
	for rows.Next() {
		variance, err := scanPOContractVariance(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan pending variance: %w", err)
		}
		variances = append(variances, variance)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate pending variances: %w", err)
	}
	return variances, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSupplierContract(row rowScanner) (SupplierContract, error) {
	var contract SupplierContract
	err := row.Scan(
		&contract.ID, &contract.CompanyID, &contract.SupplierID, &contract.Version,
		&contract.Status, &contract.Currency, &contract.EffectiveFrom, &contract.EffectiveTo,
		&contract.PaymentTerms, &contract.Incoterms, &contract.RenewalNoticeDays,
		&contract.ExpiryNotificationSent, &contract.CreatedBy, &contract.ApprovedBy,
		&contract.ApprovedAt, &contract.TerminatedAt, &contract.Note,
		&contract.CreatedAt, &contract.UpdatedAt,
	)
	return contract, err
}

func scanPOContractVariance(row rowScanner) (POContractVariance, error) {
	var variance POContractVariance
	var varianceType string
	var variancePercentage *string
	err := row.Scan(
		&variance.ID, &variance.CompanyID, &variance.POID, &variance.POLineID, &variance.ContractID,
		&varianceType, &variancePercentage, &variance.VarianceReason,
		&variance.ApprovalStatus, &variance.ApprovedBy, &variance.ApprovedAt, &variance.Note,
		&variance.CreatedAt, &variance.UpdatedAt,
	)
	if err != nil {
		return variance, err
	}
	variance.VarianceType = VarianceType(varianceType)
	if variancePercentage != nil {
		pct, err := accountingmoney.Parse(*variancePercentage, 2)
		if err != nil {
			return variance, fmt.Errorf("invalid variance percentage: %w", err)
		}
		variance.VariancePercentage = &pct
	}
	return variance, nil
}
