package cmms

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	errEntries      = shared.NewValidationError("", "Isi kode dan nama, dan angka yang tidak negatif / Enter a code and a name, and numbers that are not negative")
	errSchedule     = shared.NewValidationError("", "Isi nama, frekuensi, dan jenis meter bila memakai meter / Enter a name, a frequency, and the kind of meter if it goes by one")
	errWithinItself = shared.NewValidationError("", "Aset tidak dapat menjadi bagian dari dirinya sendiri / An asset cannot be part of itself")
	errRetired      = shared.NewValidationError("", "Aset ini sudah dihentikan; pakai lagi asetnya dulu / This asset is retired; bring it back into use first")
)

// AssetStatuses are the statuses of an asset. One that is DECOMMISSIONED or SCRAPPED is retired.
var AssetStatuses = []string{"ACTIVE", "INACTIVE", "DECOMMISSIONED", "SCRAPPED"}

// Retired says whether nobody uses the asset any more, so that it needs no regular maintenance.
func (a Asset) Retired() bool { return a.Status == "DECOMMISSIONED" || a.Status == "SCRAPPED" }

// FrequencyTypes are how often a schedule can be due.
var FrequencyTypes = []string{FrequencyDaily, FrequencyWeekly, FrequencyMonthly, FrequencyQuarterly, FrequencySemiAnnual, FrequencyAnnual, FrequencyMeterBased}

