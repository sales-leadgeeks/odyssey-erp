package qmshttp

import (
	"net/http"

	"github.com/odyssey-erp/odyssey-erp/internal/overview"
)

// quality is the start page of quality management.
var quality = overview.Page{
	Title: "Mutu / Quality", Subtitle: "Ketidaksesuaian, tindakan, dan barang yang ditahan. / Nonconformities, actions and goods on hold.",
	Figures: `SELECT 'Ketidaksesuaian terbuka / Open nonconformities',COUNT(*)::text,NULL::date,'/qms/ncrs',COALESCE(BOOL_OR(severity='CRITICAL'),FALSE) FROM ncrs WHERE company_id=$1 AND status NOT IN ('CLOSED','CANCELLED')
		UNION ALL SELECT 'Tindakan terlambat / Actions that are late',COUNT(*)::text,NULL,'/qms/capas',COUNT(*)>0 FROM capas WHERE company_id=$1 AND status NOT IN ('EFFECTIVE','CLOSED') AND target_date<CURRENT_DATE
		UNION ALL SELECT 'Barang ditahan / Goods on hold',COUNT(*)::text,NULL,'/qms/holds',COUNT(*)>0 FROM qms_holds WHERE company_id=$1 AND status='ACTIVE'
		UNION ALL SELECT 'Keluhan terbuka / Open complaints',COUNT(*)::text,NULL,'/qms/complaints',COALESCE(BOOL_OR(severity='CRITICAL'),FALSE) FROM customer_complaints WHERE company_id=$1 AND status<>'CLOSED'
		UNION ALL SELECT 'Pemeriksaan belum selesai / Inspections to finish',COUNT(*)::text,NULL,'/qms/inspections',COALESCE(BOOL_OR(scheduled_at<NOW()),FALSE) FROM qms_inspections WHERE company_id=$1 AND status IN ('PLANNED','IN_PROGRESS')`,
	Lists: []overview.List{
		{Title: "Ketidaksesuaian terbuka / Open nonconformities", Query: `SELECT number||' · '||title,severity||' · '||status,target_closure_date,'/qms/ncrs/'||id,severity='CRITICAL' OR COALESCE(target_closure_date<CURRENT_DATE,FALSE)
			FROM ncrs WHERE company_id=$1 AND status NOT IN ('CLOSED','CANCELLED') ORDER BY severity='CRITICAL' DESC,target_closure_date NULLS LAST,id LIMIT 10`},
		{Title: "Tindakan perbaikan dan pencegahan / Corrective and preventive actions", Query: `SELECT number||' · '||title,priority||' · '||status,target_date,'/qms/capas/'||id,COALESCE(target_date<CURRENT_DATE,FALSE)
			FROM capas WHERE company_id=$1 AND status NOT IN ('EFFECTIVE','CLOSED') ORDER BY target_date NULLS LAST,id LIMIT 10`},
		{Title: "Hasil di luar batas dalam 30 hari / Results out of limits within 30 days", Query: `SELECT * FROM (
				SELECT c.name||' · '||c.characteristic,TRIM_SCALE(s.value::numeric)::text||' ('||TRIM_SCALE(c.lcl::numeric)::text||' – '||TRIM_SCALE(c.ucl::numeric)::text||')',s.sampled_at::date AS day,'',TRUE FROM qms_spc_samples s JOIN qms_spc_charts c ON c.id=s.chart_id WHERE c.company_id=$1 AND s.is_outlier AND s.sampled_at>NOW()-INTERVAL '30 days'
				UNION ALL SELECT l.sample_number||' · '||t.test_name,COALESCE(t.result_value::text,''),t.tested_at::date,'',TRUE FROM qms_lab_tests t JOIN qms_lab_samples l ON l.id=t.sample_id WHERE l.company_id=$1 AND t.is_pass=FALSE AND t.tested_at>NOW()-INTERVAL '30 days'
				UNION ALL SELECT r.product_serial||' · '||r.test_sequence,COALESCE(e.equipment_name,''),r.tested_at::date,'',TRUE FROM qms_ate_test_results r LEFT JOIN qms_ate_integrations e ON e.id=r.equipment_id AND e.company_id=r.company_id WHERE r.company_id=$1 AND NOT r.pass AND r.tested_at>NOW()-INTERVAL '30 days') found ORDER BY day DESC LIMIT 10`},
		{Title: "Audit berikutnya / Next audits", Query: `SELECT number||' · '||title,audit_type||' · '||status,planned_start,'/qms/audits/'||id,COALESCE(planned_end<CURRENT_DATE,FALSE)
			FROM audits WHERE company_id=$1 AND status IN ('PLANNED','IN_PROGRESS') ORDER BY planned_start NULLS LAST,id LIMIT 10`},
	},
}

// Overview shows the start page of quality management.
func (h *Handler) Overview() http.HandlerFunc {
	return overview.Handler(quality, h.pool, h.templates, h.csrf, h.logger)
}
