//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/crm"
)

// TestALeadBecomesACustomer walks from a lead to a quotation on the pages, with the mistakes on the way.
func TestALeadBecomesACustomer(t *testing.T) {
	f := newSalesSuite(t, "full")
	f.exec(`UPDATE users SET name='Sari' WHERE id=$1`, f.seller)
	f.press("/crm/leads", url.Values{"name": {"Ayu"}, "organization": {"Toko Ayu"}, "email": {"Ayu@Example.test"}, "source": {"WEBSITE"}})
	lead := f.id(`SELECT id FROM crm_leads WHERE company_id=$1`, f.company)
	path := fmt.Sprintf("/crm/leads/%d", lead)
	require.Regexp(t, `(?s)Ayu</a>.*Toko Ayu.*Website.*Sari.*Baru / New`, f.see("/crm"))

	// It is corrected, given up and taken up again.
	require.Contains(t, f.press(path+"/edit", url.Values{"name": {" "}}), "Something is missing")
	f.press(path+"/edit", url.Values{"name": {"Ayu Lestari"}, "organization": {"Toko Ayu"}, "email": {"AYU@example.test"}, "phone": {"0811"}, "notes": {"wants bolts"}})
	require.Equal(t, "Ayu Lestari ayu@example.test 0811 wants bolts", f.text(`SELECT CONCAT_WS(' ',name,email,phone,notes) FROM crm_leads WHERE id=$1`, lead))
	require.Contains(t, f.press(path+"/disqualify", url.Values{"reason": {""}}), "Something is missing")
	page := f.press(path+"/disqualify", url.Values{"reason": {"no budget"}})
	require.Contains(t, page, "no budget")
	require.Contains(t, f.press(path+"/edit", url.Values{"name": {"x"}}), "This lead was dealt with already")
	require.Contains(t, f.press(path+"/qualify", nil), "This lead was dealt with already")
	require.Contains(t, f.see("/crm"), "Given up")
	f.press(path+"/reopen", nil)

	// Somebody else has a contact with this email.
	f.press("/crm/contacts", url.Values{"name": {"Ayu L."}, "email": {"ayu@example.test"}, "title": {"Owner"}})
	contact := f.id(`SELECT id FROM crm_contacts WHERE company_id=$1`, f.company)
	require.Contains(t, f.press("/crm/contacts", url.Values{"name": {"Twin"}, "email": {"Ayu@example.test"}}), "There is a contact with this email already")
	require.Contains(t, f.press("/crm/contacts", url.Values{"name": {"Nobody"}, "email": {"nowhere"}}), "Something is missing")
	deal := url.Values{"expected_value": {"1500000"}, "close_date": {"2026-02-30"}}
	require.Contains(t, f.press(path+"/qualify", deal), "date")
	deal.Set("close_date", f.later)
	require.Contains(t, f.press(path+"/qualify", deal), "There is a contact with this email already")
	deal.Set("use_contact", "1")
	f.press(path+"/qualify", deal)
	opportunity := f.id(`SELECT id FROM crm_opportunities WHERE company_id=$1 AND contact_id=$2`, f.company, contact)
	at := fmt.Sprintf("/crm/opportunities/%d", opportunity)
	require.Contains(t, f.see(fmt.Sprintf("/crm/contacts/%d", contact)), "Toko Ayu")

	f.press(at+"/edit", url.Values{"name": {"Bolts 2027"}, "expected_value": {"2500000.50"}, "close_date": {""}})
	page = f.see(at)
	require.Contains(t, page, "IDR 2.500.000,50")
	require.NotContains(t, page, ">Qualified</option>", "stages only go forward")
	stage := func(name string) url.Values {
		return url.Values{"stage_id": {fmt.Sprint(f.id(`SELECT id FROM crm_pipeline_stages WHERE company_id=$1 AND name=$2`, f.company, name))}, "reason": {"best price"}}
	}
	require.Contains(t, f.press(at+"/stage", stage("Won")), "Won · best price")
	require.Contains(t, f.press(at+"/edit", url.Values{"name": {"x"}}), "Stages only go forward")

	// A quotation with a mistake keeps what was typed, and makes no customer.
	quote := f.quotation()
	quote.Del("customer_id")
	quote["product"][1] = "NAIL"
	page = f.refused(at+"/convert", quote, "there is no product &#34;NAIL&#34;")
	require.Contains(t, page, `value="NAIL"`)
	quote["product"][1] = f.skuNut
	until := quote["valid_until"]
	quote.Set("valid_until", "2001-01-01")
	f.refused(at+"/convert", quote, "valid_until must not be before quote_date")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM customers WHERE company_id=$1`, f.company))
	quote["valid_until"] = until
	page = f.press(at+"/convert", quote)
	require.Contains(t, page, f.skuBolt)
	made := f.id(`SELECT quotation_id FROM crm_opportunities WHERE id=$1`, opportunity)
	require.Equal(t, "Bolt 10 1250.50 -0% +11% = 13880.55, Nut 2.5 400.00 -10% +0% = 900.00 zinc", f.lines("quotation_lines", "quotation_id", made))
	require.Equal(t, "Toko Ayu ayu@example.test 0811", f.text(`SELECT CONCAT_WS(' ',c.name,c.email,c.phone) FROM customers c JOIN quotations q ON q.customer_id=c.id WHERE q.id=$1`, made))
	require.Contains(t, f.see(fmt.Sprintf("/crm/contacts/%d", contact)), "Toko Ayu")
}

// TestAContactKeepsTheirCustomer: somebody who works for a customer already brings the next deal to that
// customer. It made a second one, without the credit limit of the first, and took the contact there.
func TestAContactKeepsTheirCustomer(t *testing.T) {
	f := newSalesSuite(t, "full")
	contact := f.id(`INSERT INTO crm_contacts(company_id,name,email,customer_id,created_by) VALUES($1,'Ani','ani@example.test',$2,$3) RETURNING id`, f.company, f.customer, f.seller)
	f.press("/crm/leads", url.Values{"name": {"Ani"}, "organization": {"Maju"}, "email": {"ani@example.test"}})
	lead := f.id(`SELECT id FROM crm_leads WHERE company_id=$1`, f.company)
	f.press(fmt.Sprintf("/crm/leads/%d/qualify", lead), url.Values{"use_contact": {"1"}, "expected_value": {"5"}})
	opportunity := f.id(`SELECT id FROM crm_opportunities WHERE company_id=$1 AND contact_id=$2`, f.company, contact)
	at := fmt.Sprintf("/crm/opportunities/%d", opportunity)
	f.press(at+"/stage", url.Values{"stage_id": {fmt.Sprint(f.id(`SELECT id FROM crm_pipeline_stages WHERE company_id=$1 AND name='Won'`, f.company))}, "reason": {"x"}})
	page := f.see(at + "/convert")
	require.Contains(t, page, fmt.Sprintf(`<option value="%d" selected>`, f.customer))
	require.NotContains(t, page, "From this lead")
	other := f.id(`INSERT INTO customers(code,name,company_id,created_by,is_active) VALUES($1,'Other',$2,$3,TRUE) RETURNING id`, "OTHER"+f.suffix, f.company, f.seller)
	before := f.id(`SELECT COUNT(*) FROM customers WHERE company_id=$1`, f.company)

	quote := f.quotation()
	quote.Del("customer_id") // a program or an old page does not say which
	f.press(at+"/convert", quote)
	require.EqualValues(t, f.customer, f.id(`SELECT customer_id FROM crm_opportunities WHERE id=$1`, opportunity))
	require.Equal(t, before, f.id(`SELECT COUNT(*) FROM customers WHERE company_id=$1`, f.company))

	// Who chooses another customer for a deal does not move the contact.
	second := f.id(`INSERT INTO crm_opportunities(company_id,lead_id,contact_id,stage_id,name,expected_value,owner_id,status,created_by) SELECT company_id,NULL,contact_id,stage_id,'Next',1,owner_id,'WON',created_by FROM crm_opportunities WHERE id=$1 RETURNING id`, opportunity)
	quote.Set("customer_id", fmt.Sprint(other))
	f.press(fmt.Sprintf("/crm/opportunities/%d/convert", second), quote)
	require.EqualValues(t, other, f.id(`SELECT customer_id FROM crm_opportunities WHERE id=$1`, second))
	require.EqualValues(t, f.customer, f.id(`SELECT customer_id FROM crm_contacts WHERE id=$1`, contact))

	// Nor does somebody who types the name of a new one, which is not left out without a word.
	f.exec(`UPDATE customers SET is_active=FALSE WHERE id=$1`, f.customer)
	f.press("/crm/leads", url.Values{"name": {"Ani again"}, "email": {"ani@example.test"}})
	third := f.id(`INSERT INTO crm_opportunities(company_id,lead_id,contact_id,stage_id,name,expected_value,owner_id,status,created_by) SELECT company_id,(SELECT MAX(id) FROM crm_leads WHERE company_id=$2),contact_id,stage_id,'New firm',1,owner_id,'WON',created_by FROM crm_opportunities WHERE id=$1 RETURNING id`, opportunity, f.company)
	quote.Del("customer_id")
	quote.Set("customer_name", "PT Baru")
	f.press(fmt.Sprintf("/crm/opportunities/%d/convert", third), quote)
	require.Equal(t, "PT Baru", f.text(`SELECT c.name FROM crm_opportunities o JOIN customers c ON c.id=o.customer_id WHERE o.id=$1`, third))
}

// TestWhoSeesWhatInTheCRM: people see their own records, a manager those of the company in which they have
// the permission, and nobody those of another company. Owners work in the company.
func TestWhoSeesWhatInTheCRM(t *testing.T) {
	for _, profile := range []string{"full", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) {
			f := newSalesSuite(t, profile)
			other := f.id(`INSERT INTO companies(code,name) VALUES($1,'B') RETURNING id`, "B"+f.suffix)
			rep := f.user("rep", f.company, "crm.view", "crm.create", "crm.edit")
			away := f.user("away", other, "crm.view", "crm.edit")
			c, x := f.signIn("rep"), f.signIn("away")
			c.tell("/crm/leads", url.Values{"name": {"Mine"}, "email": {"mine@example.test"}})
			mine := fmt.Sprintf("/crm/leads/%d", f.id(`SELECT id FROM crm_leads WHERE company_id=$1`, f.company))
			f.press("/crm/leads", url.Values{"name": {"Theirs"}})
			theirs := fmt.Sprintf("/crm/leads/%d", f.id(`SELECT MAX(id) FROM crm_leads WHERE company_id=$1`, f.company))
			f.press("/crm/contacts", url.Values{"name": {"Secret"}})
			secret := fmt.Sprintf("/crm/contacts/%d", f.id(`SELECT id FROM crm_contacts WHERE company_id=$1`, f.company))

			see := func(c *sweepClient, path string) int { return c.do(http.MethodGet, path, nil, nil).Code }
			require.Equal(t, 200, see(f.c, mine), "a manager")
			require.Equal(t, 200, see(c, mine))
			require.Equal(t, 404, see(c, theirs))
			require.Equal(t, 404, see(c, secret))
			require.NotContains(t, c.do(http.MethodGet, "/crm/contacts", nil, nil).Body.String(), "Secret")
			require.NotContains(t, c.do(http.MethodGet, mine, nil, nil).Body.String(), `name="owner_id"`)
			_, page := c.tell(theirs+"/disqualify", url.Values{"reason": {"x"}})
			require.Equal(t, "NEW", f.text(`SELECT status FROM crm_leads WHERE name='Theirs' AND company_id=$1`, f.company), page)
			for _, path := range []string{mine, theirs, secret} {
				require.Equal(t, 404, see(x, path))
				require.Equal(t, 404, x.do(http.MethodPost, path+map[bool]string{true: "", false: "/edit"}[path == secret], url.Values{"name": {"x"}}, nil).Code)
			}

			give := func(owner int64) string {
				return f.press("/crm/lead/"+theirs[len("/crm/leads/"):]+"/reassign", url.Values{"owner_id": {fmt.Sprint(owner)}})
			}
			require.Contains(t, give(away), "Choose somebody who works in this company")
			give(rep)
			require.Equal(t, 200, see(c, theirs))
			require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND url=$2`, rep, theirs))
		})
	}
}

