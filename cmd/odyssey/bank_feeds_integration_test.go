//go:build integration

package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/snapbank"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/snapbank/snapbanktest"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// TestABankIsConnected takes transactions from a bank to the bank account: with the pages, the queue, the parts of the
// worker, and a stand-in for the bank that checks what the standard asks for.
func TestABankIsConnected(t *testing.T) {
	const page = "/finance/bankfeeds"
	bank := snapbanktest.New()
	bank.Whole = true
	client := providerClient
	providerClient = func(bool) *http.Client { return &http.Client{Transport: bank} }
	t.Cleanup(func() { providerClient = client })
	m := newMoneyAround(t, "ap", "IDR")
	m.rated(16000)
	m.banks()
	account, ledger := m.bank, m.ledgered
	m.exec(`UPDATE bank_accounts SET name='Operasional',account_number='123-456-7890' WHERE id=$1`, account)
	m.exec(`UPDATE accounts SET code='R'||code WHERE id=$1`, ledger)
	m.banks()
	second := m.bank
	m.exec(`UPDATE bank_accounts SET name='Tabungan',account_number='555' WHERE id=$1`, second)
	m.bank = 0
	elsewhere, _, _ := m.httpSuite.company("B")
	_, stranger := m.everything("stranger", elsewhere)
	m.httpSuite.user("reader", m.company, "finance.gl.view", "finance.gl.edit")
	reader := m.signIn("reader")
	theirs := m.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'snap_bank','bank','Theirs','x','healthy') RETURNING id`, elsewhere)
	theirAccount := m.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Theirs','1','IDR',$2) RETURNING id`, elsewhere, ledger)
	show := func(who *sweepClient) string { return who.do(http.MethodGet, page, nil, nil).Body.String() }
	press := func(path string, form url.Values, want string) {
		t.Helper()
		_, said := m.clerk.tell(path, form)
		require.Contains(t, said, want)
	}
	m.httpSuite.user("administrator", m.company, shared.PermOrgEdit, shared.PermOrgView)
	administrator := m.signIn("administrator")
	day := func(ago, hour int) time.Time {
		today := shared.BusinessToday()
		return time.Date(today.Year(), today.Month(), today.Day()-ago, hour, 0, 0, 0, shared.BusinessLocation)
	}

	// An administrator connects the bank; its answer says whether the keys are right.
	require.Contains(t, show(m.clerk), "There is no connection to a bank yet")
	connect := func(name, secret string) int64 {
		_, said := administrator.tell("/settings/integrations", url.Values{"provider": {"snap_bank"}, "name": {name}, "secret": {secret}})
		require.Contains(t, said, name)
		id := m.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, m.company)
		administrator.tell(fmt.Sprintf("/settings/integrations/%d/status", id), url.Values{"status": {"healthy"}})
		return id
	}
	wrong := connect("Salah", bank.Secret(map[string]any{"client_key": "nobody"}))
	require.Equal(t, "action_required", m.text(`SELECT status FROM connector_connections WHERE id=$1`, wrong))
	m.exec(`UPDATE connector_connections SET status='disabled' WHERE id=$1`, wrong)
	connection := connect("Bank Satu", bank.Secret(nil))
	require.Equal(t, "healthy", m.text(`SELECT status||COALESCE(last_error,'') FROM connector_connections WHERE id=$1`, connection))

	// Then somebody says which accounts are fetched, and from when.
	link := func(connection, account int64, number string, from time.Time) (int, string) {
		w := m.clerk.do(http.MethodPost, page+"/accounts", url.Values{"connection_id": {fmt.Sprint(connection)}, "bank_account_id": {fmt.Sprint(account)}, "number": {number}, "from": {from.Format(time.DateOnly)}}, nil)
		m.clerk.quiet()
		return w.Code, w.Body.String()
	}
	m.clerk.quiet()
	require.Contains(t, show(m.clerk), "Operasional 123-456-7890 (IDR)")
	for want, c := range map[string][4]any{
		"Enter the first day":            {connection, account, "", day(-1, 0)},
		"This connection cannot be used": {wrong, account, "", day(5, 0)},
		"as the bank has it":             {connection, account, "12/34", day(5, 0)},
		"Choose a connection":            {int64(0), account, "", day(5, 0)},
	} {
		code, body := link(c[0].(int64), c[1].(int64), c[2].(string), c[3].(time.Time))
		require.Equal(t, http.StatusUnprocessableEntity, code, want)
		require.Contains(t, body, want)
	}
	for _, ids := range [][2]int64{{theirs, account}, {connection, theirAccount}} {
		code, _ := link(ids[0], ids[1], "", day(5, 0))
		require.Equal(t, http.StatusBadRequest, code)
	}
	file := m.id(`INSERT INTO statement_import_runs(company_id,bank_account_id,filename,content_hash) VALUES($1,$2,'maret.csv','') RETURNING id`, m.company, account)
	m.exec(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status,import_run_id) VALUES($1,$2::date,-1,'x','PENDING',$3)`, account, day(5, 0).Format(time.DateOnly), file)
	refused, said := link(connection, account, "", day(5, 0))
	require.Equal(t, http.StatusUnprocessableEntity, refused)
	require.Contains(t, said, "This account has transactions of files until")
	m.exec(`DELETE FROM bank_transactions WHERE import_run_id=$1`, file)
	require.EqualValues(t, 0, m.id(`SELECT COUNT(*) FROM bank_connection_accounts`))
	code, _ := link(connection, account, "", day(5, 0))
	require.Equal(t, http.StatusSeeOther, code)
	code, body := link(connection, account, "2", day(5, 0))
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, body, "connected already")
	require.Equal(t, "1234567890", m.text(`SELECT external_account_id FROM bank_connection_accounts WHERE bank_account_id=$1`, account))
	feed := m.id(`SELECT connection_id FROM bank_connection_accounts WHERE bank_account_id=$1`, account)

	// The worker, with the same parts.
	vault, err := shared.NewVault()
	require.NoError(t, err)
	quiet := slog.New(slog.DiscardHandler)
	processor := jobs.NewBankFeedsProcessor(bankfeeds.NewServiceWithProviderRouter(bankfeeds.NewPGRepository(m.pool), banking.NewService(m.pool, quiet, nil, nil),
		snapbank.Ports(m.pool, connectors.NewRepository(m.pool), connectors.ProviderOptions{Vault: vault, HTTPClient: providerClient(false)})), nil)
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: m.redis})
	defer func() { _ = inspector.Close() }()
	fetch := func() string {
		t.Helper()
		press(fmt.Sprintf("%s/connections/%d/fetch", page, feed), nil, "being fetched")
		waiting, err := inspector.ListPendingTasks(jobs.QueueDefault)
		require.NoError(t, err)
		done := 0
		for _, task := range waiting {
			if task.Type == jobs.TypeBankFeedsSync && strings.Contains(string(task.Payload), fmt.Sprintf(`"connection_id":%d`, feed)) {
				require.NoError(t, processor.ProcessSyncTask(t.Context(), asynq.NewTask(task.Type, task.Payload)))
				require.NoError(t, inspector.DeleteTask(jobs.QueueDefault, task.ID))
				done++
			}
		}
		require.Equal(t, 1, done)
		return m.text(`SELECT status||' '||new_rows||COALESCE(' '||error_details,'') FROM bank_feed_sync_runs WHERE connection_id=$1 ORDER BY id DESC LIMIT 1`, feed)
	}
	rows := func(account int64) string {
		return m.text(`SELECT COALESCE(STRING_AGG(TRIM_SCALE(amount)||' '||status,', ' ORDER BY date,amount),'') FROM bank_transactions WHERE bank_account_id=$1`, account)
	}
	bank.Rows = []snapbanktest.Row{
		{Account: "1234567890", Remark: "TARIKAN ATM", Type: "DEBIT", Amount: "50000.00", At: day(3, 0)},
		{Account: "1234567890", Remark: "TARIKAN ATM", Type: "DEBIT", Amount: "50000.00", At: day(3, 0)},
		{Account: "1234567890", Remark: "TRSF E-BANKING CR", Type: "CREDIT", Amount: "750000.00", At: day(1, 0)},
		{Account: "1234567890", Remark: "HARI INI", Type: "CREDIT", Amount: "1.00", At: day(0, 1)},
	}
	require.Equal(t, "COMPLETED 3", fetch())
	require.Equal(t, "-50000 PENDING, -50000 PENDING, 750000 PENDING", rows(account), "two equal withdrawals are two")
	require.Contains(t, show(m.clerk), day(1, 0).Format(time.DateOnly))
	require.Contains(t, m.clerk.do(http.MethodGet, fmt.Sprintf("/finance/banking/accounts/%d", account), nil, nil).Body.String(), "TARIKAN ATM")
	bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1234567890", Remark: "BIAYA ADM", Type: "DEBIT", Amount: "15000.00", At: day(2, 0)})
	require.Equal(t, "COMPLETED 1", fetch(), "booked late")
	require.Equal(t, "COMPLETED 0", fetch())

	// A payment that names the account is the same money as its row.
	invoice := m.post("888000", 0)
	require.Equal(t, http.StatusSeeOther, m.clerk.do(http.MethodPost, "/finance/ap/payments", url.Values{"supplier_id": {fmt.Sprint(m.supplier)}, "amount": {"888000"}, "paid_at": {day(1, 0).Format(time.DateOnly)}, "method": {"TRANSFER"}, "ap_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {"888000"}, "bank_account_id": {fmt.Sprint(account)}}, nil).Code)
	m.clerk.quiet()
	bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1234567890", Remark: "TRSF KE PEMASOK", Type: "DEBIT", Amount: "888000.00", At: day(1, 0)})
	require.Equal(t, "COMPLETED 1", fetch())
	statement, recorded := m.text(`SELECT id::text FROM bank_transactions WHERE bank_account_id=$1 AND description='TRSF KE PEMASOK'`, account), m.text(`SELECT id::text FROM bank_transactions WHERE bank_account_id=$1 AND status='CLEARED'`, account)
	_, _ = m.clerk.tell("/finance/banking/transactions/"+statement+"/reconcile", url.Values{"same_as": {recorded}})
	require.Equal(t, "MATCHED RECONCILED", m.text(`SELECT (SELECT status FROM bank_transactions WHERE id=$1::uuid)||' '||(SELECT status FROM bank_transactions WHERE id=$2::uuid)`, statement, recorded))
	require.EqualValues(t, -888000, m.balance(ledger))

	// One account that the bank does not know does not keep the others from their transactions.
	code, _ = link(connection, second, "404", day(5, 0))
	require.Equal(t, http.StatusSeeOther, code)
	m.exec(`UPDATE bank_connection_accounts SET id=id+1000 WHERE bank_account_id=$1`, account) // it comes last
	bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1234567890", Remark: "BUNGA", Type: "CREDIT", Amount: "10.00", At: day(1, 0)})
	require.Contains(t, fetch(), "FAILED 1 Bank menolak permintaan (404 Invalid Account) / The bank refuses the request (404 Invalid Account)")
	require.Contains(t, show(m.clerk), "The bank refuses the request (404 Invalid Account)")
	bank.Barred = map[string]string{"404": "09"}
	bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1234567890", Remark: "BUNGA LAGI", Type: "CREDIT", Amount: "11.00", At: day(1, 0)})
	require.Contains(t, fetch(), "FAILED 1 Bank menolak permintaan (403 Dormant Account)")
	press(fmt.Sprintf("%s/accounts/%d/remove", page, m.id(`SELECT id FROM bank_connection_accounts WHERE bank_account_id=$1`, second)), nil, "is not fetched any more")

	// Without anybody asking: when the company wants it, at its pace, and an hour after a failure.
	due := func() int64 {
		list, err := sqlc.New(m.pool).ListDueBankFeedConnections(t.Context())
		require.NoError(t, err)
		return int64(len(list))
	}
	require.EqualValues(t, 0, due(), "nobody has asked for it")
	require.Contains(t, show(m.clerk), "only fetched when somebody asks")
	m.exec(`INSERT INTO finance_automation_settings(company_id,bank_feed_auto_sync_enabled,bank_feed_sync_interval_minutes) VALUES($1,TRUE,120) ON CONFLICT (company_id) DO UPDATE SET bank_feed_auto_sync_enabled=TRUE,bank_feed_sync_interval_minutes=120`, m.company)
	require.Contains(t, show(m.clerk), "Transactions are fetched automatically")
	require.EqualValues(t, 0, due(), "it has just failed")
	earlier := func(minutes int) {
		m.exec(`UPDATE bank_feed_sync_runs SET completed_at=NOW()-make_interval(mins=>$2) WHERE id=(SELECT MAX(id) FROM bank_feed_sync_runs WHERE connection_id=$1)`, feed, minutes)
	}
	earlier(61)
	require.EqualValues(t, 1, due())
	bank.Down = true
	require.Contains(t, fetch(), "FAILED 0 Bank tidak dapat dihubungi")
	bank.Down = false
	require.Equal(t, "COMPLETED 0", fetch())
	earlier(61)
	require.EqualValues(t, 0, due())
	earlier(121)
	require.EqualValues(t, 1, due())
	administrator.tell(fmt.Sprintf("/settings/integrations/%d/status", connection), url.Values{"status": {"disabled"}})
	require.EqualValues(t, 0, due())
	require.Contains(t, show(m.clerk), "Switched off")
	require.NotContains(t, show(m.clerk), "/fetch", "there is nothing to press")
	require.Contains(t, fetch(), "the connection is switched off")
	administrator.tell(fmt.Sprintf("/settings/integrations/%d/status", connection), url.Values{"status": {"healthy"}})

	// Nobody else has any of it.
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodGet, page, nil, nil).Code)
	mine := m.id(`SELECT id FROM bank_connection_accounts WHERE bank_account_id=$1`, account)
	for _, path := range []string{fmt.Sprintf("%s/accounts/%d/remove", page, mine), fmt.Sprintf("%s/connections/%d/fetch", page, feed)} {
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, path, nil, nil).Code, path)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path, nil, nil).Code, path)
	}
	require.NotContains(t, show(stranger), "1234567890")
	require.NotContains(t, show(stranger), "Bank Satu")
	// The bank sends no notices: there is nobody to talk to.
	require.Equal(t, http.StatusNotFound, m.clerk.sendJSON(http.MethodPost, fmt.Sprintf("%s/webhooks/snap_bank?connection_id=%d", page, feed), `{"type":"x"}`).Code)

	// Whoever stops keeps what came, and starting again brings nothing twice. The schema can go back and forth.
	before := rows(account)
	press(fmt.Sprintf("%s/accounts/%d/remove", page, mine), nil, "is not fetched any more")
	for _, step := range []string{"down", "up"} {
		migration, err := os.ReadFile("../../migrations/000234_bank_feed_accounts." + step + ".sql")
		require.NoError(t, err)
		m.exec(string(migration))
	}
	code, _ = link(connection, account, "1234567890", day(20, 0))
	require.Equal(t, http.StatusSeeOther, code)
	require.Equal(t, "COMPLETED 0", fetch())
	require.Equal(t, before, rows(account))
	require.Equal(t, "connect 3, disconnect 2", m.text(`SELECT STRING_AGG(action||' '||n,', ' ORDER BY action) FROM (SELECT action,COUNT(*) AS n FROM audit_logs WHERE company_id=$1 AND entity='bank_feed_account' GROUP BY action) x`, m.company))
}

// TestBankFeedsByProfile: v0.11-finance has them, the core release does not.
func TestBankFeedsByProfile(t *testing.T) {
	for profile, want := range map[string]int{"v0.11-finance": http.StatusOK, "v0.10-core": http.StatusNotFound} {
		f := newHTTPSuiteFor(t, profile)
		company, _, _ := f.company("A")
		_, clerk := f.everything("clerk", company)
		require.Equal(t, want, clerk.do(http.MethodGet, "/finance/bankfeeds", nil, nil).Code, profile)
	}
}
