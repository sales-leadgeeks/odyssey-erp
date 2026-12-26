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
// This file finds out which of them the statement shows. A row is one payment, and no other one, when it is of the same
// amount and of about the same day: only rows of those days are looked at, the oldest first, for the oldest payment
// first. As the days are as many for each payment, no other order finds more pairs.

const (
	twiceDays  = 31 // how far an entry and its row on the statement can be apart, as on the page of the account
	earlyDays  = 5  // how long before the recorded day of a payment the bank can have made it
	lateDays   = 31 // and after it
	unseenDays = 31 // for how long a payment that is on no statement is taken off
)

// bankRow is a row of a bank account. Amounts are in hundredths, as those tables have them.
type bankRow struct {
	ID        string
	Account   int64
	Name      string // of the account
	Currency  string
	Cents     int64
	Day       time.Time
	State     string // WAITING for somebody to book it, STATED: on a statement and dealt with, or RECORDED here before
	Elsewhere bool   // booked, but not to an account to which payments go
	used      bool
}

// The rows of an account that is switched on and that wait, whatever their age, the entries that can be the same money,
// and the other rows of statements of about three months: as many days as payments below, and more.
const bankRows = `WITH waiting AS MATERIALIZED (SELECT t.id,t.bank_account_id,t.amount,t.date FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id WHERE b.company_id=$1 AND b.is_active AND t.status='PENDING' AND t.gl_journal_id IS NULL AND t.date<=$2::date),
	pays AS MATERIALIZED (SELECT account_id FROM account_mappings WHERE key IN ('ap.payment.ap','ap.payment.cash','ar.payment.ar','ar.payment.cash') AND (company_id=$1 OR company_id IS NULL)
		UNION SELECT account_id FROM payroll_account_mappings WHERE company_id=$1 AND mapping_type='PAYROLL_PAYABLE' UNION SELECT p.payable_account_id FROM payroll_payment_batches p JOIN payroll_runs r ON r.id=p.run_id WHERE r.company_id=$1
		UNION SELECT payable_account_id FROM expense_settings WHERE company_id=$1 UNION SELECT payable_account_id FROM hr_expense_claims WHERE company_id=$1 AND payable_account_id IS NOT NULL),
	taken AS (SELECT id,'WAITING' AS state,FALSE AS elsewhere FROM waiting
		UNION ALL SELECT r.id,'RECORDED',FALSE FROM bank_transactions r WHERE r.import_run_id IS NULL AND r.status IN ('PENDING','CLEARED','RECONCILED') AND (r.status<>'PENDING' OR r.gl_journal_id IS NOT NULL) AND r.date<=$2::date
			AND EXISTS (SELECT 1 FROM waiting w WHERE w.bank_account_id=r.bank_account_id AND w.amount=r.amount) AND NOT EXISTS (SELECT 1 FROM bank_transactions other WHERE other.same_as=r.id)
		UNION ALL SELECT t.id,'STATED',t.gl_journal_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM journal_lines l JOIN pays p ON p.account_id=l.account_id WHERE l.je_id=t.gl_journal_id AND l.account_id<>b.gl_account_id)
			FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id WHERE b.company_id=$1 AND t.import_run_id IS NOT NULL AND t.status<>'MATCHED' AND (t.status<>'PENDING' OR t.gl_journal_id IS NOT NULL OR NOT b.is_active) AND t.date BETWEEN $2::date-105 AND $2::date)
	SELECT t.id::text,b.id,b.name,b.currency,(t.amount*100)::bigint,t.date,x.state,x.elsewhere FROM taken x JOIN bank_transactions t ON t.id=x.id JOIN bank_accounts b ON b.id=t.bank_account_id ORDER BY t.date,t.created_at,t.id`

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
	Said     *bool // what somebody said: that it is on the statement, or that it is not
	SaidBy   string
	SaidAt   *time.Time

	rows    []*bankRow
	Missing int64 // of its amount, what is on no statement
	Assumed bool  // its rows were booked to another account, or are on another bank account
}

