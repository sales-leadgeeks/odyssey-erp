//go:build integration

package e2e

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/accounts"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
)

// Company scope of the account balances (Trial Balance, Balance Sheet, Cash
// Flow, P&L) against a real PostgreSQL: whole entries of the company alone, the
// shared NULL-company accounts, the optional as_of upper bound and the
// agreement with the list and the detail of journals. An entry that says
// nothing of its company (E3) was in the balances of every company until
// 000175; now it is in none.
//
// Dates are fixed in 2031 like the journal void/reverse suite (never "this
// month"): D1 = 2031-01-05, D2 = 2031-02-05, as_of = 2031-01-31.
//
// The suite runs in a scratch database made by newRC11ScratchDB, which runs
// CREATE DATABASE and DROP DATABASE ... WITH (FORCE) on the server PG_DSN
// names. It therefore refuses (t.Skip) any PG_DSN whose effective host or
// fallback host is not loopback; the check is on the parsed configuration, so a
// host= override in the query string cannot get past it. Like the other RC11
// suites it must not call t.Parallel() and CI runs the package with -p 1.

// requireLoopbackDSN returns an error unless the effective host of dsn, and
// every fallback host, is localhost, 127.0.0.1 or ::1. The DSN is parsed with
// pgx.ParseConfig, so a ?host= override, a keyword/value host or a comma list
// of hosts is judged by what the driver would connect to. An empty host (the
// driver would then try the default Unix socket) and a Unix socket path are
// rejected too.
func requireLoopbackDSN(dsn string) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("parse PG_DSN: %w", err)
	}
	hosts := []string{cfg.Host}
	for _, fb := range cfg.Fallbacks {
		hosts = append(hosts, fb.Host)
	}
	for _, h := range hosts {
		switch h {
		case "localhost", "127.0.0.1", "::1":
		default:
			return fmt.Errorf("host %q is not loopback", h)
		}
	}
	return nil
}

// TestAccountBalancesScopeLoopbackGuard needs no database: loopback forms are
// accepted; a remote host, a remote fallback host and a ?host= override are
// rejected.
func TestAccountBalancesScopeLoopbackGuard(t *testing.T) {
	accepted := map[string]string{
		"ipv4 url":           "postgres://odyssey:odyssey@127.0.0.1:56432/odyssey?sslmode=disable",
		"localhost url":      "postgres://odyssey:odyssey@localhost/odyssey",
		"ipv6 url":           "postgres://odyssey:odyssey@[::1]:5432/odyssey",
		"keyword localhost":  "host=localhost port=5432 user=odyssey dbname=odyssey",
		"keyword ipv4":       "host=127.0.0.1 user=odyssey dbname=odyssey",
		"all hosts loopback": "postgres://odyssey@localhost:5432,127.0.0.1:5433/odyssey",
	}
	for name, dsn := range accepted {
		t.Run("accepts "+name, func(t *testing.T) {
			require.NoError(t, requireLoopbackDSN(dsn))
		})
	}
	rejected := map[string]string{
		"remote host":                 "postgres://odyssey:odyssey@db.example.com:5432/odyssey",
		"remote ip":                   "postgres://odyssey:odyssey@10.0.0.5:5432/odyssey",
		"remote fallback host":        "postgres://odyssey@localhost:5432,db.example.com:5432/odyssey",
		"remote first, local second":  "postgres://odyssey@db.example.com:5432,localhost:5432/odyssey",
		"host query override":         "postgres://odyssey@localhost:5432/odyssey?host=db.example.com",
		"host query override of ip":   "postgres://odyssey@127.0.0.1/odyssey?host=db.example.com&sslmode=disable",
		"keyword remote":              "host=db.example.com user=odyssey dbname=odyssey",
		"keyword remote fallback":     "host=localhost,db.example.com user=odyssey dbname=odyssey",
		"loopback lookalike password": "postgres://odyssey:127.0.0.1@db.example.com/odyssey",
		"loopback lookalike prefix":   "postgres://odyssey@localhost.example.com/odyssey",
		"unix socket path":            "host=/var/run/postgresql user=odyssey dbname=odyssey",
		"unparsable":                  "postgres://odyssey@[::1/odyssey",
	}
	for name, dsn := range rejected {
		t.Run("rejects "+name, func(t *testing.T) {
			require.Error(t, requireLoopbackDSN(dsn))
		})
	}
}

const (
	absD1 = "2031-01-05"
	absD2 = "2031-02-05"
)

