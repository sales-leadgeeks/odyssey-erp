package cmms

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	errLimits     = shared.NewValidationError("", "Urutan batas: alarm bawah, peringatan bawah, peringatan atas, alarm atas / The order of the limits is lower alarm, lower warning, upper warning, upper alarm")
	errLimitValue = shared.NewValidationError("", "Isi angka yang benar, atau kosongkan / Enter a proper number, or none")
	errUnit       = shared.NewValidationError("", "Satuan paling banyak 20 karakter / A unit has 20 characters at most")
	errKeepDays   = shared.NewValidationError("", "Isi jumlah hari dari 1 sampai 36500, atau kosongkan / Enter a number of days from 1 to 36500, or none")
)

// Limits are between what a sensor should measure, nil where there is none. Beyond a warning somebody should have a
// look, and beyond an alarm at once.
type Limits struct {
	AlarmLow, WarningLow, WarningHigh, AlarmHigh *float64
}

func (l Limits) check() error {
	var last *float64
	for _, limit := range []*float64{l.AlarmLow, l.WarningLow, l.WarningHigh, l.AlarmHigh} {
		if limit == nil {
			continue
		}
		if checkValue(*limit) != "" {
			return errLimitValue
		}
		if last != nil && *limit < *last {
			return errLimits
		}
		last = limit
	}
	for _, low := range []*float64{l.AlarmLow, l.WarningLow} {
		for _, high := range []*float64{l.WarningHigh, l.AlarmHigh} {
			if low != nil && high != nil && *low == *high { // nothing would be within
				return errLimits
			}
		}
	}
	return nil
}

// Beyond says which limit a value is beyond: how bad that is, in Indonesian and in English, and the limit. Without one,
// severity is empty. A value at a limit is within.
func (l Limits) Beyond(value float64) (severity, indonesian, english string, limit float64) {
	switch {
	case l.AlarmLow != nil && value < *l.AlarmLow:
		return "CRITICAL", "di bawah batas alarm", "below the alarm limit", *l.AlarmLow
	case l.AlarmHigh != nil && value > *l.AlarmHigh:
		return "CRITICAL", "di atas batas alarm", "above the alarm limit", *l.AlarmHigh
	case l.WarningLow != nil && value < *l.WarningLow:
		return "WARNING", "di bawah batas peringatan", "below the warning limit", *l.WarningLow
	case l.WarningHigh != nil && value > *l.WarningHigh:
		return "WARNING", "di atas batas peringatan", "above the warning limit", *l.WarningHigh
	}
	return "", "", "", 0
}

// lastDealtWith is when somebody dealt with the last alert of each sensor. The caller has locked them, so that nobody
// deals with one meanwhile.
func lastDealtWith(ctx context.Context, tx pgx.Tx, sensors []lockedSensor) (map[int64]time.Time, error) {
	ids := make([]int64, len(sensors))
	for i, sensor := range sensors {
		ids[i] = sensor.ID
	}
	rows, err := tx.Query(ctx, `SELECT sensor_id,MAX(resolved_at) FROM cmms_predictive_alerts WHERE sensor_id=ANY($1) AND resolved_at IS NOT NULL GROUP BY sensor_id`, ids)
	if err != nil {
		return nil, err
	}
	last := make(map[int64]time.Time, len(sensors))
	var sensor int64
	var at time.Time
	_, err = pgx.ForEachRow(rows, []any{&sensor, &at}, func() error { last[sensor] = at; return nil })
	return last, err
}

