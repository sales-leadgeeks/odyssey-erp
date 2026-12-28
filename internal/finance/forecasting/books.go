package forecasting

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Notes and reasons. A line that is not counted is only in a remark, with its reason.
const (
	noteDraft     = "DRAFT"      // not approved or not posted yet
	noteWithheld  = "WITHHELD"   // tax that is withheld from a supplier, for the tax office
	noteCredit    = "CREDIT"     // less unused money
	noteTwice     = "TWICE"      // rows of a statement that are entries recorded before
	noteMaybePaid = "MAYBE_PAID" // a row of the same amount waits on a statement, or one for each of its transfers

	remarkOldBalance   = "OLD_BALANCE"   // of an account on which nothing has moved for a week
	remarkAccountOff   = "ACCOUNT_OFF"   // money on an account that is switched off
	remarkWaitingIn    = "WAITING_IN"    // rows of a statement that nobody has booked, in the balance
	remarkWaitingOut   = "WAITING_OUT"   //
	remarkNoAccount    = "NO_ACCOUNT"    // receipts that name no bank account and are on no statement
	remarkUnseen       = "UNSEEN"        // payments that are on no statement, taken off the balance
	remarkArrived      = "ARRIVED"       // invoices whose amount waits on a statement
	remarkTooLate      = "TOO_LATE"      // receivables that are late for longer than the company allows
	remarkOrderLate    = "ORDER_LATE"    // sales orders whose money should have come by now
	remarkCreditIn     = "CREDIT_IN"     // unused money of customers, taken off what they owe
	remarkCreditOut    = "CREDIT_OUT"    // unused money at suppliers, taken off what they get
	remarkPurchaseLate = "PURCHASE_LATE" // purchase orders whose delivery is late for longer than that
	remarkPayrollOld   = "PAYROLL_OLD"   // payroll of more than a month ago that nobody has recorded as paid
	remarkTaxOld       = "TAX_OLD"       // the same of taxes
	remarkDraftOld     = "DRAFT_OLD"     // the same of invoices of suppliers that nobody has posted
	remarkTillOld      = "TILL_OLD"      // the same of money of the till
)

// remarkOrder lists them in the order in which people see them.
var remarkOrder = []string{remarkOldBalance, remarkWaitingIn, remarkWaitingOut, noteTwice, remarkUnseen, remarkNoAccount, remarkAccountOff, remarkArrived, noteMaybePaid,
	remarkTooLate, remarkOrderLate, remarkCreditIn, remarkCreditOut, remarkPurchaseLate, remarkDraftOld, remarkPayrollOld, remarkTaxOld, remarkTillOld}

// Books reads the books of companies.
type Books struct{ pool *pgxpool.Pool }

// NewBooks returns the source of the forecast.
func NewBooks(pool *pgxpool.Pool) *Books { return &Books{pool: pool} }

// entry is what every query returns.
type entry struct {
	Kind, Ref, Label, Currency, Amount string
	Day                                time.Time
	DueOn                              *time.Time
	Certainty, Note                    string
	Count                              int  // of what the line stands for
	Counts                             bool // or it is only in a remark
}

// Each query has the company as $1, today as $2 and the first day that is too far away as $3; the one for adjustments
// has the scenario as $4.
var queries = []struct {
	name, sql string
	scenario  bool
}{{"bank accounts", accounts, false}, {"bank transactions", movements, false}, {"receivables", receivables, false}, {"payables", payables, false}, {"payment batches", batches, false},
	{"payroll", payroll, false}, {"expense claims", claims, false}, {"taxes", taxes, false}, {"adjustments", adjustments, true}}

// booksAtOnce reads everything of one moment: a payment that is recorded meanwhile is not missing on both sides.
var booksAtOnce = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}

// withoutCompiling is for these queries: compiling them takes seconds, and running them does not.
const withoutCompiling = `SET LOCAL jit=off`

