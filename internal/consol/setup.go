package consol

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Setup keeps groups, their members and accounts, and the rates of a month. A group is for those who may do this in all
// of its companies, enabled or not, while they work in one of them.
type Setup struct{ pool *pgxpool.Pool }

func NewSetup(pool *pgxpool.Pool) *Setup { return &Setup{pool: pool} }

// Editor is who changes something, with the companies in which they may.
type Editor struct {
	UserID, CompanyID int64
	Companies         []int64
}

// GroupSummary is a group in the list.
type GroupSummary struct {
	ID       int64
	Name     string
	Currency string
	Members  string
	Accounts int64
}

// GroupMember is a company of the user, in the group or not.
type GroupMember struct {
	CompanyID      int64
	Name, Currency string
	Enabled        bool
	Unmapped       int64 // accounts of the company that no group account takes in
}

// GroupAccount is an account of the statements of a group.
type GroupAccount struct {
	ID               int64
	Code, Name, Type string
	Mapped           int64
}

// GroupSetup is all about a group.
type GroupSetup struct {
	ID             int64
	Name, Currency string
	Members        []GroupMember
	Accounts       []GroupAccount
}

// LocalAccount is an account of a member, with the code of the group account that takes it in, or nothing.
type LocalAccount struct {
	ID               int64
	Code, Name, Type string
	GroupCode        string
}

// AccountTypes are in the order of a chart of accounts.
var AccountTypes = []string{"ASSET", "LIABILITY", "EQUITY", "REVENUE", "EXPENSE"}

func refuse(message string) error { return shared.NewValidationError("", message) }

// Groups lists those of the active company that are for the user.
func (s *Setup) Groups(ctx context.Context, by Editor) ([]GroupSummary, error) {
	rows, err := s.pool.Query(ctx, `SELECT g.id,g.name,g.reporting_currency,STRING_AGG(c.name,', ' ORDER BY c.name) FILTER (WHERE m.enabled),(SELECT COUNT(*) FROM consol_group_accounts a WHERE a.group_id=g.id)
		FROM consol_groups g JOIN consol_members m ON m.group_id=g.id JOIN companies c ON c.id=m.company_id GROUP BY g.id HAVING BOOL_AND(m.company_id=ANY($1)) AND BOOL_OR(m.company_id=$2) ORDER BY g.name`, by.Companies, by.CompanyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[GroupSummary])
}

// Companies lists those from which the user may make a group.
func (s *Setup) Companies(ctx context.Context, by Editor) ([]GroupMember, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,name,base_currency::text,id=$2,0::bigint FROM companies WHERE id=ANY($1) ORDER BY name`, by.Companies, by.CompanyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[GroupMember])
}

// open finds a group that is for the user, and holds it until the end of the transaction.
func open(ctx context.Context, tx pgx.Tx, by Editor, id int64) error {
	var theirs bool
	if err := tx.QueryRow(ctx, `SELECT 1=1 FROM consol_groups WHERE id=$1 FOR NO KEY UPDATE`, id).Scan(&theirs); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrGroupNotFound
		}
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(BOOL_AND(company_id=ANY($2)) AND BOOL_OR(company_id=$3),FALSE) FROM consol_members WHERE group_id=$1`, id, by.Companies, by.CompanyID).Scan(&theirs); err != nil {
		return err
	}
	if !theirs {
		return ErrGroupNotFound
	}
	return nil
}

// change runs a change of a group and writes down who made it.
func (s *Setup) change(ctx context.Context, by Editor, id int64, action string, what func(tx pgx.Tx) (map[string]any, error)) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := open(ctx, tx, by, id); err != nil {
			return err
		}
		meta, err := what(tx)
		if err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: action, Entity: "consol_group", EntityID: fmt.Sprint(id), Meta: meta})
	})
}

