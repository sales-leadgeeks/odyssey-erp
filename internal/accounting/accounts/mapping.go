package accounts

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

var (
	errMappingAccount = errors.New("accounts: account cannot receive this posting")
	errMappingChanged = errors.New("accounts: mapping has been changed since")
)

func init() {
	shared.RegisterUserSafeMessage(errMappingChanged, "Seseorang telah mengubah akun yang ditandai sejak halaman dibuka; belum ada yang disimpan. Periksa lagi lalu simpan / Somebody has changed the marked account since the page was opened; nothing has been saved. Check it and save again")
	shared.RegisterUserSafeMessage(errMappingAccount, "Akun yang dipilih tidak dapat menerima posting ini / The chosen account cannot receive this posting")
}

// MountMappings registers the page that chooses the accounts of automatic
// journals, for all companies or, with own=1, for the active one alone. What
// holds for all takes the same right to change as other data every company uses.
func (h *Handler) MountMappings(r chi.Router) {
	if h.pool == nil {
		return
	}
	r.Get("/", h.mappings)
	r.Post("/", h.saveMappings)
}

type mappable struct {
	ID         int64
	Code, Name string
	Type       string
}

// mappableSQL lists the accounts that a mapping of company $1 may use, or one of
// all companies if it is 0. All of them post through that, so one company's own
// account is only allowed there when there is no other company.
const mappableSQL = `SELECT a.id, a.code, a.name, a.type::text FROM accounts a
	WHERE a.is_active AND (a.company_id IS NULL OR a.company_id = $1::bigint OR (SELECT COUNT(*) FROM companies) = 1) ORDER BY a.code`

// mappingOwner returns the company whose own mapping a request is about, or 0 for that of all companies.
func mappingOwner(r *http.Request) int64 {
	if r.FormValue("own") == "" {
		return 0
	}
	return mdshared.ScopeFrom(r.Context()).CompanyID
}

func mappingField(p mappings.Posting) string { return p.Module + ":" + p.Key }

func (h *Handler) mappings(w http.ResponseWriter, r *http.Request) {
	h.mappingPage(w, r, mappingForm{}, nil, http.StatusOK)
}

// mappingForm is what was sent, to show it again when it is refused.
type mappingForm struct {
	chosen, opened map[string]int64
	conflict       string // the field somebody else has changed since
}

