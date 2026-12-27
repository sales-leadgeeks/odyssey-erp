package integration

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/freight"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// FreightAccounts are the accounts for freight that a company has chosen.
func (h *Hooks) FreightAccounts(ctx context.Context, tx pgx.Tx, companyID int64) (freight.Accounts, error) {
	var accounts freight.Accounts
	if h.ledgerReady() != nil {
		return accounts, nil
	}
	h = h.on(tx)
	h.company = companyID
	for _, choice := range []struct {
		module, key string
		account     *int64
	}{
		{"FREIGHT", "freight.accrued", &accounts.Accrued}, {"FREIGHT", "freight.difference", &accounts.Difference}, {"FREIGHT", "freight.expense", &accounts.Expense}, {"FREIGHT", "freight.own", &accounts.Own},
		{"GRN", "grn.inventory", &accounts.Received}, {"INVENTORY", "inventory.adjustment.inventory", &accounts.Stock},
	} {
		account, err := h.resolveAccount(ctx, choice.module, choice.key)
		if err != nil && !errors.Is(err, shared.ErrMappingNotFound) {
			return accounts, err
		}
		*choice.account = account
	}
	return accounts, nil
}

// MaterialInProgress says how much of a product in a warehouse open production orders hold, and in which account that is.
// A company without an account for it has it in that of the stock.
func (h *Hooks) MaterialInProgress(ctx context.Context, tx pgx.Tx, companyID, warehouseID, productID int64) (fx.Decimal, int64, error) {
	if h.ledgerReady() != nil {
		return fx.Decimal{}, 0, nil
	}
	held, err := materialHeld(ctx, tx, warehouseID, productID)
	if err != nil || held <= 0 {
		return fx.Decimal{}, 0, err
	}
	h = h.on(tx)
	h.company = companyID
	account, err := h.resolveAccount(ctx, "INVENTORY", "manufacturing.wip.inventory")
	if errors.Is(err, shared.ErrMappingNotFound) {
		return fx.Decimal{}, 0, nil
	}
	return fx.Exact(held), account, err
}

// PostFreight posts a journal of a freight charge today, on the transaction that changes the charge and the stock. Unlike
// postTx it reports a journal that is there already: the stock must not change again.
func (h *Hooks) PostFreight(ctx context.Context, tx pgx.Tx, entry freight.Entry) error {
	if err := h.ledgerReady(); err != nil {
		return err
	}
	ledger, ok := h.ledger.(TransactionalLedger)
	if !ok {
		return errors.New("integration: ledger does not support caller transaction")
	}
	h = h.on(tx)
	now := time.Now()
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, entry.CompanyID, now)
	if err != nil {
		return err
	}
	lines := make([]journals.PostingLineInput, 0, len(entry.Lines))
	for _, line := range entry.Lines {
		posting := debitOf(line.AccountID, line.Amount)
		if posting.BranchID, posting.Warehouse, err = h.place(ctx, tx, entry.CompanyID, line.WarehouseID); err != nil {
			return err
		}
		lines = append(lines, posting)
	}
	memo := "Freight " + entry.Number
	if entry.Undo {
		memo = "Freight undone " + entry.Number
	}
	if _, err := ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: entry.CompanyID, PeriodID: period.ID, Date: now, SourceModule: freight.Module, SourceID: entry.SourceID(), Memo: memo, PostedBy: entry.ActorID, Lines: lines}); err != nil {
		return fmt.Errorf("integration: post freight %s: %w", entry.Number, err)
	}
	return nil
}

// place is the branch of a warehouse of a company, and the warehouse; nothing for none.
func (h *Hooks) place(ctx context.Context, tx pgx.Tx, companyID, warehouseID int64) (branch, warehouse *int64, err error) {
	if warehouseID == 0 {
		return nil, nil, nil
	}
	of, err := h.booksOf(ctx, tx, ownerOfWarehouse, warehouseID)
	if err == nil && of.Company != companyID {
		err = fmt.Errorf("integration: warehouse %d: %w", warehouseID, shared.ErrCompanyRequired)
	}
	return of.Branch, of.Warehouse, err
}

// billedFreight returns what a supplier invoice for freight settles: each charge of it in the account and in the place where
// it has waited since it was posted. What the invoice is more or less than that is a difference.
func (h *Hooks) billedFreight(ctx context.Context, tx pgx.Tx, invoiceID int64, net float64) ([]journals.PostingLineInput, error) {
	// Whoever undoes a charge waits for the invoice, and the other way round.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM freight_charges WHERE id IN (SELECT l.freight_charge_id FROM ap_invoice_lines l WHERE l.ap_invoice_id=$1) ORDER BY id FOR UPDATE`, invoiceID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT c.status,COALESCE(c.credit_account_id,0),COALESCE(a.warehouse_id,c.warehouse_id,0),COALESCE(a.amount,c.base_amount,0)::text
		FROM ap_invoice_lines l JOIN freight_charges c ON c.id=l.freight_charge_id LEFT JOIN LATERAL (SELECT a.warehouse_id,SUM(a.amount) AS amount FROM freight_allocations a WHERE a.charge_id=c.id GROUP BY 1) a ON TRUE
		WHERE l.ap_invoice_id=$1 AND l.quantity>0 ORDER BY c.id,3`, invoiceID)
	if err != nil {
		return nil, err
	}
	var status, text string
	var account, warehouse int64
	var parts []freight.Line
	if _, err := pgx.ForEachRow(rows, []any{&status, &account, &warehouse, &text}, func() error {
		amount, err := fx.ParseDecimal(text)
		if err == nil && (status != string(freight.FreightChargeStatusPosted) || account == 0) {
			err = errors.New("integration: a freight charge of the invoice is not posted")
		}
		parts = append(parts, freight.Line{AccountID: account, WarehouseID: warehouse, Amount: amount})
		return err
	}); err != nil {
		return nil, err
	}
	difference := fx.Exact(net)
	var lines []journals.PostingLineInput
	for _, part := range parts {
		posting := debitOf(part.AccountID, part.Amount)
		if posting.BranchID, posting.Warehouse, err = h.place(ctx, tx, h.company, part.WarehouseID); err != nil {
			return nil, err
		}
		lines, difference = append(lines, posting), difference.Sub(part.Amount)
	}
	if !difference.IsZero() {
		account, err := h.resolveAccount(ctx, "FREIGHT", "freight.difference")
		if err != nil {
			return nil, err
		}
		lines = append(lines, debitOf(account, difference))
	}
	return lines, nil
}

// isFreight reports whether a supplier invoice is for freight charges.
func isFreight(ctx context.Context, tx pgx.Tx, invoiceID int64) (freight bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ap_invoice_lines WHERE ap_invoice_id=$1 AND freight_charge_id IS NOT NULL)`, invoiceID).Scan(&freight)
	return freight, err
}
