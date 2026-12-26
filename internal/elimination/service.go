package elimination

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const sourceModule = "ELIMINATIONS"

// LedgerPoster posts to the ledger on the transaction that changes the run.
type LedgerPoster interface {
	PostJournalInTx(ctx context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error)
	ReverseSourceInTx(ctx context.Context, tx pgx.Tx, in journals.SourceReversal) (journals.JournalEntry, error)
}

// Service orchestrates elimination rules, simulations, and postings.
type Service struct {
	repo   *Repository
	ledger LedgerPoster
	now    func() time.Time
}

// NewService constructs an elimination service instance.
func NewService(repo *Repository, ledger LedgerPoster) *Service {
	return &Service{repo: repo, ledger: ledger, now: time.Now}
}

// ListRules returns configured rules.
func (s *Service) ListRules(ctx context.Context, companies Reach, limit int) ([]Rule, error) {
	return s.repo.ListRules(ctx, companies, limit)
}

// CreateRule validates and persists a new rule.
func (s *Service) CreateRule(ctx context.Context, input CreateRuleInput) (Rule, error) {
	if err := input.Validate(); err != nil {
		return Rule{}, err
	}
	if !(Rule{SourceCompanyID: input.SourceCompanyID, TargetCompanyID: input.TargetCompanyID}).Within(input.Companies) {
		return Rule{}, ErrRuleNotFound
	}
	if err := s.repo.CheckCurrency(ctx, input.SourceCompanyID, input.TargetCompanyID); err != nil {
		return Rule{}, err
	}
	return s.repo.InsertRule(ctx, input)
}

// ListRuns fetches recent elimination runs.
func (s *Service) ListRuns(ctx context.Context, filters ListFilters) ([]Run, int, error) {
	return s.repo.ListRuns(ctx, filters)
}

// CreateRun prepares a run for the provided period and rule.
func (s *Service) CreateRun(ctx context.Context, input CreateRunInput) (Run, error) {
	if err := input.Validate(); err != nil {
		return Run{}, err
	}
	rule, err := s.repo.GetRule(ctx, input.RuleID)
	if err != nil {
		return Run{}, err
	}
	if !rule.Within(input.Companies) {
		return Run{}, ErrRuleNotFound
	}
	if _, err := s.repo.LoadAccountingPeriod(ctx, input.Companies.Active, input.PeriodID); err != nil {
		return Run{}, err
	}
	return s.repo.InsertRun(ctx, input)
}

// GetRun returns a run with rule context.
// Runs of a rule that reaches beyond the companies given are not found.
func (s *Service) GetRun(ctx context.Context, companies Reach, id int64) (Run, error) {
	run, err := s.repo.GetRun(ctx, id)
	if err != nil {
		return Run{}, err
	}
	if run.Rule == nil || !run.Rule.Within(companies) {
		return Run{}, ErrRunNotFound
	}
	return run, nil
}

// SimulateRun works out what a run would eliminate now, and keeps it with the run.
func (s *Service) SimulateRun(ctx context.Context, companies Reach, id int64) (run Run, summary SimulationSummary, err error) {
	if run, err = s.GetRun(ctx, companies, id); err != nil {
		return Run{}, summary, err
	}
	err = s.repo.InTx(ctx, run.RuleID, func(_ pgx.Tx, repo *Repository) error {
		if run, err = repo.GetRun(ctx, id); err != nil {
			return err
		}
		if run.Status == RunStatusPosted || run.Status == RunStatusReversed {
			return ErrInvalidStatus
		}
		if summary, err = calculate(ctx, repo, run); err != nil {
			return err
		}
		run.Status = RunStatusSimulated
		if summary.Eliminated.IsZero() {
			run.Status = RunStatusFailed
		}
		now := s.now()
		run.Summary, run.SimulatedAt = &summary, &now
		return repo.SaveRunSimulation(ctx, run.ID, summary, run.Status, now)
	})
	return run, summary, err
}

// PostRun posts what the simulation showed, once. When the balances have moved since, it
// refuses: somebody has to look at the new amount first.
func (s *Service) PostRun(ctx context.Context, companies Reach, id int64, actorID int64) (run Run, err error) {
	if run, err = s.GetRun(ctx, companies, id); err != nil {
		return Run{}, err
	}
	err = s.repo.InTx(ctx, run.RuleID, func(tx pgx.Tx, repo *Repository) error {
		if run, err = repo.GetRun(ctx, id); err != nil {
			return err
		}
		if run.Status != RunStatusSimulated || run.Summary == nil {
			return ErrInvalidStatus
		}
		summary, err := calculate(ctx, repo, run)
		if err != nil {
			return err
		}
		if summary.Eliminated.Cmp(run.Summary.Eliminated) != 0 || summary.SourceBalance.Cmp(run.Summary.SourceBalance) != 0 || summary.TargetBalance.Cmp(run.Summary.TargetBalance) != 0 {
			return ErrBalancesMoved
		}
		if summary.Eliminated.IsZero() {
			return ErrNoElimination
		}
		period, err := repo.RunPeriod(ctx, companies.Active, run.ID)
		if err != nil {
			return err
		}
		source, err := repo.LookupAccountID(ctx, run.Rule.SourceCompanyID, run.Rule.AccountSource)
		if err != nil {
			return err
		}
		target, err := repo.LookupAccountID(ctx, run.Rule.TargetCompanyID, run.Rule.AccountTarget)
		if err != nil {
			return err
		}
		entry, err := s.ledger.PostJournalInTx(ctx, tx, journals.PostingInput{
			Group: true, PeriodID: period.LedgerID, Date: period.EndDate, SourceModule: sourceModule, SourceID: uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "elimination-run:%d", run.ID)),
			Memo: FormatMemo(*run.Rule, period), PostedBy: actorID, Lines: buildLines(summary, source, target, run.Rule.SourceCompanyID, run.Rule.TargetCompanyID),
		})
		if err != nil {
			return err
		}
		now := s.now()
		run.Status, run.PostedAt, run.JournalEntry = RunStatusPosted, &now, &entry.ID
		if err := repo.MarkRunPosted(ctx, run.ID, entry.ID, now); err != nil {
			return err
		}
		return s.record(ctx, tx, companies, actorID, "elimination.post", run)
	})
	return run, err
}

