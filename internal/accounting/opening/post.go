package opening

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	acctshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// memos are the entries, in their order, with what they are called.
var memos = []struct{ part, memo string }{
	{"accounts", "Opening balances"}, {"receivables", "Opening balances: receivables"}, {"payables", "Opening balances: payables"}, {"customer_advances", "Opening balances: advances of customers"}, {"supplier_advances", "Opening balances: advances to suppliers"}, {"stock", "Opening balances: stock"}, {"assets", "Opening balances: fixed assets"},
}

func moduleOf(part string) string { return "OPENING." + strings.ToUpper(part) }

// The records of the parts: $1 company, $2 opening, and mostly $3 the moment on the opening day and $4 who posts. An
// invoice is there as posted from the start, so nothing takes it for a sale of today.
const (
	newReceivables = `INSERT INTO ar_invoices(number,customer_id,company_id,currency,subtotal,tax_amount,total,status,due_at,issued_on,posted_at,posted_by,created_by,base_currency,original_currency_amount,base_amount,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,opening_id)
		SELECT o.number,o.customer_id,o.company_id,o.currency,o.amount,0,o.amount,'POSTED',(o.due_on+TIME '12:00') AT TIME ZONE 'Asia/Jakarta',o.issued_on,$3::timestamptz,$4,p.created_by,m.base_currency,o.amount,o.base_amount,o.rate,p.day,CASE WHEN o.currency=m.base_currency THEN 'INTERNAL' ELSE 'OPENING' END,NOW(),o.opening_id
		FROM opening_invoices o JOIN company_openings p ON p.id=o.opening_id AND p.company_id=o.company_id JOIN companies m ON m.id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ar' ORDER BY o.id`
	newPayables = `INSERT INTO ap_invoices(number,supplier_document_number,supplier_id,company_id,currency,subtotal,tax_amount,total,status,issued_at,due_at,posted_at,posted_by,created_by,base_currency,original_currency_amount,base_amount,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,opening_id)
		SELECT next_document_number('ap_invoices','number',o.company_id,'BILL',TO_CHAR(p.day,'YYMM'),5),o.number,o.supplier_id,o.company_id,o.currency,o.amount,0,o.amount,'POSTED',o.issued_on,o.due_on,$3::timestamptz,$4,p.created_by,m.base_currency,o.amount,o.base_amount,o.rate,p.day,CASE WHEN o.currency=m.base_currency THEN 'INTERNAL' ELSE 'OPENING' END,NOW(),o.opening_id
		FROM opening_invoices o JOIN company_openings p ON p.id=o.opening_id AND p.company_id=o.company_id JOIN companies m ON m.id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ap' ORDER BY o.id`
	// An advance came or went in the old books, so no bank account here has it. It counts from the opening day. The payment is
	// with VAT, as invoices will use it; that VAT is on no account here, and has no tax record but that of its use.
	newFromCustomers = `INSERT INTO ar_payments(number,customer_id,company_id,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,advance_account_id,opening_id,vat,vat_base,vat_account_id)
		SELECT o.number,o.customer_id,o.company_id,o.amount+o.vat,o.amount+o.vat,o.base_amount+ROUND(o.vat*o.rate),$3::timestamptz,'OPENING',TO_CHAR(o.paid_on,'YYYY-MM-DD'),$4,o.currency,m.base_currency,o.rate,p.day,CASE WHEN o.currency=m.base_currency THEN 'INTERNAL' ELSE 'OPENING' END,NOW(),$5,o.opening_id,o.vat,ROUND(o.vat*o.rate),CASE WHEN o.vat>0 THEN $6::bigint END
		FROM opening_advances o JOIN company_openings p ON p.id=o.opening_id AND p.company_id=o.company_id JOIN companies m ON m.id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ar' ORDER BY o.id`
	newToSuppliers = `INSERT INTO ap_payments(number,supplier_id,company_id,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,advance_account_id,opening_id,vat,vat_base,vat_account_id)
		SELECT o.number,o.supplier_id,o.company_id,o.amount+o.vat,o.amount+o.vat,o.base_amount+ROUND(o.vat*o.rate),p.day,'OPENING',TO_CHAR(o.paid_on,'YYYY-MM-DD'),$3,o.currency,m.base_currency,o.rate,p.day,CASE WHEN o.currency=m.base_currency THEN 'INTERNAL' ELSE 'OPENING' END,NOW(),$4,o.opening_id,o.vat,ROUND(o.vat*o.rate),CASE WHEN o.vat>0 THEN $5::bigint END
		FROM opening_advances o JOIN company_openings p ON p.id=o.opening_id AND p.company_id=o.company_id JOIN companies m ON m.id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ap' ORDER BY o.id`
	// The monthly run does one month and never an earlier one. The opening month is done, so it goes on with the next.
	newAssets = `INSERT INTO fixed_assets(company_id,category_id,number,name,acquisition_date,in_service_date,acquisition_cost,residual_value,useful_life_months,accumulated_depreciation,last_depreciated_on,status,opening_id)
		SELECT o.company_id,o.category_id,o.number,o.name,o.acquired_on,o.in_service_on,o.cost,o.residual,o.life_months,o.depreciated,CASE WHEN o.in_service_on<=p.day THEN DATE_TRUNC('month',p.day)::date END,CASE WHEN o.depreciated>=o.cost-o.residual THEN 'FULLY_DEPRECIATED' ELSE 'ACTIVE' END,o.opening_id
		FROM opening_assets o JOIN company_openings p ON p.id=o.opening_id AND p.company_id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY o.id`
	newBanks = `WITH kept AS (UPDATE opening_banks o SET before=b.initial_balance FROM bank_accounts b WHERE b.id=o.bank_account_id AND b.company_id=o.company_id AND o.company_id=$1 AND o.opening_id=$2 RETURNING o.bank_account_id,o.amount,o.opening_id)
		UPDATE bank_accounts b SET initial_balance=k.amount,initial_on=p.day,updated_at=NOW() FROM kept k JOIN company_openings p ON p.id=k.opening_id WHERE b.id=k.bank_account_id AND b.company_id=$1`
	newLeave = `INSERT INTO hr_leave_balances(employee_id,leave_type_id,year,entitled,used) SELECT o.employee_id,o.leave_type_id,o.year,o.entitled,o.used FROM opening_leave o WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY o.employee_id,o.leave_type_id,o.year`
)