type absEntry struct {
	name     string
	date     string
	debit    string // account code
	credit   string // account code
	amount   float64
	debitCo  string // "", "A" or "B": company on the debit line
	creditCo string
	void     bool
}

// The fixture of Step 7.0.4. Amounts differ so a wrong inclusion is visible.
var absEntries = []absEntry{
	{name: "E1", date: absD1, debit: "SH1", credit: "SH2", amount: 100, debitCo: "A", creditCo: "A"},
	{name: "E2", date: absD1, debit: "SH1", credit: "SH3", amount: 200, debitCo: "B", creditCo: "B"},
	{name: "E3", date: absD1, debit: "SH1", credit: "SH2", amount: 30},
	{name: "E4", date: absD1, debit: "A1", credit: "SH2", amount: 40},
	{name: "E5", date: absD1, debit: "B1", credit: "SH2", amount: 50},
	{name: "E6", date: absD1, debit: "SH1", credit: "SH2", amount: 60, debitCo: "A", creditCo: "B"},
	{name: "E7", date: absD2, debit: "SH4", credit: "SH2", amount: 70, debitCo: "A", creditCo: "A"},
	{name: "E8", date: absD1, debit: "SH1", credit: "SH2", amount: 80, debitCo: "A", creditCo: "A", void: true},
}

type absSuite struct {
	t           *testing.T
	pool        *pgxpool.Pool
	companies   map[string]int64 // "A", "B"
	accounts    map[string]int64 // code -> id
	entryIDs    map[string]int64 // E1.. -> id
	departmentA int64
	repo        accounts.Repository
}

func newABSuite(t *testing.T) *absSuite {
	t.Helper()
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN is required for the RC11 integration suites")
	}
	// Guard first: newRC11ScratchDB creates and force-drops databases on the
	// PG_DSN server.
	if err := requireLoopbackDSN(dsn); err != nil {
		t.Skipf("refusing to create a scratch database: %v", err)
	}
	dbDSN, _, _ := newRC11ScratchDB(t)
	p, err := pgxpool.New(context.Background(), dbDSN)
	require.NoError(t, err)
	t.Cleanup(p.Close)

	s := &absSuite{
		t:         t,
		pool:      p,
		companies: map[string]int64{},
		accounts:  map[string]int64{},
		entryIDs:  map[string]int64{},
		repo:      accounts.NewRepository(p),
	}
	s.build()
	return s
}

func (s *absSuite) scan(dst any, sql string, args ...any) {
	s.t.Helper()
	require.NoError(s.t, s.pool.QueryRow(context.Background(), sql, args...).Scan(dst), sql)
}

// oldEntry writes an entry whose lines do not all say whose they are, as releases before
// 000175 did. company is what the upgrade found for it, if anything.
func (s *absSuite) oldEntry(period int64, date time.Time, actor int64, company *int64, lines ...journals.PostingLineInput) int64 {
	s.t.Helper()
	var id int64
	s.scan(&id, `INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,posted_by,status,company_id) VALUES($1,$2,'MANUAL',$3,'balance scope',$4,'POSTED',$5) RETURNING id`, period, date, uuid.New(), actor, company)
	for _, l := range lines {
		_, err := s.pool.Exec(context.Background(), `INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id,department_id) VALUES($1,$2,$3,$4,$5,$6)`, id, l.AccountID, l.Debit, l.Credit, l.CompanyID, l.DepartmentID)
		require.NoError(s.t, err)
	}
	return id
}

