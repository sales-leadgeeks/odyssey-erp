package qms

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// DeviceResult is the result of a test, as test equipment sends it.
type DeviceResult struct {
	Equipment int64  // its number on the page of the measurements
	Key       string // of the equipment; it and the time are the same whenever it sends this result
	Serial    string // of the piece that was tested
	Test      string
	Pass      *bool
	Data      string // whatever else the equipment has to say, as JSON
	At        time.Time
}

// TakeResults stores the results of test equipment of a company. A result that was stored before counts as repeated, and
// one that cannot be stored is refused with its reason; the others are not held up by it. Measurements are no changes
// that people make, so they do not go into the audit trail.
func (s *Service) TakeResults(ctx context.Context, companyID int64, sent []DeviceResult) (shared.Delivery, error) {
	delivery := shared.Delivery{Refused: []shared.Refusal{}}
	numbers := make([]int64, len(sent))
	for i, result := range sent {
		numbers[i] = result.Equipment
	}
	rows, err := s.repo.pool.Query(ctx, `SELECT id FROM qms_ate_integrations WHERE company_id=$1 AND id=ANY($2)`, companyID, numbers)
	if err != nil {
		return delivery, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return delivery, err
	}
	ours := make(map[int64]bool, len(found))
	for _, id := range found {
		ours[id] = true
	}
	now := s.now()
	var unheard []shared.Sent
	defer func() { shared.LogRefused("qms", companyID, unheard) }()
	var positions []int
	var equipment []int64
	var keys, serials, tests, data []string
	var passed []bool
	var times []time.Time
	for i, result := range sent {
		reason := shared.CheckMeasured(result.Key, result.At, now)
		switch {
		case !ours[result.Equipment]:
			reason = "equipment is not known: it is the number on the page of the measurements"
		case reason != "":
		case !shared.DeviceText(result.Serial, 255):
			reason = "serial is required: up to 255 characters"
		case !shared.DeviceText(result.Test, 255):
			reason = "test is required: up to 255 characters"
		case result.Pass == nil:
			reason = "pass is required: true or false"
		}
		if reason != "" {
			delivery.Refuse(i, result.Key, reason)
			if shared.Unheard(reason) {
				unheard = append(unheard, shared.Sent{By: strconv.FormatInt(result.Equipment, 10), Key: result.Key, Reason: reason, At: result.At})
			}
			continue
		}
		equipment, keys, serials, tests = append(equipment, result.Equipment), append(keys, result.Key), append(serials, result.Serial), append(tests, result.Test)
		passed, data, times, positions = append(passed, *result.Pass), append(data, result.Data), append(times, result.At), append(positions, i)
	}
	if len(equipment) == 0 {
		return delivery, nil
	}
	tag, err := s.repo.pool.Exec(ctx, `INSERT INTO qms_ate_test_results(company_id,equipment_id,device_key,product_serial,test_sequence,pass,raw_data,tested_at)
		SELECT e.company_id,e.id,r.key,r.serial,r.test,r.pass,r.data,r.at FROM UNNEST($2::bigint[],$3::text[],$4::text[],$5::text[],$6::boolean[],$7::text[],$8::timestamptz[]) WITH ORDINALITY r(equipment,key,serial,test,pass,data,at,n)
		JOIN qms_ate_integrations e ON e.id=r.equipment AND e.company_id=$1 ORDER BY e.id,r.key,r.at,r.n
		ON CONFLICT (equipment_id,device_key,tested_at) WHERE device_key IS NOT NULL DO NOTHING`, companyID, equipment, keys, serials, tests, passed, data, times)
	if err != nil {
		return delivery, err
	}
	// What was not stored was there before, or its key and time belong to something else.
	if rows, err = s.repo.pool.Query(ctx, `SELECT r.n::int-1 FROM UNNEST($2::bigint[],$3::text[],$4::text[],$5::text[],$6::boolean[],$7::text[],$8::timestamptz[]) WITH ORDINALITY r(equipment,key,serial,test,pass,data,at,n)
		JOIN qms_ate_test_results x ON x.equipment_id=r.equipment AND x.device_key=r.key AND x.tested_at=r.at AND x.company_id=$1
		WHERE (x.product_serial,x.test_sequence,x.pass,x.raw_data) IS DISTINCT FROM (r.serial,r.test,r.pass,r.data) ORDER BY r.n`, companyID, equipment, keys, serials, tests, passed, data, times); err != nil {
		return delivery, err
	}
	others, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return delivery, err
	}
	for _, i := range others {
		delivery.Refuse(positions[i], keys[i], shared.KeyTaken)
		unheard = append(unheard, shared.Sent{By: strconv.FormatInt(equipment[i], 10), Key: keys[i], Reason: shared.KeyTaken, At: times[i]})
	}
	delivery.Stored = int(tag.RowsAffected())
	delivery.Repeated = len(equipment) - delivery.Stored - len(others)
	return delivery, nil
}
