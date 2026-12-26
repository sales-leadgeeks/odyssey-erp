//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestPaymentsFollowTheRulesOfTheCompany: a company sets its rules on the page, and a batch goes from proposal to file
// as far as they allow. One that has set none has the strict ones.
func TestPaymentsFollowTheRulesOfTheCompany(t *testing.T) {
	w := newWithheld(t)
	other, _, _ := w.httpSuite.company("B")
	duties := []string{"finance.payment.view", "finance.payment.propose", "finance.payment.approve", "finance.payment.export"}
	who := map[string]*sweepClient{}
	for _, name := range []string{"proposer", "approver", "sender"} {
		w.httpSuite.user(name, w.company, duties...)
		who[name] = w.signIn(name)
	}
	w.httpSuite.user("controller", w.company, "finance.automation.manage")
	w.httpSuite.user("elsewhere", other, "finance.automation.manage")
	controller, elsewhere := w.signIn("controller"), w.signIn("elsewhere")
	const page = "/finance/treasury/rules"
	require.Equal(t, http.StatusForbidden, who["proposer"].do(http.MethodGet, page, nil, nil).Code)
	require.Equal(t, http.StatusForbidden, who["proposer"].do(http.MethodPost, page, url.Values{}, nil).Code)
	require.Contains(t, controller.do(http.MethodGet, "/", nil, nil).Body.String(), `href="`+page+`"`)

	refused := func(name, path, why string) {
		t.Helper()
		answer := who[name].sendJSON(http.MethodPost, "/finance/treasury"+path, "")
		require.GreaterOrEqual(t, answer.Code, 400)
		require.Contains(t, answer.Body.String(), why)
	}
	call := func(name, path, body string, want int) (id int64) {
		t.Helper()
		answer := who[name].sendJSON(http.MethodPost, "/finance/treasury"+path, body)
		require.Equal(t, want, answer.Code, answer.Body.String())
		var made struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(answer.Body.Bytes(), &made)
		return made.ID
	}
	// rules saves the form as it is on the page, with some fields changed; an empty value takes a field away.
	rules := func(c *sweepClient, change map[string]string) (int, string) {
		form, _ := formTo(t, c.do(http.MethodGet, page, nil, nil).Body.String(), page)
		for name, value := range change {
			if form.Del(name); value != "" {
				form.Set(name, value)
			}
		}
		return c.tell(page, form)
	}

	// Without rules of its own nobody approves what they have recorded or proposed.
	account := call("proposer", fmt.Sprintf("/suppliers/%d/bank-accounts", w.supplier), `{"bank_name":"Bank","account_number":"123","currency":"IDR","evidence_ref":"letter"}`, http.StatusCreated)
	refused("proposer", fmt.Sprintf("/bank-accounts/%d/approve", account), "ask somebody else")
	call("approver", fmt.Sprintf("/bank-accounts/%d/approve", account), ``, http.StatusOK)
	batch := func(reference, amount string) string {
		id := call("proposer", "/batches", fmt.Sprintf(`{"reference_code":%q,"currency":"IDR"}`, reference+w.suffix), http.StatusCreated)
		path := fmt.Sprintf("/batches/%d", id)
		call("proposer", path+"/items", fmt.Sprintf(`{"supplier_id":%d,"bank_account_id":%d,"amount":%q,"ap_invoice_id":%d}`, w.supplier, account, amount, w.bill("IDR", amount, "0", 0)), http.StatusCreated)
		call("proposer", path+"/submit", ``, http.StatusOK)
		return path
	}
	first := batch("ONE", "1000")
	refused("proposer", first+"/approve", "Whoever proposed a batch does not approve it")

	// Limits, as somebody typed them; a mistake comes back with the message.
	code, said := rules(controller, map[string]string{"max_item": "900", "max_batch": "5000"})
	require.Equal(t, http.StatusSeeOther, code, said)
	require.Contains(t, said, "The rules are saved")
	require.Contains(t, said, `value="900"`)
	refused("approver", first+"/approve", "above the limit for a payment")
	rules(controller, map[string]string{"forecast_weeks": "8", "bank_feed_minutes": "60"})
	_, said = rules(controller, map[string]string{"max_item": "nine", "bank_feed_minutes": "45"})
	require.Contains(t, said, `value="8"`, "a mistake in one field leaves the others alone")
	require.Contains(t, said, `value="45"`)
	_, said = rules(controller, map[string]string{"max_item": "5.000"})
	require.NotContains(t, said, "The rules are saved", "five, or five thousand")
	for field, wrong := range map[string]string{"max_item": "nine", "cut_off": "25:00", "holidays": "17-08-2026", "forecast_weeks": "40", "bank_feed_minutes": "3"} {
		code, said = rules(controller, map[string]string{field: wrong})
		require.Equal(t, http.StatusUnprocessableEntity, code, field)
		require.Contains(t, said, `role="alert"`, field)
		require.Contains(t, said, wrong, field)
	}
	form, _ := formTo(t, controller.do(http.MethodGet, page, nil, nil).Body.String(), page)
	_, said = rules(controller, map[string]string{"max_item": "1000"})
	require.Contains(t, said, "The rules are saved")
	code, said = controller.tell(page, form)
	require.Equal(t, http.StatusUnprocessableEntity, code, "somebody has changed them since")
	require.Contains(t, said, "changed since you opened")
	call("approver", first+"/approve", ``, http.StatusOK)

	// The bank is closed today, or since the first minute of the day; who proposed or approved does not send it.
	today := shared.BusinessToday().Format("2006-01-02")
	_, said = rules(controller, map[string]string{"holidays": "2030-01-01 " + today, "working_days": "on"})
	require.Contains(t, said, "2030-01-01")
	refused("proposer", first+"/export", "takes no payments today")
	refused("sender", first+"/export", "takes no payments today")
	_, said = rules(controller, map[string]string{"working_days": "", "cut_off": "00:01"})
	require.Contains(t, said, "The rules are saved")
	require.Contains(t, said, "2030-01-01", "the holidays are there for the day when they count again")
	refused("sender", first+"/export", "takes payments until 00:01")
	require.Equal(t, "2 false", w.text(`SELECT (SELECT COUNT(*) FROM treasury_payment_calendar_holidays h JOIN treasury_payment_calendars c ON c.id=h.calendar_id WHERE c.company_id=$1)||' '||(SELECT calendar_id IS NOT NULL FROM treasury_payment_policies WHERE company_id=$1)`, w.company))
	require.Equal(t, "APPROVED", w.text(`SELECT status FROM treasury_payment_batches WHERE id=$1`, strings.TrimPrefix(first, "/batches/")))
	rules(controller, map[string]string{"cut_off": ""})
	refused("approver", first+"/export", "neither proposed nor approved")
	sent := who["sender"].sendJSON(http.MethodPost, "/finance/treasury"+first+"/export", ``)
	require.Equal(t, http.StatusOK, sent.Code, sent.Body.String())

	// A small company may let one person do it all, if it says so.
	_, said = rules(controller, map[string]string{"maker_checker": "", "separate_sender": "", "forecast": "on", "forecast_weeks": "8"})
	require.Contains(t, said, "The rules are saved")
	second := batch("TWO", "500")
	call("proposer", second+"/approve", ``, http.StatusOK)
	require.Equal(t, http.StatusOK, who["proposer"].sendJSON(http.MethodPost, "/finance/treasury"+second+"/export", ``).Code)
	require.Equal(t, "true 8", w.text(`SELECT cash_forecast_enabled||' '||forecast_horizon_weeks FROM finance_automation_settings WHERE company_id=$1`, w.company))
	require.Equal(t, "false false", w.text(`SELECT (meta->'after'->>'proposer_cannot_approve')||' '||(meta->'after'->>'sender_is_somebody_else') FROM audit_logs WHERE action='finance.automation.rules' AND company_id=$1 ORDER BY id DESC LIMIT 1`, w.company))

	// The other company has its own.
	require.NotContains(t, elsewhere.do(http.MethodGet, page, nil, nil).Body.String(), "2030-01-01")
	require.Equal(t, "0", w.text(`SELECT COUNT(*)::text FROM treasury_payment_policies WHERE company_id=$1`, other))
}
