//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestABatchGoesFromTheProposalToThePayment takes three people through their pages: accounts of suppliers, what is due,
// the approval, the file for the bank, and the payments in payables.
func TestABatchGoesFromTheProposalToThePayment(t *testing.T) {
	for _, profile := range []string{"v0.11-finance", "full"} {
		t.Run(profile, func(t *testing.T) {
			w := newWithheldFor(t, profile)
			other, _, _ := w.httpSuite.company("B")
			person := func(name string, company int64, duties ...string) *sweepClient {
				w.httpSuite.user(name, company, append(duties, "finance.payment.view")...)
				return w.signIn(name)
			}
			proposer := person("proposer", w.company, "finance.payment.propose")
			approver := person("approver", w.company, "finance.payment.approve")
			sender := person("sender", w.company, "finance.payment.export", "finance.payment.execute")
			viewer := person("viewer", w.company)
			stranger := person("stranger", other, "finance.payment.propose", "finance.payment.approve", "finance.payment.export", "finance.payment.execute")
			page := func(c *sweepClient, path string) string {
				t.Helper()
				answer := c.do(http.MethodGet, path, nil, nil)
				require.Equal(t, http.StatusOK, answer.Code, path)
				return answer.Body.String()
			}
			press := func(c *sweepClient, path string, form url.Values, want string) string {
				t.Helper()
				_, said := c.tell(path, form)
				require.Contains(t, said, want)
				return said
			}
			why := url.Values{"reason": {"Salah nomor"}}
			bank := w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "BANK"+w.suffix[8:])
			source := w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Operasional',$2,'IDR',$3) RETURNING id`, w.company, "7"+w.suffix, bank)
			w.exec(`UPDATE suppliers SET name='PT Pemasok' WHERE id=$1`, w.supplier)
			first, second := w.bill("IDR", "1000000", "110000", w.kind), w.bill("IDR", "500000", "0", 0)
			number := func(invoice int64) string { return w.text(`SELECT number FROM ap_invoices WHERE id=$1`, invoice) }

			// An account is recorded by one and approved by another. Until then the invoices wait.
			const accounts = "/finance/treasury/accounts"
			require.NotContains(t, page(viewer, accounts), `id="record"`)
			require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, accounts, url.Values{}, nil).Code)
			record := url.Values{"supplier_id": {fmt.Sprint(w.supplier)}, "holder": {"Pemasok Jaya"}, "bank_name": {"Bank Satu"}, "routing_number": {"008"}, "account_number": {" 001 2345 "}, "currency": {"idr"}}
			said := press(proposer, accounts, record, "Name the evidence for the account")
			require.Contains(t, said, `value=" 001 2345 "`, "what was typed is still there")
			record.Set("evidence_ref", "Surat 12")
			press(proposer, accounts, record, "waits for somebody else")
			account := w.id(`SELECT MAX(id) FROM treasury_supplier_bank_accounts WHERE company_id=$1`, w.company)
			path := fmt.Sprintf("/finance/treasury/bank-accounts/%d", account)
			require.Contains(t, page(proposer, "/finance/treasury/batches/new"), "No approved account yet")
			require.Equal(t, http.StatusForbidden, proposer.do(http.MethodPost, path+"/approve", url.Values{}, nil).Code)
			require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path+"/approve", url.Values{}, nil).Code)
			press(approver, path+"/approve", nil, "The account is approved")
			press(approver, path+"/approve", nil, "not waiting for approval")
			press(proposer, path+"/hold", nil, "Write the reason")
			press(proposer, path+"/hold", why, "are on hold")
			require.Contains(t, page(proposer, "/finance/treasury/batches/new"), "No approved account yet")
			press(approver, path+"/release", why, "may go on")
			record.Set("account_number", "999")
			press(proposer, accounts, record, "waits for somebody else")
			wrong := fmt.Sprintf("/finance/treasury/bank-accounts/%d", w.id(`SELECT MAX(id) FROM treasury_supplier_bank_accounts WHERE company_id=$1`, w.company))
			press(approver, wrong+"/reject", why, "The account is rejected")
			press(proposer, wrong+"/close", why, "The account is closed")
			press(proposer, wrong+"/close", why, "or is closed")
			require.Contains(t, page(viewer, accounts+"?search=0012345"), "Pemasok Jaya")
			require.NotContains(t, page(viewer, accounts+"?search=0012345"), "999")
			require.NotContains(t, page(stranger, accounts), "0012345")

			// What is due is offered with what the supplier gets, without the tax that is withheld.
			offer := page(proposer, "/finance/treasury/batches/new")
			require.Contains(t, offer, number(first))
			require.Contains(t, offer, `value="1090000"`)
			require.NotContains(t, page(stranger, "/finance/treasury/batches/new"), number(first))
			require.NotContains(t, page(proposer, "/finance/treasury/batches/new?currency=USD"), number(first))
			a, b := fmt.Sprint(first), fmt.Sprint(second)
			choice := url.Values{"currency": {"IDR"}, "source_bank_account_id": {fmt.Sprint(source)}, "invoice_id": {a, b}, "account_" + a: {fmt.Sprint(account)}, "amount_" + a: {"1090000"}, "account_" + b: {fmt.Sprint(account)}, "amount_" + b: {"600000"}}
			require.Equal(t, http.StatusBadRequest, stranger.do(http.MethodPost, "/finance/treasury/batches", choice, nil).Code)
			said = press(proposer, "/finance/treasury/batches", choice, "1 payments added, 1 not")
			require.Contains(t, said, number(second)+": ")
			require.Contains(t, said, "more than what is left of the invoice")
			batch := w.id(`SELECT MAX(id) FROM treasury_payment_batches WHERE company_id=$1`, w.company)
			mine := fmt.Sprintf("/finance/treasury/batches/%d", batch)
			require.Contains(t, page(viewer, mine), "0012345")
			require.NotContains(t, page(viewer, mine), "/submit")
			require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, mine, nil, nil).Code)
			require.NotContains(t, page(proposer, "/finance/treasury/batches/new"), number(first), "it is in a batch")
			press(proposer, "/finance/treasury/batches", choice, "more than what is left of the invoice")
			require.Equal(t, "CANCELLED", w.text(`SELECT status FROM treasury_payment_batches WHERE id=(SELECT MAX(id) FROM treasury_payment_batches WHERE company_id=$1)`, w.company), "nothing could be paid")

			press(proposer, "/finance/treasury/batches", url.Values{"batch_id": {fmt.Sprint(batch)}, "invoice_id": {b}, "account_" + b: {fmt.Sprint(account)}, "amount_" + b: {"300000"}}, "1 payments added")
			press(approver, mine+"/approve", nil, "not waiting for approval")
			press(proposer, mine+"/submit", nil, "waits for approval")
			press(approver, mine+"/send-back", why, "The batch is sent back")
			require.Contains(t, page(proposer, mine), "Salah nomor")
			press(proposer, mine+"/submit", nil, "waits for approval")
			require.NotContains(t, page(proposer, mine), "Salah nomor")
			press(approver, mine+"/approve", nil, "The batch is approved")
			require.Contains(t, page(sender, mine), "Make the file for the bank")

			// A hold after the approval keeps the money; so does closing the account.
			press(approver, path+"/hold", why, "are on hold")
			press(sender, mine+"/export", nil, "on hold, closed, or not approved")
			require.Equal(t, "APPROVED", w.text(`SELECT status FROM treasury_payment_batches WHERE id=$1`, batch))
			require.Equal(t, http.StatusForbidden, proposer.do(http.MethodPost, path+"/release", why, nil).Code)
			press(approver, path+"/release", why, "may go on")
			w.exec(`UPDATE treasury_supplier_bank_accounts SET effective_to=NOW()-INTERVAL '1 minute' WHERE id=$1`, account)
			press(sender, mine+"/export", nil, "on hold, closed, or not approved")
			w.exec(`UPDATE treasury_supplier_bank_accounts SET effective_to=NULL WHERE id=$1`, account)
			require.NotContains(t, page(sender, mine), "/file\"")

			// The file has what the bank needs, one line for each account, and can be fetched again as it was.
			said = press(sender, mine+"/export", nil, "The file for the bank is ready")
			require.Contains(t, said, mine+"/file")
			reference := w.text(`SELECT reference_code FROM treasury_payment_batches WHERE id=$1`, batch)
			file := sender.do(http.MethodGet, mine+"/file", nil, nil)
			require.Equal(t, "Reference,Beneficiary,Bank,BankCode,AccountNumber,Amount,Currency,Invoices\n"+
				reference+",Pemasok Jaya,Bank Satu,008,0012345,1390000,IDR,"+number(first)+" "+number(second)+"\n", file.Body.String())
			require.Contains(t, file.Header().Get("Content-Disposition"), reference+".csv")
			w.exec(`UPDATE suppliers SET name='PT Ganti Nama' WHERE id=$1`, w.supplier)
			require.Equal(t, file.Body.String(), sender.do(http.MethodGet, mine+"/file", nil, nil).Body.String())
			require.Equal(t, http.StatusForbidden, proposer.do(http.MethodGet, mine+"/file", nil, nil).Code)
			require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, mine+"/file", nil, nil).Code)
			press(proposer, mine+"/drop", why, "is being paid or is finished")
			require.Equal(t, http.StatusForbidden, proposer.do(http.MethodPost, mine+"/cancel", why, nil).Code)

			press(sender, mine+"/settle", url.Values{"paid_at": {"2020-01-01"}}, "between the day it was exported and today")
			press(sender, mine+"/settle", nil, "The payments are recorded in payables")
			require.EqualValues(t, -1390000, w.balance(bank))
			require.Equal(t, "-1390000.00 CLEARED", w.text(`SELECT SUM(t.amount)||' '||MIN(t.status) FROM bank_transactions t JOIN journal_lines l ON l.je_id=t.gl_journal_id AND l.account_id=$2 WHERE t.bank_account_id=$1`, source, bank), "to be matched with the statement")
			require.Equal(t, "PAID", w.text(`SELECT status FROM ap_invoices WHERE id=$1`, first))
			require.Contains(t, page(proposer, "/finance/treasury/batches/new"), `value="200000"`, "the rest of the second invoice")
			require.Contains(t, page(viewer, "/finance/treasury/batches?status=SETTLED"), reference)
			require.NotContains(t, page(viewer, "/finance/treasury/batches?status=DRAFT"), reference)

			// Who did what is in the audit trail.
			trail := w.text(`SELECT STRING_AGG(l.action||' '||SPLIT_PART(u.name,'-',1),', ' ORDER BY l.id) FROM audit_logs l JOIN users u ON u.id=l.actor_id WHERE l.entity='treasury_payment_batch' AND l.entity_id=$1 AND l.company_id=$2`, fmt.Sprint(batch), w.company)
			require.Equal(t, "create proposer, add_payment proposer, add_payment proposer, submit proposer, send_back approver, submit proposer, approve approver, export sender, settle sender", strings.TrimSpace(trail))
			require.Equal(t, "create, approve, hold, release, hold, release", w.text(`SELECT STRING_AGG(action,', ' ORDER BY id) FROM audit_logs WHERE entity='treasury_supplier_bank_account' AND entity_id=$1`, fmt.Sprint(account)))
		})
	}
}

