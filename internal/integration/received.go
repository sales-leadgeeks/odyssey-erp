package integration

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

func clearingDocument(id, receiptID int64, number string) document {
	return document{"PROCUREMENT.GRIR_CLEARING", fmt.Sprintf("GRIRCLEAR:%d", id), "Goods received not invoiced, " + number, ownerOfReceipt, receiptID}
}

// PostClearingTx takes what an order has left off the account of goods received and not invoiced: more than was invoiced is
// a gain, less a loss.
func (h *Hooks) PostClearingTx(ctx context.Context, tx pgx.Tx, id, receiptID int64, number, left string, day time.Time, actorID int64) error {
	amount, err := fx.ParseDecimal(left)
	if err != nil {
		return err
	}
	return h.postWithDifference(ctx, tx, clearingDocument(id, receiptID, number), day, actorID, func(h *Hooks) ([]journals.PostingLineInput, error) {
		received, err := h.resolveAccount(ctx, "GRN", "grn.grir")
		if err != nil {
			return nil, err
		}
		variance, err := h.resolveAccount(ctx, "GRN", "grn.variance")
		return []journals.PostingLineInput{debitOf(received, amount), debitOf(variance, fx.Decimal{}.Sub(amount))}, err
	})
}

// UndoClearingTx reverses the journal of a clearing.
func (h *Hooks) UndoClearingTx(ctx context.Context, tx pgx.Tx, id, receiptID int64, day time.Time, actorID int64) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	d := clearingDocument(id, receiptID, "")
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, day)
	if err != nil {
		return err
	}
	_, err = ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: whose.Company, SourceModule: d.module, SourceID: d.sourceID(), PeriodID: period.ID, Date: day, Memo: "Clearing taken back", PostedBy: actorID})
	return err
}
