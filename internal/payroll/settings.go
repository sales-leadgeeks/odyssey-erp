package payroll

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func invalid(indonesian, english string) error {
	return shared.NewValidationError("", indonesian+" / "+english)
}

// Settings is what a company needs before it can pay anybody.
type Settings struct {
	Policies    []CompanyPolicy
	Accounts    []MappedAccount
	Components  []Component
	Periods     []Period
	Rules       []RuleVersion
	RiskClasses []string
	Next        Period // a proposal
}

// Ready says whether everything is there that a run needs.
func (s Settings) Ready() bool {
	for _, account := range s.Accounts {
		if account.AccountID == 0 {
			return false
		}
	}
	return len(s.Policies) > 0 && len(s.Periods) > 0
}

// CompanyPolicy holds the payroll rules of a company from a day on.
type CompanyPolicy struct {
	ID              int64
	OvertimeDivisor int64
	FirstBPS        int64
	NextBPS         int64
	RiskClass       string
	RoundingUnit    int64
	Allowances      bool // overtime is paid on fixed allowances, too
	From            time.Time
	Until           *time.Time
	Used            bool
	RestHours       int64 // that have the first rate on rest days and holidays; 0 without rates of their own
	RestFirstBPS    int64
	RestNextBPS     int64
	RestLaterBPS    int64
}

// RestFirst, RestNext and RestLater are the multipliers of overtime on rest days and holidays.
func (p CompanyPolicy) RestFirst() string { return multiplier(p.RestFirstBPS) }
func (p CompanyPolicy) RestNext() string  { return multiplier(p.RestNextBPS) }
func (p CompanyPolicy) RestLater() string { return multiplier(p.RestLaterBPS) }

// First is the multiplier of the first hour of overtime of a day.
func (p CompanyPolicy) First() string { return multiplier(p.FirstBPS) }

// Later is the multiplier of the hours after it.
func (p CompanyPolicy) Later() string { return multiplier(p.NextBPS) }

func multiplier(bps int64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%d.%04d", bps/10000, bps%10000), "0"), ".")
}

// MappedAccount is where a part of a run is posted.
type MappedAccount struct {
	Field, Label string
	Of           string // the type of account
	AccountID    int64
	Account      string
}

// accountTypes are the parts of a run, with the field of the form and the type of the account.
var accountTypes = []struct{ kind, field, label, account string }{
	{"SALARY_EXPENSE", "salary_account_id", "Beban gaji / Salaries (expense)", "EXPENSE"},
	{"EMPLOYER_BPJS_EXPENSE", "employer_bpjs_account_id", "Beban BPJS perusahaan / Employer BPJS (expense)", "EXPENSE"},
	{"PAYROLL_PAYABLE", "payable_account_id", "Utang gaji / Payroll payable", "LIABILITY"},
	{"PPH21_PAYABLE", "pph21_account_id", "Utang PPh 21 / PPh 21 payable", "LIABILITY"},
	{"BPJS_PAYABLE", "bpjs_account_id", "Utang BPJS / BPJS payable", "LIABILITY"},
}

// Component is an addition to pay or a deduction from it.
type Component struct {
	ID                        int64
	Code, Name, Kind          string
	Taxable, BPJSBase, Active bool
	AccountID                 int64
	Account                   string
	Religious                 bool // a deduction that reduces the income of the year, such as zakat
}

// Period is a time that is paid at once.
type Period struct {
	ID                  int64
	Code                string
	From, Until, PayDay time.Time
	Open                bool
	RunID               int64
	Used                bool
	Submitted           bool // its run waits for approval or is posted
}

// RuleVersion is a version of the rates that every company uses.
type RuleVersion struct {
	Kind, Code, Source, URL string
	From                    time.Time
	Until                   *time.Time
}

// AccountChoice is an account that part of a run can be posted to.
type AccountChoice struct {
	ID               int64
	Code, Name, Type string
}

// payrollAccounts says which accounts a of company $1 a run can be posted to.
const payrollAccounts = `(a.company_id=$1 OR a.company_id IS NULL) AND a.is_active AND NOT EXISTS (SELECT 1 FROM accounts child WHERE child.parent_id=a.id)`

// AccountChoices lists the accounts that a company can post payroll to.
func (r *Repository) AccountChoices(ctx context.Context, companyID int64) ([]AccountChoice, error) {
	rows, err := r.pool.Query(ctx, `SELECT a.id,a.code,a.name,a.type::text FROM accounts a WHERE `+payrollAccounts+` AND a.type IN ('EXPENSE','LIABILITY','ASSET') ORDER BY a.code`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[AccountChoice])
}

