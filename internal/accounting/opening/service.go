package opening

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	acctshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Who asks, and in which company.
type Who struct{ UserID, CompanyID int64 }

// Ledger posts and reverses on the caller's transaction (journals.Service).
type Ledger interface {
	PostJournalInTx(ctx context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error)
	ReverseSourceInTx(ctx context.Context, tx pgx.Tx, in journals.SourceReversal) (journals.JournalEntry, error)
}

// Stock brings goods in on an earlier day, and takes them out again (inventory.Service).
type Stock interface {
	PostOpeningTx(ctx context.Context, tx pgx.Tx, day time.Time, inputs []inventory.InboundInput) error
	UndoOpeningTx(ctx context.Context, tx pgx.Tx, day time.Time, inputs []inventory.InboundInput) error
}

// Service keeps the draft, posts it and undoes it.
type Service struct {
	pool   *pgxpool.Pool
	ledger Ledger
	stock  Stock
}

// NewService returns the service.
func NewService(pool *pgxpool.Pool, ledger Ledger, stock Stock) *Service {
	return &Service{pool: pool, ledger: ledger, stock: stock}
}

// What can go wrong, each with its words for people.
var (
	ErrMeanwhile = errors.New("opening: somebody has changed it")
	ErrNotReady  = errors.New("opening: something is wrong or missing")
	ErrSamePair  = errors.New("opening: whoever changed it last cannot post it")
	ErrPosted    = errors.New("opening: it is posted")
	ErrThere     = errors.New("opening: there is one")
	ErrDay       = errors.New("opening: not a day to begin with")
	ErrReason    = errors.New("opening: no reason")
	ErrUsed      = errors.New("opening: something has used it")
	ErrTwice     = errors.New("opening: two rows about the same record")
	ErrFull      = errors.New("opening: too many rows")
)

func init() {
	for err, message := range map[error]string{
		ErrMeanwhile: "Seseorang telah mengubah saldo awal ini. Periksa lagi, lalu ulangi / Somebody has changed these opening balances. Look at them again and repeat it",
		ErrNotReady:  "Belum dapat dibukukan; lihat apa yang salah atau kurang di bawah / It cannot be posted yet; see below what is wrong or missing",
		ErrSamePair:  "Orang lain harus membukukannya, bukan yang terakhir mengubahnya / Somebody else has to post it, not whoever changed it last",
		ErrPosted:    "Saldo awal sudah dibukukan dan tidak dapat diubah lagi / The opening balances are posted and cannot be changed any more",
		ErrThere:     "Perusahaan ini sudah punya saldo awal / This company has opening balances already",
		ErrDay:       "Pilih hari terakhir sebuah bulan yang sudah lewat / Choose the last day of a month that is over",
		ErrReason:    "Tulis alasannya / Say why",
		ErrUsed:      "Belum dapat dibatalkan: ada yang sudah memakainya, lihat di bawah / It cannot be undone: something has used it, see below",
		ErrTwice:     "Dua baris tentang catatan yang sama / Two rows are about the same record",
		ErrFull:      fmt.Sprintf("Paling banyak %d baris / At most %d rows", Most, Most),
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Opening is one attempt of a company to take its balances over.
type Opening struct {
	Key                            uuid.UUID // names it outside of its own tables
	ID                             int64
	Day                            time.Time
	Status                         string
	Version                        int
	ChangedBy                      int64
	Changed, Posted, Undone        string // by whom
	ChangedAt                      time.Time
	PostedAt, UndoneAt, ByOneSince *time.Time
	Reason, Currency               string
	Entries                        []Entry
}

// Entry is a journal that was posted.
type Entry struct {
	ID     int64
	Number string
	Memo   string
	Amount string
}

// Draft says whether it can still be changed.
func (o Opening) Draft() bool { return o.Status == "DRAFT" }

// First is the first day that the company keeps its books here.
func (o Opening) First() time.Time { return o.Day.AddDate(0, 0, 1) }

// noon is a moment of the day that has the same date in every time zone in which somebody may look at it.
func noon(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, shared.BusinessLocation)
}

const openingColumns = `SELECT o.key,o.id,o.day,o.status,o.version,o.changed_by,o.changed_at,o.posted_at,o.undone_at,o.undone_reason,c.base_currency::text,c.opening_by_one_since,
	COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=o.changed_by),''),COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=o.posted_by),''),COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=o.undone_by),'')
	FROM company_openings o JOIN companies c ON c.id=o.company_id WHERE o.company_id=$1 `

const (
	currentOpening = openingColumns + `AND o.status<>'UNDONE'`
	lockedOpening  = openingColumns + `AND o.status<>'UNDONE' FOR UPDATE OF o`
	pastOpenings   = openingColumns + `AND o.status='UNDONE' ORDER BY o.id DESC LIMIT 20`
)

func openingOf(row pgx.CollectableRow) (Opening, error) {
	var o Opening
	err := row.Scan(&o.Key, &o.ID, &o.Day, &o.Status, &o.Version, &o.ChangedBy, &o.ChangedAt, &o.PostedAt, &o.UndoneAt, &o.Reason, &o.Currency, &o.ByOneSince, &o.Changed, &o.Posted, &o.Undone)
	return o, err
}

func one(ctx context.Context, db querier, query string, company int64) (Opening, error) {
	rows, err := db.Query(ctx, query, company)
	if err != nil {
		return Opening{}, err
	}
	o, err := pgx.CollectExactlyOneRow(rows, openingOf)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, shared.ErrNotFound
	}
	return o, err
}

