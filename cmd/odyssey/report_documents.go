package main

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/report"
)

// reportDocuments reads the documents that /report prints from their modules.
type reportDocuments struct {
	pool     *pgxpool.Pool
	stock    *inventory.Service
	receipts *procurement.Service
}

// stockCardRows is what a printed stock card holds, the latest movements.
const stockCardRows = 2000

// StockCard implements report.Documents.
func (d reportDocuments) StockCard(ctx context.Context, companyID, warehouseID, productID int64, from, to time.Time) (report.StockCard, error) {
	card := report.StockCard{From: from, To: to}
	err := d.pool.QueryRow(ctx, `SELECT c.name,w.name,p.sku||' — '||p.name FROM warehouses w JOIN branches b ON b.id=w.branch_id JOIN companies c ON c.id=b.company_id JOIN products p ON p.company_id=c.id OR p.company_id IS NULL
		WHERE c.id=$1 AND w.id=$2 AND p.id=$3`, companyID, warehouseID, productID).Scan(&card.Company, &card.Warehouse, &card.Product)
	if errors.Is(err, pgx.ErrNoRows) {
		return card, shared.ErrNotFound
	}
	if err != nil {
		return card, err
	}
	filter := inventory.StockCardFilter{WarehouseID: warehouseID, ProductID: productID, From: from, Limit: stockCardRows + 1}
	if !to.IsZero() {
		filter.To = to.AddDate(0, 0, 1).Add(-time.Nanosecond)
	}
	entries, err := d.stock.GetStockCard(ctx, filter)
	if err != nil {
		return card, err
	}
	if card.More = len(entries) > stockCardRows; card.More {
		entries = entries[1:]
	}
	for _, e := range entries {
		card.Entries = append(card.Entries, report.StockEntry{Code: e.TxCode, Type: string(e.TxType), Note: e.Note, PostedAt: e.PostedAt, QtyIn: e.QtyIn, QtyOut: e.QtyOut, BalanceQty: e.BalanceQty, UnitCost: e.UnitCost})
	}
	return card, nil
}

// Receipt implements report.Documents.
func (d reportDocuments) Receipt(ctx context.Context, companyID int64, number string) (report.Receipt, error) {
	var id int64
	var company string
	err := d.pool.QueryRow(ctx, `SELECT g.id,c.name FROM grns g JOIN warehouses w ON w.id=g.warehouse_id JOIN branches b ON b.id=w.branch_id JOIN companies c ON c.id=COALESCE(g.company_id,b.company_id) WHERE c.id=$1 AND g.number=$2 ORDER BY g.id LIMIT 1`, companyID, number).Scan(&id, &company)
	if errors.Is(err, pgx.ErrNoRows) {
		return report.Receipt{}, shared.ErrNotFound
	}
	if err != nil {
		return report.Receipt{}, err
	}
	doc, err := d.receipts.GRNDocument(ctx, companyID, id)
	if err != nil {
		return report.Receipt{}, err
	}
	receipt := report.Receipt{Company: company, Number: doc.GRN.Number, Status: string(doc.GRN.Status), Supplier: doc.Supplier, Warehouse: doc.Warehouse, Order: doc.PONumber, Currency: doc.Currency, Note: doc.GRN.Note, ReceivedAt: doc.GRN.ReceivedAt}
	for _, line := range doc.Lines {
		receipt.Lines = append(receipt.Lines, report.ReceiptLine(line))
	}
	return receipt, nil
}
