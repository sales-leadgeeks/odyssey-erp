//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// chosen gives the till an account of its own for a purpose, for the time of the test.
func (f *tillSuite) chosen(key, kind string) int64 {
	account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$2,$3::account_type) RETURNING id`, key[4:min(len(key), 8)]+f.suffix[6:], key, kind)
	f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('POS',$1,$2) ON CONFLICT (module,key) DO UPDATE SET account_id=$2`, key, account)
	f.t.Cleanup(func() {
		_, err := f.pool.Exec(context.Background(), `DELETE FROM account_mappings WHERE module='POS' AND key=$1`, key)
		require.NoError(f.t, err)
	})
	return account
}

func (f *tillSuite) balance(account int64) string {
	return f.text(`SELECT TRIM_SCALE(COALESCE(SUM(l.debit-l.credit),0))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.company_id=$2`, account, f.company)
}

func (f *tillSuite) lineOf(ticket, product int64) string {
	return fmt.Sprint(f.id(`SELECT id FROM pos_ticket_lines WHERE ticket_id=$1 AND product_id=$2`, ticket, product))
}

func ticketPage(ticket int64) string { return fmt.Sprintf("/pos/history/tickets/%d", ticket) }

// returns sends the form of a ticket: a quantity for each line, and how the money goes back.
func (f *tillSuite) returns(c *sweepClient, ticket int64, method string, lines ...string) string {
	form := url.Values{"reason": {"broken"}, "method": {method}, "request": {uuid.NewString()}}
	for i := 0; i < len(lines); i += 2 {
		form.Add("ticket_line_id", lines[i])
		form.Add("quantity", lines[i+1])
	}
	_, said := c.tell(ticketPage(ticket)+"/return", form)
	return said
}

