package journals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type AuditPort interface {
	Record(ctx context.Context, log internalShared.AuditLog) error
}

type TransactionalAuditPort interface {
	RecordTx(context.Context, pgx.Tx, internalShared.AuditLog) error
}

type PeriodGuard interface {
	// The companies are those whose books the entry is in.
	EnsurePeriodOpenForPosting(ctx context.Context, periodID int64, companies []int64) error
}

type Service struct {
	repo  Repository
	audit AuditPort
	guard PeriodGuard
	now   func() time.Time
}

func NewService(repo Repository, audit AuditPort, guard PeriodGuard) *Service {
	return &Service{repo: repo, audit: audit, guard: guard, now: time.Now}
}

func (s *Service) WithNow(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// List returns the entries Get would open: those without a line of another
// company.
func (s *Service) List(ctx context.Context, companyID int64, filter ListFilter) ([]JournalEntry, error) {
	return s.repo.List(ctx, companyID, filter)
}

// Unassigned counts the entries that no company sees, see Repository.
func (s *Service) Unassigned(ctx context.Context) (int64, error) { return s.repo.Unassigned(ctx) }

func (s *Service) PostJournal(ctx context.Context, input PostingInput) (JournalEntry, error) {
	if err := input.Validate(); err != nil {
		return JournalEntry{}, err
	}
	input = input.stamped()
	input.PostedBy = postingActor(ctx, input)
	// The guard reads through the connection pool. Inside the transaction it
	// would need a second connection while holding the first, and posts at the
	// same moment would wait for each other. The locked row below decides again.
	if s.guard != nil {
		if err := s.guard.EnsurePeriodOpenForPosting(ctx, input.PeriodID, input.books()); err != nil {
			if errors.Is(err, closepkg.ErrPeriodHardClosed) {
				return JournalEntry{}, shared.ErrPeriodLocked
			}
			return JournalEntry{}, err
		}
	}
	var entry JournalEntry
	audited := false
	auditOf := func(entry JournalEntry) internalShared.AuditLog {
		return internalShared.AuditLog{
			CompanyID: auditCompany(input),
			ActorID:   input.PostedBy,
			Action:    "journal.post",
			Entity:    "journal_entry",
			EntityID:  fmt.Sprintf("%d", entry.ID),
			Meta: map[string]any{
				"number":        entry.Number,
				"source_module": input.SourceModule,
				"source_id":     input.SourceID.String(),
			},
			At: s.now(),
		}
	}
	post := func(ctx context.Context, tx TxRepository) error {
		period, err := tx.GetPeriodForUpdate(ctx, input.PeriodID, input.books())
		if err != nil {
			return err
		}
		if err := checkPostingPeriod(input, period); err != nil {
			return err
		}
		if err := tx.CheckAccounts(ctx, input.Lines); err != nil {
			return err
		}
		inserted, err := tx.InsertJournalEntry(ctx, input)
		if err != nil {
			return err
		}
		if err := tx.InsertJournalLines(ctx, inserted.ID, input.Lines); err != nil {
			return err
		}
		if err := tx.LinkSource(ctx, input.SourceModule, input.SourceID, inserted.ID); err != nil {
			if errors.Is(err, shared.ErrSourceConflict) {
				return shared.ErrSourceAlreadyLinked
			}
			return err
		}
		inserted.Lines = toJournalLines(inserted.ID, input.Lines, s.now())
		// An audit row needs a user. Without one the entry still has to be posted.
		if input.PostedBy > 0 {
			if audited, err = s.recordAuditInTx(ctx, tx, auditOf(inserted)); err != nil {
				return err
			}
		}
		entry = inserted
		return nil
	}
	// Closing the period at the same moment makes PostgreSQL refuse one of the
	// two. Trying again finds the period as the close left it.
	err := s.repo.WithTx(ctx, post)
	for attempt := 1; attempt < 3 && isSerializationFailure(err); attempt++ {
		err = s.repo.WithTx(ctx, post)
	}
	if err != nil {
		return JournalEntry{}, err
	}
	if s.audit != nil && !audited {
		if err := s.audit.Record(ctx, auditOf(entry)); err != nil {
			slog.WarnContext(ctx, "journal posted without an audit row", slog.Int64("entry_id", entry.ID), slog.String("source_module", input.SourceModule), slog.Any("error", err))
		}
	}
	return entry, nil
}

// postingActor returns the user a posting is recorded for: the one named, else
// the one whose request this is. Subledger events do not all name one.
func postingActor(ctx context.Context, input PostingInput) int64 {
	if input.PostedBy > 0 {
		return input.PostedBy
	}
	identity, _ := internalShared.IdentityFromContext(ctx)
	return identity.UserID
}

// auditCompany is whose event a posting is; one between companies is that of no company.
func auditCompany(input PostingInput) int64 {
	if input.Group {
		return internalShared.NoCompany
	}
	return input.CompanyID
}

// checkPostingPeriod decides whether input may post into period, whose row the
// caller has locked. Dates are compared as calendar days: a period's end date
// is midnight, so a clock time on its last day would otherwise be refused.
func checkPostingPeriod(input PostingInput, period periods.Period) error {
	switch {
	case period.Status == periods.PeriodStatusLocked:
		return shared.ErrPeriodLocked
	case period.Status == periods.PeriodStatusClosed && !input.OpenPeriodOnly, period.Status == periods.PeriodStatusOpen:
	default:
		return shared.ErrInvalidPeriod
	}
	if outsidePeriod(input.Date, period) {
		return shared.ErrDateOutOfRange
	}
	return nil
}

func outsidePeriod(date time.Time, period periods.Period) bool {
	day := calendarDay(date)
	return day.Before(calendarDay(period.StartDate)) || day.After(calendarDay(period.EndDate))
}

// calendarDay drops the clock but keeps the day the value shows in its own
// location, which is also the day PostgreSQL stores for a DATE parameter.
func calendarDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// PostJournalInTx posts a journal using the caller's transaction. This keeps
// the journal, source link, audit event, and the caller's state transition in
// one commit boundary.
//
// The posting runs in a savepoint. When it fails, most importantly with
// ErrSourceAlreadyLinked, nothing of it remains and the caller's transaction
// is still usable, so a caller may treat a duplicate as already done.
func (s *Service) PostJournalInTx(ctx context.Context, dbtx pgx.Tx, input PostingInput) (JournalEntry, error) {
	if err := input.Validate(); err != nil {
		return JournalEntry{}, err
	}
	input = input.stamped()
	input.PostedBy = postingActor(ctx, input)
	factory, ok := s.repo.(ExistingTxRepository)
	if !ok {
		return JournalEntry{}, errors.New("accounting: repository does not support caller transaction")
	}
	var entry JournalEntry
	err := pgx.BeginFunc(ctx, dbtx, func(savepoint pgx.Tx) error {
		tx := factory.TxRepositoryFor(savepoint)
		period, err := tx.GetPeriodForUpdate(ctx, input.PeriodID, input.books())
		if err != nil {
			return err
		}
		if err := checkPostingPeriod(input, period); err != nil {
			return err
		}
		if !input.reversal {
			if err := tx.CheckAccounts(ctx, input.Lines); err != nil {
				return err
			}
		}
		if entry, err = tx.InsertJournalEntry(ctx, input); err != nil {
			return err
		}
		if err := tx.InsertJournalLines(ctx, entry.ID, input.Lines); err != nil {
			return err
		}
		if err := tx.LinkSource(ctx, input.SourceModule, input.SourceID, entry.ID); err != nil {
			if errors.Is(err, shared.ErrSourceConflict) {
				return shared.ErrSourceAlreadyLinked
			}
			return err
		}
		if input.PostedBy <= 0 {
			slog.WarnContext(ctx, "journal posted without an audit row", slog.Int64("entry_id", entry.ID), slog.String("source_module", input.SourceModule))
			return nil // see PostJournal: an audit row needs a user
		}
		if audit, ok := s.audit.(TransactionalAuditPort); ok {
			return audit.RecordTx(ctx, savepoint, internalShared.AuditLog{CompanyID: auditCompany(input), ActorID: input.PostedBy, Action: "journal.post", Entity: "journal_entry", EntityID: fmt.Sprint(entry.ID), Meta: map[string]any{"source_module": input.SourceModule}})
		}
		return nil
	})
	if err != nil {
		return JournalEntry{}, err
	}
	return entry, nil
}

// SourceReversal takes back the journal of a document that has been voided.
type SourceReversal struct {
	// CompanyID is that of the document. A journal of an earlier release that does not
	// say whose it is gets it, so that both entries are in the same books.
	CompanyID    int64
	SourceModule string
	SourceID     uuid.UUID
	PeriodID     int64
	Date         time.Time
	Memo         string
	PostedBy     int64
}

// ReverseSourceInTx posts the opposite of the journal of a document on the
// caller's transaction, with its amounts and dimensions, in the given period.
// It can happen once. ErrJournalNotFound says that the document has none.
func (s *Service) ReverseSourceInTx(ctx context.Context, dbtx pgx.Tx, in SourceReversal) (JournalEntry, error) {
	factory, ok := s.repo.(ExistingTxRepository)
	if !ok {
		return JournalEntry{}, errors.New("accounting: repository does not support caller transaction")
	}
	tx := factory.TxRepositoryFor(dbtx)
	entryID, err := tx.SourceEntry(ctx, in.SourceModule, in.SourceID)
	if err != nil {
		return JournalEntry{}, err
	}
	original, lines, err := tx.GetJournalWithLines(ctx, entryID)
	if err != nil {
		return JournalEntry{}, err
	}
	company := original.CompanyID
	if company == 0 && in.CompanyID > 0 {
		company = in.CompanyID
		if err := tx.AssignCompany(ctx, original.ID, company); err != nil {
			return JournalEntry{}, err
		}
	}
	return s.PostJournalInTx(ctx, dbtx, PostingInput{
		CompanyID: company, Group: company == 0, PeriodID: in.PeriodID, Date: in.Date, Memo: defaultReversalMemo(in.Memo, original.Number), PostedBy: in.PostedBy,
		SourceModule: reversalSourceModule(original), SourceID: ReversalSourceID(original.ID), Lines: reverseLines(lines), reversal: true,
	})
}

// HasSourceInTx reports whether a journal was posted for a document.
func (s *Service) HasSourceInTx(ctx context.Context, dbtx pgx.Tx, module string, id uuid.UUID) (bool, error) {
	factory, ok := s.repo.(ExistingTxRepository)
	if !ok {
		return false, errors.New("accounting: repository does not support caller transaction")
	}
	return factory.TxRepositoryFor(dbtx).SourceLinked(ctx, module, id)
}

// manualSourceModule is the only source module that may be voided or
// reversed from the UI; subledger journals (AR/AP/inventory/payroll) stay
// consistent with their documents. A reversal is posted as
// "MANUAL:REVERSAL" and therefore can itself never be voided or reversed.
const manualSourceModule = "MANUAL"

var errCompanyRequired = errors.New("accounting: company id required")

// txProvider is implemented by the production txRepository; fakes need not.
type txProvider interface {
	Tx() pgx.Tx
}

// reversalSourceModule and ReversalSourceID form the deterministic
// source_links key of the reversal of an entry, so an entry can be reversed at
// most once (uq_source_links (module, ref_id)).
func reversalSourceModule(original JournalEntry) string {
	return original.SourceModule + ":REVERSAL"
}

// ReversalSourceID names the reversal of an entry as its source.
func ReversalSourceID(originalID int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("journal-reversal:%d", originalID)))
}

