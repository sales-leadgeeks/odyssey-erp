// Package duties tells people that something waits for them: what was assigned to them or asks for their decision within
// minutes, and what is due or late once a day. Every duty is a statement about what waits now. Who hears of it, and that
// nobody hears of it twice, is the same for all of them.
package duties

import (
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

// Duty is a kind of thing that waits for people.
type Duty struct {
	Kind  string // of the notice, see notifications.Kinds
	Route string // of the page that it is about; a release that does not serve it has no such duty
	List  string // the page that lists them
	Title string // "Indonesian / English"
	Opens []string
	// Opens are the permissions of which the page asks one: nobody without it is told. Manages are those of the people who
	// hear of what nobody has, or whose holder cannot open the page any more. They hold them for the whole company.
	Manages []string
	Query   string
	Undated bool // for once a day: it is so now, whichever day it is
	Worded  bool // the names have words of ours, in both languages; the statement keeps the mark between them out of the rest
}

// plain keeps the mark between two languages out of what somebody wrote: a page shows only one side of it.
func (d Duty) plain(name string) string {
	if d.Worded {
		return name
	}
	return string(notifications.Plain(name))
}

// A statement begins with the records that wait, and names for each: company_id; owner, the one whose it is, or NULL;
// by, those who brought it about and know; key, which tells one occasion from the next; what it is called; why it waits,
// "Indonesian / English", with what somebody wrote on both sides and without that mark in it; url; and since when. A statement for once a day names company_id, owner, by, what and day.
//
// Its parameters are Opens ($1), Manages ($2), and the kind or today ($3).
const (
	// due is a row for each person. An assignment for one branch counts for what somebody has in person.
	whom = `), people AS MATERIALIZED (
			SELECT a.company_id,a.user_id,BOOL_OR(a.branch_id IS NULL AND p.name=ANY($2::text[])) AS manages
			FROM rbac_user_role_assignments a JOIN users u ON u.id=a.user_id AND u.is_active JOIN role_permissions g ON g.role_id=a.role_id JOIN permissions p ON p.id=g.permission_id
			WHERE a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()) AND p.name=ANY($1::text[]||$2::text[])
			GROUP BY 1,2 HAVING BOOL_OR(p.name=ANY($1::text[]))
		), held AS MATERIALIZED (
			SELECT r.*,o.user_id AS holder FROM records r LEFT JOIN people o ON o.company_id=r.company_id AND o.user_id=r.owner
		), due AS (
			SELECT h.holder AS person,FALSE AS stands_in,h.* FROM held h WHERE h.holder IS NOT NULL AND h.holder<>ALL(h.by)
			UNION ALL
			SELECT m.user_id,h.owner IS NOT NULL,h.* FROM held h JOIN people m ON m.company_id=h.company_id AND m.manages WHERE h.holder IS NULL AND m.user_id<>ALL(h.by)
		)`

	// Those who have not heard of it.
	untold = `, fresh AS MATERIALIZED (
			SELECT d.* FROM due d WHERE NOT EXISTS (SELECT 1 FROM notices_told t WHERE t.recipient_id=d.person AND t.type=$3::text AND t.dedupe_key=d.key)
		)`
	// What is late, or due within the days that the company has chosen.
	near = `, fresh AS MATERIALIZED (
			SELECT d.* FROM due d LEFT JOIN notice_settings s ON s.company_id=d.company_id WHERE d.day<=$3::date+COALESCE(s.days_ahead,3)
		)`

	all = `, news AS (SELECT * FROM fresh`
	// A document can have access entries of its own. Its records name document and right.
	readable = `, news AS (
			SELECT f.* FROM fresh f WHERE NOT EXISTS (SELECT 1 FROM document_acls e WHERE e.company_id=f.company_id) OR document_may(f.document,f.person,f.needed,TRUE)
				OR EXISTS (SELECT 1 FROM rbac_user_role_assignments a JOIN role_permissions g ON g.role_id=a.role_id JOIN permissions p ON p.id=g.permission_id AND p.name='documents.admin'
					WHERE a.company_id=f.company_id AND a.user_id=f.person AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()))`

	// A row for each person and company, with the first few by name.
	soon = `) SELECT company_id,person,COUNT(*)::int,ARRAY_AGG(key ORDER BY since DESC,key),(ARRAY_AGG(what ORDER BY since DESC,key))[1:5],
			(ARRAY_AGG(CASE WHEN stands_in THEN 'Pemegangnya tidak dapat membukanya lagi / Whoever has it cannot open it any more' ELSE why END ORDER BY since DESC,key))[1:5],(ARRAY_AGG(url ORDER BY since DESC,key))[1:5]
		FROM news GROUP BY 1,2 ORDER BY 1,2`
	daily = `) SELECT company_id,person,COUNT(*)::int,(ARRAY_AGG(what ORDER BY day,what))[1:5],(ARRAY_AGG(day ORDER BY day,what))[1:5]
		FROM news GROUP BY 1,2 ORDER BY 1,2`

	soonAll, dailyAll             = whom + untold + all + soon, whom + near + all + daily
	soonDocuments, dailyDocuments = whom + untold + readable + soon, whom + near + readable + daily
)

// moved is who brought a record of quality into its state, and when: the audit trail knows. Until it has been written, a
// minute at most, nobody is told.
const (
	movedNCR  = ` LEFT JOIN LATERAL (SELECT l.id,l.actor_id,l.meta->>'from' AS before FROM audit_logs l WHERE l.entity='qms_ncr' AND l.entity_id=n.id::text AND l.action='status' AND l.meta->>'to'=n.status ORDER BY l.id DESC LIMIT 1) moved ON TRUE `
	movedCAPA = ` LEFT JOIN LATERAL (SELECT l.id,l.actor_id,l.meta->>'from' AS before FROM audit_logs l WHERE l.entity='qms_capa' AND l.entity_id=c.id::text AND l.action='status' AND l.meta->>'to'=c.status ORDER BY l.id DESC LIMIT 1) moved ON TRUE `
)

const (
	openWork   = `status NOT IN ('COMPLETED','CANCELLED','CLOSED')`
	yours      = `'Ditugaskan kepada Anda / Assigned to you'`
	nobodys    = `'Belum ada yang ditugaskan / Nobody is assigned'`
	yourChoice = `'Menunggu keputusan Anda / Waits for your decision'`
)

var production = []string{"mrp.view", "mrp.manage", "mrp.planner", "mrp.operator"}

// Soon are the duties that people hear of within minutes, once for each key.
var Soon = []Duty{
	{
		Kind: notifications.TypeWorkOrderAssigned, Route: "GET /cmms/work-orders/{id}", List: "/cmms/work-orders", Title: "Perintah kerja pemeliharaan / A maintenance work order",
		Opens: []string{"cmms.work_order.view"}, Manages: []string{"cmms.work_order.close"},
		Query: `WITH records AS (SELECT o.company_id,o.assignee_id AS owner,ARRAY[o.created_by] AS by,'work-order:'||o.id AS key,o.number||' · '||o.title AS what,
				CASE WHEN o.assignee_id IS NULL THEN ` + nobodys + ` ELSE ` + yours + ` END AS why,'/cmms/work-orders/'||o.id AS url,o.created_at AS since
			FROM work_orders o WHERE o.` + openWork + soonAll,
	},
	{
		Kind: notifications.TypeSensorAlert, Route: "GET /cmms/sensors/{id}", List: "/cmms/sensors", Title: "Peringatan sensor / A sensor raised an alert",
		Opens: []string{"cmms.asset.view"}, Manages: []string{"cmms.work_order.execute"},
		Query: `WITH records AS (SELECT p.company_id,NULL::bigint AS owner,ARRAY[COALESCE((SELECT l.actor_id FROM audit_logs l WHERE l.entity='cmms_predictive_alert' AND l.entity_id=p.id::text ORDER BY l.id DESC LIMIT 1),0)] AS by,
				'sensor-alert:'||p.id||':'||p.severity AS key,a.code||' · '||a.name AS what,p.description AS why,COALESCE('/cmms/sensors/'||p.sensor_id,'/cmms/assets/'||p.asset_id) AS url,p.generated_at AS since
			FROM cmms_predictive_alerts p JOIN assets a ON a.id=p.asset_id WHERE p.resolved_at IS NULL AND p.work_order_id IS NULL` + soonAll,
	},
	{
		// Whoever found it does not decide what happens with the goods.
		Kind: notifications.TypeNonconformity, Route: "GET /qms/ncrs/{id}", List: "/qms/ncrs", Title: "Ketidaksesuaian / A nonconformity",
		Opens: []string{"qms.ncr.view"}, Manages: []string{"qms.ncr.manage"},
		Query: `WITH records AS (SELECT n.company_id,CASE WHEN n.status='OPEN' THEN n.assigned_to END AS owner,
				CASE WHEN n.status='OPEN' THEN ARRAY[COALESCE(moved.actor_id,n.created_by)] ELSE ARRAY[n.detected_by,n.created_by,COALESCE(moved.actor_id,0)] END AS by,
				'ncr:'||n.id||':'||n.status||COALESCE(':'||moved.id,'') AS key,n.number||' · '||n.title AS what,
				CASE WHEN n.status<>'OPEN' THEN ` + yourChoice + ` WHEN n.assigned_to IS NULL THEN ` + nobodys + ` ELSE ` + yours + ` END AS why,'/qms/ncrs/'||n.id AS url,n.updated_at AS since
			FROM ncrs n` + movedNCR + `WHERE n.status IN ('OPEN','UNDER_REVIEW') AND (moved.id IS NOT NULL OR n.status='OPEN' OR n.updated_at<NOW()-INTERVAL '1 minute')` + soonAll,
	},
	{
		Kind: notifications.TypeCorrectiveAction, Route: "GET /qms/capas/{id}", List: "/qms/capas", Title: "Tindakan perbaikan / A corrective action",
		Opens: []string{"qms.capa.view"}, Manages: []string{"qms.capa.manage"},
		Query: `WITH records AS (SELECT c.company_id,c.owner_id AS owner,ARRAY[COALESCE(moved.actor_id,c.created_by)] AS by,'capa:'||c.id||':'||c.status||COALESCE(':'||moved.id,'') AS key,c.number||' · '||c.title AS what,
				CASE WHEN c.status='OPEN' THEN ` + yours + ` ELSE 'Belum efektif, dikembalikan kepada Anda / Not effective yet, and back with you' END AS why,'/qms/capas/'||c.id AS url,c.updated_at AS since
			FROM capas c` + movedCAPA + `WHERE c.status='OPEN' OR c.status='IN_PROGRESS' AND moved.before='VERIFYING'` + soonAll,
	},
	{
		// The one who carried it out does not verify it.
		Kind: notifications.TypeCorrectiveAction, Route: "GET /qms/capas/{id}", List: "/qms/capas", Title: "Tindakan perbaikan / A corrective action",
		Opens: []string{"qms.capa.view"}, Manages: []string{"qms.capa.verify"},
		Query: `WITH records AS (SELECT c.company_id,NULL::bigint AS owner,ARRAY[c.owner_id,COALESCE(moved.actor_id,0)] AS by,'capa:'||c.id||':VERIFYING'||COALESCE(':'||moved.id,'') AS key,c.number||' · '||c.title AS what,
				'Menunggu verifikasi Anda / Waits for you to verify it' AS why,'/qms/capas/'||c.id AS url,c.updated_at AS since
			FROM capas c` + movedCAPA + `WHERE c.status='VERIFYING' AND (moved.id IS NOT NULL OR c.updated_at<NOW()-INTERVAL '1 minute')` + soonAll,
	},
	{
		Kind: notifications.TypeInspectionAssigned, Route: "GET /qms/inspections/{id}", List: "/qms/inspections", Title: "Pemeriksaan mutu / A quality inspection",
		Opens: []string{"qms.inspection.view", "qms.admin"}, Manages: []string{"qms.inspection.execute"},
		Query: `WITH records AS (SELECT i.company_id,i.inspector_id AS owner,ARRAY[i.created_by] AS by,'inspection:'||i.id AS key,i.name::text AS what,
				CASE WHEN i.inspector_id IS NULL THEN ` + nobodys + ` ELSE ` + yours + ` END AS why,'/qms/inspections/'||i.id AS url,i.created_at AS since
			FROM qms_inspections i WHERE i.status IN ('PLANNED','IN_PROGRESS')` + soonAll,
	},
	{
		// Whoever manages complaints and heard that nobody has one hears again when it becomes theirs. The audit trail knows
		// who gave it to them; until it does, whoever has written to it last.
		Kind: notifications.TypeComplaint, Route: "GET /qms/complaints/{id}", List: "/qms/complaints", Title: "Keluhan pelanggan / A complaint of a customer",
		Opens: []string{"qms.complaint.view", "qms.admin"}, Manages: []string{"qms.complaint.manage"},
		Query: `WITH records AS (SELECT c.company_id,c.assigned_to AS owner,CASE WHEN c.assigned_to IS NULL THEN ARRAY[c.created_by,c.updated_by] ELSE ARRAY[COALESCE(gave.actor_id,c.updated_by)] END AS by,'complaint:'||c.id||CASE WHEN c.assigned_to IS NULL THEN '' ELSE ':assigned' END AS key,c.complaint_number||' · '||c.title AS what,
				CASE WHEN c.assigned_to IS NULL THEN ` + nobodys + ` ELSE ` + yours + ` END AS why,'/qms/complaints/'||c.id AS url,c.updated_at AS since
			FROM customer_complaints c LEFT JOIN LATERAL (SELECT l.actor_id FROM audit_logs l WHERE l.entity='qms_complaint' AND l.entity_id=c.id::text AND l.meta->>'assigned_to'=c.assigned_to::text ORDER BY l.id DESC LIMIT 1) gave ON TRUE
			WHERE c.status<>'CLOSED'` + soonAll,
	},
	{
		Kind: notifications.TypeQualityHold, Route: "GET /qms/holds", List: "/qms/holds", Title: "Barang ditahan / Something was put on hold",
		Opens: []string{"qms.hold.view"}, Manages: []string{"qms.hold.manage"},
		Query: `WITH records AS (SELECT h.company_id,NULL::bigint AS owner,` + heldBy + ` AS by,'hold:'||h.id AS key,` + heldGoods + ` AS what,` + heldReason + ` AS why,'/qms/holds?company='||h.company_id AS url,h.created_at AS since
			FROM qms_holds h` + heldFrom + inspectedGoods + `WHERE h.status='ACTIVE' AND of.status IS DISTINCT FROM 'PLANNED' AND of.status IS DISTINCT FROM 'IN_PROGRESS' AND of.goods IS NOT TRUE` + soonAll,
	},
	{
		// About goods that failed somebody decides, not only that they may go.
		Kind: notifications.TypeQualityHold, Route: "GET /qms/inspections/{id}", List: "/qms/inspections", Title: "Barang gagal diperiksa / Goods failed their inspection",
		Opens: []string{"qms.inspection.view", "qms.admin"}, Manages: []string{"qms.goods.decide"},
		Query: `WITH records AS (SELECT i.company_id,NULL::bigint AS owner,ARRAY(SELECT DISTINCT r.created_by FROM qms_inspection_results r WHERE r.inspection_id=i.id AND r.company_id=i.company_id) AS by,'decide:'||i.id AS key,i.name::text AS what,` + yourChoice + ` AS why,'/qms/inspections/'||i.id AS url,i.updated_at AS since
			FROM qms_inspections i WHERE i.status='HOLD' AND i.quantity IS NOT NULL` + soonAll,
	},
	{
		// Whoever makes the goods learns why they cannot go on.
		Kind: notifications.TypeQualityHold, Route: "GET /mrp/work-orders/{id}/dispatch", List: "/mrp/dispatch", Title: "Perintah produksi ditahan / A production order was put on hold",
		Opens: production,
		Query: `WITH records AS (SELECT h.company_id,o.created_by AS owner,ARRAY[h.created_by] AS by,'hold:'||h.id AS key,o.number AS what,` + heldReason + ` AS why,'/mrp/work-orders/'||o.id||'/dispatch' AS url,h.created_at AS since
			FROM qms_holds h JOIN mrp_work_orders o ON o.id=h.reference_id AND o.company_id=h.company_id` + inspectedGoods + `WHERE h.status='ACTIVE' AND h.reference_module='WORK_ORDER'` + soonAll,
	},
	{
		// Where nobody was chosen, anybody who may review decides. The author does not approve their own version.
		Kind: notifications.TypeDocumentReview, Route: reviewRoute, List: "/documents/library", Title: "Dokumen menunggu tinjauan / A document waits for your review",
		Opens: []string{"documents.view"}, Manages: []string{"documents.review", "documents.approve"},
		Query: `WITH records AS (SELECT ` + reviewColumns + reviewsThatWait + ` AND s.reviewer_user_id IS NULL` + soonDocuments,
	},
	{
		// The place of somebody who was chosen, and may no longer review, is given away by whoever administers documents. An
		// access entry that keeps them out makes the step nobody's (0).
		Kind: notifications.TypeDocumentReview, Route: reviewRoute, List: "/documents/library", Title: "Dokumen menunggu tinjauan / A document waits for your review",
		Opens: []string{"documents.review", "documents.approve", "documents.admin"}, Manages: []string{"documents.admin"},
		Query: `WITH records AS (SELECT ` + reviewColumns + reviewsThatWait + ` AND s.reviewer_user_id IS NOT NULL` + soonDocuments,
	},
	{
		// News, not a duty: what was decided long ago before anybody was told stays untold. Of several reviewers the last one
		// ends the review. What they wrote stays on the page.
		Kind: notifications.TypeDocumentDecided, Route: reviewRoute, List: "/documents/library", Title: "Dokumen Anda sudah ditinjau / Your document was reviewed",
		Opens: []string{"documents.view"},
		Query: `WITH records AS (SELECT r.company_id,v.created_by AS owner,ARRAY[r.reviewer_id] AS by,'review-decision:'||r.id AS key,d.document_number||' · '||d.title AS what,
				CASE r.decision WHEN 'APPROVED' THEN 'Disetujui / Approved' ELSE 'Perlu diubah / Needs changes' END AS why,` + reviewURL + ` AS url,r.decided_at AS since,d.id AS document,'READ' AS needed
			FROM document_review_decisions r JOIN document_review_steps s ON s.id=r.review_step_id JOIN document_versions v ON v.id=s.document_version_id JOIN documents d ON d.id=v.document_id
			WHERE r.decided_at>NOW()-INTERVAL '7 days' AND v.status NOT IN ('UNDER_REVIEW','DRAFT')
				AND NOT EXISTS (SELECT 1 FROM document_review_decisions l JOIN document_review_steps t ON t.id=l.review_step_id WHERE t.document_version_id=v.id AND l.id>r.id)` + soonDocuments,
	},
	{
		// Whoever proposed it does not decide, as documents.DecideDisposals says. After a legal hold it waits once more.
		Kind: notifications.TypeDocumentDisposal, Route: "GET /documents/control/retention", List: "/documents/control/retention", Title: "Pemusnahan dokumen menunggu keputusan / The disposal of a document waits for a decision",
		Opens: []string{"documents.view"}, Manages: []string{"documents.admin"},
		Query: `WITH records AS (SELECT q.company_id,NULL::bigint AS owner,ARRAY[q.requested_by] AS by,'disposal:'||q.id||COALESCE(':'||MD5(q.error_message),'') AS key,d.document_number||' · '||d.title AS what,` + yourChoice + ` AS why,
				'/documents/control/retention?company='||q.company_id AS url,q.created_at AS since
			FROM disposition_requests q JOIN document_versions v ON v.id=q.document_version_id JOIN documents d ON d.id=v.document_id WHERE q.status='PENDING'
				AND (NOT EXISTS (SELECT 1 FROM legal_holds h WHERE h.company_id=q.company_id AND h.status='ACTIVE') OR NOT document_version_held(v.id))` + soonAll,
	},
	{
		// As mrp.DecisionService.mayDecide: not whoever asked or made the record, nor took a step before.
		Kind: notifications.TypeProductionDecision, Route: "GET /mrp/decisions/{id}", List: "/mrp/decisions", Title: "Keputusan produksi / A decision about production",
		Opens: []string{"mrp.quality.approve"},
		Query: `WITH records AS (SELECT DISTINCT d.company_id,a.user_id AS owner,ARRAY[d.asked_by,COALESCE(o.created_by,b.created_by,0)] AS by,'decision:'||d.id||':'||d.step AS key,
				COALESCE(o.number,p.sku||' '||b.version)||' · '||(d.rule->>'name') AS what,REPLACE(` + yourChoice + `,' / ',n.note||' / ')||n.note AS why,'/mrp/decisions/'||d.id AS url,d.step_since AS since
			FROM (SELECT x.*,(x.rule->>'timeout_hours')::int>0 AND x.step_since+MAKE_INTERVAL(hours=>(x.rule->>'timeout_hours')::int)<=NOW() AS overdue FROM mrp_decisions x WHERE x.status='OPEN') d
				LEFT JOIN mrp_work_orders o ON o.id=d.work_order_id LEFT JOIN mrp_boms b ON b.id=d.bom_id LEFT JOIN products p ON p.id=b.product_id
				JOIN roles r ON LOWER(BTRIM(r.name)) IN (SELECT LOWER(BTRIM(x)) FROM jsonb_array_elements_text(d.rule->'steps'->(d.step-1)->'roles'||CASE WHEN d.overdue AND d.rule->>'on_timeout'='OTHERS' THEN d.rule->'other_roles' ELSE '[]' END) x)
				JOIN rbac_user_role_assignments a ON a.role_id=r.id AND a.company_id=d.company_id AND a.branch_id IS NULL AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())
				CROSS JOIN LATERAL (SELECT COALESCE(': '||NULLIF(REPLACE(d.rule->'steps'->(d.step-1)->>'name',' / ','/'),''),'') AS note) n
			WHERE NOT (COALESCE(d.overdue,FALSE) AND d.rule->>'on_timeout'='LAPSE') AND NOT EXISTS (SELECT 1 FROM mrp_decision_votes v WHERE v.decision_id=d.id AND v.decided_by=a.user_id)` + soonAll,
	},
	{
		// News, as for documents.
		Kind: notifications.TypeSupplierWork, Route: "GET /mrp/work-orders/{id}/dispatch", List: "/mrp/dispatch", Title: "Pekerjaan pemasok / Work of a supplier",
		Opens: production, Manages: []string{"mrp.manage"},
		Query: `WITH records AS (SELECT w.company_id,o.created_by AS owner,ARRAY[COALESCE(w.by,0)] AS by,w.key,o.number||' · '||op.name||' · '||s.name AS what,w.why,'/mrp/work-orders/'||o.id||'/dispatch' AS url,w.since
			FROM (
				SELECT d.company_id,d.subcontract_id,x.decided_by AS by,'supplier-outcome:'||x.id AS key,x.decided_at AS since,
					CASE WHEN x.accepted<0 THEN 'Ditarik kembali '||TRIM_SCALE(-x.accepted)||': '||REPLACE(x.reason,' / ','/')||' / Taken back '||TRIM_SCALE(-x.accepted)||': '||REPLACE(x.reason,' / ','/')
						ELSE 'Diterima '||TRIM_SCALE(x.accepted)||', kembali '||TRIM_SCALE(x.returned)||', ditolak '||TRIM_SCALE(x.rejected)||' / Accepted '||TRIM_SCALE(x.accepted)||', back '||TRIM_SCALE(x.returned)||', refused '||TRIM_SCALE(x.rejected) END AS why
				FROM mrp_subcontract_outcomes x JOIN mrp_subcontract_deliveries d ON d.id=x.delivery_id WHERE x.decided_at>NOW()-INTERVAL '7 days'
				UNION ALL
				SELECT d.company_id,d.subcontract_id,d.received_by,'supplier-delivery:'||d.id,d.received_at,'Diterima '||TRIM_SCALE(d.quantity)||' / Accepted '||TRIM_SCALE(d.quantity)
				FROM mrp_subcontract_deliveries d WHERE NOT d.inspected AND d.received_by IS NOT NULL AND d.received_at>NOW()-INTERVAL '7 days'
			) w JOIN mrp_subcontract_operations x ON x.id=w.subcontract_id JOIN suppliers s ON s.id=x.supplier_id JOIN mrp_work_order_operations op ON op.id=x.operation_id JOIN mrp_work_orders o ON o.id=op.work_order_id` + soonAll,
	},
	{
		// Of the last run only, as each replaces what the one before has proposed. Whoever presses the button sees it.
		Kind: notifications.TypePlanningNews, Route: "GET /mrp/exceptions", List: "/mrp/exceptions", Title: "Hasil perencanaan / What planning has found",
		Opens: production, Manages: []string{"mrp.manage", "mrp.planner"}, Worded: true,
		Query: `WITH records AS (SELECT r.company_id,NULL::bigint AS owner,ARRAY[]::bigint[] AS by,'planning-run:'||r.id AS key,
				'Perlu dipesan: '||r.new_orders||', perlu dilihat: '||r.new_findings||' / To order: '||r.new_orders||', to look at: '||r.new_findings AS what,
				'Baru sejak perhitungan sebelumnya / New since the run before' AS why,'/mrp/exceptions?company='||r.company_id AS url,r.created_at AS since
			FROM mrp_planning_runs r WHERE r.scheduled_for IS NOT NULL AND r.new_orders+r.new_findings>0 AND r.id=(SELECT MAX(l.id) FROM mrp_planning_runs l WHERE l.company_id=r.company_id)` + soonAll,
	},
}

const (
	// The inspection whose goods a hold keeps. While it waits, the hold is no news: whoever inspects hears of that. When it has
	// failed, somebody else than whoever made it lets the goods go. Its reason is ours, in both languages.
	inspectedGoods = ` LEFT JOIN LATERAL (SELECT x.status,x.status='HOLD' AND x.quantity IS NOT NULL AS goods,ARRAY(SELECT DISTINCT r.created_by FROM qms_inspection_results r WHERE r.inspection_id=x.id AND r.company_id=x.company_id) AS people
				FROM qms_inspections x WHERE x.hold_id=COALESCE(h.part_of,h.id) AND x.company_id=h.company_id) of ON TRUE `
	heldBy     = `CASE WHEN of.status IS NULL THEN ARRAY[h.created_by] ELSE of.people END`
	heldReason = `CASE WHEN of.status IS NULL THEN REPLACE(h.reason,' / ','/') ELSE h.reason END`
	heldGoods  = `COALESCE(o.number,g.number,i.name,p.sku||' · '||p.name,h.reference_module)::text`
	heldFrom   = ` LEFT JOIN products p ON p.id=h.product_id LEFT JOIN grns g ON h.reference_module='GRN' AND g.id=h.reference_id AND g.company_id=h.company_id
				LEFT JOIN mrp_work_orders o ON h.reference_module='WORK_ORDER' AND o.id=h.reference_id AND o.company_id=h.company_id
				LEFT JOIN qms_inspections i ON h.reference_module='INSPECTION' AND i.id=h.reference_id AND i.company_id=h.company_id `

	reviewRoute   = "GET /documents/control/{id}/versions/{versionID}/review"
	reviewURL     = `'/documents/control/'||d.id||'/versions/'||v.id||'/review'`
	reviewColumns = `s.company_id,CASE WHEN s.reviewer_user_id IS NULL OR document_may(d.id,s.reviewer_user_id,'APPROVE',TRUE) THEN s.reviewer_user_id ELSE 0 END AS owner,ARRAY[v.created_by] AS by,'review-step:'||s.id AS key,d.document_number||' · '||d.title AS what,` + yourChoice + ` AS why,
				` + reviewURL + ` AS url,s.created_at AS since,d.id AS document,'APPROVE' AS needed
			`
	reviewsThatWait = `FROM document_review_steps s JOIN document_versions v ON v.id=s.document_version_id AND v.status='UNDER_REVIEW' JOIN documents d ON d.id=v.document_id AND d.status<>'ARCHIVED' WHERE s.status='PENDING'`

	nobody  = `ARRAY[]::bigint[]` // what is due concerns also the one who made it
	jakarta = ` AT TIME ZONE 'Asia/Jakarta')::date`
)

// Daily are the duties that people hear of once a day, as one notice for each kind.
var Daily = []Duty{
	{
		Kind: notifications.TypeWorkOrdersDue, Route: "GET /cmms/work-orders", List: "/cmms/work-orders", Title: "Perintah kerja jatuh tempo / Maintenance work orders due",
		Opens: []string{"cmms.work_order.view"}, Manages: []string{"cmms.work_order.close"}, // calibrations are work orders, too
		Query: `WITH records AS (SELECT o.company_id,o.assignee_id AS owner,` + nobody + ` AS by,o.number||' · '||o.title AS what,(COALESCE(o.planned_end,o.planned_start)` + jakarta + ` AS day FROM work_orders o WHERE o.` + openWork + dailyAll,
	},
	{
		// The worker makes a work order of a schedule within the hour. One that is still due on the day after has none.
		Kind: notifications.TypeMaintenanceDue, Route: "GET /cmms/pm-schedules", List: "/cmms/pm-schedules", Title: "Perawatan berkala jatuh tempo / Regular maintenance due",
		Opens: []string{"cmms.plan.view"}, Manages: []string{"cmms.plan.manage"}, Worded: true,
		Query: `WITH records AS (SELECT x.company_id,NULL::bigint AS owner,` + nobody + ` AS by,CASE WHEN x.day<$3::date THEN x.what||': tidak menjadi perintah kerja / '||x.what||': did not become a work order' ELSE x.what END AS what,x.day FROM (
				SELECT p.company_id,REPLACE(p.name||' · '||a.name,' / ','/') AS what,p.next_due_date AS day FROM pm_schedules p JOIN assets a ON a.id=p.asset_id WHERE p.active AND p.next_due_date IS NOT NULL
				UNION ALL
				SELECT p.company_id,REPLACE(p.name||' · '||a.name,' / ','/'),(m.reading_date` + jakarta + ` FROM pm_schedules p JOIN assets a ON a.id=p.asset_id
					JOIN LATERAL (SELECT value,reading_date FROM meter_readings r WHERE r.asset_id=p.asset_id AND r.reading_type=p.meter_reading_type ORDER BY r.reading_date DESC,r.id DESC LIMIT 1) m ON m.value>=p.next_due_meter
					WHERE p.active AND p.next_due_date IS NULL AND (m.reading_date` + jakarta + `<$3::date) x` + dailyAll,
	},
	{
		Kind: notifications.TypeWarrantyEnds, Route: "GET /cmms/assets", List: "/cmms/assets", Title: "Garansi aset berakhir / The warranty of assets ends",
		Opens: []string{"cmms.asset.view"}, Manages: []string{"cmms.asset.manage"},
		Query: `WITH records AS (SELECT a.company_id,NULL::bigint AS owner,` + nobody + ` AS by,a.code||' · '||a.name AS what,a.warranty_expiry AS day FROM assets a WHERE a.warranty_expiry>=$3::date AND a.status NOT IN ('DECOMMISSIONED','SCRAPPED')` + dailyAll,
	},
	{
		Kind: notifications.TypeSparePartsLow, Route: "GET /cmms/spare-parts", List: "/cmms/spare-parts", Title: "Suku cadang hampir habis / Spare parts run low",
		Opens: []string{"cmms.asset.view"}, Manages: []string{"cmms.asset.manage"}, Undated: true,
		Query: `WITH records AS (SELECT s.company_id,NULL::bigint AS owner,` + nobody + ` AS by,s.code||' · '||s.name||': '||TRIM_SCALE(COALESCE(b.qty,0)::numeric)||' '||s.unit_of_measure AS what,$3::date AS day
			FROM spare_parts s LEFT JOIN inventory_balances b ON b.product_id=s.product_id AND b.warehouse_id=s.warehouse_id
			WHERE s.product_id IS NOT NULL AND s.warehouse_id IS NOT NULL AND (s.reorder_point>0 AND COALESCE(b.qty,0)<=s.reorder_point OR COALESCE(b.qty,0)<s.min_quantity)` + dailyAll,
	},
	{
		Kind: notifications.TypeNonconformitiesDue, Route: "GET /qms/ncrs", List: "/qms/ncrs", Title: "Ketidaksesuaian jatuh tempo / Nonconformities due",
		Opens: []string{"qms.ncr.view"}, Manages: []string{"qms.ncr.manage"},
		Query: `WITH records AS (SELECT n.company_id,n.assigned_to AS owner,` + nobody + ` AS by,n.number||' · '||n.title AS what,n.target_closure_date AS day FROM ncrs n WHERE n.status NOT IN ('CLOSED','CANCELLED')` + dailyAll,
	},
	{
		Kind: notifications.TypeCorrectiveActionsDue, Route: "GET /qms/capas", List: "/qms/capas", Title: "Tindakan perbaikan jatuh tempo / Corrective actions due",
		Opens: []string{"qms.capa.view"}, Manages: []string{"qms.capa.manage"},
		Query: `WITH records AS (SELECT c.company_id,c.owner_id AS owner,` + nobody + ` AS by,c.number||' · '||c.title AS what,c.target_date AS day FROM capas c WHERE c.status NOT IN ('EFFECTIVE','CLOSED')` + dailyAll,
	},
	{
		Kind: notifications.TypeInspectionsDue, Route: "GET /qms/inspections", List: "/qms/inspections", Title: "Pemeriksaan mutu jatuh tempo / Quality inspections due",
		Opens: []string{"qms.inspection.view", "qms.admin"}, Manages: []string{"qms.inspection.execute"},
		Query: `WITH records AS (SELECT i.company_id,i.inspector_id AS owner,` + nobody + ` AS by,i.name::text AS what,(i.scheduled_at` + jakarta + ` AS day FROM qms_inspections i WHERE i.status IN ('PLANNED','IN_PROGRESS')` + dailyAll,
	},
	{
		// A review for which nobody has set a day is due on the day when it was asked for.
		Kind: notifications.TypeDocumentReviewsDue, Route: "GET /documents/library", List: "/documents/library", Title: "Tinjauan dokumen menunggu / Document reviews wait",
		Opens: []string{"documents.view"}, Manages: []string{"documents.review", "documents.approve"},
		Query: `WITH records AS (SELECT s.company_id,s.reviewer_user_id AS owner,ARRAY[v.created_by] AS by,d.document_number||' · '||d.title AS what,(COALESCE(s.due_at,s.created_at)` + jakarta + ` AS day,d.id AS document,'APPROVE' AS needed
			` + reviewsThatWait + dailyDocuments,
	},
	{
		Kind: notifications.TypeProductionLate, Route: "GET /mrp/dispatch", List: "/mrp/dispatch", Title: "Perintah produksi terlambat / Production orders are late",
		Opens: production, Manages: []string{"mrp.manage"},
		Query: `WITH records AS (SELECT o.company_id,o.created_by AS owner,` + nobody + ` AS by,o.number||' · '||p.name AS what,o.planned_due_date AS day
			FROM mrp_work_orders o JOIN products p ON p.id=o.product_id WHERE o.status IN ('DRAFT','RELEASED','IN_PROGRESS') AND o.planned_due_date<$3::date` + dailyAll,
	},
	{
		// It has no day of its own: the one of the order for the service, of the step, or of the production order.
		Kind: notifications.TypeSupplierWorkLate, Route: "GET /mrp/dispatch", List: "/mrp/dispatch", Title: "Pekerjaan pemasok belum kembali / Work of suppliers is not back",
		Opens: production, Manages: []string{"mrp.manage"},
		Query: `WITH records AS (SELECT * FROM (SELECT x.company_id,o.created_by AS owner,` + nobody + ` AS by,o.number||' · '||op.name||' · '||s.name AS what,COALESCE(q.expected_date,(op.scheduled_end_at` + jakarta + `,o.planned_due_date) AS day
				FROM mrp_subcontract_operations x JOIN suppliers s ON s.id=x.supplier_id JOIN mrp_work_order_operations op ON op.id=x.operation_id JOIN mrp_work_orders o ON o.id=op.work_order_id LEFT JOIN pos q ON q.id=x.po_id
				WHERE x.received_quantity+x.rejected_quantity<x.sent_quantity AND o.status IN ('RELEASED','IN_PROGRESS')) late WHERE late.day<$3::date` + dailyAll,
	},
	{
		Kind: notifications.TypeJournalsDue, Route: "GET /accounting/journals/repeating", List: "/accounting/journals/repeating", Title: "Jurnal berulang menunggu / Repeating journals wait",
		Opens: []string{"finance.gl.view"}, Manages: []string{"finance.gl.edit"},
		Query: `WITH records AS (SELECT r.company_id,NULL::bigint AS owner,` + nobody + ` AS by,r.name||' · '||TO_CHAR(r.month,'YYYY-MM') AS what,r.day FROM v_journal_repeats_due r WHERE TRUE` + dailyAll,
	},
	{
		Kind: notifications.TypeBankFeedFailed, Route: "GET /finance/bankfeeds", List: "/finance/bankfeeds", Title: "Mutasi bank gagal diambil / Transactions could not be fetched from the bank",
		Opens: []string{"finance.bank_feed.manage"}, Manages: []string{"finance.bank_feed.manage"},
		Query: `WITH records AS (SELECT c.company_id,NULL::bigint AS owner,` + nobody + ` AS by,COALESCE(k.name,c.provider_id)::text AS what,(r.started_at` + jakarta + ` AS day
			FROM bank_connections c JOIN LATERAL (SELECT status,started_at FROM bank_feed_sync_runs r WHERE r.connection_id=c.id AND r.status<>'PENDING' ORDER BY r.id DESC LIMIT 1) r ON r.status='FAILED'
				LEFT JOIN connector_connections k ON k.id::text=c.connection_ref AND k.company_id=c.company_id AND k.provider=c.provider_id
			WHERE (r.started_at` + jakarta + `>=$3::date-1 AND k.status IS DISTINCT FROM 'disabled'` + dailyAll,
	},
}