// Group reads everything about a group.
func (s *Setup) Group(ctx context.Context, by Editor, id int64) (g GroupSetup, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := open(ctx, tx, by, id); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT id,name,reporting_currency FROM consol_groups WHERE id=$1`, id).Scan(&g.ID, &g.Name, &g.Currency); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.id,c.name,c.base_currency::text,COALESCE(m.enabled,FALSE),(SELECT COUNT(*) FROM accounts a WHERE m.enabled AND (a.company_id=c.id OR a.company_id IS NULL) AND (a.is_active AND NOT EXISTS (SELECT 1 FROM accounts k WHERE k.parent_id=a.id) OR EXISTS (SELECT 1 FROM journal_lines l WHERE l.account_id=a.id))
				AND NOT EXISTS (SELECT 1 FROM account_map x WHERE x.group_id=$1 AND x.company_id=c.id AND x.local_account_id=a.id))
			FROM companies c LEFT JOIN consol_members m ON m.group_id=$1 AND m.company_id=c.id WHERE c.id=ANY($2) ORDER BY c.name`, id, by.Companies)
		if err != nil {
			return err
		}
		if g.Members, err = pgx.CollectRows(rows, pgx.RowToStructByPos[GroupMember]); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT a.id,a.code,a.name,a.type::text,(SELECT COUNT(*) FROM account_map m WHERE m.group_account_id=a.id) FROM consol_group_accounts a WHERE a.group_id=$1 ORDER BY a.type,a.code`, id)
		if err != nil {
			return err
		}
		g.Accounts, err = pgx.CollectRows(rows, pgx.RowToStructByPos[GroupAccount])
		return err
	})
	return g, err
}

// checked is the name, the currency and the members of a group as they can be kept.
func checked(by Editor, name, currency string, members []int64) (string, string, []int64, error) {
	name, currency = strings.TrimSpace(name), strings.ToUpper(strings.TrimSpace(currency))
	switch {
	case name == "" || len([]rune(name)) > 120:
		return "", "", nil, refuse("Isi nama grup, paling banyak 120 huruf / Enter the name of the group, at most 120 characters")
	case len(currency) != 3 || strings.Trim(currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "":
		return "", "", nil, refuse("Mata uang ditulis dengan tiga huruf, misalnya IDR / Write the currency in three letters, for example IDR")
	case !slices.Contains(members, by.CompanyID):
		return "", "", nil, refuse("Perusahaan yang aktif harus ikut dalam grup / The active company has to be in the group")
	case slices.ContainsFunc(members, func(id int64) bool { return !slices.Contains(by.Companies, id) }):
		return "", "", nil, ErrNotMember
	}
	return name, currency, members, nil
}

// named asks for another name when a group has it, which may be one that the user does not see.
func named(err error) error {
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.ConstraintName == "consol_groups_name_key" {
		return refuse("Nama ini tidak dapat dipakai; pilih yang lain / This name cannot be used; choose another")
	}
	return err
}

// Create makes a group of companies in which the user may do so.
func (s *Setup) Create(ctx context.Context, by Editor, name, currency string, members []int64) (id int64, err error) {
	if name, currency, members, err = checked(by, name, currency, members); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO consol_groups(name,reporting_currency,fx_enabled) VALUES($1,$2,TRUE) RETURNING id`, name, currency).Scan(&id); err != nil {
			return named(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO consol_members(group_id,company_id) SELECT $1,UNNEST($2::bigint[]) ON CONFLICT DO NOTHING`, id, members); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "create", Entity: "consol_group", EntityID: fmt.Sprint(id), Meta: map[string]any{"name": name, "currency": currency, "members": members}})
	})
	return id, err
}

// Save changes the name, the currency and the members. A company that leaves keeps its mapping for when it comes back.
func (s *Setup) Save(ctx context.Context, by Editor, id int64, name, currency string, members []int64) error {
	name, currency, members, err := checked(by, name, currency, members)
	if err != nil {
		return err
	}
	return s.change(ctx, by, id, "update", func(tx pgx.Tx) (map[string]any, error) {
		if _, err := tx.Exec(ctx, `UPDATE consol_groups SET name=$2,reporting_currency=$3,updated_at=NOW() WHERE id=$1`, id, name, currency); err != nil {
			return nil, named(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE consol_members SET enabled=company_id=ANY($2),updated_at=NOW() WHERE group_id=$1 AND enabled<>(company_id=ANY($2))`, id, members); err != nil {
			return nil, err
		}
		_, err := tx.Exec(ctx, `INSERT INTO consol_members(group_id,company_id) SELECT $1,UNNEST($2::bigint[]) ON CONFLICT DO NOTHING`, id, members)
		return map[string]any{"name": name, "currency": currency, "members": members}, err
	})
}

