package prices

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Lists writes the price lists of companies.
type Lists struct {
	pool    *pgxpool.Pool
	reading chan struct{} // one file at a time: a large one takes memory
}

// NewLists returns a store.
func NewLists(pool *pgxpool.Pool) *Lists { return &Lists{pool: pool, reading: make(chan struct{}, 1)} }

// List is a price list.
type List struct {
	ID             int64
	Name, Currency string
	Default        bool
	Customers      int64 // that have it themselves
	Groups         int64
	Now            *time.Time // since when the validity of today counts
}

// Period is a validity of a list. As a draft it changes nothing yet.
type Period struct {
	ID         int64
	From       time.Time
	To         *time.Time
	Released   *time.Time
	ReleasedBy string
	Lines      int64
	InForce    bool // today
	Future     bool
}

// Priced is a line of a validity.
type Priced struct {
	ID        int64
	SKU, Name string
	Unit      string
	From      string // quantity
	Price     string
}

func said(indonesian, english string) error {
	return shared.NewValidationError("", indonesian+" / "+english)
}

var (
	errReleased = said("Masa berlaku ini sudah dirilis dan tidak berubah lagi; buat masa berlaku baru", "This validity was released and does not change any more; make a new one")
	errDraft    = said("Masa berlaku ini belum dirilis", "This validity was not released yet")
	errNameUsed = said("Nama ini sudah dipakai", "The name is in use")
)

func named(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 120 {
		return "", said("Isi nama, paling banyak 120 huruf", "Enter a name of at most 120 letters")
	}
	return name, nil
}

func taken(err error) error {
	var problem *pgconn.PgError
	if errors.As(err, &problem) && problem.Code == "23505" {
		return errNameUsed
	}
	return err
}

func audit(ctx context.Context, tx pgx.Tx, companyID, actorID int64, action, entity string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

const listColumns = `SELECT l.id,l.name,l.currency,l.is_default,(SELECT COUNT(*) FROM customers c WHERE c.price_list_id=l.id AND c.company_id=l.company_id),(SELECT COUNT(*) FROM customer_groups g WHERE g.price_list_id=l.id AND g.company_id=l.company_id),
	(SELECT MAX(p.valid_from) FROM price_list_periods p WHERE p.price_list_id=l.id AND p.company_id=l.company_id AND p.released_at IS NOT NULL AND p.valid_from<=$2 AND (p.valid_to IS NULL OR p.valid_to>=$2))
	FROM price_lists l WHERE l.company_id=$1`

func today() string { return shared.BusinessToday().Format(time.DateOnly) }

// All are the lists of a company.
func (s *Lists) All(ctx context.Context, companyID int64) ([]List, error) {
	rows, err := s.pool.Query(ctx, listColumns+` ORDER BY l.is_default DESC,LOWER(l.name)`, companyID, today())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[List])
}

// Get returns a list.
func (s *Lists) Get(ctx context.Context, companyID, id int64) (List, error) {
	rows, err := s.pool.Query(ctx, listColumns+` AND l.id=$3`, companyID, today(), id)
	if err != nil {
		return List{}, err
	}
	list, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[List])
	if errors.Is(err, pgx.ErrNoRows) {
		err = shared.ErrNotFound
	}
	return list, err
}

// Create makes a list with a first validity to fill in.
func (s *Lists) Create(ctx context.Context, companyID, actorID int64, name, currency string, from time.Time) (id, period int64, err error) {
	if name, err = named(name); err != nil {
		return 0, 0, err
	}
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if len(currency) != 3 || strings.Trim(currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return 0, 0, said("Mata uang memiliki tiga huruf, seperti IDR", "A currency has three letters, such as IDR")
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO price_lists(company_id,name,currency,created_by) VALUES($1,$2,$3,$4) RETURNING id`, companyID, name, currency, actorID).Scan(&id); err != nil {
			return taken(err)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO price_list_periods(company_id,price_list_id,valid_from,created_by) VALUES($1,$2,$3,$4) RETURNING id`, companyID, id, from, actorID).Scan(&period); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.created", "price_list", id, map[string]any{"name": name, "currency": currency})
	})
	return id, period, err
}