// isSerializationFailure reports whether PostgreSQL refused a transaction
// because another one got in its way; the same work may pass when repeated.
func isSerializationFailure(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01")
}

// mapVoidReverseError translates the pgx v5 SQLSTATEs that a void/reverse race
// produces into domain errors. Used only by VoidJournal and ReverseJournal.
func mapVoidReverseError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, shared.ErrSourceConflict) {
		return shared.ErrAlreadyReversed
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40001", "40P01":
			return fmt.Errorf("%w (sqlstate %s)", shared.ErrConcurrentUpdate, pgErr.Code)
		case "23505":
			if pgErr.ConstraintName == "uq_source_links" {
				return shared.ErrAlreadyReversed
			}
		}
	}
	return err
}

// loadForCompany loads an entry with its lines and hides entries of others
// behind the same not-found error as a missing one.
func loadForCompany(ctx context.Context, tx TxRepository, entryID, companyID int64) (JournalEntry, []JournalLine, error) {
	entry, lines, err := tx.GetJournalWithLines(ctx, entryID)
	if err != nil {
		return JournalEntry{}, nil, err
	}
	if entry.CompanyID != companyID {
		return JournalEntry{}, nil, shared.ErrJournalNotFound
	}
	return entry, lines, nil
}

// ensureOpenInTx asks the period guard on the connection of the transaction
// where both support it. Another connection from the pool, taken while holding
// this one, lets simultaneous reversals wait for each other.
func (s *Service) ensureOpenInTx(ctx context.Context, tx TxRepository, periodID int64, companies []int64) error {
	guard, ok := s.guard.(interface {
		EnsurePeriodOpenForPostingTx(ctx context.Context, tx pgx.Tx, ledgerPeriodID int64, companies []int64) error
	})
	if provider, hasTx := tx.(txProvider); ok && hasTx {
		return guard.EnsurePeriodOpenForPostingTx(ctx, provider.Tx(), periodID, companies)
	}
	return s.guard.EnsurePeriodOpenForPosting(ctx, periodID, companies)
}