// Current is the draft of a company or what it has posted, ErrNotFound if there is neither.
func (s *Service) Current(ctx context.Context, company int64) (Opening, error) {
	o, err := one(ctx, s.pool, currentOpening, company)
	if err != nil || o.Draft() {
		return o, err
	}
	rows, err := s.pool.Query(ctx, `SELECT e.id,e.number::text,COALESCE(e.memo,''),(SELECT COALESCE(SUM(l.debit),0)::text FROM journal_lines l WHERE l.je_id=e.id) FROM journal_entries e WHERE e.company_id=$1 AND e.source_module LIKE 'OPENING.%' AND e.source_id=ANY($2::uuid[]) ORDER BY e.id`, company, []string{o.Key.String()})
	if err != nil {
		return o, err
	}
	o.Entries, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Entry])
	return o, err
}

// Past are those that were undone, the last first.
func (s *Service) Past(ctx context.Context, company int64) ([]Opening, error) {
	rows, err := s.pool.Query(ctx, pastOpenings, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, openingOf)
}

// again copies the parts of the last opening that was undone.
var again = []string{
	`INSERT INTO opening_accounts(opening_id,company_id,account_id,debit,credit) SELECT $2,o.company_id,o.account_id,o.debit,o.credit FROM opening_accounts o WHERE o.company_id=$1 AND o.opening_id=$3 ORDER BY o.id`,
	`INSERT INTO opening_banks(opening_id,company_id,bank_account_id,amount) SELECT $2,o.company_id,o.bank_account_id,o.amount FROM opening_banks o WHERE o.company_id=$1 AND o.opening_id=$3 ORDER BY o.id`,
	`INSERT INTO opening_invoices(opening_id,company_id,side,customer_id,supplier_id,number,issued_on,due_on,currency,rate,amount,base_amount) SELECT $2,o.company_id,o.side,o.customer_id,o.supplier_id,o.number,o.issued_on,o.due_on,o.currency,o.rate,o.amount,o.base_amount FROM opening_invoices o WHERE o.company_id=$1 AND o.opening_id=$3 ORDER BY o.id`,
	`INSERT INTO opening_advances(opening_id,company_id,side,customer_id,supplier_id,number,paid_on,currency,rate,amount,base_amount,vat) SELECT $2,o.company_id,o.side,o.customer_id,o.supplier_id,o.number,o.paid_on,o.currency,o.rate,o.amount,o.base_amount,o.vat FROM opening_advances o WHERE o.company_id=$1 AND o.opening_id=$3 ORDER BY o.id`,
	`INSERT INTO opening_stock(opening_id,company_id,warehouse_id,product_id,lot,expiry,serials,quantity,value) SELECT $2,o.company_id,o.warehouse_id,o.product_id,o.lot,o.expiry,o.serials,o.quantity,o.value FROM opening_stock o WHERE o.company_id=$1 AND o.opening_id=$3 ORDER BY o.id`,
	`INSERT INTO opening_assets(opening_id,company_id,category_id,number,name,acquired_on,in_service_on,cost,residual,life_months,depreciated) SELECT $2,o.company_id,o.category_id,o.number,o.name,o.acquired_on,o.in_service_on,o.cost,o.residual,o.life_months,o.depreciated FROM opening_assets o WHERE o.company_id=$1 AND o.opening_id=$3 ORDER BY o.id`,
	`INSERT INTO opening_leave(opening_id,company_id,employee_id,leave_type_id,year,entitled,used) SELECT $2,o.company_id,o.employee_id,o.leave_type_id,o.year,o.entitled,o.used FROM opening_leave o WHERE o.company_id=$1 AND o.opening_id=$3 ORDER BY o.id`,
}