// Settings reads the payroll settings of a company.
func (r *Repository) Settings(ctx context.Context, companyID int64) (s Settings, err error) {
	rows, err := r.pool.Query(ctx, `SELECT p.id,p.overtime_divisor,p.first_hour_multiplier_bps,p.subsequent_hour_multiplier_bps,p.jkk_risk_class,p.rounding_unit,p.overtime_with_allowances,p.effective_from,p.effective_to,EXISTS (SELECT 1 FROM payroll_runs r WHERE r.company_policy_id=p.id),COALESCE(p.rest_hours,0),COALESCE(p.rest_first_bps,0),COALESCE(p.rest_next_bps,0),COALESCE(p.rest_later_bps,0) FROM payroll_company_policies p WHERE p.company_id=$1 ORDER BY p.effective_from DESC`, companyID)
	if err != nil {
		return s, err
	}
	if s.Policies, err = pgx.CollectRows(rows, pgx.RowToStructByPos[CompanyPolicy]); err != nil {
		return s, err
	}
	for _, t := range accountTypes {
		account := MappedAccount{Field: t.field, Label: t.label, Of: t.account}
		err := r.pool.QueryRow(ctx, `SELECT a.id,a.code||' · '||a.name FROM payroll_account_mappings m JOIN accounts a ON a.id=m.account_id WHERE m.company_id=$1 AND m.mapping_type=$2`, companyID, t.kind).Scan(&account.AccountID, &account.Account)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return s, err
		}
		s.Accounts = append(s.Accounts, account)
	}
	if s.Components, err = r.Components(ctx, companyID); err != nil {
		return s, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT p.id,p.code,p.starts_on,p.ends_on,p.pay_date,p.status='OPEN',COALESCE((SELECT MAX(r.id) FROM payroll_runs r WHERE r.period_id=p.id AND r.status<>'REVERSED'),0),
			EXISTS (SELECT 1 FROM payroll_adjustments a WHERE a.period_id=p.id) OR EXISTS (SELECT 1 FROM payroll_thr t WHERE t.period_id=p.id) OR EXISTS (SELECT 1 FROM payroll_overtime o WHERE o.period_id=p.id) OR EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=p.id),EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=p.id AND r.status IN ('APPROVAL','POSTED'))
		FROM payroll_periods p WHERE p.company_id=$1 ORDER BY p.starts_on DESC LIMIT 120`, companyID); err != nil {
		return s, err
	}
	if s.Periods, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Period]); err != nil {
		return s, err
	}
	s.Next = nextPeriod(s.Periods)
	if rows, err = r.pool.Query(ctx, `SELECT rule_type,code,source_name||' '||source_reference,source_url,effective_from,effective_to FROM payroll_rule_versions WHERE rule_type<>'COMPANY' AND reviewed_at IS NOT NULL AND (effective_to IS NULL OR effective_to>=CURRENT_DATE) ORDER BY rule_type DESC,effective_from DESC`); err != nil {
		return s, err
	}
	if s.Rules, err = pgx.CollectRows(rows, pgx.RowToStructByPos[RuleVersion]); err != nil {
		return s, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT risk_class FROM payroll_bpjs_rates WHERE program='JKK' GROUP BY risk_class ORDER BY MIN(employer_rate_bps),risk_class`); err != nil {
		return s, err
	}
	s.RiskClasses, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return s, err
}

// nextPeriod proposes the month after the latest period, paid on its last day.
func nextPeriod(periods []Period) Period {
	today := shared.BusinessToday()
	from := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	if len(periods) > 0 {
		from = periods[0].Until.AddDate(0, 0, 1)
	}
	until := from.AddDate(0, 1, -1)
	if from.Day() == 1 {
		until = time.Date(from.Year(), from.Month()+1, 0, 0, 0, 0, 0, time.UTC)
	}
	return Period{Code: until.Format("2006-01"), From: from, Until: until, PayDay: until}
}

// Components lists the components of a company.
func (r *Repository) Components(ctx context.Context, companyID int64) ([]Component, error) {
	rows, err := r.pool.Query(ctx, `SELECT c.id,c.code,c.name,c.kind,c.taxable,c.bpjs_base,c.is_active,COALESCE(c.account_id,0),COALESCE(a.code||' · '||a.name,''),c.religious FROM payroll_components c LEFT JOIN accounts a ON a.id=c.account_id WHERE c.company_id=$1 AND c.kind<>'EMPLOYER_CONTRIBUTION' ORDER BY c.is_active DESC,c.kind DESC,c.code`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Component])
}

