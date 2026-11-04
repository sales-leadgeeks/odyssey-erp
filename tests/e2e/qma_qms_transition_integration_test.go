//go:build integration

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestQMAQMSNCRTransitions drives the NCR state machine (S13): the status
// route follows the transition table, the disposition is single, moves the
// NCR to DISPOSITIONED and must be approved by someone other than the
// detector/creator, and CLOSED follows DISPOSITIONED.
func TestQMAQMSNCRTransitions(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	ncr := h.createNCR("QMA transitions NCR " + f.Suffix)
	path := fmt.Sprintf("/qms/ncrs/%d", ncr)
	detector := h.ncrActor[ncr]
	approver := h.as(h.otherUser(detector))
	require.Equal(t, h.secondUser(), h.otherUser(detector))

	// OPEN -> CLOSED is not in the table: flash, unchanged.
	res := h.postForm(path+"/status", url.Values{"status": {"CLOSED"}})
	h.requireFlash(res, "danger")
	require.Equal(t, shared.UserSafeMessage(qms.ErrInvalidTransition), res.flash.Message)
	require.Equal(t, "OPEN", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr))
	_, err := h.svc.UpdateNCRStatus(ctx, ncr, f.CompanyID, qms.NCRStatusClosed, detector)
	require.ErrorIs(t, err, qms.ErrInvalidTransition)

	// DISPOSITIONED is owned by the disposition action.
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"DISPOSITIONED"}}), "danger")
	require.Equal(t, "OPEN", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr))

	// The detector cannot approve the disposition of its own NCR.
	res = h.as(detector).postForm(path+"/disposition", url.Values{"disposition_type": {"SCRAP"}, "description": {"self"}})
	h.requireFlash(res, "danger")
	require.Equal(t, shared.UserSafeMessage(qms.ErrSelfApproval), res.flash.Message)
	_, err = h.svc.RecordDisposition(ctx, qms.RecordDispositionRequest{
		CompanyID: f.CompanyID, NCRID: ncr, DispositionType: "SCRAP", ApprovedBy: detector, ActorID: detector,
	})
	require.ErrorIs(t, err, qms.ErrSelfApproval)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM ncr_dispositions WHERE ncr_id=$1`, ncr))
	require.Equal(t, "OPEN", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr))

	// An unknown disposition type is refused.
	h.requireFlash(approver.postForm(path+"/disposition", url.Values{"disposition_type": {"BURN"}, "description": {"x"}}), "danger")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM ncr_dispositions WHERE ncr_id=$1`, ncr))

	// The second user dispositions it from OPEN: DISPOSITIONED.
	h.requireFlash(approver.postForm(path+"/disposition", url.Values{"disposition_type": {"REWORK"}, "description": {"rework"}}), "success")
	require.Equal(t, "DISPOSITIONED", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncr_dispositions WHERE ncr_id=$1 AND approved_by=$2`, ncr, approver.userID))

	// A second disposition is refused and writes nothing.
	res = approver.postForm(path+"/disposition", url.Values{"disposition_type": {"SCRAP"}, "description": {"again"}})
	h.requireFlash(res, "danger")
	require.Equal(t, shared.UserSafeMessage(qms.ErrNCRAlreadyDispositioned), res.flash.Message)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncr_dispositions WHERE ncr_id=$1`, ncr))

	// DISPOSITIONED -> CANCELLED is not allowed; -> CLOSED is, and stamps the
	// closure date.
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"CANCELLED"}}), "danger")
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"CLOSED"}}), "success")
	require.Equal(t, "CLOSED", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncrs WHERE id=$1 AND actual_closure_date = CURRENT_DATE`, ncr))

	// CLOSED is terminal; setting it again is a no-op; no disposition on a
	// closed NCR.
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"OPEN"}}), "danger")
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"CLOSED"}}), "success")
	_, err = h.svc.RecordDisposition(ctx, qms.RecordDispositionRequest{
		CompanyID: f.CompanyID, NCRID: ncr, DispositionType: "SCRAP", ApprovedBy: approver.userID, ActorID: approver.userID,
	})
	require.ErrorIs(t, err, qms.ErrNCRNotDispositionable)

	// UNDER_REVIEW also takes a disposition; CANCELLED does not.
	reviewed := h.createNCRAs(h.secondUser(), "QMA transitions NCR review "+f.Suffix)
	reviewedPath := fmt.Sprintf("/qms/ncrs/%d", reviewed)
	h.requireFlash(h.as(h.secondUser()).postForm(reviewedPath+"/status", url.Values{"status": {"UNDER_REVIEW"}}), "success")
	h.requireFlash(h.postForm(reviewedPath+"/disposition", url.Values{"disposition_type": {"USE_AS_IS"}, "description": {"ok"}}), "success")
	require.Equal(t, "DISPOSITIONED", h.str(`SELECT status FROM ncrs WHERE id=$1`, reviewed))

	cancelled := h.createNCR("QMA transitions NCR cancelled " + f.Suffix)
	h.requireFlash(h.postForm(fmt.Sprintf("/qms/ncrs/%d/status", cancelled), url.Values{"status": {"CANCELLED"}}), "success")
	_, err = h.svc.RecordDisposition(ctx, qms.RecordDispositionRequest{
		CompanyID: f.CompanyID, NCRID: cancelled, DispositionType: "SCRAP", ApprovedBy: h.secondUser(), ActorID: h.secondUser(),
	})
	require.ErrorIs(t, err, qms.ErrNCRNotDispositionable)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM ncr_dispositions WHERE ncr_id=$1`, cancelled))
}