// TestGoodsComeBackOneByOne: single lines of a ticket go back, with their part of price, discount and tax, by the way
// the money came, and all of them together are the ticket to the cent, in stock, ledger and tax.
func TestGoodsComeBackOneByOne(t *testing.T) {
	f := newTillSuite(t)
	clerk, _ := f.everything("clerk", f.company)
	f.taxed(f.company, clerk)
	f.exec(`UPDATE tax_account_mappings SET account_id=$2 WHERE company_id=$1 AND category='VAT_OUTPUT'`, f.company, f.accounts[2])
	f.exec(`UPDATE company_tax_identities SET retail_in_total=TRUE WHERE company_id=$1`, f.company)
	card := f.chosen("pos.card", "ASSET")
	session := f.open(f.cashier, f.terminal, "0")

	// Three at 100 less 0.10 for all, 11.5% of 299.90 = 34.49, and one at 5: 339.39.
	sale := f.did(f.manager, "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[{"product_id":%d,"quantity":3,"discount_cents":10},%s]}`, session, f.a, f.line(f.b, 1)))
	f.did(f.manager, fmt.Sprintf("/tickets/%d/payments", sale), pay("CARD", 30000, "one"))
	f.did(f.manager, fmt.Sprintf("/tickets/%d/payments", sale), pay("CASH", 3939, "two"))
	require.Equal(t, "39.39 300", f.balance(f.accounts[0])+" "+f.balance(card), "each where it was paid")
	line, other := f.lineOf(sale, f.a), f.lineOf(sale, f.b)
	money := func() string {
		return f.text(`SELECT STRING_AGG(b.method||' '||TRIM_SCALE(b.amount),', ' ORDER BY b.refund_id,b.method) FROM pos_refund_payments b JOIN pos_refunds r ON r.id=b.refund_id WHERE r.ticket_id=$1`, sale)
	}

	// Who sells looks at nothing here, and who looks takes nothing back.
	require.Equal(t, http.StatusForbidden, f.cashier.do(http.MethodGet, ticketPage(sale), nil, nil).Code)
	viewer := f.signIn("viewer")
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, ticketPage(sale)+"/return", url.Values{"all": {"1"}, "reason": {"x"}}, nil).Code)
	require.NotContains(t, viewer.do(http.MethodGet, ticketPage(sale), nil, nil).Body.String(), "Comes back now")

	require.Contains(t, f.returns(f.manager, sale, "CASH", line, "", other, ""), "amount cannot be used", "an empty form is not everything")
	require.Contains(t, f.returns(f.manager, sale, "CASH", line, "4"), "More than what is left")
	require.Contains(t, f.returns(f.manager, sale, "CASH", line, "-1"), "amount cannot be used")
	require.Contains(t, f.returns(f.manager, sale, "CASH", line, "1.5"), "amount cannot be used")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM pos_refunds WHERE ticket_id=$1`, sale))

	// One of three: 99.97 and 11.50. The cash that was paid is not enough, so the rest goes to the card.
	f.stock(f.a, 7, 60) // something dearer has arrived
	form := url.Values{"reason": {"broken"}, "method": {"CASH"}, "request": {uuid.NewString()}, "ticket_line_id": {line}, "quantity": {"1"}}
	_, said := f.manager.tell(ticketPage(sale)+"/return", form)
	require.Regexp(t, `Give back cash \w+ 39,39, card \w+ 72,08`, said, "whoever stands at the till has to know")
	form.Set("quantity", "2")
	_, said = f.manager.tell(ticketPage(sale)+"/return", form)
	require.Contains(t, said, "recorded before", "the same form, sent again with something else")
	require.Regexp(t, `"returned_cents":11147,?`, f.manager.do(http.MethodGet, "/pos/tickets/recent", nil, nil).Body.String())
	f.exec(`UPDATE account_mappings SET account_id=$1 WHERE key='pos.sales'`, f.chosen("pos.other", "REVENUE")) // the sale stays where it was
	require.Equal(t, "CASH 39.39, CARD 72.08", f.text(`SELECT STRING_AGG(b.method||' '||TRIM_SCALE(b.amount),', ' ORDER BY b.method DESC) FROM pos_refund_payments b JOIN pos_refunds r ON r.id=b.refund_id WHERE r.ticket_id=$1`, sale))
	require.Equal(t, "COMPLETED", f.text(`SELECT status FROM pos_tickets WHERE id=$1`, sale))
	require.Equal(t, "0 227.92", f.balance(f.accounts[0])+" "+f.balance(card))
	require.Equal(t, "8@57.5", f.have(f.a), "7 at 60, and one at the 40 at which it left")
	require.Contains(t, f.returns(f.manager, sale, "CASH", line, "1", other, "1"), "The return was recorded")
	body := f.manager.do(http.MethodGet, ticketPage(sale), nil, nil).Body.String()
	require.Contains(t, body, "1 × ")
	require.Contains(t, body, "72,08")
	require.Contains(t, f.returns(f.manager, sale, "CASH", other, "1"), "More than what is left")

	// Somebody at the terminal takes the rest back.
	require.Contains(t, money(), "CARD 116.45")
	require.Contains(t, f.call(f.manager, fmt.Sprintf("/tickets/%d/refund", sale), `{"reason":"all of it"}`).Body.String(), `"returned":[{"method":"CARD","cents":11147}]`)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.debit=0 AND l.credit=0`, f.company))
	require.Equal(t, "REFUNDED", f.text(`SELECT status FROM pos_tickets WHERE id=$1`, sale))
	require.Equal(t, "339.39 34.49", f.text(`SELECT TRIM_SCALE(SUM(b.amount+b.tax_amount))||' '||TRIM_SCALE(SUM(b.tax_amount)) FROM pos_refund_lines b JOIN pos_refunds r ON r.id=b.refund_id WHERE r.ticket_id=$1`, sale))
	require.Equal(t, "0 0 0", f.books())
	require.Equal(t, "0", f.balance(card))
	require.Equal(t, "10@54", f.have(f.a))

	// Each of them has a tax record, and they agree with the ledger.
	service := tax.NewService(tax.NewRepository(f.pool), nil)
	_ = service.ProcessPending(t.Context(), 1000)
	month := f.id(`INSERT INTO tax_periods(company_id,accounting_period_id) SELECT $1,id FROM accounting_periods WHERE CURRENT_DATE BETWEEN start_date AND end_date ORDER BY company_id=$1 DESC LIMIT 1 ON CONFLICT (company_id,accounting_period_id) DO UPDATE SET company_id=$1 RETURNING id`, f.company)
	recap, err := service.Recap(t.Context(), f.company, month)
	require.NoError(t, err)
	at := slices.IndexFunc(recap, func(l tax.RecapLine) bool { return l.Category == "VAT_OUTPUT" })
	require.GreaterOrEqual(t, at, 0)
	require.Equal(t, 4, int(recap[at].DocumentCount))
	require.Zero(t, recap[at].Difference, "each document as its journal is rounded")
	require.Equal(t, "34 35", f.text(`SELECT STRING_AGG(v::text,' ' ORDER BY v) FROM (SELECT SUM(ROUND(vat_amount)) AS v FROM tax_documents WHERE company_id=$1 AND source_type LIKE 'POS_%' GROUP BY source_type) x`, f.company), "34.49 sold; 11.50, 11.49 and 11.50 returned, each in whole rupiah")
	require.EqualValues(t, 3, f.id(`SELECT COUNT(*) FROM tax_documents d JOIN pos_refunds r ON r.id=d.source_id WHERE d.source_type='POS_REFUND' AND r.ticket_id=$1`, sale))

	// Two at once cannot give back more than there is, and a form that is sent twice counts once.
	second := f.sell(f.cashier, session, f.line(f.a, 4))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", second), pay("CASH", f.id(`SELECT (total*100)::bigint FROM pos_tickets WHERE id=$1`, second), "k"))
	line = f.lineOf(second, f.a)
	form = url.Values{"reason": {"x"}, "request": {uuid.NewString()}, "ticket_line_id": {line}, "quantity": {"1"}}
	var wg sync.WaitGroup
	for i := range 12 {
		c := f.signIn("manager")
		wg.Go(func() {
			if i%2 == 0 {
				c.do(http.MethodPost, ticketPage(second)+"/return", form, nil)
			} else {
				c.do(http.MethodPost, ticketPage(second)+"/return", url.Values{"reason": {"x"}, "request": {uuid.NewString()}, "ticket_line_id": {line}, "quantity": {"2"}}, nil)
			}
		})
	}
	wg.Wait()
	require.Equal(t, "3 COMPLETED", f.text(`SELECT TRIM_SCALE(SUM(b.quantity))||' '||(SELECT status FROM pos_tickets WHERE id=$1) FROM pos_refund_lines b JOIN pos_refunds r ON r.id=b.refund_id WHERE r.ticket_id=$1`, second))

	// A ticket of an earlier release booked no tax: all or nothing.
	old := f.sell(f.cashier, session, f.line(f.b, 2))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", old), pay("CASH", 1000, "k"))
	f.exec(`UPDATE pos_tickets SET completed_at=NULL WHERE id=$1`, old)
	require.Contains(t, f.returns(f.manager, old, "", f.lineOf(old, f.b), "1"), "only be refunded as a whole")
	_, said = f.manager.tell(ticketPage(old)+"/return", url.Values{"all": {"1"}, "reason": {"x"}})
	require.Contains(t, said, "The return was recorded")
	require.Equal(t, "REFUNDED", f.text(`SELECT status FROM pos_tickets WHERE id=$1`, old))
	// One of the first release may have no lines.
	bare := f.id(`INSERT INTO pos_tickets(company_id,session_id,number,currency,total,status,created_by) SELECT company_id,session_id,'BARE'||id,currency,10,'COMPLETED',created_by FROM pos_tickets WHERE id=$1 RETURNING id`, old)
	f.exec(`INSERT INTO pos_payments(ticket_id,method,amount,idempotency_key) VALUES($1,'CARD',10,'k')`, bare)
	_, said = f.manager.tell(ticketPage(bare)+"/return", url.Values{"all": {"1"}, "reason": {"x"}})
	require.Contains(t, said, "Give back card")
}