// Read implements Source.
func (b *Books) Read(ctx context.Context, companyID, scenarioID int64, from, until time.Time) (reading Reading, err error) {
	err = pgx.BeginTxFunc(ctx, b.pool, booksAtOnce, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, withoutCompiling); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, companyID).Scan(&reading.BaseCurrency); err != nil {
			return fmt.Errorf("base currency: %w", err)
		}
		var entries []entry
		for _, query := range queries {
			args := []any{companyID, from, until}
			if query.scenario {
				args = append(args, scenarioID)
			}
			rows, err := tx.Query(ctx, query.sql, args...)
			if err != nil {
				return fmt.Errorf("%s: %w", query.name, err)
			}
			found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entry])
			if err != nil {
				return fmt.Errorf("%s: %w", query.name, err)
			}
			entries = append(entries, found...)
		}
		till, err := tillMoney(ctx, tx, companyID, reading.BaseCurrency, from)
		if err != nil {
			return fmt.Errorf("money of the till: %w", err)
		}
		bank, err := readStatement(ctx, tx, companyID, from, until)
		if err != nil {
			return err
		}
		if err := bank.mark(entries, func() (parts, error) { return readParts(ctx, tx, openParts, companyID, from) }); err != nil {
			return fmt.Errorf("parts of what is to be paid: %w", err)
		}
		reading.Flows, reading.Remarks, err = part(slices.Concat(entries, till, bank.entries(from)))
		return err
	})
	return reading, err
}

// part keeps what counts apart from what is only remarked.
func part(entries []entry) ([]ExpectedCashFlow, []Remark, error) {
	var flows []ExpectedCashFlow
	remarks, sums := map[string]*Remark{}, map[string]map[string]fx.Decimal{}
	remark := func(code string, e entry, amount string) error {
		r := remarks[code]
		if r == nil {
			r, sums[code] = &Remark{Code: code}, map[string]fx.Decimal{}
			remarks[code] = r
		}
		value, err := fx.ParseDecimal(amount)
		if err != nil {
			return err
		}
		sums[code][e.Currency] = sums[code][e.Currency].Add(value)
		// The label of claims is how many they are.
		if r.Count += e.Count; e.Label != "" && e.Kind != string(SourceTypeExpenseClaim) && len(r.Names) < 5 {
			r.Names = append(r.Names, e.Label)
		}
		return nil
	}
	for _, e := range entries {
		code := e.Note
		if e.Kind == string(SourceTypeUnseenPayment) {
			code = remarkUnseen
		}
		if slices.Contains(remarkOrder, code) {
			if err := remark(code, e, e.Amount); err != nil {
				return nil, nil, fmt.Errorf("%s %s: %w", e.Kind, e.Ref, err)
			}
		}
		if !e.Counts {
			continue
		}
		amount, err := exactAmount(e.Amount, e.Currency)
		if err != nil {
			return nil, nil, fmt.Errorf("%s %s: %w", e.Kind, e.Ref, err)
		}
		flow := ExpectedCashFlow{SourceType: SourceType(e.Kind), SourceRef: e.Ref, Label: e.Label, Amount: amount, Currency: amount.Currency, Date: e.Day, Certainty: Certainty(e.Certainty), Note: e.Note}
		if e.DueOn != nil {
			flow.DueOn = *e.DueOn
		}
		flows = append(flows, flow)
	}
	var list []Remark
	for _, code := range remarkOrder {
		if r := remarks[code]; r != nil {
			r.Amounts = map[string]string{}
			for currency, sum := range sums[code] {
				r.Amounts[currency] = plain(sum)
			}
			list = append(list, *r)
		}
	}
	return flows, list, nil
}

func exactAmount(value, currency string) (automation.ExactAmount, error) {
	currency, err := fx.Currency(currency)
	if err != nil {
		return automation.ExactAmount{}, err
	}
	money, err := accountingmoney.Parse(value, 4)
	return automation.ExactAmount{Amount: money, Currency: currency}, err
}

// tillMoney is what customers paid by card at the till and the bank has not paid out. It is expected on the day after.
func tillMoney(ctx context.Context, tx pgx.Tx, companyID int64, currency string, today time.Time) ([]entry, error) {
	days, err := banking.TillDays(ctx, tx, companyID)
	entries := make([]entry, len(days))
	for i, d := range days {
		taken := dateOnlyUTC(d.Day)
		e := entry{Kind: string(SourceTypeTillMoney), Ref: "till:" + taken.Format(time.DateOnly) + ":" + d.Method, Label: taken.Format(time.DateOnly) + " " + d.Method, Currency: currency, Amount: d.Amount, Day: taken.AddDate(0, 0, 1), Certainty: string(CertaintyCommitted), Count: 1, Counts: true}
		if e.Day.Before(today) {
			e.DueOn = &taken
			e.Day = today
		}
		if taken.Before(today.AddDate(0, 0, -31)) {
			e.Note, e.Counts = remarkTillOld, false
		}
		entries[i] = e
	}
	return entries, err
}