// Change renames a list and makes it the one for everybody, or no longer. There is one.
func (s *Lists) Change(ctx context.Context, companyID, actorID, id int64, name string, everybody bool) error {
	name, err := named(name)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One at a time in a company, or two would both become the one for everybody.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM price_lists WHERE company_id=$1 ORDER BY id FOR UPDATE`, companyID); err != nil {
			return err
		}
		var before string
		var was bool
		err := tx.QueryRow(ctx, `SELECT name,is_default FROM price_lists WHERE id=$1 AND company_id=$2`, id, companyID).Scan(&before, &was)
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrNotFound
		}
		if err != nil || before == name && was == everybody {
			return err
		}
		if everybody {
			if _, err := tx.Exec(ctx, `UPDATE price_lists SET is_default=FALSE WHERE company_id=$1 AND is_default AND id<>$2`, companyID, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE price_lists SET name=$3,is_default=$4 WHERE id=$1 AND company_id=$2`, id, companyID, name, everybody); err != nil {
			return taken(err)
		}
		return audit(ctx, tx, companyID, actorID, "price_list.changed", "price_list", id, map[string]any{"name": name, "was": before, "for_everybody": everybody, "for_everybody_before": was})
	})
}

const periodColumns = `SELECT p.id,p.valid_from,p.valid_to,p.released_at,COALESCE(NULLIF(u.name,''),u.email,''),(SELECT COUNT(*) FROM price_list_lines l WHERE l.period_id=p.id AND l.company_id=p.company_id),
	p.released_at IS NOT NULL AND p.id=(SELECT n.id FROM price_list_periods n WHERE n.price_list_id=p.price_list_id AND n.company_id=p.company_id AND n.released_at IS NOT NULL AND n.valid_from<=$3 AND (n.valid_to IS NULL OR n.valid_to>=$3) ORDER BY n.valid_from DESC,n.released_at DESC,n.id DESC LIMIT 1),
	p.valid_from>$3 FROM price_list_periods p LEFT JOIN users u ON u.id=p.released_by WHERE p.company_id=$1 AND p.price_list_id=$2`

// Periods are the validities of a list, the newest first.
func (s *Lists) Periods(ctx context.Context, companyID, list int64) ([]Period, error) {
	rows, err := s.pool.Query(ctx, periodColumns+` ORDER BY p.valid_from DESC,p.released_at DESC NULLS FIRST,p.id DESC`, companyID, list, today())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Period])
}

// PageSize is how many prices a page shows.
const PageSize = 100

// Period returns a validity of a list with a page of its lines, from zero on, of products whose code or name has a text.
// Matching says how many lines there are of those.
func (s *Lists) Period(ctx context.Context, companyID, list, id int64, search string, page int) (period Period, lines []Priced, matching int, err error) {
	rows, err := s.pool.Query(ctx, periodColumns+` AND p.id=$4`, companyID, list, today(), id)
	if err != nil {
		return Period{}, nil, 0, err
	}
	period, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Period])
	if errors.Is(err, pgx.ErrNoRows) {
		return period, nil, 0, shared.ErrNotFound
	}
	if err != nil {
		return period, nil, 0, err
	}
	const found = ` FROM price_list_lines l JOIN products p ON p.id=l.product_id LEFT JOIN product_units x ON x.id=l.product_unit_id LEFT JOIN units u ON u.id=COALESCE(x.unit_id,p.unit_id) WHERE l.company_id=$1 AND l.period_id=$2 AND ($3='' OR POSITION(LOWER($3) IN LOWER(p.sku||' '||p.name))>0)`
	if err = s.pool.QueryRow(ctx, `SELECT COUNT(*)`+found, companyID, id, search).Scan(&matching); err != nil {
		return period, nil, 0, err
	}
	rows, err = s.pool.Query(ctx, `SELECT l.id,p.sku,p.name,COALESCE(u.code,''),TRIM_SCALE(l.min_quantity)::text,l.price::text`+found+` ORDER BY p.sku,l.product_id,x.num::numeric/x.den NULLS FIRST,l.min_quantity LIMIT $4 OFFSET $5`, companyID, id, search, PageSize, page*PageSize)
	if err != nil {
		return period, nil, 0, err
	}
	lines, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Priced])
	return period, lines, matching, err
}

