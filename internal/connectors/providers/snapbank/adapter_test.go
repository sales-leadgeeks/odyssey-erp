package snapbank

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/snapbank/snapbanktest"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var connection = automation.ConnectionRef{CompanyID: 7, ConnectionID: 11, Provider: Provider}

func adapterFor(bank *snapbanktest.Bank, secret string) *Adapter {
	return NewAdapter(Options{
		ProviderOptions: connectors.ProviderOptions{AllowPlaintextCredentials: true, HTTPClient: &http.Client{Transport: bank}},
		Connection: func(context.Context, automation.ConnectionRef) (*connectors.Connection, error) {
			return &connectors.Connection{ID: 11, CompanyID: 7, Provider: Provider, SecretRef: secret, Status: connectors.StatusHealthy}, nil
		},
	})
}

func daysAgo(days, hour int) time.Time {
	return day(shared.BusinessToday()).AddDate(0, 0, -days).Add(time.Duration(hour) * time.Hour)
}

// fetch reads on from a cursor as the worker does.
func fetch(t *testing.T, a *Adapter, account string, from time.Time, cursor string) (rows []bankfeeds.Transaction, last string) {
	t.Helper()
	for range 60 {
		page, err := a.Transactions(t.Context(), bankfeeds.SyncRequest{Connection: connection, Account: automation.ExternalReference{Connection: connection, ObjectType: "account", ObjectID: account}, Cursor: cursor, From: from})
		if err != nil {
			t.Fatal(err)
		}
		rows, cursor = append(rows, page.Transactions...), page.NextCursor
		if !page.HasMore {
			return rows, cursor
		}
	}
	t.Fatal("it goes on for ever")
	return nil, ""
}

func marks(rows []bankfeeds.Transaction) []string {
	var list []string
	for _, row := range rows {
		if !slices.Contains(list, row.Mark) {
			list = append(list, row.Mark)
		}
	}
	slices.Sort(list)
	return list
}

// TestRowsAreWhatTheBankSays: signs, days and texts, of finished days only.
func TestRowsAreWhatTheBankSays(t *testing.T) {
	for _, whole := range []bool{false, true} {
		for _, encoding := range []bool{false, true} {
			bank := snapbanktest.New()
			bank.Whole = whole
			bank.Rows = []snapbanktest.Row{
				{Account: "123", Remark: "TRSF  E-BANKING DB", Type: "DEBIT", Amount: "1500000.00", At: daysAgo(3, 9)},
				{Account: "123", Remark: "SETORAN", Type: "CREDIT", Amount: "250000.50", At: daysAgo(1, 23)},
				{Account: "123", Remark: "TODAY", Type: "CREDIT", Amount: "1.00", At: daysAgo(0, 0)},
				{Account: "123", Remark: "NOTHING", Type: "CREDIT", Amount: "0.00", At: daysAgo(2, 0)},
				{Account: "123", Remark: "BEFORE", Type: "CREDIT", Amount: "2.00", At: daysAgo(6, 0)},
				{Account: "999", Remark: "SOMEBODY ELSE", Type: "CREDIT", Amount: "3.00", At: daysAgo(2, 0)},
			}
			rows, cursor := fetch(t, adapterFor(bank, bank.Secret(map[string]any{"hex_signatures": encoding})), "123", daysAgo(5, 0), "")
			var got []string
			for _, row := range rows {
				got = append(got, fmt.Sprintf("%s %s %s %s", row.BookedAt.Format(time.DateOnly), row.Amount.Amount, row.Amount.Currency, row.Description))
			}
			want := []string{daysAgo(3, 0).Format(time.DateOnly) + " -1500000.00 IDR TRSF E-BANKING DB", daysAgo(1, 0).Format(time.DateOnly) + " 250000.50 IDR SETORAN"}
			if !slices.Equal(got, want) || cursor != daysAgo(1, 0).Format(time.DateOnly) {
				t.Errorf("whole days %v: %q until %s", whole, got, cursor)
			}
		}
	}
}

