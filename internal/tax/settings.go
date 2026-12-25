package tax

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Settings is what a company needs before its documents get a tax record.
type Settings struct {
	Identities []Identity
	Ranges     []NumberRange
	Accounts   []TaxAccount
	Rules      []Rule
	Missing    []string // what does not hold today
}

// Identity is who a company is for the tax office, from a day on.
type Identity struct {
	ID                                   int64
	Ahead                                bool // it has not begun
	LegalName, NPWP, NITKU, PKP, Address string
	From                                 time.Time
	Until                                *time.Time
	Retail                               bool // sales at the till are reported in total
	Coretax                              bool // Coretax gives the numbers of tax invoices, and no range of ours
	TransactionCode                      string
}

// NumberRange holds numbers for tax invoices.
type NumberRange struct {
	ID               int64
	Prefix           string
	Start, End, Next int64
	From             time.Time
	Until            *time.Time
	Left             int64
	Usable           bool
}

// TaxAccount is where a category of tax is posted, from a day on.
type TaxAccount struct {
	ID                   int64
	Ahead                bool // it has not begun
	Category, Code, Name string
	From                 time.Time
	Until                *time.Time
	AccountID            int64
}

// Rule is a version of the rates and codes, which all companies share. It counts once another
// person has reviewed it.
type Rule struct {
	ID                                 int64
	Kind, Version, SourceURL, Checksum string
	From                               time.Time
	Until                              *time.Time
	CreatedBy                          int64
	Author, Reviewer                   string
	Ahead                              bool     // it has not begun
	Ends                               []string // codes in force that approving it would end
	Lines                              []RuleRate
}

// RuleRate is a rate of a rule as the page shows it.
type RuleRate struct {
	Text        string `json:"text"`
	WithoutID   string `json:"without_id"` // the rate for suppliers without a tax number, or nothing
	WithInvoice bool   `json:"with_invoice"`
}

// RuleLine is a rate of a rule.
type RuleLine struct {
	Code, Article, Name, ObjectCode string
	Percent                         string
	WithoutID                       string // the rate for a supplier without a tax number, or nothing
	WithInvoice                     bool   // withheld with the invoice, and not with its payments
}

// NewRule is a version to be reviewed.
type NewRule struct {
	Kind, Version, SourceURL, Checksum string
	From                               time.Time
	Until                              *time.Time
	Lines                              []RuleLine
	ActorID                            int64
}

// The kinds of rules that are entered here.
const (
	RuleVAT         = "VAT"
	RuleWithholding = "WITHHOLDING"
)

// Categories are the kinds of tax that have an account of their own.
var Categories = []string{"VAT_OUTPUT", "VAT_INPUT", "PPh23", "PPh4(2)"}

// Why a setting is refused.
var (
	ErrOverlap    = errors.New("tax: setting overlaps with a later one")
	ErrSamePerson = errors.New("tax: rule is reviewed by its author")
	ErrReviewed   = errors.New("tax: rule is reviewed already")
	ErrBegun      = errors.New("tax: setting holds already")
)

