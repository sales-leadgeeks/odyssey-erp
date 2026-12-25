package expenses

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Modules of the journal entries of this package.
const (
	claimModule   = "HR.EXPENSE"
	paymentModule = "HR.EXPENSE.PAYMENT"
)

// Audit actions of the ledger side.
const (
	ActionPosted      = "EXPENSE_POSTED"
	ActionWithdrawn   = "EXPENSE_WITHDRAWN"
	ActionSettled     = "EXPENSE_SETTLED"
	ActionUnsettled   = "EXPENSE_SETTLEMENT_UNDONE"
	ActionPaid        = "EXPENSE_PAID"
	ActionPaymentUndo = "EXPENSE_PAYMENT_UNDONE"
	ActionSettings    = "EXPENSE_SETTINGS"
)

var (
	errNotConfigured = shared.NewValidationError("", "Pilih dahulu akun utang kepada karyawan di pengaturan halaman ini / First choose the account for what is owed to employees in the settings of this page")
	errOwnClaim      = shared.NewValidationError("", "Klaim sendiri harus dicatat dan dibayar orang lain / Somebody else has to post and pay your own claim")
	errCurrency      = shared.NewValidationError("", "Klaim dalam rupiah hanya dapat dicatat di pembukuan rupiah / Claims in rupiah can only be posted in books kept in rupiah")
	errAccount       = shared.NewValidationError("", "Pilih akun yang aktif dari perusahaan ini / Choose an active account of this company")
	errBank          = shared.NewValidationError("", "Pilih rekening bank dalam rupiah / Choose a bank account in rupiah")
	errDay           = shared.NewValidationError("", "Isi harinya, paling lambat hari ini / Enter the day, today at the latest")
	errChanged       = shared.NewValidationError("", "Status klaim ini sudah berubah; muat ulang halaman / The state of this claim has changed; reload the page")
	errEither        = shared.NewValidationError("", "Pilih klaimnya atau isi harinya, bukan keduanya / Choose the claims or enter the day, not both")
	errNoClaims      = shared.NewValidationError("", "Pilih klaimnya / Choose the claims")
	errWhy           = shared.NewValidationError("", "Tulis alasannya / Say why")
)

// Ledger posts and reverses journal entries. *journals.Service is one.
type Ledger interface {
	PostJournalInTx(ctx context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error)
	ReverseSourceInTx(ctx context.Context, tx pgx.Tx, in journals.SourceReversal) (journals.JournalEntry, error)
}

// SetLedger connects the ledger. Without it approved claims are not posted.
func (s *Service) SetLedger(ledger Ledger) { s.ledger = ledger }

// Choice is an account, a bank account or a category to choose from.
type Choice struct {
	ID   int64
	Name string
}

// Category is what a claim is for, and the account that bears it.
type Category struct {
	ID, AccountID int64
	Name, Account string
	Active        bool
}

// Open is an approved claim that is not paid yet.
type Open struct {
	ID               int64
	Employee, Number string
	ClaimDate        time.Time
	Category, About  string
	Amount           string
	DocumentID       *int64
	PostedOn         *time.Time
	AccountID        int64 // of the category, 0 for none
	Own              bool  // of the user who looks
	Currency         string
}

// Payment is money that went to employees for their claims.
type Payment struct {
	ID         int64
	PaidOn     time.Time
	Bank       string
	Amount     string
	Claims     string
	By         string
	UndoneAt   *time.Time
	UndoneWhy  *string
	UndoneName *string
}

// Books is what the page for posting and paying shows.
type Books struct {
	Payable    int64
	Categories []Category
	Accounts   []Choice
	Payables   []Choice
	Banks      []Choice
	Post, Pay  []Open // not posted yet, and posted but not paid
	// How many of them there are, more than are shown at once.
	PostTotal, PayTotal int64
	PostSum             string // of the claims that are not posted
	Payments            []Payment
	Settlements         []Settlement
}

