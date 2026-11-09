package qms

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repository persists QMS entities using sqlc-generated queries.
type Repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	// tx is set on the transaction-bound copy WithTx hands to its callback.
	tx pgx.Tx
}

// NewRepository constructs a QMS repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// WithTx runs fn in one transaction with a Repository bound to it: every
// repository method called on txRepo runs inside the transaction, which
// commits when fn returns nil and rolls back otherwise. Called on a
// transaction-bound Repository it reuses that transaction.
func (r *Repository) WithTx(ctx context.Context, fn func(txRepo *Repository) error) error {
	if r.tx != nil {
		return fn(r)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("qms: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(&Repository{pool: r.pool, queries: r.queries.WithTx(tx), tx: tx}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// QMS document series in document_sequences; the doc type is also the
// number prefix (<doc type>-<year>-<NNNNN>).
const (
	docTypeNCR       = "NCR"
	docTypeCAPA      = "CAPA"
	docTypeAudit     = "AUD"
	docTypeComplaint = "CMPL"
)

// insertWithNumber numbers a new row of the docType series for year from
// document_sequences and inserts it. The first number of a period starts
// after the highest existing suffix (maxSuffix), so legacy rows with gaps
// are not reused. When insert hits a unique violation (a legacy number the
// sequence does not know about) it takes the next sequence value and tries
// once more; a second collision is ErrNumberCollision.
//
// Every statement runs on r.queries, so on a transaction-bound Repository
// the sequence and insert share the caller's transaction. A failed insert
// aborts a transaction, so there each insert attempt runs in its own
// savepoint (insertAttempt): a unique violation rolls back to it and the
// retry takes the next sequence value in a second savepoint, leaving the
// outer transaction usable. On the pool each statement commits on its own.
func (r *Repository) insertWithNumber(ctx context.Context, companyID int64, docType string, year int,
	maxSuffix func(prefix string) (int64, error), insert func(number string) (int64, error)) (int64, error) {
	prefix := fmt.Sprintf("%s-%d-", docType, year)
	maxSeq, err := maxSuffix(prefix)
	if err != nil {
		return 0, fmt.Errorf("qms: read highest %s number: %w", docType, err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		seq, err := r.queries.NextQMSDocumentSequence(ctx, sqlc.NextQMSDocumentSequenceParams{
			CompanyID: companyID, DocType: docType, Period: strconv.Itoa(year), Start: maxSeq + 1,
		})
		if err != nil {
			return 0, fmt.Errorf("qms: next %s number: %w", docType, err)
		}
		number := fmt.Sprintf("%s%05d", prefix, seq)
		id, err := r.insertAttempt(ctx, func() (int64, error) { return insert(number) })
		if err == nil {
			return id, nil
		}
		if !isUniqueViolation(err) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("%w: %s series %s", ErrNumberCollision, docType, prefix)
}

// insertAttempt runs insert directly on the pool, or inside a savepoint
// (pgx nests a SAVEPOINT on a pgx.Tx) on a transaction-bound Repository: a
// failed insert rolls back to the savepoint only, so the caller's
// transaction stays usable for a retry.
func (r *Repository) insertAttempt(ctx context.Context, insert func() (int64, error)) (int64, error) {
	if r.tx == nil {
		return insert()
	}
	sp, err := r.tx.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("qms: savepoint: %w", err)
	}
	id, err := insert()
	if err != nil {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return 0, errors.Join(err, fmt.Errorf("qms: rollback to savepoint: %w", rbErr))
		}
		return 0, err
	}
	if err := sp.Commit(ctx); err != nil {
		return 0, fmt.Errorf("qms: release savepoint: %w", err)
	}
	return id, nil
}

// bindTx returns r bound to tx (r itself when it already is, or tx is nil).
func (r *Repository) bindTx(tx pgx.Tx) *Repository {
	if tx == nil || tx == r.tx {
		return r
	}
	return &Repository{pool: r.pool, queries: r.queries.WithTx(tx), tx: tx}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// insertNCRWithRetry numbers and inserts an NCR of req.CompanyID in the
// year's NCR series (insertWithNumber) inside tx and returns its id. Each
// insert attempt runs in a savepoint of tx, so a legacy-number collision is
// retried without aborting the caller's transaction (CreateNCR's own, or the
// inspection results transaction).
func (r *Repository) insertNCRWithRetry(ctx context.Context, tx pgx.Tx, req CreateNCRRequest, year int) (int64, error) {
	r = r.bindTx(tx)
	return r.insertWithNumber(ctx, req.CompanyID, docTypeNCR, year,
		func(prefix string) (int64, error) {
			return r.queries.MaxNCRNumberSuffix(ctx, sqlc.MaxNCRNumberSuffixParams{CompanyID: req.CompanyID, Prefix: prefix})
		},
		func(number string) (int64, error) {
			return r.queries.InsertNCR(ctx, sqlc.InsertNCRParams{
				CompanyID:          req.CompanyID,
				Number:             number,
				Title:              req.Title,
				Description:        pgtype.Text{String: req.Description, Valid: req.Description != ""},
				SourceType:         req.SourceType,
				SourceID:           int8Ptr(req.SourceID),
				SourceReference:    pgtype.Text{String: req.SourceReference, Valid: req.SourceReference != ""},
				Category:           req.Category,
				Severity:           req.Severity,
				Status:             string(NCRStatusOpen),
				DetectedBy:         req.DetectedBy,
				DetectedAt:         pgtype.Timestamptz{Time: time.Now(), Valid: true},
				DetectedLocation:   pgtype.Text{String: req.DetectedLocation, Valid: req.DetectedLocation != ""},
				ResponsiblePartyID: pgtype.Int8{Valid: false},
				AssignedTo:         pgtype.Int8{Int64: valueOrZero(req.AssignedTo), Valid: req.AssignedTo != nil},
				TargetClosureDate:  pgtype.Date{Valid: false},
				CreatedBy:          req.ActorID,
			})
		})
}

// =============================================================================
// NCRs
// =============================================================================

// InsertNCR inserts an NCR numbered in the year's NCR series
// (NCR-<year>-<NNNNN>).
// It runs in its own transaction (or the caller's, on a transaction-bound
// Repository).
func (r *Repository) InsertNCR(ctx context.Context, req CreateNCRRequest, year int) (NonConformanceReport, error) {
	var ncr NonConformanceReport
	err := r.WithTx(ctx, func(txRepo *Repository) error {
		id, err := txRepo.insertNCRWithRetry(ctx, txRepo.tx, req, year)
		if err != nil {
			return err
		}
		ncr, err = txRepo.GetNCR(ctx, id, req.CompanyID)
		return err
	})
	if err != nil {
		return NonConformanceReport{}, err
	}
	return ncr, nil
}

// GetNCR loads an NCR of companyID; ErrNCRNotFound when it does not exist or
// belongs to another company.
func (r *Repository) GetNCR(ctx context.Context, id, companyID int64) (NonConformanceReport, error) {
	if companyID <= 0 {
		return NonConformanceReport{}, ErrNCRNotFound
	}
	row, err := r.queries.GetNCR(ctx, sqlc.GetNCRParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NonConformanceReport{}, ErrNCRNotFound
		}
		return NonConformanceReport{}, err
	}
	return toNCR(row), nil
}

func (r *Repository) ListNCRs(ctx context.Context, filter ListNCRsFilter) ([]NonConformanceReport, error) {
	rows, err := r.queries.ListNCRs(ctx, sqlc.ListNCRsParams{
		CompanyID:  filter.CompanyID,
		SourceType: optText(filter.SourceType),
		Category:   optText(filter.Category),
		Severity:   optText(filter.Severity),
		Status:     optText(stringStatus(filter.Status)),
		AssignedTo: int8Ptr(filter.AssignedTo),
		DateFrom:   optTime(filter.DateFrom),
		DateTo:     optTime(filter.DateTo),
		RowLimit:   listLimit(filter.Limit),
		RowOffset:  int32(filter.Offset),
	})
	if err != nil {
		return nil, err
	}
	items := make([]NonConformanceReport, len(rows))
	for i, row := range rows {
		items[i] = toNCR(row)
	}
	return items, nil
}

func (r *Repository) UpdateNCR(ctx context.Context, id, companyID int64, req UpdateNCRRequest) (NonConformanceReport, error) {
	n, err := r.queries.UpdateNCR(ctx, sqlc.UpdateNCRParams{
		ID:                 id,
		CompanyID:          companyID,
		Title:              req.Title,
		Description:        pgtype.Text{String: req.Description, Valid: req.Description != ""},
		Category:           req.Category,
		Severity:           req.Severity,
		ResponsiblePartyID: pgtype.Int8{Int64: valueOrZero(req.ResponsiblePartyID), Valid: req.ResponsiblePartyID != nil},
		AssignedTo:         pgtype.Int8{Int64: valueOrZero(req.AssignedTo), Valid: req.AssignedTo != nil},
		TargetClosureDate:  pgtype.Date{Valid: false},
		RootCause:          pgtype.Text{String: req.RootCause, Valid: req.RootCause != ""},
		ContainmentAction:  pgtype.Text{String: req.ContainmentAction, Valid: req.ContainmentAction != ""},
	})
	if err != nil {
		return NonConformanceReport{}, err
	}
	if n == 0 {
		return NonConformanceReport{}, ErrNCRNotFound
	}
	return r.GetNCR(ctx, id, companyID)
}

// GetNCRForShare loads an NCR of companyID with FOR SHARE, so a concurrent
// status change waits for the caller's transaction; ErrNCRNotFound otherwise.
// Call it inside WithTx.
func (r *Repository) GetNCRForShare(ctx context.Context, id, companyID int64) (NonConformanceReport, error) {
	if companyID <= 0 {
		return NonConformanceReport{}, ErrNCRNotFound
	}
	row, err := r.queries.GetNCRForShare(ctx, sqlc.GetNCRForShareParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NonConformanceReport{}, ErrNCRNotFound
		}
		return NonConformanceReport{}, err
	}
	return toNCR(row), nil
}

// GetNCRForUpdate loads an NCR of companyID and locks its row; it must run
// inside WithTx. ErrNCRNotFound for a missing id or another company's NCR.
func (r *Repository) GetNCRForUpdate(ctx context.Context, id, companyID int64) (NonConformanceReport, error) {
	if companyID <= 0 {
		return NonConformanceReport{}, ErrNCRNotFound
	}
	row, err := r.queries.GetNCRForUpdate(ctx, sqlc.GetNCRForUpdateParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NonConformanceReport{}, ErrNCRNotFound
		}
		return NonConformanceReport{}, err
	}
	return toNCR(row), nil
}

// UpdateNCRStatus moves an NCR of companyID from `from` to `to` as a
// compare-and-set; ErrStatusChanged when it is no longer in `from`.
func (r *Repository) UpdateNCRStatus(ctx context.Context, id, companyID int64, from, to Status) (NonConformanceReport, error) {
	n, err := r.queries.QMSUpdateNCRStatus(ctx, sqlc.QMSUpdateNCRStatusParams{
		ID:         id,
		CompanyID:  companyID,
		FromStatus: string(from),
		ToStatus:   string(to),
	})
	if err != nil {
		return NonConformanceReport{}, err
	}
	if n == 0 {
		return NonConformanceReport{}, fmt.Errorf("%w: NCR %d is no longer %s", ErrStatusChanged, id, from)
	}
	return r.GetNCR(ctx, id, companyID)
}

func (r *Repository) InsertDisposition(ctx context.Context, req RecordDispositionRequest) (NCRDisposition, error) {
	id, err := r.queries.InsertNCRDisposition(ctx, sqlc.InsertNCRDispositionParams{
		NcrID:           req.NCRID,
		DispositionType: req.DispositionType,
		Description:     pgtype.Text{String: req.Description, Valid: req.Description != ""},
		ApprovedBy:      req.ApprovedBy,
		ApprovedAt:      pgtype.Timestamptz{Time: time.Now(), Valid: true},
	})
	if err != nil {
		return NCRDisposition{}, err
	}
	row, err := r.queries.GetNCRDisposition(ctx, sqlc.GetNCRDispositionParams{NcrID: req.NCRID, CompanyID: req.CompanyID})
	if err != nil {
		return NCRDisposition{}, err
	}
	return NCRDisposition{
		ID:              id,
		NCRID:           row.NcrID,
		DispositionType: row.DispositionType,
		Description:     row.Description.String,
		ApprovedBy:      row.ApprovedBy,
		ApprovedAt:      row.ApprovedAt.Time,
		CreatedAt:       row.CreatedAt.Time,
	}, nil
}

// =============================================================================
// CAPAs
// =============================================================================

// InsertCAPA inserts a CAPA numbered in the year's CAPA series
// (CAPA-<year>-<NNNNN>).
func (r *Repository) InsertCAPA(ctx context.Context, req CreateCAPARequest, year int) (CorrectiveAction, error) {
	id, err := r.insertWithNumber(ctx, req.CompanyID, docTypeCAPA, year,
		func(prefix string) (int64, error) {
			return r.queries.MaxCAPANumberSuffix(ctx, sqlc.MaxCAPANumberSuffixParams{CompanyID: req.CompanyID, Prefix: prefix})
		},
		func(number string) (int64, error) {
			return r.queries.InsertCAPA(ctx, sqlc.InsertCAPAParams{
				CompanyID:       req.CompanyID,
				Number:          number,
				Title:           req.Title,
				Description:     pgtype.Text{String: req.Description, Valid: req.Description != ""},
				SourceType:      req.SourceType,
				SourceID:        int8Ptr(req.SourceID),
				SourceReference: pgtype.Text{String: req.SourceReference, Valid: req.SourceReference != ""},
				Status:          string(CAPAStatusOpen),
				Priority:        req.Priority,
				OwnerID:         req.OwnerID,
				TeamMembers:     nil,
				RootCauseMethod: pgtype.Text{String: req.RootCauseMethod, Valid: req.RootCauseMethod != ""},
				TargetDate:      pgtype.Date{Valid: false},
				CreatedBy:       req.ActorID,
				NcrID:           int8Ptr(req.NCRID),
			})
		})
	if err != nil {
		return CorrectiveAction{}, err
	}
	return r.GetCAPA(ctx, id, req.CompanyID)
}

// CountOpenCAPAsForNCR counts the CAPAs of companyID linked to ncrID that
// are not yet EFFECTIVE or CLOSED.
func (r *Repository) CountOpenCAPAsForNCR(ctx context.Context, companyID, ncrID int64) (int64, error) {
	return r.queries.CountOpenCAPAsForNCR(ctx, sqlc.CountOpenCAPAsForNCRParams{CompanyID: companyID, NcrID: ncrID})
}

// ListCAPAsForNCR lists the CAPAs of companyID linked to ncrID, newest first.
func (r *Repository) ListCAPAsForNCR(ctx context.Context, companyID, ncrID int64) ([]CorrectiveAction, error) {
	rows, err := r.queries.ListCAPAsForNCR(ctx, sqlc.ListCAPAsForNCRParams{CompanyID: companyID, NcrID: ncrID})
	if err != nil {
		return nil, err
	}
	items := make([]CorrectiveAction, len(rows))
	for i, row := range rows {
		items[i] = toCAPA(row)
	}
	return items, nil
}

// GetCAPA loads a CAPA of companyID; ErrCAPANotFound otherwise.
func (r *Repository) GetCAPA(ctx context.Context, id, companyID int64) (CorrectiveAction, error) {
	if companyID <= 0 {
		return CorrectiveAction{}, ErrCAPANotFound
	}
	row, err := r.queries.GetCAPA(ctx, sqlc.GetCAPAParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CorrectiveAction{}, ErrCAPANotFound
		}
		return CorrectiveAction{}, err
	}
	return toCAPA(row), nil
}