// TestQMAQMSCAPATransitions drives the CAPA state machine (S13): EFFECTIVE is
// reachable only through the verify action, which the owner cannot use, and
// concurrent status changes are a compare-and-set.
func TestQMAQMSCAPATransitions(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	capa := h.createCAPA("QMA transitions CAPA " + f.Suffix)
	path := fmt.Sprintf("/qms/capas/%d", capa)
	owner := f.AdminID
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND owner_id=$2`, capa, owner))

	// The status route refuses EFFECTIVE and transitions outside the table.
	res := h.postForm(path+"/status", url.Values{"status": {"EFFECTIVE"}})
	h.requireFlash(res, "danger")
	require.Equal(t, shared.UserSafeMessage(qms.ErrInvalidTransition), res.flash.Message)
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"VERIFYING"}}), "danger")
	require.Equal(t, "OPEN", h.str(`SELECT status FROM capas WHERE id=$1`, capa))

	// Verify before VERIFYING is refused.
	h.requireFlash(h.as(h.secondUser()).postForm(path+"/verify", url.Values{"verification_result": {"early"}}), "danger")
	require.Equal(t, "OPEN", h.str(`SELECT status FROM capas WHERE id=$1`, capa))

	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"IN_PROGRESS"}}), "success")
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"VERIFYING"}}), "success")
	require.Equal(t, "VERIFYING", h.str(`SELECT status FROM capas WHERE id=$1`, capa))

	// The detail page offers the verify form while VERIFYING.
	page := h.get(path)
	require.Equal(t, http.StatusOK, page.status)
	require.Contains(t, string(page.body), path+"/verify")

	// The owner cannot verify its own CAPA.
	res = h.as(owner).postForm(path+"/verify", url.Values{"verification_result": {"self"}})
	h.requireFlash(res, "danger")
	require.Equal(t, shared.UserSafeMessage(qms.ErrSelfVerification), res.flash.Message)
	_, err := h.svc.VerifyCAPA(ctx, capa, f.CompanyID, owner, "self")
	require.ErrorIs(t, err, qms.ErrSelfVerification)
	require.Equal(t, "VERIFYING", h.str(`SELECT status FROM capas WHERE id=$1`, capa))

	// A verification without a result is refused.
	h.requireFlash(h.as(h.secondUser()).postForm(path+"/verify", url.Values{"verification_result": {"  "}}), "danger")

	// The second user verifies it: EFFECTIVE with the effectiveness date and
	// the result.
	h.requireFlash(h.as(h.secondUser()).postForm(path+"/verify", url.Values{"verification_result": {"no recurrence in 30 days"}}), "success")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND status='EFFECTIVE'
		AND effectiveness_date = CURRENT_DATE AND verification_result = 'no recurrence in 30 days'`, capa))
	page = h.get(path)
	require.Equal(t, http.StatusOK, page.status)
	require.Contains(t, string(page.body), "no recurrence in 30 days")

	// A second verify is refused; EFFECTIVE -> CLOSED stamps completion.
	h.requireFlash(h.as(h.secondUser()).postForm(path+"/verify", url.Values{"verification_result": {"again"}}), "danger")
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"CLOSED"}}), "success")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND status='CLOSED' AND completion_date IS NOT NULL`, capa))

	// Two concurrent OPEN -> IN_PROGRESS: both read OPEN, then their
	// compare-and-set updates queue on a row lock held here; when it is
	// released one wins and the other sees ErrStatusChanged.
	raced := h.createCAPA("QMA transitions CAPA race " + f.Suffix)
	locker, err := p.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = locker.Rollback(ctx) }()
	var lockedID int64
	require.NoError(t, locker.QueryRow(ctx, `SELECT id FROM capas WHERE id=$1 FOR UPDATE`, raced).Scan(&lockedID))

	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := h.svc.UpdateCAPAStatus(ctx, raced, f.CompanyID, qms.CAPAStatusInProgress, owner)
			errs <- err
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '%QMSUpdateCAPAStatus%' AND pid <> pg_backend_pid()`).Scan(&waiting))
		if waiting == 2 {
			break
		}
		require.True(t, time.Now().Before(deadline), "both CAS updates did not queue on the row lock (waiting=%d)", waiting)
		time.Sleep(20 * time.Millisecond)
	}
	require.NoError(t, locker.Commit(ctx))

	var ok, changed int
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			switch {
			case err == nil:
				ok++
			case errors.Is(err, qms.ErrStatusChanged):
				changed++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent status update did not finish")
		}
	}
	require.Equal(t, 1, ok)
	require.Equal(t, 1, changed)
	require.Equal(t, "IN_PROGRESS", h.str(`SELECT status FROM capas WHERE id=$1`, raced))
}
