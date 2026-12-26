package banking

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// stored is a row that the account has from a statement or a feed.
type stored struct {
	ID                                                          uuid.UUID
	Date, Amount, Reference, External, Fingerprint, Description string
	feed                                                        bool
	used                                                        bool
}

// noDescription is what a row without a description says.
const noDescription = "Imported bank statement"

// sum writes an amount in one way: 1000 and 1000.00 are the same.
func sum(amount string) string {
	if value, err := fx.ParseDecimal(amount); err == nil {
		return value.Round(2).String()
	}
	return amount
}

// match is what is known about a row of a statement. row is the one that the account has;
// a row that the file has twice under one number of the bank is known without one.
type match struct {
	known bool
	row   *stored
}

// shelf keeps stored rows by what they have in common, to be taken one by one.
type shelf map[string][]*stored

// telling returns a reference, or nothing when it cannot tell one payment from another:
// many files fill the column with a dash, a zero or a word such as BIFAST.
func telling(reference string) string {
	if !strings.ContainsAny(reference, "123456789") {
		return ""
	}
	return reference
}

func (s shelf) put(row *stored, key ...string) {
	k := strings.Join(key, "\x00")
	s[k] = append(s[k], row)
}

func (s shelf) take(key ...string) *stored {
	k := strings.Join(key, "\x00")
	for len(s[k]) > 0 {
		row := s[k][0]
		s[k] = s[k][1:]
		if !row.used {
			row.used = true
			return row
		}
	}
	return nil
}

// arrangement keeps the rows of an account by what a row of a statement can share with them.
type arrangement struct {
	exact        shelf          // date, amount, reference, description
	referenced   shelf          // date, amount, reference
	described    shelf          // date, amount, description
	unreferenced shelf          // the same, of rows without a reference
	bare         shelf          // date, amount, of rows without both
	money        shelf          // date, amount
	times        map[string]int // of date, amount and reference
}

func arrange(rows []*stored) arrangement {
	a := arrangement{shelf{}, shelf{}, shelf{}, shelf{}, shelf{}, shelf{}, map[string]int{}}
	for _, s := range rows {
		for _, reference := range []string{s.Reference, s.External} {
			if reference != "" {
				a.exact.put(s, s.Date, s.Amount, reference, s.Description)
				a.referenced.put(s, s.Date, s.Amount, reference)
				a.times[strings.Join([]string{s.Date, s.Amount, reference}, "\x00")]++
			}
		}
		a.described.put(s, s.Date, s.Amount, s.Description)
		a.money.put(s, s.Date, s.Amount)
		if s.Reference == "" && s.External == "" {
			a.unreferenced.put(s, s.Date, s.Amount, s.Description)
			if s.Description == noDescription {
				a.bare.put(s, s.Date, s.Amount)
			}
		}
	}
	return a
}

// looks is the number of ways to find a row, see look.
const looks = 4

// look finds the row of an account that a row of a statement is, in one of several ways.
// here is how often the statement has the date, amount and reference.
func (a arrangement) look(way int, e NormalizedStatementEntry, date, amount string, here int) *stored {
	switch {
	case way == 0 && e.Reference != "":
		return a.exact.take(date, amount, e.Reference, e.Description)
	case way == 1 && e.Reference != "" && here == a.times[strings.Join([]string{date, amount, e.Reference}, "\x00")]:
		return a.referenced.take(date, amount, e.Reference)
	case way == 2 && e.Reference == "":
		return a.described.take(date, amount, e.Description)
	case way == 2:
		return a.unreferenced.take(date, amount, e.Description)
	case way == 3 && e.Reference == "" && e.Description == noDescription:
		return a.money.take(date, amount)
	case way == 3:
		return a.bare.take(date, amount)
	}
	return nil
}

// oneSpace is a text without the columns that a bank makes with spaces, which files keep and other ways lose.
func oneSpace(text string) string { return strings.Join(strings.Fields(text), " ") }