func (r *Repository) ListCAPAs(ctx context.Context, filter ListCAPAsFilter) ([]CorrectiveAction, error) {
	rows, err := r.queries.ListCAPAs(ctx, sqlc.ListCAPAsParams{
		CompanyID:  filter.CompanyID,
		SourceType: optText(filter.SourceType),
		Status:     optText(stringStatus(filter.Status)),
		Priority:   optText(filter.Priority),
		OwnerID:    int8Ptr(filter.OwnerID),
		DateFrom:   optTime(filter.DateFrom),
		DateTo:     optTime(filter.DateTo),
		RowLimit:   listLimit(filter.Limit),
		RowOffset:  int32(filter.Offset),
	})
	if err != nil {
		return nil, err
	}
	items := make([]CorrectiveAction, len(rows))
	for i, row := range rows {
		items[i] = toCAPA(row)
	}
	return items, nil
}

// UpdateCAPAStatus moves a CAPA of companyID from `from` to `to` as a
// compare-and-set; ErrStatusChanged when it is no longer in `from`.
func (r *Repository) UpdateCAPAStatus(ctx context.Context, id, companyID int64, from, to Status) (CorrectiveAction, error) {
	n, err := r.queries.QMSUpdateCAPAStatus(ctx, sqlc.QMSUpdateCAPAStatusParams{
		ID:         id,
		CompanyID:  companyID,
		FromStatus: string(from),
		ToStatus:   string(to),
	})
	if err != nil {
		return CorrectiveAction{}, err
	}
	if n == 0 {
		return CorrectiveAction{}, fmt.Errorf("%w: CAPA %d is no longer %s", ErrStatusChanged, id, from)
	}
	return r.GetCAPA(ctx, id, companyID)
}

