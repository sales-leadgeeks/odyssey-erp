package sourcing

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// settingsOf returns what a company decided about its suppliers, or what counts until it does.
func settingsOf(ctx context.Context, q *sqlc.Queries, companyID int64) (sqlc.ProcurementSetting, error) {
	settings, err := q.GetProcurementSettings(ctx, companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		w := usualWeights
		return sqlc.ProcurementSetting{CompanyID: companyID, ContractRule: RuleWarn, WeightDelivery: w.Delivery, WeightQuality: w.Quality, WeightPrice: w.Price, WeightAnswers: w.Answers, WeightJudgement: w.Judgement}, nil
	}
	return settings, err
}

// SaveSettings keeps what the company decided about its suppliers.
func (s *Service) SaveSettings(ctx context.Context, by Actor, rule string, w Weights) error {
	if !slices.Contains([]string{RuleOff, RuleWarn, RuleStop}, rule) {
		return refuse("Pilih salah satu aturan / Choose one of the rules")
	}
	sum := int32(0)
	for _, weight := range []int32{w.Delivery, w.Quality, w.Price, w.Answers, w.Judgement} {
		if weight < 0 || weight > 100 {
			return refuse("Setiap bobot antara 0 dan 100 / Each weight is between 0 and 100")
		}
		sum += weight
	}
	if sum != 100 {
		return refuse("Bobotnya harus berjumlah 100 / The weights have to add up to 100")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := sqlc.New(tx).SaveProcurementSettings(ctx, sqlc.SaveProcurementSettingsParams{CompanyID: by.CompanyID, ActorID: by.UserID, ContractRule: rule, WeightDelivery: w.Delivery, WeightQuality: w.Quality, WeightPrice: w.Price, WeightAnswers: w.Answers, WeightJudgement: w.Judgement}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "change", "procurement_settings", by.CompanyID, map[string]any{"contract_rule": rule, "weights": w})
	})
}

func (h *Handler) showSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := settingsOf(r.Context(), h.service.q, actorOf(r).CompanyID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	text := func(weight int32) string { return strconv.Itoa(int(weight)) }
	h.settingsForm(w, r, map[string]string{"contract_rule": settings.ContractRule, "delivery": text(settings.WeightDelivery), "quality": text(settings.WeightQuality), "price": text(settings.WeightPrice), "answers": text(settings.WeightAnswers), "judgement": text(settings.WeightJudgement)}, nil)
}

func (h *Handler) settingsForm(w http.ResponseWriter, r *http.Request, form map[string]string, problem error) {
	status, data := http.StatusOK, map[string]any{"Form": form}
	if problem != nil {
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	h.render(w, r, status, "settings", "Aturan pengadaan / Purchasing rules", data)
}

func (h *Handler) saveSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	weight := func(name string) int32 {
		value, err := strconv.ParseInt(field(r, name), 10, 32)
		if err != nil {
			return -1 // which is refused
		}
		return int32(value)
	}
	weights := Weights{Delivery: weight("delivery"), Quality: weight("quality"), Price: weight("price"), Answers: weight("answers"), Judgement: weight("judgement")}
	if err := h.service.SaveSettings(r.Context(), actorOf(r), field(r, "contract_rule"), weights); err != nil {
		h.settingsForm(w, r, typed(r), err)
		return
	}
	h.outcome(w, r, "/procurement/settings", "Aturan disimpan / The rules were saved", nil)
}