// inPeriod runs do with the list and a validity of it locked, in this order.
func (s *Lists) inPeriod(ctx context.Context, companyID, list, id int64, draft bool, do func(tx pgx.Tx, p Period) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM price_lists WHERE id=$1 AND company_id=$2 FOR UPDATE`, list, companyID); err != nil {
			return err
		}
		var p Period
		err := tx.QueryRow(ctx, `SELECT id,valid_from,valid_to,released_at,valid_from>$4 FROM price_list_periods WHERE id=$1 AND price_list_id=$2 AND company_id=$3 FOR UPDATE`, id, list, companyID, today()).Scan(&p.ID, &p.From, &p.To, &p.Released, &p.Future)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return shared.ErrNotFound
		case err != nil:
			return err
		case draft && p.Released != nil:
			return errReleased
		case !draft && p.Released == nil:
			return errDraft
		}
		return do(tx, p)
	})
}

func checkDays(from time.Time, to *time.Time) error {
	if to != nil && to.Before(from) {
		return said("Hari terakhir berlaku sebelum hari pertama", "The last day is before the first")
	}
	return nil
}

// AddPeriod begins a validity with the lines of the one that is in force, or of the newest.
func (s *Lists) AddPeriod(ctx context.Context, companyID, actorID, list int64, from time.Time, to *time.Time) (id int64, err error) {
	if err := checkDays(from, to); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id FROM price_lists WHERE id=$1 AND company_id=$2 FOR UPDATE`, list, companyID).Scan(new(int64))
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO price_list_periods(company_id,price_list_id,valid_from,valid_to,created_by) VALUES($1,$2,$3,$4,$5) RETURNING id`, companyID, list, from, to, actorID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO price_list_lines(company_id,period_id,product_id,product_unit_id,min_quantity,price) SELECT $1,$2,l.product_id,l.product_unit_id,l.min_quantity,l.price FROM price_list_lines l
			WHERE l.company_id=$1 AND l.period_id=(SELECT p.id FROM price_list_periods p WHERE p.price_list_id=$3 AND p.company_id=$1 AND p.released_at IS NOT NULL
				ORDER BY p.valid_from<=$4 AND (p.valid_to IS NULL OR p.valid_to>=$4) DESC,p.valid_from DESC,p.released_at DESC,p.id DESC LIMIT 1)`, companyID, id, list, today()); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.validity_added", "price_list", list, map[string]any{"validity_id": id, "from": from.Format(time.DateOnly), "to": day(to)})
	})
	return id, err
}

func day(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.DateOnly)
}

// SetDays changes from when to when a draft counts.
func (s *Lists) SetDays(ctx context.Context, companyID, actorID, list, id int64, from time.Time, to *time.Time) error {
	if err := checkDays(from, to); err != nil {
		return err
	}
	return s.inPeriod(ctx, companyID, list, id, true, func(tx pgx.Tx, p Period) error {
		if _, err := tx.Exec(ctx, `UPDATE price_list_periods SET valid_from=$2,valid_to=$3 WHERE id=$1 AND company_id=$4`, id, from, to, companyID); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.validity_changed", "price_list", list, map[string]any{"validity_id": id, "from": from.Format(time.DateOnly), "to": day(to), "from_before": p.From.Format(time.DateOnly), "to_before": day(p.To)})
	})
}