// Settlement is claims that somebody marked as paid another way together.
type Settlement struct {
	At       time.Time
	Claims   int64
	Amount   string
	By, Note string
}

// Key names the settlement when it is taken back.
func (s Settlement) Key() string { return s.At.UTC().Format(time.RFC3339Nano) }

// How many claims the page shows at once. Each to post has a list of accounts.
const (
	shownToPost = 50
	shownToPay  = 500
)

// own is the condition that a claim c of an employee e is that of user $2: linked to them now, or handed
// in by them, whatever has happened to the link since.
const own = `(e.user_id IS NOT DISTINCT FROM $2::bigint OR EXISTS (SELECT 1 FROM approval_requests q WHERE q.id=c.approval_request_id AND q.requester_id=$2))`

func rowsOf[T any](ctx context.Context, q db, query string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// Books reads what is approved and not paid, the latest payments, and the settings of a company.
func (s *Service) Books(ctx context.Context, companyID, userID int64) (b Books, err error) {
	if err = s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT x.payable_account_id FROM expense_settings x JOIN accounts a ON a.id=x.payable_account_id AND a.is_active WHERE x.company_id=$1),0),
			COUNT(*) FILTER (WHERE posted_on IS NULL),COUNT(*) FILTER (WHERE posted_on IS NOT NULL),COALESCE(SUM(amount) FILTER (WHERE posted_on IS NULL),0)::text
		FROM hr_expense_claims WHERE company_id=$1 AND status='APPROVED' AND payment_id IS NULL AND settled_at IS NULL`, companyID).Scan(&b.Payable, &b.PostTotal, &b.PayTotal, &b.PostSum); err != nil {
		return b, err
	}
	var errs [8]error
	b.Categories, errs[0] = rowsOf[Category](ctx, s.pool, `SELECT c.id,c.account_id,c.name,a.code||' '||a.name||CASE WHEN a.is_active THEN '' ELSE ' (nonaktif / inactive)' END,c.is_active FROM expense_categories c JOIN accounts a ON a.id=c.account_id WHERE c.company_id=$1 ORDER BY NOT c.is_active,LOWER(c.name)`, companyID)
	b.Accounts, errs[1] = rowsOf[Choice](ctx, s.pool, `SELECT id,code||' '||name FROM accounts WHERE is_active AND type IN ('EXPENSE','ASSET') AND (company_id=$1 OR company_id IS NULL) ORDER BY type DESC,code`, companyID)
	b.Payables, errs[2] = rowsOf[Choice](ctx, s.pool, `SELECT id,code||' '||name FROM accounts WHERE is_active AND type='LIABILITY' AND (company_id=$1 OR company_id IS NULL) ORDER BY code`, companyID)
	b.Banks, errs[3] = rowsOf[Choice](ctx, s.pool, `SELECT b.id,b.name||' · '||b.account_number FROM bank_accounts b JOIN accounts a ON a.id=b.gl_account_id AND a.is_active WHERE b.company_id=$1 AND b.is_active AND b.currency='IDR' ORDER BY b.name,b.id`, companyID)
	const open = `SELECT c.id,e.name,e.employee_number,c.claim_date,c.category,c.description,c.amount::text,c.document_id,c.posted_on,COALESCE(k.account_id,0),` + own + `,c.currency::text
		FROM hr_expense_claims c JOIN hr_employees e ON e.id=c.employee_id LEFT JOIN expense_categories k ON k.company_id=c.company_id AND k.is_active AND LOWER(TRIM(k.name))=LOWER(TRIM(c.category))
		WHERE c.company_id=$1 AND c.status='APPROVED' AND c.payment_id IS NULL AND c.settled_at IS NULL AND (c.posted_on IS NOT NULL)=$3 ORDER BY c.claim_date,c.id LIMIT $4`
	b.Post, errs[4] = rowsOf[Open](ctx, s.pool, open, companyID, userID, false, shownToPost)
	b.Pay, errs[6] = rowsOf[Open](ctx, s.pool, open, companyID, userID, true, shownToPay)
	b.Payments, errs[5] = rowsOf[Payment](ctx, s.pool, `SELECT p.id,p.paid_on,b.name,p.amount::text,
			COALESCE((SELECT STRING_AGG(e.name||' '||c.amount::text,', ' ORDER BY c.id) FROM hr_expense_claims c JOIN hr_employees e ON e.id=c.employee_id WHERE c.payment_id=p.id),''),
			COALESCE(NULLIF(u.name,''),u.email),p.undone_at,p.undone_reason,(SELECT COALESCE(NULLIF(x.name,''),x.email) FROM users x WHERE x.id=p.undone_by)
		FROM expense_payments p JOIN bank_accounts b ON b.id=p.bank_account_id JOIN users u ON u.id=p.created_by WHERE p.company_id=$1 ORDER BY p.id DESC LIMIT 50`, companyID)
	b.Settlements, errs[7] = rowsOf[Settlement](ctx, s.pool, `SELECT c.settled_at,COUNT(*),SUM(c.amount)::text,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=c.settled_by),''),c.settled_note
		FROM hr_expense_claims c WHERE c.company_id=$1 AND c.settled_at IS NOT NULL GROUP BY c.settled_at,c.settled_by,c.settled_note ORDER BY c.settled_at DESC LIMIT 20`, companyID)
	return b, errors.Join(errs[:]...)
}

// Categories lists the names that employees choose from; without any they write what they like.
func (s *Service) Categories(ctx context.Context, companyID int64) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT TRIM(name) FROM expense_categories WHERE company_id=$1 AND is_active ORDER BY LOWER(name)`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// account is the condition that account $2 is an active one of company $1, or a shared one.
const accountExists = `SELECT EXISTS (SELECT 1 FROM accounts WHERE id=$2 AND is_active AND type::text=ANY($3) AND (company_id=$1 OR company_id IS NULL))`