const payments = `SELECT x.key,x.ref,x.label,x.currency,x.cents,x.day,COALESCE(x.account,0),a.on_statement,COALESCE(NULLIF(u.name,''),u.email,''),a.said_at FROM (
		SELECT 'payroll:'||x.id AS key,'payroll-run:'||x.run_id AS ref,p.code AS label,b.currency::text,(-x.amount*100)::bigint AS cents,x.paid_on AS day,b.id AS account FROM payroll_payments x JOIN payroll_runs r ON r.id=x.run_id JOIN payroll_periods p ON p.id=r.period_id JOIN bank_accounts b ON b.id=x.bank_account_id WHERE r.company_id=$1 AND x.undone_at IS NULL
		UNION ALL SELECT 'claims:'||x.id,'expense-payment:'||x.id,TO_CHAR(x.paid_on,'YYYY-MM-DD'),b.currency,(-x.amount*100)::bigint,x.paid_on,b.id FROM expense_payments x JOIN bank_accounts b ON b.id=x.bank_account_id WHERE x.company_id=$1 AND x.undone_at IS NULL
		UNION ALL SELECT 'supplier:'||p.id,'ap-payment:'||p.id,p.number||COALESCE(' · '||s.name,''),COALESCE(p.currency::text,c.base_currency),(-p.amount*100)::bigint,p.paid_at,NULL FROM ap_payments p JOIN companies c ON c.id=p.company_id LEFT JOIN suppliers s ON s.id=p.supplier_id
			WHERE p.company_id=$1 AND p.bank_account_id IS NULL AND p.method<>'CASH' AND p.amount>0 AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id=p.id)
		UNION ALL SELECT 'customer:'||p.id,'ar-payment:'||p.id,p.number,COALESCE(p.currency::text,c.base_currency),(p.amount*100)::bigint,p.paid_at::date,NULL FROM ar_payments p JOIN companies c ON c.id=p.company_id
			WHERE p.company_id=$1 AND p.bank_account_id IS NULL AND p.method<>'CASH' AND p.amount>0 AND p.paid_at::date<=$2::date AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id=p.id)) x
	LEFT JOIN forecast_payment_answers a ON a.company_id=$1 AND a.payment=x.key LEFT JOIN users u ON u.id=a.said_by
	WHERE x.day>$2::date-100 AND x.day<$3::date ORDER BY x.day,x.key`

// paidParts are the transfers of which a payment can consist: one for each employee, claim or invoice. Way tells two
// answers for the same payment apart.
const paidParts = `SELECT 'payroll:'||x.id,1,(l.net_pay*100)::bigint FROM payroll_payments x JOIN payroll_runs r ON r.id=x.run_id JOIN payroll_run_lines l ON l.run_id=r.id WHERE r.company_id=$1 AND x.undone_at IS NULL AND x.paid_on>$2::date-100 AND l.net_pay<>0
	UNION ALL SELECT 'claims:'||e.payment_id,1,(SUM(e.amount)*100)::bigint FROM hr_expense_claims e JOIN expense_payments x ON x.id=e.payment_id WHERE x.company_id=$1 AND x.paid_on>$2::date-100 GROUP BY e.payment_id,e.employee_id
	UNION ALL SELECT 'claims:'||e.payment_id,2,(e.amount*100)::bigint FROM hr_expense_claims e JOIN expense_payments x ON x.id=e.payment_id WHERE x.company_id=$1 AND x.paid_on>$2::date-100
	UNION ALL SELECT 'supplier:'||p.id,1,((a.amount-a.withheld)*100)::bigint FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id WHERE p.company_id=$1 AND p.bank_account_id IS NULL AND p.paid_at>$2::date-100`