func init() {
	for err, message := range map[error]string{
		ErrOverlap:    "Sudah ada pengaturan yang berlaku mulai tanggal itu atau sesudahnya / There is a setting already from that day on or later",
		ErrSamePerson: "Aturan harus ditinjau orang lain / Somebody else has to review the rule",
		ErrReviewed:   "Aturan ini sudah ditinjau dan berlaku atau dipakai, atau tidak ada lagi / This rule has been reviewed already and holds or is used, or it is gone",
		ErrBegun:      "Pengaturan ini sudah berlaku; buat yang baru mulai suatu tanggal / This setting holds already; make a new one from some day on",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

func invalid(indonesian, english string) error {
	return shared.NewValidationError("", indonesian+" / "+english)
}

var notDigits = regexp.MustCompile(`[.\-\s]`)

// digits removes how people write long numbers, and returns "" if it is not one of a length.
func digits(text string, lengths ...int) string {
	text = notDigits.ReplaceAllString(text, "")
	for _, length := range lengths {
		if len(text) == length && strings.Trim(text, "0123456789") == "" {
			return text
		}
	}
	return ""
}

// Settings reads the settings of a company, and the rules.
func (r *Repository) Settings(ctx context.Context, companyID int64) (s Settings, err error) {
	rows, err := r.pool.Query(ctx, `SELECT id,effective_from>CURRENT_DATE,legal_name,npwp,nitku,COALESCE(pkp_number,''),registered_address,effective_from,effective_to,retail_in_total,coretax_numbers,transaction_code FROM company_tax_identities WHERE company_id=$1 ORDER BY effective_from DESC`, companyID)
	if err != nil {
		return s, err
	}
	if s.Identities, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Identity]); err != nil {
		return s, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT id,prefix,range_start,range_end,next_number,effective_from,effective_to,range_end-next_number+1,
			next_number<=range_end AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE)
		FROM tax_invoice_number_ranges WHERE company_id=$1 ORDER BY effective_from DESC,id DESC`, companyID); err != nil {
		return s, err
	}
	if s.Ranges, err = pgx.CollectRows(rows, pgx.RowToStructByPos[NumberRange]); err != nil {
		return s, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT m.id,m.effective_from>CURRENT_DATE,m.category,a.code,a.name,m.effective_from,m.effective_to,a.id FROM tax_account_mappings m JOIN accounts a ON a.id=m.account_id WHERE m.company_id=$1 ORDER BY m.category,m.effective_from DESC`, companyID); err != nil {
		return s, err
	}
	if s.Accounts, err = pgx.CollectRows(rows, pgx.RowToStructByPos[TaxAccount]); err != nil {
		return s, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT v.id,v.rule_kind,v.version_code,v.source_url,v.source_checksum,v.effective_from,v.effective_to,v.created_by,COALESCE(NULLIF(c.name,''),c.email),COALESCE(NULLIF(u.name,''),u.email,''),v.effective_from>CURRENT_DATE,
			ARRAY(SELECT t.code FROM tax_codes t JOIN tax_rule_versions o ON o.id=t.rule_version_id WHERE v.reviewed_at IS NULL AND o.rule_kind=v.rule_kind AND o.reviewed_at IS NOT NULL AND o.effective_from<v.effective_from AND (o.effective_to IS NULL OR o.effective_to>=v.effective_from)
				AND NOT EXISTS (SELECT 1 FROM tax_codes n WHERE n.rule_version_id=v.id AND n.code=t.code) ORDER BY t.code),
			ARRAY(SELECT jsonb_build_object('text',t.code||': '||t.name||', '||TRIM_SCALE(ROUND(COALESCE(w.rate_bps,r.rate_bps,0)/100.0,2))||'%'||COALESCE(' x '||NULLIF(r.dpp_numerator||'/'||r.dpp_denominator,'1/1'),'')||COALESCE(' ('||NULLIF(CONCAT_WS(', ',w.article,NULLIF(t.official_object_code,'')),'')||')',''),'without_id',COALESCE(TRIM_SCALE(ROUND(w.no_tax_id_rate_bps/100.0,2))::text,''),'with_invoice',COALESCE(w.recognition_event='INVOICE',FALSE))
				FROM tax_codes t LEFT JOIN tax_withholding_types w ON w.id=t.withholding_type_id LEFT JOIN tax_vat_rates r ON r.id=t.vat_rate_id WHERE t.rule_version_id=v.id OR w.rule_version_id=v.id OR r.rule_version_id=v.id ORDER BY t.code)
		FROM tax_rule_versions v JOIN users c ON c.id=v.created_by LEFT JOIN users u ON u.id=v.reviewed_by ORDER BY v.rule_kind,v.effective_from DESC,v.id DESC`); err != nil {
		return s, err
	}
	if s.Rules, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Rule]); err != nil {
		return s, err
	}
	rows, err = r.pool.Query(ctx, `SELECT missing FROM (
		SELECT 1 AS place,'Identitas perusahaan / Identity of the company' AS missing WHERE NOT EXISTS (SELECT 1 FROM company_tax_identities WHERE company_id=$1 AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE))
		UNION ALL SELECT 2,'Nomor faktur keluaran / Numbers for output tax invoices' WHERE NOT EXISTS (SELECT 1 FROM tax_invoice_number_ranges WHERE company_id=$1 AND next_number<=range_end AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE))
			AND NOT EXISTS (SELECT 1 FROM company_tax_identities WHERE company_id=$1 AND coretax_numbers AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE))
		UNION ALL SELECT 3,'Akun '||c||' / Account for '||c FROM UNNEST($2::text[]) c WHERE NOT EXISTS (SELECT 1 FROM tax_account_mappings WHERE company_id=$1 AND category=c AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE))
		UNION ALL SELECT 4,'Aturan PPN yang sudah ditinjau / Reviewed VAT rule' WHERE (SELECT COUNT(DISTINCT t.tax_kind) FROM tax_codes t JOIN tax_rule_versions v ON v.id=t.rule_version_id WHERE t.tax_kind IN ('VAT_OUTPUT','VAT_INPUT') AND v.reviewed_at IS NOT NULL AND v.effective_from<=CURRENT_DATE AND (v.effective_to IS NULL OR v.effective_to>=CURRENT_DATE))<2
		UNION ALL SELECT 5,'Akun '||m.category||' bukan akun pada pemetaan akun, '||a.code||' / The account for '||m.category||' is not that of the account mapping, '||a.code FROM tax_account_mappings m
			JOIN `+ledgerAccounts+` ON l.category=m.category JOIN accounts a ON a.id=l.account_id WHERE m.company_id=$1 AND m.account_id<>l.account_id AND m.effective_from<=CURRENT_DATE AND (m.effective_to IS NULL OR m.effective_to>=CURRENT_DATE)
		UNION ALL SELECT 6,'Penjualan kasir memuat PPN: nyatakan pada identitas apakah penjualan eceran dilaporkan gabungan / Sales at the till have VAT: say in the identity whether retail sales are reported in total'
			WHERE EXISTS (SELECT 1 FROM pos_tickets WHERE company_id=$1 AND status='COMPLETED' AND tax_amount>0) AND NOT EXISTS (SELECT 1 FROM company_tax_identities WHERE company_id=$1 AND retail_in_total AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE))
		) m ORDER BY place,missing`, companyID, Categories)
	if err != nil {
		return s, err
	}
	s.Missing, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return s, err
}

// ledgerAccounts is where the ledger posts output and input tax of company $1. The tax ledger
// keeps the account that a document was recorded with, so another one could never agree.
const ledgerAccounts = `(SELECT DISTINCT ON (k.category) k.category,am.account_id FROM (VALUES('VAT_OUTPUT','AR','ar.invoice.tax'),('VAT_INPUT','AP','ap.invoice.tax_input')) k(category,module,key)
	JOIN account_mappings am ON am.module=k.module AND am.key=k.key AND (am.company_id=$1 OR am.company_id IS NULL) ORDER BY k.category,am.company_id NULLS LAST) l`

// RemoveSetting takes back a setting that has not begun, and lets the one before it go on.
func (r *Repository) RemoveSetting(ctx context.Context, companyID, actorID int64, kind string, id int64) error {
	table, same := "company_tax_identities", ""
	if kind == "account" {
		table, same = "tax_account_mappings", " AND b.category=gone.category"
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, companyID); err != nil {
			return err
		}
		var before int64
		var from time.Time
		var until *time.Time
		err := tx.QueryRow(ctx, `SELECT gone.effective_from,gone.effective_to,COALESCE((SELECT b.id FROM `+table+` b WHERE b.company_id=gone.company_id AND b.effective_to=gone.effective_from-1`+same+`),0)
			FROM `+table+` gone WHERE gone.id=$1 AND gone.company_id=$2 AND gone.effective_from>CURRENT_DATE`, id, companyID).Scan(&from, &until, &before)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBegun
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE id=$1 AND company_id=$2`, id, companyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+table+` SET effective_to=$2 WHERE id=$1 AND company_id=$3`, before, until, companyID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "remove", Entity: table, EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"from": from.Format(time.DateOnly)}})
	})
}

