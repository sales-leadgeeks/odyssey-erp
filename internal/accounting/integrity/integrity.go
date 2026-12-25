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

// Check looks at the posted entries of a company and a month of the ledger; 0 is all of them. Entries
// between companies count for one of them, and may differ in each company but not in total.
func Check(ctx context.Context, db querier, companyID, periodID int64) ([]Problem, error) {
	rows, err := db.Query(ctx, `
WITH entries AS (
	SELECT e.number, COALESCE(e.company_id, MIN(l.dim_company_id), 0) AS company_id,
		COALESCE(SUM(l.debit - l.credit), 0) AS difference, COUNT(l.id) AS lines,
		COUNT(l.id) FILTER (WHERE e.company_id IS NOT NULL AND l.dim_company_id IS DISTINCT FROM e.company_id) AS strangers,
		e.date NOT BETWEEN p.start_date AND p.end_date AS outside,
		-- A posting that was under way when the close began has a slightly later time.
		COALESCE(e.posted_at > a.closed_at + INTERVAL '5 minutes', FALSE) AS late
	FROM journal_entries e JOIN periods p ON p.id = e.period_id LEFT JOIN journal_lines l ON l.je_id = e.id
	LEFT JOIN accounting_periods a ON a.period_id = e.period_id AND a.company_id = e.company_id AND a.status = 'HARD_CLOSED'
	WHERE e.status = 'POSTED' AND ($1 = 0 OR e.company_id = $1) AND ($2 = 0 OR e.period_id = $2)
	GROUP BY e.id, p.id, a.id
)
SELECT e.company_id, k.kind, COUNT(*), (ARRAY_AGG(e.number::text ORDER BY e.number))[1:10]
FROM entries e CROSS JOIN LATERAL (VALUES ('UNBALANCED', e.lines > 0 AND e.difference <> 0), ('EMPTY', e.lines = 0), ('FOREIGN', e.strangers > 0),
	('OUTSIDE', e.outside), ('LATE', e.late)) k(kind, found)
WHERE k.found GROUP BY 1, 2 ORDER BY 1, ARRAY_POSITION(ARRAY['UNBALANCED','EMPTY','FOREIGN','OUTSIDE','LATE'], k.kind)`, companyID, periodID)
	if err != nil {
		return nil, fmt.Errorf("ledger integrity: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Problem])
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
			JOIN users u ON u.id = a.user_id AND u.is_active WHERE a.company_id = $1 ORDER BY u.id`, company)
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
				DedupeKey: fmt.Sprintf("ledger-integrity:%d:%s", company, now.Format(time.DateOnly)), URL: "/accounting/journals",
				Title: "Jurnal perlu diperiksa / Journal entries need attention", Body: indonesian + " / " + english}))
		}
	}
	return total, errors.Join(failures...)
}
