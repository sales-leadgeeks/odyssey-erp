package sourcing

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

func contractPage(id int64) string { return "/procurement/contracts/" + strconv.FormatInt(id, 10) }

// contractStates are what a list of contracts can be narrowed to.
var contractStates = []string{ContractDraft, ContractApproval, ContractActive, "ENDING", ContractExpired, ContractTerminated, ContractReplaced, ContractCancelled}

func (h *Handler) listContracts(w http.ResponseWriter, r *http.Request) {
	query, page := r.URL.Query(), pageOf(r)
	state := query.Get("state")
	if !slices.Contains(contractStates, state) {
		state = ""
	}
	filter := sqlc.ListContractsParams{CompanyID: actorOf(r).CompanyID, SupplierID: shared.FormID(query.Get("supplier_id")), State: state, Search: strings.TrimSpace(query.Get("q")), Today: date(shared.BusinessToday()),
		RowLimit: contractRows + 1, RowOffset: int32((page - 1) * contractRows)} // #nosec G115 -- bounded by pageOf
	rows, err := h.service.q.ListContracts(r.Context(), filter)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Contracts": rows[:min(len(rows), contractRows)], "State": state, "Search": filter.Search, "Supplier": filter.SupplierID, "Creates": h.may(r)(permContractCreate, shared.PermProcurementContractManage)}
	parts(data, page, len(rows) > contractRows)
	h.render(w, r, http.StatusOK, "contracts", "Kontrak pemasok / Supplier contracts", data)
}