// since ends the setting of a table that holds before a day, so that another one can begin then.
// where names the settings that exclude each other. It returns the id of one that begins on the
// very day, which is corrected instead, and refuses a day before the last one.
func since(ctx context.Context, tx pgx.Tx, table, where string, companyID int64, from time.Time, args ...any) (same int64, err error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, companyID); err != nil { // one after the other
		return 0, err
	}
	args = append([]any{companyID, from}, args...)
	var later bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(BOOL_OR(effective_from>$2::date),FALSE),COALESCE(MAX(id) FILTER (WHERE effective_from=$2::date),0) FROM `+table+` WHERE company_id=$1`+where, args...).Scan(&later, &same); err != nil {
		return 0, err
	}
	if later {
		return 0, ErrOverlap
	}
	if same != 0 {
		return same, nil
	}
	_, err = tx.Exec(ctx, `UPDATE `+table+` SET effective_to=$2::date-1 WHERE company_id=$1`+where+` AND effective_from<$2::date AND (effective_to IS NULL OR effective_to>=$2::date)`, args...)
	return 0, err
}

// SetIdentity stores who a company is for the tax office from a day on.
func (r *Repository) SetIdentity(ctx context.Context, companyID, actorID int64, in Identity) error {
	npwp, nitku := digits(in.NPWP, 15, 16), digits(in.NITKU, 22)
	switch {
	case strings.TrimSpace(in.LegalName) == "" || strings.TrimSpace(in.Address) == "":
		return invalid("Isi nama dan alamat terdaftar", "Enter the registered name and address")
	case npwp == "":
		return invalid("NPWP terdiri dari 15 atau 16 angka", "The tax number has 15 or 16 digits")
	case nitku == "":
		return invalid("NITKU terdiri dari 22 angka", "The NITKU has 22 digits")
	case in.From.IsZero():
		return invalid("Isi tanggal mulai berlaku", "Enter the day from which it holds")
	}
	if in.TransactionCode == "" {
		in.TransactionCode = "04"
	}
	if !slices.Contains(TransactionCodes, in.TransactionCode) {
		return invalid("Pilih kode transaksi", "Choose the transaction code")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var before bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT retail_in_total FROM company_tax_identities WHERE company_id=$1 AND effective_from<$2::date ORDER BY effective_from DESC LIMIT 1),FALSE)`, companyID, in.From).Scan(&before); err != nil {
			return err
		}
		if in.Retail != before && in.From.Day() != 1 {
			return invalid("Cara melaporkan penjualan kasir hanya dapat berubah pada tanggal 1; bulan yang bercampur tidak dapat dikunci", "How sales at the till are reported can only change on the first day of a month; a mixed month could not be locked")
		}
		same, err := since(ctx, tx, "company_tax_identities", "", companyID, in.From)
		if err != nil {
			return err
		}
		args := []any{companyID, strings.TrimSpace(in.LegalName), npwp, nitku, strings.TrimSpace(in.PKP), strings.TrimSpace(in.Address), in.From, actorID, in.Retail, in.Coretax, in.TransactionCode}
		if same != 0 {
			_, err = tx.Exec(ctx, `UPDATE company_tax_identities SET legal_name=$2,npwp=$3,nitku=$4,pkp_number=NULLIF($5,''),registered_address=$6,effective_from=$7,created_by=$8,retail_in_total=$9,coretax_numbers=$10,transaction_code=$11 WHERE company_id=$1 AND effective_from=$7::date`, args...)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO company_tax_identities(company_id,legal_name,npwp,nitku,pkp_number,registered_address,effective_from,created_by,retail_in_total,coretax_numbers,transaction_code) VALUES($1,$2,$3,$4,NULLIF($5,''),$6,$7,$8,$9,$10,$11)`, args...)
		}
		if err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "set", Entity: "company_tax_identity", EntityID: strconv.FormatInt(companyID, 10), Meta: map[string]any{"npwp": npwp, "nitku": nitku, "retail_in_total": in.Retail, "coretax_numbers": in.Coretax, "transaction_code": in.TransactionCode, "from": in.From.Format(time.DateOnly)}})
	})
}

// SetAccount stores where a category of tax is posted from a day on.
func (r *Repository) SetAccount(ctx context.Context, companyID, actorID int64, category string, accountID int64, from time.Time) error {
	if from.IsZero() {
		return invalid("Isi tanggal mulai berlaku", "Enter the day from which it holds")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var usable bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts a WHERE a.id=$2 AND `+taxAccounts+`)`, companyID, accountID).Scan(&usable); err != nil {
			return err
		}
		if !usable || !slices.Contains(Categories, category) {
			return invalid("Pilih akun aktif perusahaan ini", "Choose an active account of this company")
		}
		var posted string
		err := tx.QueryRow(ctx, `SELECT a.code FROM `+ledgerAccounts+` JOIN accounts a ON a.id=l.account_id WHERE l.category=$2 AND l.account_id<>$3`, companyID, category, accountID).Scan(&posted)
		if err == nil {
			return invalid("Buku besar memposting pajak ini ke akun "+posted+"; pilih akun itu, atau ubah pemetaan akun dahulu", "The ledger posts this tax to account "+posted+"; choose that one, or change the account mapping first")
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		same, err := since(ctx, tx, "tax_account_mappings", " AND category=$3", companyID, from, category)
		if err != nil {
			return err
		}
		if same != 0 {
			_, err = tx.Exec(ctx, `UPDATE tax_account_mappings SET account_id=$3,created_by=$4 WHERE id=$2 AND company_id=$1`, companyID, same, accountID, actorID)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO tax_account_mappings(company_id,category,account_id,effective_from,created_by) VALUES($1,$2,$3,$4::date,$5)`, companyID, category, accountID, from, actorID)
		}
		if err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "set", Entity: "tax_account_mapping", EntityID: category, Meta: map[string]any{"account_id": accountID, "from": from.Format(time.DateOnly)}})
	})
}

// taxAccounts says which accounts a of company $1 can take a tax: active ones that others do not
// add up in, on the balance sheet.
const taxAccounts = `(a.company_id=$1 OR a.company_id IS NULL) AND a.is_active AND a.type IN ('ASSET','LIABILITY') AND NOT EXISTS (SELECT 1 FROM accounts child WHERE child.parent_id=a.id)`

// AccountChoice is an account to choose.
type AccountChoice struct {
	ID         int64
	Code, Name string
}

// AccountChoices lists the accounts that a company can post tax to.
func (r *Repository) AccountChoices(ctx context.Context, companyID int64) ([]AccountChoice, error) {
	rows, err := r.pool.Query(ctx, `SELECT a.id,a.code,a.name FROM accounts a WHERE `+taxAccounts+` ORDER BY a.code`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[AccountChoice])
}

// writtenDigits says with how many digits the numbers of a range are written.
const writtenDigits = `COALESCE(digits,LENGTH(range_end::text))::int`

// AddRange stores numbers for tax invoices. No number may be given out twice, by any company and
// however it is split into a prefix and a number.
func (r *Repository) AddRange(ctx context.Context, companyID, actorID int64, prefix string, start, end int64, from time.Time) error {
	prefix = strings.TrimSpace(prefix)
	switch {
	case prefix == "" || len(prefix) > 40:
		return invalid("Isi awalan nomor", "Enter the prefix of the numbers")
	case start < 1 || end < start || end > 1e15:
		return invalid("Nomor akhir harus sama dengan atau lebih besar dari nomor awal", "The last number has to be at least the first one")
	case from.IsZero():
		return invalid("Isi tanggal mulai berlaku", "Enter the day from which it holds")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('tax_invoice_number_ranges'))`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO tax_invoice_number_ranges(company_id,prefix,range_start,range_end,next_number,effective_from,created_by,digits)
			SELECT $1,$2,$3,$4,$3,$5::date,$6,LENGTH(($4::bigint)::text) WHERE NOT EXISTS (SELECT 1 FROM (SELECT prefix,range_start,range_end,prefix||LPAD(range_start::text,`+writtenDigits+`,'0') AS first,prefix||LPAD(range_end::text,`+writtenDigits+`,'0') AS last FROM tax_invoice_number_ranges) n
				WHERE n.prefix=$2 AND n.range_start<=$4 AND n.range_end>=$3 OR LENGTH(n.last)=LENGTH($2::text||$4::bigint) AND n.first COLLATE "C"<=$2::text||$4::bigint AND n.last COLLATE "C">=$2::text||LPAD(($3::bigint)::text,LENGTH(($4::bigint)::text),'0'))`, companyID, prefix, start, end, from, actorID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Sebagian nomor ini sudah terdaftar", "Some of these numbers are registered already")
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "add", Entity: "tax_invoice_number_range", EntityID: prefix, Meta: map[string]any{"start": start, "end": end}})
	})
}

// EndRange gives out no more numbers of a range from now on. Numbers of which none was used are
// free again.
func (r *Repository) EndRange(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var start, next int64
		err := tx.QueryRow(ctx, `SELECT range_start,next_number FROM tax_invoice_number_ranges WHERE id=$1 AND company_id=$2 AND next_number<=range_end FOR UPDATE`, id, companyID).Scan(&start, &next)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidInput
		}
		if err != nil {
			return err
		}
		if next == start {
			_, err = tx.Exec(ctx, `DELETE FROM tax_invoice_number_ranges WHERE id=$1 AND company_id=$2`, id, companyID)
		} else {
			_, err = tx.Exec(ctx, `UPDATE tax_invoice_number_ranges SET range_end=next_number-1 WHERE id=$1 AND company_id=$2`, id, companyID)
		}
		if err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "end", Entity: "tax_invoice_number_range", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"used": next - start}})
	})
}

var plainCode = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._()-]{0,39}$`)

// basisPoints reads a percentage with up to two decimals.
func basisPoints(percent string) (int64, bool) {
	value, err := shared.ParseAmount(strings.TrimSuffix(strings.TrimSpace(percent), "%"))
	bps := int64(value*100 + 0.5)
	return bps, err == nil && value > 0 && value < 100 && value*100-float64(bps) < 1e-6 && float64(bps)-value*100 < 1e-6
}

// AddRule stores a version of rates and codes. Nothing uses it until somebody else reviews it.
func (r *Repository) AddRule(ctx context.Context, companyID int64, in NewRule) error {
	switch {
	case !plainCode.MatchString(in.Version):
		return invalid("Isi kode versi dengan huruf, angka, titik, atau tanda hubung", "Enter a code for the version: letters, digits, dots or hyphens")
	case !strings.HasPrefix(in.SourceURL, "https://"):
		return invalid("Isi alamat https:// sumber resmi", "Enter the https:// address of the official source")
	case in.From.IsZero() || in.Until != nil && in.Until.Before(in.From):
		return invalid("Periksa tanggal berlakunya", "Check the days between which it holds")
	case len(in.Lines) == 0:
		return invalid("Isi paling sedikit satu tarif", "Enter at least one rate")
	}
	rates, without := make([]int64, len(in.Lines)), make([]*int64, len(in.Lines))
	for i, line := range in.Lines {
		bps, ok := basisPoints(line.Percent)
		if !ok {
			return invalid(fmt.Sprintf("Baris %d: tarif antara 0 dan 100 persen, dengan paling banyak dua desimal", i+1), fmt.Sprintf("Line %d: a rate between 0 and 100 percent, with at most two decimals", i+1))
		}
		if rates[i] = bps; strings.TrimSpace(line.Name) == "" || !plainCode.MatchString(line.Code) {
			return invalid(fmt.Sprintf("Baris %d: isi kode dan nama", i+1), fmt.Sprintf("Line %d: enter a code and a name", i+1))
		}
		if in.Kind == RuleWithholding && line.Article != "PPh23" && line.Article != "PPh4(2)" {
			return invalid(fmt.Sprintf("Baris %d: pilih pasal", i+1), fmt.Sprintf("Line %d: choose the article", i+1))
		}
		if in.Kind != RuleWithholding && (line.WithoutID != "" || line.WithInvoice) {
			return invalid(fmt.Sprintf("Baris %d: tarif tanpa NPWP dan pemotongan bersama faktur hanya untuk pemotongan", i+1), fmt.Sprintf("Line %d: a rate without a tax number, and with the invoice, are for tax that is withheld", i+1))
		}
		if line.WithoutID != "" {
			higher, ok := basisPoints(line.WithoutID)
			if !ok || higher < bps {
				return invalid(fmt.Sprintf("Baris %d: tarif tanpa NPWP tidak lebih rendah daripada tarifnya", i+1), fmt.Sprintf("Line %d: the rate without a tax number is not lower than the rate", i+1))
			}
			without[i] = &higher
		}
	}
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,effective_to,source_url,source_checksum,created_by) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`, in.Kind, in.Version, in.From, in.Until, in.SourceURL, in.Checksum, in.ActorID).Scan(&id); err != nil {
			return err
		}
		for i, line := range in.Lines {
			var err error
			switch in.Kind {
			case RuleVAT:
				_, err = tx.Exec(ctx, `WITH rate AS (INSERT INTO tax_vat_rates(rule_version_id,code,name,rate_bps) VALUES($1,$2,$3,$4) RETURNING id)
					INSERT INTO tax_codes(rule_version_id,code,name,tax_kind,official_object_code,vat_rate_id) SELECT $1,$2||s.suffix,$3,s.kind,NULLIF($5,''),rate.id FROM rate,(VALUES('-OUT','VAT_OUTPUT'),('-IN','VAT_INPUT')) s(suffix,kind)`, id, line.Code, line.Name, rates[i], line.ObjectCode)
			case RuleWithholding:
				_, err = tx.Exec(ctx, `WITH kind AS (INSERT INTO tax_withholding_types(rule_version_id,code,article,name,recognition_event,rate_bps,no_tax_id_rate_bps) VALUES($1,$2,$3,$4,CASE WHEN $8 THEN 'INVOICE' ELSE 'PAYMENT' END,$5,$7) RETURNING id)
					INSERT INTO tax_codes(rule_version_id,code,name,tax_kind,official_object_code,withholding_type_id) SELECT $1,$2,$4,$3,NULLIF($6,''),id FROM kind`, id, line.Code, line.Article, line.Name, rates[i], line.ObjectCode, without[i], line.WithInvoice)
			default:
				err = ErrInvalidInput
			}
			if err != nil {
				return err
			}
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: in.ActorID, Action: "add", Entity: "tax_rule", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"kind": in.Kind, "version": in.Version, "from": in.From.Format(time.DateOnly), "source": in.SourceURL, "sha256": in.Checksum}})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return invalid("Kode versi atau kode tarif ini sudah dipakai", "This code of the version or of a rate is taken")
	}
	return err
}

// ReviewRule lets a rule count. Another one that was open until now ends the day before.
func (r *Repository) ReviewRule(ctx context.Context, companyID, actorID, id int64) error {
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('tax_rule_versions'))`); err != nil {
			return err
		}
		var kind string
		var author int64
		var from time.Time
		err := tx.QueryRow(ctx, `SELECT rule_kind,created_by,effective_from FROM tax_rule_versions WHERE id=$1 AND reviewed_at IS NULL FOR UPDATE`, id).Scan(&kind, &author, &from)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReviewed
		}
		if err != nil {
			return err
		}
		if author == actorID {
			return ErrSamePerson
		}
		if _, err := tx.Exec(ctx, `UPDATE tax_rule_versions SET planned_to=CASE WHEN shortened_by IS NULL THEN effective_to ELSE planned_to END,shortened_by=$3,effective_to=$2::date-1 WHERE rule_kind=$1 AND reviewed_at IS NOT NULL AND effective_from<$2::date AND (effective_to IS NULL OR effective_to>=$2::date)`, kind, from, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tax_rule_versions SET reviewed_by=$2,reviewed_at=NOW() WHERE id=$1`, id, actorID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "review", Entity: "tax_rule", EntityID: strconv.FormatInt(id, 10)})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23P01" {
		return ErrOverlap
	}
	return err
}

// DeleteRule drops a rule that nobody has reviewed, or that has not begun; the one that it
// ended goes on then.
func (r *Repository) DeleteRule(ctx context.Context, companyID, actorID, id int64) error {
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('tax_rule_versions'))`); err != nil {
			return err
		}
		var version, kind string
		var reviewed bool
		err := tx.QueryRow(ctx, `SELECT version_code,rule_kind,reviewed_at IS NOT NULL FROM tax_rule_versions WHERE id=$1 AND (reviewed_at IS NULL OR effective_from>CURRENT_DATE) FOR UPDATE`, id).Scan(&version, &kind, &reviewed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReviewed
		}
		if err != nil {
			return err
		}
		// Codes first: they refer to the rates.
		if _, err := tx.Exec(ctx, `DELETE FROM tax_codes WHERE rule_version_id=$1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tax_withholding_types WHERE rule_version_id=$1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tax_vat_rates WHERE rule_version_id=$1`, id); err != nil {
			return err
		}
		// The one that it ended goes on: until the end that was entered for it, or the day before the next one.
		var ended *int64
		var planned *time.Time
		if err := tx.QueryRow(ctx, `SELECT MIN(id),MIN(planned_to) FROM tax_rule_versions WHERE shortened_by=$1`, id).Scan(&ended, &planned); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tax_rule_versions WHERE id=$1`, id); err != nil {
			return err
		}
		if ended != nil {
			if _, err := tx.Exec(ctx, `UPDATE tax_rule_versions r SET effective_to=LEAST($2::date,n.effective_from-1),shortened_by=n.id,planned_to=CASE WHEN n.id IS NOT NULL THEN $2::date END
				FROM (SELECT 1) one LEFT JOIN (SELECT x.id,x.effective_from FROM tax_rule_versions x WHERE x.rule_kind=$3 AND x.reviewed_at IS NOT NULL AND x.effective_from>(SELECT effective_from FROM tax_rule_versions WHERE id=$1) AND x.effective_from<=COALESCE($2::date,'infinity') ORDER BY x.effective_from LIMIT 1) n ON TRUE
				WHERE r.id=$1`, *ended, planned, kind); err != nil {
				return err
			}
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "delete", Entity: "tax_rule", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"version": version, "reviewed": reviewed}})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return ErrReviewed // something uses it
	}
	return err
}