func checkAccount(ctx context.Context, tx pgx.Tx, companyID, accountID int64, kinds ...string) error {
	var ok bool
	if err := tx.QueryRow(ctx, accountExists, companyID, accountID, kinds).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errAccount
	}
	return nil
}

// SetPayable chooses the account for what a company owes its employees for claims. Claims are posted from
// then on.
func (s *Service) SetPayable(ctx context.Context, companyID, actorID, accountID int64) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if err := checkAccount(ctx, tx, companyID, accountID, "LIABILITY"); err != nil {
			return err
		}
		var rupiah bool
		var before int64
		if err := tx.QueryRow(ctx, `SELECT base_currency='IDR',COALESCE((SELECT payable_account_id FROM expense_settings WHERE company_id=$1),0) FROM companies WHERE id=$1`, companyID).Scan(&rupiah, &before); err != nil {
			return err
		}
		if !rupiah {
			return errCurrency
		}
		if _, err := tx.Exec(ctx, `INSERT INTO expense_settings(company_id,payable_account_id,updated_by) VALUES($1,$2,$3) ON CONFLICT (company_id) DO UPDATE SET payable_account_id=$2,updated_by=$3,updated_at=NOW()`, companyID, accountID, actorID); err != nil {
			return err
		}
		return s.ledgerAudit(ctx, tx, companyID, actorID, ActionSettings, "expense_settings", companyID, map[string]any{"payable_account_id": accountID, "before": before})
	})
}

