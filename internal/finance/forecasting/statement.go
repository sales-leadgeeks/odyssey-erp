package forecasting

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Payroll and claims leave the books of the bank account alone when they are paid, and so does a payment that names no
// account. Until the statement shows them, the money is still on the balance although nobody expects to pay it any more.
// This file finds out which of them the statement shows. What people have linked comes first. After that only what can
// be told is matched: a row of the same amount, or one for every transfer of a payroll or of claims. The others are
// taken off the balance and named, and somebody links them to their rows.

const (
	twiceDays    = 31 // how far an entry and its row on the statement can be apart, as on the page of the account
	earlyDays    = 5  // how long before the recorded day of a payment the bank can have made it
	lateDays     = 31 // and after it
	togetherDays = 5  // the same, before and after, of the transfers of one payment
	unseenDays   = 31 // for how long a payment that is on no statement is taken off
)

// bankRow is a row of a bank account. Amounts are in hundredths, as those tables have them.
type bankRow struct {
	ID          string
	Account     int64
	Name        string // of the account
	Description string
	Currency    string
	Cents       int64
	Day         time.Time
	State       string // WAITING for somebody to book it, STATED: on a statement and dealt with, or RECORDED here before
	Elsewhere   bool   // booked, but not to an account to which payments go
	Matched     bool   // an entry that is counted with its row on the statement already
	ByHand      bool   // an entry that no document has made

	entry    bool       // it is the same money as an entry that was recorded before
	payments []*payment // it is these: several only when somebody has linked it to them
	left     int64      // of its amount, what is linked to no payment
	abroad   bool       // it is linked to a payment in another currency
}

func (r *bankRow) explained() bool { return r.entry || len(r.payments) > 0 }

// rest is what no payment explains of the amount. What the program matches is a payment altogether.
func (r *bankRow) rest() int64 {
	if len(r.payments) > 0 && !r.payments[0].linked {
		return 0
	}
	return r.left
}

// was is what is written down about a row when somebody links it.
func (r *bankRow) was() string {
	if r.Elsewhere && r.State == "STATED" {
		return "ELSEWHERE"
	}
	return r.State
}

// The rows of an account that is switched on and that wait, whatever their age, and the entries that can be the same
// money; the other rows of statements, and entries that people have made by hand, of about three months: as many days as
// payments below, and more.
const bankRows = `WITH waiting AS MATERIALIZED (SELECT t.id,t.bank_account_id,t.amount,t.date FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id WHERE b.company_id=$1 AND b.is_active AND t.status='PENDING' AND t.gl_journal_id IS NULL AND t.date<=$2::date),
	pays AS MATERIALIZED (SELECT account_id FROM account_mappings WHERE key IN ('ap.payment.ap','ap.payment.cash','ar.payment.ar','ar.payment.cash') AND (company_id=$1 OR company_id IS NULL)
		UNION SELECT account_id FROM payroll_account_mappings WHERE company_id=$1 AND mapping_type='PAYROLL_PAYABLE' UNION SELECT p.payable_account_id FROM payroll_payment_batches p JOIN payroll_runs r ON r.id=p.run_id WHERE r.company_id=$1
		UNION SELECT payable_account_id FROM expense_settings WHERE company_id=$1 UNION SELECT payable_account_id FROM hr_expense_claims WHERE company_id=$1 AND payable_account_id IS NOT NULL),
	entries AS (SELECT r.*,other.id IS NOT NULL AS matched,r.gl_journal_id IS NULL OR j.source_module LIKE 'FINANCE.BANKING%' AS by_hand FROM bank_transactions r JOIN bank_accounts b ON b.id=r.bank_account_id
		LEFT JOIN bank_transactions other ON other.same_as=r.id LEFT JOIN journal_entries j ON j.id=r.gl_journal_id
		WHERE b.company_id=$1 AND r.import_run_id IS NULL AND r.status IN ('PENDING','CLEARED','RECONCILED') AND (r.status<>'PENDING' OR r.gl_journal_id IS NOT NULL) AND r.date<=$2::date),
	taken AS (SELECT id,'WAITING' AS state,FALSE AS matched,FALSE AS by_hand FROM waiting
		UNION ALL SELECT id,'RECORDED',matched,by_hand FROM entries WHERE by_hand AND amount<0 AND date>=$2::date-105 OR NOT matched AND (bank_account_id,amount) IN (SELECT w.bank_account_id,w.amount FROM waiting w)
		UNION ALL SELECT t.id,'STATED',FALSE,FALSE FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id WHERE b.company_id=$1 AND t.import_run_id IS NOT NULL AND t.status<>'MATCHED' AND (t.status<>'PENDING' OR t.gl_journal_id IS NOT NULL OR NOT b.is_active) AND t.date BETWEEN $2::date-105 AND $2::date)
	SELECT t.id::text,b.id,b.name,t.description,b.currency,(t.amount*100)::bigint,t.date,x.state,
		t.gl_journal_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM journal_lines l JOIN pays p ON p.account_id=l.account_id WHERE l.je_id=t.gl_journal_id AND l.account_id<>b.gl_account_id),x.matched,x.by_hand FROM taken x JOIN bank_transactions t ON t.id=x.id JOIN bank_accounts b ON b.id=t.bank_account_id ORDER BY t.date,t.created_at,t.id`