func (s *absSuite) build() {
	ctx := context.Background()
	for _, c := range []string{"A", "B"} {
		var id int64
		s.scan(&id, `INSERT INTO companies(code,name,base_currency) VALUES($1,$2,'IDR') RETURNING id`, "ABS-"+c, "Balance scope company "+c)
		s.companies[c] = id
	}
	var actor int64
	s.scan(&actor, `INSERT INTO users(email,password_hash) VALUES('abs@example.test','integration') RETURNING id`)
	s.scan(&s.departmentA, `INSERT INTO departments(company_id,code,name) VALUES($1,'ABS-D','Balance scope dept') RETURNING id`, s.companies["A"])

	acct := func(code, typ string, owner string) {
		var id int64
		var company any // nil = shared
		if owner != "" {
			company = s.companies[owner]
		}
		s.scan(&id, `INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3::account_type,$4) RETURNING id`, code, "Balance scope "+code, typ, company)
		s.accounts[code] = id
	}
	acct("SH1", "ASSET", "")
	acct("SH2", "REVENUE", "")
	acct("SH3", "REVENUE", "")
	acct("SH4", "ASSET", "")
	acct("A1", "ASSET", "A")
	acct("B1", "ASSET", "B")

	periodIDs := map[string]int64{}
	for _, m := range []struct{ code, start, end string }{
		{"ABS203101", "2031-01-01", "2031-01-31"},
		{"ABS203102", "2031-02-01", "2031-02-28"},
	} {
		var id int64
		s.scan(&id, `INSERT INTO periods(code,start_date,end_date,status) VALUES($1,$2::date,$3::date,'OPEN'::period_status) RETURNING id`, m.code, m.start, m.end)
		periodIDs[m.start] = id
	}
	periodFor := func(date string) int64 {
		if date == absD1 {
			return periodIDs["2031-01-01"]
		}
		return periodIDs["2031-02-01"]
	}

	// Post through the real insert path, which writes dim_company_id.
	svc := journals.NewService(journals.NewRepository(s.pool), nil, nil)
	for _, e := range absEntries {
		date, err := time.Parse("2006-01-02", e.date)
		require.NoError(s.t, err)
		line := func(code string, debit, credit float64, co string) journals.PostingLineInput {
			l := journals.PostingLineInput{AccountID: s.accounts[code], Debit: debit, Credit: credit}
			if co != "" {
				id := s.companies[co]
				l.CompanyID = &id
			}
			return l
		}
		debitLine := line(e.debit, e.amount, 0, e.debitCo)
		if e.name == "E1" {
			dept := s.departmentA
			debitLine.DepartmentID = &dept
		}
		if e.debitCo == "" || e.creditCo == "" { // as an earlier release left it
			var found *int64 // the owner of its account
			if id, owned := s.companies[e.debit[:1]]; owned {
				found = &id
			}
			s.entryIDs[e.name] = s.oldEntry(periodFor(e.date), date, actor, found, debitLine, line(e.credit, 0, e.amount, e.creditCo))
			if e.void {
				_, err := s.pool.Exec(ctx, `UPDATE journal_entries SET status='VOID' WHERE id=$1`, s.entryIDs[e.name])
				require.NoError(s.t, err)
			}
			continue
		}
		company := s.companies[e.debitCo]
		if e.debitCo != e.creditCo {
			company = 0
		}
		entry, err := svc.PostJournal(ctx, journals.PostingInput{
			CompanyID:    company,
			Group:        company == 0,
			PeriodID:     periodFor(e.date),
			Date:         date,
			SourceModule: "MANUAL",
			SourceID:     uuid.New(),
			Memo:         "balance scope " + e.name,
			PostedBy:     actor,
			Lines:        []journals.PostingLineInput{debitLine, line(e.credit, 0, e.amount, e.creditCo)},
		})
		require.NoError(s.t, err, e.name)
		s.entryIDs[e.name] = entry.ID
		if e.void {
			_, err := s.pool.Exec(ctx, `UPDATE journal_entries SET status='VOID' WHERE id=$1`, entry.ID)
			require.NoError(s.t, err)
		}
	}
}

type absBal struct{ debit, credit int64 } // cents

func cents(f float64) int64 { return int64(math.Round(f * 100)) }

func absBalances(rows []reports.AccountBalance) map[string]absBal {
	out := map[string]absBal{}
	for _, r := range rows {
		out[r.Code] = absBal{debit: cents(r.Debit), credit: cents(r.Credit)}
	}
	return out
}

func absSortedKeys(m map[string]absBal) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// requireBalanced asserts total debit == total credit over the rows (the
// property the whole-entry rule exists for).
func requireBalanced(t *testing.T, rows []reports.AccountBalance, msg string) {
	t.Helper()
	var d, c int64
	for _, r := range rows {
		d += cents(r.Debit)
		c += cents(r.Credit)
	}
	require.Equal(t, d, c, "%s: total debit must equal total credit", msg)
}

func bal(debit, credit float64) absBal { return absBal{debit: cents(debit), credit: cents(credit)} }

// requireListed compares the fixture accounts of got with want.
func (s *absSuite) requireListed(got map[string]absBal, want map[string]absBal, msg string) {
	s.t.Helper()
	// The scratch database may hold accounts made by migrations; only the
	// fixture's accounts are compared, and none of them may be missing/extra.
	fixture := map[string]absBal{}
	for code := range s.accounts {
		if b, ok := got[code]; ok {
			fixture[code] = b
		}
	}
	require.Equal(s.t, want, fixture, "%s (listed fixture accounts: %v)", msg, absSortedKeys(fixture))
}