// recordAuditInTx writes the audit row in the caller's transaction when both
// the audit port and the transaction support it. It reports whether it did.
func (s *Service) recordAuditInTx(ctx context.Context, tx TxRepository, log internalShared.AuditLog) (bool, error) {
	audit, ok := s.audit.(TransactionalAuditPort)
	if !ok {
		return false, nil
	}
	provider, ok := tx.(txProvider)
	if !ok {
		return false, nil
	}
	if err := audit.RecordTx(ctx, provider.Tx(), log); err != nil {
		return false, err
	}
	return true, nil
}

// Get returns an entry with its lines, or ErrJournalNotFound when it does not
// exist or its lines belong to another company.
func (s *Service) Get(ctx context.Context, companyID, id int64) (JournalEntry, error) {
	if companyID <= 0 {
		return JournalEntry{}, errCompanyRequired
	}
	if id <= 0 {
		return JournalEntry{}, shared.ErrJournalNotFound
	}
	var entry JournalEntry
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		current, lines, err := loadForCompany(ctx, tx, id, companyID)
		if err != nil {
			return err
		}
		entry = current
		entry.Lines = lines
		entry.Reversed, err = tx.SourceLinked(ctx, reversalSourceModule(current), ReversalSourceID(current.ID))
		return err
	})
	if err != nil {
		return JournalEntry{}, err
	}
	return entry, nil
}

