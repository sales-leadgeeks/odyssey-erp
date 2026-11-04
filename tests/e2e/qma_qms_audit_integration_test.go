//go:build integration

package e2e

import (
	"fmt"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// TestQMAQMSAudited checks that an NCR create, a status change and a
// disposition each write one audit_logs row after commit, carrying the actor:
// the admin creates and moves the NCR, the second user (SoD, S13) approves
// the disposition. The status row carries from/to meta.
func TestQMAQMSAudited(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	key := func(id int64) string { return strconv.FormatInt(id, 10) }

	ncr := h.createNCR("QMA audited NCR " + f.Suffix)
	path := fmt.Sprintf("/qms/ncrs/%d", ncr)
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"UNDER_REVIEW"}}), "success")
	approver := h.as(h.secondUser())
	h.requireFlash(approver.postForm(path+"/disposition", url.Values{"disposition_type": {"REWORK"}, "description": {"rework"}}), "success")
	dispositionID := h.id(`SELECT id FROM ncr_dispositions WHERE ncr_id=$1`, ncr)

	rows := h.count(`SELECT COUNT(*) FROM audit_logs
		WHERE (entity=$1 AND entity_id=$2) OR (entity=$3 AND entity_id=$4)`,
		qms.AuditEntityNCR, key(ncr), qms.AuditEntityNCRDisposition, key(dispositionID))
	require.Equal(t, 3, rows, "create, status and disposition audited")

	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action='create' AND entity_id=$2 AND actor_id=$3`,
		qms.AuditEntityNCR, key(ncr), f.AdminID), "create by admin")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action='status' AND entity_id=$2 AND actor_id=$3
		AND meta->>'from'='OPEN' AND meta->>'to'='UNDER_REVIEW'`,
		qms.AuditEntityNCR, key(ncr), f.AdminID), "status by admin with from/to")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action='disposition' AND entity_id=$2 AND actor_id=$3
		AND meta->>'ncr_id'=$4`,
		qms.AuditEntityNCRDisposition, key(dispositionID), h.secondUser(), key(ncr)), "disposition by the second user")

	// A refused second disposition writes no audit row.
	h.requireFlash(approver.postForm(path+"/disposition", url.Values{"disposition_type": {"SCRAP"}, "description": {"again"}}), "danger")
	require.Equal(t, 0, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND meta->>'ncr_id'=$2 AND entity_id<>$3`,
		qms.AuditEntityNCRDisposition, key(ncr), key(dispositionID)))
}
