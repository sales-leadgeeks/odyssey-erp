package mrp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// recordNames say what people call the records that are signed and decided about: a recipe by its product and version, a
// production order by its number, and what has no number of its own by that of its order. Each lists id and name of those
// of a company.
var recordNames = map[string]string{
	"BOM":          `SELECT b.id,p.sku||' '||b.version AS name,TRUE AS current FROM mrp_boms b JOIN products p ON p.id=b.product_id WHERE b.company_id=$1`,
	"ROUTING":      `SELECT r.id,p.sku||' '||r.version AS name,TRUE AS current FROM mrp_routings r JOIN products p ON p.id=r.product_id WHERE r.company_id=$1`,
	"WORK_ORDER":   `SELECT o.id,o.number AS name,TRUE AS current FROM mrp_work_orders o WHERE o.company_id=$1`,
	"OPERATION":    `SELECT s.id,o.number||' '||s.code AS name,TRUE AS current FROM mrp_work_order_operations s JOIN mrp_work_orders o ON o.id=s.work_order_id WHERE s.company_id=$1`,
	"INSPECTION":   `SELECT i.id,o.number AS name,i.status<>'CANCELLED' AS current FROM qms_inspections i JOIN mrp_work_orders o ON o.id=i.reference_id AND o.company_id=i.company_id WHERE i.company_id=$1 AND i.reference_module='WORK_ORDER'`,
	"QUALITY_HOLD": `SELECT h.id,o.number AS name,h.status='ACTIVE' AS current FROM qms_holds h JOIN mrp_work_orders o ON o.id=h.reference_id AND o.company_id=h.company_id WHERE h.company_id=$1 AND h.reference_module='WORK_ORDER'`,
	"NCR":          `SELECT n.id,n.number AS name,TRUE AS current FROM ncrs n WHERE n.company_id=$1`,
	"CAPA":         `SELECT c.id,c.number AS name,TRUE AS current FROM capas c WHERE c.company_id=$1`,
}

// FindRecord returns the record that somebody has named, ErrNotFound without one. Of several holds or inspections of an
// order it is the one that counts now, or else the last.
func (s *ComplianceService) FindRecord(ctx context.Context, companyID int64, recordType, name string) (int64, error) {
	if s == nil || s.pool == nil {
		return 0, errComplianceUnavailable
	}
	list, ok := recordNames[recordType]
	if !ok {
		return 0, fmt.Errorf("mrp: records of type %q have no names", recordType)
	}
	var id int64
	err := s.pool.QueryRow(ctx, `SELECT id FROM (`+list+`) r WHERE UPPER(name)=UPPER($2) ORDER BY current DESC,id DESC LIMIT 1`, companyID, strings.Join(strings.Fields(name), " ")).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// RecordNames returns the names of records by their ids, without those that are not there.
func (s *ComplianceService) RecordNames(ctx context.Context, companyID int64, recordType string, ids ...int64) (map[int64]string, error) {
	if s == nil || s.pool == nil {
		return nil, errComplianceUnavailable
	}
	names := map[int64]string{}
	list, ok := recordNames[recordType]
	if !ok || len(ids) == 0 {
		return names, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id,name FROM (`+list+`) r WHERE id=ANY($2)`, companyID, ids)
	if err != nil {
		return nil, err
	}
	var id int64
	var name string
	_, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error { names[id] = name; return nil })
	return names, err
}