// What is on the accounts is what the page of bank accounts says: the opening balance and every row, except those that
// were matched with another one.
const accounts = `SELECT 'BANK_BALANCE','bank-account:'||b.id,b.name||' · '||b.account_number,b.currency,(b.initial_balance+COALESCE(m.total,0))::text,$2::date,m.last,'COMMITTED',
		CASE WHEN NOT b.is_active THEN 'ACCOUNT_OFF' WHEN m.last IS NULL OR m.last<$2::date-7 THEN 'OLD_BALANCE' ELSE '' END,1,b.is_active
	FROM bank_accounts b CROSS JOIN LATERAL (SELECT SUM(t.amount) AS total,MAX(t.date) AS last FROM bank_transactions t WHERE t.bank_account_id=b.id AND t.status<>'MATCHED' AND t.date<=$2::date) m
	WHERE b.company_id=$1 AND $2::date<$3::date AND (b.is_active OR b.initial_balance+COALESCE(m.total,0)<>0) ORDER BY b.name,b.id`

// movements are entries of bank accounts for a day to come.
const movements = `SELECT 'BANK_MOVEMENT','bank-movement:'||b.id||':'||t.id,t.description,b.currency,t.amount::text,t.date,NULL::date,'COMMITTED','',1,TRUE FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id
		WHERE b.company_id=$1 AND b.is_active AND t.status<>'MATCHED' AND t.date>$2::date AND t.date<$3::date`

// receivables are open invoices, and orders that have no invoice yet, less the unused money of the customer. Orders whose
// money should have come do not count, so they are the last to get any of that. An advance for an order is that of the order
// first.
const receivables = `WITH credit AS (SELECT party_id,currency,SUM(open) AS open FROM payment_credits WHERE side='ar' AND company_id=$1 AND open>0 GROUP BY 1,2),
	asked AS (SELECT 'OPEN_AR' AS kind,'ar-invoice:'||i.id AS ref,i.number||' · '||c.name AS label,i.currency,i.customer_id,i.due_at::date AS due,i.id,
			i.total-COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_invoice_id=i.id),0)-COALESCE((SELECT SUM(a.amount) FROM ar_credit_note_allocations a WHERE a.ar_invoice_id=i.id),0) AS open
			FROM ar_invoices i JOIN customers c ON c.id=i.customer_id WHERE i.company_id=$1 AND i.status='POSTED'
		UNION ALL SELECT 'SALES_ORDER','sales-order:'||o.id,o.doc_number||' · '||c.name,o.currency,o.customer_id,COALESCE(o.expected_delivery_date,o.order_date)+c.payment_terms_days,o.id,
			o.total_amount-COALESCE((SELECT SUM(i.total) FROM ar_invoices i WHERE i.so_id=o.id AND i.status IN ('POSTED','PAID')),0)
			FROM sales_orders o JOIN customers c ON c.id=o.customer_id WHERE o.company_id=$1 AND o.status IN ('CONFIRMED','PROCESSING','COMPLETED')),
	tied AS (SELECT a.*,LEAST(a.open,COALESCE(t.open,0)) AS tied FROM asked a LEFT JOIN (SELECT order_id,currency,SUM(open) AS open FROM payment_credits WHERE side='ar' AND company_id=$1 AND open>0 AND order_id IS NOT NULL GROUP BY 1,2) t ON a.kind='SALES_ORDER' AND t.order_id=a.id AND t.currency=a.currency WHERE a.open>0),
	owed AS (SELECT a.*,GREATEST(0,LEAST(a.open-a.tied,SUM(a.open-a.tied) OVER (PARTITION BY a.customer_id,a.currency ORDER BY a.kind,a.kind='SALES_ORDER' AND a.due<$2::date,a.due,a.id)-COALESCE(k.open,0)+SUM(a.tied) OVER (PARTITION BY a.customer_id,a.currency))) AS left FROM tied a LEFT JOIN credit k ON k.party_id=a.customer_id AND k.currency=a.currency),
	known AS (SELECT o.*,o.due<$2::date AND o.due<$2::date-(SELECT s.forecast_overdue_days FROM finance_automation_settings s WHERE s.company_id=$1) AS too_late FROM owed o)
	SELECT kind,ref,label,currency,"left"::text,GREATEST(due,$2::date),CASE WHEN due<$2::date THEN due END,CASE WHEN kind='SALES_ORDER' OR due<$2::date THEN 'PROBABLE' ELSE 'COMMITTED' END,
		CASE WHEN kind='SALES_ORDER' AND due<$2::date THEN 'ORDER_LATE' WHEN too_late THEN 'TOO_LATE' WHEN "left"<open THEN 'CREDIT' ELSE '' END,1,NOT too_late AND NOT (kind='SALES_ORDER' AND due<$2::date)
	FROM known WHERE "left">0 AND due<$3::date
	UNION ALL SELECT '','',label,currency,(open-"left")::text,$2::date,NULL,'','CREDIT_IN',1,FALSE FROM known WHERE "left"<open`