// payment is money that somebody recorded as paid, and that its bank account knows nothing of. Receipts of customers
// are among them: the rows that show them are not to be taken for something else.
type payment struct {
	Key      string // names the payment itself: a payroll that was recorded, undone and recorded again is another one
	Ref      string // names the document that it is on
	Label    string
	Currency string
	Cents    int64 // below zero, except for receipts
	Day      time.Time
	Account  int64 // 0 when it names none
	Off      bool  // that account is switched off: its balance does not count, and what has left it neither

	missing int64 // of its amount, what is on no statement
	rows    []*bankRow
	linked  bool            // by somebody, to these rows
	refused map[string]bool // rows of which somebody said that they are not this payment
	said    []link          // all that was said about it, also of rows that are gone
}

const payments = `SELECT x.key,x.ref,x.label,x.currency,x.cents,x.day,COALESCE(x.account,0),COALESCE(NOT k.is_active,FALSE) FROM (
		SELECT 'payroll:'||x.id AS key,'payroll-run:'||x.run_id AS ref,p.code AS label,b.currency::text,(-x.amount*100)::bigint AS cents,x.paid_on AS day,b.id AS account FROM payroll_payments x JOIN payroll_runs r ON r.id=x.run_id JOIN payroll_periods p ON p.id=r.period_id JOIN bank_accounts b ON b.id=x.bank_account_id WHERE r.company_id=$1 AND x.undone_at IS NULL
		UNION ALL SELECT 'claims:'||x.id,'expense-payment:'||x.id,TO_CHAR(x.paid_on,'YYYY-MM-DD'),b.currency,(-x.amount*100)::bigint,x.paid_on,b.id FROM expense_payments x JOIN bank_accounts b ON b.id=x.bank_account_id WHERE x.company_id=$1 AND x.undone_at IS NULL
		UNION ALL SELECT 'supplier:'||p.id,'ap-payment:'||p.id,p.number||COALESCE(' · '||s.name,''),COALESCE(p.currency::text,c.base_currency),(-p.amount*100)::bigint,p.paid_at,NULL FROM ap_payments p JOIN companies c ON c.id=p.company_id LEFT JOIN suppliers s ON s.id=p.supplier_id
			WHERE p.company_id=$1 AND p.opening_id IS NULL AND p.bank_account_id IS NULL AND p.method<>'CASH' AND p.amount>0 AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id=p.id)
		UNION ALL SELECT 'customer:'||p.id,'ar-payment:'||p.id,p.number,COALESCE(p.currency::text,c.base_currency),(p.amount*100)::bigint,p.paid_at::date,NULL FROM ar_payments p JOIN companies c ON c.id=p.company_id
			WHERE p.company_id=$1 AND p.opening_id IS NULL AND p.bank_account_id IS NULL AND p.method<>'CASH' AND p.amount>0 AND p.paid_at::date<=$2::date AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id=p.id)) x
	LEFT JOIN bank_accounts k ON k.id=x.account AND k.company_id=$1 WHERE x.day>$2::date-100 AND x.day<$3::date ORDER BY x.day,x.key`