// VerifyCAPA moves a VERIFYING CAPA of companyID to EFFECTIVE with the
// verification result; ErrStatusChanged when it is no longer VERIFYING.
func (r *Repository) VerifyCAPA(ctx context.Context, id, companyID int64, result string) (CorrectiveAction, error) {
	n, err := r.queries.QMSVerifyCAPA(ctx, sqlc.QMSVerifyCAPAParams{
		ID:                 id,
		CompanyID:          companyID,
		VerificationResult: result,
	})
	if err != nil {
		return CorrectiveAction{}, err
	}
	if n == 0 {
		return CorrectiveAction{}, fmt.Errorf("%w: CAPA %d is no longer %s", ErrStatusChanged, id, CAPAStatusVerifying)
	}
	return r.GetCAPA(ctx, id, companyID)
}

// =============================================================================
// Audits
// =============================================================================

// InsertAudit inserts an audit numbered in the year's audit series
// (AUD-<year>-<NNNNN>).
func (r *Repository) InsertAudit(ctx context.Context, req CreateAuditRequest, year int) (Audit, error) {
	id, err := r.insertWithNumber(ctx, req.CompanyID, docTypeAudit, year,
		func(prefix string) (int64, error) {
			return r.queries.MaxAuditNumberSuffix(ctx, sqlc.MaxAuditNumberSuffixParams{CompanyID: req.CompanyID, Prefix: prefix})
		},
		func(number string) (int64, error) {
			return r.queries.InsertAudit(ctx, sqlc.InsertAuditParams{
				CompanyID:     req.CompanyID,
				Number:        number,
				Title:         req.Title,
				Description:   pgtype.Text{String: req.Description, Valid: req.Description != ""},
				AuditType:     req.AuditType,
				Status:        string(AuditStatusPlanned),
				Standard:      pgtype.Text{String: req.Standard, Valid: req.Standard != ""},
				Scope:         pgtype.Text{String: req.Scope, Valid: req.Scope != ""},
				LeadAuditorID: req.LeadAuditorID,
				AuditTeamIds:  nil,
				AuditeeID:     pgtype.Int8{Valid: false},
				PlannedStart:  pgtype.Date{Valid: false},
				PlannedEnd:    pgtype.Date{Valid: false},
				CreatedBy:     req.ActorID,
			})
		})
	if err != nil {
		return Audit{}, err
	}
	return r.GetAudit(ctx, id, req.CompanyID)
}

// GetAudit loads an audit of companyID; ErrAuditNotFound otherwise.
func (r *Repository) GetAudit(ctx context.Context, id, companyID int64) (Audit, error) {
	if companyID <= 0 {
		return Audit{}, ErrAuditNotFound
	}
	row, err := r.queries.GetAudit(ctx, sqlc.GetAuditParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Audit{}, ErrAuditNotFound
		}
		return Audit{}, err
	}
	return toAudit(row), nil
}

func (r *Repository) ListAudits(ctx context.Context, companyID int64, status *Status, auditType string, limit, offset int) ([]Audit, error) {
	rows, err := r.queries.ListAudits(ctx, sqlc.ListAuditsParams{
		CompanyID: companyID,
		Status:    optText(stringStatus(status)),
		AuditType: optText(auditType),
		RowLimit:  listLimit(limit),
		RowOffset: int32(offset),
	})
	if err != nil {
		return nil, err
	}
	items := make([]Audit, len(rows))
	for i, row := range rows {
		items[i] = toAudit(row)
	}
	return items, nil
}

func (r *Repository) InsertFinding(ctx context.Context, req CreateFindingRequest) (AuditFinding, error) {
	id, err := r.queries.InsertAuditFinding(ctx, sqlc.InsertAuditFindingParams{
		AuditID:         req.AuditID,
		FindingNumber:   pgtype.Text{Valid: false},
		Category:        req.Category,
		Clause:          pgtype.Text{String: req.Clause, Valid: req.Clause != ""},
		Description:     req.Description,
		Evidence:        pgtype.Text{String: req.Evidence, Valid: req.Evidence != ""},
		Requirement:     pgtype.Text{String: req.Requirement, Valid: req.Requirement != ""},
		RiskLevel:       req.RiskLevel,
		Status:          "OPEN",
		AssignedTo:      pgtype.Int8{Valid: false},
		ResponseDueDate: pgtype.Date{Valid: false},
	})
	if err != nil {
		return AuditFinding{}, err
	}
	return r.GetFinding(ctx, id, req.CompanyID)
}

// GetFinding loads a finding whose audit belongs to companyID;
// ErrFindingNotFound otherwise.
func (r *Repository) GetFinding(ctx context.Context, id, companyID int64) (AuditFinding, error) {
	if companyID <= 0 {
		return AuditFinding{}, ErrFindingNotFound
	}
	row, err := r.queries.GetAuditFinding(ctx, sqlc.GetAuditFindingParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AuditFinding{}, ErrFindingNotFound
		}
		return AuditFinding{}, err
	}
	return toFinding(row), nil
}

// GetFindings lists the findings of an audit of companyID (none for an audit
// of another company).
func (r *Repository) GetFindings(ctx context.Context, auditID, companyID int64) ([]AuditFinding, error) {
	rows, err := r.queries.ListAuditFindings(ctx, sqlc.ListAuditFindingsParams{AuditID: auditID, CompanyID: companyID})
	if err != nil {
		return nil, err
	}
	items := make([]AuditFinding, len(rows))
	for i, row := range rows {
		items[i] = toFinding(row)
	}
	return items, nil
}

func (r *Repository) UpdateFinding(ctx context.Context, id, companyID int64, req UpdateFindingRequest) (AuditFinding, error) {
	n, err := r.queries.UpdateAuditFinding(ctx, sqlc.UpdateAuditFindingParams{
		ID:              id,
		CompanyID:       companyID,
		Category:        req.Category,
		Description:     req.Description,
		Evidence:        pgtype.Text{String: req.Evidence, Valid: req.Evidence != ""},
		Requirement:     pgtype.Text{String: req.Requirement, Valid: req.Requirement != ""},
		RiskLevel:       req.RiskLevel,
		Status:          req.Status,
		Response:        pgtype.Text{String: req.Response, Valid: req.Response != ""},
		ResponseDueDate: pgtype.Date{Valid: false},
		AssignedTo:      pgtype.Int8{Valid: false},
		VerifiedBy:      pgtype.Int8{Valid: false},
		VerifiedAt:      pgtype.Timestamptz{Valid: false},
	})
	if err != nil {
		return AuditFinding{}, err
	}
	if n == 0 {
		return AuditFinding{}, ErrFindingNotFound
	}
	return r.GetFinding(ctx, id, companyID)
}

// =============================================================================
// Supplier Quality
// =============================================================================

func (r *Repository) InsertSupplierQuality(ctx context.Context, req CreateSupplierQualityRequest) (SupplierQuality, error) {
	id, err := r.queries.InsertSupplierQuality(ctx, sqlc.InsertSupplierQualityParams{
		CompanyID:     req.CompanyID,
		SupplierID:    req.SupplierID,
		Status:        string(req.Status),
		QualityRating: req.QualityRating,
		RiskLevel:     req.RiskLevel,
		ApprovedDate:  pgtype.Date{Valid: false},
		ExpiryDate:    pgtype.Date{Valid: false},
		LastAuditDate: pgtype.Date{Valid: false},
		NextAuditDate: pgtype.Date{Valid: false},
		Notes:         pgtype.Text{String: req.Notes, Valid: req.Notes != ""},
		CreatedBy:     req.ActorID,
	})
	if err != nil {
		return SupplierQuality{}, err
	}
	return r.GetSupplierQuality(ctx, id, req.CompanyID)
}

// GetSupplierQuality loads a supplier quality record of companyID;
// ErrSupplierQualityNotFound otherwise.
func (r *Repository) GetSupplierQuality(ctx context.Context, id, companyID int64) (SupplierQuality, error) {
	if companyID <= 0 {
		return SupplierQuality{}, ErrSupplierQualityNotFound
	}
	row, err := r.queries.GetSupplierQuality(ctx, sqlc.GetSupplierQualityParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SupplierQuality{}, ErrSupplierQualityNotFound
		}
		return SupplierQuality{}, err
	}
	return toSupplierQuality(row), nil
}

func (r *Repository) ListSupplierQuality(ctx context.Context, companyID int64, status *Status, limit, offset int) ([]SupplierQuality, error) {
	rows, err := r.queries.ListSupplierQuality(ctx, sqlc.ListSupplierQualityParams{
		CompanyID: companyID,
		Status:    optText(stringStatus(status)),
		RowLimit:  listLimit(limit),
		RowOffset: int32(offset),
	})
	if err != nil {
		return nil, err
	}
	items := make([]SupplierQuality, len(rows))
	for i, row := range rows {
		items[i] = toSupplierQuality(row)
	}
	return items, nil
}