// dueDay is day d.day of the month after that of d.since; one that the month does not have is its last.
const dueDay = `LEAST(DATE_TRUNC('month',d.since)+INTERVAL '1 month'+(d.day-1)*INTERVAL '1 day',DATE_TRUNC('month',d.since)+INTERVAL '2 months'-INTERVAL '1 day')::date`

// NotInvoiced is what is not invoiced of a purchase order p, with its tax. An invoice names the order, a receipt of it, or
// lines of either; whichever of them says more is right.
const NotInvoiced = `(SELECT ROUND(GREATEST(l.net-GREATEST(
		COALESCE((SELECT SUM(i.subtotal) FROM ap_invoices i WHERE i.status IN ('POSTED','PAID') AND i.id IN (SELECT x.id FROM ap_invoices x WHERE x.po_id=p.id UNION SELECT x.id FROM ap_invoices x JOIN grns g ON g.id=x.grn_id WHERE g.po_id=p.id)),0),
		COALESCE((SELECT SUM(a.subtotal) FROM ap_invoice_lines a JOIN ap_invoices i ON i.id=a.ap_invoice_id WHERE i.status IN ('POSTED','PAID') AND a.id IN
			(SELECT x.id FROM ap_invoice_lines x JOIN po_lines o ON o.id=x.po_line_id WHERE o.po_id=p.id UNION SELECT x.id FROM ap_invoice_lines x JOIN grn_lines r ON r.id=x.grn_line_id JOIN grns g ON g.id=r.grn_id WHERE g.po_id=p.id)),0)),0)*l.gross/NULLIF(l.net,0),2)
	FROM (SELECT SUM(COALESCE(o.written_qty*o.written_price,o.qty*o.price)) AS net,SUM(COALESCE(o.written_qty*o.written_price,o.qty*o.price)*(1+COALESCE(o.tax_rate,0)/100)) AS gross FROM po_lines o WHERE o.po_id=p.id) l)`

// toPay are the items of batches that go out, less what a provider has paid of them already. A batch that is confirmed by
// hand is booked for one supplier after the other, and stays as it was when one of them fails: what has the number that
// SettleBatch of the treasury gives is booked, and nobody pays it again, also when that payment was reversed.
const toPay = `SELECT r.id,r.batch_id,r.ap_invoice_id,r.amount-COALESCE(d.amount,0) AS amount FROM treasury_reserved_items r
		LEFT JOIN (SELECT l.metadata->>'item_id' AS item,SUM(l.amount) AS amount FROM payment_settlement_effect_links l WHERE l.company_id=$1 AND l.link_type='settlement.ap_payment' GROUP BY 1) d ON d.item=r.id::text
		WHERE r.company_id=$1 AND r.batch_status IN ('APPROVED','EXPORTED','PROCESSING') AND r.amount>COALESCE(d.amount,0)
			AND NOT EXISTS (SELECT 1 FROM treasury_payment_batch_items i JOIN ap_payments p ON p.company_id=$1 AND p.number='PAY-BATCH-'||i.batch_id||'-'||i.supplier_id WHERE i.id=r.id)`