func (s *absSuite) listBalances(company string, asOf time.Time) []reports.AccountBalance {
	s.t.Helper()
	rows, err := s.repo.ListBalances(context.Background(), reports.BalanceScope{CompanyID: s.companies[company], AsOf: asOf})
	require.NoError(s.t, err)
	return rows
}

var absAsOf = time.Date(2031, time.January, 31, 0, 0, 0, 0, time.UTC)

// TestAccountBalancesScopeListBalances: ListBalances per company, with and
// without as_of. Every case also asserts balanced totals, and that the mixed
// company entry (E6) and the VOID entry (E8) contribute to neither company.
func TestAccountBalancesScopeListBalances(t *testing.T) {
	s := newABSuite(t)

	cases := []struct {
		name    string
		company string
		asOf    time.Time
		want    map[string]absBal
	}{
		{"A no as_of", "A", time.Time{}, map[string]absBal{
			"SH1": bal(100, 0), "SH2": bal(0, 210), "SH3": bal(0, 0), "SH4": bal(70, 0), "A1": bal(40, 0),
		}},
		{"A as_of 2031-01-31", "A", absAsOf, map[string]absBal{
			"SH1": bal(100, 0), "SH2": bal(0, 140), "SH3": bal(0, 0), "SH4": bal(0, 0), "A1": bal(40, 0),
		}},
		{"B no as_of", "B", time.Time{}, map[string]absBal{
			"SH1": bal(200, 0), "SH2": bal(0, 50), "SH3": bal(0, 200), "SH4": bal(0, 0), "B1": bal(50, 0),
		}},
		{"B as_of 2031-01-31", "B", absAsOf, map[string]absBal{
			"SH1": bal(200, 0), "SH2": bal(0, 50), "SH3": bal(0, 200), "SH4": bal(0, 0), "B1": bal(50, 0),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := s.listBalances(tc.company, tc.asOf)
			s.requireListed(absBalances(rows), tc.want, tc.name)
			requireBalanced(t, rows, tc.name)
		})
	}

	// E6 (debit A / credit B, SH1 60 and SH2 60) and E8 (VOID, 80) are in
	// neither company, and so is E3 (30), which names none. Pin it explicitly too.
	a := absBalances(s.listBalances("A", time.Time{}))
	b := absBalances(s.listBalances("B", time.Time{}))
	require.Equal(t, int64(10000), a["SH1"].debit, "A SH1 = E1 only")
	require.Equal(t, int64(20000), b["SH1"].debit, "B SH1 = E2 only")
}

// TestAccountBalancesScopeSamePredicateAsPhase4: the list and the detail of
// journals show an entry to a company exactly when it is in the company's
// ListBalances. For each company the one subset of E1..E7 whose lines reproduce
// ListBalances exactly must be the set of entries shown. E8 is VOID and never
// counts.
func TestAccountBalancesScopeSamePredicateAsPhase4(t *testing.T) {
	s := newABSuite(t)
	ctx := context.Background()
	svc := journals.NewService(journals.NewRepository(s.pool), nil, nil)

	wantForeign := map[string][]string{
		"A": {"E2", "E3", "E5", "E6"},
		"B": {"E1", "E3", "E4", "E6", "E7"},
	}
	live := absEntries[:7] // E1..E7

	for _, company := range []string{"A", "B"} {
		listed, err := svc.List(ctx, s.companies[company], journals.ListFilter{Limit: 1000})
		require.NoError(t, err)
		foreign := map[string]bool{}
		for _, e := range live {
			id := s.entryIDs[e.name]
			foreign[e.name] = !slices.ContainsFunc(listed, func(j journals.JournalEntry) bool { return j.ID == id })
			_, err := svc.Get(ctx, s.companies[company], id)
			require.Equal(t, foreign[e.name], errors.Is(err, accountingshared.ErrJournalNotFound), "%s: the detail for company %s: %v", e.name, company, err)
		}
		var gotForeign []string
		for _, e := range live {
			if foreign[e.name] {
				gotForeign = append(gotForeign, e.name)
			}
		}
		require.Equal(t, wantForeign[company], gotForeign, "entries hidden from company %s", company)

		actual := absBalances(s.listBalances(company, time.Time{}))
		visible := map[string]bool{}
		for code := range actual {
			visible[code] = true
		}

		// Every subset of E1..E7 whose lines reproduce the listed fixture
		// balances; there must be exactly one and it must be the predicate's.
		var matches [][]string
		for mask := 0; mask < 1<<len(live); mask++ {
			sum := map[string]absBal{}
			var members []string
			for i, e := range live {
				if mask&(1<<i) == 0 {
					continue
				}
				members = append(members, e.name)
				d := sum[e.debit]
				d.debit += cents(e.amount)
				sum[e.debit] = d
				c := sum[e.credit]
				c.credit += cents(e.amount)
				sum[e.credit] = c
			}
			ok := true
			for code := range s.accounts {
				if !visible[code] {
					continue
				}
				if sum[code] != actual[code] {
					ok = false
					break
				}
			}
			if ok {
				matches = append(matches, members)
			}
		}
		var included []string
		for _, e := range live {
			if !foreign[e.name] {
				included = append(included, e.name)
			}
		}
		require.Equal(t, [][]string{included}, matches,
			"company %s: ListBalances must equal exactly the entries listed (visible accounts %v)", company, absSortedKeys(actual))
	}
}