// link is what somebody said about a payment and a row of a statement: that they are the same money, or that they are not.
type link struct {
	Payment, Row string
	Is           bool
	Was          string // the row at that time, as bankRow.was says
	Ended        string // GONE, ENTRY, WAITING or BOOKED when the row is not what it was; UNDONE when the payment is not there
	Label        string // of the payment
	Currency     string
	Cents        int64 // of the row, as its day
	Day          time.Time
	SaidBy       string
	SaidAt       time.Time
}

// An import can be undone, and a row can turn out to be an entry that was recorded before. What was said about it does not
// hold any more then. For what else can become of a row see endedBy.
const links = `SELECT l.payment,l.bank_transaction_id::text,l.is_payment,l.was,CASE WHEN t.id IS NULL THEN 'GONE' WHEN t.status='MATCHED' THEN 'ENTRY' ELSE '' END,
		l.label,l.currency,(l.amount*100)::bigint,l.day,COALESCE(NULLIF(u.name,''),u.email,''),l.said_at
	FROM forecast_payment_rows l LEFT JOIN (bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id AND b.company_id=$1) ON t.id=l.bank_transaction_id LEFT JOIN users u ON u.id=l.said_by
	WHERE l.company_id=$1 ORDER BY l.said_at,l.payment,l.day,l.bank_transaction_id`

// endedBy says why a link does not hold any more: a row that was booked or reconciled waits again, or one that was not
// booked as something else is now.
func (l link) endedBy(row *bankRow) string {
	switch now := row.was(); {
	case now == "WAITING" && l.Was != "WAITING":
		return "WAITING"
	case now == "ELSEWHERE" && l.Was != "ELSEWHERE":
		return "BOOKED"
	}
	return ""
}

// paidParts are the transfers of a payroll, one for each employee, and of claims that were paid together: one for each
// employee or for each claim. Way tells these two apart.
const paidParts = `SELECT 'payroll:'||x.id,1,(l.net_pay*100)::bigint FROM payroll_payments x JOIN payroll_runs r ON r.id=x.run_id JOIN payroll_run_lines l ON l.run_id=r.id WHERE r.company_id=$1 AND x.undone_at IS NULL AND x.paid_on>$2::date-100 AND l.net_pay<>0
	UNION ALL SELECT 'claims:'||e.payment_id,1,(SUM(e.amount)*100)::bigint FROM hr_expense_claims e JOIN expense_payments x ON x.id=e.payment_id WHERE x.company_id=$1 AND x.paid_on>$2::date-100 GROUP BY e.payment_id,e.employee_id
	UNION ALL SELECT 'claims:'||e.payment_id,2,(e.amount*100)::bigint FROM hr_expense_claims e JOIN expense_payments x ON x.id=e.payment_id WHERE x.company_id=$1 AND x.paid_on>$2::date-100`

