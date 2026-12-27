package qms

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Objectives of quality: a number that the company wants to reach, whose it is, and what has been measured. What was measured
// last says whether it is met.

// ObjectiveActive is the status of an objective that is followed. Nothing is measured for the others.
const ObjectiveActive = "ACTIVE"

// What somebody chooses from.
var (
	ObjectiveKinds       = []string{"FPY", "OTD", "DPPM", "COQ", "CUSTOMER_COMPLAINTS", "OTHER"}
	ObjectiveFrequencies = []string{"DAILY", "WEEKLY", "MONTHLY", "QUARTERLY", "ANNUAL"}
	ObjectiveStates      = []string{ObjectiveActive, "ACHIEVED", "INACTIVE"}
)

// ObjectiveInput is an objective as somebody writes it. The target is a decimal.
type ObjectiveInput struct {
	Name, Description, Kind, Target, Unit, Frequency, Status string
	LowerIsBetter                                            bool
	OwnerID                                                  int64
	StartDate                                                time.Time
	EndDate                                                  *time.Time
}

func (in *ObjectiveInput) check() error {
	in.Name, in.Description, in.Unit = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description), strings.TrimSpace(in.Unit)
	switch {
	case in.Name == "" || utf8.RuneCountInString(in.Name) > 200:
		return refuse("Beri sasaran ini nama, paling banyak 200 huruf / Give this objective a name, at most 200 letters")
	case utf8.RuneCountInString(in.Description) > 2000 || utf8.RuneCountInString(in.Unit) > 20:
		return refuse("Keterangan atau satuannya terlalu panjang / The description or the unit is too long")
	case in.Kind == "" || !slices.Contains(ObjectiveFrequencies, in.Frequency) || !slices.Contains(ObjectiveStates, in.Status):
		return refuse("Pilih jenis, seberapa sering, dan status / Choose the kind, how often, and the status")
	case in.OwnerID <= 0:
		return refuse("Pilih siapa yang bertanggung jawab / Choose who is responsible")
	case in.StartDate.IsZero() || in.EndDate != nil && in.EndDate.Before(in.StartDate):
		return refuse("Isi kapan mulai; akhirnya tidak sebelum itu / Enter when it starts; it does not end before that")
	}
	var err error
	in.Target, err = reading(in.Target)
	return err
}

// reading checks a number that somebody typed, and writes it as a decimal.
func reading(typed string) (string, error) {
	text, err := shared.ParseAmountText(strings.TrimSpace(typed))
	if err != nil {
		return "", err
	}
	value, err := fx.ParseDecimal(text)
	if err != nil {
		return "", err
	}
	if value.Cmp(fx.MustDecimal("999999999")) > 0 || value.Cmp(fx.MustDecimal("-999999999")) < 0 || value.Round(6).Cmp(value) != 0 {
		return "", refuse("Angkanya paling banyak sembilan angka di depan dan enam di belakang titik / A number has at most nine digits before the point and six after it")
	}
	return value.String(), nil
}

// Objectives lists the objectives of a company, of a status or all, with what was measured last.
func (s *Service) Objectives(ctx context.Context, companyID int64, status string) ([]sqlc.ObjectivesRow, error) {
	return s.repo.queries.Objectives(ctx, sqlc.ObjectivesParams{CompanyID: companyID, Status: status})
}

// Objective is one of them; ErrQualityObjectiveNotFound if the company does not have it.
func (s *Service) Objective(ctx context.Context, companyID, id int64) (sqlc.ObjectivesRow, error) {
	if id <= 0 {
		return sqlc.ObjectivesRow{}, ErrQualityObjectiveNotFound
	}
	rows, err := s.repo.queries.Objectives(ctx, sqlc.ObjectivesParams{CompanyID: companyID, ID: id})
	if err != nil {
		return sqlc.ObjectivesRow{}, err
	}
	if len(rows) == 0 {
		return sqlc.ObjectivesRow{}, ErrQualityObjectiveNotFound
	}
	return rows[0], nil
}