// SaveCategory adds a category, or changes the one of the same name.
func (s *Service) SaveCategory(ctx context.Context, companyID, actorID int64, name string, accountID int64, active bool) error {
	if name = strings.TrimSpace(name); name == "" || len([]rune(name)) > MaxCategoryLen {
		return shared.NewValidationError("", "Isi nama kategorinya / Enter the name of the category")
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if active { // one whose account is gone can still be hidden
			if err := checkAccount(ctx, tx, companyID, accountID, "EXPENSE", "ASSET"); err != nil {
				return err
			}
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO expense_categories(company_id,name,account_id,is_active) VALUES($1,$2,$3,$4) ON CONFLICT (company_id,LOWER(TRIM(name))) DO UPDATE SET name=$2,account_id=$3,is_active=$4 RETURNING id`, companyID, name, accountID, active).Scan(&id); err != nil {
			return err
		}
		return s.ledgerAudit(ctx, tx, companyID, actorID, ActionSettings, "expense_category", id, map[string]any{"category": name, "account_id": accountID, "active": active})
	})
}

// posting is a claim that is locked for the ledger.
type posting struct {
	ID, CompanyID     int64
	Own, Base         bool // of whoever acts, and in the currency of the books
	Employee, Status  string
	Category, Amount  string
	Currency          string
	Number            int
	PostedOn          *time.Time
	PaymentID         *int64
	ClaimDate         time.Time
	Payable, Expenses int64 // of the settings, 0 for none
}

func lockClaim(ctx context.Context, tx pgx.Tx, companyID, actorID, claimID int64) (p posting, err error) {
	err = tx.QueryRow(ctx, `SELECT c.id,c.company_id,`+own+`,c.currency=b.base_currency,e.name,CASE WHEN c.settled_at IS NULL THEN c.status ELSE 'SETTLED' END,c.category,c.amount::text,c.currency::text,c.posting,c.posted_on,c.payment_id,c.claim_date,
			COALESCE(c.payable_account_id,(SELECT x.payable_account_id FROM expense_settings x JOIN accounts a ON a.id=x.payable_account_id AND a.is_active WHERE x.company_id=c.company_id),0),
			COALESCE((SELECT k.account_id FROM expense_categories k JOIN accounts a ON a.id=k.account_id AND a.is_active WHERE k.company_id=c.company_id AND k.is_active AND LOWER(TRIM(k.name))=LOWER(TRIM(c.category))),0)
		FROM hr_expense_claims c JOIN hr_employees e ON e.id=c.employee_id JOIN companies b ON b.id=c.company_id WHERE c.id=$3 AND c.company_id=$1 FOR UPDATE OF c`, companyID, actorID, claimID).
		Scan(&p.ID, &p.CompanyID, &p.Own, &p.Base, &p.Employee, &p.Status, &p.Category, &p.Amount, &p.Currency, &p.Number, &p.PostedOn, &p.PaymentID, &p.ClaimDate, &p.Payable, &p.Expenses)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrClaimNotFound
	}
	return p, err
}

func (p posting) source() uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "%s:%d:%d", claimModule, p.ID, p.Number))
}

// post books a claim: the expense against what is owed to the employee.
func (s *Service) post(ctx context.Context, tx pgx.Tx, p posting, actorID, accountID int64, day time.Time) error {
	switch {
	case s.ledger == nil, p.Payable == 0:
		return errNotConfigured
	case p.Status != StatusApproved || p.PostedOn != nil:
		return errChanged
	case p.Own:
		return errOwnClaim
	case !p.Base:
		return errCurrency
	case day.IsZero() || day.After(shared.BusinessToday()):
		return errDay
	}
	if accountID == 0 {
		accountID = p.Expenses
	}
	if err := checkAccount(ctx, tx, p.CompanyID, accountID, "EXPENSE", "ASSET"); err != nil {
		return err
	}
	amount, err := fx.ParseDecimal(p.Amount)
	if err != nil {
		return err
	}
	period, err := openPeriod(ctx, tx, p.CompanyID, day)
	if err != nil {
		return err
	}
	p.Number++
	if _, err := s.ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: p.CompanyID, PeriodID: period, Date: day, SourceModule: claimModule, SourceID: p.source(), Memo: fmt.Sprintf("Expense claim %d %s: %s", p.ID, p.Employee, p.Category), PostedBy: actorID, OpenPeriodOnly: true,
		Lines: []journals.PostingLineInput{{AccountID: accountID, DebitDecimal: amount}, {AccountID: p.Payable, CreditDecimal: amount}}}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE hr_expense_claims SET posted_on=$2,posted_by=$3,posting=$4,payable_account_id=$5,updated_at=NOW() WHERE id=$1`, p.ID, day, actorID, p.Number, p.Payable); err != nil {
		return err
	}
	return s.ledgerAudit(ctx, tx, p.CompanyID, actorID, ActionPosted, entity, p.ID, map[string]any{"account_id": accountID, "day": day.Format(time.DateOnly), "amount": p.Amount})
}

// Post books an approved claim on a day; accountID replaces the account of its category unless it is 0.
func (s *Service) Post(ctx context.Context, companyID, claimID, actorID, accountID int64, day time.Time) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := lockClaim(ctx, tx, companyID, actorID, claimID)
		if err != nil {
			return err
		}
		return s.post(ctx, tx, p, actorID, accountID, day)
	})
}