// raiseAlerts raises the alert of each sensor that has a reading beyond a limit, the worst one if there are several. A
// sensor has one open alert, which becomes critical when a warning turns into an alarm. Nothing is raised while a work
// order that was made of an alert is open, unless it got worse, nor for what was measured until somebody dealt with the
// last alert, if the caller asks for that. The caller has locked the sensors.
func raiseAlerts(ctx context.Context, tx pgx.Tx, companyID int64, sensors []lockedSensor, readings []storedReading, dealtWith map[int64]time.Time) ([]PredictiveAlert, error) {
	var raised []PredictiveAlert
	for _, sensor := range sensors {
		until, dealt := dealtWith[sensor.ID]
		var worst PredictiveAlert
		for _, reading := range readings {
			if reading.SensorID != sensor.ID || worst.Severity == "CRITICAL" || dealt && !reading.At.After(until) {
				continue
			}
			severity, indonesian, english, limit := sensor.Beyond(reading.Value)
			if severity == "" || severity == worst.Severity {
				continue
			}
			value := func(v float64) string {
				return strings.TrimSpace(strconv.FormatFloat(v, 'f', -1, 64) + " " + sensor.Unit)
			}
			worst = PredictiveAlert{CompanyID: companyID, SensorID: &sensor.ID, Severity: severity, GeneratedAt: reading.At,
				Description: fmt.Sprintf("%s: %s %s %s / %s: %s is %s %s", sensor.Code, value(reading.Value), indonesian, value(limit), sensor.Code, value(reading.Value), english, value(limit))}
		}
		if worst.Severity == "" {
			continue
		}
		err := tx.QueryRow(ctx, `INSERT INTO cmms_predictive_alerts(company_id,asset_id,sensor_id,severity,description,generated_at)
			SELECT s.company_id,s.asset_id,s.id,$3::text,$4,$5::timestamptz FROM cmms_iot_sensors s WHERE s.id=$2 AND s.company_id=$1
				AND NOT EXISTS (SELECT 1 FROM cmms_predictive_alerts p JOIN work_orders o ON o.id=p.work_order_id AND `+openOrder+` WHERE p.sensor_id=s.id AND (p.severity='CRITICAL' OR $3::text='WARNING'))
			ON CONFLICT (sensor_id) WHERE resolved_at IS NULL AND sensor_id IS NOT NULL
				DO UPDATE SET severity=EXCLUDED.severity,description=EXCLUDED.description WHERE cmms_predictive_alerts.severity='WARNING' AND EXCLUDED.severity='CRITICAL'
			RETURNING id,asset_id,xmax<>0`, companyID, sensor.ID, worst.Severity, worst.Description, worst.GeneratedAt).Scan(&worst.ID, &worst.AssetID, &worst.Worse)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cmms: raise the alert of a sensor: %w", err)
		}
		raised = append(raised, worst)
	}
	return raised, nil
}

// alertsRaised is called once for every alert that was opened or became critical, after it was stored and whoever caused
// it: a device, or a person who entered a reading or changed limits, who is in the audit trail then (actorID, 0 for a
// device). People hear of it a few minutes later, see package duties, so that nothing holds up the device that waits for its answer.
func (s *Service) alertsRaised(ctx context.Context, actorID int64, alerts []PredictiveAlert) {
	for _, alert := range alerts {
		if actorID > 0 {
			s.record(ctx, actorID, AuditEntityPredictiveAlert, map[bool]string{false: "create", true: "worse"}[alert.Worse], alert.ID, map[string]any{"company_id": alert.CompanyID, "asset_id": alert.AssetID, "sensor_id": alert.SensorID, "severity": alert.Severity})
		}
		slog.Default().Info("cmms: alert of a sensor", slog.Int64("alert_id", alert.ID), slog.Int64("company_id", alert.CompanyID), slog.String("severity", alert.Severity))
	}
}

// EvaluatePredictiveAlertsBatch compares the latest reading of every sensor in use with its limits, and raises the
// alerts that are not there. Readings and new limits do so by themselves; a sensor that came back into use does not.
func (s *Service) EvaluatePredictiveAlertsBatch(ctx context.Context, companyID, actorID int64) ([]PredictiveAlert, error) {
	if companyID <= 0 {
		return nil, errors.New("cmms: company id required")
	}
	if actorID <= 0 {
		return nil, errActorRequired
	}
	return s.lookAgain(ctx, companyID, 0, actorID)
}