// openParts are those of what is still to be paid, by the reference of its line.
const openParts = `SELECT 'payroll-run:'||r.id,1,(l.net_pay*100)::bigint FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id JOIN payroll_run_lines l ON l.run_id=r.id
		WHERE r.company_id=$1 AND r.status='POSTED' AND p.pay_date>=$2::date-31 AND l.net_pay<>0 AND NOT EXISTS (SELECT 1 FROM payroll_payments x WHERE x.run_id=r.id AND x.undone_at IS NULL)
	UNION ALL SELECT 'expense-claims:'||e.currency,1,(SUM(e.amount)*100)::bigint FROM hr_expense_claims e WHERE e.company_id=$1 AND e.status='APPROVED' AND e.payment_id IS NULL AND e.settled_at IS NULL GROUP BY e.currency,e.employee_id
	UNION ALL SELECT 'expense-claims:'||e.currency,2,(e.amount*100)::bigint FROM hr_expense_claims e WHERE e.company_id=$1 AND e.status='APPROVED' AND e.payment_id IS NULL AND e.settled_at IS NULL
	UNION ALL SELECT 'payment-batch:'||t.batch_id,1,(t.amount*100)::bigint FROM (` + toPay + `) t
	UNION ALL SELECT 'payment-batch:'||t.batch_id,2,(SUM(t.amount)*100)::bigint FROM (` + toPay + `) t JOIN treasury_payment_batch_items i ON i.id=t.id GROUP BY t.batch_id,i.supplier_id,i.bank_account_id`

type (
	// price is what rows and payments have in common.
	price struct {
		currency string
		cents    int64
	}
	// shelf has the rows that nothing explains yet, by amount, the oldest first.
	shelf map[price][]*bankRow
	// parts are the transfers of a payment, in one or two ways.
	parts map[string]map[int][]int64
)

func (s shelf) put(row *bankRow) {
	at := price{row.Currency, row.Cents}
	s[at] = append(s[at], row)
}

// take finds the first free row of an amount that fits.
func (s shelf) take(currency string, cents int64, fits func(*bankRow) bool) *bankRow {
	for _, row := range s[price{currency, cents}] {
		if !row.used && fits(row) {
			row.used = true
			return row
		}
	}
	return nil
}

// takeAll finds a row for each part, and gives them back when there are not enough.
func (s shelf) takeAll(currency string, amounts []int64, fits func(*bankRow) bool, enough func(found int) bool) []*bankRow {
	var rows []*bankRow
	for _, cents := range amounts {
		if row := s.take(currency, -cents, fits); row != nil {
			rows = append(rows, row)
		}
	}
	if !enough(len(rows)) {
		for _, row := range rows {
			row.used = false
		}
		return nil
	}
	return rows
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

// statement is what the rows of the bank accounts explain.
type statement struct {
	twice    []*bankRow // the same money as an entry that was recorded before: the balance counts both
	unbooked []*bankRow // other rows that nobody has booked
	payments []*payment
	free     shelf // unbooked rows that are no payment that was recorded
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
	s := &statement{}
	s.payments, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*payment, error) {
		p := &payment{}
		err := row.Scan(&p.Key, &p.Ref, &p.Label, &p.Currency, &p.Cents, &p.Day, &p.Account, &p.Said, &p.SaidBy, &p.SaidAt)
		p.Missing = p.Cents
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("payments: %w", err)
	}
	return s, s.match(all, func() (parts, error) { return readParts(ctx, tx, paidParts, company, today) })
}

// match finds the rows that each payment is. What a payment consists of is only read when a row alone does not tell.
func (s *statement) match(all []*bankRow, consists func() (parts, error)) error {
	shown := s.sort(all)
	s.findWhole(shown, true)
	if slices.ContainsFunc(s.payments, (*payment).open) {
		transfers, err := consists()
		if err != nil {
			return fmt.Errorf("parts of payments: %w", err)
		}
		s.findParts(shown, transfers, true, false)
		s.findDays(all, true)
		s.findParts(shown, transfers, true, true)
		s.findWhole(shown, false)
		s.findParts(shown, transfers, false, false)
		s.findDays(all, false)
	}
	s.free = shelf{}
	for _, row := range s.unbooked {
		if !row.used {
			s.free.put(row)
		}
	}
	return nil
}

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

