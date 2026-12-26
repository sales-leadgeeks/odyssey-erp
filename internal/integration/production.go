package integration

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
)

// Accounts of what a production order costs besides its material.
const (
	workAbsorbed       = "manufacturing.work.absorbed"
	subcontractCost    = "manufacturing.subcontract.cost"
	productionVariance = "manufacturing.variance"
)

// mapped says whether a company has an account for a posting of the stock.
func (h *Hooks) mapped(ctx context.Context, companyID int64, key string) (bool, error) {
	_, err := h.mappingRepo.Get(ctx, companyID, "INVENTORY", key)
	if errors.Is(err, shared.ErrMappingNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ProductionCosts says what a company books in the cost of its goods: the minutes at its workplaces, and what suppliers do
// at a step. Each takes an account of its own and the one for differences, so that an order can always be closed. With one
// of them missing it stays out of the cost.
func (h *Hooks) ProductionCosts(ctx context.Context, tx pgx.Tx, companyID int64) (work, suppliers, differences bool, err error) {
	if h.ledgerReady() != nil {
		return false, false, false, nil
	}
	h = h.on(tx)
	if differences, err = h.mapped(ctx, companyID, productionVariance); err != nil || !differences {
		return false, false, false, err
	}
	if work, err = h.mapped(ctx, companyID, workAbsorbed); err != nil {
		return false, false, false, err
	}
	suppliers, err = h.mapped(ctx, companyID, subcontractCost)
	return work, suppliers, differences, err
}

// PostWorkToWIP adds the minutes of a report, or what a supplier has done, to work in progress. A negative amount takes it
// back.
func (h *Hooks) PostWorkToWIP(ctx context.Context, tx pgx.Tx, costID, actorID int64, amount float64, supplier bool) error {
	debit, credit, memo := "manufacturing.wip.inventory", workAbsorbed, "Work in progress, minutes %d"
	if supplier {
		credit, memo = subcontractCost, "Work in progress, supplier %d"
	}
	if amount < 0 {
		debit, credit, amount = credit, debit, -amount
	}
	return h.postPair(ctx, tx, document{"MRP.WORK", fmt.Sprintf("MRP-WORK:%d", costID), fmt.Sprintf(memo, costID), ownerOfWork, costID}, time.Now(), actorID, amount, "INVENTORY", debit, credit, 0, 0)
}

// PostProductionVariance takes out of work in progress what is left of an order that closes: cents of rounding, and work
// that no goods have taken. A negative amount goes in.
func (h *Hooks) PostProductionVariance(ctx context.Context, tx pgx.Tx, orderID, actorID int64, amount float64) error {
	debit, credit := productionVariance, "manufacturing.wip.inventory"
	if amount < 0 {
		debit, credit, amount = credit, debit, -amount
	}
	return h.postPair(ctx, tx, document{"MRP.VARIANCE", fmt.Sprintf("MRP-VARIANCE:%d", orderID), fmt.Sprintf("Left of production order %d", orderID), ownerOfOrder, orderID}, time.Now(), actorID, amount, "INVENTORY", debit, credit, 0, 0)
}

// forProduction says whether an order for a service is for a step of production, whose cost has gone or will go to work in
// progress. The invoice then settles the account that the step was credited to.
func (h *Hooks) forProduction(ctx context.Context, tx pgx.Tx, poID int64) (bool, error) {
	var linked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mrp_subcontract_operations s JOIN pos o ON o.id=s.po_id AND o.company_id=s.company_id WHERE s.po_id=$1 AND s.company_id=$2)`, poID, h.company).Scan(&linked); err != nil || !linked {
		return false, err
	}
	return h.mapped(ctx, h.company, subcontractCost)
}
