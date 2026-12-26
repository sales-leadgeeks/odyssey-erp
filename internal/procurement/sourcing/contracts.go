package sourcing

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// What becomes of a contract.
const (
	ContractDraft      = "DRAFT"
	ContractApproval   = "APPROVAL"
	ContractActive     = "ACTIVE"
	ContractExpired    = "EXPIRED"
	ContractTerminated = "TERMINATED"
	ContractReplaced   = "REPLACED"  // by its next version
	ContractCancelled  = "CANCELLED" // a draft that nobody wants

	contractEntity = "supplier_contract"
	longestNotice  = 730
	contractRows   = 50
)

// ContractInput is what somebody writes into a contract.
type ContractInput struct {
	SupplierID          int64
	Currency            string
	From                time.Time
	To                  time.Time // zero for no end
	NoticeDays          int
	PaymentTerms, Terms string // of payment, and of delivery (Incoterms)
	Document            string // its number in the library
	Note                string
	Lines               []ContractLineInput
}

// ContractLineInput is a line of a contract. One of the two agreements may be given.
type ContractLineInput struct {
	ProductID                    int64
	From, Price, Tolerance       fx.Decimal
	Days                         int
	AgreedQuantity, AgreedAmount *fx.Decimal
}

func (in ContractInput) check() error {
	switch {
	case in.SupplierID <= 0:
		return refuse("Pilih pemasok / Choose the supplier")
	case in.From.IsZero():
		return refuse("Isi hari mulai berlaku / Enter the day from which it counts")
	case !in.To.IsZero() && in.To.Before(in.From):
		return refuse("Hari terakhir tidak boleh sebelum hari pertama / The last day cannot be before the first")
	case in.NoticeDays < 0 || in.NoticeDays > longestNotice:
		return refuse("Pemberitahuan antara 0 dan 730 hari sebelumnya / The notice is given between 0 and 730 days before")
	case len(in.Lines) == 0:
		return refuse("Isi paling sedikit satu baris / Fill in at least one line")
	}
	for i, line := range in.Lines {
		for j, other := range in.Lines[:i] {
			if other.ProductID != line.ProductID {
				continue
			}
			if other.From.Cmp(line.From) == 0 {
				return choices.Problem(i, fmt.Sprintf("produk dan jumlah minimumnya sama dengan baris %d", j+1), fmt.Sprintf("the product and its smallest quantity are those of line %d", j+1))
			}
			if (other.AgreedQuantity != nil || other.AgreedAmount != nil) && (line.AgreedQuantity != nil || line.AgreedAmount != nil) {
				return choices.Problem(i, "tulis yang disepakati untuk satu produk pada satu baris saja", "write what was agreed for a product on one of its lines only")
			}
		}
	}
	return nil
}

// SaveContract makes a contract, or changes a draft.
func (s *Service) SaveContract(ctx context.Context, by Actor, id int64, in ContractInput) (int64, error) {
	if err := in.check(); err != nil {
		return 0, err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q, action := sqlc.New(tx), "change"
		document, err := documentOf(ctx, q, by.CompanyID, in.Document)
		if err != nil {
			return err
		}
		if id == 0 {
			action = "create"
			if id, err = s.addContract(ctx, tx, by, in, document, 0, "", 1); err != nil {
				return err
			}
		} else {
			was, err := q.LockContract(ctx, sqlc.LockContractParams{ID: id, CompanyID: by.CompanyID})
			if err != nil {
				return noRow(err)
			}
			if was.Status != ContractDraft {
				return ErrMovedOn
			}
			if was.ReplacesID.Valid && was.SupplierID != in.SupplierID {
				return refuse("Versi baru tetap dengan pemasok yang sama / A new version stays with the same supplier")
			}
			changed, err := q.ChangeContract(ctx, sqlc.ChangeContractParams{ID: id, CompanyID: by.CompanyID, ActorID: by.UserID, SupplierID: in.SupplierID, Currency: in.Currency, EffectiveFrom: date(in.From), EffectiveTo: date(in.To),
				PaymentTerms: in.PaymentTerms, Incoterms: in.Terms, NoticeDays: int32(in.NoticeDays), DocumentID: document, Note: in.Note}) // #nosec G115 -- checked above
			if err != nil {
				return err
			}
			if changed != 1 {
				return errSupplier
			}
			if err := q.DropContractLines(ctx, id); err != nil {
				return err
			}
			if err := addLines(ctx, q, by, id, in.Lines); err != nil {
				return err
			}
		}
		return audit(ctx, tx, by, action, contractEntity, id, map[string]any{"supplier_id": in.SupplierID, "lines": len(in.Lines)})
	})
	return id, err
}