// known says for each row of a statement whether the account has it already. A feed gives
// a row the number of its provider, or a fingerprint. Rows of a file are the same when
// date, amount, reference and description are; with another description, date, amount and
// reference have to occur equally often in the file and in the account; and where one of
// the two has no reference, the description decides. Each stored row stands for one row of
// the statement: two equal withdrawals of a day are two.
//
// Earlier releases knew fewer columns of a file, so what they stored can lack the
// reference and the description that the same row has now.
func known(ctx context.Context, db querier, account int64, entries []NormalizedStatementEntry) ([]match, error) {
	found := make([]match, len(entries))
	if len(entries) == 0 {
		return found, nil
	}
	day := func(entry NormalizedStatementEntry) string { return entry.Date.Format(time.DateOnly) }
	first, last := day(entries[0]), day(entries[0])
	var numbers, prints []string
	for _, entry := range entries {
		first, last = min(first, day(entry)), max(last, day(entry))
		if entry.External != "" {
			numbers = append(numbers, entry.External)
		}
		if entry.Fingerprint != "" {
			prints = append(prints, entry.Fingerprint)
		}
	}
	rows, err := db.Query(ctx, `SELECT id,date::text,amount::text,COALESCE(reference,''),COALESCE(external_reference,''),COALESCE(fingerprint,''),description,
			EXISTS (SELECT 1 FROM statement_import_runs r WHERE r.id=import_run_id AND r.filename LIKE 'feed\_sync\_run\_%') FROM bank_transactions
		WHERE bank_account_id=$1 AND (import_run_id IS NOT NULL AND date BETWEEN $2::text::date AND $3::text::date OR external_reference=ANY($4) OR fingerprint=ANY($5)) ORDER BY created_at,id`, account, first, last, numbers, prints)
	if err != nil {
		return nil, err
	}
	have, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*stored, error) {
		s := &stored{}
		err := row.Scan(&s.ID, &s.Date, &s.Amount, &s.Reference, &s.External, &s.Fingerprint, &s.Description, &s.feed)
		s.Amount, s.Description = sum(s.Amount), oneSpace(s.Description)
		return s, err
	})
	if err != nil {
		return nil, err
	}
	const (
		number = "number"
		mark   = "mark"
	)
	all := shelf{} // by the number or the fingerprint of a feed
	for _, s := range have {
		all.put(s, number, s.External)
		all.put(s, mark, s.Fingerprint)
		s.Reference = telling(s.Reference)
		if s.External = telling(s.External); s.External == s.Reference {
			s.External = ""
		}
	}
	shelves := arrange(have)
	// A feed tells its own rows apart, and those of a file that it has recognised; only the
	// other ones are compared with it.
	ofFiles := arrange(slices.DeleteFunc(slices.Clone(have), func(s *stored) bool { return s.feed || s.Fingerprint != "" }))
	times := map[string]int{} // of date, amount and reference in the file
	for _, entry := range entries {
		times[strings.Join([]string{day(entry), sum(entry.Amount.Amount.Amount), telling(entry.Reference)}, "\x00")]++
	}

	seen := map[string]bool{}
	for i, entry := range entries {
		entry.Description = oneSpace(entry.Description)
		// What the bank numbers is there once, also within one file.
		key := ""
		switch {
		case entry.External != "":
			key = number + "\x00" + entry.External
			found[i].row = all.take(number, entry.External)
			if found[i].row == nil && entry.Fingerprint != "" { // a row of a file that it recognised
				found[i].row = all.take(mark, entry.Fingerprint)
			}
		case entry.Fingerprint != "":
			key = mark + "\x00" + entry.Fingerprint
			found[i].row = all.take(mark, entry.Fingerprint)
		case entry.numbered:
			key = strings.Join([]string{entry.Reference, day(entry), sum(entry.Amount.Amount.Amount), entry.Description}, "\x00")
		}
		found[i].known = found[i].row != nil || key != "" && seen[key]
		seen[key] = true
	}
	// The surest ones first, so that a weaker one does not take their row.
	for look := range looks {
		for i, entry := range entries {
			if found[i].known {
				continue
			}
			from := shelves
			if entry.External != "" || entry.Fingerprint != "" {
				from = ofFiles
			}
			entry.Reference, entry.Description = telling(entry.Reference), oneSpace(entry.Description)
			date, amount := day(entry), sum(entry.Amount.Amount.Amount)
			found[i].row = from.look(look, entry, date, amount, times[strings.Join([]string{date, amount, entry.Reference}, "\x00")])
			found[i].known = found[i].row != nil
		}
	}
	return found, nil
}