func daysApart(a, b time.Time) int { return int(b.Sub(a) / (24 * time.Hour)) }

// sort takes the rows that are entries recorded before apart from the others, and returns those that can be payments.
func (s *statement) sort(all []*bankRow) shelf {
	recorded := map[int64]shelf{}
	for _, row := range all {
		if row.State != "RECORDED" {
			continue
		}
		if recorded[row.Account] == nil {
			recorded[row.Account] = shelf{}
		}
		recorded[row.Account].put(row)
	}
	shown := shelf{}
	for _, row := range all {
		switch {
		case row.State == "RECORDED":
			continue
		case row.State != "WAITING":
		case recorded[row.Account].take(row.Currency, row.Cents, func(entry *bankRow) bool {
			apart := daysApart(entry.Day, row.Day)
			return apart >= -twiceDays && apart <= twiceDays
		}) != nil:
			s.twice = append(s.twice, row)
			row.used = true
			continue
		default:
			s.unbooked = append(s.unbooked, row)
		}
		shown.put(row)
	}
	return shown
}

// open says whether rows are still looked for.
func (p *payment) open() bool { return p.Said == nil && p.Missing == p.Cents }

// fits says which rows can be a payment. A row of another account than the payment names, or that somebody has booked to
// an account to which no payments go, is only taken when nothing better is there; the page says so.
func (p *payment) fits(sure bool) func(*bankRow) bool {
	return func(row *bankRow) bool {
		return p.about(row.Day) && (!sure || !row.Elsewhere && (p.Account == 0 || p.Account == row.Account))
	}
}

func (p *payment) about(day time.Time) bool {
	apart := daysApart(p.Day, day)
	return apart >= -earlyDays && apart <= lateDays
}

func (p *payment) found(rows []*bankRow, sure bool) {
	p.rows, p.Assumed, p.Missing = rows, !sure, p.Cents
	for _, row := range rows {
		p.Missing -= row.Cents
	}
}

func (s *statement) findWhole(shown shelf, sure bool) {
	for _, p := range s.payments {
		if !p.open() {
			continue
		}
		if row := shown.take(p.Currency, p.Cents, p.fits(sure)); row != nil {
			p.found([]*bankRow{row}, sure)
		}
	}
}

// findParts looks for payments that left as several transfers. Most is for one of which the statement shows most of
// them: the others are taken off.
func (s *statement) findParts(shown shelf, consists parts, sure, most bool) {
	for _, p := range s.payments {
		if !p.open() || p.Cents > 0 {
			continue
		}
		for _, amounts := range consists.ways(p.Key, p.Cents) {
			rows := shown.takeAll(p.Currency, amounts, p.fits(sure), func(found int) bool { return found == len(amounts) || most && 2*found > len(amounts) })
			if rows != nil {
				p.found(rows, sure)
				break
			}
		}
	}
}