// TestSessionsAndTheirDifferences: the sessions of a company are listed with what was counted, and what a drawer had
// too much or too little is accepted by somebody else, with its journal.
func TestSessionsAndTheirDifferences(t *testing.T) {
	f := newTillSuite(t)
	difference := f.chosen("pos.difference", "EXPENSE")
	f.user("other", f.company, "pos.manage")
	other := f.signIn("other")
	session := f.open(f.cashier, f.terminal, "100")
	sale := f.sell(f.cashier, session, f.line(f.b, 4))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", sale), pay("CASH", 2000, "k"))
	at := fmt.Sprintf("/pos/history/sessions/%d", session)
	paidByCard := f.sell(f.cashier, session, f.line(f.b, 1))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", paidByCard), pay("CARD", 500, "k"))
	open := other.do(http.MethodGet, at, nil, nil).Body.String()
	require.Contains(t, open, "The drawer is still open")
	require.Contains(t, open, "Kartu / Card</td>")
	require.NotContains(t, open, "Tunai / Cash</td>", "the cashier counts first")

	require.Equal(t, http.StatusOK, f.call(f.manager, fmt.Sprintf("/sessions/%d/close", session), `{"closing_amount":118.5}`).Code)
	list := other.do(http.MethodGet, "/pos/history", nil, nil).Body.String()
	require.Contains(t, list, at+`"`)
	require.Contains(t, list, "-1,50")
	require.Contains(t, list, "Not accepted")
	require.Contains(t, other.do(http.MethodGet, "/pos/history?differences=1", nil, nil).Body.String(), at+`"`)
	number := f.text(`SELECT number FROM pos_tickets WHERE id=$1`, sale)
	w := other.do(http.MethodGet, "/pos/history?"+url.Values{"number": {number[8:]}}.Encode(), nil, nil)
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.Equal(t, ticketPage(sale), w.Header().Get("Location"))

	form := url.Values{"note": {"wrong change"}, "date": {shared.BusinessToday().Format(time.DateOnly)}}
	require.Contains(t, f.manager.do(http.MethodGet, at, nil, nil).Body.String(), "Somebody else accepts this difference")
	_, said := f.manager.tell(at+"/accept", form)
	require.Contains(t, said, "Somebody else accepts", "who counted it does not accept it")
	require.Equal(t, http.StatusForbidden, f.signIn("viewer").do(http.MethodPost, at+"/accept", form, nil).Code)
	_, said = other.tell(at+"/accept", url.Values{"note": {" "}})
	require.Contains(t, said, "Enter the reason")
	_, said = other.tell(at+"/accept", url.Values{"note": {"x"}, "date": {shared.BusinessToday().AddDate(0, 0, -1).Format(time.DateOnly)}})
	require.Contains(t, said, "not before the session was opened")
	_, said = other.tell(at+"/accept", form)
	require.Contains(t, said, "The difference was accepted")
	require.Contains(t, said, "wrong change")
	require.Equal(t, "23.5 1.5", f.balance(f.accounts[0])+" "+f.balance(difference), "20 in cash, and 5 by card, which has no account of its own")
	_, said = other.tell(at+"/accept", form)
	require.Contains(t, said, "accepted already")
	require.NotContains(t, other.do(http.MethodGet, "/pos/history?differences=1", nil, nil).Body.String(), at+`"`)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='pos.difference.accepted' AND entity_id=$1::text AND company_id=$2`, fmt.Sprint(session), f.company))

	// Too much, and somebody has posted it by hand.
	next := f.open(f.cashier, f.terminal, "0")
	require.Equal(t, http.StatusOK, f.call(f.cashier, fmt.Sprintf("/sessions/%d/close", next), `{"closing_amount":3}`).Code)
	_, said = other.tell(fmt.Sprintf("/pos/history/sessions/%d/accept", next), url.Values{"note": {"JE 12"}, "booked": {"1"}})
	require.Contains(t, said, "The difference was accepted")
	require.Equal(t, "1.5", f.balance(difference))

	company, _, _ := f.httpSuite.company("B")
	_, stranger := f.everything("stranger", company)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, at, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, at+"/accept", form, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, ticketPage(sale), nil, nil).Code)
	require.NotContains(t, stranger.do(http.MethodGet, "/pos/history?number="+number, nil, nil).Body.String(), number+"<")
}

// TestCardMoneyReachesTheBank: money that customers paid by card waits until somebody records what the bank paid out,
// and is there again when they take that back.
func TestCardMoneyReachesTheBank(t *testing.T) {
	f := newTillSuite(t)
	card, fee := f.chosen("pos.card", "ASSET"), f.chosen("pos.fee", "EXPENSE")
	_, c := f.everything("finance", f.company)
	const page = "/finance/banking/till"
	account := func(name, currency string) (bank, ledger int64) {
		ledger = f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,'ASSET',$3) RETURNING id`, name+f.suffix[6:], name, f.company)
		return f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,$2,$3,$4,$5) RETURNING id`, f.company, name, f.suffix, currency, ledger), ledger
	}
	bank, ledger := account("Main", f.text(`SELECT base_currency FROM companies WHERE id=$1`, f.company))
	foreign, _ := account("Far", "JPY")
	session := f.open(f.cashier, f.terminal, "0")
	key := 0
	sell := func(method string, product int64, quantity int) int64 {
		ticket := f.sell(f.cashier, session, f.line(product, quantity))
		key++
		f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", ticket), pay(method, f.id(`SELECT (total*100)::bigint FROM pos_tickets WHERE id=$1`, ticket), fmt.Sprint("k", key)))
		return ticket
	}
	waiting := func() []string {
		var out []string
		for _, match := range regexp.MustCompile(`name="money" value="([^"]+)"`).FindAllStringSubmatch(c.do(http.MethodGet, page, nil, nil).Body.String(), -1) {
			out = append(out, match[1])
		}
		return out
	}
	today := shared.BusinessToday().Format(time.DateOnly)
	arrives := func(received string, bank int64, money ...string) string {
		_, said := c.tell(page, url.Values{"money": money, "received": {received}, "bank_account_id": {fmt.Sprint(bank)}, "date": {today}, "request": {uuid.NewString()}})
		return said
	}

	// Yesterday and today by card, less one that was given back, and a transfer, which has no account of its own.
	yesterday := sell("CARD", f.a, 1) // 111.50
	f.exec(`UPDATE pos_tickets SET completed_at=completed_at-INTERVAL '1 day' WHERE id=$1`, yesterday)
	sell("CARD", f.b, 3)
	back := sell("CARD", f.b, 1)
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", back), `{"reason":"x"}`)
	sell("BANK", f.b, 2)
	sell("CASH", f.b, 1)
	require.Equal(t, "126.5 15", f.balance(card)+" "+f.balance(f.accounts[0]), "transfers and cash in the account of the till")
	money := waiting()
	require.Len(t, money, 3)
	require.Contains(t, money[0], "|111.50")
	require.Regexp(t, fmt.Sprintf(`\|BANK\|%s\|%d\|10\.00$`, today, f.accounts[0]), money[1])
	require.Regexp(t, fmt.Sprintf(`\|CARD\|%s\|%d\|15\.00$`, today, card), money[2])

	require.Contains(t, arrives("120", foreign, money...), "in the currency of the company")
	require.Contains(t, arrives("136.51", bank, money...), "More was received")
	require.Contains(t, arrives("0", bank, money...), "amount")
	_, said := c.tell(page, url.Values{"money": money, "received": {"120"}, "bank_account_id": {fmt.Sprint(bank)}, "date": {shared.BusinessToday().AddDate(0, 0, -1).Format(time.DateOnly)}})
	require.Contains(t, said, "not before a chosen day of sale")
	_, said = c.tell(page, url.Values{"money": money, "received": {"120"}, "bank_account_id": {fmt.Sprint(bank)}, "date": {shared.BusinessToday().AddDate(0, 0, 1).Format(time.DateOnly)}})
	require.Contains(t, said, "nor after today")
	require.Contains(t, arrives("120", bank), "at least one row")
	sell("CARD", f.b, 1)
	require.Contains(t, arrives("120", bank, money...), "look again", "somebody has sold something since")
	require.Contains(t, arrives("120", bank, regexp.MustCompile(`^\d+`).ReplaceAllString(money[0], "999999999")), "look again")
	require.Equal(t, "0", f.balance(ledger))

	money = waiting()
	require.Contains(t, arrives("139", bank, money...), "The money was recorded at the bank")
	require.Equal(t, "139 2.5 0 5", f.balance(ledger)+" "+f.balance(fee)+" "+f.balance(card)+" "+f.balance(f.accounts[0]), "only the cash is left in the till")
	require.Empty(t, waiting())
	require.Contains(t, arrives("139", bank, money...), "look again")
	require.Equal(t, "139 CLEARED", f.text(`SELECT STRING_AGG(TRIM_SCALE(amount)||' '||status,',') FROM bank_transactions WHERE bank_account_id=$1`, bank))

	require.Equal(t, "-131.5 1", f.text(`SELECT TRIM_SCALE(SUM(l.debit-l.credit))||' '||COUNT(DISTINCT l.dim_branch_id) FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.source_module='FINANCE.BANKING.TILL' AND e.company_id=$1 AND l.account_id=$2 AND l.dim_warehouse_id=$3`, f.company, card, f.warehouse), "where the sales were")

	// A refund of money that the bank has paid out already waits by itself.
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", yesterday), `{"reason":"x"}`)
	require.Len(t, waiting(), 1)
	require.Contains(t, waiting()[0], "|-111.50")
	require.Contains(t, arrives("1", bank, waiting()...), "More was received")
	require.Contains(t, arrives("-112", bank, waiting()...), "The money was recorded at the bank", "the bank takes it, and a charge")
	require.Equal(t, "27 3 0", f.balance(ledger)+" "+f.balance(fee)+" "+f.balance(card))
	_, said = c.tell(fmt.Sprintf("%s/%d/undo", page, f.id(`SELECT MAX(id) FROM pos_settlements WHERE company_id=$1`, f.company)), url.Values{"date": {today}, "reason": {"wrong"}})
	require.Contains(t, said, "The settlement was taken back")
	require.Equal(t, "139 2.5 -111.5", f.balance(ledger)+" "+f.balance(fee)+" "+f.balance(card))
	sell("CARD", f.a, 2)
	require.Contains(t, waiting()[0], "|111.50")

	// Taking it back turns everything round, once.
	settlement := f.id(`SELECT id FROM pos_settlements WHERE company_id=$1 AND undone_at IS NULL`, f.company)
	undo := fmt.Sprintf("%s/%d/undo", page, settlement)
	_, said = c.tell(undo, url.Values{"date": {today}})
	require.Contains(t, said, "Enter the reason")
	_, said = c.tell(undo, url.Values{"date": {"2020-01-01"}, "reason": {"wrong account"}})
	require.NotContains(t, said, "was taken back")
	_, said = c.tell(undo, url.Values{"date": {today}, "reason": {"wrong account"}})
	require.Contains(t, said, "The settlement was taken back")
	require.Equal(t, "0 0", f.balance(ledger)+" "+f.balance(fee))
	require.Equal(t, "0", f.text(`SELECT TRIM_SCALE(SUM(amount))::text FROM bank_transactions WHERE bank_account_id=$1`, bank))
	_, said = c.tell(undo, url.Values{"date": {today}, "reason": {"again"}})
	require.Contains(t, said, "taken back before")
	require.Len(t, waiting(), 3)

	// Something that was posted by hand only leaves the list, with a word about it.
	mark := url.Values{"money": waiting()[:1], "date": {today}, "booked": {"1"}, "request": {uuid.NewString()}}
	_, said = c.tell(page, mark)
	require.Contains(t, said, "Enter the reason")
	mark.Set("note", "JE 12")
	_, said = c.tell(page, mark)
	require.Contains(t, said, "The money was recorded")
	require.Equal(t, "0", f.balance(ledger))
	require.Len(t, waiting(), 2)

	// Two people record the same at the same moment.
	money = waiting()
	service := banking.NewService(f.pool, slog.New(slog.DiscardHandler), journals.NewService(journals.NewRepository(f.pool), nil, nil), nil)
	var wg sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		wg.Go(func() {
			results[i] = service.Settle(t.Context(), banking.Actor{UserID: f.managerID, CompanyID: f.company}, banking.Arrival{Money: money, BankID: bank, Day: shared.BusinessToday(), Received: "100"})
		})
	}
	wg.Wait()
	done := 0
	for _, err := range results {
		if err == nil {
			done++
		} else {
			require.ErrorIs(t, err, banking.ErrMoneyChanged)
		}
	}
	require.Equal(t, 1, done)
	require.Equal(t, "100", f.balance(ledger))

	// What an earlier release took is said to be posted at once, however much it is.
	sell("CARD", f.b, 1)
	f.exec(`INSERT INTO pos_tickets(company_id,session_id,number,currency,total,status,created_by,completed_at) SELECT $1,$2,'OLD-'||n||'-'||$2::bigint,'IDR',1,'COMPLETED',$3,NOW()-n*INTERVAL '1 day' FROM GENERATE_SERIES(1,400) n`, f.company, session, f.managerID)
	f.exec(`INSERT INTO pos_payments(ticket_id,method,amount,idempotency_key) SELECT id,'CARD',1,'k' FROM pos_tickets WHERE session_id=$1 AND number LIKE 'OLD-%'`, session)
	require.Len(t, waiting(), 300)
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "Only the 300 oldest rows")
	require.NotContains(t, c.do(http.MethodGet, page+"?from="+today, nil, nil).Body.String(), "Only the 300 oldest rows")
	everything := url.Values{"everything": {"1"}, "date": {shared.BusinessToday().AddDate(0, 0, -1).Format(time.DateOnly)}, "request": {uuid.NewString()}}
	_, said = c.tell(page, everything)
	require.Contains(t, said, "Enter the reason")
	everything.Set("note", "by hand")
	_, said = c.tell(page, everything)
	require.Contains(t, said, "Taken off the list")
	require.Len(t, waiting(), 1, "that of today")
	require.Equal(t, "100", f.balance(ledger))

	other, _, _ := f.httpSuite.company("B")
	_, stranger := f.everything("stranger", other)
	require.NotContains(t, stranger.do(http.MethodGet, page, nil, nil).Body.String(), `name="money"`)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, undo, url.Values{"date": {today}, "reason": {"x"}}, nil).Code)
	f.user("reader", f.company, "finance.gl.view")
	reader := f.signIn("reader")
	require.Equal(t, http.StatusOK, reader.do(http.MethodGet, page, nil, nil).Code)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, page, url.Values{}, nil).Code)
}