// Known says for each row of a statement whether the account has it already.
func (s *Service) Known(ctx context.Context, account BankAccount, entries []NormalizedStatementEntry) ([]bool, error) {
	found, err := known(ctx, s.pool, account.ID, entries)
	if err != nil {
		return nil, err
	}
	known := make([]bool, len(found))
	for i := range found {
		known[i] = found[i].known
	}
	return known, nil
}

// ImportResult says how many rows of a statement were new.
type ImportResult struct {
	Imported int
	Skipped  int
}

// ImportStatement records the rows of a statement that are not known yet, all or none.
// They wait until somebody posts, matches or reconciles them.
func (s *Service) ImportStatement(ctx context.Context, account BankAccount, entries []NormalizedStatementEntry, filename string, contentHash string) (ImportResult, error) {
	return s.importAs(ctx, nil, account, entries, filename, contentHash)
}

// importAs is ImportStatement for a user; a feed has none.
func (s *Service) importAs(ctx context.Context, user *int64, account BankAccount, entries []NormalizedStatementEntry, filename string, contentHash string) (ImportResult, error) {
	var result ImportResult
	if !account.IsActive {
		return result, ErrInactive
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One import of an account at a time, or two of the same file would not see each
		// other's rows.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bank_accounts WHERE id=$1 FOR NO KEY UPDATE`, account.ID); err != nil {
			return err
		}
		found, err := known(ctx, tx, account.ID, entries)
		if err != nil {
			return err
		}
		var dates, amounts, descriptions, references, externals, prints []string
		var ids []uuid.UUID // of known rows that lack the reference or the mark of a feed
		var late, marks []string
		var last time.Time
		for i, entry := range entries {
			if found[i].known {
				result.Skipped++
				if row := found[i].row; row != nil {
					reference, mark := telling(entry.Reference), entry.Fingerprint
					if row.Reference != "" || row.External != "" {
						reference = ""
					}
					if row.Fingerprint != "" {
						mark = ""
					}
					if reference != "" || mark != "" {
						ids, late, marks = append(ids, row.ID), append(late, reference), append(marks, mark)
					}
				}
				continue
			}
			result.Imported++
			if entry.Date.After(last) {
				last = entry.Date
			}
			dates, amounts = append(dates, entry.Date.Format(time.DateOnly)), append(amounts, entry.Amount.Amount.Amount)
			descriptions, references = append(descriptions, entry.Description), append(references, entry.Reference)
			externals, prints = append(externals, entry.External), append(prints, entry.Fingerprint)
		}
		// With them, the next statement is told from other rows.
		if len(ids) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE bank_transactions t SET reference=CASE WHEN t.external_reference IS NULL THEN COALESCE(NULLIF(row.reference,''),t.reference) ELSE t.reference END,
				fingerprint=COALESCE(t.fingerprint,NULLIF(row.mark,'')),updated_at=NOW() FROM UNNEST($1::uuid[],$2::text[],$3::text[]) AS row(id,reference,mark) WHERE t.id=row.id`, ids, late, marks); err != nil {
				return err
			}
		}
		var statement *int64
		if result.Imported > 0 {
			if err := tx.QueryRow(ctx, `INSERT INTO bank_statements(bank_account_id,statement_date,status) VALUES($1,$2,'DRAFT') RETURNING id`, account.ID, last).Scan(&statement); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO bank_statement_lines(statement_id,trx_date,description,amount,reference_number,status)
				SELECT $1,day::date,description,amount::numeric,NULLIF(LEFT(reference,100),''),'UNMATCHED' FROM UNNEST($2::text[],$3::text[],$4::text[],$5::text[]) WITH ORDINALITY AS row(day,amount,description,reference,place) ORDER BY place`, statement, dates, amounts, descriptions, references); err != nil {
				return err
			}
		}
		var run int64
		if err := tx.QueryRow(ctx, `INSERT INTO statement_import_runs(company_id,bank_account_id,filename,content_hash,imported_by,bank_statement_id) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, account.CompanyID, account.ID, filename, contentHash, user, statement).Scan(&run); err != nil {
			return err
		}
		// The rows of a day keep the order of the file.
		if _, err := tx.Exec(ctx, `INSERT INTO bank_transactions(id,bank_account_id,date,amount,description,reference,status,import_run_id,external_reference,fingerprint,created_at)
			SELECT gen_random_uuid(),$1,day::date,amount::numeric,description,NULLIF(reference,''),'PENDING',$2,NULLIF(external,''),NULLIF(print,''),NOW()+place*INTERVAL '1 microsecond'
			FROM UNNEST($3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::text[]) WITH ORDINALITY AS row(day,amount,description,reference,external,print,place)`, account.ID, run, dates, amounts, descriptions, references, externals, prints); err != nil {
			return err
		}
		if user == nil {
			return nil
		}
		return s.record(ctx, tx, Actor{UserID: *user, CompanyID: account.CompanyID}, "bank_statement.imported", "bank_account", strconv.FormatInt(account.ID, 10), map[string]any{"import_run_id": run, "filename": filename, "imported": result.Imported, "skipped": result.Skipped})
	})
	if err != nil {
		return ImportResult{}, fmt.Errorf("import statement: %w", err)
	}
	return result, nil
}

// Import is a statement that was taken in.
type Import struct {
	ID       int64
	Filename string
	At       time.Time
	By       string
	Rows     int
	Undoable bool // by a user, and nothing of it was posted, matched or reconciled
}

// unused is the condition that a row t of a file can go again. A feed that has recognised
// it, and so given it its mark, does not send the payment again.
const unused = waiting + ` AND t.fingerprint IS NULL`

// undoable is the condition that the worksheet of an import r has not been used. A feed
// does not send its rows again, so its imports stay.
const undoable = `r.imported_by IS NOT NULL AND NOT EXISTS (SELECT 1 FROM bank_statements s WHERE s.id=r.bank_statement_id AND (s.status<>'DRAFT' OR EXISTS (SELECT 1 FROM bank_statement_lines l WHERE l.statement_id=s.id AND l.status='MATCHED')))`

// Imports lists the latest imports of an account that still have rows.
func (s *Service) Imports(ctx context.Context, companyID, account int64) ([]Import, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.id,r.filename,r.imported_at,COALESCE(u.email,''),m.rows,m.unused AND `+undoable+` FROM statement_import_runs r LEFT JOIN users u ON u.id=r.imported_by
		CROSS JOIN LATERAL (SELECT COUNT(*)::int AS rows,BOOL_AND(`+unused+`) AS unused FROM bank_transactions t WHERE t.import_run_id=r.id) m
		WHERE r.company_id=$2 AND r.bank_account_id=$1 AND m.rows>0 ORDER BY r.id DESC LIMIT 10`, account, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Import])
}