func (r *Repository) InsertSupplierAudit(ctx context.Context, req CreateSupplierAuditRequest) (SupplierAudit, error) {
	id, err := r.queries.InsertSupplierAudit(ctx, sqlc.InsertSupplierAuditParams{
		CompanyID:     req.CompanyID,
		SupplierID:    req.SupplierID,
		AuditNumber:   pgtype.Text{Valid: false},
		AuditType:     req.AuditType,
		Status:        string(AuditStatusPlanned),
		Standard:      pgtype.Text{String: req.Standard, Valid: req.Standard != ""},
		PlannedDate:   pgtype.Date{Valid: false},
		ActualDate:    pgtype.Date{Valid: false},
		Score:         0,
		LeadAuditorID: req.LeadAuditorID,
		ReportNumber:  pgtype.Text{Valid: false},
		CreatedBy:     req.ActorID,
	})
	if err != nil {
		return SupplierAudit{}, err
	}
	row, err := r.queries.GetSupplierAudit(ctx, sqlc.GetSupplierAuditParams{ID: id, CompanyID: req.CompanyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SupplierAudit{}, ErrSupplierAuditNotFound
		}
		return SupplierAudit{}, err
	}
	return SupplierAudit{
		ID:            row.ID,
		CompanyID:     row.CompanyID,
		SupplierID:    row.SupplierID,
		AuditType:     row.AuditType,
		Status:        Status(row.Status),
		Standard:      row.Standard.String,
		LeadAuditorID: row.LeadAuditorID,
		CreatedAt:     row.CreatedAt.Time,
	}, nil
}

// SupplierVisibleToCompany reports whether the supplier exists and is either
// shared (no company) or owned by companyID.
func (r *Repository) SupplierVisibleToCompany(ctx context.Context, supplierID, companyID int64) (bool, error) {
	if supplierID <= 0 || companyID <= 0 {
		return false, nil
	}
	return r.queries.SupplierVisibleToCompany(ctx, sqlc.SupplierVisibleToCompanyParams{
		ID:        supplierID,
		CompanyID: pgtype.Int8{Int64: companyID, Valid: true},
	})
}

// ProductVisibleToCompany reports whether the product exists and is either
// shared (no company) or owned by companyID.
// WarehouseInCompany reports whether the warehouse belongs to companyID
// through its branch (warehouses has no company_id).
func (r *Repository) WarehouseInCompany(ctx context.Context, warehouseID, companyID int64) (bool, error) {
	if warehouseID <= 0 || companyID <= 0 {
		return false, nil
	}
	return r.queries.WarehouseInCompany(ctx, sqlc.WarehouseInCompanyParams{WarehouseID: warehouseID, CompanyID: companyID})
}

// LotInCompany returns the product and warehouse of a lot whose warehouse
// belongs to companyID; found is false otherwise.
func (r *Repository) LotInCompany(ctx context.Context, lotID, companyID int64) (productID, warehouseID int64, found bool, err error) {
	if lotID <= 0 || companyID <= 0 {
		return 0, 0, false, nil
	}
	row, err := r.queries.GetLotForHold(ctx, sqlc.GetLotForHoldParams{LotID: lotID, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	return row.ProductID, row.WarehouseID, true, nil
}

func (r *Repository) ProductVisibleToCompany(ctx context.Context, productID, companyID int64) (bool, error) {
	if productID <= 0 || companyID <= 0 {
		return false, nil
	}
	return r.queries.ProductVisibleToCompany(ctx, sqlc.ProductVisibleToCompanyParams{
		ID:        productID,
		CompanyID: pgtype.Int8{Int64: companyID, Valid: true},
	})
}

// =============================================================================
// Quality Objectives
// =============================================================================

func (r *Repository) InsertQualityObjective(ctx context.Context, req CreateQualityObjectiveRequest) (QualityObjective, error) {
	id, err := r.queries.InsertQualityObjective(ctx, sqlc.InsertQualityObjectiveParams{
		CompanyID:   req.CompanyID,
		Name:        req.Name,
		Description: pgtype.Text{String: req.Description, Valid: req.Description != ""},
		MetricType:  req.MetricType,
		TargetValue: req.TargetValue,
		Unit:        pgtype.Text{String: req.Unit, Valid: req.Unit != ""},
		Frequency:   req.Frequency,
		OwnerID:     req.OwnerID,
		Status:      "ACTIVE",
		StartDate:   pgtype.Date{Time: req.StartDate, Valid: true},
		EndDate:     pgtype.Date{Valid: false},
	})
	if err != nil {
		return QualityObjective{}, err
	}
	return r.GetQualityObjective(ctx, id, req.CompanyID)
}

// GetQualityObjective loads a quality objective of companyID;
// ErrQualityObjectiveNotFound otherwise.
func (r *Repository) GetQualityObjective(ctx context.Context, id, companyID int64) (QualityObjective, error) {
	if companyID <= 0 {
		return QualityObjective{}, ErrQualityObjectiveNotFound
	}
	row, err := r.queries.GetQualityObjective(ctx, sqlc.GetQualityObjectiveParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return QualityObjective{}, ErrQualityObjectiveNotFound
		}
		return QualityObjective{}, err
	}
	return toQualityObjective(row), nil
}

func (r *Repository) InsertMeasurement(ctx context.Context, req RecordMeasurementRequest) (QualityObjectiveMeasurement, error) {
	id, err := r.queries.InsertQualityObjectiveMeasurement(ctx, sqlc.InsertQualityObjectiveMeasurementParams{
		ObjectiveID:     req.ObjectiveID,
		Value:           req.Value,
		MeasurementDate: pgtype.Date{Time: req.MeasurementDate, Valid: true},
		Notes:           pgtype.Text{String: req.Notes, Valid: req.Notes != ""},
		RecordedBy:      req.RecordedBy,
	})
	if err != nil {
		return QualityObjectiveMeasurement{}, err
	}
	row, err := r.queries.GetQualityObjectiveMeasurement(ctx, sqlc.GetQualityObjectiveMeasurementParams{ID: id, CompanyID: req.CompanyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return QualityObjectiveMeasurement{}, ErrMeasurementNotFound
		}
		return QualityObjectiveMeasurement{}, err
	}
	return QualityObjectiveMeasurement{
		ID:              row.ID,
		ObjectiveID:     row.ObjectiveID,
		Value:           row.Value,
		MeasurementDate: row.MeasurementDate.Time,
		Notes:           row.Notes.String,
		RecordedBy:      row.RecordedBy,
		CreatedAt:       row.CreatedAt.Time,
	}, nil
}

// GetMeasurements lists measurements of an objective of companyID (none for
// an objective of another company).
func (r *Repository) GetMeasurements(ctx context.Context, objectiveID, companyID int64, limit int) ([]QualityObjectiveMeasurement, error) {
	rows, err := r.queries.ListQualityObjectiveMeasurements(ctx, sqlc.ListQualityObjectiveMeasurementsParams{
		ObjectiveID: objectiveID,
		Limit:       int32(limit),
		CompanyID:   companyID,
	})
	if err != nil {
		return nil, err
	}
	items := make([]QualityObjectiveMeasurement, len(rows))
	for i, row := range rows {
		items[i] = QualityObjectiveMeasurement{
			ID:              row.ID,
			ObjectiveID:     row.ObjectiveID,
			Value:           row.Value,
			MeasurementDate: row.MeasurementDate.Time,
			Notes:           row.Notes.String,
			RecordedBy:      row.RecordedBy,
			CreatedAt:       row.CreatedAt.Time,
		}
	}
	return items, nil
}

// =============================================================================
// Mappers
// =============================================================================

func toNCR(row sqlc.Ncr) NonConformanceReport {
	return NonConformanceReport{
		ID:                row.ID,
		CompanyID:         row.CompanyID,
		Number:            row.Number,
		Title:             row.Title,
		Description:       row.Description.String,
		SourceType:        row.SourceType,
		SourceID:          int64Ptr(row.SourceID),
		SourceReference:   row.SourceReference.String,
		Category:          row.Category,
		Severity:          row.Severity,
		Status:            Status(row.Status),
		DetectedBy:        row.DetectedBy,
		DetectedAt:        row.DetectedAt.Time,
		DetectedLocation:  row.DetectedLocation.String,
		RootCause:         row.RootCause.String,
		ContainmentAction: row.ContainmentAction.String,
		CreatedBy:         row.CreatedBy,
		CreatedAt:         row.CreatedAt.Time,
		UpdatedAt:         row.UpdatedAt.Time,
	}
}

func toCAPA(row sqlc.Capa) CorrectiveAction {
	return CorrectiveAction{
		ID:                 row.ID,
		CompanyID:          row.CompanyID,
		Number:             row.Number,
		Title:              row.Title,
		Description:        row.Description.String,
		SourceType:         row.SourceType,
		SourceID:           int64Ptr(row.SourceID),
		SourceReference:    row.SourceReference.String,
		NCRID:              int64Ptr(row.NcrID),
		Status:             Status(row.Status),
		Priority:           row.Priority,
		OwnerID:            row.OwnerID,
		RootCause:          row.RootCause.String,
		RootCauseMethod:    row.RootCauseMethod.String,
		CorrectiveAction:   row.CorrectiveAction.String,
		PreventiveAction:   row.PreventiveAction.String,
		VerificationMethod: row.VerificationMethod.String,
		VerificationResult: row.VerificationResult.String,
		EffectivenessCheck: row.EffectivenessCheck.String,
		CreatedBy:          row.CreatedBy,
		CreatedAt:          row.CreatedAt.Time,
		UpdatedAt:          row.UpdatedAt.Time,
	}
}

func toAudit(row sqlc.Audit) Audit {
	return Audit{
		ID:            row.ID,
		CompanyID:     row.CompanyID,
		Number:        row.Number,
		Title:         row.Title,
		Description:   row.Description.String,
		AuditType:     row.AuditType,
		Status:        Status(row.Status),
		Standard:      row.Standard.String,
		Scope:         row.Scope.String,
		LeadAuditorID: row.LeadAuditorID,
		CreatedBy:     row.CreatedBy,
		CreatedAt:     row.CreatedAt.Time,
		UpdatedAt:     row.UpdatedAt.Time,
	}
}

func toFinding(row sqlc.AuditFinding) AuditFinding {
	return AuditFinding{
		ID:          row.ID,
		AuditID:     row.AuditID,
		Category:    row.Category,
		Clause:      row.Clause.String,
		Description: row.Description,
		Evidence:    row.Evidence.String,
		Requirement: row.Requirement.String,
		RiskLevel:   row.RiskLevel,
		Status:      Status(row.Status),
		Response:    row.Response.String,
		CreatedAt:   row.CreatedAt.Time,
		UpdatedAt:   row.UpdatedAt.Time,
	}
}

func toSupplierQuality(row sqlc.SupplierQuality) SupplierQuality {
	return SupplierQuality{
		ID:            row.ID,
		CompanyID:     row.CompanyID,
		SupplierID:    row.SupplierID,
		Status:        Status(row.Status),
		QualityRating: row.QualityRating,
		RiskLevel:     row.RiskLevel,
		Notes:         row.Notes.String,
		CreatedBy:     row.CreatedBy,
		CreatedAt:     row.CreatedAt.Time,
		UpdatedAt:     row.UpdatedAt.Time,
	}
}

func toQualityObjective(row sqlc.QualityObjective) QualityObjective {
	return QualityObjective{
		ID:           row.ID,
		CompanyID:    row.CompanyID,
		Name:         row.Name,
		Description:  row.Description.String,
		MetricType:   row.MetricType,
		TargetValue:  row.TargetValue,
		CurrentValue: row.CurrentValue,
		Unit:         row.Unit.String,
		Frequency:    row.Frequency,
		OwnerID:      row.OwnerID,
		Status:       row.Status,
		CreatedAt:    row.CreatedAt.Time,
		UpdatedAt:    row.UpdatedAt.Time,
	}
}

// =============================================================================
// Helpers
// =============================================================================

func valueOrZero(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// int8Ptr maps an optional id onto a nullable column value.
func int8Ptr(v *int64) pgtype.Int8 {
	if v == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *v, Valid: true}
}

// int64Ptr maps a nullable column value onto an optional id.
func int64Ptr(v pgtype.Int8) *int64 {
	if !v.Valid {
		return nil
	}
	id := v.Int64
	return &id
}

func valueOrZeroTime(v *time.Time) time.Time {
	if v == nil {
		return time.Time{}
	}
	return *v
}

// optText maps a list filter onto a nullable query argument: "" (after
// trimming) is NULL, which the list queries read as "any".
func optText(v string) pgtype.Text {
	v = strings.TrimSpace(v)
	return pgtype.Text{String: v, Valid: v != ""}
}

// optTime maps an optional time filter onto a nullable query argument.
func optTime(v *time.Time) pgtype.Timestamptz {
	if v == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *v, Valid: true}
}

