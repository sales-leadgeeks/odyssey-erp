package sourcing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Notifier sends a notice to somebody.
type Notifier interface {
	Dispatch(context.Context, notifications.Message) error
}

// Watch is what the worker does once a day, for all companies: contracts that are over expire, people are told about those
// that end soon, and suppliers get their scorecards of last month. What fails is done the next day. by is recorded for the
// contracts, if there is such a user.
func (s *Service) Watch(ctx context.Context, logger *slog.Logger, notifier Notifier, by int64, today time.Time) error {
	ended, err := s.q.EndContracts(ctx, date(today))
	for _, contract := range ended {
		logger.InfoContext(ctx, "a contract has expired", slog.Int64("company_id", contract.CompanyID), slog.String("number", contract.Number))
		if by > 0 {
			err = errors.Join(err, shared.RecordAudit(ctx, s.pool, shared.AuditLog{CompanyID: contract.CompanyID, ActorID: by, Action: "expire", Entity: contractEntity, EntityID: fmt.Sprint(contract.ID), Meta: map[string]any{"number": contract.Number}}))
		}
	}
	return errors.Join(err, s.tellAboutContracts(ctx, notifier, today), s.scoreAll(ctx, logger, lastMonth(today)))
}

// tellAboutContracts tells those who manage contracts about each that ends within its days of notice, once for each last
// day.
func (s *Service) tellAboutContracts(ctx context.Context, notifier Notifier, today time.Time) error {
	contracts, err := s.q.ContractsAboutToEnd(ctx, date(today))
	if err != nil {
		return err
	}
	people := map[int64][]int64{}
	var failures []error
	for _, contract := range contracts {
		company, day := contract.CompanyID, dayText(contract.EffectiveTo.Time)
		if _, known := people[company]; !known {
			if people[company], err = notifications.PeopleWith(ctx, s.pool, company, shared.PermProcurementContractManage); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		var failed error
		for _, person := range people[company] {
			failed = errors.Join(failed, notifier.Dispatch(ctx, notifications.Message{RecipientID: person, Type: notifications.TypeContractEnds, DedupeKey: fmt.Sprintf("contract:%d:%s", contract.ID, day),
				Title: "Kontrak pemasok segera berakhir / A supplier contract ends soon", Body: notifications.Plain(fmt.Sprintf("%s, %s: %s", contract.Number, contract.Supplier, day)), URL: shared.InCompany(contractPage(contract.ID), company)}))
		}
		if failed == nil && len(people[company]) > 0 { // otherwise again tomorrow
			failed = s.q.ToldAboutContract(ctx, sqlc.ToldAboutContractParams{ID: contract.ID, CompanyID: company})
		}
		failures = append(failures, failed)
	}
	return errors.Join(failures...)
}

func (s *Service) scoreAll(ctx context.Context, logger *slog.Logger, month time.Time) error {
	companies, err := s.q.CompaniesWithSuppliers(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, company := range companies {
		made, err := s.ScoreMonth(ctx, company, month)
		if err != nil {
			failures = append(failures, fmt.Errorf("scorecards of company %d: %w", company, err))
		}
		if made > 0 {
			logger.InfoContext(ctx, "scorecards of suppliers", slog.Int64("company_id", company), slog.String("month", month.Format("2006-01")), slog.Int("count", made))
		}
	}
	return errors.Join(failures...)
}