// TestEqualRowsAreTold: whatever a bank numbers and however it pages, each transaction has one mark, whenever it is read.
func TestEqualRowsAreTold(t *testing.T) {
	random := rand.New(rand.NewSource(3))
	for round := range 40 {
		bank := snapbanktest.New()
		bank.Whole, bank.PageSize, bank.Exclude = round%4 == 0, 0, false
		if !bank.Whole {
			bank.PageSize = 3 + random.Intn(30)
		}
		numbered := round%3 == 0 && !bank.Whole
		perSecond := map[string]int{}
		for i := range 60 + random.Intn(60) {
			row := snapbanktest.Row{Account: "1", Remark: []string{"ATM", "FEE"}[random.Intn(2)], Type: []string{"CREDIT", "DEBIT"}[random.Intn(2)], Amount: []string{"50000.00", "6500.00"}[random.Intn(2)], At: daysAgo(1+random.Intn(20), random.Intn(24))}
			if perSecond[row.At.String()]++; perSecond[row.At.String()] > 3 { // fewer than a page has
				continue
			}
			if numbered {
				row.Number = fmt.Sprint("N", i/2) // a transfer and its fee share one
			}
			bank.Rows = append(bank.Rows, row)
		}
		adapter := adapterFor(bank, bank.Secret(nil))
		all, cursor := fetch(t, adapter, "1", daysAgo(25, 0), "")
		if len(marks(all)) != len(bank.Rows) {
			t.Fatalf("round %d: %d marks for %d rows", round, len(marks(all)), len(bank.Rows))
		}
		again, _ := fetch(t, adapter, "1", daysAgo(1+random.Intn(25), 0), "")
		more, _ := fetch(t, adapter, "1", daysAgo(25, 0), cursor)
		for _, mark := range marks(append(again, more...)) {
			if !slices.Contains(marks(all), mark) {
				t.Fatalf("round %d: a row has another mark when it is read again", round)
			}
		}
	}
}

// TestABankThatLeavesOutTheLastSecond gives the next page without the rows that ended the one before.
func TestABankThatLeavesOutTheLastSecond(t *testing.T) {
	bank := snapbanktest.New()
	bank.Exclude, bank.Silent = true, true
	for i := range 12 {
		bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1", Remark: "x", Type: "CREDIT", Amount: "1.00", At: daysAgo(1, 0).Add(time.Duration(i/2) * time.Second)})
	}
	for bank.PageSize = 3; bank.PageSize < 14; bank.PageSize++ {
		if rows, _ := fetch(t, adapterFor(bank, bank.Secret(nil)), "1", daysAgo(1, 0), ""); len(marks(rows)) != 12 {
			t.Fatalf("%d rows with pages of %d", len(marks(rows)), bank.PageSize)
		}
	}
}

// TestABankThatGivesLessThanItHas is asked for fewer days, and an error says when a day alone is too much.
func TestABankThatGivesLessThanItHas(t *testing.T) {
	bank := snapbanktest.New()
	bank.Whole, bank.Most = true, 10
	for i := range 60 {
		bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1", Remark: fmt.Sprint(i), Type: []string{"CREDIT", "DEBIT"}[i%2], Amount: "1.00", At: daysAgo(1+i%6, 0)})
	}
	adapter := adapterFor(bank, bank.Secret(nil))
	if rows, _ := fetch(t, adapter, "1", daysAgo(6, 0), ""); len(marks(rows)) != 60 {
		t.Fatalf("%d of 60 rows", len(marks(rows)))
	}
	bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1", Remark: "one more", Type: "CREDIT", Amount: "1.00", At: daysAgo(3, 0)})
	_, err := adapter.Transactions(t.Context(), bankfeeds.SyncRequest{Connection: connection, Account: automation.ExternalReference{Connection: connection, ObjectType: "account", ObjectID: "1"}, From: daysAgo(6, 0)})
	if err == nil || !strings.Contains(err.Error(), "more rows for "+daysAgo(3, 0).Format(time.DateOnly)) {
		t.Fatalf("rows are missing and nobody says so: %v", err)
	}
}