// defaultListLimit is the page size of a list call that passes no limit.
const defaultListLimit = 50

// listLimit returns limit, or defaultListLimit when it is not positive (a
// LIMIT 0 would return no rows).
func listLimit(limit int) int32 {
	if limit <= 0 {
		return defaultListLimit
	}
	return int32(limit)
}

func stringStatus(v *Status) string {
	if v == nil {
		return ""
	}
	return string(*v)
}

// =============================================================================
// Inspections
// =============================================================================

func (r *Repository) InsertInspection(ctx context.Context, req CreateInspectionRequest) (Inspection, error) {
	id, err := r.queries.InsertQMSInspection(ctx, sqlc.InsertQMSInspectionParams{
		CompanyID:       req.CompanyID,
		Name:            req.Name,
		Description:     pgtype.Text{String: req.Description, Valid: req.Description != ""},
		ReferenceModule: pgtype.Text{String: req.ReferenceModule, Valid: req.ReferenceModule != ""},
		ReferenceID:     pgtype.Int8{Int64: valueOrZero(req.ReferenceID), Valid: req.ReferenceID != nil},
		Status:          "PLANNED",
		InspectorID:     pgtype.Int8{Int64: valueOrZero(req.InspectorID), Valid: req.InspectorID != nil},
		ScheduledAt:     pgtype.Timestamptz{Time: valueOrZeroTime(req.ScheduledAt), Valid: req.ScheduledAt != nil},
		StartedAt:       pgtype.Timestamptz{Valid: false},
		CreatedBy:       req.ActorID,
	})
	if err != nil {
		return Inspection{}, err
	}
	return r.GetInspection(ctx, id, req.CompanyID)
}

// GetInspection loads an inspection of companyID; ErrInspectionNotFound
// otherwise.
func (r *Repository) GetInspection(ctx context.Context, id, companyID int64) (Inspection, error) {
	if companyID <= 0 {
		return Inspection{}, ErrInspectionNotFound
	}
	row, err := r.queries.GetQMSInspection(ctx, sqlc.GetQMSInspectionParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Inspection{}, ErrInspectionNotFound
		}
		return Inspection{}, err
	}
	return toInspection(row), nil
}

func (r *Repository) ListInspections(ctx context.Context, companyID int64, status, refModule string, limit, offset int32) ([]Inspection, error) {
	rows, err := r.queries.ListQMSInspections(ctx, sqlc.ListQMSInspectionsParams{
		CompanyID:       companyID,
		Status:          optText(status),
		ReferenceModule: optText(refModule),
		RowLimit:        listLimit(int(limit)),
		RowOffset:       offset,
	})
	if err != nil {
		return nil, err
	}
	items := make([]Inspection, len(rows))
	for i, row := range rows {
		items[i] = toInspectionFromList(row)
	}
	return items, nil
}

// GetInspectionForUpdate loads and locks an inspection of companyID inside
// the repository's transaction; ErrInspectionNotFound otherwise.
func (r *Repository) GetInspectionForUpdate(ctx context.Context, id, companyID int64) (Inspection, error) {
	if companyID <= 0 {
		return Inspection{}, ErrInspectionNotFound
	}
	row, err := r.queries.GetQMSInspectionForUpdate(ctx, sqlc.GetQMSInspectionForUpdateParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Inspection{}, ErrInspectionNotFound
		}
		return Inspection{}, err
	}
	return toInspection(sqlc.GetQMSInspectionRow(row)), nil
}

// InsertInspectionResult inserts one result row of an inspection of
// companyID and returns its id.
func (r *Repository) InsertInspectionResult(ctx context.Context, companyID, inspectionID, actorID int64, in InspectionResultInput) (int64, error) {
	text := func(v string) pgtype.Text {
		v = strings.TrimSpace(v)
		return pgtype.Text{String: v, Valid: v != ""}
	}
	id, err := r.queries.InsertQMSInspectionResult(ctx, sqlc.InsertQMSInspectionResultParams{
		CompanyID:          companyID,
		InspectionID:       inspectionID,
		CharacteristicName: strings.TrimSpace(in.CharacteristicName),
		ExpectedValue:      text(in.ExpectedValue),
		ActualValue:        text(in.ActualValue),
		IsConforming:       in.IsConforming,
		Notes:              text(in.Notes),
		CreatedBy:          actorID,
	})
	if err != nil {
		return 0, fmt.Errorf("qms: insert inspection result: %w", err)
	}
	return id, nil
}

