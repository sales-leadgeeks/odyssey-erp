package orders

import (
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// NaN fails every <=, > comparison, and Postgres orders 'NaN'::numeric above
// every number, so a NaN quantity used to pass the service checks and the
// column's > 0 CHECK and then make OpenDeliveryQuantities NaN, which disabled
// the over-delivery guard for the sales order line. These tests keep NaN,
// infinities and values beyond NUMERIC(14,4) out at every entry point.

var unusableQuantities = map[string]float64{
	"NaN":       math.NaN(),
	"+Inf":      math.Inf(1),
	"-Inf":      math.Inf(-1),
	"too large": 1e10,
	"zero":      0,
}

func TestValidateRequestsRefuseUnusableQuantities(t *testing.T) {
	for name, qty := range unusableQuantities {
		t.Run(name, func(t *testing.T) {
			lines := []CreateLineReq{{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: qty}}
			require.Error(t, ValidateCreateRequest(CreateRequest{Lines: lines}))
			require.Error(t, ValidateUpdateRequest(UpdateRequest{Lines: &lines}))
		})
	}
	require.ErrorIs(t, ValidateCreateRequest(CreateRequest{Lines: []CreateLineReq{{SalesOrderLineID: 70, QuantityToDeliver: math.NaN()}}}), ErrInvalidQuantity)
	require.ErrorIs(t, ValidateCreateRequest(CreateRequest{Lines: []CreateLineReq{{SalesOrderLineID: 70, QuantityToDeliver: 1e10}}}), ErrQuantityTooLarge)
}

func TestCreateAndUpdateRefuseUnusableQuantities(t *testing.T) {
	for name, qty := range unusableQuantities {
		t.Run(name, func(t *testing.T) {
			repo := reserveRepo()
			svc, _ := newTransitionService(repo)
			_, err := svc.Create(context.Background(), reserveCreateRequest(CreateLineReq{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: qty}), 3)
			require.Error(t, err)
			require.Empty(t, repo.isolation, "no transaction")
			require.Empty(t, repo.inserted)

			repo = reserveRepo()
			svc, _ = newTransitionService(repo)
			lines := []CreateLineReq{{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: qty}}
			_, err = svc.Update(context.Background(), 10, 1, UpdateRequest{Lines: &lines})
			require.Error(t, err)
			require.Empty(t, repo.inserted)
			require.Equal(t, 1, repo.rollbacks)
		})
	}
}

// TestOverDeliveryGuardFailsClosedOnNaN: a NaN already stored (an open
// quantity of NaN, or a NaN draft line at Confirm) refuses instead of
// passing every comparison.
func TestOverDeliveryGuardFailsClosedOnNaN(t *testing.T) {
	repo := reserveRepo()
	repo.open = []OpenDeliveryQuantity{{SalesOrderLineID: 70, Quantity: 5, OpenQuantity: math.NaN()}, {SalesOrderLineID: 80, Quantity: 1}}
	svc, _ := newTransitionService(repo)
	_, err := svc.Create(context.Background(), reserveCreateRequest(CreateLineReq{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 1}), 3)
	require.ErrorIs(t, err, ErrOverDelivery)
	require.Empty(t, repo.inserted)

	repo = reserveRepo()
	repo.txLines = []Line{{ID: 11, SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: math.NaN(), UnitPrice: 30}}
	svc, stock := newTransitionService(repo)
	_, err = svc.Confirm(context.Background(), 10, 1, 3)
	require.ErrorIs(t, err, ErrOverDelivery)
	require.Zero(t, stock.calls)
	require.Equal(t, StatusDraft, repo.delivery.Status)
}

func deliveredOrder() *DeliveryOrder {
	return &DeliveryOrder{ID: 10, CompanyID: 1, CustomerID: 2, Status: StatusDelivered, WarehouseID: 4, Lines: []Line{{ID: 7, ProductID: 9, QuantityDelivered: 5}}}
}

func TestCreateReturnRefusesUnusableQuantityAndPrice(t *testing.T) {
	for name, qty := range unusableQuantities {
		t.Run("quantity "+name, func(t *testing.T) {
			repo := &returnRepoFake{delivery: deliveredOrder()}
			_, err := NewService(repo).CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(),
				Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: qty}}}, 3)
			require.Error(t, err)
			require.Empty(t, repo.calls, "nothing is written")
		})
	}
	for name, price := range map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "negative": -1, "too large": 1e16} {
		t.Run("price "+name, func(t *testing.T) {
			repo := &returnRepoFake{delivery: deliveredOrder()}
			_, err := NewService(repo).CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(),
				Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 1, UnitPrice: price}}}, 3)
			require.ErrorContains(t, err, "unit price is out of range")
			require.Empty(t, repo.calls)
		})
	}
}

// TestReturnedQuantityGuardFailsClosedOnNaN: a NaN already returned (or
// delivered) refuses the next return.
func TestReturnedQuantityGuardFailsClosedOnNaN(t *testing.T) {
	repo := &returnRepoFake{returnedQuantity: math.NaN(), delivery: deliveredOrder()}
	_, err := NewService(repo).CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(),
		Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 1}}}, 3)
	require.ErrorIs(t, err, ErrReturnExceedsDelivered)
	require.NotContains(t, repo.calls, "create-return")
}

func TestCreateReturnHandlerRejectsUnusableNumbers(t *testing.T) {
	cases := map[string]url.Values{
		"NaN quantity":     {"quantity[]": {"NaN"}, "unit_price[]": {"10"}},
		"Inf quantity":     {"quantity[]": {"Inf"}, "unit_price[]": {"10"}},
		"huge quantity":    {"quantity[]": {"1e10"}, "unit_price[]": {"10"}},
		"unparsable":       {"quantity[]": {"two"}, "unit_price[]": {"10"}},
		"NaN price":        {"quantity[]": {"1"}, "unit_price[]": {"NaN"}},
		"Infinity price":   {"quantity[]": {"1"}, "unit_price[]": {"Infinity"}},
		"huge price":       {"quantity[]": {"1"}, "unit_price[]": {"1e16"}},
		"unparsable price": {"quantity[]": {"1"}, "unit_price[]": {"ten"}},
	}
	templates, err := view.NewEngine()
	require.NoError(t, err)
	for name, fields := range cases {
		t.Run(name, func(t *testing.T) {
			repo := &returnRepoFake{delivery: deliveredOrder()}
			h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), NewService(repo), templates, shared.NewCSRFManager("secret"), rbac.Middleware{})
			form := url.Values{"return_date": {"2100-01-01"}, "reason": {"damaged"}, "delivery_order_line_id[]": {"7"}, "product_id[]": {"9"}, "restock_warehouse_id[]": {"4"}}
			for k, v := range fields {
				form[k] = v
			}
			req := companyTestRequest(t, http.MethodPost, "/delivery/orders/10/returns", strings.NewReader(form.Encode()), "7", "1")
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", "10")
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
			rec := httptest.NewRecorder()
			h.createReturn(rec, req)
			require.Equal(t, "/delivery/orders/10/returns/new", rec.Header().Get("Location"))
			require.Empty(t, repo.calls, "nothing is written")
		})
	}
}