// SetPolicy stores the payroll rules of a company from a day on. The rules before end the day
// before; those of the same day are corrected.
func (r *Repository) SetPolicy(ctx context.Context, companyID, actorID int64, in CompanyPolicy) error {
	switch {
	case in.From.IsZero():
		return invalid("Isi tanggal mulai berlaku", "Enter the day from which they hold")
	case in.OvertimeDivisor < 1 || in.OvertimeDivisor > 1000:
		return invalid("Pembagi upah lembur adalah jumlah jam kerja sebulan", "The overtime divisor is the number of working hours in a month")
	case in.FirstBPS < 1 || in.NextBPS < 1 || in.FirstBPS > 100000 || in.NextBPS > 100000:
		return invalid("Pengali lembur lebih dari 0 dan paling banyak 10", "The overtime multipliers are above 0 and at most 10")
	case in.RestHours < 0 || in.RestHours > 24 || (in.RestHours == 0) != (in.RestFirstBPS == 0 && in.RestNextBPS == 0 && in.RestLaterBPS == 0),
		in.RestHours > 0 && (min(in.RestFirstBPS, in.RestNextBPS, in.RestLaterBPS) < 1 || max(in.RestFirstBPS, in.RestNextBPS, in.RestLaterBPS) > 100000):
		return invalid("Untuk hari libur isi jumlah jam pertama dan ketiga pengalinya, paling banyak 10, atau kosongkan semuanya", "For rest days enter the number of first hours and all three multipliers, at most 10, or leave all of them empty")
	case in.RoundingUnit < 1 || in.RoundingUnit > 1000:
		return invalid("Pembulatan antara 1 dan 1000 rupiah", "Rounding is between 1 and 1000 rupiah")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		var known, used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_bpjs_rates WHERE program='JKK' AND risk_class=$2),
			EXISTS (SELECT 1 FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id WHERE r.company_id=$1 AND r.status IN ('APPROVAL','POSTED') AND p.pay_date>=$3::date)`, companyID, in.RiskClass, in.From).Scan(&known, &used); err != nil {
			return err
		}
		if !known {
			return invalid("Pilih kelas risiko JKK", "Choose the JKK risk class")
		}
		if used {
			return invalid("Penggajian dengan hari pembayaran sejak tanggal itu sudah diajukan; pilih tanggal sesudahnya", "A run with a pay day since then was submitted already; choose a later day")
		}
		var same int64
		var until *time.Time
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT id FROM payroll_company_policies WHERE company_id=$1 AND effective_from=$2::date),0),(SELECT MIN(effective_from)-1 FROM payroll_company_policies WHERE company_id=$1 AND effective_from>$2::date)`, companyID, in.From).Scan(&same, &until); err != nil {
			return err
		}
		if same != 0 {
			if _, err := tx.Exec(ctx, `UPDATE payroll_company_policies SET overtime_divisor=$2,first_hour_multiplier_bps=$3,subsequent_hour_multiplier_bps=$4,jkk_risk_class=$5,rounding_unit=$6,overtime_with_allowances=$7,rest_hours=NULLIF($8::int,0),rest_first_bps=NULLIF($9::bigint,0),rest_next_bps=NULLIF($10::bigint,0),rest_later_bps=NULLIF($11::bigint,0) WHERE id=$1`, same, in.OvertimeDivisor, in.FirstBPS, in.NextBPS, in.RiskClass, in.RoundingUnit, in.Allowances, in.RestHours, in.RestFirstBPS, in.RestNextBPS, in.RestLaterBPS); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `UPDATE payroll_company_policies SET effective_to=$2::date-1 WHERE company_id=$1 AND effective_from<$2::date AND (effective_to IS NULL OR effective_to>=$2::date)`, companyID, in.From); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `WITH version AS (INSERT INTO payroll_rule_versions(code,rule_type,effective_from,source_name,source_url,source_reference) VALUES('COMPANY-'||$1::bigint||'-'||$2::date||'-'||nextval('payroll_company_policies_id_seq'),'COMPANY',$2::date,'Company','','') RETURNING id)
				INSERT INTO payroll_company_policies(rule_version_id,company_id,overtime_divisor,first_hour_multiplier_bps,subsequent_hour_multiplier_bps,jkk_risk_class,rounding_unit,effective_from,effective_to,overtime_with_allowances,rest_hours,rest_first_bps,rest_next_bps,rest_later_bps) SELECT id,$1,$3,$4,$5,$6,$7,$2::date,$8::date,$9,NULLIF($10::int,0),NULLIF($11::bigint,0),NULLIF($12::bigint,0),NULLIF($13::bigint,0) FROM version RETURNING id`,
				companyID, in.From, in.OvertimeDivisor, in.FirstBPS, in.NextBPS, in.RiskClass, in.RoundingUnit, until, in.Allowances, in.RestHours, in.RestFirstBPS, in.RestNextBPS, in.RestLaterBPS).Scan(&same); err != nil {
				return err
			}
		}
		return record(ctx, tx, companyID, actorID, "payroll.policy.set", "payroll_company_policy", same, map[string]any{"from": in.From.Format(time.DateOnly), "divisor": in.OvertimeDivisor, "first": in.First(), "later": in.Later(), "jkk": in.RiskClass, "rounding": in.RoundingUnit, "allowances": in.Allowances, "rest_hours": in.RestHours, "rest": []string{in.RestFirst(), in.RestNext(), in.RestLater()}})
	})
}