var errSupplier = refuse("Pilih pemasok yang masih dipakai / Choose a supplier that is still used")

// addContract writes a draft on the transaction of the caller.
func (s *Service) addContract(ctx context.Context, tx pgx.Tx, by Actor, in ContractInput, document, replaces int64, number string, version int32) (int64, error) {
	q := sqlc.New(tx)
	var err error
	if number == "" {
		if number, err = shared.NextDocumentNumber(ctx, tx, shared.ContractNumbers, by.CompanyID, shared.BusinessToday()); err != nil {
			return 0, err
		}
	}
	id, err := q.AddContract(ctx, sqlc.AddContractParams{CompanyID: by.CompanyID, ActorID: by.UserID, SupplierID: in.SupplierID, Number: number, Version: version, ReplacesID: replaces, Currency: in.Currency, EffectiveFrom: date(in.From), EffectiveTo: date(in.To),
		PaymentTerms: in.PaymentTerms, Incoterms: in.Terms, NoticeDays: int32(in.NoticeDays), DocumentID: document, Note: in.Note}) // #nosec G115 -- checked by the caller
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errSupplier
	}
	if err != nil {
		return 0, err
	}
	return id, addLines(ctx, q, by, id, in.Lines)
}

func addLines(ctx context.Context, q *sqlc.Queries, by Actor, contract int64, lines []ContractLineInput) error {
	text := func(value *fx.Decimal, scale int) string {
		if value == nil {
			return ""
		}
		return value.Round(scale).String()
	}
	for i, line := range lines {
		added, err := q.AddContractLine(ctx, sqlc.AddContractLineParams{ContractID: contract, CompanyID: by.CompanyID, ProductID: line.ProductID, FromQuantity: line.From.Round(4).String(), Price: line.Price.Round(4).String(), Days: int32(line.Days), // #nosec G115 -- checked where it is read
			AgreedQuantity: text(line.AgreedQuantity, 4), AgreedValue: text(line.AgreedAmount, 2), Tolerance: line.Tolerance.Round(2).String()})
		if err != nil {
			return err
		}
		if added != 1 {
			return choices.Problem(i, "produk tidak dikenal", "unknown product")
		}
	}
	return nil
}

func documentOf(ctx context.Context, q *sqlc.Queries, companyID int64, number string) (int64, error) {
	if number == "" {
		return 0, nil
	}
	id, err := q.DocumentByNumber(ctx, sqlc.DocumentByNumberParams{CompanyID: companyID, Number: number})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, refuse("Tidak ada dokumen dengan nomor ini / There is no document with this number")
	}
	return id, err
}

// step is what moves a contract on: from which states, and whether somebody else has to do it.
type step struct {
	action, to string
	from       []string
	others     bool
	reason     bool
}

var steps = map[string]step{
	"submit":  {action: "submit", to: ContractApproval, from: []string{ContractDraft}},
	"approve": {action: "approve", to: ContractActive, from: []string{ContractApproval}, others: true},
	"reject":  {action: "reject", to: ContractDraft, from: []string{ContractApproval}, others: true, reason: true},
	// Whoever wrote it decides nothing by this. In a small company everybody who may decide can have written in it.
	"withdraw":  {action: "withdraw", to: ContractDraft, from: []string{ContractApproval}},
	"cancel":    {action: "cancel", to: ContractCancelled, from: []string{ContractDraft}},
	"terminate": {action: "terminate", to: ContractTerminated, from: []string{ContractActive}, reason: true},
}