// Post makes the records and the entries of the draft that somebody has looked at, all of them or none.
func (s *Service) Post(ctx context.Context, who Who, version int) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		o, err := one(ctx, tx, lockedOpening, who.CompanyID)
		if err != nil {
			return err
		}
		if !o.Draft() {
			return ErrPosted
		}
		if o.Version != version {
			return ErrMeanwhile
		}
		if !o.MayPost(who.UserID) {
			return ErrSamePair
		}
		// Statements that are imported now wait, or the amounts of the accounts would be compared too early.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bank_accounts b WHERE b.company_id=$1 ORDER BY b.id FOR UPDATE`, who.CompanyID); err != nil {
			return err
		}
		l, err := s.look(ctx, tx, who.CompanyID, o)
		if err != nil {
			return err
		}
		if !l.Ready {
			return ErrNotReady
		}
		at := noon(o.Day)
		for _, step := range []struct {
			query string
			args  []any
		}{{newReceivables, []any{who.CompanyID, o.ID, at, who.UserID}}, {newPayables, []any{who.CompanyID, o.ID, at, who.UserID}}, {newFromCustomers, []any{who.CompanyID, o.ID, at, who.UserID, l.accounts.fromCustomers, l.accounts.vatOut}}, {newToSuppliers, []any{who.CompanyID, o.ID, who.UserID, l.accounts.toSuppliers, l.accounts.vatIn}}, {newAssets, []any{who.CompanyID, o.ID}}, {newBanks, []any{who.CompanyID, o.ID}}, {newLeave, []any{who.CompanyID, o.ID}}} {
			if _, err := tx.Exec(ctx, step.query, step.args...); err != nil {
				return err
			}
		}
		goods, err := goodsOf(ctx, tx, who, o)
		if err != nil {
			return err
		}
		if len(goods) > 0 {
			if err := s.stock.PostOpeningTx(ctx, tx, at, goods); err != nil {
				return err
			}
		}
		if err := s.entries(ctx, tx, who, l); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE company_openings SET status='POSTED',posted_by=$3,posted_at=CLOCK_TIMESTAMP() WHERE id=$1 AND company_id=$2`, o.ID, who.CompanyID, who.UserID); err != nil {
			return err
		}
		counts := map[string]any{"day": o.Day.Format(time.DateOnly), "one_person_did_both": o.ChangedBy == who.UserID}
		for _, state := range l.States {
			counts[state.Part.Key] = state.Rows
		}
		return s.note(ctx, tx, who, o.ID, "opening_balance.post", counts)
	})
	// Somebody has made a record with one of the numbers since the rows were compared.
	var refused *pgconn.PgError
	if errors.As(err, &refused) && (refused.Code == "23505" || refused.Code == "23503") {
		return errors.Join(ErrMeanwhile, err)
	}
	if errors.Is(err, acctshared.ErrInvalidPeriod) || errors.Is(err, inventory.ErrMovedBefore) {
		return errors.Join(ErrNotReady, err)
	}
	return err
}

// goodsOf are the rows of the stock as movements, each with a code of its own.
func goodsOf(ctx context.Context, tx pgx.Tx, who Who, o Opening) ([]inventory.InboundInput, error) {
	rows, err := tx.Query(ctx, `SELECT o.id,o.warehouse_id,o.product_id,o.lot,o.expiry,o.serials,o.quantity::float8,ROUND(o.value/o.quantity,4)::float8 FROM opening_stock o WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY o.id`, who.CompanyID, o.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (inventory.InboundInput, error) {
		in := inventory.InboundInput{Note: "Saldo awal / Opening balance", ActorID: who.UserID, RefID: o.Key.String()}
		var id int64
		err := row.Scan(&id, &in.WarehouseID, &in.ProductID, &in.LotNumber, &in.ExpiryDate, &in.SerialNumbers, &in.Qty, &in.UnitCost)
		in.Code = fmt.Sprintf("OPEN-%s-%d", o.Key, id)
		return in, err
	})
}

// entries posts each part against the account for opening balances, which has nothing left when all are done.
func (s *Service) entries(ctx context.Context, tx pgx.Tx, who Who, l Look) error {
	if err := periods.Hold(ctx, tx, who.CompanyID, l.Day); err != nil {
		return err
	}
	period, err := periods.NewRepository(tx).FindOpenPeriodByDate(ctx, who.CompanyID, l.Day)
	if err != nil {
		return err
	}
	a := l.accounts
	rows, err := tx.Query(ctx, `WITH `+details+`SELECT x.part,x.account_id,SUM(x.amount)::text FROM (SELECT part,account_id,amount FROM detail UNION ALL SELECT 'accounts',b.account_id,b.amount FROM book b WHERE b.account_id NOT IN (SELECT c.id FROM controls c)) x
		GROUP BY 1,2 HAVING SUM(x.amount)<>0 ORDER BY 1,3 DESC,2`, who.CompanyID, l.ID, a.receivable, a.payable, a.stock, a.fromCustomers, a.toSuppliers)
	if err != nil {
		return err
	}
	lines, sums := map[string][]journals.PostingLineInput{}, map[string]fx.Decimal{}
	var part, text string
	var account int64
	if _, err := pgx.ForEachRow(rows, []any{&part, &account, &text}, func() error {
		amount, err := fx.ParseDecimal(text)
		lines[part], sums[part] = append(lines[part], lineOf(account, amount)), sums[part].Add(amount)
		return err
	}); err != nil {
		return err
	}
	var left fx.Decimal
	for _, entry := range memos {
		if len(lines[entry.part]) == 0 {
			continue
		}
		if !sums[entry.part].IsZero() {
			lines[entry.part] = append(lines[entry.part], linesOf(a.clearing, zero.Sub(sums[entry.part]))...)
		}
		left = left.Add(sums[entry.part])
		if _, err := s.ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: who.CompanyID, PeriodID: period.ID, Date: l.Day, SourceModule: moduleOf(entry.part), SourceID: l.Key, Memo: entry.memo, PostedBy: who.UserID, OpenPeriodOnly: true, Lines: lines[entry.part]}); err != nil {
			return fmt.Errorf("opening: entry of %s: %w", entry.part, err)
		}
	}
	if !left.IsZero() {
		return fmt.Errorf("%w: %s is left on the account for opening balances", ErrNotReady, left)
	}
	return nil
}

// largest is what a line of the ledger can hold.
var largest = fx.MustDecimal("999999999999.99")

// linesOf are as many lines as an amount needs: all accounts of a part together can be more than one line holds.
func linesOf(account int64, amount fx.Decimal) (lines []journals.PostingLineInput) {
	step := largest
	if amount.Cmp(zero) < 0 {
		step = zero.Sub(largest)
	}
	for amount.Cmp(largest) > 0 || amount.Cmp(zero.Sub(largest)) < 0 {
		lines, amount = append(lines, lineOf(account, step)), amount.Sub(step)
	}
	return append(lines, lineOf(account, amount))
}

func lineOf(account int64, amount fx.Decimal) journals.PostingLineInput {
	if amount.Cmp(zero) < 0 {
		return journals.PostingLineInput{AccountID: account, CreditDecimal: zero.Sub(amount)}
	}
	return journals.PostingLineInput{AccountID: account, DebitDecimal: amount}
}

// uses says what has used the records of an opening: $1 company, $2 opening. Each answers with what it is, in both
// languages, and names the record. An advance whose use was taken back is as it was, also in the ledger. VAT that
// came with its use, tax that was withheld, and money that was paid back and came again, keep their records.
const uses = `WITH o AS (SELECT * FROM company_openings WHERE company_id=$1 AND id=$2),
	ar AS (SELECT i.* FROM ar_invoices i JOIN o ON o.id=i.opening_id WHERE i.company_id=$1),
	ap AS (SELECT i.* FROM ap_invoices i JOIN o ON o.id=i.opening_id WHERE i.company_id=$1),
	asset AS (SELECT f.id,f.number,f.status,f.last_depreciated_on,f.accumulated_depreciation,f.acquisition_cost,x.depreciated,x.cost,o.day FROM fixed_assets f JOIN o ON o.id=f.opening_id JOIN opening_assets x ON x.opening_id=o.id AND x.number=f.number WHERE f.company_id=$1)
	SELECT u.what,u.name FROM (
		SELECT 1 AS place,'Pembayaran atas faktur / A payment of invoice' AS what,i.number AS name FROM ar i WHERE i.status<>'POSTED' OR EXISTS (SELECT 1 FROM ar_payments p WHERE p.ar_invoice_id=i.id) OR EXISTS (SELECT 1 FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id WHERE a.ar_invoice_id=i.id GROUP BY p.id HAVING SUM(a.amount)<>0 OR p.opening_id IS DISTINCT FROM i.opening_id)
		UNION ALL SELECT 1,'Nota kredit atas faktur / A credit note on invoice',i.number FROM ar i WHERE EXISTS (SELECT 1 FROM ar_credit_notes n WHERE n.ar_invoice_id=i.id)
		UNION ALL SELECT 1,'Pembayaran online atas faktur / An online payment of invoice',i.number FROM ar i WHERE EXISTS (SELECT 1 FROM payment_intents p WHERE p.company_id=$1 AND p.source_type='ar_invoice' AND p.source_id=i.id)
		UNION ALL SELECT 2,'Pembayaran kepada pemasok atas faktur / A payment to the supplier for invoice',i.supplier_document_number FROM ap i WHERE i.status<>'POSTED' OR EXISTS (SELECT 1 FROM ap_payments p WHERE p.ap_invoice_id=i.id) OR EXISTS (SELECT 1 FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id WHERE a.ap_invoice_id=i.id GROUP BY p.id HAVING SUM(a.amount)<>0 OR p.opening_id IS DISTINCT FROM i.opening_id)
		UNION ALL SELECT 2,'Nota debit atas faktur / A debit note on invoice',i.supplier_document_number FROM ap i WHERE EXISTS (SELECT 1 FROM ap_debit_notes n WHERE n.ap_invoice_id=i.id)
		UNION ALL SELECT 2,'Batch pembayaran dengan faktur / A payment batch with invoice',i.supplier_document_number FROM ap i WHERE EXISTS (SELECT 1 FROM treasury_payment_batch_items b WHERE b.ap_invoice_id=i.id)
		UNION ALL SELECT 2,'Pencocokan atau pajak atas faktur / A comparison or tax of invoice',i.supplier_document_number FROM ap i WHERE EXISTS (SELECT 1 FROM ap_matching_runs m WHERE m.ap_invoice_id=i.id) OR EXISTS (SELECT 1 FROM ap_exceptions e WHERE e.ap_invoice_id=i.id) OR EXISTS (SELECT 1 FROM tax_withholding_records t WHERE t.ap_invoice_id=i.id)
		UNION ALL SELECT 1,'Berkas yang dilampirkan; lepaskan dahulu dari faktur / An attached file; first remove it from invoice',i.number FROM ar i WHERE EXISTS (SELECT 1 FROM document_links d WHERE d.company_id=$1 AND d.target_module='ar-invoice' AND d.target_id=i.id AND d.removed_at IS NULL)
		UNION ALL SELECT 2,'Berkas yang dilampirkan; lepaskan dahulu dari faktur pemasok / An attached file; first remove it from supplier invoice',i.supplier_document_number FROM ap i WHERE EXISTS (SELECT 1 FROM document_links d WHERE d.company_id=$1 AND d.target_module='ap-invoice' AND d.target_id=i.id AND d.removed_at IS NULL)
		UNION ALL SELECT 2,'Uang muka pelanggan yang sudah dipakai atau dikembalikan / An advance of a customer that was used or paid back',p.number FROM ar_payments p JOIN o ON o.id=p.opening_id WHERE p.company_id=$1 AND (EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id GROUP BY a.ar_invoice_id HAVING SUM(a.amount)<>0 OR BOOL_OR(a.vat_base<>0)) OR EXISTS (SELECT 1 FROM ar_payments r WHERE r.refunds_id=p.id))
		UNION ALL SELECT 2,'Uang muka kepada pemasok yang sudah dipakai atau dikembalikan / An advance to a supplier that was used or paid back',p.number FROM ap_payments p JOIN o ON o.id=p.opening_id WHERE p.company_id=$1 AND (EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id=p.id GROUP BY a.ap_invoice_id HAVING SUM(a.amount)<>0 OR BOOL_OR(a.vat_base<>0)) OR EXISTS (SELECT 1 FROM tax_withholding_records t WHERE t.ap_payment_id=p.id) OR EXISTS (SELECT 1 FROM ap_payments r WHERE r.refunds_id=p.id))
		UNION ALL SELECT 3,'Berkas yang dilampirkan; lepaskan dahulu dari aset / An attached file; first remove it from asset',a.number FROM asset a WHERE EXISTS (SELECT 1 FROM document_links d WHERE d.company_id=$1 AND d.target_module='fixed-asset' AND d.target_id=a.id AND d.removed_at IS NULL)
		UNION ALL SELECT 3,'Penyusutan, pelepasan atau perubahan aset / Depreciation, disposal or a change of asset',a.number FROM asset a WHERE a.status='DISPOSED' OR a.accumulated_depreciation<>a.depreciated OR a.acquisition_cost<>a.cost OR a.last_depreciated_on>a.day OR EXISTS (SELECT 1 FROM assets m WHERE m.fixed_asset_id=a.id)
		UNION ALL SELECT 4,'Gerakan persediaan / A movement of stock',p.sku||' · '||w.name||' · '||(SELECT MIN(t.code) FROM inventory_cards c JOIN inventory_tx t ON t.id=c.tx_id WHERE c.warehouse_id=x.warehouse_id AND c.product_id=x.product_id AND t.ref_module<>'OPENING')
			FROM (SELECT DISTINCT s.warehouse_id,s.product_id FROM opening_stock s JOIN o ON o.id=s.opening_id WHERE s.company_id=$1) x JOIN products p ON p.id=x.product_id JOIN warehouses w ON w.id=x.warehouse_id
			WHERE EXISTS (SELECT 1 FROM inventory_cards c JOIN inventory_tx t ON t.id=c.tx_id WHERE c.warehouse_id=x.warehouse_id AND c.product_id=x.product_id AND t.ref_module<>'OPENING')
		UNION ALL SELECT 4,'Persediaan yang ditahan / Stock on hold',p.sku||' · '||w.name FROM (SELECT DISTINCT s.warehouse_id,s.product_id FROM opening_stock s JOIN o ON o.id=s.opening_id WHERE s.company_id=$1) x JOIN products p ON p.id=x.product_id JOIN warehouses w ON w.id=x.warehouse_id
			WHERE EXISTS (SELECT 1 FROM held_lots(x.warehouse_id,x.product_id))
		UNION ALL SELECT 5,'Transaksi bank pada rekening / Bank transactions on account',b.name FROM opening_banks x JOIN o ON o.id=x.opening_id JOIN bank_accounts b ON b.id=x.bank_account_id AND b.company_id=x.company_id WHERE x.company_id=$1 AND x.amount<>x.before AND EXISTS (SELECT 1 FROM bank_transactions t WHERE t.bank_account_id=b.id)
		UNION ALL SELECT 6,'Cuti karyawan / Leave of employee',e.name FROM opening_leave x JOIN o ON o.id=x.opening_id JOIN hr_employees e ON e.id=x.employee_id AND e.company_id=x.company_id LEFT JOIN hr_leave_balances b ON b.employee_id=x.employee_id AND b.leave_type_id=x.leave_type_id AND b.year=x.year
			WHERE x.company_id=$1 AND (b.entitled IS DISTINCT FROM x.entitled OR b.used IS DISTINCT FROM x.used OR b.pending IS DISTINCT FROM 0)
		UNION ALL SELECT 7,'Revaluasi per tanggal / A revaluation as of',r.as_of::text FROM fx_revaluation_runs r JOIN o ON o.day<=r.as_of WHERE r.company_id=$1 AND r.undone_at IS NULL
	) u ORDER BY u.place,u.what,u.name LIMIT 50`

// Use is something that stands in the way of undoing.
type Use struct{ What, Name string }

func usesOf(ctx context.Context, db querier, company int64, o Opening) ([]Use, error) {
	rows, err := db.Query(ctx, uses, company, o.ID)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Use])
	if err != nil {
		return nil, err
	}
	if _, err := periods.NewRepository(db).FindOpenPeriodByDate(ctx, company, o.Day); errors.Is(err, acctshared.ErrInvalidPeriod) {
		found = append(found, Use{"Periode hari itu sudah ditutup; buka kembali dahulu / The period of that day is closed; open it again first", ""})
	} else if err != nil {
		return nil, err
	}
	return found, nil
}

// Uses says what stands in the way of undoing what a company has posted.
func (s *Service) Uses(ctx context.Context, company int64, o Opening) ([]Use, error) {
	return usesOf(ctx, s.pool, company, o)
}

// Closed says whether the month of the opening day takes no entries any more.
func (s *Service) Closed(ctx context.Context, company int64, o Opening) (bool, error) {
	_, err := periods.NewRepository(s.pool).FindOpenPeriodByDate(ctx, company, o.Day)
	if errors.Is(err, acctshared.ErrInvalidPeriod) {
		return true, nil
	}
	return false, err
}

// Undo takes back all that was posted, while nothing has used any of it. The records go: a voided invoice would keep its
// number and stay in the ageing of the day. The rows of the opening remain, and the next draft starts with them.
func (s *Service) Undo(ctx context.Context, who Who, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" {
		return ErrReason
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		o, err := one(ctx, tx, lockedOpening, who.CompanyID)
		if err != nil {
			return err
		}
		if o.Status != "POSTED" {
			return shared.ErrNotFound
		}
		// In the order in which payments, depreciation and movements of stock lock them. Whoever was first has used it.
		for _, lock := range []string{
			`SELECT 1 FROM ar_invoices WHERE company_id=$1 AND opening_id=$2 ORDER BY id FOR UPDATE`,
			`SELECT 1 FROM ap_invoices WHERE company_id=$1 AND opening_id=$2 ORDER BY id FOR UPDATE`,
			`SELECT 1 FROM ar_payments WHERE company_id=$1 AND opening_id=$2 ORDER BY id FOR UPDATE`,
			`SELECT 1 FROM ap_payments WHERE company_id=$1 AND opening_id=$2 ORDER BY id FOR UPDATE`,
			`SELECT 1 FROM fixed_assets WHERE company_id=$1 AND opening_id=$2 ORDER BY id FOR UPDATE`,
			`SELECT 1 FROM bank_accounts WHERE company_id=$1 AND id IN (SELECT bank_account_id FROM opening_banks WHERE company_id=$1 AND opening_id=$2) ORDER BY id FOR UPDATE`,
			`SELECT 1 FROM hr_leave_balances b WHERE EXISTS (SELECT 1 FROM opening_leave x WHERE x.company_id=$1 AND x.opening_id=$2 AND x.employee_id=b.employee_id AND x.leave_type_id=b.leave_type_id AND x.year=b.year) ORDER BY b.employee_id,b.leave_type_id,b.year FOR UPDATE`,
		} {
			if _, err := tx.Exec(ctx, lock, who.CompanyID, o.ID); err != nil {
				return err
			}
		}
		if found, err := usesOf(ctx, tx, who.CompanyID, o); err != nil {
			return err
		} else if len(found) > 0 {
			return ErrUsed
		}
		goods, err := goodsOf(ctx, tx, who, o)
		if err != nil {
			return err
		}
		if len(goods) > 0 {
			if err := s.stock.UndoOpeningTx(ctx, tx, noon(o.Day), goods); err != nil {
				return err
			}
		}
		for _, gone := range []string{
			`DELETE FROM ar_payments WHERE company_id=$1 AND opening_id=$2`,
			`DELETE FROM ap_payments WHERE company_id=$1 AND opening_id=$2`,
			`DELETE FROM ar_invoices WHERE company_id=$1 AND opening_id=$2`,
			`DELETE FROM ap_invoices WHERE company_id=$1 AND opening_id=$2`,
			`DELETE FROM fixed_assets WHERE company_id=$1 AND opening_id=$2`,
			`UPDATE bank_accounts b SET initial_balance=x.before,initial_on=NULL,updated_at=NOW() FROM opening_banks x WHERE x.company_id=$1 AND x.opening_id=$2 AND b.id=x.bank_account_id AND b.company_id=x.company_id`,
			`DELETE FROM hr_leave_balances b USING opening_leave x WHERE x.company_id=$1 AND x.opening_id=$2 AND x.employee_id=b.employee_id AND x.leave_type_id=b.leave_type_id AND x.year=b.year`,
		} {
			if _, err := tx.Exec(ctx, gone, who.CompanyID, o.ID); err != nil {
				return err
			}
		}
		if err := periods.Hold(ctx, tx, who.CompanyID, o.Day); err != nil {
			return err
		}
		period, err := periods.NewRepository(tx).FindOpenPeriodByDate(ctx, who.CompanyID, o.Day)
		if err != nil {
			return err
		}
		for _, entry := range memos {
			_, err := s.ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: who.CompanyID, SourceModule: moduleOf(entry.part), SourceID: o.Key, PeriodID: period.ID, Date: o.Day, Memo: "Undone: " + entry.memo, PostedBy: who.UserID})
			if err != nil && !errors.Is(err, acctshared.ErrJournalNotFound) { // a part that was empty has none
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE company_openings SET status='UNDONE',undone_by=$3,undone_at=CLOCK_TIMESTAMP(),undone_reason=$4 WHERE id=$1 AND company_id=$2`, o.ID, who.CompanyID, who.UserID, reason); err != nil {
			return err
		}
		return s.note(ctx, tx, who, o.ID, "opening_balance.undo", map[string]any{"day": o.Day.Format(time.DateOnly), "reason": reason})
	})
	var refused *pgconn.PgError
	if errors.Is(err, inventory.ErrMovedBefore) || errors.Is(err, acctshared.ErrInvalidPeriod) || errors.As(err, &refused) && refused.Code == "23503" {
		return errors.Join(ErrUsed, err)
	}
	return err
}