// ListInspectionResults lists the results of an inspection of companyID in
// recording order.
func (r *Repository) ListInspectionResults(ctx context.Context, inspectionID, companyID int64) ([]InspectionResult, error) {
	rows, err := r.queries.ListQMSInspectionResults(ctx, sqlc.ListQMSInspectionResultsParams{InspectionID: inspectionID, CompanyID: companyID})
	if err != nil {
		return nil, fmt.Errorf("qms: list inspection results: %w", err)
	}
	items := make([]InspectionResult, len(rows))
	for i, row := range rows {
		items[i] = InspectionResult{
			ID:                 row.ID,
			CompanyID:          row.CompanyID,
			InspectionID:       row.InspectionID,
			CharacteristicName: row.CharacteristicName,
			ExpectedValue:      row.ExpectedValue.String,
			ActualValue:        row.ActualValue.String,
			IsConforming:       row.IsConforming,
			Notes:              row.Notes.String,
			CreatedBy:          row.CreatedBy,
			CreatedAt:          row.CreatedAt.Time,
		}
	}
	return items, nil
}

// CompleteInspection moves an open (PLANNED/IN_PROGRESS) inspection of
// companyID to status; ErrInspectionNotOpen when no row changed.
func (r *Repository) CompleteInspection(ctx context.Context, id, companyID int64, status string, completedAt *time.Time, actorID int64) error {
	n, err := r.queries.CompleteQMSInspection(ctx, sqlc.CompleteQMSInspectionParams{
		Status:      status,
		CompletedAt: pgtype.Timestamptz{Time: valueOrZeroTime(completedAt), Valid: completedAt != nil},
		UpdatedBy:   actorID,
		ID:          id,
		CompanyID:   companyID,
	})
	if err != nil {
		return fmt.Errorf("qms: complete inspection: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: inspection %d", ErrInspectionNotOpen, id)
	}
	return nil
}

func (r *Repository) UpdateInspectionStatus(ctx context.Context, id, companyID int64, status string, startedAt, completedAt *time.Time) error {
	n, err := r.queries.UpdateQMSInspectionStatus(ctx, sqlc.UpdateQMSInspectionStatusParams{
		ID:          id,
		Status:      status,
		StartedAt:   pgtype.Timestamptz{Time: valueOrZeroTime(startedAt), Valid: startedAt != nil},
		CompletedAt: pgtype.Timestamptz{Time: valueOrZeroTime(completedAt), Valid: completedAt != nil},
		CompanyID:   companyID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrInspectionNotFound
	}
	return nil
}

// =============================================================================
// Customer Complaints
// =============================================================================

// InsertComplaint inserts a customer complaint numbered in the year's
// complaint series (CMPL-<year>-<NNNNN>).
func (r *Repository) InsertComplaint(ctx context.Context, req CreateComplaintRequest, year int) (CustomerComplaint, error) {
	id, err := r.insertWithNumber(ctx, req.CompanyID, docTypeComplaint, year,
		func(prefix string) (int64, error) {
			return r.queries.MaxComplaintNumberSuffix(ctx, sqlc.MaxComplaintNumberSuffixParams{CompanyID: req.CompanyID, Prefix: prefix})
		},
		func(number string) (int64, error) {
			return r.queries.InsertCustomerComplaint(ctx, sqlc.InsertCustomerComplaintParams{
				CompanyID:       req.CompanyID,
				ComplaintNumber: number,
				CustomerID:      req.CustomerID,
				Title:           req.Title,
				Description:     req.Description,
				Status:          "RECEIVED",
				Severity:        req.Severity,
				AssignedTo:      pgtype.Int8{Int64: valueOrZero(req.AssignedTo), Valid: req.AssignedTo != nil},
				ReceivedAt:      pgtype.Timestamptz{Time: time.Now(), Valid: true},
				CreatedBy:       req.ActorID,
			})
		})
	if err != nil {
		return CustomerComplaint{}, err
	}
	return r.GetComplaint(ctx, id, req.CompanyID)
}

// GetComplaint loads a complaint of companyID; ErrComplaintNotFound otherwise.
func (r *Repository) GetComplaint(ctx context.Context, id, companyID int64) (CustomerComplaint, error) {
	if companyID <= 0 {
		return CustomerComplaint{}, ErrComplaintNotFound
	}
	row, err := r.queries.GetCustomerComplaint(ctx, sqlc.GetCustomerComplaintParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerComplaint{}, ErrComplaintNotFound
		}
		return CustomerComplaint{}, err
	}
	return toComplaint(row), nil
}

func (r *Repository) ListComplaints(ctx context.Context, companyID int64, status, severity string, customerID *int64, limit, offset int32) ([]CustomerComplaint, error) {
	rows, err := r.queries.ListCustomerComplaints(ctx, sqlc.ListCustomerComplaintsParams{
		CompanyID:  companyID,
		Status:     optText(status),
		Severity:   optText(severity),
		CustomerID: int8Ptr(customerID),
		RowLimit:   listLimit(int(limit)),
		RowOffset:  offset,
	})
	if err != nil {
		return nil, err
	}

	items := make([]CustomerComplaint, len(rows))
	for i, row := range rows {
		items[i] = toComplaintFromList(row)
	}
	return items, nil
}

func (r *Repository) UpdateComplaintStatus(ctx context.Context, id, companyID int64, status string, closedAt *time.Time) error {
	var closed pgtype.Timestamptz
	if closedAt != nil {
		closed = pgtype.Timestamptz{Time: *closedAt, Valid: true}
	}
	n, err := r.queries.UpdateCustomerComplaintStatus(ctx, sqlc.UpdateCustomerComplaintStatusParams{
		ID:        id,
		Status:    status,
		ClosedAt:  closed,
		CompanyID: companyID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrComplaintNotFound
	}
	return nil
}

// =============================================================================
// Holds & Plans
// =============================================================================

func (r *Repository) InsertQualityHold(ctx context.Context, req CreateQualityHoldRequest) (int64, error) {
	return r.queries.InsertQMSHold(ctx, sqlc.InsertQMSHoldParams{
		CompanyID:       req.CompanyID,
		ReferenceModule: req.ReferenceModule,
		ReferenceID:     req.ReferenceID,
		Reason:          req.Reason,
		CreatedBy:       req.ActorID,
		ProductID:       optInt8(req.ProductID),
		WarehouseID:     optInt8(req.WarehouseID),
		LotID:           optInt8(req.LotID),
	})
}

// optInt8 converts an optional id to a nullable column value.
func optInt8(v *int64) pgtype.Int8 {
	if v == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *v, Valid: true}
}

// holdQueries runs on tx when it is set (the caller's stock transaction) and
// on the repository's own queries otherwise.
func (r *Repository) holdQueries(tx pgx.Tx) *sqlc.Queries {
	if tx != nil {
		return sqlc.New(tx)
	}
	return r.queries
}

