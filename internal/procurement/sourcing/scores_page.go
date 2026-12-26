package sourcing

import (
	"context"
	"html/template"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/odyssey-erp/odyssey-erp/internal/analytics/svg"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

func (h *Handler) listScorecards(w http.ResponseWriter, r *http.Request) {
	query, page, company := r.URL.Query(), pageOf(r), actorOf(r).CompanyID
	state := query.Get("state")
	if state != ScoreDraft && state != ScorePublished {
		state = ""
	}
	filter := sqlc.ListScorecardsParams{CompanyID: company, SupplierID: shared.FormID(query.Get("supplier_id")), Month: date(month(query.Get("month"))), State: state, RowLimit: scoreRows + 1, RowOffset: int32((page - 1) * scoreRows)} // #nosec G115 -- bounded by pageOf
	rows, err := h.service.q.ListScorecards(r.Context(), filter)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	suppliers, err := h.choices.Suppliers(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Cards": rows[:min(len(rows), scoreRows)], "State": state, "Supplier": idText(filter.SupplierID), "Suppliers": suppliers, "Month": ""}
	if filter.Month.Valid {
		data["Month"] = filter.Month.Time.Format("2006-01")
	}
	parts(data, page, len(rows) > scoreRows)
	h.render(w, r, http.StatusOK, "scorecards", "Nilai pemasok / Scores of suppliers", data)
}

func (h *Handler) showScorecard(w http.ResponseWriter, r *http.Request) {
	card, err := h.service.Scorecard(r.Context(), actorOf(r).CompanyID, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	may := h.may(r)
	h.render(w, r, http.StatusOK, "scorecard", "Nilai pemasok / Score of a supplier", map[string]any{"S": card, "Orders": may("procurement.view"), "Requests": may(shared.PermProcurementRFQView, shared.PermProcurementRFQManage),
		"Judges": card.Status == ScoreDraft && may(permScoreJudge, shared.PermSupplierRatingManage), "Publishes": card.Status == ScoreDraft && may(permScorePublish, shared.PermSupplierRatingManage)})
}

// scoreStep serves a button of a scorecard.
func (h *Handler) scoreStep(done string, do func(r *http.Request, by Actor, id int64, was string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := pathID(r)
		h.outcome(w, r, "/procurement/scorecards/"+strconv.FormatInt(id, 10), done, do(r, actorOf(r), id, r.PostFormValue("was")))
	}
}

// SupplierCourse is what the page of a supplier shows of its scorecards.
type SupplierCourse struct {
	Cards []sqlc.ListScorecardsRow
	Chart template.HTML // of the totals, from two months on
}

// SupplierCourse returns the published scorecards of a supplier to somebody who may see them, and nil to others.
func (h *Handler) SupplierCourse(r *http.Request, companyID, supplierID int64) any {
	if !h.may(r)(shared.PermSupplierRatingView, shared.PermSupplierRatingManage) {
		return nil
	}
	course, err := h.course(r.Context(), companyID, supplierID)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "scores of a supplier", slog.Int64("supplier_id", supplierID), slog.Any("error", err))
		return nil
	}
	return course
}

func (h *Handler) course(ctx context.Context, companyID, supplierID int64) (*SupplierCourse, error) {
	cards, err := h.service.Course(ctx, companyID, supplierID)
	if err != nil {
		return nil, err
	}
	course := &SupplierCourse{Cards: cards}
	var totals []float64
	var months []string
	for _, card := range slices.Backward(cards) {
		if card.Total != "" {
			totals, months = append(totals, decimal(card.Total).Float64()), append(months, card.Month.Time.Format("01/06"))
		}
	}
	if len(totals) > 1 {
		if course.Chart, err = svg.Line(svg.DefaultWidth, svg.DefaultHeight, totals, months, svg.LineOpts{ShowDots: true, Padding: 48, Title: "Nilai / Score", Description: "Nilai keseluruhan per bulan / Total score by month"}); err != nil {
			return nil, err
		}
	}
	return course, nil
}
