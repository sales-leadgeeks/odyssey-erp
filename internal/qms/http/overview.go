package qmshttp

import (
	"net/http"

	"github.com/odyssey-erp/odyssey-erp/internal/overview"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// quality is the start page of quality management.
var quality = overview.Page{
	Title: "Mutu / Quality", Subtitle: "Ketidaksesuaian, tindakan, dan barang yang ditahan. / Nonconformities, actions and goods on hold.",
	Figures: []overview.Figure{
		{Query: `SELECT 'Ketidaksesuaian terbuka / Open nonconformities',COUNT(*)::text,NULL::date,'/qms/ncrs',COALESCE(BOOL_OR(severity='CRITICAL'),FALSE) FROM ncrs WHERE company_id=$1 AND status NOT IN ('CLOSED','CANCELLED')`, Needs: []string{shared.PermQMSNCRView}},
		{Query: `SELECT 'Tindakan terlambat / Actions that are late',COUNT(*)::text,NULL::date,'/qms/capas',COUNT(*)>0 FROM capas WHERE company_id=$1 AND status NOT IN ('EFFECTIVE','CLOSED') AND target_date<(NOW() AT TIME ZONE 'Asia/Jakarta')::date`, Needs: []string{shared.PermQMSCAPAView}},
		{Query: `SELECT 'Barang ditahan / Goods on hold',COUNT(*)::text,NULL::date,'/qms/holds',COUNT(*)>0 FROM qms_holds WHERE company_id=$1 AND status='ACTIVE'`, Needs: []string{shared.PermQMSHoldView}},
		{Query: `SELECT 'Keluhan terbuka / Open complaints',COUNT(*)::text,NULL::date,'/qms/complaints',COALESCE(BOOL_OR(severity='CRITICAL'),FALSE) FROM customer_complaints WHERE company_id=$1 AND status<>'CLOSED'`, Needs: []string{shared.PermQMSComplaintView, shared.PermQMSAdmin}},
		{Query: `SELECT 'Pemeriksaan belum selesai / Inspections to finish',COUNT(*)::text,NULL::date,'/qms/inspections',COALESCE(BOOL_OR(scheduled_at<NOW()),FALSE) FROM qms_inspections WHERE company_id=$1 AND status IN ('PLANNED','IN_PROGRESS')`, Needs: []string{shared.PermQMSInspectionView, shared.PermQMSAdmin}},
	},
	Lists: []overview.List{
		{Title: "Ketidaksesuaian terbuka / Open nonconformities", Needs: []string{shared.PermQMSNCRView}, Query: `SELECT number||' · '||title,severity||' · '||status,target_closure_date,'/qms/ncrs/'||id,severity='CRITICAL' OR COALESCE(target_closure_date<(NOW() AT TIME ZONE 'Asia/Jakarta')::date,FALSE)
			FROM ncrs WHERE company_id=$1 AND status NOT IN ('CLOSED','CANCELLED') ORDER BY severity='CRITICAL' DESC,target_closure_date NULLS LAST,id LIMIT 10`},
		{Title: "Tindakan perbaikan dan pencegahan / Corrective and preventive actions", Needs: []string{shared.PermQMSCAPAView}, Query: `SELECT number||' · '||title,priority||' · '||status,target_date,'/qms/capas/'||id,COALESCE(target_date<(NOW() AT TIME ZONE 'Asia/Jakarta')::date,FALSE)
			FROM capas WHERE company_id=$1 AND status NOT IN ('EFFECTIVE','CLOSED') ORDER BY target_date NULLS LAST,id LIMIT 10`},
		{Title: "Hasil di luar batas dalam 30 hari / Results out of limits within 30 days", Needs: []string{shared.PermQMSInspectionView, shared.PermQMSAdmin}, Query: `SELECT * FROM (
				SELECT c.name||' · '||c.characteristic,TRIM_SCALE(s.value::numeric)::text||' ('||TRIM_SCALE(c.lcl::numeric)::text||' – '||TRIM_SCALE(c.ucl::numeric)::text||')',(s.sampled_at AT TIME ZONE 'Asia/Jakarta')::date AS day,'',TRUE FROM qms_spc_samples s JOIN qms_spc_charts c ON c.id=s.chart_id WHERE c.company_id=$1 AND s.is_outlier AND s.sampled_at>NOW()-INTERVAL '30 days'
				UNION ALL SELECT l.sample_number||' · '||t.test_name,COALESCE(t.result_value::text,''),(t.tested_at AT TIME ZONE 'Asia/Jakarta')::date,'',TRUE FROM qms_lab_tests t JOIN qms_lab_samples l ON l.id=t.sample_id WHERE l.company_id=$1 AND t.is_pass=FALSE AND t.tested_at>NOW()-INTERVAL '30 days'
				UNION ALL SELECT r.product_serial||' · '||r.test_sequence,COALESCE(e.equipment_name,''),(r.tested_at AT TIME ZONE 'Asia/Jakarta')::date,'',TRUE FROM qms_ate_test_results r LEFT JOIN qms_ate_integrations e ON e.id=r.equipment_id AND e.company_id=r.company_id WHERE r.company_id=$1 AND NOT r.pass AND r.tested_at>NOW()-INTERVAL '30 days') found ORDER BY day DESC LIMIT 10`},
		{Title: "Audit berikutnya / Next audits", Needs: []string{shared.PermQMSAuditView}, Query: `SELECT number||' · '||title,audit_type||' · '||status,planned_start,'/qms/audits/'||id,COALESCE(planned_end<(NOW() AT TIME ZONE 'Asia/Jakarta')::date,FALSE)
			FROM audits WHERE company_id=$1 AND status IN ('PLANNED','IN_PROGRESS') ORDER BY planned_start NULLS LAST,id LIMIT 10`},
	},
}

// Overview shows the start page of quality management.
func (h *Handler) Overview() http.HandlerFunc {
	return overview.Handler(quality, h.pool, h.templates, h.csrf, h.rbac, h.logger)
}
