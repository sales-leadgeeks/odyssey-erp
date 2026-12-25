package elimination

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ListFilters captures pagination and sorting parameters.
type ListFilters struct {
	Companies Reach
	Page      int
	Limit     int
	SortBy    string
	SortDir   string
}

// RunStatus captures lifecycle of an elimination run.
type RunStatus string

const (
	// RunStatusDraft indicates the run has been created but not simulated.
	RunStatusDraft RunStatus = "DRAFT"
	// RunStatusSimulated indicates balances have been analysed.
	RunStatusSimulated RunStatus = "SIMULATED"
	// RunStatusPosted indicates the run has posted a journal entry.
	RunStatusPosted RunStatus = "POSTED"
	// RunStatusFailed indicates that there was nothing to eliminate.
	RunStatusFailed RunStatus = "FAILED"
	// RunStatusReversed indicates that the journal entry was taken back.
	RunStatusReversed RunStatus = "REVERSED"
)

// Rule describes how to eliminate intercompany balances between two companies.
type Rule struct {
	ID              int64
	GroupID         *int64
	Name            string
	SourceCompanyID int64
	TargetCompanyID int64
	AccountSource   string
	AccountTarget   string
	MatchCriteria   map[string]any
	Active          bool
	CreatedBy       int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Run aggregates simulation/posting metadata for a rule + period.
type Run struct {
	ID           int64
	PeriodID     int64
	RuleID       int64
	Status       RunStatus
	CreatedBy    int64
	CreatedAt    time.Time
	SimulatedAt  *time.Time
	PostedAt     *time.Time
	JournalEntry *int64
	Summary      *SimulationSummary
	Rule         *Rule
}

// SimulationSummary stores computed balances to be rendered on UI.
type SimulationSummary struct {
	SourceBalance fx.Decimal `json:"source_balance"`
	TargetBalance fx.Decimal `json:"target_balance"`
	Eliminated    fx.Decimal `json:"eliminated"`
}

// PeriodView represents minimal accounting period metadata for UI forms.
type PeriodView struct {
	ID        int64
	LedgerID  int64
	Name      string
	StartDate time.Time
	EndDate   time.Time
}

// CreateRuleInput validates new elimination configuration.
// Choices are what a rule can be about.
type Choices struct {
	Groups, Companies []choices.Option
	Accounts          []choices.Option
}

// Company is the name of a company of a rule.
func (c Choices) Company(id int64) string {
	for _, company := range c.Companies {
		if company.ID == id {
			return company.Name
		}
	}
	return "#" + strconv.FormatInt(id, 10)
}

type CreateRuleInput struct {
	Companies       Reach
	GroupID         *int64
	Name            string
	SourceCompanyID int64
	TargetCompanyID int64
	AccountSource   string
	AccountTarget   string
	MatchCriteria   map[string]any
	ActorID         int64
}

// Validate ensures the request is coherent.
func (in CreateRuleInput) Validate() error {
	if strings.TrimSpace(in.Name) == "" {
		return ErrIncomplete
	}
	if in.SourceCompanyID == 0 || in.TargetCompanyID == 0 {
		return ErrIncomplete
	}
	if in.SourceCompanyID == in.TargetCompanyID {
		return ErrOneCompany
	}
	if strings.TrimSpace(in.AccountSource) == "" || strings.TrimSpace(in.AccountTarget) == "" {
		return ErrIncomplete
	}
	if in.ActorID == 0 {
		return ErrIncomplete
	}
	return nil
}

// UpdateRuleInput mutates existing rule metadata.
type UpdateRuleInput struct {
	Name          string
	AccountSource string
	AccountTarget string
	Active        bool
}

// Validate ensures update input remains valid.
func (in UpdateRuleInput) Validate() error {
	if strings.TrimSpace(in.Name) == "" {
		return ErrIncomplete
	}
	if strings.TrimSpace(in.AccountSource) == "" || strings.TrimSpace(in.AccountTarget) == "" {
		return ErrIncomplete
	}
	return nil
}

// CreateRunInput captures fields necessary to prepare a run.
type CreateRunInput struct {
	Companies Reach
	PeriodID  int64
	RuleID    int64
	ActorID   int64
}

// Validate ensures identifiers are supplied.
func (in CreateRunInput) Validate() error {
	if in.PeriodID == 0 || in.RuleID == 0 {
		return ErrIncomplete
	}
	if in.ActorID == 0 {
		return ErrIncomplete
	}
	return nil
}

// ErrGroupWithoutCompanies refuses a rule for a group that does not consolidate
// both of its companies.
var ErrGroupWithoutCompanies = errors.New("elimination: group does not hold both companies")

// ErrSeveralCurrencies refuses to compare the balances of companies that keep their books
// in different currencies: 100 rupiah are not 100 dollars.
var ErrSeveralCurrencies = errors.New("elimination: companies have different currencies")

// ErrIncomplete refuses a rule or run with something missing.
var ErrIncomplete = errors.New("elimination: something is missing")

// ErrOneCompany refuses a rule between a company and itself.
var ErrOneCompany = errors.New("elimination: companies must differ")

// ErrBalancesMoved refuses to post another amount than the one that was looked at.
var ErrBalancesMoved = errors.New("elimination: balances have changed since the simulation")

func init() {
	for err, message := range map[error]string{
		ErrIncomplete:      "Lengkapi semua isian / Fill in every field",
		ErrOneCompany:      "Pilih dua perusahaan yang berbeda / Choose two different companies",
		ErrBalancesMoved:   "Saldonya berubah sejak simulasi. Simulasikan lagi, periksa jumlahnya, lalu jurnal / The balances have changed since the simulation. Simulate again, check the amount, then post",
		ErrRuleNotFound:    "Aturan ini tidak ditemukan / This rule was not found",
		ErrRunNotFound:     "Eliminasi ini tidak ditemukan / This run was not found",
		ErrNoElimination:   "Tidak ada yang dapat dieliminasi: saldo kedua akun tidak berlawanan / There is nothing to eliminate: the balances of the two accounts are not opposite",
		ErrInvalidStatus:   "Eliminasi ini tidak dalam status yang sesuai; muat ulang halaman / This run is not in the right state for that; reload the page",
		ErrAccountNotFound: "Kode akun dalam aturan ini tidak ada / An account code of this rule does not exist",
		ErrPeriodNotFound:  "Pilih periode / Choose a period",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
	shared.RegisterUserSafeMessage(ErrSeveralCurrencies, "Kedua perusahaan memakai mata uang pembukuan yang berbeda, jadi saldonya tidak dapat dieliminasi otomatis / The two companies keep their books in different currencies, so their balances cannot be eliminated automatically")
	shared.RegisterUserSafeMessage(ErrGroupWithoutCompanies, "Grup ini tidak memuat kedua perusahaan / This group does not contain both companies")
}

// ErrRuleNotFound occurs when rule lookup fails.
var ErrRuleNotFound = errors.New("elimination: rule not found")

// ErrRunNotFound occurs when run lookup fails.
var ErrRunNotFound = errors.New("elimination: run not found")

// ErrNoElimination occurs when balances net to zero.
var ErrNoElimination = errors.New("elimination: nothing to eliminate")

// ErrInvalidStatus indicates that the transition isn't allowed.
var ErrInvalidStatus = errors.New("elimination: invalid run status")

// ErrAccountNotFound indicates the referenced account code is missing.
var ErrAccountNotFound = errors.New("elimination: account code not found")

// ErrPeriodNotFound indicates the accounting period is missing.
var ErrPeriodNotFound = errors.New("elimination: accounting period not found")

// String implements fmt.Stringer for debugging.
func (s RunStatus) String() string {
	return string(s)
}

// FormatMemo renders a consistent memo for posted journals.
func FormatMemo(rule Rule, period PeriodView) string {
	return fmt.Sprintf("Elimination %s - %s", rule.Name, period.Name)
}

// Reach is the set of companies a request may move balances between.
type Reach struct {
	Active int64   // the company the user works in, one side of every rule
	All    []int64 // the companies the user may work in
}

func (r Reach) list() []int64 {
	if r.All == nil {
		return []int64{}
	}
	return r.All
}

// Within reports whether both sides of the rule are within reach. Someone who
// works in one side only must not see or post the other.
func (r Rule) Within(reach Reach) bool {
	return slices.Contains(reach.All, r.SourceCompanyID) && slices.Contains(reach.All, r.TargetCompanyID) &&
		(r.SourceCompanyID == reach.Active || r.TargetCompanyID == reach.Active)
}