// VoidJournal marks a POSTED manual entry VOID. Statement order (shared with
// ReverseJournal): original period lock, then the journal row write.
func (s *Service) VoidJournal(ctx context.Context, input VoidInput) (JournalEntry, error) {
	if input.EntryID == 0 {
		return JournalEntry{}, errors.New("accounting: entry id required")
	}
	if input.CompanyID <= 0 {
		return JournalEntry{}, errCompanyRequired
	}
	var entry JournalEntry
	auditLog := internalShared.AuditLog{
		ActorID:  input.ActorID,
		Action:   "journal.void",
		Entity:   "journal_entry",
		EntityID: fmt.Sprintf("%d", input.EntryID),
		Meta: map[string]any{
			"reason":     input.Reason,
			"company_id": input.CompanyID,
		},
	}
	auditedInTx := false
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		current, currLines, err := tx.GetJournalWithLines(ctx, input.EntryID)
		if err != nil {
			return err
		}
		period, err := tx.GetPeriodForUpdate(ctx, current.PeriodID, []int64{input.CompanyID})
		if err != nil {
			return err
		}
		if current.CompanyID != input.CompanyID {
			return shared.ErrJournalNotFound
		}
		if current.Status != JournalStatusPosted {
			return shared.ErrInvalidStatus
		}
		if current.SourceModule != manualSourceModule {
			return shared.ErrInvalidSource
		}
		if period.Status == periods.PeriodStatusLocked {
			return shared.ErrPeriodLocked
		}
		if period.Status == periods.PeriodStatusClosed {
			return shared.ErrInvalidPeriod
		}
		reversed, err := tx.SourceLinked(ctx, reversalSourceModule(current), ReversalSourceID(current.ID))
		if err != nil {
			return err
		}
		if reversed {
			return shared.ErrAlreadyReversed
		}
		if err := tx.UpdateJournalStatus(ctx, current.ID, JournalStatusVoid); err != nil {
			return err
		}
		auditLog.Meta["number"] = current.Number
		if auditedInTx, err = s.recordAuditInTx(ctx, tx, auditLog); err != nil {
			return err
		}
		entry = current
		entry.Status = JournalStatusVoid
		entry.Lines = currLines
		return nil
	})
	if err != nil {
		return JournalEntry{}, mapVoidReverseError(err)
	}
	if !auditedInTx && s.audit != nil {
		auditLog.At = s.now()
		_ = s.audit.Record(ctx, auditLog)
	}
	return entry, nil
}