// TestCRMReminders: a time is typed as the clocks of the business show it, somebody who cannot be reached
// does not hold up the others, and nobody is told twice.
func TestCRMReminders(t *testing.T) {
	f := newSalesSuite(t, "full")
	f.press("/crm/leads", url.Values{"name": {"Ayu"}})
	lead := fmt.Sprint(f.id(`SELECT id FROM crm_leads WHERE company_id=$1`, f.company))
	add := func(subject, due, remind string) string {
		return f.press("/crm/activities", url.Values{"lead_id": {lead}, "type": {"CALL"}, "subject": {subject}, "due_at": {due}, "reminder_at": {remind}})
	}
	page := add("Call back", "2027-01-05T10:00", "2027-01-05T09:00")
	require.Contains(t, page, "05 Jan 2027 10:00")
	require.Equal(t, "2027-01-05 03:00 02:00", f.text(`SELECT TO_CHAR(due_at AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI ')||TO_CHAR(reminder_at AT TIME ZONE 'UTC','HH24:MI') FROM crm_activities WHERE company_id=$1`, f.company))
	require.Contains(t, add("Backwards", "2027-01-05T10:00", "2027-01-05T11:00"), "makes no sense")
	require.Contains(t, add("Typo", "tomorrow", ""), "Enter a valid date and time")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM crm_activities WHERE company_id=$1`, f.company))

	// Late already when the worker comes: the manager is told, and the reminder has no use any more.
	f.exec(`UPDATE crm_activities SET completed_at=NOW() WHERE company_id<>$1`, f.company)
	f.exec(`UPDATE crm_activities SET due_at=NOW()-INTERVAL '1 hour',reminder_at=NOW()-INTERVAL '2 hours' WHERE company_id=$1`, f.company)
	f.exec(`INSERT INTO crm_activities(company_id,lead_id,owner_id,activity_type,subject,reminder_at,created_by) VALUES($1,$2,$3,'CALL','First in the queue',NOW()-INTERVAL '1 day',$3)`, f.company, lead, f.seller)
	sent := &reminders{fails: "First in the queue"}
	service := crm.NewService(crm.NewRepository(f.pool), nil, nil, sent)
	require.ErrorContains(t, service.DispatchReminders(t.Context(), 1), "cannot be reached")
	require.NoError(t, service.DispatchReminders(t.Context(), 1), "the other one has its turn")
	require.NoError(t, service.DispatchReminders(t.Context(), 1))
	require.Equal(t, []string{"Call back true"}, sent.subjects)
	sent.fails = ""
	f.exec(`UPDATE crm_activities SET retry_at=$2 WHERE company_id=$1 AND retry_at IS NOT NULL`, f.company, time.Now())
	require.NoError(t, service.DispatchReminders(t.Context(), 1))
	require.NoError(t, service.DispatchReminders(t.Context(), 1))
	require.Equal(t, []string{"Call back true", "First in the queue false"}, sent.subjects)
}

type reminders struct {
	crm.Notifier
	fails    string
	subjects []string
}

func (r *reminders) Reminder(_ context.Context, a crm.Activity, late bool) error {
	if a.Subject == r.fails {
		return errors.New("cannot be reached")
	}
	r.subjects = append(r.subjects, fmt.Sprint(a.Subject, " ", late))
	return nil
}