// TestAPeriodThatEndsOnAHoliday comes with the rows of the next working day, which are counted in the totals.
func TestAPeriodThatEndsOnAHoliday(t *testing.T) {
	for ago := 1; ago < 9; ago++ {
		bank := snapbanktest.New()
		bank.Whole, bank.Holiday = true, daysAgo(ago, 0).Format(time.DateOnly)
		for i := range 10 {
			if i != ago {
				bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1", Remark: fmt.Sprint(i), Type: "CREDIT", Amount: "1.00", At: daysAgo(i, 16)})
			}
		}
		if rows, _ := fetch(t, adapterFor(bank, bank.Secret(nil)), "1", daysAgo(9, 0), ""); len(marks(rows)) != 8 {
			t.Fatalf("holiday %d days ago: %d of 8 rows", ago, len(marks(rows)))
		}
	}
}

// TestAFullAnswerWithoutTotals may be all that the bank gives.
func TestAFullAnswerWithoutTotals(t *testing.T) {
	bank := snapbanktest.New()
	bank.Whole, bank.Most, bank.Silent = true, mostRows, true
	for i := range 2 * 6000 {
		bank.Rows = append(bank.Rows, snapbanktest.Row{Account: "1", Remark: fmt.Sprint(i), Type: "CREDIT", Amount: "1.00", At: daysAgo(1+i%2, 0)})
	}
	if rows, _ := fetch(t, adapterFor(bank, bank.Secret(nil)), "1", daysAgo(2, 0), ""); len(marks(rows)) != 12000 {
		t.Fatalf("%d of 12000 rows", len(marks(rows)))
	}
}

// TestLateRowsAreFound: days are read again for a while, and never more than a week at once.
func TestLateRowsAreFound(t *testing.T) {
	bank := snapbanktest.New()
	bank.Rows = []snapbanktest.Row{{Account: "1", Type: "CREDIT", Amount: "1.00", At: daysAgo(3, 0)}}
	adapter := adapterFor(bank, bank.Secret(nil))
	_, cursor := fetch(t, adapter, "1", daysAgo(20, 0), daysAgo(2, 0).Format(time.DateOnly))
	if want := daysAgo(4, 0).Format(time.DateOnly) + " " + daysAgo(1, 0).Format(time.DateOnly); len(bank.Asked) != 1 || bank.Asked[0] != want {
		t.Fatalf("asked for %q, want %q", bank.Asked, want)
	}
	if rows, again := fetch(t, adapter, "1", daysAgo(0, 0), cursor); len(rows) != 0 || again != cursor || len(bank.Asked) != 1 {
		t.Fatalf("nothing is finished yet: %v %s %q", rows, again, bank.Asked)
	}
}