// payables are open invoices of suppliers and approved orders that are not invoiced, less the unused money at the
// supplier, of which an advance for an order is that of the order first. An invoice in draft counts unless something is left of its order, which counts in its place. What is withheld
// goes to the tax office a month later; what is in a batch that goes out is with the batch.
const payables = `WITH credit AS (SELECT party_id,currency,SUM(open) AS open FROM payment_credits WHERE side='ap' AND company_id=$1 AND open>0 GROUP BY 1,2),
	reserved AS (SELECT t.ap_invoice_id AS id,SUM(t.amount) AS amount FROM (` + toPay + `) t GROUP BY 1),
	held AS (SELECT ap_invoice_id AS id,due AS amount FROM ap_invoice_withholding WHERE company_id=$1 AND due>0),
	bill AS (SELECT i.*,COALESCE(i.due_at,i.issued_at) AS due,COALESCE(h.amount,0) AS withheld,r.amount IS NOT NULL AS batched,i.status='DRAFT' AND COALESCE(i.due_at,i.issued_at)<$2::date-31 AS old,
			i.total-COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id=i.id),0)-COALESCE((SELECT SUM(a.amount) FROM ap_debit_note_allocations a WHERE a.ap_invoice_id=i.id),0)-COALESCE(h.amount,0)-COALESCE(r.amount,0) AS open
		FROM ap_invoices i LEFT JOIN held h ON h.id=i.id LEFT JOIN reserved r ON r.id=i.id
		WHERE i.company_id=$1 AND (i.status='POSTED' OR i.status='DRAFT' AND i.duplicate_status<>'DUPLICATE_REJECTED'
			AND NOT EXISTS (SELECT 1 FROM pos p WHERE p.status='APPROVED' AND (p.id=i.po_id OR p.id=(SELECT g.po_id FROM grns g WHERE g.id=i.grn_id)) AND ` + NotInvoiced + `>0))),
	asked AS (SELECT 'POSTED_AP' AS kind,'ap-invoice:'||i.id AS ref,i.number||' · '||s.name AS label,i.currency,i.supplier_id,i.due,i.id,i.open,i.status='DRAFT' AS draft,CASE i.status WHEN 'POSTED' THEN 1 ELSE 2 END AS turn FROM bill i JOIN suppliers s ON s.id=i.supplier_id WHERE NOT i.old
		UNION ALL SELECT 'APPROVED_PO','purchase-order:'||p.id,p.number||' · '||s.name,p.currency,p.supplier_id,COALESCE(p.expected_date,p.approved_at::date,p.created_at::date),p.id,` + NotInvoiced + `,FALSE,3 FROM pos p JOIN suppliers s ON s.id=p.supplier_id WHERE p.company_id=$1 AND p.status='APPROVED'),
	tied AS (SELECT a.*,LEAST(a.open,COALESCE(t.open,0)) AS tied FROM asked a LEFT JOIN (SELECT order_id,currency,SUM(open) AS open FROM payment_credits WHERE side='ap' AND company_id=$1 AND open>0 AND order_id IS NOT NULL GROUP BY 1,2) t ON a.turn=3 AND t.order_id=a.id AND t.currency=a.currency WHERE a.open>0),
	known AS (SELECT a.*,GREATEST(0,LEAST(a.open-a.tied,SUM(a.open-a.tied) OVER (PARTITION BY a.supplier_id,a.currency ORDER BY a.turn,a.due,a.id)-COALESCE(k.open,0)+SUM(a.tied) OVER (PARTITION BY a.supplier_id,a.currency))) AS left FROM tied a LEFT JOIN credit k ON k.party_id=a.supplier_id AND k.currency=a.currency)
	SELECT kind,ref,label,currency,(-"left")::text,GREATEST(due,$2::date),CASE WHEN due<$2::date THEN due END,CASE turn WHEN 1 THEN 'COMMITTED' ELSE 'PROBABLE' END,
		CASE WHEN draft THEN 'DRAFT' WHEN turn=3 AND due<$2::date-(SELECT s.forecast_overdue_days FROM finance_automation_settings s WHERE s.company_id=$1) THEN 'PURCHASE_LATE' WHEN "left"<open THEN 'CREDIT' ELSE '' END,1,TRUE
	FROM known WHERE "left">0 AND due<$3::date
	UNION ALL SELECT '','',label,currency,(open-"left")::text,$2::date,NULL,'','CREDIT_OUT',1,FALSE FROM known WHERE "left"<open
	UNION ALL SELECT '','',i.number||' · '||s.name,i.currency,(-i.open)::text,$2::date,NULL,'','DRAFT_OLD',1,FALSE FROM bill i JOIN suppliers s ON s.id=i.supplier_id WHERE i.old AND i.open>0
	UNION ALL SELECT 'TAX_OBLIGATION','withheld:'||t.id,t.number||' · '||s.name,t.currency,(-t.withheld)::text,t.day,NULL,CASE t.status WHEN 'POSTED' THEN 'COMMITTED' ELSE 'PROBABLE' END,'WITHHELD',1,TRUE
		FROM (SELECT i.*,` + dueDay + ` AS day FROM bill i CROSS JOIN LATERAL (SELECT CASE WHEN i.batched THEN $2::date ELSE GREATEST(i.due,$2::date) END AS since,(SELECT r.withheld_tax_due_day FROM finance_automation_settings r WHERE r.company_id=$1) AS day) d WHERE i.withheld>0 AND NOT i.old) t JOIN suppliers s ON s.id=t.supplier_id WHERE t.day<$3::date`