// SetPrice writes a line of a draft, over the one with the same quantity. Both are for the unit.
func (s *Lists) SetPrice(ctx context.Context, companyID, actorID, list, id, product int64, unit units.Unit, quantity, price float64) error {
	if quantity < 0 || quantity > 9999999999 || price < 0.005 || price > 999999999999 {
		return said("Isi harga di atas nol, dan jumlah nol atau lebih", "Enter a price above zero, and a quantity of zero or more")
	}
	return s.inPeriod(ctx, companyID, list, id, true, func(tx pgx.Tx, _ Period) error {
		var line int64
		var sku string
		err := tx.QueryRow(ctx, `INSERT INTO price_list_lines(company_id,period_id,product_id,min_quantity,price,product_unit_id) SELECT $1,$2,p.id,$4::float8::numeric,$5::float8::numeric,NULLIF($6::bigint,0) FROM products p WHERE p.id=$3 AND (p.company_id=$1 OR p.company_id IS NULL)
			ON CONFLICT ON CONSTRAINT price_list_lines_once DO UPDATE SET price=EXCLUDED.price RETURNING id,(SELECT sku FROM products WHERE id=$3)`, companyID, id, product, quantity, price, unit.ID).Scan(&line, &sku)
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.price_set", "price_list", list, map[string]any{"validity_id": id, "product": sku, "unit": unit.Name, "quantity": quantity, "price": price})
	})
}

// RemovePrice takes a line out of a draft.
func (s *Lists) RemovePrice(ctx context.Context, companyID, actorID, list, id, line int64) error {
	return s.inPeriod(ctx, companyID, list, id, true, func(tx pgx.Tx, _ Period) error {
		var sku, unit, quantity, price string
		err := tx.QueryRow(ctx, `DELETE FROM price_list_lines l USING products p WHERE l.id=$1 AND l.period_id=$2 AND l.company_id=$3 AND p.id=l.product_id RETURNING p.sku,COALESCE((SELECT u.code FROM product_units x JOIN units u ON u.id=x.unit_id WHERE x.id=l.product_unit_id),''),TRIM_SCALE(l.min_quantity)::text,l.price::text`, line, id, companyID).Scan(&sku, &unit, &quantity, &price)
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.price_removed", "price_list", list, map[string]any{"validity_id": id, "product": sku, "unit": unit, "quantity": quantity, "price": price})
	})
}

// Release puts a draft in force from its first day on. Where the list has had prices before, that is today at the
// earliest: what held yesterday stays what it was.
func (s *Lists) Release(ctx context.Context, companyID, actorID, list, id int64) error {
	return s.inPeriod(ctx, companyID, list, id, true, func(tx pgx.Tx, p Period) error {
		var lines int64
		var had bool
		if err := tx.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM price_list_lines WHERE period_id=$1 AND company_id=$3),EXISTS (SELECT 1 FROM price_list_periods WHERE price_list_id=$2 AND company_id=$3 AND released_at IS NOT NULL)`, id, list, companyID).Scan(&lines, &had); err != nil {
			return err
		}
		if lines == 0 {
			return said("Belum ada harga di sini", "There are no prices here yet")
		}
		if had && p.From.Format(time.DateOnly) < today() {
			return said("Daftar ini sudah memiliki harga; yang baru berlaku mulai hari ini atau nanti", "The list has had prices; new ones begin today or later")
		}
		if _, err := tx.Exec(ctx, `UPDATE price_list_periods SET released_at=CLOCK_TIMESTAMP(),released_by=$2 WHERE id=$1 AND company_id=$3`, id, actorID, companyID); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.released", "price_list", list, map[string]any{"validity_id": id, "from": p.From.Format(time.DateOnly), "to": day(p.To), "prices": lines})
	})
}

// End gives a validity that was released an earlier last day, today or later. One that has not begun can be withdrawn
// instead, and becomes a draft, if no document has used it.
func (s *Lists) End(ctx context.Context, companyID, actorID, list, id int64, last time.Time) error {
	return s.inPeriod(ctx, companyID, list, id, false, func(tx pgx.Tx, p Period) error {
		if last.Format(time.DateOnly) < today() || last.Before(p.From) || p.To != nil && last.After(*p.To) {
			return said("Hari terakhirnya hari ini atau nanti, dan tidak sesudah yang sudah ditentukan", "The last day is today or later, and not after the one that was set")
		}
		if _, err := tx.Exec(ctx, `UPDATE price_list_periods SET valid_to=$2 WHERE id=$1 AND company_id=$3`, id, last, companyID); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.ended", "price_list", list, map[string]any{"validity_id": id, "to": last.Format(time.DateOnly), "to_before": day(p.To)})
	})
}

// Withdraw takes back a release before its first day.
func (s *Lists) Withdraw(ctx context.Context, companyID, actorID, list, id int64) error {
	return s.inPeriod(ctx, companyID, list, id, false, func(tx pgx.Tx, p Period) error {
		if !p.Future {
			return said("Harga ini sudah berlaku; akhiri saja, atau rilis masa berlaku baru", "These prices are in force already; end them, or release a new validity")
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM quotation_lines WHERE price_list_period_id=$1) OR EXISTS (SELECT 1 FROM sales_order_lines WHERE price_list_period_id=$1)`, id).Scan(&used); err != nil {
			return err
		}
		if used {
			return said("Sudah ada penawaran atau pesanan dengan harga ini; rilis masa berlaku baru", "A quotation or an order has these prices already; release a new validity")
		}
		if _, err := tx.Exec(ctx, `UPDATE price_list_periods SET released_at=NULL,released_by=NULL WHERE id=$1 AND company_id=$2`, id, companyID); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.withdrawn", "price_list", list, map[string]any{"validity_id": id})
	})
}

