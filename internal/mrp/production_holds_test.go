package mrp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// fakeHoldChecker answers ActiveHoldForReference with a fixed hold and
// records the call.
type fakeHoldChecker struct {
	holdID int64
	reason string
	err    error
	calls  []string
}

func (f *fakeHoldChecker) HeldGoods(context.Context, pgx.Tx, int64, int64, int64) ([]inventory.HeldGoods, error) {
	return nil, errors.New("not expected by these tests")
}

func (f *fakeHoldChecker) GoodsCounted(context.Context, pgx.Tx, int64, int64, int64) error {
	return errors.New("not expected by these tests")
}

func (f *fakeHoldChecker) ActiveHoldForReference(_ context.Context, _ pgx.Tx, companyID int64, module string, referenceID int64) (int64, string, error) {
	f.calls = append(f.calls, module)
	if companyID != 3 || referenceID != 11 {
		return 0, "", nil
	}
	return f.holdID, f.reason, f.err
}

var _ inventory.HoldChecker = (*fakeHoldChecker)(nil)

// The work-order gate Complete and ReportOperation run: an ACTIVE WORK_ORDER
// hold refuses with an error that is both ErrInvalidState (mapped as before)
// and a *inventory.QualityHoldError; no hold, or no checker, proceeds.
func TestCheckWorkOrderHold(t *testing.T) {
	ctx := context.Background()

	held := &fakeHoldChecker{holdID: 42, reason: "contaminated"}
	e := NewProductionExecutor(nil, nil)
	e.SetHoldChecker(held)
	err := e.checkWorkOrderHold(ctx, nil, 3, 11)
	require.ErrorIs(t, err, ErrInvalidState)
	require.ErrorIs(t, err, inventory.ErrQualityHold)
	var qh *inventory.QualityHoldError
	require.ErrorAs(t, err, &qh)
	require.Equal(t, int64(42), qh.HoldID)
	require.Equal(t, "contaminated", qh.Reason)
	require.Equal(t, []string{qms.HoldModuleWorkOrder}, held.calls)

	require.NoError(t, e.checkWorkOrderHold(ctx, nil, 3, 12), "another work order is not held")
	require.NoError(t, e.checkWorkOrderHold(ctx, nil, 4, 11), "another company's work order is not held")

	failing := &fakeHoldChecker{holdID: 0, err: errors.New("db down")}
	e.SetHoldChecker(failing)
	require.ErrorContains(t, e.checkWorkOrderHold(ctx, nil, 3, 11), "db down")

	e.SetHoldChecker(nil)
	require.NoError(t, e.checkWorkOrderHold(ctx, nil, 3, 11), "no checker: no gate")
}

// Handler.SetHoldChecker reaches the executor whether it is called before or
// after SetInventoryService rebuilds it; SetQMSService never attaches it.
func TestHandlerAppliesHoldCheckerToExecutor(t *testing.T) {
	checker := &fakeHoldChecker{}

	before := NewHandler(nil, rbac.Middleware{})
	before.SetHoldChecker(checker)
	before.SetInventoryService(nil)
	require.True(t, before.HoldCheckerConfigured())
	require.Same(t, checker, before.executor.holds)

	after := NewHandler(nil, rbac.Middleware{})
	after.SetInventoryService(nil)
	require.Nil(t, after.executor.holds)
	after.SetHoldChecker(checker)
	require.Same(t, checker, after.executor.holds)
	after.SetInventoryService(nil)
	require.Same(t, checker, after.executor.holds, "a rebuilt executor keeps the checker")

	bounded := NewHandler(nil, rbac.Middleware{})
	bounded.SetQMSService(qms.NewService(nil))
	bounded.SetInventoryService(nil)
	require.False(t, bounded.HoldCheckerConfigured())
	require.Nil(t, bounded.executor.holds)
}

type mrpStaticPerms []string

func (p mrpStaticPerms) EffectivePermissions(context.Context, int64) ([]string, error) {
	return p, nil
}

// Whoever runs production may stop a work order, but releasing the hold also takes
// the permission of quality, and signing that of an approver. Without them the
// routes answer 403; with them the gate opens (the nil pool then panics into a
// recovered 500, or the body is refused with 400): anything but 403.
func TestMRPQualityRoutesRequireTheirPermissions(t *testing.T) {
	routes := []struct {
		path, body string
		enough     mrpStaticPerms
		refused    []mrpStaticPerms
	}{
		{"/mrp/quality-holds", `{"WorkOrderID":11,"Reason":"contaminated"}`, mrpStaticPerms{"mrp.manage"}, []mrpStaticPerms{{"qms.hold.manage"}}},
		{"/mrp/quality-holds/1/release", ``, mrpStaticPerms{"mrp.manage", "qms.hold.manage"}, []mrpStaticPerms{{"mrp.manage"}, {"qms.hold.manage"}}},
		{"/mrp/compliance/signatures", `{}`, mrpStaticPerms{"mrp.quality.approve"}, []mrpStaticPerms{{"mrp.manage"}, {"mrp.view"}}},
	}
	serve := func(t *testing.T, perms mrpStaticPerms, path, body string) int {
		t.Helper()
		router := chi.NewRouter()
		router.Use(middleware.Recoverer)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		h := NewHandler(nil, rbac.Middleware{Service: perms, Logger: logger})
		router.Route("/mrp", h.MountRoutes)

		manager := shared.NewSessionManager(nil, "session", "secret", time.Hour, false)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		sess, err := manager.Load(req.Context(), req)
		require.NoError(t, err)
		sess.SetUser("7")
		sess.Set("company_id", "3")
		req = req.WithContext(shared.ContextWithSession(req.Context(), sess))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, rt := range routes {
		t.Run(rt.path, func(t *testing.T) {
			for _, perms := range rt.refused {
				require.Equal(t, http.StatusForbidden, serve(t, perms, rt.path, rt.body), perms)
			}
			require.NotEqual(t, http.StatusForbidden, serve(t, rt.enough, rt.path, rt.body))
		})
	}
}