// MoveContract takes a step of a contract. was is the state that the page showed (Contract.Seen).
func (s *Service) MoveContract(ctx context.Context, by Actor, id int64, name, was, reason string) error {
	todo, known := steps[name]
	if !known {
		return ErrNotFound
	}
	var err error
	if todo.reason {
		if reason, err = reasonOf(reason); err != nil {
			return err
		}
	} else {
		reason = ""
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		c, err := q.LockContract(ctx, sqlc.LockContractParams{ID: id, CompanyID: by.CompanyID})
		if err != nil {
			return noRow(err)
		}
		if !slices.Contains(todo.from, c.Status) || seen(c.UpdatedAt) != was {
			return ErrMovedOn
		}
		if todo.others && slices.Contains(c.WrittenBy, by.UserID) {
			return ErrOwnWork
		}
		if name == "submit" || name == "approve" {
			if c.EffectiveTo.Valid && c.EffectiveTo.Time.Before(shared.BusinessToday()) {
				return refuse("Hari terakhirnya sudah lewat / Its last day is over")
			}
			if lines, err := q.ContractLines(ctx, id); err != nil {
				return err
			} else if len(lines) == 0 {
				return refuse("Isi paling sedikit satu baris / Fill in at least one line")
			}
		}
		if name == "approve" && c.ReplacesID.Valid {
			if err := replace(ctx, q, by, c); err != nil {
				return err
			}
		}
		if err := q.MoveContract(ctx, sqlc.MoveContractParams{ID: id, CompanyID: by.CompanyID, ToStatus: todo.to, ActorID: by.UserID, Reason: reason}); err != nil {
			return err
		}
		return audit(ctx, tx, by, todo.action, contractEntity, id, map[string]any{"number": c.Number, "version": c.Version, "reason": reason})
	})
}

// replace ends the version before c. It counts until the new one begins.
func replace(ctx context.Context, q *sqlc.Queries, by Actor, c sqlc.SupplierContract) error {
	before, err := q.LockContract(ctx, sqlc.LockContractParams{ID: c.ReplacesID.Int64, CompanyID: by.CompanyID})
	if err != nil {
		return err
	}
	if before.Status != ContractActive {
		return nil // it is over anyway
	}
	if err := q.EndContractBefore(ctx, sqlc.EndContractBeforeParams{ID: before.ID, CompanyID: by.CompanyID, Day: c.EffectiveFrom}); err != nil {
		return err
	}
	if c.EffectiveFrom.Time.After(shared.BusinessToday()) && c.EffectiveFrom.Time.After(before.EffectiveFrom.Time) {
		return nil
	}
	return q.MoveContract(ctx, sqlc.MoveContractParams{ID: before.ID, CompanyID: by.CompanyID, ToStatus: ContractReplaced, ActorID: by.UserID})
}

// NewVersion copies an active contract into a draft that will replace it, and returns that. If there is one already it
// returns the one, and made is false.
func (s *Service) NewVersion(ctx context.Context, by Actor, id int64) (draft int64, made bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		c, err := q.LockContract(ctx, sqlc.LockContractParams{ID: id, CompanyID: by.CompanyID})
		if err != nil {
			return noRow(err)
		}
		versions, err := q.ContractVersions(ctx, sqlc.ContractVersionsParams{CompanyID: by.CompanyID, Number: c.Number})
		if err != nil {
			return err
		}
		for _, v := range versions {
			if v.Status == ContractDraft || v.Status == ContractApproval {
				draft = v.ID
				return nil
			}
		}
		if c.Status != ContractActive {
			return ErrMovedOn
		}
		if later := slices.IndexFunc(versions, func(v sqlc.ContractVersionsRow) bool { return v.Status == ContractActive && v.Version > c.Version }); later >= 0 {
			return refuse("Sudah ada versi yang lebih baru; ubah yang itu / There is a newer version; change that one")
		}
		rows, err := q.ContractLines(ctx, id)
		if err != nil {
			return err
		}
		in := ContractInput{SupplierID: c.SupplierID, Currency: c.Currency, From: later(c.EffectiveFrom.Time, shared.BusinessToday()), To: c.EffectiveTo.Time, NoticeDays: int(c.RenewalNoticeDays), PaymentTerms: c.PaymentTerms, Terms: c.Incoterms, Note: c.Note}
		if !in.To.IsZero() && in.To.Before(in.From) {
			return ErrMovedOn
		}
		for _, row := range rows {
			line := ContractLineInput{ProductID: row.ProductID, From: decimal(row.FromQuantity), Price: decimal(row.Price), Tolerance: decimal(row.Tolerance), Days: int(row.Days)}
			if row.AgreedQuantity != "" {
				quantity := decimal(row.AgreedQuantity)
				line.AgreedQuantity = &quantity
			}
			if row.AgreedValue != "" {
				value := decimal(row.AgreedValue)
				line.AgreedAmount = &value
			}
			in.Lines = append(in.Lines, line)
		}
		// The paper that was signed is that of the old version.
		if draft, err = s.addContract(ctx, tx, by, in, 0, c.ID, c.Number, versions[0].Version+1); err != nil {
			return err
		}
		made = true
		return audit(ctx, tx, by, "new_version", contractEntity, draft, map[string]any{"number": c.Number, "version": versions[0].Version + 1, "replaces": c.Version})
	})
	return draft, made, err
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Contract is a contract as its page shows it.
type Contract struct {
	sqlc.GetContractRow
	Lines    []sqlc.ContractLinesRow
	Bought   []Bought
	Versions []sqlc.ContractVersionsRow
	Orders   []sqlc.OrdersOfContractRow
}