// openParts are those of what is still to be paid, by the reference of its line.
const openParts = `SELECT 'payroll-run:'||r.id,1,(l.net_pay*100)::bigint FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id JOIN payroll_run_lines l ON l.run_id=r.id
		WHERE r.company_id=$1 AND r.status='POSTED' AND p.pay_date>=$2::date-31 AND l.net_pay<>0 AND NOT EXISTS (SELECT 1 FROM payroll_payments x WHERE x.run_id=r.id AND x.undone_at IS NULL)
	UNION ALL SELECT 'expense-claims:'||e.currency,1,(SUM(e.amount)*100)::bigint FROM hr_expense_claims e WHERE e.company_id=$1 AND e.status='APPROVED' AND e.payment_id IS NULL AND e.settled_at IS NULL GROUP BY e.currency,e.employee_id
	UNION ALL SELECT 'expense-claims:'||e.currency,2,(e.amount*100)::bigint FROM hr_expense_claims e WHERE e.company_id=$1 AND e.status='APPROVED' AND e.payment_id IS NULL AND e.settled_at IS NULL
	UNION ALL SELECT 'payment-batch:'||t.batch_id,1,(t.amount*100)::bigint FROM (` + toPay + `) t
	UNION ALL SELECT 'payment-batch:'||t.batch_id,2,(SUM(t.amount)*100)::bigint FROM (` + toPay + `) t JOIN treasury_payment_batch_items i ON i.id=t.id GROUP BY t.batch_id,i.supplier_id,i.bank_account_id`

// parts are the transfers of payments, in one or two ways.
type parts map[string]map[int][]int64

func readParts(ctx context.Context, tx pgx.Tx, query string, company int64, today time.Time) (parts, error) {
	rows, err := tx.Query(ctx, query, company, today)
	if err != nil {
		return nil, err
	}
	var key string
	var way int
	var cents int64
	found := parts{}
	_, err = pgx.ForEachRow(rows, []any{&key, &way, &cents}, func() error {
		if found[key] == nil {
			found[key] = map[int][]int64{}
		}
		found[key][way] = append(found[key][way], cents)
		return nil
	})
	return found, err
}

// ways are the parts of a payment of so much, if they are all of it.
func (p parts) ways(key string, cents int64) [][]int64 {
	var list [][]int64
	for way := 1; way <= 2; way++ {
		amounts, sum, usable := p[key][way], int64(0), true
		for _, one := range amounts {
			sum, usable = sum+one, usable && one > 0
		}
		if usable && len(amounts) > 1 && sum == -cents {
			list = append(list, amounts)
		}
	}
	return list
}

// slot is where a row is looked for. The account is 0 for a payment that names none.
type slot struct {
	account  int64
	currency string
	cents    int64
	day      int
}

func dayOf(day time.Time) int { return int(day.Unix() / (24 * 60 * 60)) }

func daysApart(a, b time.Time) int { return dayOf(b) - dayOf(a) }

// calendar has the rows that can be matched.
type calendar map[slot][]*bankRow

func (c calendar) put(row *bankRow) {
	for _, account := range []int64{0, row.Account} {
		at := slot{account, row.Currency, row.Cents, dayOf(row.Day)}
		c[at] = append(c[at], row)
	}
}

// at finds a row of an amount that is so many days after a payment, or else before it.
func (c calendar) at(p *payment, cents int64, apart, early int) *bankRow {
	days := []int{apart, -apart}
	if apart == 0 || apart > early {
		days = days[:1]
	}
	for _, day := range days {
		for _, row := range c[slot{p.Account, p.Currency, cents, dayOf(p.Day) + day}] {
			if !row.explained() && !p.refused[row.ID] {
				return row
			}
		}
	}
	return nil
}

// statement is what the rows of the bank accounts explain.
type statement struct {
	rows     []*bankRow // by day
	payments []*payment
	ended    []link // that somebody made and that do not hold any more
}