// ObjectiveMeasurements lists what was measured for an objective, the latest first. The one recorded last for a day is the one that
// counts for it.
func (s *Service) ObjectiveMeasurements(ctx context.Context, companyID, objectiveID int64) ([]sqlc.MeasurementsRow, error) {
	return s.repo.queries.Measurements(ctx, sqlc.MeasurementsParams{ObjectiveID: objectiveID, CompanyID: companyID})
}

// SaveObjective writes a new objective, or changes one. The caller has checked that its owner works in the company.
func (s *Service) SaveObjective(ctx context.Context, by By, id int64, in ObjectiveInput) (int64, error) {
	if err := in.check(); err != nil {
		return 0, err
	}
	err := pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := errors.Join(shared.StillAsSeen(ctx), shared.FirstTime(ctx, tx)); err != nil {
			return err
		}
		q, action := sqlc.New(tx), "update"
		if id == 0 {
			action = "create"
			var err error
			if id, err = q.AddObjective(ctx, sqlc.AddObjectiveParams{CompanyID: by.CompanyID, Name: in.Name, Description: in.Description, MetricType: in.Kind, TargetValue: in.Target, LowerIsBetter: in.LowerIsBetter, Unit: in.Unit,
				Frequency: in.Frequency, OwnerID: in.OwnerID, Status: in.Status, StartDate: optDate(&in.StartDate), EndDate: optDate(in.EndDate)}); err != nil {
				return err
			}
		} else {
			changed, err := q.ChangeObjective(ctx, sqlc.ChangeObjectiveParams{ID: id, CompanyID: by.CompanyID, Name: in.Name, Description: in.Description, MetricType: in.Kind, TargetValue: in.Target, LowerIsBetter: in.LowerIsBetter,
				Unit: in.Unit, Frequency: in.Frequency, OwnerID: in.OwnerID, Status: in.Status, StartDate: optDate(&in.StartDate), EndDate: optDate(in.EndDate)})
			if err != nil {
				return err
			}
			if changed == 0 {
				return ErrQualityObjectiveNotFound
			}
		}
		return s.recordTx(ctx, tx, by.UserID, AuditEntityQualityObjective, action, id, map[string]any{"company_id": by.CompanyID, "target": in.Target, "status": in.Status, "owner_id": in.OwnerID})
	})
	return id, err
}

// MeasurementInput is what was measured on a day. The value is a decimal.
type MeasurementInput struct {
	Value, Notes string
	Date         *time.Time
}

// RecordMeasurement writes down what was measured for an objective that is followed. Its owner does, and whoever manages them.
func (s *Service) RecordMeasurement(ctx context.Context, by By, manages bool, id int64, in MeasurementInput) error {
	objective, err := s.Objective(ctx, by.CompanyID, id)
	if err != nil {
		return err
	}
	if !manages && objective.OwnerID != by.UserID {
		return ErrNotObjectiveOwner
	}
	value, err := reading(in.Value)
	if err != nil {
		return err
	}
	in.Notes = strings.TrimSpace(in.Notes)
	switch {
	case in.Date == nil || in.Date.After(shared.BusinessToday()):
		return refuse("Isi kapan diukur, paling lambat hari ini / Enter when it was measured, today at the latest")
	case in.Date.Before(objective.StartDate.Time):
		return refuse("Tanggalnya sebelum sasaran ini mulai / The date is before this objective starts")
	case utf8.RuneCountInString(in.Notes) > 500:
		return refuse("Catatannya terlalu panjang / The note is too long")
	}
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		measurement, err := sqlc.New(tx).AddMeasurement(ctx, sqlc.AddMeasurementParams{ObjectiveID: id, CompanyID: by.CompanyID, Value: value, MeasurementDate: optDate(in.Date), Notes: in.Notes, RecordedBy: by.UserID})
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("Sasaran ini tidak diikuti lagi / This objective is not followed any more")
		}
		if err != nil {
			return err
		}
		return s.recordTx(ctx, tx, by.UserID, AuditEntityQualityObjective, "measure", id, map[string]any{"company_id": by.CompanyID, "measurement_id": measurement, "value": value})
	})
}