func (h *Handler) showContract(w http.ResponseWriter, r *http.Request) {
	by := actorOf(r)
	c, err := h.service.Contract(r.Context(), by.CompanyID, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	may, managed := h.may(r), shared.PermProcurementContractManage
	h.render(w, r, http.StatusOK, "contract", c.Number, map[string]any{
		"C": c, "Mine": c.Wrote(by.UserID), "Today": shared.BusinessToday(),
		"Can": map[string]bool{"Create": may(permContractCreate, managed), "Submit": may(permContractSubmit, managed), "Approve": may(permContractApprove), "Terminate": may(permContractTerminate, managed), "Orders": may("procurement.view")},
	})
}

// contractLine is a line of the form as it was typed.
type contractLine struct {
	Product, From, Price, Days, AgreedQuantity, AgreedAmount, Tolerance string
}

func contractLines(r *http.Request) (lines []contractLine) {
	for i := range r.PostForm["product"] {
		line := contractLine{Product: column(r, "product", i), From: column(r, "from_quantity", i), Price: column(r, "price", i), Days: column(r, "days", i),
			AgreedQuantity: column(r, "agreed_quantity", i), AgreedAmount: column(r, "agreed_amount", i), Tolerance: column(r, "tolerance", i)}
		if line != (contractLine{}) {
			lines = append(lines, line)
		}
	}
	return lines
}

func (h *Handler) newContract(w http.ResponseWriter, r *http.Request) {
	currency, err := h.service.base(r.Context(), actorOf(r).CompanyID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	today := shared.BusinessToday()
	h.contractForm(w, r, nil, map[string]string{"supplier_id": idText(shared.FormID(r.URL.Query().Get("supplier_id"))), "currency": currency, "effective_from": dayText(today), "effective_to": dayText(today.AddDate(1, 0, -1)), "notice_days": "30"}, nil, nil)
}

func (h *Handler) editContract(w http.ResponseWriter, r *http.Request) {
	c, err := h.service.Contract(r.Context(), actorOf(r).CompanyID, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if c.Status != ContractDraft {
		h.outcome(w, r, contractPage(c.ID), "", ErrMovedOn)
		return
	}
	lines := make([]contractLine, len(c.Lines))
	for i, line := range c.Lines {
		lines[i] = contractLine{Product: choices.Product{SKU: line.Sku, Name: line.Name}.Label(), From: short(line.FromQuantity), Price: short(line.Price), Days: strconv.Itoa(int(line.Days)), AgreedQuantity: short(line.AgreedQuantity), AgreedAmount: short(line.AgreedValue), Tolerance: short(line.Tolerance)}
	}
	h.contractForm(w, r, &c, map[string]string{"supplier_id": idText(c.SupplierID), "currency": c.Currency, "effective_from": dayText(c.EffectiveFrom.Time), "effective_to": dayText(c.EffectiveTo.Time), "notice_days": strconv.Itoa(int(c.RenewalNoticeDays)),
		"payment_terms": c.PaymentTerms, "delivery_terms": c.Incoterms, "document": c.Document, "note": c.Note}, lines, nil)
}

func (h *Handler) contractForm(w http.ResponseWriter, r *http.Request, c *Contract, form map[string]string, lines []contractLine, problem error) {
	company := actorOf(r).CompanyID
	products, err := h.choices.Products(r.Context(), company)
	suppliers, err2 := h.choices.Suppliers(r.Context(), company)
	if err := errors.Join(err, err2); err != nil {
		h.fail(w, r, err)
		return
	}
	if len(lines) == 0 {
		lines = []contractLine{{}}
	}
	status, title := http.StatusOK, "Kontrak baru / New contract"
	if c != nil {
		title = "Ubah kontrak / Edit contract"
	}
	data := map[string]any{"C": c, "Form": form, "Lines": lines, "Blank": contractLine{}, "Products": products, "Suppliers": suppliers}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "contract form", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	h.render(w, r, status, "contract_form", title, data)
}

// readContract understands the form. before are the products that the contract has, which may not be active any more.
func (h *Handler) readContract(r *http.Request, lines []contractLine, before []sqlc.ContractLinesRow) (in ContractInput, err error) {
	in = ContractInput{SupplierID: shared.FormID(r.PostFormValue("supplier_id")), PaymentTerms: field(r, "payment_terms"), Terms: field(r, "delivery_terms"), Document: field(r, "document"), Note: field(r, "note")}
	if in.Currency, err = currencyOf(r.PostFormValue("currency")); err != nil {
		return in, err
	}
	if in.From, err = shared.DayOr(r.PostFormValue("effective_from"), time.Time{}); err != nil {
		return in, err
	}
	if in.To, err = shared.DayOr(r.PostFormValue("effective_to"), time.Time{}); err != nil {
		return in, err
	}
	if in.NoticeDays, err = strconv.Atoi(field(r, "notice_days")); err != nil {
		in.NoticeDays = -1 // which check refuses
	}
	names := make([]string, len(lines))
	for i, line := range lines {
		names[i] = line.Product
	}
	found, err := h.choices.Find(r.Context(), actorOf(r).CompanyID, names)
	if err != nil {
		return in, err
	}
	for i, line := range lines {
		product, ok := found[line.Product]
		if !ok {
			return in, choices.Problem(i, fmt.Sprintf("produk %q tidak ditemukan", line.Product), fmt.Sprintf("there is no product %q", line.Product))
		}
		if product.Inactive && !slices.ContainsFunc(before, func(l sqlc.ContractLinesRow) bool { return l.ProductID == product.ID }) {
			return in, choices.Problem(i, fmt.Sprintf("produk %q tidak aktif lagi", product.SKU), fmt.Sprintf("the product %q is not active any more", product.SKU))
		}
		one := ContractLineInput{ProductID: product.ID}
		if one.Price, err = amount(line.Price); err != nil {
			return in, inLine(i, "harga", "price", err)
		}
		if line.From != "" {
			if one.From, err = quantity(line.From); err != nil {
				return in, inLine(i, "jumlah minimum", "smallest quantity", err)
			}
		}
		if line.Tolerance != "" {
			if one.Tolerance, err = quantity(line.Tolerance); err != nil {
				return in, inLine(i, "toleransi", "tolerance", err)
			}
		}
		if line.Days != "" {
			if one.Days, err = strconv.Atoi(line.Days); err != nil || one.Days < 0 || one.Days > 3650 {
				return in, choices.Problem(i, "isi hari pengiriman antara 0 dan 3650", "enter the days of delivery between 0 and 3650")
			}
		}
		if line.AgreedQuantity != "" && line.AgreedAmount != "" {
			return in, choices.Problem(i, "isi jumlah atau nilai yang disepakati, bukan keduanya", "enter the agreed quantity or the agreed value, not both")
		}
		if line.AgreedQuantity != "" {
			agreed, err := quantity(line.AgreedQuantity)
			if err != nil || agreed.Round(4).IsZero() {
				return in, choices.Problem(i, "isi jumlah yang disepakati di atas nol", "enter an agreed quantity above zero")
			}
			one.AgreedQuantity = &agreed
		}
		if line.AgreedAmount != "" {
			agreed, err := amount(line.AgreedAmount)
			if err != nil {
				return in, inLine(i, "nilai yang disepakati", "agreed value", err)
			}
			if agreed.Round(2).IsZero() {
				return in, choices.Problem(i, "isi nilai yang disepakati di atas nol", "enter an agreed value above zero")
			}
			one.AgreedAmount = &agreed
		}
		agreed := nothing
		if one.AgreedQuantity != nil {
			agreed = *one.AgreedQuantity
		}
		if one.Price.Cmp(largest) >= 0 || one.From.Cmp(largest) >= 0 || agreed.Cmp(largest) >= 0 || one.AgreedAmount != nil && one.AgreedAmount.Cmp(largest.Mul(largest)) >= 0 {
			return in, choices.Problem(i, "jumlah atau harga terlalu besar", "the quantity or the price is too large")
		}
		if one.Tolerance.Cmp(decimal("100")) > 0 {
			return in, choices.Problem(i, "toleransi paling banyak 100%", "a tolerance is 100% at most")
		}
		in.Lines = append(in.Lines, one)
	}
	return in, nil
}

func (h *Handler) saveContract(w http.ResponseWriter, r *http.Request) {
	id, by := pathID(r), actorOf(r)
	var was *Contract
	var before []sqlc.ContractLinesRow
	if id != 0 {
		c, err := h.service.Contract(r.Context(), by.CompanyID, id)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		was, before = &c, c.Lines
	}
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	lines := contractLines(r)
	in, err := h.readContract(r, lines, before)
	if stale := shared.StillAsSeen(r.Context()); stale != nil {
		err = stale
	}
	if err == nil {
		id, err = h.service.SaveContract(shared.OnceOnly(r, "supplier contract"), by, id, in)
	}
	switch {
	case errors.Is(err, shared.ErrSentTwice):
		h.outcome(w, r, "/procurement/contracts", "", err)
	case errors.Is(err, ErrMovedOn), errors.Is(err, ErrNotFound):
		h.outcome(w, r, contractPage(id), "", err)
	case err != nil:
		h.contractForm(w, r, was, typed(r), lines, err)
	default:
		h.outcome(w, r, contractPage(id), "Kontrak disimpan sebagai draf / The contract was saved as a draft", nil)
	}
}

func (h *Handler) newVersion(w http.ResponseWriter, r *http.Request) {
	draft, made, err := h.service.NewVersion(r.Context(), actorOf(r), pathID(r))
	if err != nil {
		h.outcome(w, r, contractPage(pathID(r)), "", err)
		return
	}
	message := "Versi baru dibuat sebagai draf; yang lama berlaku sampai versi ini mulai / The new version was made as a draft; the old one counts until this one begins"
	if !made {
		message = "Versi berikutnya sudah ada; ini halamannya / There is a next version already; this is its page"
	}
	h.outcome(w, r, contractPage(draft), message, nil)
}

func (h *Handler) moveContract(name string) http.HandlerFunc {
	done := map[string]string{"submit": "Kontrak diajukan; orang lain memutuskannya / The contract was submitted; somebody else decides", "approve": "Kontrak disetujui / The contract was approved", "reject": "Kontrak dikembalikan / The contract was sent back",
		"withdraw": "Kontrak menjadi draf lagi / The contract is a draft again", "cancel": "Draf dibatalkan / The draft was cancelled", "terminate": "Kontrak diakhiri / The contract was ended"}[name]
	return func(w http.ResponseWriter, r *http.Request) {
		id := pathID(r)
		h.outcome(w, r, contractPage(id), done, h.service.MoveContract(r.Context(), actorOf(r), id, name, r.PostFormValue("was"), r.PostFormValue("reason")))
	}
}

// terms tells the form of an order what a contract says about a product that was chosen.
func (h *Handler) terms(w http.ResponseWriter, r *http.Request) {
	query, by := r.URL.Query(), actorOf(r)
	name, supplier := strings.TrimSpace(query.Get("product")), shared.FormID(query.Get("supplier_id"))
	asked, err := quantity(query.Get("qty"))
	if err != nil {
		asked = nothing // not entered yet
	}
	found, err := h.choices.Find(r.Context(), by.CompanyID, []string{name})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	answer := struct {
		Price string `json:"price,omitempty"`
		Days  int    `json:"days"`
		Text  string `json:"text,omitempty"`
	}{}
	if product, known := found[name]; known && supplier != 0 {
		unit, err := product.UnitNamed(query.Get("unit"), choices.Buying)
		if err != nil {
			unit = units.Unit{} // not entered yet
		}
		if of, err := unit.ToBase(asked.Float64(), product.Unit); err == nil {
			asked = fx.Exact(of)
		}
		currency := strings.ToUpper(strings.TrimSpace(query.Get("currency")))
		terms, err := h.service.Terms(r.Context(), by.CompanyID, supplier, currency, []int64{product.ID}, []string{asked.String()})
		if err != nil {
			h.fail(w, r, err)
			return
		}
		if term := terms[0]; term != nil {
			answer.Days = term.Days
			agreed := fmt.Sprintf("%s: %s %s", term.Number, term.Currency, short(term.PriceFor(unit)))
			if !unit.Base() {
				agreed += "/" + unit.Name
			}
			switch {
			case !term.Own:
				answer.Text = fmt.Sprintf("Kontrak dengan %s: %s / Contract with %s: %s", plain(term.Supplier), agreed, plain(term.Supplier), agreed)
			case !term.Applies:
				answer.Text = fmt.Sprintf("Kontrak %s mulai jumlah %s / Contract %s from a quantity of %s", agreed, short(term.From), agreed, short(term.From))
			default:
				answer.Text = fmt.Sprintf("Kontrak %s, %d hari / Contract %s, %d days", agreed, term.Days, agreed, term.Days)
			}
			if term.Own && term.Applies && term.Currency == currency {
				answer.Price = short(term.PriceFor(unit))
			}
			if !term.Own || !term.Applies {
				answer.Days = 0
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(answer); err != nil {
		h.logger.WarnContext(r.Context(), "terms of a contract", slog.Any("error", err))
	}
}

func (h *Handler) listDifferences(w http.ResponseWriter, r *http.Request) {
	accepted := r.URL.Query().Get("state") == "accepted"
	rows, err := h.service.q.ListOrderDifferences(r.Context(), sqlc.ListOrderDifferencesParams{CompanyID: actorOf(r).CompanyID, Accepted: accepted})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "differences", "Pesanan yang berbeda dari kontrak / Orders that differ from contracts", map[string]any{"Orders": rows, "Accepted": accepted})
}

func (h *Handler) acceptDifferences(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	h.outcome(w, r, "/procurement/pos/"+strconv.FormatInt(id, 10), "Selisih diterima; pesanan dapat disetujui / The difference was accepted; the order can be approved", h.service.AcceptDifferences(r.Context(), actorOf(r), id, r.PostFormValue("reason")))
}