// postApproved books a claim with its approval if everything for that is known. If not, it waits on the
// page: a decision must not fail because of an account.
func (s *Service) postApproved(ctx context.Context, tx pgx.Tx, companyID, claimID, actorID int64) {
	if s.ledger == nil {
		return
	}
	err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
		p, err := lockClaim(ctx, tx, companyID, actorID, claimID)
		if err != nil || p.Payable == 0 || p.Expenses == 0 {
			return err
		}
		return s.post(ctx, tx, p, actorID, 0, shared.BusinessToday())
	})
	if err != nil {
		slog.WarnContext(ctx, "an approved expense claim was not posted", slog.Int64("claim_id", claimID), slog.Any("error", err))
	}
}

// Settle marks claims as paid another way, such as before this page existed: the chosen ones, or all that were
// approved until a day. They reach no ledger here, because they are in it already. As with paying, nobody
// does that for their own; "all until" passes over those. It returns how many claims they were, and their sum.
func (s *Service) Settle(ctx context.Context, companyID, actorID int64, claims []int64, until time.Time, reason string) (count int64, amount string, err error) {
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "" || len(reason) > 500:
		return 0, "", errWhy
	case len(claims) == 0 && until.IsZero():
		return 0, "", errNoClaims
	case len(claims) > 0 && !until.IsZero():
		return 0, "", errEither
	case until.After(shared.BusinessToday()):
		return 0, "", errDay
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var mine bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr_expense_claims c JOIN hr_employees e ON e.id=c.employee_id WHERE c.company_id=$1 AND c.id=ANY($3) AND `+own+`)`, companyID, actorID, append([]int64{}, claims...)).Scan(&mine); err != nil {
			return err
		}
		if mine {
			return errOwnClaim
		}
		rows, err := tx.Query(ctx, `UPDATE hr_expense_claims x SET settled_at=NOW(),settled_by=$2,settled_note=$3,updated_at=NOW()
			FROM hr_expense_claims c JOIN hr_employees e ON e.id=c.employee_id WHERE x.id=c.id AND c.company_id=$1 AND x.status='APPROVED' AND x.posted_on IS NULL AND x.settled_at IS NULL AND NOT `+own+`
				AND CASE WHEN CARDINALITY($4::bigint[])>0 THEN c.id=ANY($4) ELSE (c.decided_at AT TIME ZONE 'Asia/Jakarta')::date<=$5::date END RETURNING x.id`, companyID, actorID, reason, append([]int64{}, claims...), until)
		if err != nil {
			return err
		}
		settled, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if len(settled) == 0 {
			return errChanged
		}
		for _, id := range settled {
			if err := s.ledgerAudit(ctx, tx, companyID, actorID, ActionSettled, entity, id, map[string]any{"reason": reason}); err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, `SELECT COUNT(*),SUM(amount)::text FROM hr_expense_claims WHERE company_id=$1 AND id=ANY($2)`, companyID, settled).Scan(&count, &amount)
	})
	return count, amount, err
}

// Unsettle takes back what somebody marked as paid another way by mistake.
func (s *Service) Unsettle(ctx context.Context, companyID, actorID int64, at time.Time, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 500 {
		return errWhy
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE hr_expense_claims SET settled_at=NULL,settled_by=NULL,settled_note=NULL,updated_at=NOW() WHERE company_id=$1 AND settled_at=$2 RETURNING id`, companyID, at)
		if err != nil {
			return err
		}
		claims, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if len(claims) == 0 {
			return errChanged
		}
		for _, id := range claims {
			if err := s.ledgerAudit(ctx, tx, companyID, actorID, ActionUnsettled, entity, id, map[string]any{"reason": reason}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Withdraw ends an approved claim that is not paid, and takes its entry back.
func (s *Service) Withdraw(ctx context.Context, companyID, claimID, actorID int64, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 500 {
		return errWhy
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := lockClaim(ctx, tx, companyID, actorID, claimID)
		if err != nil {
			return err
		}
		if p.Status != StatusApproved || p.PaymentID != nil {
			return errChanged
		}
		if p.PostedOn != nil {
			if err := s.takeBack(ctx, tx, companyID, actorID, claimModule, p.source(), fmt.Sprintf("Expense claim %d withdrawn: %s", p.ID, reason)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE hr_expense_claims SET status='CANCELLED',posted_on=NULL,posted_by=NULL,payable_account_id=NULL,updated_at=NOW() WHERE id=$1`, claimID); err != nil {
			return err
		}
		return s.ledgerAudit(ctx, tx, companyID, actorID, ActionWithdrawn, entity, claimID, map[string]any{"reason": reason, "posted": p.PostedOn != nil})
	})
}

func paymentSource(id int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "%s:%d", paymentModule, id))
}

// Pay records that money left a bank account for claims that are posted. It is one entry, as it is one
// line on the statement of the bank.
func (s *Service) Pay(ctx context.Context, companyID, actorID, bankAccountID int64, claims []int64, day time.Time) error {
	claims = slices.Compact(slices.Sorted(slices.Values(claims)))
	if len(claims) == 0 || len(claims) > 500 {
		return errNoClaims
	}
	if day.IsZero() || day.After(shared.BusinessToday()) {
		return errDay
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if s.ledger == nil {
			return errNotConfigured
		}
		total := fx.MustDecimal("0")
		payable := map[int64]fx.Decimal{}
		for _, id := range claims { // in this order, so that two payments do not wait for each other
			p, err := lockClaim(ctx, tx, companyID, actorID, id)
			if err != nil {
				return err
			}
			switch {
			case p.Status != StatusApproved || p.PostedOn == nil || p.PaymentID != nil:
				return errChanged
			case p.Own:
				return errOwnClaim
			case p.Currency != "IDR":
				return errBank
			case day.Before(*p.PostedOn):
				return shared.NewValidationError("", "Hari pembayaran sebelum klaimnya dicatat / The day of the payment is before a claim was posted")
			}
			amount, err := fx.ParseDecimal(p.Amount)
			if err != nil {
				return err
			}
			total = total.Add(amount)
			owed, ok := payable[p.Payable]
			if !ok {
				owed = fx.MustDecimal("0")
			}
			payable[p.Payable] = owed.Add(amount)
		}
		var bank int64
		err := tx.QueryRow(ctx, `SELECT b.gl_account_id FROM bank_accounts b JOIN accounts a ON a.id=b.gl_account_id AND a.is_active WHERE b.id=$2 AND b.company_id=$1 AND b.is_active AND b.currency='IDR'`, companyID, bankAccountID).Scan(&bank)
		if errors.Is(err, pgx.ErrNoRows) {
			return errBank
		}
		if err != nil {
			return err
		}
		period, err := openPeriod(ctx, tx, companyID, day)
		if err != nil {
			return err
		}
		var payment int64
		if err := tx.QueryRow(ctx, `INSERT INTO expense_payments(company_id,bank_account_id,paid_on,amount,created_by) VALUES($1,$2,$3,$4::numeric,$5) RETURNING id`, companyID, bankAccountID, day, total.String(), actorID).Scan(&payment); err != nil {
			return err
		}
		lines := make([]journals.PostingLineInput, 0, len(payable)+1)
		for account, amount := range payable {
			lines = append(lines, journals.PostingLineInput{AccountID: account, DebitDecimal: amount})
		}
		slices.SortFunc(lines, func(a, b journals.PostingLineInput) int { return int(a.AccountID - b.AccountID) })
		lines = append(lines, journals.PostingLineInput{AccountID: bank, CreditDecimal: total})
		if _, err := s.ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: companyID, PeriodID: period, Date: day, SourceModule: paymentModule, SourceID: paymentSource(payment), Memo: fmt.Sprintf("Expense claims paid, payment %d", payment), PostedBy: actorID, OpenPeriodOnly: true, Lines: lines}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE hr_expense_claims SET payment_id=$2,updated_at=NOW() WHERE id=ANY($1)`, claims, payment); err != nil {
			return err
		}
		return s.ledgerAudit(ctx, tx, companyID, actorID, ActionPaid, "expense_payment", payment, map[string]any{"claims": claims, "day": day.Format(time.DateOnly), "bank_account_id": bankAccountID, "amount": total.String()})
	})
}

// UndoPayment takes back a payment that was recorded by mistake; its claims can be paid again.
func (s *Service) UndoPayment(ctx context.Context, companyID, paymentID, actorID int64, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 500 {
		return errWhy
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE expense_payments SET undone_by=$3,undone_at=NOW(),undone_reason=$4 WHERE id=$2 AND company_id=$1 AND undone_at IS NULL`, companyID, paymentID, actorID, reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errChanged
		}
		if _, err := tx.Exec(ctx, `UPDATE hr_expense_claims SET payment_id=NULL,updated_at=NOW() WHERE payment_id=$1`, paymentID); err != nil {
			return err
		}
		if err := s.takeBack(ctx, tx, companyID, actorID, paymentModule, paymentSource(paymentID), fmt.Sprintf("Payment %d of expense claims undone: %s", paymentID, reason)); err != nil {
			return err
		}
		return s.ledgerAudit(ctx, tx, companyID, actorID, ActionPaymentUndo, "expense_payment", paymentID, map[string]any{"reason": reason})
	})
}

func (s *Service) takeBack(ctx context.Context, tx pgx.Tx, companyID, actorID int64, module string, source uuid.UUID, memo string) error {
	if s.ledger == nil {
		return errNotConfigured
	}
	day := shared.BusinessToday()
	period, err := openPeriod(ctx, tx, companyID, day)
	if err != nil {
		return err
	}
	_, err = s.ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: companyID, SourceModule: module, SourceID: source, PeriodID: period, Date: day, Memo: memo, PostedBy: actorID})
	return err
}

// openPeriod returns the month that a company can post a day to.
func openPeriod(ctx context.Context, tx pgx.Tx, companyID int64, day time.Time) (int64, error) {
	period, err := banking.OpenPeriod(ctx, tx, companyID, day)
	if errors.Is(err, accountingshared.ErrInvalidPeriod) {
		text := day.Format(time.DateOnly)
		return 0, shared.NewValidationError("", "Tidak ada periode akuntansi yang terbuka untuk "+text+" / No accounting period is open for "+text)
	}
	return period, err
}

func (s *Service) inTx(ctx context.Context, do func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) ledgerAudit(ctx context.Context, tx pgx.Tx, companyID, actorID int64, action, of string, id int64, meta map[string]any) error {
	if s.audit == nil {
		return errAuditNotConfigured
	}
	return s.audit.RecordTx(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: of, EntityID: fmt.Sprint(id), Meta: meta})
}