// findDays looks for payments that left as transfers of which nobody knows the amounts: everything that left one account
// on one day and that nothing else explains, or all rows of one amount among it, is exactly the payment.
func (s *statement) findDays(all []*bankRow, sure bool) {
	type place struct {
		account int64
		day     time.Time
	}
	var places []place
	days := map[place][]*bankRow{}
	for _, row := range all {
		if row.State == "RECORDED" || row.used || row.Cents >= 0 {
			continue
		}
		at := place{row.Account, row.Day}
		if days[at] == nil {
			places = append(places, at)
		}
		days[at] = append(days[at], row)
	}
	for _, p := range s.payments {
		if !p.open() || p.Cents > 0 {
			continue
		}
		fits := p.fits(sure)
		for _, at := range places {
			if !p.about(at.day) {
				continue
			}
			var rows []*bankRow
			var sum int64
			same := map[int64]int64{}
			for _, row := range days[at] {
				if !row.used && fits(row) && row.Currency == p.Currency {
					rows, sum = append(rows, row), sum+row.Cents
					same[row.Cents] += row.Cents
				}
			}
			if sum != p.Cents {
				one := slices.IndexFunc(rows, func(row *bankRow) bool { return same[row.Cents] == p.Cents })
				if one < 0 {
					continue
				}
				cents := rows[one].Cents
				rows = slices.DeleteFunc(rows, func(row *bankRow) bool { return row.Cents != cents })
			}
			for _, row := range rows {
				row.used = true
			}
			p.found(rows, sure)
			break
		}
	}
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
	for _, row := range s.twice {
		ref := fmt.Sprintf("bank-twice:%d", row.Account)
		add(ref, -row.Cents, entry{Kind: string(SourceTypeBankTwice), Ref: ref, Label: row.Name, Currency: row.Currency, Day: today, Certainty: string(CertaintyCommitted), Note: noteTwice, Counts: true})
	}
	for _, row := range s.unbooked {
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
		e := entry{Ref: p.Ref, Label: p.Label, Currency: p.Currency, Amount: amountOf(p.Cents), Day: today, Certainty: string(CertaintyCommitted), Count: 1}
		switch {
		case p.Cents > 0:
			if e.Note = remarkNoAccount; p.Missing == 0 {
				continue
			}
		case p.Said != nil && *p.Said:
			e.Note = remarkSaid
		case p.Missing == 0 && !p.Assumed:
			continue
		case p.Missing == 0:
			e.Note = remarkAssumed
		default:
			e.Kind, e.Amount, e.Counts = string(SourceTypeUnseenPayment), amountOf(p.Missing), true
			if p.Day.After(today) {
				e.Kind, e.Day = string(SourceTypeBankMovement), p.Day
			} else if p.Day.Before(today) {
				e.DueOn = &p.Day
			}
		}
		list = append(list, e)
	}
	return list
}

func (p *payment) reported(today time.Time) bool { return daysApart(p.Day, today) < unseenDays }

// marked are kinds of money of which a row that nobody has booked may be the payment, in the order in which they get it.
var marked = []SourceType{SourceTypeOpenAR, SourceTypeApprovedPayment, SourceTypeApprovedPayroll, SourceTypePostedAP, SourceTypeExpenseClaim, SourceTypeTaxObligation}

// mark compares what is still to come and to go with the rows that nothing explains. What was to come has come; what is
// to go counts all the same, but is only probable. The oldest gets the first row.
func (s *statement) mark(entries []entry, consists parts) {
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
	anyDay := func(*bankRow) bool { return true }
	for _, i := range places {
		e := &entries[i]
		cents, exact := centsOf(e.Amount)
		switch {
		case !exact || s.free.take(e.Currency, cents, anyDay) == nil:
		case cents > 0:
			e.Note, e.Counts = remarkArrived, false
		default:
			e.Note, e.Certainty = noteMaybePaid, string(CertaintyProbable)
		}
	}
	for _, all := range []bool{true, false} {
		for _, i := range places {
			e := &entries[i]
			cents, exact := centsOf(e.Amount)
			if !exact || e.Note != "" {
				continue
			}
			for _, amounts := range consists.ways(e.Ref, cents) {
				if s.free.takeAll(e.Currency, amounts, anyDay, func(found int) bool { return found > 0 && (found == len(amounts) || !all) }) == nil {
					continue
				}
				if e.Note = notePartlyPaid; all {
					e.Note, e.Certainty = noteMaybePaid, string(CertaintyProbable)
				}
				break
			}
		}
	}
}
