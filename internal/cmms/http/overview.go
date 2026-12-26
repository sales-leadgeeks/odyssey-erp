package cmmshttp

import (
	"net/http"

	"github.com/odyssey-erp/odyssey-erp/internal/overview"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// maintenance is the start page of maintenance.
var maintenance = overview.Page{
	Title: "Pemeliharaan / Maintenance", Subtitle: "Yang harus dikerjakan, dan yang segera jatuh tempo. / What is to be done, and what is due soon.",
	Figures: []overview.Figure{
		{Query: `SELECT 'Perintah kerja terbuka / Open work orders',COUNT(*)::text,NULL::date,'/cmms/work-orders',FALSE FROM work_orders WHERE company_id=$1 AND status NOT IN ('COMPLETED','CANCELLED','CLOSED')`, Needs: []string{shared.PermCMMSWorkOrderView}},
		{Query: `SELECT 'Perintah kerja terlambat / Work orders that are late',COUNT(*)::text,NULL::date,'/cmms/work-orders',COUNT(*)>0 FROM work_orders WHERE company_id=$1 AND status NOT IN ('COMPLETED','CANCELLED','CLOSED') AND (planned_end AT TIME ZONE 'Asia/Jakarta')::date<(NOW() AT TIME ZONE 'Asia/Jakarta')::date`, Needs: []string{shared.PermCMMSWorkOrderView}},
		{Query: `SELECT 'Perawatan jatuh tempo dalam 7 hari / Maintenance due within 7 days',COUNT(*)::text,NULL::date,'/cmms/pm-schedules',COUNT(*)>0 FROM pm_schedules WHERE company_id=$1 AND active AND (next_due_date<=(NOW() AT TIME ZONE 'Asia/Jakarta')::date+7 OR next_due_meter<=(SELECT m.value FROM meter_readings m WHERE m.asset_id=pm_schedules.asset_id AND m.reading_type=pm_schedules.meter_reading_type ORDER BY m.reading_date DESC,m.id DESC LIMIT 1))`, Needs: []string{shared.PermCMMSPlanView}},
		{Query: `SELECT 'Peringatan sensor / Sensor alerts',COUNT(*)::text,NULL::date,'/cmms/sensors',COUNT(*)>0 FROM cmms_predictive_alerts WHERE company_id=$1 AND resolved_at IS NULL`, Needs: []string{shared.PermCMMSAssetView}},
		{Query: `SELECT 'Suku cadang harus dipesan / Spare parts to order',COUNT(*)::text,NULL::date,'/cmms/spare-parts',COUNT(*)>0 FROM spare_parts s WHERE s.company_id=$1 AND s.reorder_point>0
			AND COALESCE((SELECT SUM(b.qty) FROM inventory_balances b WHERE b.product_id=s.product_id AND b.warehouse_id=s.warehouse_id),0)<=s.reorder_point`, Needs: []string{shared.PermCMMSAssetView}},
	},
	Lists: []overview.List{
		{Title: "Perintah kerja berikutnya / Next work orders", Needs: []string{shared.PermCMMSWorkOrderView}, Query: `SELECT o.number||' · '||o.title,COALESCE(a.name||' · ','')||o.priority,(o.planned_end AT TIME ZONE 'Asia/Jakarta')::date,'/cmms/work-orders/'||o.id,COALESCE((o.planned_end AT TIME ZONE 'Asia/Jakarta')::date<(NOW() AT TIME ZONE 'Asia/Jakarta')::date,FALSE)
			FROM work_orders o LEFT JOIN assets a ON a.id=o.asset_id WHERE o.company_id=$1 AND o.status NOT IN ('COMPLETED','CANCELLED','CLOSED') ORDER BY o.planned_end NULLS LAST,o.id LIMIT 10`},
		{Title: "Perawatan berkala dalam 30 hari / Regular maintenance within 30 days", Needs: []string{shared.PermCMMSPlanView}, Query: `SELECT p.name,a.name,p.next_due_date,'/cmms/pm-schedules/'||p.id,p.next_due_date<(NOW() AT TIME ZONE 'Asia/Jakarta')::date
			FROM pm_schedules p JOIN assets a ON a.id=p.asset_id WHERE p.company_id=$1 AND p.active AND p.next_due_date<=(NOW() AT TIME ZONE 'Asia/Jakarta')::date+30 ORDER BY p.next_due_date,p.id LIMIT 10`},
		{Title: "Peringatan sensor / Sensor alerts", Needs: []string{shared.PermCMMSAssetView}, Query: `SELECT a.name,p.severity||' · '||COALESCE(p.description,''),(p.generated_at AT TIME ZONE 'Asia/Jakarta')::date,COALESCE('/cmms/sensors/'||p.sensor_id,'/cmms/assets/'||a.id),p.severity IN ('HIGH','CRITICAL')
			FROM cmms_predictive_alerts p JOIN assets a ON a.id=p.asset_id WHERE p.company_id=$1 AND p.resolved_at IS NULL ORDER BY p.generated_at DESC LIMIT 10`},
		{Title: "Pembacaan sensor terakhir / Latest sensor readings", Needs: []string{shared.PermCMMSAssetView}, Query: `SELECT s.sensor_code||' · '||a.name,s.sensor_type||COALESCE(': '||TRIM_SCALE(s.last_reading_value::numeric)::text||' '||s.unit,''),(s.last_reading_at AT TIME ZONE 'Asia/Jakarta')::date,'/cmms/sensors/'||s.id,s.last_reading_at<NOW()-INTERVAL '1 day'
			FROM cmms_iot_sensors s JOIN assets a ON a.id=s.asset_id WHERE s.company_id=$1 AND s.last_reading_at IS NOT NULL ORDER BY s.last_reading_at DESC LIMIT 10`},
		{Title: "Suku cadang harus dipesan / Spare parts to order", Needs: []string{shared.PermCMMSAssetView}, Query: `SELECT s.code||' · '||s.name,TRIM_SCALE(COALESCE(b.qty,0)::numeric)::text||' ≤ '||TRIM_SCALE(s.reorder_point::numeric)::text||' '||s.unit_of_measure,NULL::date,'',s.critical_spare
			FROM spare_parts s LEFT JOIN inventory_balances b ON b.product_id=s.product_id AND b.warehouse_id=s.warehouse_id WHERE s.company_id=$1 AND s.reorder_point>0 AND COALESCE(b.qty,0)<=s.reorder_point ORDER BY s.critical_spare DESC,s.code LIMIT 10`},
	},
}

// Overview shows the start page of maintenance.
func (h *Handler) Overview() http.HandlerFunc {
	return overview.Handler(maintenance, h.pool, h.templates, h.csrf, h.rbac, h.logger)
}
