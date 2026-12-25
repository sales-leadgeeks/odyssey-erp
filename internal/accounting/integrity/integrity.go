// Package integrity looks for journal entries that should not be possible. The ways into the ledger
// refuse them; this finds what came another way: earlier releases, imports, corrections by hand.
package integrity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

// Problem is a kind of mistake in the books of a company.
type Problem struct {
	CompanyID int64
	Kind      string
	Entries   int64
	Numbers   []string // of the first ones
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
// has not been accepted. An entry between companies belongs to each company on its lines; for all companies
// it counts for the first. It may differ in each of them, but not in total.
const found = `entries AS (
	SELECT e.id, e.number, CASE WHEN $1 > 0 THEN $1 ELSE COALESCE(e.company_id, MIN(l.dim_company_id), 0) END AS company_id,
		COALESCE(SUM(l.debit - l.credit), 0) AS difference, COUNT(l.id) AS lines,
		COUNT(l.id) FILTER (WHERE e.company_id IS NOT NULL AND l.dim_company_id IS DISTINCT FROM e.company_id) AS strangers,
		e.date NOT BETWEEN p.start_date AND p.end_date AS outside,
		-- A posting that was under way when the close began has a slightly later time.
		COALESCE(e.posted_at > a.closed_at + INTERVAL '5 minutes', FALSE) AS late
	FROM journal_entries e JOIN periods p ON p.id = e.period_id LEFT JOIN journal_lines l ON l.je_id = e.id
	LEFT JOIN accounting_periods a ON a.period_id = e.period_id AND a.company_id = e.company_id AND a.status = 'HARD_CLOSED'
	WHERE e.status = 'POSTED' AND ($2 = 0 OR e.period_id = $2)
		AND ($1 = 0 OR e.company_id = $1 OR e.company_id IS NULL AND EXISTS (SELECT 1 FROM journal_lines o WHERE o.je_id = e.id AND o.dim_company_id = $1))
	GROUP BY e.id, p.id, a.id
), found AS (
	SELECT e.id, e.number, e.company_id, k.kind
	FROM entries e CROSS JOIN LATERAL (VALUES ('UNBALANCED', e.lines > 0 AND e.difference <> 0), ('EMPTY', e.lines = 0), ('FOREIGN', e.strangers > 0),
		('OUTSIDE', e.outside), ('LATE', e.late)) k(kind, wrong)
	WHERE k.wrong AND NOT EXISTS (SELECT 1 FROM ledger_exceptions x WHERE x.je_id = e.id AND x.kind = k.kind)
)`

// Check looks at the posted entries of a company and a month of the ledger; 0 is all of them.
func Check(ctx context.Context, db querier, companyID, periodID int64) ([]Problem, error) {
	rows, err := db.Query(ctx, `WITH `+found+` SELECT company_id, kind, COUNT(*), (ARRAY_AGG(number::text ORDER BY number))[1:10]
FROM found GROUP BY 1, 2 ORDER BY 1, ARRAY_POSITION(ARRAY['UNBALANCED','EMPTY','FOREIGN','OUTSIDE','LATE'], kind)`, companyID, periodID)
	if err != nil {
		return nil, fmt.Errorf("ledger integrity: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Problem])
}

// Accept leaves what is wrong with the entries of a company in a month as it is, for a reason. It returns
// their numbers with what was accepted.
func Accept(ctx context.Context, db querier, companyID, periodID, actorID int64, reason string) ([]string, error) {
	rows, err := db.Query(ctx, `WITH `+found+`, accepted AS (
	INSERT INTO ledger_exceptions(je_id, kind, reason, accepted_by) SELECT id, kind, $3, $4 FROM found RETURNING je_id, kind)
SELECT f.number || ' ' || f.kind FROM accepted a JOIN found f ON f.id = a.je_id AND f.kind = a.kind ORDER BY 1`, companyID, periodID, reason, actorID)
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
		for _, person := range people {
			failures = append(failures, dispatcher.Dispatch(ctx, notifications.Message{RecipientID: person, Type: notifications.TypeLedgerIntegrity,
				DedupeKey: fmt.Sprintf("ledger-integrity:%d:%s", company, now.Format(time.DateOnly)), URL: "/accounting/periods",
				Title: "Jurnal perlu diperiksa / Journal entries need attention", Body: indonesian + " / " + english}))
		}
	}
	return total, errors.Join(failures...)
}
