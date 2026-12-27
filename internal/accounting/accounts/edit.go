package accounts

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// table scopes the chart like other master data: a company sees its own
// accounts and the ones every company uses, and changing those takes org.edit.
var table = mdshared.Table{
	Name: "accounts", Owner: "t.company_id",
	Visible: "(t.company_id = $1::bigint OR t.company_id IS NULL) AND $2::bigint[] IS NOT NULL",
}

var (
	errCodeTaken  = errors.New("accounts: code is taken")
	ErrTypeInUse  = errors.New("accounts: type of a posted account")
	ErrMappedOnly = errors.New("accounts: account receives automatic postings")
	ErrParent     = errors.New("accounts: parent cannot be used")
	errIncomplete = errors.New("accounts: code, name and type are required")
)

var accountTypes = []AccountType{AccountTypeAsset, AccountTypeLiability, AccountTypeEquity, AccountTypeRevenue, AccountTypeExpense}

func init() {
	for err, message := range map[error]string{
		errCodeTaken:  "Kode akun sudah dipakai / The account code is already used",
		ErrTypeInUse:  "Tipe akun yang sudah memiliki jurnal tidak dapat diubah / The type of an account with journal entries cannot change",
		ErrMappedOnly: "Akun ini menerima posting otomatis; ubah pemetaannya dahulu / The account receives automatic postings; change the mapping first",
		ErrParent:     "Akun induk harus bertipe sama dan bukan turunan akun ini / The parent must have the same type and not be below this account",
		errIncomplete: "Kode, nama, dan tipe wajib diisi / Code, name and type are required",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// EnableEditing gives the handler the database it needs to change the chart.
func (h *Handler) EnableEditing(pool *pgxpool.Pool) { h.pool = pool }

func (h *Handler) form(w http.ResponseWriter, r *http.Request, account Account, everyone bool, err error, status int) {
	rows, queryErr := h.pool.Query(r.Context(), `SELECT t.id, t.code, t.name, t.type FROM accounts t WHERE t.is_active AND t.id <> $3 AND `+table.Visible+` ORDER BY t.code`, append(mdshared.ScopeFrom(r.Context()).Args(), account.ID)...)
	if queryErr != nil {
		h.fail(w, "list parent accounts", queryErr)
		return
	}
	type choice struct {
		ID         int64
		Code, Name string
		Type       AccountType
	}
	parents, queryErr := pgx.CollectRows(rows, pgx.RowToStructByPos[choice])
	if queryErr != nil {
		h.fail(w, "list parent accounts", queryErr)
		return
	}
	message := ""
	if err != nil {
		message = shared.UserSafeMessage(err)
	}
	var parent int64
	if account.ParentID != nil {
		parent = *account.ParentID
	}
	title := "Akun baru / New account"
	if account.ID != 0 {
		title = "Ubah akun / Edit account"
	}
	data := map[string]any{
		"Errors": map[string]string{"general": message}, "Account": account, "ParentID": parent, "Parents": parents,
		"Types": accountTypes, "MayShare": mdshared.ScopeFrom(r.Context()).Shared, "ForEveryone": everyone,
	}
	if err := h.templates.RenderStatus(w, "pages/accounting/coa_form.html", view.TemplateData{Title: title, CSRFToken: shared.CSRFTokenFromContext(r.Context()), CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.fail(w, "render account form", err)
	}
}

func (h *Handler) fail(w http.ResponseWriter, what string, err error) {
	h.logger.Error(what, slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func (h *Handler) newForm(w http.ResponseWriter, r *http.Request) {
	h.form(w, r, Account{IsActive: true}, false, nil, http.StatusOK)
}

// load returns the account of the URL when the request sees it.
func (h *Handler) load(w http.ResponseWriter, r *http.Request, change bool) (Account, bool) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := mdshared.Find(r.Context(), h.pool, table, id, change)
	if errors.Is(err, shared.ErrChangedMeanwhile) {
		err = nil // save says so, and what was typed stays
	}
	var a Account
	if err == nil {
		err = h.pool.QueryRow(r.Context(), `SELECT id, code, name, type, parent_id, is_active FROM accounts WHERE id=$1 AND (company_id=$2 OR company_id IS NULL)`, id, mdshared.ScopeFrom(r.Context()).CompanyID).Scan(&a.ID, &a.Code, &a.Name, &a.Type, &a.ParentID, &a.IsActive)
	}
	switch {
	case errors.Is(err, mdshared.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case errors.Is(err, mdshared.ErrSharedRecord):
		shared.WriteHTTPError(w, http.StatusForbidden, shared.UserSafeMessage(err))
	case err != nil:
		h.fail(w, "load account", err)
	default:
		return a, true
	}
	return Account{}, false
}

func (h *Handler) editForm(w http.ResponseWriter, r *http.Request) {
	if account, ok := h.load(w, r, false); ok {
		h.form(w, r, account, false, nil, http.StatusOK)
	}
}

func submitted(r *http.Request) Account {
	a := Account{
		Code: strings.TrimSpace(r.PostFormValue("code")), Name: strings.TrimSpace(r.PostFormValue("name")),
		Type: AccountType(r.PostFormValue("type")), IsActive: r.PostFormValue("is_active") == "on",
	}
	if parent, _ := strconv.ParseInt(r.PostFormValue("parent_id"), 10, 64); parent > 0 {
		a.ParentID = &parent
	}
	return a
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	account, everyone := submitted(r), r.PostFormValue("for_everyone") == "on"
	owner, err := mdshared.OwnerOf(r.Context(), everyone)
	if err == nil {
		err = h.save(r, &account, owner)
	}
	if err != nil {
		h.form(w, r, account, everyone, err, http.StatusBadRequest)
		return
	}
	h.done(w, r)
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	current, ok := h.load(w, r, true)
	if !ok {
		return
	}
	account := submitted(r)
	account.ID = current.ID
	if err := h.save(r, &account, nil); err != nil {
		h.form(w, r, account, false, err, http.StatusBadRequest)
		return
	}
	h.done(w, r)
}

func (h *Handler) done(w http.ResponseWriter, r *http.Request) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Akun disimpan / Account saved"})
	}
	http.Redirect(w, r, "/accounting/coa", http.StatusSeeOther)
}

// Validate says what is wrong with an account by itself, wherever it comes from.
func Validate(a Account) error {
	if a.Code == "" || a.Name == "" || len(a.Code) > 20 || len(a.Name) > 120 || !slices.Contains(accountTypes, a.Type) {
		return errIncomplete
	}
	return nil
}

// save inserts a new account or changes an existing one, with its audit row.
func (h *Handler) save(r *http.Request, a *Account, owner *int64) error {
	ctx := r.Context()
	if err := Validate(*a); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		if err := checkParent(ctx, tx, *a); err != nil {
			return err
		}
		action := "account.create"
		if a.ID == 0 {
			if err := tx.QueryRow(ctx, `INSERT INTO accounts(code,name,type,parent_id,is_active,company_id) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, a.Code, a.Name, a.Type, a.ParentID, a.IsActive, owner).Scan(&a.ID); err != nil {
				return err
			}
		} else {
			if err := shared.StillAsSeen(ctx); err != nil {
				return err
			}
			action = "account.update"
			var kind AccountType
			var posted, mapped bool
			if err := tx.QueryRow(ctx, `SELECT type, EXISTS(SELECT 1 FROM journal_lines WHERE account_id=a.id), EXISTS(SELECT 1 FROM account_mappings WHERE account_id=a.id) FROM accounts a WHERE id=$1 FOR UPDATE OF a`, a.ID).Scan(&kind, &posted, &mapped); err != nil {
				return err
			}
			if kind != a.Type && posted {
				return ErrTypeInUse
			}
			if mapped && !a.IsActive {
				return ErrMappedOnly
			}
			if _, err := tx.Exec(ctx, `UPDATE accounts SET code=$2,name=$3,type=$4,parent_id=$5,is_active=$6,updated_at=NOW() WHERE id=$1`, a.ID, a.Code, a.Name, a.Type, a.ParentID, a.IsActive); err != nil {
				return err
			}
		}
		scope := mdshared.ScopeFrom(ctx)
		company := shared.NoCompany // every company uses it
		if err := tx.QueryRow(ctx, `SELECT COALESCE(company_id,$2) FROM accounts WHERE id=$1`, a.ID, shared.NoCompany).Scan(&company); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: company, ActorID: scope.UserID, Action: action, Entity: "account", EntityID: strconv.FormatInt(a.ID, 10),
			Meta: map[string]any{"code": a.Code, "name": a.Name, "type": string(a.Type), "active": a.IsActive, "company_id": scope.CompanyID}})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "accounts_code_key" {
		return errCodeTaken
	}
	return err
}

// checkParent refuses a parent of another type or company, and one that sits
// below the account itself.
func checkParent(ctx context.Context, tx pgx.Tx, a Account) error {
	if a.ParentID == nil {
		return nil
	}
	if err := mdshared.Find(ctx, tx, table, *a.ParentID, false); errors.Is(err, mdshared.ErrNotFound) {
		return ErrParent
	} else if err != nil {
		return err
	}
	var fits bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE up AS (
			SELECT id, parent_id, type FROM accounts WHERE id=$1
			UNION SELECT p.id, p.parent_id, p.type FROM accounts p JOIN up ON p.id=up.parent_id)
		SELECT (SELECT type FROM accounts WHERE id=$1) = $2::account_type AND NOT EXISTS (SELECT 1 FROM up WHERE id=$3)`, *a.ParentID, a.Type, a.ID).Scan(&fits)
	if err == nil && !fits {
		return ErrParent
	}
	return err
}