// UndoImport takes the rows of an import out again, when nobody has used them.
func (s *Service) UndoImport(ctx context.Context, actor Actor, run int64) (bankAccount int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var filename string
		var statement *int64
		var may bool
		err := tx.QueryRow(ctx, `SELECT r.bank_account_id,r.filename,r.bank_statement_id,`+undoable+` FROM statement_import_runs r JOIN bank_accounts b ON b.id=r.bank_account_id WHERE r.id=$1 AND b.company_id=$2 FOR UPDATE OF r`, run, actor.CompanyID).Scan(&bankAccount, &filename, &statement, &may)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+unused+` FROM bank_transactions t WHERE t.import_run_id=$1 ORDER BY t.id FOR UPDATE`, run)
		if err != nil {
			return err
		}
		free, err := pgx.CollectRows(rows, pgx.RowTo[bool])
		if err != nil {
			return err
		}
		if !may || slices.Contains(free, false) {
			return ErrImportUsed
		}
		if len(free) == 0 {
			return nil // undone before
		}
		if _, err := tx.Exec(ctx, `DELETE FROM bank_transactions WHERE import_run_id=$1`, run); err != nil {
			return err
		}
		if statement != nil {
			// Its lines may have been matched on another page since they were looked at.
			done, err := tx.Exec(ctx, `DELETE FROM bank_statements s WHERE s.id=$1 AND s.status='DRAFT' AND NOT EXISTS (SELECT 1 FROM bank_statement_lines l WHERE l.statement_id=s.id AND l.status='MATCHED')`, *statement)
			if err != nil {
				return err
			}
			if done.RowsAffected() == 0 {
				return ErrImportUsed
			}
		}
		return s.record(ctx, tx, actor, "bank_statement.import_undone", "bank_account", strconv.FormatInt(bankAccount, 10), map[string]any{"import_run_id": run, "filename": filename, "rows": len(free)})
	})
	return bankAccount, err
}