// TestWhatTheBankRefuses: each reason has its category, and no secret is in it.
func TestWhatTheBankRefuses(t *testing.T) {
	good := func(b *snapbanktest.Bank) string { return b.Secret(nil) }
	with := func(fields map[string]any) func(*snapbanktest.Bank) string {
		return func(b *snapbanktest.Bank) string { return b.Secret(fields) }
	}
	said := func(status int, body map[string]any) func(*snapbanktest.Bank) {
		return func(b *snapbanktest.Bank) { b.Status, b.Refuse = status, body }
	}
	for name, c := range map[string]struct {
		secret  func(*snapbanktest.Bank) string
		change  func(*snapbanktest.Bank)
		account string
		want    automation.ErrorCategory
	}{
		"other secret":     {secret: with(map[string]any{"client_secret": "s3cret-value"}), want: automation.ErrorAuthentication},
		"other client":     {secret: with(map[string]any{"client_key": "nobody"}), want: automation.ErrorAuthentication},
		"other key":        {secret: func(*snapbanktest.Bank) string { return snapbanktest.New().Secret(nil) }, want: automation.ErrorAuthentication},
		"no JSON":          {secret: func(*snapbanktest.Bank) string { return "client-secret" }, want: automation.ErrorConfiguration},
		"no key":           {secret: with(map[string]any{"private_key": "client-secret"}), want: automation.ErrorConfiguration},
		"nothing entered":  {secret: with(map[string]any{"partner_id": " "}), want: automation.ErrorConfiguration},
		"without https":    {secret: with(map[string]any{"base_url": "http://bank.example/openapi"}), want: automation.ErrorConfiguration},
		"address in query": {secret: with(map[string]any{"base_url": "https://bank.example/?a=b"}), want: automation.ErrorConfiguration},
		"unknown account":  {secret: good, account: "404", want: automation.ErrorInvalidRequest},
		"dormant account":  {secret: good, change: func(b *snapbanktest.Bank) { b.Barred = map[string]string{"1": "09"} }, want: automation.ErrorInvalidRequest},
		"no answer":        {secret: good, change: func(b *snapbanktest.Bank) { b.Down = true }, want: automation.ErrorTransient},
		"too often":        {secret: good, change: said(429, map[string]any{"responseCode": "4291400", "responseMessage": "Too Many Requests"}), want: automation.ErrorRateLimited},
		"trouble":          {secret: good, change: said(504, map[string]any{"responseCode": "5041400", "responseMessage": "Timeout"}), want: automation.ErrorTransient},
		"still working":    {secret: good, change: said(202, map[string]any{"responseCode": "2021400", "responseMessage": "Request In Progress"}), want: automation.ErrorTransient},
		"elsewhere":        {secret: good, change: said(302, map[string]any{}), want: automation.ErrorTransient},
		"no code":          {secret: good, change: said(200, map[string]any{"detailData": []any{}}), want: automation.ErrorPermanent},
		"unknown type":     {secret: good, change: said(200, map[string]any{"responseCode": "2001400", "detailData": []any{map[string]any{"type": "D", "transactionDate": "2026-01-01T00:00:00+07:00", "amount": map[string]string{"value": "1.00", "currency": "IDR"}}}}), want: automation.ErrorPermanent},
		"negative amount":  {secret: good, change: said(200, map[string]any{"responseCode": "2001400", "detailData": []any{map[string]any{"type": "DEBIT", "transactionDate": "2026-01-01T00:00:00+07:00", "amount": map[string]string{"value": "-1.00", "currency": "IDR"}}}}), want: automation.ErrorPermanent},
		"no day":           {secret: good, change: said(200, map[string]any{"responseCode": "2001400", "detailData": []any{map[string]any{"type": "DEBIT", "transactionDate": "", "amount": map[string]string{"value": "1.00", "currency": "IDR"}}}}), want: automation.ErrorPermanent},
		"more, not where":  {secret: good, change: said(200, map[string]any{"responseCode": "2001400", "hasMore": "Y"}), want: automation.ErrorPermanent},
		"more, no end":     {secret: good, change: said(200, map[string]any{"responseCode": "2001400", "hasMore": "Y", "lastRecordDateTime": time.Now().AddDate(1, 0, 0).Format(time.RFC3339)}), want: automation.ErrorPermanent},
	} {
		t.Run(name, func(t *testing.T) {
			bank := snapbanktest.New()
			bank.Rows = []snapbanktest.Row{{Account: "1", Type: "CREDIT", Amount: "1.00", At: daysAgo(1, 0)}}
			if c.change != nil {
				c.change(bank)
			}
			if c.account == "" {
				c.account = "1"
			}
			_, err := adapterFor(bank, c.secret(bank)).Transactions(t.Context(), bankfeeds.SyncRequest{Connection: connection, Account: automation.ExternalReference{Connection: connection, ObjectType: "account", ObjectID: c.account}, From: daysAgo(2, 0)})
			var said *automation.ProviderError
			if !errors.As(err, &said) || said.Category != c.want {
				t.Fatalf("%v, want %s", err, c.want)
			}
			if strings.Contains(err.Error(), "secret-") || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "PRIVATE") {
				t.Errorf("the message has a secret: %v", err)
			}
		})
	}
}

// TestThePageOfTheConnection: the button on the settings page asks for a token.
func TestThePageOfTheConnection(t *testing.T) {
	bank := snapbanktest.New()
	connector := Connector{adapterFor(bank, "")}
	conn := &connectors.Connection{ID: 1, CompanyID: 7, Provider: Provider, SecretRef: bank.Secret(nil)}
	if err := connector.ValidateConnection(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	bank.NoCode = true
	conn.SecretRef = strings.ReplaceAll(bank.Secret(nil), `\n`, "") // as a password field leaves a key with line breaks
	if err := connector.ValidateConnection(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	conn.SecretRef = bank.Secret(map[string]any{"client_key": "nobody"})
	if err := connector.ValidateConnection(t.Context(), conn); err == nil {
		t.Fatal("the bank refuses it")
	}
}