func goodDay(day time.Time) bool {
	return !day.IsZero() && day.AddDate(0, 0, 1).Day() == 1 && day.Before(shared.BusinessToday())
}

// Begin makes a draft for a day. After an opening that was undone it starts with the same rows.
func (s *Service) Begin(ctx context.Context, who Who, day time.Time) error {
	if !goodDay(day) {
		return ErrDay
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO company_openings(company_id,day,created_by,changed_by) VALUES($1,$2,$3,$3) RETURNING id`, who.CompanyID, day, who.UserID).Scan(&id); err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(id),0) FROM company_openings WHERE company_id=$1 AND status='UNDONE'`, who.CompanyID).Scan(&last); err != nil {
			return err
		}
		if last != 0 {
			for _, query := range again {
				if _, err := tx.Exec(ctx, query, who.CompanyID, id, last); err != nil {
					return err
				}
			}
		}
		return s.note(ctx, tx, who, id, "opening_balance.begin", map[string]any{"day": day.Format(time.DateOnly), "rows_of": last})
	})
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.ConstraintName == "company_openings_one" {
		return ErrThere
	}
	return err
}

func (s *Service) note(ctx context.Context, tx pgx.Tx, who Who, id int64, action string, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: action, Entity: "company_opening", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// change does something to the draft that somebody has looked at, and says who did.
func (s *Service) change(ctx context.Context, who Who, version int, action string, do func(tx pgx.Tx, o Opening) (map[string]any, error)) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		o, err := one(ctx, tx, lockedOpening, who.CompanyID)
		if err != nil {
			return err
		}
		if !o.Draft() {
			return ErrPosted
		}
		if o.Version != version {
			return ErrMeanwhile
		}
		meta, err := do(tx, o)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE company_openings SET version=version+1,changed_by=$3,changed_at=CLOCK_TIMESTAMP() WHERE id=$1 AND company_id=$2`, o.ID, who.CompanyID, who.UserID); err != nil {
			return err
		}
		return s.note(ctx, tx, who, o.ID, action, meta)
	})
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == "23505" {
		return errors.Join(ErrTwice, err)
	}
	return err
}

// SetDay moves the draft to another day.
func (s *Service) SetDay(ctx context.Context, who Who, version int, day time.Time) error {
	if !goodDay(day) {
		return ErrDay
	}
	return s.change(ctx, who, version, "opening_balance.day", func(tx pgx.Tx, o Opening) (map[string]any, error) {
		_, err := tx.Exec(ctx, `UPDATE company_openings SET day=$3 WHERE id=$1 AND company_id=$2`, o.ID, who.CompanyID, day)
		return map[string]any{"from": o.Day.Format(time.DateOnly), "to": day.Format(time.DateOnly)}, err
	})
}

// Wrong are rows that a part does not take. Nothing of the file is stored then.
type Wrong struct {
	Rows  []Row
	Count int
}

func (w *Wrong) Error() string { return fmt.Sprintf("opening: %d rows are wrong", w.Count) }

func wrongOf(rows []Row, count int) error {
	w := &Wrong{Count: count}
	for _, row := range rows {
		if len(row.Problems) > 0 && len(w.Rows) < 100 {
			w.Rows = append(w.Rows, row)
		}
	}
	return w
}

// Replace puts the rows of a file in the place of those that a part has, all of them or none.
func (s *Service) Replace(ctx context.Context, who Who, part Part, version int, rows []Row) error {
	return s.change(ctx, who, version, "opening_balance.file", func(tx pgx.Tx, o Opening) (map[string]any, error) {
		return map[string]any{"part": part.Key, "rows": len(rows)}, part.take(ctx, tx, who.CompanyID, o, rows)
	})
}

func (p Part) take(ctx context.Context, tx pgx.Tx, company int64, o Opening, rows []Row) error {
	count, err := p.examine(ctx, tx, company, o.Day, rows)
	if err != nil {
		return err
	}
	if count > 0 {
		return wrongOf(rows, count)
	}
	return p.replace(ctx, tx, company, o.ID, o.Day, rows)
}

// Put adds one row by hand, or replaces the one about the same record.
func (s *Service) Put(ctx context.Context, who Who, part Part, version int, row Row) error {
	return s.change(ctx, who, version, "opening_balance.row", func(tx pgx.Tx, o Opening) (map[string]any, error) {
		rows, err := part.stored(ctx, tx, who.CompanyID, o.ID)
		if err != nil {
			return nil, err
		}
		typed := []Row{row}
		if count, err := part.examine(ctx, tx, who.CompanyID, o.Day, typed); err != nil {
			return nil, err
		} else if count > 0 {
			return nil, wrongOf(typed, count)
		}
		kept := rows[:0]
		for _, old := range rows {
			same := true
			for _, key := range part.keys {
				same = same && old.Values[key] == row.Values[key]
			}
			if !same {
				kept = append(kept, old)
			}
		}
		if len(kept) >= Most {
			return nil, ErrFull
		}
		kept = append(kept, row)
		return map[string]any{"part": part.Key, "row": row.Values}, part.replace(ctx, tx, who.CompanyID, o.ID, o.Day, kept)
	})
}

// Remove takes one row out, or all of them for 0.
func (s *Service) Remove(ctx context.Context, who Who, part Part, version int, row int64) error {
	return s.change(ctx, who, version, "opening_balance.remove", func(tx pgx.Tx, o Opening) (map[string]any, error) {
		if row == 0 {
			_, err := tx.Exec(ctx, clearing[part.Key], who.CompanyID, o.ID)
			return map[string]any{"part": part.Key, "rows": "all"}, err
		}
		return map[string]any{"part": part.Key, "row": row}, shared.ChangedBy(tx.Exec(ctx, removing[part.Key], who.CompanyID, o.ID, row))
	})
}

// LetOne says whether whoever has changed a draft last may post it. That holds for drafts that are changed after it was
// switched on.
func (s *Service) LetOne(ctx context.Context, who Who, let bool) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `UPDATE companies SET opening_by_one_since=CASE WHEN $2 THEN CLOCK_TIMESTAMP() END WHERE id=$1 AND (opening_by_one_since IS NOT NULL)<>$2`, who.CompanyID, let)
		if err != nil || done.RowsAffected() == 0 {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: "opening_balance.by_one", Entity: "company", EntityID: strconv.FormatInt(who.CompanyID, 10), Meta: map[string]any{"one_person_may_post": let}})
	})
}

// MayPost says whether somebody may post the draft as it is.
func (o Opening) MayPost(user int64) bool {
	return o.ChangedBy != user || o.ByOneSince != nil && o.ChangedAt.After(*o.ByOneSince)
}

// State is what there is of a part.
type State struct {
	Part   Part
	Rows   int
	Wrong  int
	Errors []Row // the first of them
	Doubts []Row // rows that can be posted, and that somebody should look at
}

// Control is an account that a part has the details of. All three are debits less credits.
type Control struct {
	Code, Name               string
	Book, Detail, Difference string
}

// Agrees reports whether both say the same.
func (c Control) Agrees() bool { return c.Difference == "0.00" }

// Bank is an account of the ledger with the bank accounts on it.
type Bank struct {
	Code, Name, Accounts, Currency string
	Amount, Book, Rate             string
	Problem                        string
}

// Look is a draft with all that is wrong with it now.
type Look struct {
	Opening
	States        []State
	Controls      []Control
	Banks         []Bank
	Debit, Credit string
	Problems      []string
	Ready         bool
	accounts      accountsOf
}

// accountsOf are the accounts that the parts go to, 0 where none is chosen.
type accountsOf struct{ clearing, receivable, payable, stock, fromCustomers, toSuppliers, vatOut, vatIn int64 }

func accountsFor(ctx context.Context, db querier, company int64) (a accountsOf, err error) {
	repo := mappings.NewRepository(db)
	for _, one := range []struct {
		module, key string
		into        *int64
	}{{"OPENING", "opening.clearing", &a.clearing}, {"AR", "ar.invoice.ar", &a.receivable}, {"AP", "ap.invoice.ap", &a.payable}, {"AR", "ar.advance", &a.fromCustomers}, {"AP", "ap.advance", &a.toSuppliers}, {"AR", "ar.invoice.tax", &a.vatOut}, {"AP", "ap.invoice.tax_input", &a.vatIn}, {"INVENTORY", "inventory.adjustment.inventory", &a.stock}} {
		found, err := repo.Get(ctx, company, one.module, one.key)
		if errors.Is(err, acctshared.ErrMappingNotFound) {
			continue
		}
		if err != nil {
			return a, err
		}
		*one.into = found.AccountID
	}
	return a, nil
}

// details are the amounts of the parts by account, debits less credits: $1 company, $2 opening, $3 receivables,
// $4 payables, $5 stock, $6 advances of customers, $7 those to suppliers. Accounts of asset categories are among those that have to agree also if there is no asset.
const details = `detail AS (
		SELECT 'receivables' AS part,$3::bigint AS account_id,o.base_amount AS amount FROM opening_invoices o WHERE o.company_id=$1::bigint AND o.opening_id=$2::bigint AND o.side='ar'
		UNION ALL SELECT 'payables',$4::bigint,-o.base_amount FROM opening_invoices o WHERE o.company_id=$1::bigint AND o.opening_id=$2::bigint AND o.side='ap'
		UNION ALL SELECT 'customer_advances',$6::bigint,-o.base_amount FROM opening_advances o WHERE o.company_id=$1::bigint AND o.opening_id=$2::bigint AND o.side='ar'
		UNION ALL SELECT 'supplier_advances',$7::bigint,o.base_amount FROM opening_advances o WHERE o.company_id=$1::bigint AND o.opening_id=$2::bigint AND o.side='ap'
		UNION ALL SELECT 'stock',$5::bigint,o.value FROM opening_stock o WHERE o.company_id=$1::bigint AND o.opening_id=$2::bigint
		UNION ALL SELECT 'assets',c.asset_account_id,o.cost FROM opening_assets o JOIN fixed_asset_categories c ON c.id=o.category_id AND c.company_id=o.company_id WHERE o.company_id=$1::bigint AND o.opening_id=$2::bigint
		UNION ALL SELECT 'assets',c.accumulated_depreciation_account_id,-o.depreciated FROM opening_assets o JOIN fixed_asset_categories c ON c.id=o.category_id AND c.company_id=o.company_id WHERE o.company_id=$1::bigint AND o.opening_id=$2::bigint
	), controls AS (
		SELECT v.id FROM (VALUES ($3::bigint),($4::bigint),($5::bigint),($6::bigint),($7::bigint)) v(id) WHERE v.id<>0
		UNION SELECT c.asset_account_id FROM fixed_asset_categories c WHERE c.company_id=$1::bigint
		UNION SELECT c.accumulated_depreciation_account_id FROM fixed_asset_categories c WHERE c.company_id=$1::bigint
	), book AS (SELECT b.account_id,b.debit-b.credit AS amount FROM opening_accounts b WHERE b.company_id=$1::bigint AND b.opening_id=$2::bigint) `

// look examines an opening. Under the lock of its row, nothing of the draft changes any more.
func (s *Service) look(ctx context.Context, db querier, company int64, o Opening) (Look, error) {
	l := Look{Opening: o}
	refuse := func(indonesian, english string) { l.Problems = append(l.Problems, indonesian+" / "+english) }
	rows := 0
	for _, part := range parts {
		stored, err := part.stored(ctx, db, company, o.ID)
		if err != nil {
			return l, err
		}
		state := State{Part: part, Rows: len(stored)}
		if state.Wrong, err = part.examine(ctx, db, company, o.Day, stored); err != nil {
			return l, err
		}
		for _, row := range stored {
			if len(row.Problems) > 0 && len(state.Errors) < 20 {
				state.Errors = append(state.Errors, row)
			}
		}
		if state.Wrong > 0 {
			refuse(fmt.Sprintf("%d baris salah di bagian %s", state.Wrong, half(part.Name, 0)), fmt.Sprintf("%d rows are wrong in %s", state.Wrong, half(part.Name, 1)))
		}
		if part.doubt != "" {
			if state.Doubts, err = part.doubts(ctx, db, company, o); err != nil {
				return l, err
			}
		}
		rows += state.Rows
		l.States = append(l.States, state)
	}
	if rows == 0 {
		refuse("Belum ada isinya", "There is nothing in it yet")
	}
	if !goodDay(o.Day) {
		l.Problems = append(l.Problems, shared.UserMessage(ErrDay))
	}
	if _, err := periods.NewRepository(db).FindOpenPeriodByDate(ctx, company, o.Day); errors.Is(err, acctshared.ErrInvalidPeriod) {
		refuse("Tidak ada periode terbuka untuk hari itu", "There is no open period for that day")
	} else if err != nil {
		return l, err
	}
	var before int
	if err := db.QueryRow(ctx, `SELECT COUNT(*) FROM journal_entries e WHERE e.company_id=$1 AND e.date<=$2 AND e.status='POSTED' AND e.source_module NOT LIKE 'OPENING.%'`, company, o.Day).Scan(&before); err != nil {
		return l, err
	}
	if before > 0 {
		refuse(fmt.Sprintf("Ada %d jurnal pada atau sebelum hari itu, yang juga ada di saldo awal", before), fmt.Sprintf("There are %d entries on or before that day, which the opening balances have as well", before))
	}
	if err := db.QueryRow(ctx, `SELECT COALESCE(SUM(debit),0)::text,COALESCE(SUM(credit),0)::text FROM opening_accounts WHERE company_id=$1 AND opening_id=$2`, company, o.ID).Scan(&l.Debit, &l.Credit); err != nil {
		return l, err
	}
	if l.Debit != l.Credit {
		refuse("Neraca saldo tidak seimbang", "The trial balance does not balance")
	}
	if err := l.compare(ctx, db, company, refuse); err != nil {
		return l, err
	}
	if err := l.banks(ctx, db, company, refuse); err != nil {
		return l, err
	}
	l.Ready = len(l.Problems) == 0
	return l, nil
}

func (l *Look) compare(ctx context.Context, db querier, company int64, refuse func(indonesian, english string)) (err error) {
	if l.accounts, err = accountsFor(ctx, db, company); err != nil {
		return err
	}
	a := l.accounts
	if a.clearing == 0 {
		refuse("Pilih akun saldo awal di pemetaan akun", "Choose the account for opening balances in the account mappings")
	}
	for _, state := range l.States {
		if missing := map[string]int64{"receivables": a.receivable, "payables": a.payable, "stock": a.stock, "customer_advances": a.fromCustomers, "supplier_advances": a.toSuppliers}; state.Rows > 0 {
			if account, goes := missing[state.Part.Key]; goes && account == 0 {
				refuse("Pilih akun untuk "+half(state.Part.Name, 0)+" di pemetaan akun", "Choose the account for "+half(state.Part.Name, 1)+" in the account mappings")
			}
		}
	}
	if a.fromCustomers != 0 && a.fromCustomers == a.receivable || a.toSuppliers != 0 && a.toSuppliers == a.payable {
		refuse("Uang muka perlu akun tersendiri, bukan akun piutang atau utang", "Advances need an account of their own, not that of receivables or payables")
	}
	var taxed bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM opening_advances o WHERE o.company_id=$1 AND o.opening_id=$2 AND o.vat>0 AND CASE o.side WHEN 'ar' THEN $3::bigint ELSE $4::bigint END=0)`, company, l.ID, a.vatOut, a.vatIn).Scan(&taxed); err != nil {
		return err
	}
	if taxed {
		refuse("Pilih akun PPN di pemetaan akun, untuk uang muka dengan PPN", "Choose the account for VAT in the account mappings, for advances with VAT")
	}
	var used bool
	if err := db.QueryRow(ctx, `WITH `+details+`SELECT EXISTS (SELECT 1 FROM book WHERE account_id=$8::bigint AND amount<>0) OR EXISTS (SELECT 1 FROM controls WHERE id=$8::bigint)`, company, l.ID, a.receivable, a.payable, a.stock, a.fromCustomers, a.toSuppliers, a.clearing).Scan(&used); err != nil {
		return err
	}
	if used {
		refuse("Akun saldo awal tidak boleh bersaldo atau dipakai untuk hal lain", "The account for opening balances cannot have a balance or be used for something else")
	}
	rows, err := db.Query(ctx, `WITH `+details+`SELECT a.code,a.name,COALESCE(b.amount,0)::numeric(18,2)::text,COALESCE(d.amount,0)::numeric(18,2)::text,(COALESCE(b.amount,0)-COALESCE(d.amount,0))::numeric(18,2)::text
		FROM controls c JOIN accounts a ON a.id=c.id LEFT JOIN book b ON b.account_id=c.id LEFT JOIN (SELECT x.account_id,SUM(x.amount) AS amount FROM detail x GROUP BY 1) d ON d.account_id=c.id
		WHERE COALESCE(b.amount,0)<>0 OR COALESCE(d.amount,0)<>0 ORDER BY a.code,a.id`, company, l.ID, a.receivable, a.payable, a.stock, a.fromCustomers, a.toSuppliers)
	if err != nil {
		return err
	}
	if l.Controls, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Control]); err != nil {
		return err
	}
	for _, c := range l.Controls {
		if !c.Agrees() {
			refuse(fmt.Sprintf("Akun %s: neraca saldo dan rinciannya berbeda", c.Code), fmt.Sprintf("Account %s: the trial balance and its details differ", c.Code))
		}
	}
	return nil
}