func (h *Handler) mappingPage(w http.ResponseWriter, r *http.Request, form mappingForm, problem error, status int) {
	ctx := r.Context()
	owner := mappingOwner(r)
	rows, err := h.pool.Query(ctx, mappableSQL, owner)
	if err != nil {
		h.fail(w, "list accounts for mappings", err)
		return
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[mappable])
	if err != nil {
		h.fail(w, "list accounts for mappings", err)
		return
	}
	current, err := currentMappings(ctx, h.pool, owner)
	if err != nil {
		h.fail(w, "read account mappings", err)
		return
	}
	forAll := map[string]int64{}
	if owner != 0 {
		if forAll, err = currentMappings(ctx, h.pool, 0); err != nil {
			h.fail(w, "read account mappings", err)
			return
		}
	}
	rows, err = h.pool.Query(ctx, `SELECT id, code||' — '||name FROM accounts WHERE is_active AND id IN (SELECT account_id FROM account_mappings WHERE company_id IS NULL OR company_id=$1)`, owner)
	if err != nil {
		h.fail(w, "read mapped accounts", err)
		return
	}
	active := map[int64]string{} // the names of the accounts that take postings
	var id int64
	var label string
	if _, err := pgx.ForEachRow(rows, []any{&id, &label}, func() error {
		active[id] = label
		return nil
	}); err != nil {
		h.fail(w, "read mapped accounts", err)
		return
	}
	type choice struct {
		mappable
		Selected bool
	}
	type line struct {
		Field, Label string
		Mapped       int64 // what the page was opened with
		Missing      bool
		Inactive     bool // the account that was chosen takes no postings any more
		OneCompany   bool
		Changed      bool   // by somebody else, since the page was opened
		ForAll       string // the account for all companies, where the company has chosen none
		Choices      []choice
	}
	type group struct {
		Title string
		Lines []line
	}
	var groups []group
	missing := 0
	for _, p := range mappings.Postings {
		if len(groups) == 0 || groups[len(groups)-1].Title != p.Group {
			groups = append(groups, group{Title: p.Group})
		}
		field := mappingField(p)
		mapped := current[field]
		l := line{Field: field, Label: p.Label, Mapped: mapped, Changed: field == form.conflict}
		if shown, ok := form.opened[field]; ok && !l.Changed {
			l.Mapped = shown
		}
		// An account that is no longer active takes no postings. One that belongs
		// to a single company still does, for all of them.
		used := mapped
		if used == 0 {
			used, l.ForAll = forAll[field], active[forAll[field]]
		}
		if l.Missing = active[used] == ""; l.Missing {
			missing++
			l.Inactive = used != 0
		}
		l.OneCompany = owner == 0 && !l.Missing && !slices.ContainsFunc(accounts, func(a mappable) bool { return a.ID == mapped })
		if id, ok := form.chosen[field]; ok && !l.Changed {
			mapped = id
		}
		for _, a := range accounts {
			if slices.Contains(p.Types, a.Type) || a.ID == mapped {
				l.Choices = append(l.Choices, choice{a, a.ID == mapped})
			}
		}
		groups[len(groups)-1].Lines = append(groups[len(groups)-1].Lines, l)
	}
	message := ""
	if problem != nil {
		message = shared.UserSafeMessage(problem)
	}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(ctx); sess != nil {
		flash = sess.PopFlash()
	}
	data := map[string]any{"Groups": groups, "Missing": missing, "MayChange": owner != 0 || mdshared.ScopeFrom(ctx).Shared, "Error": message, "Own": owner != 0, "Company": mdshared.ScopeFrom(ctx).CompanyID}
	if err := h.templates.RenderStatus(w, "pages/accounting/account_mappings.html", view.TemplateData{Title: "Pemetaan akun / Account mapping", CSRFToken: shared.CSRFTokenFromContext(ctx), Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.fail(w, "render account mappings", err)
	}
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// currentMappings returns what a company has chosen for itself, or what holds for all companies if it is 0.
func currentMappings(ctx context.Context, db querier, companyID int64) (map[string]int64, error) {
	rows, err := db.Query(ctx, `SELECT module || ':' || key, account_id FROM account_mappings WHERE COALESCE(company_id, 0) = $1`, companyID)
	if err != nil {
		return nil, err
	}
	current := map[string]int64{}
	var field string
	var account int64
	_, err = pgx.ForEachRow(rows, []any{&field, &account}, func() error {
		current[field] = account
		return nil
	})
	return current, err
}

// saveMappings stores what has changed, with an audit row for each. A posting
// left empty keeps its account: without one its documents are refused. Only a
// company that has its own goes back to that of all companies so.
func (h *Handler) saveMappings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	scope, owner := mdshared.ScopeFrom(ctx), mappingOwner(r)
	if owner == 0 && !scope.Shared {
		shared.WriteHTTPError(w, http.StatusForbidden, shared.UserSafeMessage(mdshared.ErrSharedRecord))
		return
	}
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	// Only what has been changed on the page is written: a page that was open for
	// a while must not take back what somebody else has saved.
	form := mappingForm{chosen: map[string]int64{}, opened: map[string]int64{}}
	given := map[string]bool{} // up, for the account of all companies
	for _, p := range mappings.Postings {
		field := mappingField(p)
		form.opened[field], _ = strconv.ParseInt(r.PostFormValue("opened:"+field), 10, 64)
		if id, err := strconv.ParseInt(r.PostFormValue(field), 10, 64); err == nil && id > 0 && id != form.opened[field] {
			form.chosen[field] = id
		} else if _, sent := r.PostForm[field]; owner != 0 && sent && form.opened[field] != 0 && r.PostFormValue(field) == "" {
			given[field], form.chosen[field] = true, 0
		}
	}
	books, back := owner, "/accounting/account-mappings?own=1"
	if owner == 0 {
		books, back = shared.NoCompany, "/accounting/account-mappings"
	}
	err := pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE account_mappings IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		current, err := currentMappings(ctx, tx, owner)
		if err != nil {
			return err
		}
		for _, p := range mappings.Postings {
			field := mappingField(p)
			id, before := form.chosen[field], current[field]
			if id == before || id == 0 && !given[field] {
				continue
			}
			if before != form.opened[field] {
				form.conflict = field
				return errMappingChanged
			}
			change, args := `INSERT INTO account_mappings(module,key,account_id,company_id)
				SELECT $2,$3,a.id,NULLIF($1::bigint,0) FROM (`+mappableSQL+`) a WHERE a.id=$4 AND a.type = ANY($5)
				ON CONFLICT (module, key, company_id) DO UPDATE SET account_id=EXCLUDED.account_id, updated_at=NOW()`, []any{owner, p.Module, p.Key, id, p.Types}
			if given[field] {
				change, args = `DELETE FROM account_mappings WHERE company_id=$1 AND module=$2 AND key=$3`, []any{owner, p.Module, p.Key}
			}
			changed, err := tx.Exec(ctx, change, args...)
			if err != nil {
				return err
			}
			if changed.RowsAffected() != 1 {
				return errMappingAccount
			}
			meta := map[string]any{"from": nil, "to": nil}
			if before != 0 {
				meta["from"] = before
			}
			if id != 0 {
				meta["to"] = id
			}
			if err := shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: books, ActorID: scope.UserID, Action: "account_mapping.update", Entity: "account_mapping", EntityID: field, Meta: meta}); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errMappingAccount) {
		h.mappingPage(w, r, form, err, http.StatusBadRequest)
		return
	}
	if errors.Is(err, errMappingChanged) {
		h.mappingPage(w, r, form, err, http.StatusConflict)
		return
	}
	if err != nil {
		h.fail(w, "save account mappings", err)
		return
	}
	if sess := shared.SessionFromContext(ctx); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Pemetaan akun disimpan / Account mapping saved"})
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