// batches are approved payments that have not come back from the bank as made or refused.
const batches = `SELECT 'APPROVED_PAYMENT','payment-batch:'||b.id,b.reference_code,b.currency,(-SUM(t.amount))::text,$2::date,NULL::date,'COMMITTED','',COUNT(*)::int,TRUE
	FROM (` + toPay + `) t JOIN treasury_payment_batches b ON b.id=t.batch_id WHERE b.company_id=$1 AND $2::date<$3::date GROUP BY b.id`

// payroll is what employees get. A run that waits for its approval is probable.
const payroll = `SELECT 'APPROVED_PAYROLL','payroll-run:'||r.id,p.code,c.currency,(-SUM(l.net_pay))::text,GREATEST(p.pay_date,$2::date),CASE WHEN p.pay_date<$2::date THEN p.pay_date END,CASE r.status WHEN 'POSTED' THEN 'COMMITTED' ELSE 'PROBABLE' END,
		CASE WHEN p.pay_date<$2::date-31 THEN 'PAYROLL_OLD' WHEN r.status='APPROVAL' THEN 'DRAFT' ELSE '' END,1,p.pay_date>=$2::date-31
	FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id JOIN payroll_company_policies c ON c.id=r.company_policy_id JOIN payroll_run_lines l ON l.run_id=r.id
	WHERE r.company_id=$1 AND r.status IN ('POSTED','APPROVAL') AND r.run_type<>'REVERSAL' AND p.pay_date<$3::date AND NOT EXISTS (SELECT 1 FROM payroll_payments paid WHERE paid.run_id=r.id AND paid.undone_at IS NULL)
	GROUP BY r.id,p.id,c.currency HAVING SUM(l.net_pay)>0`

// claims are paid whenever somebody does it, so they count at once, together: whose they are is not for everybody.
const claims = `SELECT 'EXPENSE_CLAIM','expense-claims:'||e.currency,COUNT(*)::text,e.currency::text,(-SUM(e.amount))::text,$2::date,NULL::date,'COMMITTED','',COUNT(*)::int,TRUE
	FROM hr_expense_claims e WHERE e.company_id=$1 AND $2::date<$3::date AND e.status='APPROVED' AND e.payment_id IS NULL AND e.settled_at IS NULL GROUP BY e.currency`

