package sourcing

import (
	"context"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// SaveSettings keeps what the company decided about its suppliers.
func (s *Service) SaveSettings(ctx context.Context, by Actor, rule string) error {
	if !slices.Contains([]string{RuleOff, RuleWarn, RuleStop}, rule) {
		return refuse("Pilih salah satu aturan / Choose one of the rules")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := sqlc.New(tx).SaveContractRule(ctx, sqlc.SaveContractRuleParams{CompanyID: by.CompanyID, ContractRule: rule, ActorID: by.UserID}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "change", "procurement_settings", by.CompanyID, map[string]any{"contract_rule": rule})
	})
}

func (h *Handler) showSettings(w http.ResponseWriter, r *http.Request) {
	rule, err := h.service.Rule(r.Context(), actorOf(r).CompanyID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.settingsForm(w, r, map[string]string{"contract_rule": rule}, nil)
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
	if err := h.service.SaveSettings(r.Context(), actorOf(r), field(r, "contract_rule")); err != nil {
		h.settingsForm(w, r, typed(r), err)
		return
	}
	h.outcome(w, r, "/procurement/settings", "Aturan disimpan / The rules were saved", nil)
}
