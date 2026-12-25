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
// journals. A mapping holds for the installation, so changing it takes the same
// right as other data every company uses.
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

// mappableSQL lists the accounts a mapping may use. All companies post through
// it, so one company's own account is only allowed when there is no other.
const mappableSQL = `SELECT a.id, a.code, a.name, a.type::text FROM accounts a
	WHERE a.is_active AND (a.company_id IS NULL OR (SELECT COUNT(*) FROM companies) = 1) ORDER BY a.code`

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
	rows, err := h.pool.Query(ctx, mappableSQL)
	if err != nil {
		h.fail(w, "list accounts for mappings", err)
		return
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[mappable])
	if err != nil {
		h.fail(w, "list accounts for mappings", err)
		return
	}
	current, err := currentMappings(ctx, h.pool)
	if err != nil {
		h.fail(w, "read account mappings", err)
		return
	}
	rows, err = h.pool.Query(ctx, `SELECT id FROM accounts WHERE is_active AND id IN (SELECT account_id FROM account_mappings)`)
	if err != nil {
		h.fail(w, "read mapped accounts", err)
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		h.fail(w, "read mapped accounts", err)
		return
	}
	active := map[int64]bool{}
	for _, id := range ids {
		active[id] = true
	}
	type choice struct {
		mappable
		Selected bool
	}
	type line struct {
		Field, Label string
		Mapped       int64 // what the page was opened with
		Missing      bool
		OneCompany   bool
		Changed      bool // by somebody else, since the page was opened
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
		if l.Missing = !active[mapped]; l.Missing {
			missing++
		}
		l.OneCompany = !l.Missing && !slices.ContainsFunc(accounts, func(a mappable) bool { return a.ID == mapped })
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
	data := map[string]any{"Groups": groups, "Missing": missing, "MayChange": mdshared.ScopeFrom(ctx).Shared, "Error": message}
	if err := h.templates.RenderStatus(w, "pages/accounting/account_mappings.html", view.TemplateData{Title: "Pemetaan akun / Account mapping", CSRFToken: shared.CSRFTokenFromContext(ctx), Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.fail(w, "render account mappings", err)
	}
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func currentMappings(ctx context.Context, db querier) (map[string]int64, error) {
	rows, err := db.Query(ctx, `SELECT module || ':' || key, account_id FROM account_mappings`)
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
// left empty keeps its account: without one its documents are refused.
func (h *Handler) saveMappings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	scope := mdshared.ScopeFrom(ctx)
	if !scope.Shared {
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
	for _, p := range mappings.Postings {
		field := mappingField(p)
		form.opened[field], _ = strconv.ParseInt(r.PostFormValue("opened:"+field), 10, 64)
		if id, err := strconv.ParseInt(r.PostFormValue(field), 10, 64); err == nil && id > 0 && id != form.opened[field] {
			form.chosen[field] = id
		}
	}
	err := pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE account_mappings IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		current, err := currentMappings(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range mappings.Postings {
			field := mappingField(p)
			id, before := form.chosen[field], current[field]
			if id == 0 || id == before {
				continue
			}
			if before != form.opened[field] {
				form.conflict = field
				return errMappingChanged
			}
			changed, err := tx.Exec(ctx, `INSERT INTO account_mappings(module,key,account_id)
				SELECT $1,$2,a.id FROM (`+mappableSQL+`) a WHERE a.id=$3 AND a.type = ANY($4)
				ON CONFLICT (module,key) DO UPDATE SET account_id=EXCLUDED.account_id, updated_at=NOW()`, p.Module, p.Key, id, p.Types)
			if err != nil {
				return err
			}
			if changed.RowsAffected() != 1 {
				return errMappingAccount
			}
			meta := map[string]any{"from": nil, "to": id}
			if before != 0 {
				meta["from"] = before
			}
			if err := shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: shared.NoCompany, ActorID: scope.UserID, Action: "account_mapping.update", Entity: "account_mapping", EntityID: field, Meta: meta}); err != nil {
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
	http.Redirect(w, r, "/accounting/account-mappings", http.StatusSeeOther)
}