// RemoveDraft drops a validity that was never released.
func (s *Lists) RemoveDraft(ctx context.Context, companyID, actorID, list, id int64) error {
	return s.inPeriod(ctx, companyID, list, id, true, func(tx pgx.Tx, p Period) error {
		if _, err := tx.Exec(ctx, `DELETE FROM price_list_lines WHERE period_id=$1 AND company_id=$2`, id, companyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM price_list_periods WHERE id=$1 AND company_id=$2`, id, companyID); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.draft_removed", "price_list", list, map[string]any{"validity_id": id, "from": p.From.Format(time.DateOnly)})
	})
}

// Customers are the active customers of a company with the list or the group that they have now.
func (s *Lists) Customers(ctx context.Context, companyID int64) (all []Member, err error) {
	rows, err := s.pool.Query(ctx, `SELECT c.id,c.code||' · '||c.name,COALESCE(c.price_list_id,0),COALESCE(l.name,''),COALESCE(c.customer_group_id,0),COALESCE(g.name,'') FROM customers c LEFT JOIN price_lists l ON l.id=c.price_list_id LEFT JOIN customer_groups g ON g.id=c.customer_group_id
		WHERE c.company_id=$1 AND (c.is_active OR c.price_list_id IS NOT NULL OR c.customer_group_id IS NOT NULL) ORDER BY c.name,c.id`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Member])
}

// Member is a customer with their list and group; zero is none.
type Member struct {
	ID      int64
	Name    string
	ListID  int64
	List    string
	GroupID int64
	Group   string
}

// OfCustomer says which list and group a customer has.
func (s *Lists) OfCustomer(ctx context.Context, companyID, customer int64) (list, group string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT COALESCE(l.name,''),COALESCE(g.name,'') FROM customers c LEFT JOIN price_lists l ON l.id=c.price_list_id LEFT JOIN customer_groups g ON g.id=c.customer_group_id WHERE c.id=$1 AND c.company_id=$2`, customer, companyID).Scan(&list, &group)
	return list, group, err
}

// Give puts a customer on a list, or takes them off that one.
func (s *Lists) Give(ctx context.Context, companyID, actorID, list, customer int64, on bool) error {
	return s.assign(ctx, companyID, actorID, customer, list, on, "customer.price_list", `SELECT name FROM price_lists WHERE id=$1 AND company_id=$2`,
		`SELECT COALESCE(l.name,'') FROM customers c LEFT JOIN price_lists l ON l.id=c.price_list_id WHERE c.id=$1 AND c.company_id=$2 AND ($3 OR c.price_list_id=$4) FOR UPDATE OF c`,
		`UPDATE customers SET price_list_id=$3,updated_at=NOW() WHERE id=$1 AND company_id=$2`)
}

// Join puts a customer into a group, or takes them out of that one.
func (s *Lists) Join(ctx context.Context, companyID, actorID, group, customer int64, on bool) error {
	return s.assign(ctx, companyID, actorID, customer, group, on, "customer.group", `SELECT name FROM customer_groups WHERE id=$1 AND company_id=$2`,
		`SELECT COALESCE(g.name,'') FROM customers c LEFT JOIN customer_groups g ON g.id=c.customer_group_id WHERE c.id=$1 AND c.company_id=$2 AND ($3 OR c.customer_group_id=$4) FOR UPDATE OF c`,
		`UPDATE customers SET customer_group_id=$3,updated_at=NOW() WHERE id=$1 AND company_id=$2`)
}

func (s *Lists) assign(ctx context.Context, companyID, actorID, customer, to int64, on bool, action, find, has, set string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var name, before string
		err := tx.QueryRow(ctx, find, to, companyID).Scan(&name)
		if err == nil {
			err = tx.QueryRow(ctx, has, customer, companyID, on, to).Scan(&before)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrNotFound
		}
		if err != nil {
			return err
		}
		target := &to
		if !on {
			target, name = nil, ""
		}
		if _, err := tx.Exec(ctx, set, customer, companyID, target); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, action, "customer", customer, map[string]any{"now": name, "before": before})
	})
}