// lockCompany makes changes to the settings of a company wait for each other.
func lockCompany(ctx context.Context, tx pgx.Tx, companyID int64) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, companyID)
	return err
}

// RemovePolicy takes rules back that no run has used. Those before them hold on.
func (r *Repository) RemovePolicy(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		var from time.Time
		var until *time.Time
		err := tx.QueryRow(ctx, `DELETE FROM payroll_company_policies p WHERE p.id=$2 AND p.company_id=$1 AND NOT EXISTS (SELECT 1 FROM payroll_runs r WHERE r.company_policy_id=p.id) RETURNING p.effective_from,p.effective_to`, companyID, id).Scan(&from, &until)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalid("Aturan ini dipakai oleh penggajian", "A payroll run uses these rules")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_company_policies SET effective_to=$3::date WHERE company_id=$1 AND effective_to=$2::date-1`, companyID, from, until); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.policy.removed", "payroll_company_policy", id, map[string]any{"from": from.Format(time.DateOnly)})
	})
}

// SetAccounts stores where the parts of a run are posted, by type.
func (r *Repository) SetAccounts(ctx context.Context, companyID, actorID int64, accounts map[string]int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		for _, t := range accountTypes {
			var usable bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts a WHERE a.id=$2 AND a.type::text=$3 AND `+payrollAccounts+`)`, companyID, accounts[t.kind], t.account).Scan(&usable); err != nil {
				return err
			}
			if !usable {
				indonesian, english, _ := strings.Cut(t.label, " / ")
				return invalid("Pilih akun yang sesuai untuk "+indonesian, "Choose a fitting account for "+english)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO payroll_account_mappings(company_id,mapping_type,account_id) VALUES($1,$2,$3) ON CONFLICT(company_id,mapping_type) DO UPDATE SET account_id=EXCLUDED.account_id`, companyID, t.kind, accounts[t.kind]); err != nil {
				return err
			}
		}
		return record(ctx, tx, companyID, actorID, "payroll.accounts.set", "payroll_account_mapping", companyID, map[string]any{"accounts": accounts})
	})
}

// SetComponent adds a component, or changes the one with its code.
func (r *Repository) SetComponent(ctx context.Context, companyID, actorID int64, in Component) error {
	in.Code, in.Name = strings.ToUpper(strings.TrimSpace(in.Code)), strings.TrimSpace(in.Name)
	switch {
	case in.Code == "" || len(in.Code) > 30 || in.Name == "" || len(in.Name) > 100:
		return invalid("Isi kode dan nama", "Enter a code and a name")
	case in.Kind != KindEarning && in.Kind != KindDeduction:
		return invalid("Pilih tambahan atau potongan", "Choose an addition or a deduction")
	case in.Religious && in.Kind != KindDeduction:
		return invalid("Hanya potongan yang dapat menjadi zakat", "Only a deduction can be zakat")
	case in.Kind == KindDeduction:
		in.Taxable, in.BPJSBase = false, false
	case in.AccountID != 0:
		return invalid("Hanya potongan yang mempunyai akun sendiri", "Only a deduction has an account of its own")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		usable, id := true, int64(0)
		if in.AccountID != 0 {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts a WHERE a.id=$2 AND a.type IN ('LIABILITY','ASSET') AND `+payrollAccounts+`)`, companyID, in.AccountID).Scan(&usable); err != nil {
				return err
			}
		}
		if !usable {
			return invalid("Pilih akun utang atau piutang untuk potongan ini", "Choose a payable or receivable account for this deduction")
		}
		// Runs that are posted keep their figures; the kind would turn others around.
		err := tx.QueryRow(ctx, `INSERT INTO payroll_components AS c(company_id,code,name,kind,taxable,bpjs_base,account_id,religious) VALUES($1,$2,$3,$4,$5,$6,NULLIF($7::bigint,0),$8)
			ON CONFLICT(company_id,code) DO UPDATE SET name=EXCLUDED.name,taxable=EXCLUDED.taxable,bpjs_base=EXCLUDED.bpjs_base,account_id=EXCLUDED.account_id,religious=EXCLUDED.religious,is_active=TRUE WHERE c.kind=EXCLUDED.kind RETURNING c.id`,
			companyID, in.Code, in.Name, in.Kind, in.Taxable, in.BPJSBase, in.AccountID, in.Religious).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalid("Kode ini sudah dipakai untuk jenis lain", "This code is used for the other kind already")
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.component.set", "payroll_component", id, map[string]any{"code": in.Code, "kind": in.Kind, "taxable": in.Taxable, "bpjs": in.BPJSBase, "account": in.AccountID, "religious": in.Religious})
	})
}