// lookAgain raises the alerts for the latest reading of a sensor whose limits somebody has changed, also if they had
// dealt with an alert since: that was about other limits. For 0 it does so for all sensors in use, and leaves out what
// somebody has dealt with.
func (s *Service) lookAgain(ctx context.Context, companyID, id, actorID int64) ([]PredictiveAlert, error) {
	raised := []PredictiveAlert{}
	err := pgx.BeginFunc(ctx, s.pool(), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT sensor_code FROM cmms_iot_sensors WHERE company_id=$1 AND status='ACTIVE' AND ($2=0 OR id=$2)`, companyID, id)
		if err != nil {
			return err
		}
		codes, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		sensors, err := lockSensors(ctx, tx, companyID, codes)
		if err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, `SELECT 0::bigint,id,last_reading_value::float8,last_reading_at FROM cmms_iot_sensors WHERE company_id=$1 AND sensor_code=ANY($2) AND last_reading_at IS NOT NULL`, companyID, codes); err != nil {
			return err
		}
		latest, err := pgx.CollectRows(rows, pgx.RowToStructByPos[storedReading])
		if err != nil {
			return err
		}
		var dealtWith map[int64]time.Time
		if id == 0 {
			if dealtWith, err = lastDealtWith(ctx, tx, sensors); err != nil {
				return err
			}
		}
		found, err := raiseAlerts(ctx, tx, companyID, sensors, latest, dealtWith)
		raised = append(raised, found...)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.alertsRaised(ctx, actorID, raised)
	return raised, nil
}

// SetLimits sets the unit and the limits of a sensor. If its latest reading is beyond new limits, the alert is raised at
// once.
func (s *Service) SetLimits(ctx context.Context, companyID, id, actorID int64, unit string, limits Limits) error {
	if actorID <= 0 {
		return errActorRequired
	}
	if unit = strings.TrimSpace(unit); unit != "" && !shared.DeviceText(unit, 20) {
		return errUnit
	}
	for _, limit := range []*float64{limits.AlarmLow, limits.WarningLow, limits.WarningHigh, limits.AlarmHigh} {
		if limit != nil && !math.IsNaN(*limit) && !math.IsInf(*limit, 0) {
			*limit = math.Round(*limit*1e4) / 1e4 // as a reading is stored
		}
	}
	if err := limits.check(); err != nil {
		return err
	}
	changed := false
	err := pgx.BeginFunc(ctx, s.pool(), func(tx pgx.Tx) error {
		if err := shared.StillAsSeen(ctx); err != nil {
			return err
		}
		var before, after string
		const text = `CONCAT_WS(' ',COALESCE(TRIM_SCALE(alarm_low)::text,'-'),COALESCE(TRIM_SCALE(warning_low)::text,'-'),COALESCE(TRIM_SCALE(warning_high)::text,'-'),COALESCE(TRIM_SCALE(alarm_high)::text,'-'),unit)`
		err := tx.QueryRow(ctx, `SELECT `+text+` FROM cmms_iot_sensors WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, companyID).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrIoTSensorNotFound
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE cmms_iot_sensors SET unit=$3,alarm_low=$4::float8,warning_low=$5::float8,warning_high=$6::float8,alarm_high=$7::float8,limits_changed_by=$8,limits_changed_at=NOW() WHERE id=$1 AND company_id=$2 RETURNING `+text,
			id, companyID, unit, limits.AlarmLow, limits.WarningLow, limits.WarningHigh, limits.AlarmHigh, actorID).Scan(&after); err != nil {
			return err
		}
		numbers := func(text string) []string { return strings.SplitN(text, " ", 5)[:4] } // without the unit
		changed = !slices.Equal(numbers(before), numbers(after))
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "limits", Entity: AuditEntityIoTSensor, EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"from": before, "to": after}})
	})
	if err != nil || !changed {
		return err
	}
	_, err = s.lookAgain(ctx, companyID, id, actorID)
	return err
}

// SensorDetail is what the page of a sensor shows.
type SensorDetail struct {
	ID                                int64
	Code, Kind, Unit, Status          string
	AssetID                           int64
	Asset                             string
	LastValue                         *float64
	LastAt                            *time.Time
	AlarmLow, WarningLow, WarningHigh *float64
	AlarmHigh                         *float64
	ChangedBy                         *string // who set the limits, nil when nobody has or they are gone
	ChangedAt                         *time.Time
}

// Limits of the sensor.
func (d SensorDetail) Limits() Limits {
	return Limits{d.AlarmLow, d.WarningLow, d.WarningHigh, d.AlarmHigh}
}

// SensorReading is a reading with its verdict.
type SensorReading struct {
	Value    float64
	At       time.Time
	Severity string
}

// SensorAlert is an alert of a sensor, open or not.
type SensorAlert struct {
	Severity, Description string
	At                    time.Time
	ResolvedAt            *time.Time
	OrderID               *int64
	Order                 *string
}

// shownReadings is how many readings the page of a sensor shows.
const shownReadings = 200

// Sensor reads a sensor with its latest readings, the newest first, and its latest alerts.
func (s *Service) Sensor(ctx context.Context, companyID, id int64) (SensorDetail, []SensorReading, []SensorAlert, error) {
	found, err := rowsOf[SensorDetail](ctx, s.pool(), `SELECT s.id,s.sensor_code,s.sensor_type,s.unit,s.status,a.id,a.code||' · '||a.name,s.last_reading_value::float8,s.last_reading_at,
			s.alarm_low::float8,s.warning_low::float8,s.warning_high::float8,s.alarm_high::float8,COALESCE(NULLIF(u.name,''),u.email),s.limits_changed_at
		FROM cmms_iot_sensors s JOIN assets a ON a.id=s.asset_id LEFT JOIN users u ON u.id=s.limits_changed_by WHERE s.id=$1 AND s.company_id=$2`, id, companyID)
	if err != nil {
		return SensorDetail{}, nil, nil, err
	}
	if len(found) == 0 {
		return SensorDetail{}, nil, nil, ErrIoTSensorNotFound
	}
	sensor := found[0]
	readings, err := rowsOf[SensorReading](ctx, s.pool(), `SELECT r.value::float8,r.timestamp,'' FROM cmms_iot_readings r JOIN cmms_iot_sensors s ON s.id=r.sensor_id WHERE r.sensor_id=$1 AND s.company_id=$2 ORDER BY r.timestamp DESC,r.id DESC LIMIT $3`, id, companyID, shownReadings)
	if err != nil {
		return sensor, nil, nil, err
	}
	for i := range readings {
		readings[i].Severity, _, _, _ = sensor.Limits().Beyond(readings[i].Value)
	}
	alerts, err := rowsOf[SensorAlert](ctx, s.pool(), `SELECT p.severity,p.description,p.generated_at,p.resolved_at,o.id,o.number FROM cmms_predictive_alerts p LEFT JOIN work_orders o ON o.id=p.work_order_id
		WHERE p.sensor_id=$1 AND p.company_id=$2 ORDER BY p.resolved_at IS NOT NULL,p.generated_at DESC,p.id DESC LIMIT 20`, id, companyID)
	return sensor, readings, alerts, err
}

// KeepReadings says for how many days a company keeps readings, 0 for ever.
func (s *Service) KeepReadings(ctx context.Context, companyID int64) (int, error) {
	var days int
	err := s.pool().QueryRow(ctx, `SELECT COALESCE((SELECT keep_readings_days FROM cmms_settings WHERE company_id=$1),0)`, companyID).Scan(&days)
	return days, err
}

// SetKeepReadings changes for how many days a company keeps readings, 0 for ever.
func (s *Service) SetKeepReadings(ctx context.Context, companyID, actorID int64, days int) error {
	if days < 0 || days > 36500 {
		return errKeepDays
	}
	before, err := s.KeepReadings(ctx, companyID)
	if err != nil {
		return err
	}
	if _, err := s.pool().Exec(ctx, `INSERT INTO cmms_settings(company_id,keep_readings_days,changed_by) VALUES($1,NULLIF($2,0),$3)
		ON CONFLICT (company_id) DO UPDATE SET keep_readings_days=EXCLUDED.keep_readings_days,changed_by=EXCLUDED.changed_by,changed_at=NOW()`, companyID, days, actorID); err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntitySettings, "keep_readings", companyID, map[string]any{"company_id": companyID, "from_days": before, "to_days": days})
	return nil
}

// RemoveOldReadings removes the readings of each company that are older than it wants to keep them, in parts, so that
// devices do not wait. The latest value stays with its sensor.
func (s *Service) RemoveOldReadings(ctx context.Context) (int64, error) {
	const part = 10000
	var removed int64
	for {
		tag, err := s.pool().Exec(ctx, `DELETE FROM cmms_iot_readings WHERE id IN (SELECT r.id FROM cmms_settings k JOIN cmms_iot_sensors s ON s.company_id=k.company_id
			JOIN cmms_iot_readings r ON r.sensor_id=s.id AND r.timestamp<NOW()-MAKE_INTERVAL(days => k.keep_readings_days) WHERE k.keep_readings_days IS NOT NULL LIMIT $1)`, part)
		if err != nil {
			return removed, err
		}
		removed += tag.RowsAffected()
		if tag.RowsAffected() < part {
			return removed, nil
		}
	}
}
