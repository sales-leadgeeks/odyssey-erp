//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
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

// TestQMAQMSCAPAAutoLink checks the CAPA-to-NCR link rule (S27, M3): a CAPA
// sourced from an own NCR links to it; an explicit NCRID of another company
// is ErrNCRNotFound and writes nothing; a link derived from SourceType NCR +
// SourceID that does not resolve creates the CAPA with ncr_id NULL (like
// the 000145 backfill); and the mrp.capa.requested payload MRP builds links
// through the registered outbox handler.
func TestQMAQMSCAPAAutoLink(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	ownNCR := h.createNCR("QMA autolink NCR " + f.Suffix)
	foreignNCR := h.foreignNCR()
	base := func(title string) qms.CreateCAPARequest {
		return qms.CreateCAPARequest{CompanyID: f.CompanyID, Title: title, Priority: "MEDIUM", OwnerID: f.AdminID, ActorID: f.AdminID}
	}

	// Derived from SourceType NCR + SourceID of an own NCR.
	req := base(h.uniq("QMA autolink derived"))
	req.SourceType = "NCR"
	req.SourceID = &ownNCR
	capa, err := h.svc.CreateCAPA(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, capa.NCRID)
	require.Equal(t, ownNCR, *capa.NCRID)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND ncr_id=$2 AND source_type='NCR' AND source_id=$2`, capa.ID, ownNCR))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity='qms_capa' AND action='create'
		AND entity_id=$1 AND (meta->>'ncr_id')::bigint=$2`, fmt.Sprint(capa.ID), ownNCR))

	// Explicit NCRID with no source type: linked, source filled as NCR.
	req = base(h.uniq("QMA autolink explicit"))
	req.NCRID = &ownNCR
	capa, err = h.svc.CreateCAPA(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND ncr_id=$2 AND source_type='NCR' AND source_id=$2`, capa.ID, ownNCR))

	// Explicit NCRID of another company: ErrNCRNotFound, no row.
	title := h.uniq("QMA autolink explicit foreign")
	req = base(title)
	req.SourceType = "NCR"
	req.NCRID = &foreignNCR
	_, err = h.svc.CreateCAPA(ctx, req)
	require.ErrorIs(t, err, qms.ErrNCRNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM capas WHERE title=$1`, title))

	// Derived link to another company's NCR: created, ncr_id NULL.
	title = h.uniq("QMA autolink derived foreign")
	req = base(title)
	req.SourceType = "NCR"
	req.SourceID = &foreignNCR
	capa, err = h.svc.CreateCAPA(ctx, req)
	require.NoError(t, err)
	require.Nil(t, capa.NCRID)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND ncr_id IS NULL AND source_type='NCR' AND source_id=$2`, capa.ID, foreignNCR))

	// mrp.capa.requested with the payload internal/mrp/handler.go builds.
	reg := qmaOutboxRegistrar{}
	qms.RegisterOutboxHandlers(reg, h.svc, f.AdminID, slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil)))
	require.Len(t, reg["mrp.capa.requested"], 1)
	title = h.uniq("QMA autolink MRP")
	mrpNCR := ownNCR
	payload, err := json.Marshal(qms.CreateCAPARequest{
		CompanyID: f.CompanyID, Title: title, Description: "mrp action",
		SourceType: "NCR", SourceID: &mrpNCR, ActorID: f.AdminID, OwnerID: f.AdminID,
	})
	require.NoError(t, err)
	require.NoError(t, reg["mrp.capa.requested"][0](ctx, outbox.Event{
		CompanyID: f.CompanyID, EventType: "mrp.capa.requested", AggregateType: "WorkOrder", AggregateID: ownNCR, Payload: payload,
	}))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE company_id=$1 AND title=$2 AND ncr_id=$3`, f.CompanyID, title, ownNCR))
}