// ReverseRun takes the journal entry of a run back, in the period in which it was posted.
// What it eliminated can then be eliminated by another run.
func (s *Service) ReverseRun(ctx context.Context, companies Reach, id int64, actorID int64) error {
	run, err := s.GetRun(ctx, companies, id)
	if err != nil {
		return err
	}
	return s.repo.InTx(ctx, run.RuleID, func(tx pgx.Tx, repo *Repository) error {
		if run, err = repo.GetRun(ctx, id); err != nil {
			return err
		}
		if run.Status != RunStatusPosted || run.JournalEntry == nil {
			return ErrInvalidStatus
		}
		period, err := repo.RunPeriod(ctx, companies.Active, run.ID)
		if err != nil {
			return err
		}
		module, source, err := repo.Source(ctx, companies.Active, run.ID)
		if err != nil {
			return err
		}
		if _, err := s.ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{SourceModule: module, SourceID: source, PeriodID: period.LedgerID, Date: period.EndDate, PostedBy: actorID}); err != nil {
			return err
		}
		if err := repo.SetStatus(ctx, run.ID, RunStatusReversed); err != nil {
			return err
		}
		return s.record(ctx, tx, companies, actorID, "elimination.reverse", run)
	})
}

func (s *Service) record(ctx context.Context, tx pgx.Tx, companies Reach, actorID int64, action string, run Run) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companies.Active, ActorID: actorID, Action: action, Entity: "elimination_run", EntityID: strconv.FormatInt(run.ID, 10),
		Meta: map[string]any{"journal_entry_id": run.JournalEntry, "eliminated": run.Summary.Eliminated.Round(2).String(), "source_company_id": run.Rule.SourceCompanyID, "target_company_id": run.Rule.TargetCompanyID}})
}

// RecentPeriods exposes the latest accounting periods for UI.
func (s *Service) RecentPeriods(ctx context.Context, companyID int64, limit int) ([]PeriodView, error) {
	return s.repo.ListRecentPeriods(ctx, companyID, limit)
}

func calculate(ctx context.Context, repo *Repository, run Run) (SimulationSummary, error) {
	rule := run.Rule
	if err := repo.CheckCurrency(ctx, rule.SourceCompanyID, rule.TargetCompanyID); err != nil {
		return SimulationSummary{}, err
	}
	source, err := repo.Balance(ctx, rule.SourceCompanyID, run.ID, rule.AccountSource)
	if err != nil {
		return SimulationSummary{}, err
	}
	target, err := repo.Balance(ctx, rule.TargetCompanyID, run.ID, rule.AccountTarget)
	if err != nil {
		return SimulationSummary{}, err
	}
	return ComputeElimination(source, target), nil
}

func buildLines(summary SimulationSummary, sourceAccount, targetAccount, sourceCompany, targetCompany int64) []journals.PostingLineInput {
	source := journals.PostingLineInput{AccountID: sourceAccount, CompanyID: &sourceCompany}
	target := journals.PostingLineInput{AccountID: targetAccount, CompanyID: &targetCompany}
	if summary.SourceBalance.Cmp(fx.Decimal{}) > 0 {
		source.CreditDecimal, target.DebitDecimal = summary.Eliminated, summary.Eliminated
	} else {
		source.DebitDecimal, target.CreditDecimal = summary.Eliminated, summary.Eliminated
	}
	return []journals.PostingLineInput{source, target}
}

// Choices lists the companies that a rule may name, the groups that they are in, and the accounts that they use.
func (s *Service) Choices(ctx context.Context, reach Reach) (c Choices, err error) {
	list := func(into *[]choices.Option, rows pgx.Rows, err error) error {
		if err != nil {
			return err
		}
		*into, err = pgx.CollectRows(rows, pgx.RowToStructByPos[choices.Option])
		return err
	}
	rows, err := s.repo.pool.Query(ctx, `SELECT id,code,name FROM companies WHERE id=ANY($1) ORDER BY name,id`, reach.list())
	if err := list(&c.Companies, rows, err); err != nil {
		return c, err
	}
	rows, err = s.repo.pool.Query(ctx, `SELECT g.id,g.reporting_currency,g.name FROM consol_groups g WHERE EXISTS (SELECT 1 FROM consol_members m WHERE m.group_id=g.id AND m.company_id=ANY($1)) ORDER BY g.name,g.id`, reach.list())
	if err := list(&c.Groups, rows, err); err != nil {
		return c, err
	}
	rows, err = s.repo.pool.Query(ctx, `SELECT id,code,name FROM accounts WHERE (company_id IS NULL OR company_id=ANY($1)) AND is_active ORDER BY code,id`, reach.list())
	return c, list(&c.Accounts, rows, err)
}
