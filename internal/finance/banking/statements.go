package banking

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// stored is a row that the account has from a statement or a feed.
type stored struct {
	Date, Amount, Reference, External, Fingerprint, Description string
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

// known says for each row of a statement whether the account has it already. The bank may
// give a row a number of its own. Rows without one are the same when date, amount and
// reference are, or, where one of the two has no reference, the description. Each stored
// row stands for one row of the statement: two equal withdrawals of a day are two.
//
// Earlier releases knew fewer columns of a file, so what they stored can lack the
// reference and the description that the same row has now.
func known(ctx context.Context, db querier, account int64, entries []NormalizedStatementEntry) ([]bool, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	first, last := entries[0].Date.Format(time.DateOnly), entries[0].Date.Format(time.DateOnly)
	var numbers, prints []string
	for _, entry := range entries {
		day := entry.Date.Format(time.DateOnly)
		first, last = min(first, day), max(last, day)
		if entry.External != "" {
			numbers = append(numbers, entry.External)
		}
		if entry.Fingerprint != "" {
			prints = append(prints, entry.Fingerprint)
		}
	}
	rows, err := db.Query(ctx, `SELECT date::text,amount::text,COALESCE(reference,''),COALESCE(external_reference,''),COALESCE(fingerprint,''),description FROM bank_transactions
		WHERE bank_account_id=$1 AND (import_run_id IS NOT NULL AND date BETWEEN $2::text::date AND $3::text::date OR external_reference=ANY($4) OR fingerprint=ANY($5)) ORDER BY created_at,id`, account, first, last, numbers, prints)
	if err != nil {
		return nil, err
	}
	have, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*stored, error) {
		s := &stored{}
		err := row.Scan(&s.Date, &s.Amount, &s.Reference, &s.External, &s.Fingerprint, &s.Description)
		return s, err
	})
	if err != nil {
		return nil, err
	}
	byNumber, byPrint, byMoney := map[string]*stored{}, map[string]*stored{}, map[string][]*stored{}
	for _, s := range have {
		if s.External != "" {
			byNumber[s.External] = s
		}
		if s.Fingerprint != "" {
			byPrint[s.Fingerprint] = s
		}
		key := s.Date + "|" + sum(s.Amount)
		byMoney[key] = append(byMoney[key], s)
	}

	found := make([]bool, len(entries))
	seen := map[string]bool{}
	take := func(i int, s *stored) {
		if s != nil && !s.used {
			s.used, found[i] = true, true
		}
	}
	for i, entry := range entries {
		// What the bank numbers appears once, also within one file.
		for _, number := range []string{entry.External, entry.Fingerprint} {
			if number != "" {
				found[i] = found[i] || seen[number]
				seen[number] = true
			}
		}
		if entry.numbered {
			key := entry.Reference + "|" + entry.Date.Format(time.DateOnly) + "|" + sum(entry.Amount.Amount.Amount)
			found[i] = found[i] || seen[key]
			seen[key] = true
		}
		if !found[i] && entry.External != "" {
			take(i, byNumber[entry.External])
		}
		if !found[i] && entry.Fingerprint != "" {
			take(i, byPrint[entry.Fingerprint])
		}
	}
	// The surest ones first, so that a weaker one does not take their row.
	for _, same := range []func(NormalizedStatementEntry, *stored) bool{
		func(e NormalizedStatementEntry, s *stored) bool {
			return e.Reference != "" && (e.Reference == s.Reference || e.Reference == s.External)
		},
		func(e NormalizedStatementEntry, s *stored) bool {
			return (e.Reference == "" || s.Reference == "" && s.External == "") && e.Description == s.Description
		},
		func(e NormalizedStatementEntry, s *stored) bool {
			return s.Reference == "" && s.External == "" && s.Description == noDescription || e.Reference == "" && e.Description == noDescription
		},
	} {
		for i, entry := range entries {
			if found[i] {
				continue
			}
			for _, s := range byMoney[entry.Date.Format(time.DateOnly)+"|"+sum(entry.Amount.Amount.Amount)] {
				if !s.used && same(entry, s) {
					take(i, s)
					break
				}
			}
		}
	}
	return found, nil
}

// Known says for each row of a statement whether the account has it already.
func (s *Service) Known(ctx context.Context, account BankAccount, entries []NormalizedStatementEntry) ([]bool, error) {
	return known(ctx, s.pool, account.ID, entries)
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
		var last time.Time
		for i, entry := range entries {
			if found[i] {
				result.Skipped++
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
	Unused   bool // no row was posted, matched or reconciled, so it can be undone
}

// Imports lists the latest imports of an account that still have rows.
func (s *Service) Imports(ctx context.Context, account int64) ([]Import, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.id,r.filename,r.imported_at,COALESCE(u.email,''),m.rows,m.unused FROM statement_import_runs r LEFT JOIN users u ON u.id=r.imported_by
		CROSS JOIN LATERAL (SELECT COUNT(*)::int AS rows,BOOL_AND(`+waiting+`) AS unused FROM bank_transactions t WHERE t.import_run_id=r.id) m
		WHERE r.bank_account_id=$1 AND m.rows>0 ORDER BY r.id DESC LIMIT 5`, account)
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
		err := tx.QueryRow(ctx, `SELECT r.bank_account_id,r.filename,r.bank_statement_id FROM statement_import_runs r JOIN bank_accounts b ON b.id=r.bank_account_id WHERE r.id=$1 AND b.company_id=$2 FOR UPDATE OF r`, run, actor.CompanyID).Scan(&bankAccount, &filename, &statement)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+waiting+` FROM bank_transactions t WHERE t.import_run_id=$1 ORDER BY t.id FOR UPDATE`, run)
		if err != nil {
			return err
		}
		unused, err := pgx.CollectRows(rows, pgx.RowTo[bool])
		if err != nil {
			return err
		}
		for _, unused := range unused {
			if !unused {
				return ErrImportUsed
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM bank_transactions WHERE import_run_id=$1`, run); err != nil {
			return err
		}
		if statement != nil {
			done, err := tx.Exec(ctx, `DELETE FROM bank_statements s WHERE s.id=$1 AND s.status='DRAFT' AND NOT EXISTS (SELECT 1 FROM bank_statement_lines l WHERE l.statement_id=s.id AND l.status='MATCHED')`, *statement)
			if err != nil {
				return err
			}
			if done.RowsAffected() == 0 {
				return ErrImportUsed
			}
		}
		return s.record(ctx, tx, actor, "bank_statement.import_undone", "bank_account", strconv.FormatInt(bankAccount, 10), map[string]any{"import_run_id": run, "filename": filename, "rows": len(unused)})
	})
	return bankAccount, err
}