// readStatement looks at the bank accounts of a company as they are on a day, and at payments before another one.
func readStatement(ctx context.Context, tx pgx.Tx, company int64, today, until time.Time) (*statement, error) {
	rows, err := tx.Query(ctx, bankRows, company, today)
	if err != nil {
		return nil, fmt.Errorf("rows of bank accounts: %w", err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowToAddrOfStructByPos[bankRow])
	if err != nil {
		return nil, fmt.Errorf("rows of bank accounts: %w", err)
	}
	if rows, err = tx.Query(ctx, payments, company, today, until); err != nil {
		return nil, fmt.Errorf("payments: %w", err)
	}
	paid, err := pgx.CollectRows(rows, pgx.RowToAddrOfStructByPos[payment])
	if err != nil {
		return nil, fmt.Errorf("payments: %w", err)
	}
	if rows, err = tx.Query(ctx, links, company); err != nil {
		return nil, fmt.Errorf("links of payments: %w", err)
	}
	said, err := pgx.CollectRows(rows, pgx.RowToStructByPos[link])
	if err != nil {
		return nil, fmt.Errorf("links of payments: %w", err)
	}
	return newStatement(all, paid, said, func() (parts, error) { return readParts(ctx, tx, paidParts, company, today) })
}

// newStatement finds the rows that each payment is. Of what it consists is only read when a row alone does not tell.
func newStatement(all []*bankRow, paid []*payment, said []link, consists func() (parts, error)) (*statement, error) {
	s := &statement{payments: paid}
	var entries []*payment
	for _, row := range all {
		if row.left = row.Cents; row.State == "RECORDED" && !row.Matched {
			entries = append(entries, &payment{Account: row.Account, Currency: row.Currency, Cents: row.Cents, Day: row.Day})
		}
	}
	s.rows = slices.SortedStableFunc(slices.Values(all), func(a, b *bankRow) int { return a.Day.Compare(b.Day) })
	for _, p := range paid {
		p.missing, p.refused = p.Cents, map[string]bool{}
	}
	s.follow(said)

	waiting, shown := calendar{}, calendar{}
	for _, row := range s.rows {
		if row.State == "WAITING" {
			waiting.put(row)
		}
		if row.State != "RECORDED" && !row.Elsewhere {
			shown.put(row)
		}
	}
	nearest(entries, twiceDays, twiceDays, waiting, func(_ *payment, row *bankRow) { row.entry = true })
	left := nearest(slices.DeleteFunc(slices.Clone(paid), func(p *payment) bool { return p.linked }), earlyDays, lateDays, shown, func(p *payment, row *bankRow) { p.is(row) })
	if len(left) == 0 {
		return s, nil
	}
	transfers, err := consists()
	if err != nil {
		return nil, fmt.Errorf("parts of payments: %w", err)
	}
	for _, p := range left {
		for _, amounts := range transfers.ways(p.Key, p.Cents) {
			if p.missing != 0 {
				p.together(amounts, shown)
			}
		}
	}
	return s, nil
}

// nearest gives a row of its amount to each of the payments, those that are the fewest days apart first, and returns the
// payments that got none. A row is one payment.
func nearest(list []*payment, early, late int, rows calendar, found func(*payment, *bankRow)) []*payment {
	for apart := 0; apart <= late; apart++ {
		list = slices.DeleteFunc(list, func(p *payment) bool {
			row := rows.at(p, p.Cents, apart, early)
			if row != nil {
				found(p, row)
			}
			return row != nil
		})
	}
	return list
}

func (p *payment) is(row *bankRow) {
	p.rows, row.payments = append(p.rows, row), append(row.payments, p)
	p.missing -= row.Cents
}

// together finds a row for every transfer of a payment, or leaves it as it is.
func (p *payment) together(amounts []int64, rows calendar) {
	for _, cents := range amounts {
		var row *bankRow
		for apart := 0; apart <= togetherDays && row == nil; apart++ {
			row = rows.at(p, -cents, apart, togetherDays)
		}
		if row == nil {
			for _, row := range p.rows {
				row.payments = nil
			}
			p.rows, p.missing = nil, p.Cents
			return
		}
		p.is(row)
	}
}

// follow does what people have said. A row can be several payments, up to its amount: banks take many out as one. In
// another currency nobody knows how much of it is a payment, so it is all of each.
func (s *statement) follow(said []link) {
	rows, paid := map[string]*bankRow{}, map[string]*payment{}
	for _, row := range s.rows {
		rows[row.ID] = row
	}
	for _, p := range s.payments {
		paid[p.Key] = p
	}
	for _, l := range said {
		p, row := paid[l.Payment], rows[l.Row]
		if l.Is && l.Ended == "" && row != nil {
			l.Ended = l.endedBy(row)
		}
		if p != nil {
			p.said = append(p.said, l)
		} else {
			l.Ended = "UNDONE"
		}
		switch {
		case l.Ended != "":
			if l.Is {
				s.ended = append(s.ended, l)
			}
		case row == nil: // of another time
		case !l.Is:
			p.refused[l.Row] = true
		default:
			if p.linked = true; row.Currency != p.Currency {
				p.missing, row.left, row.abroad = 0, 0, true
			} else {
				most := max(p.missing, row.left) // both are below zero
				p.missing, row.left = p.missing-most, row.left-most
			}
			p.rows, row.payments = append(p.rows, row), append(row.payments, p)
		}
	}
}

// unbooked are the rows that nobody has booked and that are no entry that was recorded before.
func (s *statement) unbooked() []*bankRow {
	return slices.DeleteFunc(slices.Clone(s.rows), func(row *bankRow) bool { return row.State != "WAITING" || row.entry })
}

// offered calls do for each row that somebody can link to a payment: money that has left an account within a month before
// or after it, on a statement or as an entry that somebody has made by hand. Rows that are other payments altogether, as
// somebody has said, are not among them.
func (s *statement) offered(p *payment, do func(*bankRow)) {
	first, _ := slices.BinarySearchFunc(s.rows, p.Day.AddDate(0, 0, -lateDays), func(row *bankRow, day time.Time) int { return row.Day.Compare(day) })
	for _, row := range s.rows[first:] {
		if daysApart(p.Day, row.Day) > lateDays {
			return
		}
		if row.Cents < 0 && (row.State != "RECORDED" || row.ByHand) && (row.left != 0 || row.abroad && row.Currency != p.Currency || slices.Contains(row.payments, p)) {
			do(row)
		}
	}
}

// candidates are these rows: those of the same amount first, then the others in that currency, then those in other ones,
// each beginning with the nearest days.
func (s *statement) candidates(p *payment) []*bankRow {
	var list []*bankRow
	places := map[*bankRow]int{}
	s.offered(p, func(row *bankRow) {
		apart := daysApart(p.Day, row.Day)
		place := max(apart, -apart)
		if row.Currency != p.Currency {
			place += 2000
		} else if row.Cents != p.Cents {
			place += 1000
		}
		list, places[row] = append(list, row), place
	})
	slices.SortStableFunc(list, func(a, b *bankRow) int { return places[a] - places[b] })
	return list
}

// amountOf writes hundredths as an amount.
func amountOf(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

// centsOf is an amount in hundredths, unless it has more digits than that.
func centsOf(amount string) (int64, bool) {
	value, err := fx.ParseDecimal(amount)
	if err != nil || value.Cmp(value.Round(2)) != 0 {
		return 0, false
	}
	cents, err := strconv.ParseInt(strings.Replace(plain(value), ".", "", 1), 10, 64)
	return cents, err == nil
}

// entries are what the statement changes about the balances, and what is remarked about it.
func (s *statement) entries(today time.Time) []entry {
	var list []entry
	var sums []int64
	places := map[string]int{}
	add := func(key string, cents int64, e entry) {
		at, known := places[key]
		if !known {
			at = len(list)
			places[key], list, sums = at, append(list, e), append(sums, 0)
		}
		sums[at] += cents
		list[at].Amount = amountOf(sums[at])
		list[at].Count++
	}
	for _, row := range s.rows {
		if !row.entry {
			continue
		}
		ref := fmt.Sprintf("bank-twice:%d", row.Account)
		add(ref, -row.Cents, entry{Kind: string(SourceTypeBankTwice), Ref: ref, Label: row.Name, Currency: row.Currency, Day: today, Certainty: string(CertaintyCommitted), Note: noteTwice, Counts: true})
	}
	for _, row := range s.unbooked() {
		code := remarkWaitingIn
		if row.Cents < 0 {
			code = remarkWaitingOut
		}
		add(code+row.Currency, row.Cents, entry{Currency: row.Currency, Note: code})
	}
	for _, p := range s.payments {
		if !p.reported(today) {
			continue
		}
		if p.missing == 0 || p.Off {
			continue
		}
		e := entry{Kind: string(SourceTypeUnseenPayment), Ref: p.Ref, Label: p.Label, Currency: p.Currency, Amount: amountOf(p.missing), Day: today, Certainty: string(CertaintyCommitted), Count: 1, Counts: true}
		switch {
		case p.Cents > 0:
			e = entry{Label: p.Label, Currency: p.Currency, Amount: e.Amount, Note: remarkNoAccount, Count: 1}
		case p.Day.After(today):
			e.Kind, e.Day = string(SourceTypeBankMovement), p.Day
		case p.Day.Before(today):
			e.DueOn = &p.Day
		}
		list = append(list, e)
	}
	return list
}

func (p *payment) reported(today time.Time) bool { return daysApart(p.Day, today) < unseenDays }

// marked are kinds of money of which a row that nobody has booked may be the payment, in the order in which they get it.
var marked = []SourceType{SourceTypeOpenAR, SourceTypeApprovedPayment, SourceTypeApprovedPayroll, SourceTypePostedAP, SourceTypeExpenseClaim, SourceTypeTaxObligation}

// price is what rows and money that is still to come or to go have in common.
type price struct {
	currency string
	cents    int64
}

// mark compares what is still to come and to go with the rows that nothing explains. What was to come has come; what is
// to go counts all the same, but is only probable. The oldest comes first.
func (s *statement) mark(entries []entry, consists func() (parts, error)) error {
	free := map[price]int{}
	for _, row := range s.unbooked() {
		if !row.explained() {
			free[price{row.Currency, row.Cents}]++
		}
	}
	if len(free) == 0 {
		return nil
	}
	transfers, err := consists()
	if err != nil {
		return err
	}
	var places []int
	for i, e := range entries {
		if slices.Contains(marked, SourceType(e.Kind)) && (e.Note == "" || e.Note == noteCredit || e.Note == remarkTooLate) {
			places = append(places, i)
		}
	}
	due := func(e entry) time.Time {
		if e.DueOn != nil {
			return *e.DueOn
		}
		return e.Day
	}
	slices.SortFunc(places, func(i, j int) int {
		a, b := entries[i], entries[j]
		return cmp.Or(cmp.Compare(slices.Index(marked, SourceType(a.Kind)), slices.Index(marked, SourceType(b.Kind))), due(a).Compare(due(b)), cmp.Compare(len(a.Ref), len(b.Ref)), cmp.Compare(a.Ref, b.Ref))
	})
	for _, i := range places {
		e := &entries[i]
		cents, exact := centsOf(e.Amount)
		if !exact {
			continue
		}
		for _, amounts := range append([][]int64{{-cents}}, transfers.ways(e.Ref, cents)...) {
			wanted := map[price]int{}
			for _, one := range amounts {
				wanted[price{e.Currency, -one}]++
			}
			enough := true
			for at, n := range wanted {
				enough = enough && free[at] >= n
			}
			if !enough {
				continue
			}
			for at, n := range wanted {
				free[at] -= n
			}
			if e.Note, e.Certainty = noteMaybePaid, string(CertaintyProbable); cents > 0 {
				e.Note, e.Counts = remarkArrived, false
			}
			break
		}
	}
	return nil
}