// RetireComponent stops offering a component; what uses it goes on.
func (r *Repository) RetireComponent(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE payroll_components SET is_active=FALSE WHERE id=$2 AND company_id=$1`, companyID, id); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.component.retired", "payroll_component", id, nil)
	})
}

// AddPeriod opens a period.
func (r *Repository) AddPeriod(ctx context.Context, actorID int64, in CreatePeriodInput) error {
	switch {
	case strings.TrimSpace(in.Code) == "" || len(in.Code) > 20:
		return invalid("Isi kode periode", "Enter a code for the period")
	case in.StartsOn.IsZero() || in.EndsOn.IsZero() || in.PayDate.IsZero() || in.EndsOn.Before(in.StartsOn) || in.EndsOn.After(in.StartsOn.AddDate(0, 2, 0)):
		return invalid("Periode berakhir sesudah mulai, dan paling lama dua bulan", "A period ends after it begins, and lasts two months at most")
	case in.PayDate.Before(in.StartsOn) || in.PayDate.After(in.EndsOn.AddDate(0, 2, 0)):
		return invalid("Hari pembayaran ada dalam periode atau paling lambat dua bulan sesudahnya", "The pay day is within the period or at most two months after it")
	}
	id, err := r.CreatePeriod(ctx, in)
	var broken *pgconn.PgError
	if errors.As(err, &broken) && broken.ConstraintName == "payroll_periods_company_id_code_key" {
		return invalid("Kode ini sudah dipakai", "This code is used already")
	}
	if err != nil {
		return err
	}
	return shared.RecordAudit(ctx, r.pool, shared.AuditLog{CompanyID: in.CompanyID, ActorID: actorID, Action: "payroll.period.opened", Entity: "payroll_period", EntityID: fmt.Sprint(id), Meta: map[string]any{"code": in.Code, "pay_date": in.PayDate.Format(time.DateOnly)}})
}

// RemovePeriod deletes a period that nothing belongs to.
func (r *Repository) RemovePeriod(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var code string
		if err := tx.QueryRow(ctx, `SELECT code FROM payroll_periods WHERE id=$2 AND company_id=$1 FOR UPDATE`, companyID, id).Scan(&code); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM payroll_periods p WHERE p.id=$1 AND NOT EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=p.id) AND NOT EXISTS (SELECT 1 FROM payroll_adjustments a WHERE a.period_id=p.id)
			AND NOT EXISTS (SELECT 1 FROM payroll_thr t WHERE t.period_id=p.id) AND NOT EXISTS (SELECT 1 FROM payroll_overtime o WHERE o.period_id=p.id)`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Periode ini sudah dipakai", "This period is in use")
		}
		return record(ctx, tx, companyID, actorID, "payroll.period.removed", "payroll_period", id, map[string]any{"code": code})
	})
}

// PaidElsewhere closes a period that is not paid with Odyssey, so that nothing waits for it, or opens
// it again. Its month needs opening figures for the tax of the year.
func (r *Repository) PaidElsewhere(ctx context.Context, companyID, actorID, id int64, reason string, open bool) error {
	action := "payroll.period.reopened"
	if !open {
		var err error
		if reason, err = reasonOf(reason); err != nil {
			return err
		}
		action = "payroll.period.paid_elsewhere"
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE payroll_periods p SET status=CASE WHEN $3 THEN 'OPEN' ELSE 'CLOSED' END,updated_at=NOW() WHERE p.id=$2 AND p.company_id=$1 AND (p.status='OPEN')<>$3 AND NOT EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=p.id AND r.status IN ('APPROVAL','POSTED'))`, companyID, id, open)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Penggajian periode ini sudah diajukan atau dibukukan", "The payroll of this period was submitted or posted")
		}
		return record(ctx, tx, companyID, actorID, action, "payroll_period", id, map[string]any{"reason": reason})
	})
}
