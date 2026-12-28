package integration

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/revaluation"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// revaluationDocuments are the journal of a run, and that of the next day which takes it back.
func revaluationDocuments(runID int64) [2]document {
	key := fmt.Sprintf("FX_REVALUATION:%d", runID)
	run := document{"FX.REVALUATION", key, "Revaluation of foreign currency", "", 0}
	back := document{"FX.REVALUATION.BACK", key, "Revaluation of the month before taken back", "", 0}
	return [2]document{run, back}
}

// bankRevaluation is the journal for money in the bank, which stays.
func bankRevaluation(runID int64) document {
	return document{"FX.REVALUATION.BANK", fmt.Sprintf("FX_REVALUATION:%d", runID), "Revaluation of bank accounts in foreign currency", "", 0}
}

// monthsOf returns the open periods of the last day of a month and of the day after it.
func (h *Hooks) monthsOf(ctx context.Context, companyID int64, last time.Time) (periods [2]int64, days [2]time.Time, err error) {
	days = [2]time.Time{last, last.AddDate(0, 0, 1)}
	for i, day := range days {
		period, err := h.periodRepo.FindOpenPeriodByDate(ctx, companyID, day)
		if errors.Is(err, shared.ErrInvalidPeriod) {
			return periods, days, revaluation.ErrMonths
		}
		if err != nil {
			return periods, days, err
		}
		periods[i] = period.ID
	}
	return periods, days, nil
}

// PostRevaluationTx posts what a run changes at the end of its month, and for documents the opposite on the next day.
func (h *Hooks) PostRevaluationTx(ctx context.Context, tx pgx.Tx, p revaluation.Posting) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	h.company = p.CompanyID
	periods, days, err := h.monthsOf(ctx, p.CompanyID, p.Day)
	if err != nil {
		return err
	}
	if err := h.revalueBanks(ctx, tx, p, periods[0]); err != nil {
		return err
	}
	var lines, back []journals.PostingLineInput
	places := map[int64]int{}
	for _, advance := range p.Advances { // on the accounts that have them
		if place, known := places[advance.Account]; known {
			sum := lines[place].DebitDecimal.Sub(lines[place].CreditDecimal).Add(advance.Difference)
			lines[place], back[place] = debitOf(advance.Account, sum), debitOf(advance.Account, fx.Decimal{}.Sub(sum))
			continue
		}
		places[advance.Account] = len(lines)
		lines, back = append(lines, debitOf(advance.Account, advance.Difference)), append(back, debitOf(advance.Account, fx.Decimal{}.Sub(advance.Difference)))
	}
	for _, part := range []struct {
		module, key string
		debit       fx.Decimal
	}{
		{"AR", "ar.invoice.ar", p.Receivables}, {"AR", "ar.payment.ar", p.CustomerMoney}, {"AP", "ap.invoice.ap", p.Payables}, {"AP", "ap.payment.ap", p.SupplierMoney},
		{"FX", "fx.revaluation.gain", fx.Decimal{}.Sub(p.Gain)}, {"FX", "fx.revaluation.loss", p.Loss},
	} {
		if part.debit.IsZero() {
			continue
		}
		account, err := h.resolveAccount(ctx, part.module, part.key)
		if err != nil {
			return err
		}
		if place, known := places[account]; known && part.module != "FX" { // invoices and money mostly share theirs
			sum := lines[place].DebitDecimal.Sub(lines[place].CreditDecimal).Add(part.debit)
			lines[place], back[place] = debitOf(account, sum), debitOf(account, fx.Decimal{}.Sub(sum))
			continue
		}
		places[account] = len(lines)
		lines, back = append(lines, debitOf(account, part.debit)), append(back, debitOf(account, fx.Decimal{}.Sub(part.debit)))
	}
	for i, side := range [][]journals.PostingLineInput{lines, back} {
		used := side[:0]
		for _, line := range side {
			if !line.DebitDecimal.IsZero() || !line.CreditDecimal.IsZero() {
				used = append(used, line)
			}
		}
		if len(used) == 0 {
			return nil // the rates have not changed
		}
		d := revaluationDocuments(p.RunID)[i]
		if err := h.postTx(ctx, tx, journals.PostingInput{CompanyID: p.CompanyID, PeriodID: periods[i], Date: days[i], SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: p.ActorID, Lines: used}); err != nil {
			return err
		}
	}
	return nil
}

// revalueBanks posts what money in the bank has gained or lost, on the accounts of the ledger that have it.
func (h *Hooks) revalueBanks(ctx context.Context, tx pgx.Tx, p revaluation.Posting, period int64) error {
	var lines []journals.PostingLineInput
	total := map[string]fx.Decimal{}
	for _, bank := range p.Banks {
		if bank.Difference.IsZero() {
			continue
		}
		key := "gain"
		if bank.Difference.Cmp(fx.Decimal{}) < 0 {
			key = "loss"
		}
		lines, total[key] = append(lines, debitOf(bank.Account, bank.Difference)), total[key].Sub(bank.Difference)
	}
	if len(lines) == 0 {
		return nil
	}
	for _, key := range []string{"gain", "loss"} {
		if total[key].IsZero() {
			continue
		}
		account, err := h.resolveAccount(ctx, "FX", "fx.revaluation."+key)
		if err != nil {
			return err
		}
		lines = append(lines, debitOf(account, total[key]))
	}
	d := bankRevaluation(p.RunID)
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: p.CompanyID, PeriodID: period, Date: p.Day, SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: p.ActorID, Lines: lines})
}

// UndoRevaluationTx reverses the journals of a run on their days.
func (h *Hooks) UndoRevaluationTx(ctx context.Context, tx pgx.Tx, p revaluation.Posting) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	periods, days, err := h.monthsOf(ctx, p.CompanyID, p.Day)
	if err != nil {
		return err
	}
	documents := revaluationDocuments(p.RunID)
	for i, d := range append([]document{bankRevaluation(p.RunID)}, documents[:]...) {
		i = max(i-1, 0) // that of the bank accounts has the day of the first
		if _, err := ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: p.CompanyID, SourceModule: d.module, SourceID: d.sourceID(), PeriodID: periods[i], Date: days[i], Memo: "Revaluation undone", PostedBy: p.ActorID}); err != nil && !errors.Is(err, shared.ErrJournalNotFound) {
			return err
		}
	}
	return nil
}