// Group is a group of customers.
type Group struct {
	ID        int64
	Name      string
	ListID    int64
	List      string
	Currency  string
	Customers int64
}

const groupColumns = `SELECT g.id,g.name,COALESCE(g.price_list_id,0),COALESCE(l.name,''),COALESCE(l.currency,''),(SELECT COUNT(*) FROM customers c WHERE c.customer_group_id=g.id AND c.company_id=g.company_id) FROM customer_groups g LEFT JOIN price_lists l ON l.id=g.price_list_id WHERE g.company_id=$1`

// Groups are those of a company.
func (s *Lists) Groups(ctx context.Context, companyID int64) ([]Group, error) {
	rows, err := s.pool.Query(ctx, groupColumns+` ORDER BY LOWER(g.name)`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Group])
}

// Group returns one.
func (s *Lists) Group(ctx context.Context, companyID, id int64) (Group, error) {
	rows, err := s.pool.Query(ctx, groupColumns+` AND g.id=$2`, companyID, id)
	if err != nil {
		return Group{}, err
	}
	group, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Group])
	if errors.Is(err, pgx.ErrNoRows) {
		err = shared.ErrNotFound
	}
	return group, err
}

// SaveGroup makes a group, or changes its name and its list. No list is zero.
func (s *Lists) SaveGroup(ctx context.Context, companyID, actorID, id int64, name string, list int64) (int64, error) {
	name, err := named(name)
	if err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var given *int64
		if list != 0 {
			err := tx.QueryRow(ctx, `SELECT id FROM price_lists WHERE id=$1 AND company_id=$2`, list, companyID).Scan(&given)
			if errors.Is(err, pgx.ErrNoRows) {
				return shared.ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		meta := map[string]any{"name": name, "price_list_id": list}
		if id == 0 {
			if err := tx.QueryRow(ctx, `INSERT INTO customer_groups(company_id,name,price_list_id,created_by) VALUES($1,$2,$3,$4) RETURNING id`, companyID, name, given, actorID).Scan(&id); err != nil {
				return taken(err)
			}
			return audit(ctx, tx, companyID, actorID, "customer_group.created", "customer_group", id, meta)
		}
		var before string
		var was int64
		err := tx.QueryRow(ctx, `SELECT name,COALESCE(price_list_id,0) FROM customer_groups WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, companyID).Scan(&before, &was)
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE customer_groups SET name=$3,price_list_id=$4 WHERE id=$1 AND company_id=$2`, id, companyID, name, given); err != nil {
			return taken(err)
		}
		meta["name_before"], meta["price_list_id_before"] = before, was
		return audit(ctx, tx, companyID, actorID, "customer_group.changed", "customer_group", id, meta)
	})
	if err != nil {
		return 0, fmt.Errorf("customer group: %w", err)
	}
	return id, nil
}
