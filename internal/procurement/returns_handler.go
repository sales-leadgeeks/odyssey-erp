package procurement

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

const returnRows = 200

func returnPage(id int64) string { return "/procurement/returns/" + strconv.FormatInt(id, 10) }

func (h *Handler) listReturns(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	filter := sqlc.ReturnsToSuppliersParams{CompanyID: companyID, Status: r.URL.Query().Get("status"), Search: strings.TrimSpace(r.URL.Query().Get("search"))}
	returns, err := h.documentsOf.queries.ReturnsToSuppliers(r.Context(), filter)
	if err != nil {
		h.logger.Error("list returns to suppliers", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.render(w, r, "pages/procurement/returns.html", map[string]any{
		"Returns": returns[:min(len(returns), returnRows)], "More": len(returns) > returnRows, "Filter": filter, "Statuses": []string{"DRAFT", "CONFIRMED", "CANCELLED"},
	}, http.StatusOK)
}

// returnsOf lists the returns of a receipt for its page.
func (h *Handler) returnsOf(r *http.Request, companyID, receipt int64) []sqlc.ReturnsToSuppliersRow {
	if !h.details {
		return nil
	}
	returns, err := h.documentsOf.queries.ReturnsToSuppliers(r.Context(), sqlc.ReturnsToSuppliersParams{CompanyID: companyID, ReceiptID: receipt})
	if err != nil {
		h.logger.Error("returns of a receipt", slog.Any("error", err))
	}
	return returns
}

func (h *Handler) newReturn(w http.ResponseWriter, r *http.Request) {
	h.returnForm(w, r, nil)
}

// returnForm shows what can still go back of a receipt, and after a mistake what was typed.
func (h *Handler) returnForm(w http.ResponseWriter, r *http.Request, problem error) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	id := number(chi.URLParam(r, "id"))
	doc, err := h.service.GRNDocument(r.Context(), companyID, id)
	var lines []sqlc.LinesToReturnRow
	if err == nil {
		lines, err = h.documentsOf.queries.LinesToReturn(r.Context(), sqlc.LinesToReturnParams{ReceiptID: id, CompanyID: companyID})
	}
	if errors.Is(err, ErrNotFound) || err == nil && len(lines) == 0 { // not posted
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("lines to return", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	of, err := h.unitsToReturn(r.Context(), companyID, lines)
	if err != nil {
		h.logger.Error("units of a return", slog.Any("error", err))
	}
	data := map[string]any{"Units": of, "GRN": doc.GRN, "Supplier": doc.Supplier, "Warehouse": doc.Warehouse, "Lines": lines, "Form": r.PostForm, "Today": time.Now().Format(time.DateOnly)}
	status := http.StatusOK
	if problem != nil {
		h.logger.Warn("return to a supplier", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, message(problem)
	}
	h.render(w, r, "pages/procurement/return_form.html", data, status)
}

// unitsToReturn are the further units of the products of a receipt, by its lines: those that are bought in, and the one that
// the goods came in.
func (h *Handler) unitsToReturn(ctx context.Context, companyID int64, lines []sqlc.LinesToReturnRow) (map[int64][]units.Unit, error) {
	if h.choices == nil {
		return nil, nil
	}
	names := make([]string, len(lines))
	for i, line := range lines {
		names[i] = "#" + strconv.FormatInt(line.ProductID, 10)
	}
	found, err := h.choices.Find(ctx, companyID, names)
	of := map[int64][]units.Unit{}
	for i, line := range lines {
		product := found[names[i]]
		of[line.ID] = product.BuyingUnits()
		if came := product.UnitOf(line.UnitID); !came.Base() && !slices.Contains(of[line.ID], came) {
			of[line.ID] = append(of[line.ID], came)
		}
	}
	return of, err
}

func (h *Handler) createReturn(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	receipt := number(chi.URLParam(r, "id"))
	created, err := func() (GoodsReturnGRN, error) {
		if err := r.ParseForm(); err != nil {
			return GoodsReturnGRN{}, ErrNothingReturned
		}
		input := CreateGoodsReturnGRNInput{GRNID: receipt, CompanyID: companyID, Reason: strings.TrimSpace(r.PostFormValue("reason")), CreatedBy: currentUser(r)}
		if input.Reason == "" {
			return GoodsReturnGRN{}, ErrReturnReason
		}
		if note := strings.TrimSpace(r.PostFormValue("notes")); note != "" {
			input.Notes = &note
		}
		var err error
		if input.ReturnDate, err = shared.DayOr(r.PostFormValue("return_date"), time.Now()); err != nil {
			return GoodsReturnGRN{}, err
		}
		lines, err := h.documentsOf.queries.LinesToReturn(r.Context(), sqlc.LinesToReturnParams{ReceiptID: receipt, CompanyID: companyID})
		if err != nil {
			return GoodsReturnGRN{}, err
		}
		var of map[int64][]units.Unit
		for i, line := range lines {
			quantity, err := shared.ParseOptionalAmount(r.PostFormValue("quantity_" + strconv.FormatInt(line.ID, 10)))
			if err != nil {
				return GoodsReturnGRN{}, err
			}
			if quantity != 0 {
				returned := GoodsReturnGRNLineInput{GRNLineID: line.ID, ProductID: line.ProductID, LineOrder: i}
				var unit units.Unit
				if text := strings.TrimSpace(r.PostFormValue("unit_" + strconv.FormatInt(line.ID, 10))); text != "" && text != line.Unit {
					if of == nil {
						if of, err = h.unitsToReturn(r.Context(), companyID, lines); err != nil {
							return GoodsReturnGRN{}, err
						}
					}
					at := slices.IndexFunc(of[line.ID], func(u units.Unit) bool { return u.Name == text })
					if at < 0 {
						return GoodsReturnGRN{}, shared.NewValidationError("", line.Sku+" tidak memiliki satuan ini / "+line.Sku+" does not have this unit")
					}
					unit = of[line.ID][at]
				}
				if returned.QuantityReturned, _, returned.Written, err = unit.Write(quantity, 0, line.Unit, 4); err != nil {
					return GoodsReturnGRN{}, err
				}
				input.Lines = append(input.Lines, returned)
			}
		}
		if len(input.Lines) == 0 {
			return GoodsReturnGRN{}, ErrNothingReturned
		}
		return h.service.CreateGoodsReturnGRN(r.Context(), input)
	}()
	if err != nil {
		if !writeCompanyScopeError(w, r, err) {
			h.returnForm(w, r, err)
		}
		return
	}
	h.redirectWithFlash(w, r, returnPage(created.ID), "success", "Pengembalian dibuat; konfirmasi saat barang keluar / The return was made; confirm it when the goods leave")
}

func (h *Handler) showReturn(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	id := number(chi.URLParam(r, "id"))
	document, err := h.documentsOf.queries.ReturnToSupplier(r.Context(), sqlc.ReturnToSupplierParams{ID: id, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	var lines []sqlc.LinesOfReturnRow
	var credits []sqlc.CreditsOfReturnRow
	if err == nil {
		lines, err = h.documentsOf.queries.LinesOfReturn(r.Context(), id)
	}
	if err == nil {
		credits, err = h.documentsOf.queries.CreditsOfReturn(r.Context(), sqlc.CreditsOfReturnParams{ReturnID: id, CompanyID: companyID})
	}
	if err != nil {
		h.logger.Error("show return to a supplier", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.render(w, r, "pages/procurement/return_detail.html", map[string]any{
		"Return": document, "Lines": lines, "Credits": credits, "Edits": h.may(r, "procurement.edit"),
		"Credit": h.may(r, shared.PermFinanceAPDebitNoteCreate), "SeesCredits": h.may(r, shared.PermFinanceAPView),
	}, http.StatusOK)
}

// returnAction serves a button of a return, and tells on its page how it ended.
func (h *Handler) returnAction(done string, act func(ctx context.Context, companyID, id, actor int64) (GoodsReturnGRN, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		companyID, ok := requireCompany(w, r)
		if !ok {
			return
		}
		id := number(chi.URLParam(r, "id"))
		if _, err := act(r.Context(), companyID, id, currentUser(r)); err != nil {
			if writeCompanyScopeError(w, r, err) {
				return
			}
			h.logger.Warn("return to a supplier", slog.Any("error", err))
			text, held := inventory.QualityHoldMessage(err)
			if !held {
				text = message(err)
			}
			h.redirectWithFlash(w, r, returnPage(id), "error", text)
			return
		}
		h.redirectWithFlash(w, r, returnPage(id), "success", done)
	}
}