// Bought is how much of what was agreed for a product has been ordered, under all versions of the contract.
type Bought struct {
	Sku, Name, Unit  string
	Agreed, Quantity string // pieces, or amounts in the currency of the contract
	Amount           bool   // which of the two
	Percent          string // empty when nothing was agreed
	Over             bool
	Orders           int64
	Others           int64 // lines of orders in another currency, which the amount leaves out
}

// Seen goes into the form of a decision.
func (c Contract) Seen() string { return seen(c.UpdatedAt) }

// Wrote says whether somebody has ever written into the contract, and so does not decide about it.
func (c Contract) Wrote(user int64) bool { return slices.Contains(c.WrittenBy, user) }

// Cut is the version whose end this one has moved, as long as this one has not begun and the other still counts. Ending
// this one does not move it back.
func (c Contract) Cut() *sqlc.ContractVersionsRow {
	if c.Status != ContractActive || !c.EffectiveFrom.Time.After(shared.BusinessToday()) {
		return nil
	}
	i := slices.IndexFunc(c.Versions, func(v sqlc.ContractVersionsRow) bool { return v.ID == c.ReplacesID.Int64 && v.Status == ContractActive })
	if i < 0 {
		return nil
	}
	return &c.Versions[i]
}

// Contract returns a contract of the company.
func (s *Service) Contract(ctx context.Context, companyID, id int64) (c Contract, err error) {
	if c.GetContractRow, err = s.q.GetContract(ctx, sqlc.GetContractParams{ID: id, CompanyID: companyID}); err != nil {
		return c, noRow(err)
	}
	if c.Lines, err = s.q.ContractLines(ctx, id); err != nil {
		return c, err
	}
	if c.Versions, err = s.q.ContractVersions(ctx, sqlc.ContractVersionsParams{CompanyID: companyID, Number: c.Number}); err != nil {
		return c, err
	}
	if c.Orders, err = s.q.OrdersOfContract(ctx, sqlc.OrdersOfContractParams{CompanyID: companyID, Number: c.Number}); err != nil {
		return c, err
	}
	taken, err := s.q.CalledOff(ctx, sqlc.CalledOffParams{CompanyID: companyID, Number: c.Number})
	if err != nil {
		return c, err
	}
	for _, line := range c.Lines {
		at := slices.IndexFunc(taken, func(row sqlc.CalledOffRow) bool { return row.ProductID == line.ProductID })
		one := Bought{Sku: line.Sku, Name: line.Name, Unit: line.Unit, Quantity: "0"}
		agreed := cmp.Or(line.AgreedQuantity, line.AgreedValue)
		known := slices.IndexFunc(c.Bought, func(b Bought) bool { return b.Sku == line.Sku })
		if known >= 0 && agreed == "" { // another step of the same product
			continue
		}
		one.Agreed, one.Amount = agreed, line.AgreedValue != ""
		if at >= 0 {
			row := taken[at]
			one.Orders, one.Quantity = row.Orders, row.Quantity
			if one.Amount {
				one.Quantity, one.Others = row.Value, row.OtherCurrency
			}
		}
		if agreed != "" {
			share := decimal(one.Quantity).Mul(fx.MustDecimal("100")).Div(decimal(agreed))
			one.Percent, one.Over = share.Round(1).String(), share.Cmp(fx.MustDecimal("100")) > 0
		}
		if known >= 0 {
			c.Bought[known] = one
		} else {
			c.Bought = append(c.Bought, one)
		}
	}
	return c, nil
}
