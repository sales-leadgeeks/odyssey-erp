package mrp

import "github.com/odyssey-erp/odyssey-erp/internal/overview"

// productionQuality is the page about the quality of what is made.
var productionQuality = overview.Page{
	Title: "Mutu produksi / Production quality", Subtitle: "Perintah kerja yang ditahan tidak dapat diselesaikan, dan barangnya tidak masuk stok. / A work order on hold cannot be completed, and its goods do not enter stock.",
	Figures: `SELECT 'Perintah kerja ditahan / Work orders on hold',COUNT(*)::text,NULL::date,'/qms/holds',COUNT(*)>0 FROM qms_holds WHERE company_id=$1 AND status='ACTIVE' AND reference_module='WORK_ORDER'
		UNION ALL SELECT 'Pemeriksaan produksi belum selesai / Production inspections to finish',COUNT(*)::text,NULL,'/qms/inspections',FALSE FROM qms_inspections WHERE company_id=$1 AND status IN ('PLANNED','IN_PROGRESS') AND reference_module='WORK_ORDER'
		UNION ALL SELECT 'Ketidaksesuaian dari produksi / Nonconformities from production',COUNT(*)::text,NULL,'/qms/ncrs',COUNT(*)>0 FROM ncrs WHERE company_id=$1 AND status NOT IN ('CLOSED','CANCELLED') AND source_type='PRODUCTION'
		UNION ALL SELECT 'Barang rusak dalam 30 hari / Goods scrapped within 30 days',COALESCE(TRIM_SCALE(SUM(p.scrap_quantity)),0)::text,NULL,'',FALSE FROM mrp_work_order_operations p JOIN mrp_work_orders o ON o.id=p.work_order_id WHERE o.company_id=$1 AND p.completed_at>NOW()-INTERVAL '30 days'`,
	Lists: []overview.List{
		{Title: "Ditahan / On hold", Query: `SELECT COALESCE(o.number,h.reference_id::text)||COALESCE(' · '||p.name,''),h.reason,h.created_at::date,'/qms/holds',TRUE
			FROM qms_holds h LEFT JOIN mrp_work_orders o ON o.id=h.reference_id AND o.company_id=h.company_id LEFT JOIN products p ON p.id=o.product_id WHERE h.company_id=$1 AND h.status='ACTIVE' AND h.reference_module='WORK_ORDER' ORDER BY h.created_at LIMIT 20`},
		{Title: "Ketidaksesuaian dari produksi / Nonconformities from production", Query: `SELECT number||' · '||title,severity||' · '||status,detected_at::date,'/qms/ncrs/'||id,severity='CRITICAL'
			FROM ncrs WHERE company_id=$1 AND status NOT IN ('CLOSED','CANCELLED') AND source_type='PRODUCTION' ORDER BY id DESC LIMIT 20`},
	},
}
