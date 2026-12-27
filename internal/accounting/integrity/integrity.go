// Package integrity looks for journal entries that should not be possible. The ways into the ledger
// refuse them; this finds what came another way: earlier releases, imports, corrections by hand.
package integrity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Problem is a kind of mistake in the books of a company.
type Problem struct {
	CompanyID int64
	Kind      string
	Entries   int64
	Numbers   []string // of the first ones
	Months    []string // of the ledger that they are in
}

// kinds says what is wrong, in the order in which to look at it.
var kinds = []struct{ Name, Indonesian, English string }{
	{"UNBALANCED", "debit dan kredit tidak sama", "debits and credits differ"},
	{"EMPTY", "tanpa baris", "without lines"},
	{"FOREIGN", "dengan baris perusahaan lain", "with lines of another company"},
	{"OUTSIDE", "tanggal di luar periodenya", "dated outside their period"},
	{"LATE", "dicatat setelah periodenya ditutup", "posted after their period was closed"},
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// found lists what is wrong with the posted entries of company $1 in month $2 of the ledger, 0 for all, and
// has not been accepted. An entry between companies belongs to each company on its lines. It may differ in
// each of them, but not in total.
const found = `entries AS (
	SELECT e.id, e.number, e.date, e.company_id, p.code AS month, COALESCE(SUM(l.debit - l.credit), 0) AS difference, COUNT(l.id) AS lines,
		COUNT(l.id) FILTER (WHERE e.company_id IS NOT NULL AND l.dim_company_id IS DISTINCT FROM e.company_id) AS strangers,
		e.date NOT BETWEEN p.start_date AND p.end_date AS outside,
		-- A posting that was under way when the close began has a slightly later time.
		COALESCE(e.posted_at > a.closed_at + INTERVAL '5 minutes', FALSE) AS late
	FROM journal_entries e JOIN periods p ON p.id = e.period_id LEFT JOIN journal_lines l ON l.je_id = e.id
	LEFT JOIN accounting_periods a ON a.period_id = e.period_id AND a.company_id = e.company_id AND a.status = 'HARD_CLOSED'
	WHERE e.status = 'POSTED' AND ($2 = 0 OR e.period_id = $2)
		AND ($1 = 0 OR e.company_id = $1 OR e.company_id IS NULL AND EXISTS (SELECT 1 FROM journal_lines o WHERE o.je_id = e.id AND o.dim_company_id = $1))
	GROUP BY e.id, p.id, a.id
), wrong AS MATERIALIZED (
	SELECT e.*, k.kind, k.rank
	FROM entries e CROSS JOIN LATERAL (VALUES (1, 'UNBALANCED', e.lines > 0 AND e.difference <> 0), (2, 'EMPTY', e.lines = 0), (3, 'FOREIGN', e.strangers > 0),
		(4, 'OUTSIDE', e.outside), (5, 'LATE', e.late)) k(rank, kind, wrong)
	WHERE k.wrong
), found AS (
	SELECT w.id, w.number, w.date, w.month, w.difference, w.kind, w.rank, o.company_id
	FROM wrong w CROSS JOIN LATERAL (SELECT DISTINCT COALESCE(w.company_id, l.dim_company_id, 0) AS company_id
		FROM (VALUES (1)) one LEFT JOIN journal_lines l ON l.je_id = w.id AND w.company_id IS NULL) o
	WHERE ($1 = 0 OR o.company_id = $1) AND NOT EXISTS (SELECT 1 FROM ledger_exceptions x
		WHERE x.je_id = w.id AND x.company_id = o.company_id AND x.kind = w.kind AND (x.difference = w.difference OR x.kind <> 'UNBALANCED'))
)`

// Check looks at the posted entries of a company and a month of the ledger; 0 is all of them.
func Check(ctx context.Context, db querier, companyID, periodID int64) ([]Problem, error) {
	rows, err := db.Query(ctx, `WITH `+found+` SELECT company_id, kind, COUNT(*), (ARRAY_AGG(number::text ORDER BY number))[1:10], (ARRAY_AGG(DISTINCT month ORDER BY month))[1:10]
FROM found GROUP BY company_id, kind, rank ORDER BY company_id, rank`, companyID, periodID)
	if err != nil {
		return nil, fmt.Errorf("ledger integrity: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Problem])
}

// Finding is one thing that is wrong with one entry.
type Finding struct {
	Entry      int64
	Number     string
	Date       time.Time
	Kind       string
	Difference string // of debits and credits
}

// Key names the finding when somebody chooses it.
func (f Finding) Key() string { return fmt.Sprintf("%d:%s:%s", f.Entry, f.Kind, f.Difference) }

// What says in both languages what is wrong.
func (f Finding) What() string {
	for _, kind := range kinds {
		if kind.Name == f.Kind {
			return kind.Indonesian + " / " + kind.English
		}
	}
	return f.Kind
}

// Shown is how many findings a page can show. The rest follows when these are dealt with.
const Shown = 500

// Findings lists what is wrong with the entries of a company in a month, one by one, and at most Shown.
func Findings(ctx context.Context, db querier, companyID, periodID int64) ([]Finding, error) {
	rows, err := db.Query(ctx, `WITH `+found+` SELECT id, number::text, date, kind, difference::text FROM found ORDER BY rank, number LIMIT $3`, companyID, periodID, Shown)
	if err != nil {
		return nil, fmt.Errorf("ledger integrity: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Finding])
}

// Accept leaves the chosen findings of a company in a month as they are, for a reason. What was not chosen,
// or is no longer as it was then, stays. It returns the numbers of the entries with what was accepted.
func Accept(ctx context.Context, db querier, companyID, periodID, actorID int64, reason string, chosen []string) ([]string, error) {
	rows, err := db.Query(ctx, `WITH `+found+`, accepted AS (
	INSERT INTO ledger_exceptions(je_id, company_id, kind, difference, reason, accepted_by)
	SELECT id, company_id, kind, difference, $3, $4 FROM found WHERE id || ':' || kind || ':' || difference = ANY ($5)
	ON CONFLICT (je_id, company_id, kind) DO UPDATE SET difference = EXCLUDED.difference, reason = EXCLUDED.reason, accepted_by = EXCLUDED.accepted_by, accepted_at = NOW()
	RETURNING je_id, kind)
SELECT f.number || ' ' || f.kind FROM accepted a JOIN found f ON f.id = a.je_id AND f.kind = a.kind ORDER BY 1`, companyID, periodID, reason, actorID, chosen)
	if err != nil {
		return nil, fmt.Errorf("accept entries: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Describe says in both languages which entries to look at.
func Describe(problems []Problem) (indonesian, english string) {
	var parts, inEnglish []string
	for _, p := range problems {
		for _, kind := range kinds {
			if kind.Name != p.Kind {
				continue
			}
			numbers := strings.Join(p.Numbers, ", ")
			if p.Entries > int64(len(p.Numbers)) {
				numbers += fmt.Sprintf(" (+%d)", p.Entries-int64(len(p.Numbers)))
			}
			parts, inEnglish = append(parts, kind.Indonesian+": "+numbers), append(inEnglish, kind.English+": "+numbers)
		}
	}
	return strings.Join(parts, "; "), strings.Join(inEnglish, "; ")
}

// Dispatcher sends a notice to a user.
type Dispatcher interface {
	Dispatch(context.Context, notifications.Message) error
}

// Watch checks all books and tells, once a day, everybody who may close the periods of a company. It
// returns how many entries need attention.
func Watch(ctx context.Context, db querier, dispatcher Dispatcher, now time.Time) (int64, error) {
	problems, err := Check(ctx, db, 0, 0)
	if err != nil {
		return 0, err
	}
	var total int64
	byCompany := map[int64][]Problem{}
	for _, p := range problems {
		total += p.Entries
		byCompany[p.CompanyID] = append(byCompany[p.CompanyID], p)
	}
	var failures []error
	for company, found := range byCompany {
		rows, err := db.Query(ctx, `SELECT DISTINCT u.id FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id = a.role_id JOIN permissions p ON p.id = rp.permission_id AND p.name = 'finance.period.close'
			JOIN users u ON u.id = a.user_id AND u.is_active WHERE a.company_id = $1 AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()) ORDER BY u.id`, company)
		if err != nil {
			return total, err
		}
		people, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return total, err
		}
		indonesian, english := Describe(found)
		var months []string
		for _, p := range found {
			months = append(months, p.Months...)
		}
		slices.Sort(months)
		in := strings.Join(slices.Compact(months), ", ")
		for _, person := range people {
			failures = append(failures, dispatcher.Dispatch(ctx, notifications.Message{RecipientID: person, Type: notifications.TypeLedgerIntegrity,
				DedupeKey: fmt.Sprintf("ledger-integrity:%d:%s", company, now.Format(time.DateOnly)), URL: shared.InCompany("/accounting/periods", company),
				Title: "Jurnal perlu diperiksa / Journal entries need attention", Body: notifications.Text("Bulan " + in + ". " + indonesian + " / Months " + in + ". " + english)}))
		}
	}
	return total, errors.Join(failures...)
}
