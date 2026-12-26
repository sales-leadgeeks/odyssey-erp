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

// PostRevaluationTx posts what a run changes at the end of its month, and the opposite on the next day.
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
	var lines, back []journals.PostingLineInput
	places := map[int64]int{}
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

// UndoRevaluationTx reverses both journals of a run on their days.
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
	for i, d := range revaluationDocuments(p.RunID) {
		if _, err := ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: p.CompanyID, SourceModule: d.module, SourceID: d.sourceID(), PeriodID: periods[i], Date: days[i], Memo: "Revaluation undone", PostedBy: p.ActorID}); err != nil && !errors.Is(err, shared.ErrJournalNotFound) {
			return err
		}
	}
	return nil
}