// ReverseJournal posts the debit/credit swap of a POSTED manual entry, at most
// once per entry. Statement order (shared with VoidJournal): original period
// lock, then the journal row write (TouchJournal), then the target period lock.
// Period locks are thus only taken in ascending date order.
func (s *Service) ReverseJournal(ctx context.Context, input ReverseInput) (JournalEntry, error) {
	if input.EntryID == 0 {
		return JournalEntry{}, errors.New("accounting: entry id required")
	}
	if input.CompanyID <= 0 {
		return JournalEntry{}, errCompanyRequired
	}
	var reversal JournalEntry
	auditLog := internalShared.AuditLog{
		ActorID:  input.ActorID,
		Action:   "journal.reverse",
		Entity:   "journal_entry",
		EntityID: fmt.Sprintf("%d", input.EntryID),
	}
	auditedInTx := false
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		original, lines, err := loadForCompany(ctx, tx, input.EntryID, input.CompanyID)
		if err != nil {
			return err
		}
		if original.Status != JournalStatusPosted {
			return shared.ErrInvalidStatus
		}
		if original.SourceModule != manualSourceModule {
			return shared.ErrInvalidSource
		}
		period, err := tx.GetPeriodForUpdate(ctx, original.PeriodID, []int64{input.CompanyID})
		if err != nil {
			return err
		}
		// Write the original row right after the original period lock and
		// never before it: this is what makes a concurrent void conflict.
		if err := tx.TouchJournal(ctx, original.ID); err != nil {
			return err
		}
		sourceModule := reversalSourceModule(original)
		sourceID := ReversalSourceID(original.ID)
		reversed, err := tx.SourceLinked(ctx, sourceModule, sourceID)
		if err != nil {
			return err
		}
		if reversed {
			return shared.ErrAlreadyReversed
		}
		targetPeriod := period
		targetDate := original.Date
		if input.TargetDate != nil {
			targetDate = *input.TargetDate
		}
		if period.Status != periods.PeriodStatusOpen {
			if period.Status == periods.PeriodStatusLocked && !input.Override {
				return shared.ErrPeriodLocked
			}
			next, err := tx.GetNextOpenPeriodAfter(ctx, input.CompanyID, period.EndDate.AddDate(0, 0, 1))
			if err != nil {
				return err
			}
			// GetNextOpenPeriodAfter takes no lock: lock the target and
			// re-check that it is still OPEN.
			locked, err := tx.GetPeriodForUpdate(ctx, next.ID, []int64{input.CompanyID})
			if err != nil {
				return err
			}
			if locked.Status == periods.PeriodStatusLocked {
				return shared.ErrPeriodLocked
			}
			if locked.Status != periods.PeriodStatusOpen {
				return shared.ErrInvalidPeriod
			}
			targetPeriod = locked
			targetDate = locked.StartDate
		}
		if outsidePeriod(targetDate, targetPeriod) {
			return shared.ErrDateOutOfRange
		}
		if s.guard != nil {
			if err := s.ensureOpenInTx(ctx, tx, targetPeriod.ID, []int64{input.CompanyID}); err != nil {
				if errors.Is(err, closepkg.ErrPeriodHardClosed) {
					return shared.ErrPeriodLocked
				}
				if errors.Is(err, pgx.ErrNoRows) {
					// No close-management row for the ledger period: fail closed.
					return shared.ErrInvalidPeriod
				}
				return err
			}
		}
		posting := PostingInput{
			CompanyID:    input.CompanyID,
			PeriodID:     targetPeriod.ID,
			Date:         targetDate,
			SourceModule: sourceModule,
			SourceID:     sourceID,
			Memo:         defaultReversalMemo(input.Memo, original.Number),
			PostedBy:     input.ActorID,
			Lines:        reverseLines(lines),
		}
		posting = posting.stamped()
		inserted, err := tx.InsertJournalEntry(ctx, posting)
		if err != nil {
			return err
		}
		if err := tx.InsertJournalLines(ctx, inserted.ID, posting.Lines); err != nil {
			return err
		}
		if err := tx.LinkSource(ctx, posting.SourceModule, posting.SourceID, inserted.ID); err != nil {
			return err
		}
		auditLog.Meta = map[string]any{
			"number":          original.Number,
			"reversal_id":     inserted.ID,
			"reversal_number": inserted.Number,
			"company_id":      input.CompanyID,
		}
		if auditedInTx, err = s.recordAuditInTx(ctx, tx, auditLog); err != nil {
			return err
		}
		reversal = inserted
		reversal.Lines = toJournalLines(inserted.ID, posting.Lines, s.now())
		return nil
	})
	if err != nil {
		return JournalEntry{}, mapVoidReverseError(err)
	}
	if !auditedInTx && s.audit != nil {
		auditLog.At = s.now()
		_ = s.audit.Record(ctx, auditLog)
	}
	return reversal, nil
}

func reverseLines(lines []JournalLine) []PostingLineInput {
	out := make([]PostingLineInput, 0, len(lines))
	for _, line := range lines {
		out = append(out, PostingLineInput{
			AccountID: line.AccountID,
			Debit:     line.Credit,
			Credit:    line.Debit,
			CompanyID: line.DimCompanyID,
			BranchID:  line.DimBranchID,
			Warehouse: line.DimWarehouseID,
			// Keep every dimension of the original line.
			DepartmentID: line.DepartmentID,
			CostCenterID: line.CostCenterID,
		})
	}
	return out
}

func toJournalLines(entryID int64, lines []PostingLineInput, ts time.Time) []JournalLine {
	out := make([]JournalLine, 0, len(lines))
	now := ts
	for _, line := range lines {
		out = append(out, JournalLine{
			JournalID:      entryID,
			AccountID:      line.AccountID,
			Debit:          line.Debit,
			Credit:         line.Credit,
			DimCompanyID:   line.CompanyID,
			DimBranchID:    line.BranchID,
			DimWarehouseID: line.Warehouse,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}
	return out
}

func defaultReversalMemo(memo string, number int64) string {
	if memo != "" {
		return memo
	}
	return fmt.Sprintf("Reversal of JE %d", number)
}