// UpdateAsset changes an asset. When it is retired, its schedules are paused.
func (s *Service) UpdateAsset(ctx context.Context, id int64, status string, in CreateAssetRequest) error {
	if in.Validate() != nil || !slices.Contains(AssetStatuses, status) {
		return errEntries
	}
	if in.LocationID != nil {
		if _, err := s.locationForCompany(ctx, *in.LocationID, in.CompanyID); err != nil {
			return err
		}
	}
	var paused int64
	err := pgx.BeginFunc(ctx, s.pool(), func(tx pgx.Tx) error {
		if err := shared.StillAsSeen(ctx); err != nil {
			return err
		}
		if in.ParentID != nil {
			var found, inside bool
			if err := tx.QueryRow(ctx, `WITH RECURSIVE outer_assets AS (
					SELECT a.id,a.parent_id FROM assets a WHERE a.id=$1 AND a.company_id=$2 UNION SELECT a.id,a.parent_id FROM assets a JOIN outer_assets o ON a.id=o.parent_id WHERE a.company_id=$2)
				SELECT COUNT(*)>0,COALESCE(BOOL_OR(id=$3),FALSE) FROM outer_assets`, *in.ParentID, in.CompanyID, id).Scan(&found, &inside); err != nil {
				return err
			}
			if !found {
				return ErrAssetNotFound
			}
			if inside {
				return errWithinItself
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE assets SET code=$3,name=$4,description=NULLIF($5,''),asset_type=$6,parent_id=$7,location_id=$8,manufacturer=NULLIF($9,''),model=NULLIF($10,''),serial_number=NULLIF($11,''),
				install_date=$12::date,warranty_expiry=$13::date,status=$14,criticality=$15,updated_at=NOW() WHERE id=$1 AND company_id=$2`,
			id, in.CompanyID, in.Code, in.Name, in.Description, in.AssetType, in.ParentID, in.LocationID, in.Manufacturer, in.Model, in.SerialNumber, in.InstallDate, in.WarrantyExpiry, status, in.Criticality)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrAssetNotFound
		}
		if (Asset{Status: status}).Retired() {
			tag, err = tx.Exec(ctx, `UPDATE pm_schedules SET active=FALSE,updated_at=NOW() WHERE asset_id=$1 AND company_id=$2 AND active`, id, in.CompanyID)
			paused = tag.RowsAffected()
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("cmms: change asset %d: %w", id, err)
	}
	s.record(ctx, in.ActorID, AuditEntityAsset, "update", id, map[string]any{"company_id": in.CompanyID, "code": in.Code, "name": in.Name, "status": status, "schedules_paused": paused})
	return nil
}

// UpdateSparePart changes a spare part. What work orders have been issued goes back to the stock that it came from.
func (s *Service) UpdateSparePart(ctx context.Context, id int64, in CreateSparePartRequest) error {
	if in.Validate() != nil {
		return errEntries
	}
	if err := shared.StillAsSeen(ctx); err != nil {
		return err
	}
	if err := s.checkStockLink(ctx, in); err != nil {
		return err
	}
	tag, err := s.pool().Exec(ctx, `UPDATE spare_parts SET code=$3,name=$4,description=NULLIF($5,''),category=NULLIF($6,''),unit_of_measure=$7,min_quantity=$8,max_quantity=$9,reorder_point=$10,lead_time_days=$11,unit_cost=$12,
			critical_spare=$13,product_id=$14,warehouse_id=$15,updated_at=NOW() WHERE id=$1 AND company_id=$2`,
		id, in.CompanyID, in.Code, in.Name, in.Description, in.Category, in.UnitOfMeasure, in.MinQuantity, in.MaxQuantity, in.ReorderPoint, in.LeadTimeDays, in.UnitCost, in.CriticalSpare, in.ProductID, in.WarehouseID)
	if err != nil {
		return fmt.Errorf("cmms: change spare part %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSparePartNotFound
	}
	s.record(ctx, in.ActorID, AuditEntitySparePart, "update", id, map[string]any{"company_id": in.CompanyID, "code": in.Code, "name": in.Name, "unit_cost": in.UnitCost, "reorder_point": in.ReorderPoint, "product_id": in.ProductID, "warehouse_id": in.WarehouseID})
	return nil
}

// ScheduleSteps lists what every work order of a schedule starts with.
func (s *Service) ScheduleSteps(ctx context.Context, companyID, scheduleID int64) ([]string, error) {
	rows, err := s.pool().Query(ctx, `SELECT BTRIM(t.title) FROM pm_schedules p JOIN task_template_steps t ON t.task_template_id=p.task_template_id WHERE p.id=$1 AND p.company_id=$2 ORDER BY t.sequence,t.id`, scheduleID, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// UpdatePMSchedule changes a schedule. Its asset stays.
func (s *Service) UpdatePMSchedule(ctx context.Context, id int64, in CreatePMScheduleRequest) error {
	before, err := s.GetPMSchedule(ctx, id, in.CompanyID)
	if err != nil {
		return err
	}
	in.AssetID, in.TaskTemplateID = before.AssetID, before.TaskTemplateID
	if in.Validate() != nil || !slices.Contains(FrequencyTypes, in.FrequencyType) || in.NextDueMeter != nil && *in.NextDueMeter < 0 {
		return errSchedule
	}
	if in.FrequencyType == FrequencyMeterBased {
		in.NextDueDate = nil
	} else {
		in.NextDueMeter, in.MeterReadingType = nil, ""
	}
	if err := s.firstDue(ctx, &in); err != nil {
		return err
	}
	if err := shared.StillAsSeen(ctx); err != nil {
		return err
	}
	if in.Active && !before.Active {
		if err := s.inUse(ctx, in.CompanyID, in.AssetID); err != nil {
			return err
		}
	}
	steps, err := s.ScheduleSteps(ctx, in.CompanyID, id)
	if err != nil {
		return err
	}
	if in.Steps = cleanSteps(in.Steps); !slices.Equal(steps, in.Steps) {
		// Another schedule may have the same template, so this one gets its own.
		if in.TaskTemplateID, err = s.stepsTemplate(ctx, in.CompanyID, in.Name, in.Steps, before.TaskTemplateID); err != nil {
			return fmt.Errorf("cmms: steps of the schedule: %w", err)
		}
	}
	tag, err := s.pool().Exec(ctx, `UPDATE pm_schedules SET name=$3,description=NULLIF($4,''),frequency_type=$5,frequency_value=$6,meter_reading_type=NULLIF($7,''),task_template_id=$8,next_due_date=$9::date,next_due_meter=$10,active=$11,updated_at=NOW()
		WHERE id=$1 AND company_id=$2 AND next_due_date IS NOT DISTINCT FROM $12::date AND next_due_meter IS NOT DISTINCT FROM $13`, id, in.CompanyID, in.Name, in.Description, in.FrequencyType, in.FrequencyValue, in.MeterReadingType, in.TaskTemplateID, in.NextDueDate, in.NextDueMeter, in.Active,
		before.NextDueDate, before.NextDueMeter)
	if err != nil {
		return fmt.Errorf("cmms: change schedule %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 { // the worker has made a work order of it in the meantime
		return shared.ErrChangedMeanwhile
	}
	s.record(ctx, in.ActorID, AuditEntityPMSchedule, "update", id, map[string]any{"company_id": in.CompanyID, "name": in.Name, "frequency_type": in.FrequencyType, "frequency_value": in.FrequencyValue, "next_due_date": in.NextDueDate, "next_due_meter": in.NextDueMeter, "active": in.Active, "steps": in.Steps})
	return nil
}

func cleanSteps(steps []string) []string {
	var clean []string
	for _, step := range steps {
		if step = strings.TrimSpace(step); step != "" {
			clean = append(clean, step)
		}
	}
	return clean
}

// PausePMSchedule stops the work orders of a schedule, or lets them go on. What fell due in between is made up for once.
func (s *Service) PausePMSchedule(ctx context.Context, companyID, id, actorID int64, active bool) error {
	schedule, err := s.GetPMSchedule(ctx, id, companyID)
	if err != nil {
		return err
	}
	if schedule.Active == active {
		return nil
	}
	if active {
		if err := s.inUse(ctx, companyID, schedule.AssetID); err != nil {
			return err
		}
	}
	if _, err := s.pool().Exec(ctx, `UPDATE pm_schedules SET active=$3,updated_at=NOW() WHERE id=$1 AND company_id=$2`, id, companyID, active); err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntityPMSchedule, map[bool]string{true: "resume", false: "pause"}[active], id, map[string]any{"company_id": companyID, "name": schedule.Name})
	return nil
}

// inUse refuses an asset that is retired.
func (s *Service) inUse(ctx context.Context, companyID, assetID int64) error {
	asset, err := s.AssetForCompany(ctx, assetID, companyID)
	if err == nil && asset.Retired() {
		err = errRetired
	}
	return err
}
