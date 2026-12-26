package cmms

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// DeviceReading is what a sensor has measured, as its device sends it.
type DeviceReading struct {
	Sensor string // its code
	Key    string // of the device; it and the time are the same whenever it sends this reading
	Value  float64
	At     time.Time
}

// maxReading is less than what a reading can hold in the database.
const maxReading = 1e11

// storedReading is a reading that was not there before.
type storedReading struct {
	ID       int64
	SensorID int64
	Value    float64
	At       time.Time
}

// TakeReadings stores what devices of a company have measured. A reading that was stored before counts as repeated, and
// one that cannot be stored is refused with its reason; the others are not held up by it. A new one that is beyond a
// limit of its sensor raises the alert in the same transaction. Nothing of this is a change that somebody makes, so it
// does not go into the audit trail.
func (s *Service) TakeReadings(ctx context.Context, companyID int64, sent []DeviceReading) (shared.Delivery, error) {
	var delivery shared.Delivery
	var raised []PredictiveAlert
	var unheard []shared.Sent
	err := pgx.BeginFunc(ctx, s.pool(), func(tx pgx.Tx) error {
		delivery, unheard = shared.Delivery{Refused: []shared.Refusal{}}, nil
		codes := make([]string, 0, len(sent))
		for _, reading := range sent {
			if shared.DeviceText(reading.Sensor, 100) {
				codes = append(codes, reading.Sensor)
			}
		}
		sensors, err := lockSensors(ctx, tx, companyID, codes)
		if err != nil {
			return err
		}
		now := s.now()
		var good []IoTReading
		var keys []*string
		var positions []int
		for i, reading := range sent {
			at := slices.IndexFunc(sensors, func(sensor lockedSensor) bool { return sensor.Code == reading.Sensor })
			reason := shared.CheckMeasured(reading.Key, reading.At, now)
			switch {
			case at < 0:
				reason = "sensor is not known: it is the code on the page of the sensors"
			case sensors[at].Status != "ACTIVE":
				reason = "sensor is out of use"
			case reason == "":
				reason = checkValue(reading.Value)
			}
			if reason != "" {
				delivery.Refuse(i, reading.Key, reason)
				if shared.Unheard(reason) {
					unheard = append(unheard, shared.Sent{By: reading.Sensor, Key: reading.Key, Reason: reason, At: reading.At})
				}
				continue
			}
			good = append(good, IoTReading{SensorID: sensors[at].ID, Value: reading.Value, Timestamp: reading.At})
			keys, positions = append(keys, &sent[i].Key), append(positions, i)
		}
		stored, others, err := storeReadings(ctx, tx, companyID, good, keys)
		if err != nil {
			return err
		}
		for _, i := range others {
			reading := sent[positions[i]]
			delivery.Refuse(positions[i], reading.Key, shared.KeyTaken)
			unheard = append(unheard, shared.Sent{By: reading.Sensor, Key: reading.Key, Reason: shared.KeyTaken, At: reading.At})
		}
		delivery.Stored, delivery.Repeated = len(stored), len(good)-len(stored)-len(others)
		dealtWith, err := lastDealtWith(ctx, tx, sensors)
		if err != nil {
			return err
		}
		raised, err = raiseAlerts(ctx, tx, companyID, sensors, stored, dealtWith)
		return err
	})
	if err != nil {
		return delivery, err
	}
	shared.LogRefused("cmms", companyID, unheard)
	s.alertsRaised(ctx, 0, raised)
	return delivery, nil
}

// lockedSensor is a sensor that nobody else stores readings of, or changes, until the transaction ends.
type lockedSensor struct {
	ID         int64
	Code, Unit string
	Status     string
	Limits
}

// lockSensors locks sensors in the order of their ids, so that two deliveries do not wait for each other.
func lockSensors(ctx context.Context, tx pgx.Tx, companyID int64, codes []string) ([]lockedSensor, error) {
	rows, err := tx.Query(ctx, `SELECT id,sensor_code,unit,status,alarm_low::float8,warning_low::float8,warning_high::float8,alarm_high::float8 FROM cmms_iot_sensors WHERE company_id=$1 AND sensor_code=ANY($2) ORDER BY id FOR UPDATE`, companyID, codes)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[lockedSensor])
}

// checkValue says what is wrong with a value, empty if nothing is.
func checkValue(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "value must be a finite number"
	}
	if math.Abs(math.Round(value*1e4)/1e4) >= maxReading { // as it is stored
		return "value is too large"
	}
	return ""
}

// storeReadings stores readings of sensors that the caller has locked. It returns those that are new, and the indexes of
// those whose key and time belong to another reading; the rest was stored before. The latest of each sensor is kept with it.
func storeReadings(ctx context.Context, tx pgx.Tx, companyID int64, readings []IoTReading, keys []*string) ([]storedReading, []int, error) {
	if len(readings) == 0 {
		return nil, nil, nil
	}
	sensors, values, times := make([]int64, len(readings)), make([]float64, len(readings)), make([]time.Time, len(readings))
	for i, reading := range readings {
		sensors[i], values[i], times[i] = reading.SensorID, reading.Value, reading.Timestamp
	}
	rows, err := tx.Query(ctx, `INSERT INTO cmms_iot_readings(sensor_id,value,timestamp,device_key)
		SELECT s.id,r.value,r.at,r.key FROM UNNEST($2::bigint[],$3::float8[],$4::timestamptz[],$5::text[]) WITH ORDINALITY r(sensor,value,at,key,n) JOIN cmms_iot_sensors s ON s.id=r.sensor AND s.company_id=$1 ORDER BY r.n
		ON CONFLICT (sensor_id,device_key,timestamp) WHERE device_key IS NOT NULL DO NOTHING RETURNING id,sensor_id,value::float8,timestamp`, companyID, sensors, values, times, keys)
	if err != nil {
		return nil, nil, err
	}
	stored, err := pgx.CollectRows(rows, pgx.RowToStructByPos[storedReading])
	if err != nil {
		return nil, nil, err
	}
	if rows, err = tx.Query(ctx, `SELECT r.n::int-1 FROM UNNEST($2::bigint[],$3::float8[],$4::timestamptz[],$5::text[]) WITH ORDINALITY r(sensor,value,at,key,n) JOIN cmms_iot_sensors s ON s.id=r.sensor AND s.company_id=$1
		JOIN cmms_iot_readings x ON x.sensor_id=s.id AND x.device_key=r.key AND x.timestamp=r.at WHERE x.value<>r.value::numeric(15,4) ORDER BY r.n`, companyID, sensors, values, times, keys); err != nil {
		return nil, nil, err
	}
	others, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, nil, err
	}
	// Never back in time: later ones may have been removed because they are old.
	_, err = tx.Exec(ctx, `UPDATE cmms_iot_sensors s SET last_reading_at=latest.timestamp,last_reading_value=latest.value
		FROM cmms_iot_sensors x CROSS JOIN LATERAL (SELECT r.value,r.timestamp FROM cmms_iot_readings r WHERE r.sensor_id=x.id ORDER BY r.timestamp DESC,r.id DESC LIMIT 1) latest
		WHERE x.id=s.id AND s.id=ANY($2) AND s.company_id=$1 AND (s.last_reading_at IS NULL OR s.last_reading_at<=latest.timestamp)`, companyID, sensors)
	return stored, others, err
}