// AddAccount adds an account to the statements of a group.
func (s *Setup) AddAccount(ctx context.Context, by Editor, id int64, code, name, kind string) error {
	code, name = strings.TrimSpace(code), strings.TrimSpace(name)
	if code == "" || len([]rune(code)) > 20 || name == "" || len([]rune(name)) > 120 || !slices.Contains(AccountTypes, kind) {
		return refuse("Isi kode sampai 20 huruf, nama sampai 120 huruf, dan jenisnya / Enter a code of up to 20 characters, a name of up to 120, and the type")
	}
	return s.change(ctx, by, id, "add_account", func(tx pgx.Tx) (map[string]any, error) {
		done, err := tx.Exec(ctx, `INSERT INTO consol_group_accounts(group_id,code,name,type) VALUES($1,$2,$3,$4::account_type) ON CONFLICT DO NOTHING`, id, code, name, kind)
		if err == nil && done.RowsAffected() == 0 {
			err = refuse("Grup ini sudah punya akun dengan kode ini / The group has an account with this code already")
		}
		return map[string]any{"code": code, "name": name, "type": kind}, err
	})
}

// RenameAccount changes the name of an account, or takes it away when no name is left: then nothing may use it.
func (s *Setup) RenameAccount(ctx context.Context, by Editor, id, account int64, name string) error {
	name = strings.TrimSpace(name)
	if len([]rune(name)) > 120 {
		return refuse("Nama paling banyak 120 huruf / A name has at most 120 characters")
	}
	return s.change(ctx, by, id, "change_account", func(tx pgx.Tx) (map[string]any, error) {
		var code string
		if name != "" {
			err := tx.QueryRow(ctx, `UPDATE consol_group_accounts SET name=$3,updated_at=NOW() WHERE id=$2 AND group_id=$1 RETURNING code`, id, account, name).Scan(&code)
			if errors.Is(err, pgx.ErrNoRows) {
				err = ErrGroupNotFound
			}
			return map[string]any{"code": code, "name": name}, err
		}
		var used bool
		err := tx.QueryRow(ctx, `SELECT code,EXISTS (SELECT 1 FROM account_map WHERE group_account_id=a.id) OR EXISTS (SELECT 1 FROM ic_rules WHERE a.id IN (src_group_acc,dst_group_acc))
			OR EXISTS (SELECT 1 FROM elimination_journal_lines WHERE group_account_id=a.id) OR EXISTS (SELECT 1 FROM consol_group_accounts k WHERE k.parent_id=a.id) FROM consol_group_accounts a WHERE id=$2 AND group_id=$1 FOR UPDATE`, id, account).Scan(&code, &used)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrGroupNotFound
		}
		if err == nil && used {
			err = refuse("Akun " + code + " masih dipakai; lepaskan dahulu pemetaannya / Account " + code + " is still in use; take its mapping away first")
		}
		if err == nil {
			_, err = tx.Exec(ctx, `DELETE FROM consol_group_accounts WHERE id=$2 AND group_id=$1`, id, account)
		}
		return map[string]any{"code": code, "removed": true}, err
	})
}

// accountsOf are those that statements can need: active ones without others below them, and all that have been posted to.
const accountsOf = `accounts a WHERE (a.company_id=$2 OR a.company_id IS NULL) AND (a.is_active AND NOT EXISTS (SELECT 1 FROM accounts k WHERE k.parent_id=a.id) OR EXISTS (SELECT 1 FROM journal_lines l WHERE l.account_id=a.id))`