// ActiveHoldForProduct returns the oldest ACTIVE hold blocking an outbound
// move of productID from warehouseID (lotID 0 = any lot), or (0, "", nil).
func (r *Repository) ActiveHoldForProduct(ctx context.Context, tx pgx.Tx, productID, warehouseID, lotID int64) (int64, string, error) {
	row, err := r.holdQueries(tx).ActiveQMSHoldForProduct(ctx, sqlc.ActiveQMSHoldForProductParams{
		WarehouseID: warehouseID,
		ProductID:   productID,
		LotID:       lotID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("qms: active hold for product: %w", err)
	}
	return row.ID, row.Reason, nil
}

// ActiveHoldForReference returns the oldest ACTIVE hold on (module,
// referenceID) in companyID, or (0, "", nil).
func (r *Repository) ActiveHoldForReference(ctx context.Context, tx pgx.Tx, companyID int64, module string, referenceID int64) (int64, string, error) {
	row, err := r.holdQueries(tx).ActiveQMSHoldForReference(ctx, sqlc.ActiveQMSHoldForReferenceParams{
		CompanyID:       companyID,
		ReferenceModule: module,
		ReferenceID:     referenceID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("qms: active hold for reference: %w", err)
	}
	return row.ID, row.Reason, nil
}

// ListQualityHolds lists the company's holds, newest first. module ("" = any)
// and referenceID (nil = any) filter.
func (r *Repository) ListQualityHolds(ctx context.Context, companyID int64, module string, referenceID *int64, limit int32) ([]QualityHold, error) {
	params := sqlc.ListQMSHoldsParams{CompanyID: companyID, RowLimit: limit}
	if module != "" {
		params.ReferenceModule = pgtype.Text{String: module, Valid: true}
	}
	if referenceID != nil {
		params.ReferenceID = pgtype.Int8{Int64: *referenceID, Valid: true}
	}
	rows, err := r.queries.ListQMSHolds(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("qms: list holds: %w", err)
	}
	items := make([]QualityHold, len(rows))
	for i, row := range rows {
		hold := QualityHold{
			ID:              row.ID,
			CompanyID:       row.CompanyID,
			ReferenceModule: row.ReferenceModule,
			ReferenceID:     row.ReferenceID,
			Reason:          row.Reason,
			Status:          row.Status,
			CreatedBy:       row.CreatedBy,
			CreatedAt:       row.CreatedAt.Time,
		}
		if row.ReleasedBy.Valid {
			v := row.ReleasedBy.Int64
			hold.ReleasedBy = &v
		}
		if row.ReleasedAt.Valid {
			v := row.ReleasedAt.Time
			hold.ReleasedAt = &v
		}
		items[i] = hold
	}
	return items, nil
}

// ReleaseQualityHold releases an ACTIVE hold of the company. ErrHoldNotFound
// when no row changed (unknown id, another company's hold, already released).
func (r *Repository) ReleaseQualityHold(ctx context.Context, id, companyID, actorID int64) error {
	n, err := r.queries.ReleaseQMSHold(ctx, sqlc.ReleaseQMSHoldParams{
		ID:         id,
		CompanyID:  companyID,
		ReleasedBy: pgtype.Int8{Int64: actorID, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("qms: release hold: %w", err)
	}
	if n == 0 {
		return ErrHoldNotFound
	}
	return nil
}

// =============================================================================
// Converters
// =============================================================================

func toInspection(row sqlc.GetQMSInspectionRow) Inspection {
	return Inspection{
		ID:              row.ID,
		CompanyID:       row.CompanyID,
		Name:            row.Name,
		Description:     row.Description.String,
		ReferenceModule: row.ReferenceModule.String,
		ReferenceID: func() *int64 {
			if row.ReferenceID.Valid {
				return &row.ReferenceID.Int64
			} else {
				return nil
			}
		}(),
		Status: row.Status,
		InspectorID: func() *int64 {
			if row.InspectorID.Valid {
				return &row.InspectorID.Int64
			} else {
				return nil
			}
		}(),
		ScheduledAt: func() *time.Time {
			if row.ScheduledAt.Valid {
				return &row.ScheduledAt.Time
			} else {
				return nil
			}
		}(),
		StartedAt: func() *time.Time {
			if row.StartedAt.Valid {
				return &row.StartedAt.Time
			} else {
				return nil
			}
		}(),
		CompletedAt: func() *time.Time {
			if row.CompletedAt.Valid {
				return &row.CompletedAt.Time
			} else {
				return nil
			}
		}(),
		CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
	}
}

func toInspectionFromList(row sqlc.ListQMSInspectionsRow) Inspection {
	return Inspection{
		ID:              row.ID,
		CompanyID:       row.CompanyID,
		Name:            row.Name,
		Description:     row.Description.String,
		ReferenceModule: row.ReferenceModule.String,
		ReferenceID: func() *int64 {
			if row.ReferenceID.Valid {
				return &row.ReferenceID.Int64
			} else {
				return nil
			}
		}(),
		Status: row.Status,
		InspectorID: func() *int64 {
			if row.InspectorID.Valid {
				return &row.InspectorID.Int64
			} else {
				return nil
			}
		}(),
		ScheduledAt: func() *time.Time {
			if row.ScheduledAt.Valid {
				return &row.ScheduledAt.Time
			} else {
				return nil
			}
		}(),
		StartedAt: func() *time.Time {
			if row.StartedAt.Valid {
				return &row.StartedAt.Time
			} else {
				return nil
			}
		}(),
		CompletedAt: func() *time.Time {
			if row.CompletedAt.Valid {
				return &row.CompletedAt.Time
			} else {
				return nil
			}
		}(),
		CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
	}
}

func toComplaint(row sqlc.GetCustomerComplaintRow) CustomerComplaint {
	return CustomerComplaint{
		ID:              row.ID,
		CompanyID:       row.CompanyID,
		ComplaintNumber: row.ComplaintNumber,
		CustomerID:      row.CustomerID,
		Title:           row.Title,
		Description:     row.Description,
		Status:          row.Status,
		Severity:        row.Severity,
		AssignedTo: func() *int64 {
			if row.AssignedTo.Valid {
				return &row.AssignedTo.Int64
			} else {
				return nil
			}
		}(),
		ResponseEvidence: row.ResponseEvidence.String,
		ReceivedAt:       row.ReceivedAt.Time,
		ClosedAt: func() *time.Time {
			if row.ClosedAt.Valid {
				return &row.ClosedAt.Time
			} else {
				return nil
			}
		}(),
		CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
	}
}

func toComplaintFromList(row sqlc.ListCustomerComplaintsRow) CustomerComplaint {
	return CustomerComplaint{
		ID:              row.ID,
		CompanyID:       row.CompanyID,
		ComplaintNumber: row.ComplaintNumber,
		CustomerID:      row.CustomerID,
		Title:           row.Title,
		Description:     row.Description,
		Status:          row.Status,
		Severity:        row.Severity,
		AssignedTo: func() *int64 {
			if row.AssignedTo.Valid {
				return &row.AssignedTo.Int64
			} else {
				return nil
			}
		}(),
		ResponseEvidence: row.ResponseEvidence.String,
		ReceivedAt:       row.ReceivedAt.Time,
		ClosedAt: func() *time.Time {
			if row.ClosedAt.Valid {
				return &row.ClosedAt.Time
			} else {
				return nil
			}
		}(),
		CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
	}
}

func (r *Repository) InsertInspectionPlan(ctx context.Context, req CreateInspectionPlanRequest) (InspectionPlan, error) {
	id, err := r.queries.InsertQMSInspectionPlan(ctx, sqlc.InsertQMSInspectionPlanParams{
		CompanyID:       req.CompanyID,
		Name:            req.Name,
		Description:     pgtype.Text{String: req.Description, Valid: req.Description != ""},
		ReferenceModule: pgtype.Text{String: req.ReferenceModule, Valid: req.ReferenceModule != ""},
		ReferenceID:     pgtype.Int8{Int64: req.ReferenceID, Valid: req.ReferenceID > 0},
		CreatedBy:       req.ActorID,
	})
	if err != nil {
		return InspectionPlan{}, err
	}
	return r.GetInspectionPlan(ctx, id, req.CompanyID)
}

// GetInspectionPlan loads an inspection plan of companyID;
// ErrInspectionPlanNotFound otherwise.
func (r *Repository) GetInspectionPlan(ctx context.Context, id, companyID int64) (InspectionPlan, error) {
	if companyID <= 0 {
		return InspectionPlan{}, ErrInspectionPlanNotFound
	}
	row, err := r.queries.GetQMSInspectionPlan(ctx, sqlc.GetQMSInspectionPlanParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return InspectionPlan{}, ErrInspectionPlanNotFound
		}
		return InspectionPlan{}, err
	}
	return InspectionPlan{
		ID:              row.ID,
		CompanyID:       row.CompanyID,
		Name:            row.Name,
		Description:     row.Description.String,
		ReferenceModule: row.ReferenceModule.String,
		ReferenceID:     row.ReferenceID.Int64,
		IsActive:        row.IsActive,
		CreatedAt:       row.CreatedAt.Time,
		UpdatedAt:       row.UpdatedAt.Time,
		CreatedBy:       row.CreatedBy,
	}, nil
}

// =============================================================================
// SPC (Statistical Process Control)
// =============================================================================

func (r *Repository) InsertSPCChart(ctx context.Context, chart SPCChart) (SPCChart, error) {
	id, err := r.queries.CreateSPCChart(ctx, sqlc.CreateSPCChartParams{
		CompanyID:         chart.CompanyID,
		Name:              chart.Name,
		Characteristic:    chart.Characteristic,
		Ucl:               floatToNumeric(chart.UCL),
		Lcl:               floatToNumeric(chart.LCL),
		Uwl:               floatToNumeric(chart.UWL),
		Lwl:               floatToNumeric(chart.LWL),
		TargetValue:       floatToNumeric(chart.TargetValue),
		SampleIntervalMin: int32(chart.SampleIntervalMin),
		IsActive:          chart.IsActive,
	})
	if err != nil {
		return SPCChart{}, err
	}
	return r.GetSPCChart(ctx, id, chart.CompanyID)
}

// GetSPCChart loads an SPC chart of companyID; ErrSPCChartNotFound otherwise.
func (r *Repository) GetSPCChart(ctx context.Context, id, companyID int64) (SPCChart, error) {
	if companyID <= 0 {
		return SPCChart{}, ErrSPCChartNotFound
	}
	row, err := r.queries.GetSPCChart(ctx, sqlc.GetSPCChartParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SPCChart{}, ErrSPCChartNotFound
		}
		return SPCChart{}, err
	}
	return SPCChart{
		ID:                row.ID,
		CompanyID:         row.CompanyID,
		Name:              row.Name,
		Characteristic:    row.Characteristic,
		UCL:               numericToFloat(row.Ucl),
		LCL:               numericToFloat(row.Lcl),
		UWL:               numericToFloat(row.Uwl),
		LWL:               numericToFloat(row.Lwl),
		TargetValue:       numericToFloat(row.TargetValue),
		SampleIntervalMin: int(row.SampleIntervalMin),
		IsActive:          row.IsActive,
		CreatedAt:         row.CreatedAt.Time,
	}, nil
}

func (r *Repository) InsertSPCSample(ctx context.Context, sample SPCSample) (SPCSample, error) {
	notes := pgtype.Text{Valid: false}
	if sample.Notes != "" {
		notes = pgtype.Text{String: sample.Notes, Valid: true}
	}
	id, err := r.queries.CreateSPCSample(ctx, sqlc.CreateSPCSampleParams{
		ChartID:    sample.ChartID,
		Value:      floatToNumeric(sample.Value),
		SampledAt:  pgtype.Timestamptz{Time: sample.SampledAt, Valid: true},
		OperatorID: sample.OperatorID,
		IsOutlier:  sample.IsOutlier,
		Notes:      notes,
	})
	if err != nil {
		return SPCSample{}, err
	}

	// We just return the input mutated with the ID.
	sample.ID = id
	return sample, nil
}

// GetSPCSamples lists samples of a chart of companyID (none for a chart of
// another company).
func (r *Repository) GetSPCSamples(ctx context.Context, chartID, companyID int64, limit int32) ([]SPCSample, error) {
	rows, err := r.queries.GetSPCSamples(ctx, sqlc.GetSPCSamplesParams{
		ChartID:   chartID,
		Limit:     limit,
		CompanyID: companyID,
	})
	if err != nil {
		return nil, err
	}

	var samples []SPCSample
	for _, row := range rows {
		notes := ""
		if row.Notes.Valid {
			notes = row.Notes.String
		}
		samples = append(samples, SPCSample{
			ID:         row.ID,
			ChartID:    row.ChartID,
			Value:      numericToFloat(row.Value),
			SampledAt:  row.SampledAt.Time,
			OperatorID: row.OperatorID,
			IsOutlier:  row.IsOutlier,
			Notes:      notes,
		})
	}
	return samples, nil
}

// floatToNumeric safely parses a float64 into pgtype.Numeric
func floatToNumeric(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}

// numericToFloat safely unwraps pgtype.Numeric to float64
func numericToFloat(n pgtype.Numeric) float64 {
	if !n.Valid {
		return 0
	}
	v, _ := n.Float64Value()
	return v.Float64
}

// =============================================================================
// ATE (Automated Test Equipment)
// =============================================================================

func (r *Repository) InsertATEIntegration(ctx context.Context, ate ATEIntegration) (ATEIntegration, error) {
	var lastPing pgtype.Timestamptz
	if ate.LastPingAt != nil {
		lastPing = pgtype.Timestamptz{Time: *ate.LastPingAt, Valid: true}
	}
	id, err := r.queries.CreateATEIntegration(ctx, sqlc.CreateATEIntegrationParams{
		CompanyID:     ate.CompanyID,
		EquipmentName: ate.EquipmentName,
		IpAddress:     ate.IPAddress,
		Protocol:      ate.Protocol,
		Status:        ate.Status,
		LastPingAt:    lastPing,
	})
	if err != nil {
		return ATEIntegration{}, err
	}
	return r.GetATEIntegration(ctx, id, ate.CompanyID)
}

// GetATEIntegration loads an ATE integration of companyID; ErrATENotFound
// otherwise.
func (r *Repository) GetATEIntegration(ctx context.Context, id, companyID int64) (ATEIntegration, error) {
	if companyID <= 0 {
		return ATEIntegration{}, ErrATENotFound
	}
	row, err := r.queries.GetATEIntegration(ctx, sqlc.GetATEIntegrationParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ATEIntegration{}, ErrATENotFound
		}
		return ATEIntegration{}, err
	}
	var lastPing *time.Time
	if row.LastPingAt.Valid {
		lastPing = &row.LastPingAt.Time
	}
	return ATEIntegration{
		ID:            row.ID,
		CompanyID:     row.CompanyID,
		EquipmentName: row.EquipmentName,
		IPAddress:     row.IpAddress,
		Protocol:      row.Protocol,
		Status:        row.Status,
		LastPingAt:    lastPing,
		CreatedAt:     row.CreatedAt.Time,
	}, nil
}

// InsertATETestResult stores a result for equipment of res.CompanyID;
// equipment of another company inserts nothing and is ErrATENotFound.
func (r *Repository) InsertATETestResult(ctx context.Context, res ATETestResult) (ATETestResult, error) {
	id, err := r.queries.CreateATETestResult(ctx, sqlc.CreateATETestResultParams{
		CompanyID:     res.CompanyID,
		EquipmentID:   res.EquipmentID,
		ProductSerial: res.ProductSerial,
		TestSequence:  res.TestSequence,
		Pass:          res.Pass,
		RawData:       res.RawData,
		TestedAt:      pgtype.Timestamptz{Time: res.TestedAt, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ATETestResult{}, ErrATENotFound
		}
		return ATETestResult{}, err
	}
	res.ID = id
	return res, nil
}

// =============================================================================
// LIMS (Laboratory Information Management System)
// =============================================================================

func (r *Repository) InsertLabSample(ctx context.Context, sample LabSample) (LabSample, error) {
	id, err := r.queries.CreateLabSample(ctx, sqlc.CreateLabSampleParams{
		CompanyID:    sample.CompanyID,
		SampleNumber: sample.SampleNumber,
		SourceType:   sample.SourceType,
		SourceID:     sample.SourceID,
		Status:       sample.Status,
		Priority:     sample.Priority,
		AssignedLab:  sample.AssignedLab,
		CollectedBy:  sample.CollectedBy,
		CollectedAt:  pgtype.Timestamptz{Time: sample.CollectedAt, Valid: true},
	})
	if err != nil {
		return LabSample{}, err
	}
	return r.GetLabSample(ctx, id, sample.CompanyID)
}

// GetLabSample loads a lab sample of companyID; ErrLabSampleNotFound
// otherwise.
func (r *Repository) GetLabSample(ctx context.Context, id, companyID int64) (LabSample, error) {
	if companyID <= 0 {
		return LabSample{}, ErrLabSampleNotFound
	}
	row, err := r.queries.GetLabSample(ctx, sqlc.GetLabSampleParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return LabSample{}, ErrLabSampleNotFound
		}
		return LabSample{}, err
	}
	var completedAt *time.Time
	if row.CompletedAt.Valid {
		completedAt = &row.CompletedAt.Time
	}
	return LabSample{
		ID:           row.ID,
		CompanyID:    row.CompanyID,
		SampleNumber: row.SampleNumber,
		SourceType:   row.SourceType,
		SourceID:     row.SourceID,
		Status:       row.Status,
		Priority:     row.Priority,
		AssignedLab:  row.AssignedLab,
		CollectedBy:  row.CollectedBy,
		CollectedAt:  row.CollectedAt.Time,
		CompletedAt:  completedAt,
		CreatedAt:    row.CreatedAt.Time,
	}, nil
}

func (r *Repository) UpdateLabSampleStatus(ctx context.Context, id, companyID int64, status string, completedAt *time.Time) error {
	var compAt pgtype.Timestamptz
	if completedAt != nil {
		compAt = pgtype.Timestamptz{Time: *completedAt, Valid: true}
	}
	n, err := r.queries.UpdateLabSampleStatus(ctx, sqlc.UpdateLabSampleStatusParams{
		ID:          id,
		Status:      status,
		CompletedAt: compAt,
		CompanyID:   companyID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLabSampleNotFound
	}
	return nil
}

func (r *Repository) InsertLabTest(ctx context.Context, test LabTest) (LabTest, error) {
	id, err := r.queries.CreateLabTest(ctx, sqlc.CreateLabTestParams{
		SampleID:    test.SampleID,
		TestName:    test.TestName,
		Method:      test.Method,
		ResultValue: test.ResultValue,
		IsPass:      test.IsPass,
		TestedBy:    test.TestedBy,
		TestedAt:    pgtype.Timestamptz{Time: test.TestedAt, Valid: true},
	})
	if err != nil {
		return LabTest{}, err
	}
	test.ID = id
	return test, nil
}