// taxes are what the documents of a month owe to the state: VAT on sales less VAT on purchases, what was withheld from
// suppliers, and the tax and the contributions of the payroll. Nobody records that they were paid, but the ledger knows:
// what its accounts still owe belongs to the latest months. A company with other books than in rupiah has them for the
// days to come only. Those of a payroll that waits for its approval are not in the ledger yet.
const taxes = `WITH owed AS (
		SELECT CASE WHEN e.category LIKE 'VAT%' THEN 'PPN' ELSE 'PPh 23/4(2)' END AS tax,DATE_TRUNC('month',a.end_date)::date AS month,SUM(e.tax_amount*e.sign*CASE e.category WHEN 'VAT_INPUT' THEN -1 ELSE 1 END) AS amount
			FROM tax_ledger_entries e JOIN tax_periods t ON t.id=e.tax_period_id JOIN accounting_periods a ON a.id=t.accounting_period_id WHERE e.company_id=$1 GROUP BY 1,2
		UNION ALL SELECT x.tax,DATE_TRUNC('month',p.pay_date)::date,SUM(x.amount) FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id JOIN payroll_run_lines l ON l.run_id=r.id
			CROSS JOIN LATERAL (VALUES ('PPh 21',l.pph21),('BPJS',l.employee_bpjs+l.employer_bpjs)) x(tax,amount) WHERE r.company_id=$1 AND r.status='POSTED' GROUP BY 1,2),
	places AS (SELECT CASE WHEN category LIKE 'VAT%' THEN 'PPN' ELSE 'PPh 23/4(2)' END AS tax,account_id FROM tax_ledger_entries WHERE company_id=$1
		UNION SELECT CASE mapping_type WHEN 'PPH21_PAYABLE' THEN 'PPh 21' ELSE 'BPJS' END,account_id FROM payroll_account_mappings WHERE company_id=$1 AND mapping_type IN ('PPH21_PAYABLE','BPJS_PAYABLE')),
	books AS (SELECT p.tax,SUM(l.credit-l.debit) AS balance FROM places p JOIN journal_lines l ON l.account_id=p.account_id JOIN journal_entries j ON j.id=l.je_id WHERE j.company_id=$1 AND j.status='POSTED' GROUP BY 1),
	waits AS (SELECT r.id,p.code,x.tax,DATE_TRUNC('month',p.pay_date)::date AS month,SUM(x.amount) AS amount FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id JOIN payroll_run_lines l ON l.run_id=r.id
		CROSS JOIN LATERAL (VALUES ('PPh 21',l.pph21),('BPJS',l.employee_bpjs+l.employer_bpjs)) x(tax,amount) WHERE r.company_id=$1 AND r.status='APPROVAL' AND r.run_type<>'REVERSAL' AND p.pay_date>=$2::date-31 GROUP BY 1,2,3,4),
	still AS (SELECT o.tax,o.month,c.base_currency='IDR' AS known,CASE WHEN c.base_currency='IDR'
			THEN LEAST(o.amount,GREATEST(0,COALESCE(b.balance,0)-COALESCE(SUM(o.amount) OVER (PARTITION BY o.tax ORDER BY o.month DESC ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING),0))) ELSE o.amount END AS amount,
			` + dueDay + ` AS due
		FROM owed o JOIN companies c ON c.id=$1 JOIN finance_automation_settings s ON s.company_id=c.id LEFT JOIN books b ON b.tax=o.tax
			CROSS JOIN LATERAL (SELECT o.month AS since,CASE o.tax WHEN 'PPN' THEN s.vat_due_day WHEN 'BPJS' THEN s.contributions_due_day ELSE s.withheld_tax_due_day END AS day) d)
	SELECT 'TAX_OBLIGATION','tax:'||tax||':'||TO_CHAR(month,'YYYY-MM'),tax||' '||TO_CHAR(month,'YYYY-MM'),'IDR',(-amount)::text,GREATEST(due,$2::date),CASE WHEN due<$2::date THEN due END,'COMMITTED',CASE WHEN due<$2::date-31 THEN 'TAX_OLD' ELSE '' END,1,due>=$2::date-31
	FROM still WHERE amount>0 AND due<$3::date AND (known OR due>=$2::date)
	UNION ALL SELECT 'TAX_OBLIGATION','tax:'||w.tax||':'||w.id,w.tax||' '||w.code,'IDR',(-w.amount)::text,GREATEST(w.due,$2::date),CASE WHEN w.due<$2::date THEN w.due END,'PROBABLE','DRAFT',1,TRUE
		FROM (SELECT o.*,` + dueDay + ` AS due FROM waits o JOIN finance_automation_settings s ON s.company_id=$1 CROSS JOIN LATERAL (SELECT o.month AS since,CASE o.tax WHEN 'BPJS' THEN s.contributions_due_day ELSE s.withheld_tax_due_day END AS day) d) w WHERE w.amount>0 AND w.due<$3::date`

// adjustments are what people add to a scenario, once or again and again.
const adjustments = `SELECT 'MANUAL_ADJUSTMENT','forecast-adjustment:'||a.id||':'||d.day,a.description,a.currency,a.amount::text,d.day,NULL::date,a.certainty,'',1,TRUE
	FROM forecast_adjustments a CROSS JOIN LATERAL (SELECT (a.expected_date+n*CASE a.every WHEN 'WEEK' THEN INTERVAL '7 days' ELSE INTERVAL '1 month' END)::date AS day FROM GENERATE_SERIES(0,CASE WHEN a.every IS NULL THEN 0 ELSE ($3::date-a.expected_date)/7+1 END) n) d
	WHERE a.company_id=$1 AND a.scenario_id=$4 AND d.day>=$2::date AND d.day<$3::date AND (a.until IS NULL OR d.day<=a.until) ORDER BY d.day,a.id`