func (l *Look) banks(ctx context.Context, db querier, company int64, refuse func(indonesian, english string)) error {
	rows, err := db.Query(ctx, `SELECT a.code,a.name,STRING_AGG(b.name||' · '||b.account_number,', ' ORDER BY b.id),CASE WHEN COUNT(DISTINCT b.currency)=1 THEN MIN(b.currency) ELSE '' END,
			COALESCE(SUM(o.amount),0)::numeric(18,2)::text,COALESCE(MAX(t.debit-t.credit),0)::numeric(18,2)::text,
			CASE WHEN COUNT(DISTINCT b.currency)=1 AND MIN(b.currency)<>MIN(m.base_currency) AND SUM(o.amount)<>0 THEN ROUND(MAX(t.debit-t.credit)/SUM(o.amount),4)::text ELSE '' END,
			CASE WHEN BOOL_OR(o.id IS NULL AND b.initial_balance<>0) THEN 'KEPT'
				WHEN COUNT(DISTINCT b.currency)=1 AND MIN(b.currency)=MIN(m.base_currency) THEN CASE WHEN COALESCE(SUM(o.amount),0)<>COALESCE(MAX(t.debit-t.credit),0) THEN 'DIFFERS' ELSE '' END
				WHEN COUNT(DISTINCT b.currency)=1 AND SIGN(COALESCE(SUM(o.amount),0))<>SIGN(COALESCE(MAX(t.debit-t.credit),0)) THEN 'WORTH' ELSE '' END
		FROM bank_accounts b JOIN companies m ON m.id=b.company_id JOIN accounts a ON a.id=b.gl_account_id LEFT JOIN opening_banks o ON o.bank_account_id=b.id AND o.company_id=b.company_id AND o.opening_id=$2
		LEFT JOIN opening_accounts t ON t.account_id=b.gl_account_id AND t.company_id=b.company_id AND t.opening_id=$2
		WHERE b.company_id=$1 GROUP BY a.id HAVING BOOL_OR(o.id IS NOT NULL OR t.id IS NOT NULL OR b.initial_balance<>0) ORDER BY a.code,a.id`, company, l.ID)
	if err != nil {
		return err
	}
	if l.Banks, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Bank]); err != nil {
		return err
	}
	for i, b := range l.Banks {
		switch b.Problem {
		case "KEPT":
			l.Banks[i].Problem = "Ada rekening bersaldo awal yang tidak ada di bagian ini / An account with an opening balance is not in this part"
		case "DIFFERS":
			l.Banks[i].Problem = "Berbeda dari neraca saldo / Differs from the trial balance"
		case "WORTH":
			l.Banks[i].Problem = "Neraca saldo tidak punya nilainya, atau sebaliknya / The trial balance does not have its worth, or the other way round"
		default:
			continue
		}
		refuse(fmt.Sprintf("Akun %s: lihat rekening bank", b.Code), fmt.Sprintf("Account %s: see the bank accounts", b.Code))
	}
	return nil
}

// Look examines the draft of a company, or what it has posted, of which only the parts are counted.
func (s *Service) Look(ctx context.Context, company int64) (Look, error) {
	o, err := s.Current(ctx, company)
	if err != nil {
		return Look{}, err
	}
	if o.Draft() {
		return s.look(ctx, s.pool, company, o)
	}
	l := Look{Opening: o}
	for _, part := range parts {
		rows, err := part.stored(ctx, s.pool, company, o.ID)
		if err != nil {
			return l, err
		}
		l.States = append(l.States, State{Part: part, Rows: len(rows)})
	}
	return l, nil
}

// Rows are those of a part of an opening.
func (s *Service) Rows(ctx context.Context, company int64, o Opening, part Part) ([]Row, error) {
	rows, err := part.stored(ctx, s.pool, company, o.ID)
	if err == nil && o.Draft() {
		_, err = part.examine(ctx, s.pool, company, o.Day, rows)
	}
	return rows, err
}

var zero = fx.Decimal{}

// half is the Indonesian (0) or the English (1) half of a name.
func half(name string, which int) string {
	indonesian, english, two := strings.Cut(name, " / ")
	if which == 0 || !two {
		return indonesian
	}
	return english
}