// member refuses a company that is not in the group.
func member(ctx context.Context, tx pgx.Tx, id, company int64) error {
	var in bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM consol_members WHERE group_id=$1 AND company_id=$2)`, id, company).Scan(&in); err != nil {
		return err
	}
	if !in {
		return ErrNotMember
	}
	return nil
}

// match takes in what is not mapped yet and has the code and the type of a group account.
func match(ctx context.Context, tx pgx.Tx, id, company int64) (int64, error) {
	done, err := tx.Exec(ctx, `INSERT INTO account_map(group_id,company_id,local_account_id,group_account_id) SELECT $1,$2,a.id,g.id
		FROM accounts a JOIN consol_group_accounts g ON g.group_id=$1 AND g.code=a.code AND g.type=a.type WHERE a.id IN (SELECT a.id FROM `+accountsOf+`) ON CONFLICT DO NOTHING`, id, company)
	return done.RowsAffected(), err
}

// CopyAccounts gives the group the accounts of a company that it does not have, and maps them.
func (s *Setup) CopyAccounts(ctx context.Context, by Editor, id, company int64) (added, mapped int64, err error) {
	err = s.change(ctx, by, id, "copy_accounts", func(tx pgx.Tx) (map[string]any, error) {
		if err := member(ctx, tx, id, company); err != nil {
			return nil, err
		}
		done, err := tx.Exec(ctx, `INSERT INTO consol_group_accounts(group_id,code,name,type) SELECT $1,a.code,a.name,a.type FROM `+accountsOf+` ORDER BY a.company_id NULLS LAST,a.code ON CONFLICT DO NOTHING`, id, company)
		if err != nil {
			return nil, err
		}
		added = done.RowsAffected()
		mapped, err = match(ctx, tx, id, company)
		return map[string]any{"company_id": company, "added": added, "mapped": mapped}, err
	})
	return added, mapped, err
}

// Match maps the accounts of a company that have the code and the type of a group account.
func (s *Setup) Match(ctx context.Context, by Editor, id, company int64) (mapped int64, err error) {
	err = s.change(ctx, by, id, "match_accounts", func(tx pgx.Tx) (map[string]any, error) {
		if err := member(ctx, tx, id, company); err != nil {
			return nil, err
		}
		mapped, err = match(ctx, tx, id, company)
		return map[string]any{"company_id": company, "mapped": mapped}, err
	})
	return mapped, err
}

// Locals lists accounts of a member with their mapping, at most 500 and one that says that there are more.
func (s *Setup) Locals(ctx context.Context, by Editor, id, company int64, open bool, search string) (accounts []LocalAccount, err error) {
	if !slices.Contains(by.Companies, company) {
		return nil, ErrNotMember
	}
	rows, err := s.pool.Query(ctx, `SELECT a.id,a.code,a.name,a.type::text,COALESCE((SELECT g.code FROM account_map m JOIN consol_group_accounts g ON g.id=m.group_account_id WHERE m.group_id=$1 AND m.company_id=$2 AND m.local_account_id=a.id),'')
		FROM `+accountsOf+` AND ($3='' OR POSITION(LOWER($3) IN LOWER(a.code||' '||a.name))>0) AND (NOT $4 OR NOT EXISTS (SELECT 1 FROM account_map m WHERE m.group_id=$1 AND m.company_id=$2 AND m.local_account_id=a.id)) ORDER BY a.code,a.id LIMIT 501`, id, company, search, open)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[LocalAccount])
}

// Map says which group accounts take in the accounts of a company, by their codes; no code takes a mapping away. The
// types have to agree, or the statements would not balance. It returns the accounts for which that is not so and which
// stay as they were.
func (s *Setup) Map(ctx context.Context, by Editor, id, company int64, chosen map[int64]string) (wrong []string, err error) {
	err = s.change(ctx, by, id, "map_accounts", func(tx pgx.Tx) (map[string]any, error) {
		if err := member(ctx, tx, id, company); err != nil {
			return nil, err
		}
		locals, codes := make([]int64, 0, len(chosen)), make([]string, 0, len(chosen))
		for local, code := range chosen {
			locals, codes = append(locals, local), append(codes, strings.TrimSpace(code))
		}
		rows, err := tx.Query(ctx, `SELECT COALESCE(a.code||' → '||c.code,'?') FROM UNNEST($3::bigint[],$4::text[]) c(local,code)
			LEFT JOIN accounts a ON a.id=c.local AND (a.company_id=$2 OR a.company_id IS NULL) LEFT JOIN consol_group_accounts g ON g.group_id=$1 AND g.code=c.code AND g.type=a.type WHERE a.id IS NULL OR c.code<>'' AND g.id IS NULL ORDER BY 1`, id, company, locals, codes)
		if err != nil {
			return nil, err
		}
		if wrong, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM account_map m USING UNNEST($3::bigint[],$4::text[]) c(local,code) WHERE m.group_id=$1 AND m.company_id=$2 AND m.local_account_id=c.local AND c.code=''`, id, company, locals, codes); err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO account_map(group_id,company_id,local_account_id,group_account_id) SELECT $1,$2,a.id,g.id FROM UNNEST($3::bigint[],$4::text[]) c(local,code)
			JOIN accounts a ON a.id=c.local AND (a.company_id=$2 OR a.company_id IS NULL) JOIN consol_group_accounts g ON g.group_id=$1 AND g.code=c.code AND g.type=a.type
			ON CONFLICT (group_id,company_id,local_account_id) DO UPDATE SET group_account_id=EXCLUDED.group_account_id,updated_at=NOW()`, id, company, locals, codes)
		return map[string]any{"company_id": company, "accounts": chosen}, err
	})
	return wrong, err
}

// MonthRate is what statements of a month need for a pair of currencies: how much of the second one of the first is worth.
type MonthRate struct {
	Pair             string
	Average, Closing string // as entered, empty for none yet
	// What the daily rates of the month say.
	DailyAverage, DailyClosing string
	Days                       int64
}

// pairsOf lists the pairs that the groups of the user need, each in the direction in which its rate is above one, as far
// as anybody has said so: rates have six decimals.
const pairsOf = `WITH needed AS (
		SELECT DISTINCT UPPER(c.base_currency::text) AS own,UPPER(g.reporting_currency) AS grp FROM consol_groups g JOIN consol_members m ON m.group_id=g.id AND m.enabled JOIN companies c ON c.id=m.company_id
		WHERE g.id IN (SELECT group_id FROM consol_members GROUP BY group_id HAVING BOOL_AND(company_id=ANY($1))) AND UPPER(c.base_currency::text)<>UPPER(g.reporting_currency)
	), ways AS (SELECT own AS a,grp AS b FROM needed UNION SELECT grp,own FROM needed), daily AS (
		SELECT DISTINCT ON (w.a,w.b,d.rate_date) w.a,w.b,d.rate_date,d.rate FROM ways w JOIN fx_daily_rates d ON d.base_currency=w.b AND d.quote_currency=w.a AND d.rate_date>=$2::date AND d.rate_date<$2::date+INTERVAL '1 month'
		ORDER BY w.a,w.b,d.rate_date,(d.source='MANUAL') DESC,d.fetched_at DESC
	), said AS (
		SELECT w.a,w.b,r.average_rate,r.closing_rate,(SELECT AVG(rate) FROM daily d WHERE d.a=w.a AND d.b=w.b) AS average,(SELECT rate FROM daily d WHERE d.a=w.a AND d.b=w.b ORDER BY rate_date DESC LIMIT 1) AS closing,(SELECT COUNT(*) FROM daily d WHERE d.a=w.a AND d.b=w.b) AS days,
			(SELECT l.closing_rate FROM fx_rates l WHERE l.pair=w.a||w.b ORDER BY l.as_of_date DESC LIMIT 1) AS last
		FROM ways w LEFT JOIN fx_rates r ON r.pair=w.a||w.b AND r.as_of_date=$2::date
	)
	SELECT DISTINCT ON (LEAST(s.a,s.b),GREATEST(s.a,s.b)) s.a||s.b,COALESCE(TRIM_SCALE(s.average_rate)::text,''),COALESCE(TRIM_SCALE(s.closing_rate)::text,''),COALESCE(TRIM_SCALE(ROUND(s.average,6))::text,''),COALESCE(TRIM_SCALE(ROUND(s.closing,6))::text,''),s.days
	FROM said s JOIN said o ON o.a=s.b AND o.b=s.a ORDER BY LEAST(s.a,s.b),GREATEST(s.a,s.b),COALESCE(s.closing_rate,s.closing,s.last,1/NULLIF(COALESCE(o.closing_rate,o.closing,o.last),0),0)>=1 DESC,s.average_rate IS NOT NULL DESC,EXISTS (SELECT 1 FROM needed n WHERE n.own=s.a AND n.grp=s.b) DESC,s.a`

// Rates lists the pairs that statements of a month need.
func (s *Setup) Rates(ctx context.Context, by Editor, month time.Time) ([]MonthRate, error) {
	return ratesOf(ctx, s.pool, by, month)
}

func ratesOf(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, by Editor, month time.Time) ([]MonthRate, error) {
	rows, err := db.Query(ctx, pairsOf, by.Companies, month)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[MonthRate])
}

// SaveRates keeps rates of a month. Every group uses the same ones. Before holds the average and the closing rate that
// the page showed as saved, with a space between them: what somebody else has saved meanwhile stays.
func (s *Setup) SaveRates(ctx context.Context, by Editor, month time.Time, rates []MonthRate, before map[string]string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE fx_rates IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		known, err := ratesOf(ctx, tx, by, month)
		if err != nil {
			return err
		}
		for _, rate := range rates {
			i := slices.IndexFunc(known, func(k MonthRate) bool { return k.Pair == rate.Pair })
			if i < 0 {
				return refuse("Pasangan mata uang " + shared.CleanText(rate.Pair, 10) + " tidak dipakai grup Anda / None of your groups uses the pair " + shared.CleanText(rate.Pair, 10))
			}
			if rate.Average == "" && rate.Closing == "" || rate.Average == known[i].Average && rate.Closing == known[i].Closing {
				continue
			}
			if was, shown := before[rate.Pair]; shown && was != known[i].Average+" "+known[i].Closing {
				return shared.ErrChangedMeanwhile
			}
			for _, text := range []*string{&rate.Average, &rate.Closing} {
				if *text, err = shared.ParseAmountText(*text); err != nil {
					return refuse("Isi kurs rata-rata dan kurs penutup " + rate.Pair + " dengan angka, misalnya 16250.5 / Enter the average and the closing rate of " + rate.Pair + " as numbers, for example 16250.5")
				}
			}
			var fits bool
			if err := tx.QueryRow(ctx, `SELECT LEAST(ROUND($1::numeric,6),ROUND($2::numeric,6))>0 AND GREATEST($1::numeric,$2::numeric)<1e11`, rate.Average, rate.Closing).Scan(&fits); err != nil {
				return err
			}
			if !fits {
				return refuse("Kurs " + rate.Pair + " harus lebih dari nol / The rates of " + rate.Pair + " have to be above zero")
			}
			if _, err := tx.Exec(ctx, `INSERT INTO fx_rates(as_of_date,pair,average_rate,closing_rate) VALUES($1,$2,$3::numeric,$4::numeric) ON CONFLICT (as_of_date,pair) DO UPDATE SET average_rate=EXCLUDED.average_rate,closing_rate=EXCLUDED.closing_rate`, month, rate.Pair, rate.Average, rate.Closing); err != nil {
				return err
			}
			if err := shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "save", Entity: "consol_rate", EntityID: month.Format("2006-01") + " " + rate.Pair,
				Meta: map[string]any{"average": rate.Average, "closing": rate.Closing, "average_before": known[i].Average, "closing_before": known[i].Closing}}); err != nil {
				return err
			}
		}
		return nil
	})
}