// TestQMAQMSNCRCloseGuard: an NCR with a linked CAPA that is not yet
// EFFECTIVE or CLOSED cannot be closed (S27); once the CAPA is verified
// effective the close succeeds. CANCELLED is not guarded, and the CAPA form
// refuses an NCR of another company.
func TestQMAQMSNCRCloseGuard(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	ncr := h.createNCR("QMA close guard NCR " + f.Suffix)
	path := fmt.Sprintf("/qms/ncrs/%d", ncr)
	// S13 SoD: the second user approves the admin's NCR disposition.
	h.requireFlash(h.as(h.secondUser()).postForm(path+"/disposition", url.Values{"disposition_type": {"REWORK"}, "description": {"rework"}}), "success")
	require.Equal(t, "DISPOSITIONED", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr))

	// The form opened from the NCR prefills the link.
	form := h.get(fmt.Sprintf("/qms/capas/new?ncr_id=%d", ncr))
	require.Equal(t, http.StatusOK, form.status)
	number := func(id int64) string { return h.str(`SELECT number FROM ncrs WHERE id=$1`, id) }
	require.Contains(t, string(form.body), fmt.Sprintf(`value="%s"`, number(ncr)))

	capaTitle := h.uniq("QMA close guard CAPA")
	capa := h.redirectID(h.postForm("/qms/capas", url.Values{
		"title": {capaTitle}, "description": {"fix"}, "source_type": {"NCR"}, "priority": {"HIGH"},
		"ncr": {number(ncr)},
	}), "/qms/capas/")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND ncr_id=$2 AND status='OPEN'`, capa, ncr))

	// The NCR detail lists the linked CAPA.
	page := h.get(path)
	require.Equal(t, http.StatusOK, page.status)
	require.Contains(t, string(page.body), fmt.Sprintf("/qms/capas/%d", capa))

	// OPEN CAPA: close refused with the user-safe flash.
	res := h.postForm(path+"/status", url.Values{"status": {"CLOSED"}})
	h.requireFlash(res, "danger")
	require.Equal(t, shared.UserSafeMessage(qms.ErrNCROpenCAPAs), res.flash.Message)
	require.Equal(t, "DISPOSITIONED", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr))
	_, err := h.svc.UpdateNCRStatus(ctx, ncr, f.CompanyID, qms.NCRStatusClosed, f.AdminID)
	require.ErrorIs(t, err, qms.ErrNCROpenCAPAs)

	// CAPA -> IN_PROGRESS -> VERIFYING (still open: refused), verified by
	// the second user -> EFFECTIVE.
	capaPath := fmt.Sprintf("/qms/capas/%d", capa)
	h.requireFlash(h.postForm(capaPath+"/status", url.Values{"status": {"IN_PROGRESS"}}), "success")
	h.requireFlash(h.postForm(capaPath+"/status", url.Values{"status": {"VERIFYING"}}), "success")
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"CLOSED"}}), "danger")
	h.requireFlash(h.as(h.secondUser()).postForm(capaPath+"/verify", url.Values{"verification_result": {"effective"}}), "success")
	require.Equal(t, "EFFECTIVE", h.str(`SELECT status FROM capas WHERE id=$1`, capa))

	// Now the close succeeds and stamps today's closure date.
	h.requireFlash(h.postForm(path+"/status", url.Values{"status": {"CLOSED"}}), "success")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncrs WHERE id=$1 AND status='CLOSED' AND actual_closure_date = CURRENT_DATE`, ncr))

	// CANCELLED is not guarded by open CAPAs.
	cancelled := h.createNCR("QMA close guard NCR cancelled " + f.Suffix)
	h.redirectID(h.postForm("/qms/capas", url.Values{
		"title": {h.uniq("QMA close guard CAPA cancelled")}, "source_type": {"NCR"}, "priority": {"LOW"},
		"ncr": {number(cancelled)},
	}), "/qms/capas/")
	h.requireFlash(h.postForm(fmt.Sprintf("/qms/ncrs/%d/status", cancelled), url.Values{"status": {"CANCELLED"}}), "success")
	require.Equal(t, "CANCELLED", h.str(`SELECT status FROM ncrs WHERE id=$1`, cancelled))

	// The CAPA form with the number of another company's NCR: flash, no CAPA row.
	foreignTitle := h.uniq("QMA close guard CAPA foreign")
	res = h.postForm("/qms/capas", url.Values{
		"title": {foreignTitle}, "source_type": {"NCR"}, "priority": {"LOW"}, "ncr": {number(h.foreignNCR())},
	})
	h.requireFlash(res, "danger")
	require.Equal(t, "/qms/capas/new", res.location)
	require.Contains(t, res.flash.Message, "There is no document")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM capas WHERE title=$1`, foreignTitle))
	// So is a number that no NCR has.
	res = h.postForm("/qms/capas", url.Values{
		"title": {foreignTitle}, "source_type": {"NCR"}, "priority": {"LOW"}, "ncr": {"0"},
	})
	h.requireFlash(res, "danger")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM capas WHERE title=$1`, foreignTitle))

	// A CAPA cannot be linked to the now CLOSED or the CANCELLED NCR: an
	// explicit link is ErrNCRNotLinkable and writes nothing (form: flash), a
	// derived one creates the CAPA with ncr_id NULL (plan M3).
	for _, target := range []int64{ncr, cancelled} {
		title := h.uniq("QMA close guard CAPA on closed")
		req := qms.CreateCAPARequest{CompanyID: f.CompanyID, Title: title, Priority: "LOW", OwnerID: f.AdminID, ActorID: f.AdminID, NCRID: &target}
		_, err = h.svc.CreateCAPA(ctx, req)
		require.ErrorIs(t, err, qms.ErrNCRNotLinkable)
		require.Zero(t, h.count(`SELECT COUNT(*) FROM capas WHERE title=$1`, title))

		formTitle := h.uniq("QMA close guard CAPA form on closed")
		res = h.postForm("/qms/capas", url.Values{
			"title": {formTitle}, "source_type": {"NCR"}, "priority": {"LOW"}, "ncr": {h.str(`SELECT number FROM ncrs WHERE id=$1`, target)},
		})
		h.requireFlash(res, "danger")
		require.Equal(t, shared.UserSafeMessage(qms.ErrNCRNotLinkable), res.flash.Message)
		require.Zero(t, h.count(`SELECT COUNT(*) FROM capas WHERE title=$1`, formTitle))

		derived := h.uniq("QMA close guard CAPA derived on closed")
		src := target
		capa, err := h.svc.CreateCAPA(ctx, qms.CreateCAPARequest{CompanyID: f.CompanyID, Title: derived, Priority: "LOW",
			OwnerID: f.AdminID, ActorID: f.AdminID, SourceType: "NCR", SourceID: &src})
		require.NoError(t, err)
		require.Nil(t, capa.NCRID)
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id=$1 AND ncr_id IS NULL AND source_id=$2`, capa.ID, target))
	}
}

// TestQMAQMSNCRCloseCAPARace: the close guard and the CAPA link serialise on
// the NCR row. While another transaction holds the NCR FOR UPDATE (a close in
// progress), CreateCAPA waits and then refuses the now CLOSED NCR; while
// another transaction holds it FOR SHARE and adds an open CAPA (a link in
// progress), UpdateNCRStatus(CLOSED) waits and then counts that CAPA.
func TestQMAQMSNCRCloseCAPARace(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	dispositioned := func(title string) int64 {
		id := h.createNCR(title)
		_, err := h.svc.RecordDisposition(ctx, qms.RecordDispositionRequest{CompanyID: f.CompanyID, NCRID: id,
			DispositionType: "REWORK", Description: "rework", ApprovedBy: h.secondUser(), ActorID: h.secondUser()})
		require.NoError(t, err)
		return id
	}
	waitBlocked := func() {
		require.Eventually(t, func() bool {
			return h.count(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0
		}, 10*time.Second, 20*time.Millisecond, "the service call never waited on the NCR lock")
	}

	// A close in progress: CreateCAPA blocks on FOR SHARE, then refuses.
	ncr := dispositioned("QMA race close first " + f.Suffix)
	tx, err := p.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT id FROM ncrs WHERE id=$1 FOR UPDATE`, ncr)
	require.NoError(t, err)
	title := h.uniq("QMA race CAPA")
	done := make(chan error, 1)
	go func() {
		_, err := h.svc.CreateCAPA(ctx, qms.CreateCAPARequest{CompanyID: f.CompanyID, Title: title, Priority: "LOW",
			OwnerID: f.AdminID, ActorID: f.AdminID, NCRID: &ncr})
		done <- err
	}()
	waitBlocked()
	_, err = tx.Exec(ctx, `UPDATE ncrs SET status='CLOSED' WHERE id=$1`, ncr)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("CreateCAPA did not return after the close committed")
	}
	require.ErrorIs(t, err, qms.ErrNCRNotLinkable)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM capas WHERE title=$1`, title))

	// A link in progress: UpdateNCRStatus blocks on FOR UPDATE, then sees
	// the committed open CAPA and refuses the close.
	ncr2 := dispositioned("QMA race link first " + f.Suffix)
	tx2, err := p.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx2.Rollback(ctx) }()
	_, err = tx2.Exec(ctx, `SELECT id FROM ncrs WHERE id=$1 FOR SHARE`, ncr2)
	require.NoError(t, err)
	_, err = tx2.Exec(ctx, `INSERT INTO capas(company_id,number,title,source_type,source_id,ncr_id,owner_id,created_by)
		VALUES($1,$2,'QMA race linked CAPA','NCR',$3,$3,$4,$4)`, f.CompanyID, "CAPA-RACE-"+f.Suffix, ncr2, f.AdminID)
	require.NoError(t, err)
	go func() {
		_, err := h.svc.UpdateNCRStatus(ctx, ncr2, f.CompanyID, qms.NCRStatusClosed, f.AdminID)
		done <- err
	}()
	waitBlocked()
	require.NoError(t, tx2.Commit(ctx))
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("UpdateNCRStatus did not return after the link committed")
	}
	require.ErrorIs(t, err, qms.ErrNCROpenCAPAs)
	require.Equal(t, "DISPOSITIONED", h.str(`SELECT status FROM ncrs WHERE id=$1`, ncr2))

}