// TestNobodyApprovesWhatTheyAdded: somebody who may propose and approve adds a payment to the batch of another person,
// and records an account.
func TestNobodyApprovesWhatTheyAdded(t *testing.T) {
	w := newWithheld(t)
	all := []string{"finance.payment.view", "finance.payment.propose", "finance.payment.approve", "finance.payment.export", "finance.payment.execute"}
	who := map[string]*sweepClient{}
	for _, name := range []string{"first", "both", "third", "fourth"} {
		w.httpSuite.user(name, w.company, all...)
		who[name] = w.signIn(name)
	}
	press := func(name, path string, form url.Values, want string) {
		t.Helper()
		_, said := who[name].tell(path, form)
		require.Contains(t, said, want)
	}
	account := func(by string) int64 {
		press(by, "/finance/treasury/accounts", url.Values{"supplier_id": {fmt.Sprint(w.supplier)}, "bank_name": {"Bank"}, "account_number": {"1"}, "currency": {"IDR"}, "evidence_ref": {"x"}}, "waits for somebody else")
		return w.id(`SELECT MAX(id) FROM treasury_supplier_bank_accounts WHERE company_id=$1`, w.company)
	}
	why := url.Values{"reason": {"x"}}
	bank := account("first")
	path := fmt.Sprintf("/finance/treasury/bank-accounts/%d", bank)
	press("third", path+"/approve", nil, "is approved")
	press("third", path+"/hold", why, "are on hold")
	press("first", path+"/release", why, "Whoever recorded an account does not release it")
	press("both", path+"/release", why, "may go on")

	b := w.batch("IDR") // of the clerk
	w.exec(`UPDATE treasury_payment_batches SET proposed_by=(SELECT id FROM users WHERE email=$2) WHERE id=$1`, b.id, w.email("first"))
	mine := fmt.Sprintf("/finance/treasury/batches/%d", b.id)
	add := func(name string, invoice int64) {
		field := fmt.Sprint(invoice)
		press(name, "/finance/treasury/batches", url.Values{"batch_id": {fmt.Sprint(b.id)}, "invoice_id": {field}, "account_" + field: {fmt.Sprint(bank)}, "amount_" + field: {"1000"}}, "1 payments added")
	}
	add("first", w.bill("IDR", "1000", "0", 0))
	add("both", w.bill("IDR", "1000", "0", 0))
	press("first", mine+"/submit", nil, "waits for approval")
	press("both", mine+"/approve", nil, "Whoever added a payment to a batch does not approve it")
	press("third", mine+"/approve", nil, "The batch is approved")
	press("both", mine+"/export", nil, "neither proposed nor approved")
	item := w.id(`SELECT MAX(id) FROM treasury_payment_batch_items WHERE batch_id=$1`, b.id)
	press("both", fmt.Sprintf("%s/items/%d/remove", mine, item), nil, "out of the batch")
	press("both", fmt.Sprintf("%s/items/%d/remove", mine, item), nil, "no longer in the batch")
	press("first", mine+"/submit", nil, "waits for approval")
	press("both", mine+"/approve", nil, "The batch is approved")
	press("fourth", mine+"/export", nil, "is ready")
	press("fourth", mine+"/cancel", why, "The batch is cancelled")
	require.Equal(t, http.StatusNotFound, who["fourth"].do(http.MethodGet, mine+"/file", nil, nil).Code, "its invoices can be in another batch")
	require.Equal(t, "add_payment first, add_payment both, submit first, approve third, remove_payment both, submit first, approve both, export fourth, cancel fourth",
		w.text(`SELECT STRING_AGG(l.action||' '||SPLIT_PART(u.name,'-',1),', ' ORDER BY l.id) FROM audit_logs l JOIN users u ON u.id=l.actor_id WHERE l.entity='treasury_payment_batch' AND l.entity_id=$1`, fmt.Sprint(b.id)))

	// Two batches want the same invoice at the same moment: one gets it.
	for range 5 {
		invoice, other := w.bill("IDR", "1000", "0", 0), w.batch("IDR")
		third := w.batch("IDR")
		results := make(chan error, 2)
		for _, batch := range []*batch{other, third} {
			go func() { _, err := batch.add(invoice, "1000"); results <- err }()
		}
		one, two := <-results, <-results
		require.True(t, (one == nil) != (two == nil), "%v and %v", one, two)
	}
}