// TestAccountBalancesScopePeriodQuery: ListBalancesForPeriodAndDimensions for
// January 2031 follows the same whole-entry rule (E7 is February), and the
// department filter narrows lines but not the visible account list.
func TestAccountBalancesScopePeriodQuery(t *testing.T) {
	s := newABSuite(t)
	ctx := context.Background()

	period := func(company string, f reports.DimensionFilter) []reports.AccountBalance {
		rows, err := s.repo.ListBalancesForPeriodAndDimensions(ctx, reports.BalanceScope{CompanyID: s.companies[company]}, 2031, time.January, f)
		require.NoError(t, err)
		return rows
	}

	t.Run("A January", func(t *testing.T) {
		rows := period("A", reports.DimensionFilter{})
		s.requireListed(absBalances(rows), map[string]absBal{
			"SH1": bal(100, 0), "SH2": bal(0, 140), "SH3": bal(0, 0), "SH4": bal(0, 0), "A1": bal(40, 0),
		}, "A January")
		requireBalanced(t, rows, "A January")
	})
	t.Run("B January", func(t *testing.T) {
		rows := period("B", reports.DimensionFilter{})
		s.requireListed(absBalances(rows), map[string]absBal{
			"SH1": bal(200, 0), "SH2": bal(0, 50), "SH3": bal(0, 200), "SH4": bal(0, 0), "B1": bal(50, 0),
		}, "B January")
		requireBalanced(t, rows, "B January")
	})
	t.Run("A January, department filter", func(t *testing.T) {
		// Only E1's debit line carries the department: the filter narrows
		// lines, so the totals are not balanced here (not expected to be).
		rows := period("A", reports.DimensionFilter{DepartmentID: s.departmentA})
		s.requireListed(absBalances(rows), map[string]absBal{
			"SH1": bal(100, 0), "SH2": bal(0, 0), "SH3": bal(0, 0), "SH4": bal(0, 0), "A1": bal(0, 0),
		}, "A January department")
	})
	t.Run("ListBalancesForPeriod passes the scope through", func(t *testing.T) {
		rows, err := s.repo.ListBalancesForPeriod(ctx, reports.BalanceScope{CompanyID: s.companies["B"]}, 2031, time.January)
		require.NoError(t, err)
		s.requireListed(absBalances(rows), map[string]absBal{
			"SH1": bal(200, 0), "SH2": bal(0, 50), "SH3": bal(0, 200), "SH4": bal(0, 0), "B1": bal(50, 0),
		}, "B January via ListBalancesForPeriod")
	})
}

// TestAccountBalancesScopeCompanyRequired: through the service a company id of
// 0 or -1 is ErrCompanyRequired for all three balance functions.
func TestAccountBalancesScopeCompanyRequired(t *testing.T) {
	s := newABSuite(t)
	ctx := context.Background()
	svc := accounts.NewService(s.repo)
	for _, id := range []int64{0, -1} {
		scope := reports.BalanceScope{CompanyID: id}
		_, err := svc.ListBalances(ctx, scope)
		require.ErrorIs(t, err, accounts.ErrCompanyRequired, "ListBalances company %d", id)
		_, err = svc.ListBalancesForPeriod(ctx, scope, 2031, time.January)
		require.ErrorIs(t, err, accounts.ErrCompanyRequired, "ListBalancesForPeriod company %d", id)
		_, err = svc.ListBalancesForPeriodAndDimensions(ctx, scope, 2031, time.January, reports.DimensionFilter{})
		require.ErrorIs(t, err, accounts.ErrCompanyRequired, "ListBalancesForPeriodAndDimensions company %d", id)
	}
}
