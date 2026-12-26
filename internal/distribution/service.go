package distribution

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jackc/pgx/v5/pgxpool"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	// ErrOwnTransfer refuses to approve a transfer that the approver created.
	ErrOwnTransfer = fmt.Errorf("distribution: the creator of a transfer does not approve it: %w", shared.ErrForbidden)
	// ErrNotYourTransfer refuses to add to a transfer that somebody else created.
	ErrNotYourTransfer = fmt.Errorf("distribution: only the creator of a transfer adds to it: %w", shared.ErrForbidden)
	// ErrStatusChanged reports that somebody else changed the record meanwhile.
	ErrStatusChanged = fmt.Errorf("distribution: status has been changed by somebody else: %w", shared.ErrConflict)
)

// Service handles planning and distribution lifecycle transitions.
type Service struct {
	repo      Repository
	shipments ShipmentGateway
	inventory InventoryGateway
	join      func(pgx.Tx) (ShipmentGateway, InventoryGateway, func(context.Context))
}

func NewService(db *pgxpool.Pool) *Service {
	return NewServiceWithDependencies(NewRepository(db), Dependencies{})
}

func NewServiceWithDependencies(repo Repository, dependencies Dependencies) *Service {
	return &Service{
		repo:      repo,
		shipments: dependencies.Shipments,
		inventory: dependencies.Inventory,
		join:      dependencies.Join,
	}
}

// atomically runs do with a service whose changes, also those of shipments and stock,
// happen together or not at all. A load that stopped half way could go neither on nor
// back.
func (s *Service) atomically(ctx context.Context, do func(*Service) error) error {
	after := func(context.Context) {}
	err := s.repo.InTx(ctx, func(repo Repository, tx pgx.Tx) error {
		bound := &Service{repo: repo, shipments: s.shipments, inventory: s.inventory}
		if s.join != nil && tx != nil {
			bound.shipments, bound.inventory, after = s.join(tx)
		}
		return do(bound)
	})
	if err == nil {
		after(ctx)
	}
	return err
}

func (s *Service) SetupPlanningHorizon(ctx context.Context, input CreatePlanningHorizonInput) (*PlanningHorizon, error) {
	if input.WarehouseID == 0 {
		return nil, refusef("warehouse ID is required")
	}
	if input.CompanyID == 0 {
		return nil, refusef("company ID is required")
	}
	if input.PlanningStartDate.IsZero() || input.PlanningEndDate.IsZero() {
		return nil, refusef("planning start and end dates are required")
	}
	if input.PlanningEndDate.Before(input.PlanningStartDate) {
		return nil, refusef("planning end date cannot be before start date")
	}

	horizonID, err := s.repo.CreatePlanningHorizon(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create planning horizon: %w", err)
	}
	return s.repo.GetPlanningHorizon(ctx, horizonID)
}

func (s *Service) ListPlanningHorizons(ctx context.Context, companyID int64) ([]*PlanningHorizon, error) {
	if companyID == 0 {
		return nil, refusef("company ID is required")
	}
	return s.repo.ListPlanningHorizons(ctx, companyID)
}

func (s *Service) AddPlanningRule(ctx context.Context, input CreatePlanningRuleInput) (*PlanningRule, error) {
	if strings.TrimSpace(input.RuleName) == "" {
		return nil, refusef("rule name is required")
	}
	if !validRuleType(input.RuleType) {
		return nil, refusef("invalid rule type")
	}
	switch input.RuleType {
	case RuleTypeCustom:
		// Nothing evaluates an expression, so such a rule would block every load.
		return nil, refusef("rules with an expression are not available; choose another type")
	case RuleTypeVehicleType:
		if input.VehicleTypeRequired = strings.ToUpper(strings.TrimSpace(input.VehicleTypeRequired)); input.VehicleTypeRequired == "" {
			return nil, refusef("the type of vehicle is required")
		}
	}
	if input.WarehouseID == 0 {
		return nil, refusef("warehouse ID is required")
	}
	if input.CompanyID == 0 {
		return nil, refusef("company ID is required")
	}
	if input.MaxItemsPerLoad != nil && *input.MaxItemsPerLoad <= 0 {
		return nil, refusef("max items per load must be positive")
	}

	ruleID, err := s.repo.CreatePlanningRule(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create planning rule: %w", err)
	}
	return s.repo.GetPlanningRule(ctx, ruleID)
}

// ListRules returns the active planning rules of a warehouse.
func (s *Service) ListRules(ctx context.Context, companyID, warehouseID int64) ([]*PlanningRule, error) {
	return s.repo.CompanyRules(ctx, companyID, warehouseID)
}

// SetRuleActive switches a planning rule on or off.
func (s *Service) SetRuleActive(ctx context.Context, ruleID int64, active bool) error {
	return s.repo.UpdateRuleActive(ctx, ruleID, active)
}

func (s *Service) CreateLoad(ctx context.Context, input CreateLoadInput) (*Load, error) {
	if input.OriginWarehouseID == 0 {
		return nil, refusef("origin warehouse is required")
	}
	if input.DestinationWarehouseID == nil && strings.TrimSpace(input.DestinationCity) == "" {
		return nil, refusef("destination warehouse or city is required")
	}
	if input.DestinationWarehouseID != nil && *input.DestinationWarehouseID == input.OriginWarehouseID {
		return nil, refusef("origin and destination warehouses cannot be the same")
	}
	if input.CompanyID == 0 {
		return nil, refusef("company ID is required")
	}
	if input.PlannedPickupDate != nil && input.PlannedDeliveryDate != nil && input.PlannedDeliveryDate.Before(*input.PlannedPickupDate) {
		return nil, refusef("planned delivery date cannot be before pickup date")
	}

	loadID, err := s.repo.CreateLoad(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create load: %w", err)
	}
	return s.repo.GetLoad(ctx, loadID)
}

func (s *Service) ListLoads(ctx context.Context, companyID int64, status *LoadStatus) ([]*Load, error) {
	if companyID == 0 {
		return nil, refusef("company ID is required")
	}
	return s.repo.ListLoads(ctx, companyID, status)
}

func (s *Service) GetLoad(ctx context.Context, loadID int64) (*Load, []*LoadItem, error) {
	if loadID == 0 {
		return nil, nil, refusef("load ID is required")
	}
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return nil, nil, fmt.Errorf("load not found: %w", err)
	}
	items, err := s.repo.GetLoadItems(ctx, loadID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load items: %w", err)
	}
	return load, items, nil
}

// AddShipmentToLoad records the relationship between an existing shipment
// line and a load. New flows should use CreateShipmentForLoad, which creates
// both the logistics line and the distribution relationship together.
func (s *Service) AddShipmentToLoad(ctx context.Context, loadID, shipmentID, productID int64, quantity accountingmoney.Money, weightKg, volumeCbm *accountingmoney.Money) error {
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return fmt.Errorf("load not found: %w", err)
	}
	if load.Status != LoadStatusDraft && load.Status != LoadStatusPlanned {
		return refusef("can only add items to DRAFT or PLANNED loads, current status: %s", load.Status)
	}
	if shipmentID == 0 || productID == 0 {
		return refusef("shipment and product IDs are required")
	}
	if moneyIsNonPositive(quantity) {
		return refusef("quantity must be positive")
	}
	_, err = s.repo.AddLoadItem(ctx, AddLoadItemInput{
		CompanyID:  load.CompanyID,
		LoadID:     loadID,
		ShipmentID: &shipmentID,
		ProductID:  productID,
		Quantity:   quantity,
		WeightKg:   weightKg,
		VolumeCbm:  volumeCbm,
	})
	if err != nil {
		return fmt.Errorf("failed to add shipment to load: %w", err)
	}
	return nil
}

// CreateShipmentForLoad is the first complete distribution boundary: it
// creates a logistics shipment, its lines, and the load-item links.
func (s *Service) CreateShipmentForLoad(ctx context.Context, loadID int64, input ShipmentCreateInput, lines []ShipmentLineInput) (int64, error) {
	var id int64
	err := s.atomically(ctx, func(s *Service) (err error) {
		id, err = s.createShipmentForLoad(ctx, loadID, input, lines)
		return err
	})
	return id, err
}

func (s *Service) createShipmentForLoad(ctx context.Context, loadID int64, input ShipmentCreateInput, lines []ShipmentLineInput) (int64, error) {
	if s.shipments == nil {
		return 0, fmt.Errorf("distribution shipment gateway is not configured")
	}
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return 0, fmt.Errorf("load not found: %w", err)
	}
	if load.Status != LoadStatusDraft && load.Status != LoadStatusPlanned && load.Status != LoadStatusReady {
		return 0, refusef("can only add shipments to DRAFT, PLANNED, or READY loads, current status: %s", load.Status)
	}
	if len(lines) == 0 {
		return 0, refusef("at least one shipment line is required")
	}
	for _, line := range lines {
		if line.ProductID == 0 || line.Quantity <= 0 {
			return 0, refusef("shipment product and positive quantity are required")
		}
	}
	if input.CompanyID == 0 {
		input.CompanyID = load.CompanyID
	}
	if input.CompanyID != load.CompanyID {
		return 0, refusef("shipment company does not match load company")
	}
	if input.ShipmentNumber == "" {
		input.ShipmentNumber = fmt.Sprintf("SHIP-LOAD-%d-%d", loadID, time.Now().UnixNano())
	}
	if input.ShipmentType == "" {
		input.ShipmentType = "DELIVERY"
	}
	if input.OriginWarehouseID == nil {
		origin := load.OriginWarehouseID
		input.OriginWarehouseID = &origin
	}
	if input.DestinationWarehouseID == nil {
		input.DestinationWarehouseID = load.DestinationWarehouseID
	}
	if input.DestinationAddress == "" {
		input.DestinationAddress = load.DestinationAddress
	}
	if input.DestinationCity == "" {
		input.DestinationCity = load.DestinationCity
	}
	if input.DestinationCountry == "" {
		input.DestinationCountry = load.DestinationCountry
	}
	if input.CreatedBy == 0 {
		input.CreatedBy = load.CreatedBy
	}
	if input.DestinationWarehouseID == nil && input.DestinationCity == "" {
		return 0, refusef("shipment destination warehouse or city is required")
	}

	shipmentID, err := s.shipments.CreateShipment(ctx, input)
	if err != nil {
		return 0, fmt.Errorf("failed to create shipment: %w", err)
	}
	for _, line := range lines {
		line.CompanyID = load.CompanyID
		line.ShipmentID = shipmentID
		if err := s.shipments.AddShipmentLine(ctx, line); err != nil {
			return 0, fmt.Errorf("failed to add shipment line: %w", err)
		}
		quantity := moneyFromFloat(line.Quantity, 4)
		weight := optionalMoneyFromFloat(line.WeightKg, 4)
		volume := optionalMoneyFromFloat(line.VolumeCbm, 4)
		if _, err := s.repo.AddLoadItem(ctx, AddLoadItemInput{
			CompanyID:  load.CompanyID,
			LoadID:     loadID,
			ShipmentID: &shipmentID,
			ProductID:  line.ProductID,
			Quantity:   quantity,
			WeightKg:   weight,
			VolumeCbm:  volume,
		}); err != nil {
			return 0, fmt.Errorf("failed to link shipment line to load: %w", err)
		}
	}
	// Nothing takes a shipment out of a load again, so one that breaks a rule must not
	// join a load that passed them.
	if load.Status == LoadStatusReady {
		return shipmentID, s.loadFits(ctx, load)
	}
	return shipmentID, nil
}

// loadFits refuses a load that breaks a planning rule.
func (s *Service) loadFits(ctx context.Context, load *Load) error {
	valid, violations, err := s.ValidateLoadAgainstRules(ctx, load.ID, load.OriginWarehouseID)
	if err == nil && !valid {
		return refusef("load violates planning rules: %s", strings.Join(violations, "; "))
	}
	return err
}

func (s *Service) MarkLoadReady(ctx context.Context, loadID int64) ([]string, error) {
	var violations []string
	err := s.atomically(ctx, func(s *Service) (err error) {
		violations, err = s.markLoadReady(ctx, loadID)
		return err
	})
	return violations, err
}

func (s *Service) markLoadReady(ctx context.Context, loadID int64) ([]string, error) {
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return nil, fmt.Errorf("load not found: %w", err)
	}
	if load.Status != LoadStatusDraft && load.Status != LoadStatusPlanned {
		return nil, refusef("can only ready DRAFT or PLANNED loads, current status: %s", load.Status)
	}
	items, err := s.repo.GetLoadItems(ctx, loadID)
	if err != nil {
		return nil, fmt.Errorf("failed to load items: %w", err)
	}
	if len(items) == 0 {
		return nil, refusef("a load must contain at least one shipment line")
	}
	valid, violations, err := s.ValidateLoadAgainstRules(ctx, loadID, load.OriginWarehouseID)
	if err != nil {
		return nil, err
	}
	if !valid {
		return violations, refusef("load violates planning rules: %s", strings.Join(violations, "; "))
	}
	if err := s.repo.UpdateLoadStatus(ctx, loadID, load.Status, LoadStatusReady); err != nil {
		return nil, fmt.Errorf("failed to ready load: %w", err)
	}
	return violations, nil
}

func (s *Service) ValidateLoadAgainstRules(ctx context.Context, loadID, warehouseID int64) (bool, []string, error) {
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return false, nil, fmt.Errorf("load not found: %w", err)
	}
	if warehouseID == 0 {
		warehouseID = load.OriginWarehouseID
	}
	items, err := s.repo.GetLoadItems(ctx, loadID)
	if err != nil {
		return false, nil, fmt.Errorf("failed to load items: %w", err)
	}
	rules, err := s.repo.ListPlanningRules(ctx, warehouseID)
	if err != nil {
		return false, nil, fmt.Errorf("failed to load planning rules: %w", err)
	}

	var quantity, weight, volume float64
	for _, item := range items {
		quantity += moneyFloat(item.Quantity)
		if item.WeightKg != nil {
			weight += moneyFloat(*item.WeightKg)
		}
		if item.VolumeCbm != nil {
			volume += moneyFloat(*item.VolumeCbm)
		}
	}
	violations := make([]string, 0)
	for _, rule := range rules {
		switch rule.RuleType {
		case RuleTypeCapacity:
			if rule.MaxItemsPerLoad != nil && quantity > float64(*rule.MaxItemsPerLoad) {
				violations = append(violations, fmt.Sprintf("%s: item quantity %.4g exceeds maximum %d", rule.RuleName, quantity, *rule.MaxItemsPerLoad))
			}
			if rule.MaxLoadWeightKg != nil && weight > moneyFloat(*rule.MaxLoadWeightKg) {
				violations = append(violations, fmt.Sprintf("%s: weight %.4g exceeds maximum %s", rule.RuleName, weight, rule.MaxLoadWeightKg.String()))
			}
			if rule.MaxLoadVolumeCbm != nil && volume > moneyFloat(*rule.MaxLoadVolumeCbm) {
				violations = append(violations, fmt.Sprintf("%s: volume %.4g exceeds maximum %s", rule.RuleName, volume, rule.MaxLoadVolumeCbm.String()))
			}
		case RuleTypeWeight:
			if rule.MaxLoadWeightKg != nil && weight > moneyFloat(*rule.MaxLoadWeightKg) {
				violations = append(violations, fmt.Sprintf("%s: weight %.4g exceeds maximum %s", rule.RuleName, weight, rule.MaxLoadWeightKg.String()))
			}
		case RuleTypeTimeWindow:
			if load.PlannedPickupDate == nil || rule.TimeWindowStart == nil || rule.TimeWindowEnd == nil {
				violations = append(violations, fmt.Sprintf("%s: pickup date and complete time window are required", rule.RuleName))
				continue
			}
			pickup := load.PlannedPickupDate.Hour()*60 + load.PlannedPickupDate.Minute()
			start := rule.TimeWindowStart.Hour()*60 + rule.TimeWindowStart.Minute()
			end := rule.TimeWindowEnd.Hour()*60 + rule.TimeWindowEnd.Minute()
			if pickup < start || pickup > end {
				violations = append(violations, fmt.Sprintf("%s: pickup time is outside the planning window", rule.RuleName))
			}
		case RuleTypeVehicleType:
			// The vehicle is only known when the load is dispatched: see vehicleAllowed.
		case RuleTypeCustom:
			violations = append(violations, fmt.Sprintf("%s: expressions are not evaluated; switch this rule off and use another type", rule.RuleName))
		}
	}
	return len(violations) == 0, violations, nil
}

func (s *Service) DispatchLoad(ctx context.Context, loadID int64, vehicleID, driverID, carrierID *int64, carrierService *string) error {
	return s.atomically(ctx, func(s *Service) error {
		return s.dispatchLoad(ctx, loadID, vehicleID, driverID, carrierID, carrierService)
	})
}

func (s *Service) dispatchLoad(ctx context.Context, loadID int64, vehicleID, driverID, carrierID *int64, carrierService *string) error {
	if s.shipments == nil {
		return fmt.Errorf("distribution shipment gateway is not configured")
	}
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return fmt.Errorf("load not found: %w", err)
	}
	if load.Status != LoadStatusReady {
		return refusef("can only dispatch READY loads, current status: %s", load.Status)
	}
	hasOwnTransport := vehicleID != nil && driverID != nil
	hasCarrierService := carrierID != nil && carrierService != nil && strings.TrimSpace(*carrierService) != ""
	if !hasOwnTransport && !hasCarrierService {
		return refusef("must assign either vehicle+driver or carrier+service")
	}
	if hasOwnTransport && hasCarrierService {
		return refusef("cannot assign both vehicle+driver and carrier+service")
	}

	if hasCarrierService {
		service := strings.ToUpper(strings.TrimSpace(*carrierService))
		carrierService = &service
	}
	if hasOwnTransport {
		if err := s.vehicleAllowed(ctx, load, *vehicleID); err != nil {
			return err
		}
	}

	// The rules can have changed since the load was made ready.
	if err := s.loadFits(ctx, load); err != nil {
		return err
	}

	items, err := s.repo.GetLoadItems(ctx, loadID)
	if err != nil {
		return fmt.Errorf("failed to load shipment lines: %w", err)
	}
	shipmentIDs := uniqueShipmentIDs(items)
	if len(shipmentIDs) == 0 {
		return refusef("load has no linked shipments")
	}
	if err := s.repo.DispatchLoad(ctx, loadID, vehicleID, driverID, carrierID, carrierService); err != nil {
		return fmt.Errorf("failed to mark load dispatched: %w", err)
	}
	for _, shipmentID := range shipmentIDs {
		if err := s.shipments.DispatchShipment(ctx, load.CompanyID, shipmentID, vehicleID, driverID, carrierID, carrierService); err != nil {
			return fmt.Errorf("failed to dispatch shipment %d: %w", shipmentID, err)
		}
		if err := s.shipments.MarkShipmentInTransit(ctx, load.CompanyID, shipmentID); err != nil {
			return fmt.Errorf("failed to start shipment %d: %w", shipmentID, err)
		}
	}
	if err := s.repo.UpdateLoadStatus(ctx, loadID, LoadStatusDispatched, LoadStatusInTransit); err != nil {
		return fmt.Errorf("failed to mark load in transit: %w", err)
	}
	return nil
}

// vehicleAllowed checks the rules of the warehouse that require a type of vehicle. A
// carrier brings what it needs.
func (s *Service) vehicleAllowed(ctx context.Context, load *Load, vehicleID int64) error {
	rules, err := s.repo.ListPlanningRules(ctx, load.OriginWarehouseID)
	if err != nil {
		return fmt.Errorf("failed to load planning rules: %w", err)
	}
	for _, rule := range rules {
		if rule.RuleType != RuleTypeVehicleType || rule.VehicleTypeRequired == "" {
			continue
		}
		kind, err := s.shipments.VehicleType(ctx, load.CompanyID, vehicleID)
		if err != nil {
			return fmt.Errorf("failed to read vehicle: %w", err)
		}
		if !strings.EqualFold(kind, rule.VehicleTypeRequired) {
			return refusef("%s: this warehouse requires a vehicle of type %s", rule.RuleName, rule.VehicleTypeRequired)
		}
	}
	return nil
}

// DeliverLoad posts the physical inventory movement before closing each
// shipment. Inventory's normal integration hook then creates the GL entry.
func (s *Service) DeliverLoad(ctx context.Context, loadID, actorID int64, deliveredAt time.Time) error {
	return s.atomically(ctx, func(s *Service) error { return s.deliverLoad(ctx, loadID, actorID, deliveredAt) })
}

func (s *Service) deliverLoad(ctx context.Context, loadID, actorID int64, deliveredAt time.Time) error {
	if s.shipments == nil {
		return fmt.Errorf("distribution shipment gateway is not configured")
	}
	if s.inventory == nil {
		return fmt.Errorf("distribution inventory gateway is not configured")
	}
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return fmt.Errorf("load not found: %w", err)
	}
	if load.Status != LoadStatusInTransit {
		return refusef("can only deliver IN_TRANSIT loads, current status: %s", load.Status)
	}
	if deliveredAt.IsZero() {
		deliveredAt = time.Now()
	}
	items, err := s.repo.GetLoadItems(ctx, loadID)
	if err != nil {
		return fmt.Errorf("failed to load shipment lines: %w", err)
	}
	shipmentIDs := uniqueShipmentIDs(items)
	if len(shipmentIDs) == 0 {
		return refusef("load has no linked shipments")
	}
	adjustments := make([]InventoryAdjustmentInput, 0, len(items))
	for _, item := range items {
		if item.ShipmentID == nil {
			return refusef("load item %d has no shipment", item.ID)
		}
		adjustments = append(adjustments, InventoryAdjustmentInput{
			Code:        fmt.Sprintf("DIST-LOAD-%d-ITEM-%d", loadID, item.ID),
			WarehouseID: load.OriginWarehouseID,
			ProductID:   item.ProductID,
			Quantity:    -moneyFloat(item.Quantity),
			Note:        fmt.Sprintf("Distribution load %s delivered", load.LoadNumber),
			ActorID:     actorID,
			RefModule:   "DISTRIBUTION",
			RefID:       strconv.FormatInt(loadID, 10),
		})
	}
	// The status is changed first: it locks the load, so that nobody delivers it twice.
	if err := s.repo.UpdateLoadStatus(ctx, loadID, LoadStatusInTransit, LoadStatusDelivered); err != nil {
		return fmt.Errorf("failed to mark load delivered: %w", err)
	}
	for _, shipmentID := range shipmentIDs {
		if err := s.shipments.MarkShipmentDelivered(ctx, load.CompanyID, shipmentID, deliveredAt); err != nil {
			return fmt.Errorf("failed to deliver shipment %d: %w", shipmentID, err)
		}
	}
	// Stock comes last: posting takes locks that other documents wait for.
	if err := s.inventory.PostAdjustments(ctx, adjustments); err != nil {
		return fmt.Errorf("failed to post inventory of load %s: %w", load.LoadNumber, err)
	}
	return nil
}

func (s *Service) PlanDeliveryRoute(ctx context.Context, input CreateRouteInput) (*DeliveryRoute, error) {
	if input.LoadID == 0 {
		return nil, refusef("load ID is required")
	}
	if input.CompanyID == 0 {
		return nil, refusef("company ID is required")
	}
	load, err := s.repo.GetLoad(ctx, input.LoadID)
	if err != nil {
		return nil, fmt.Errorf("load not found: %w", err)
	}
	if load.Status != LoadStatusReady && load.Status != LoadStatusPlanned {
		return nil, refusef("can only create routes for PLANNED or READY loads, current status: %s", load.Status)
	}
	if input.CompanyID != load.CompanyID {
		return nil, refusef("route company does not match load company")
	}
	routeID, err := s.repo.CreateRoute(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create route: %w", err)
	}
	return s.repo.GetRoute(ctx, routeID)
}

func (s *Service) AddDeliveryStop(ctx context.Context, input AddRouteStopInput) (*RouteStop, error) {
	route, err := s.repo.GetRoute(ctx, input.RouteID)
	if err != nil {
		return nil, fmt.Errorf("route not found: %w", err)
	}
	if route.Status != RouteStatusDraft && route.Status != RouteStatusOptimized {
		return nil, refusef("can only add stops to DRAFT or OPTIMIZED routes, current status: %s", route.Status)
	}
	if input.CompanyID != route.CompanyID {
		return nil, refusef("stop company does not match route company")
	}
	if input.StopSequence <= 0 {
		return nil, refusef("stop sequence must be positive")
	}
	if input.StopType != StopTypeWarehouse && input.StopType != StopTypeCustomer && input.StopType != StopTypeDeliveryPoint {
		return nil, refusef("invalid stop type")
	}
	existingStops, err := s.repo.GetRouteStops(ctx, input.RouteID)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch route stops: %w", err)
	}
	if input.StopSequence > len(existingStops)+1 {
		return nil, refusef("stop sequence must not skip a sequence number")
	}
	stopID, err := s.repo.AddRouteStop(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to add route stop: %w", err)
	}
	return s.repo.GetRouteStop(ctx, stopID)
}

func (s *Service) OptimizeRoute(ctx context.Context, routeID int64) error {
	if routeID <= 0 {
		return refusef("route ID is required")
	}
	route, err := s.repo.GetRoute(ctx, routeID)
	if err != nil {
		return fmt.Errorf("route not found: %w", err)
	}
	if route == nil {
		return refusef("route not found")
	}
	if route.Status != RouteStatusDraft {
		return refusef("can only optimize DRAFT routes, current status: %s", route.Status)
	}
	stops, err := s.repo.GetRouteStops(ctx, routeID)
	if err != nil {
		return fmt.Errorf("failed to load route stops: %w", err)
	}
	if len(stops) == 0 {
		return refusef("cannot optimize a route without stops")
	}
	plan, err := buildRouteOptimizationPlan(routeID, route.CompanyID, stops)
	if err != nil {
		return fmt.Errorf("invalid route for optimization: %w", err)
	}
	if err := s.repo.UpdateRouteOptimization(ctx, routeID, RouteOptimizationUpdate{
		CompanyID:                route.CompanyID,
		OrderedStopIDs:           plan.OrderedStopIDs,
		TotalDistanceKm:          &plan.TotalDistanceKm,
		EstimatedDurationMinutes: &plan.EstimatedDurationMinutes,
		OptimizationScore:        &plan.OptimizationScore,
	}); err != nil {
		return fmt.Errorf("failed to persist route optimization: %w", err)
	}
	return nil
}

func (s *Service) ApproveRoute(ctx context.Context, routeID int64) error {
	route, err := s.repo.GetRoute(ctx, routeID)
	if err != nil {
		return fmt.Errorf("route not found: %w", err)
	}
	if route.Status != RouteStatusOptimized {
		return refusef("can only approve OPTIMIZED routes, current status: %s", route.Status)
	}
	if err := s.repo.UpdateRouteStatus(ctx, routeID, RouteStatusOptimized, RouteStatusApproved); err != nil {
		return fmt.Errorf("failed to approve route: %w", err)
	}
	return nil
}

func (s *Service) CreateTransferOrder(ctx context.Context, input CreateTransferOrderInput) (*TransferOrder, error) {
	if input.FromWarehouseID == 0 || input.ToWarehouseID == 0 {
		return nil, refusef("from and to warehouses are required")
	}
	if input.FromWarehouseID == input.ToWarehouseID {
		return nil, refusef("from and to warehouses cannot be the same")
	}
	if input.CompanyID == 0 {
		return nil, refusef("company ID is required")
	}
	if input.PlannedDispatchDate != nil && input.PlannedArrivalDate != nil && input.PlannedArrivalDate.Before(*input.PlannedDispatchDate) {
		return nil, refusef("planned arrival date cannot be before dispatch date")
	}
	transferID, err := s.repo.CreateTransferOrder(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create transfer order: %w", err)
	}
	return s.repo.GetTransferOrder(ctx, transferID)
}

func (s *Service) ListTransfers(ctx context.Context, companyID int64, status *TransferStatus) ([]*TransferOrder, error) {
	if companyID == 0 {
		return nil, refusef("company ID is required")
	}
	return s.repo.ListTransferOrders(ctx, companyID, status)
}

func (s *Service) GetTransfer(ctx context.Context, transferID int64) (*TransferOrder, []*TransferOrderLine, error) {
	if transferID == 0 {
		return nil, nil, refusef("transfer ID is required")
	}
	transfer, err := s.repo.GetTransferOrder(ctx, transferID)
	if err != nil {
		return nil, nil, fmt.Errorf("transfer order not found: %w", err)
	}
	lines, err := s.repo.GetTransferLines(ctx, transferID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load transfer lines: %w", err)
	}
	return transfer, lines, nil
}

// AddTransferItem adds a line to a draft of the actor. Others only approve it: whoever
// could do both would decide about their own lines.
func (s *Service) AddTransferItem(ctx context.Context, transferID, actorID, productID int64, quantity accountingmoney.Money, lotNumber string, serialNumbers []string) error {
	transfer, err := s.repo.GetTransferOrder(ctx, transferID)
	if err != nil {
		return fmt.Errorf("transfer order not found: %w", err)
	}
	if transfer.Status != TransferStatusDraft {
		return refusef("can only add items to DRAFT transfers, current status: %s", transfer.Status)
	}
	if actorID <= 0 || transfer.CreatedBy != actorID {
		return ErrNotYourTransfer
	}
	if productID == 0 || moneyIsNonPositive(quantity) {
		return refusef("product and positive quantity are required")
	}
	_, err = s.repo.AddTransferLine(ctx, AddTransferLineInput{
		CompanyID:         transfer.CompanyID,
		TransferOrderID:   transferID,
		ProductID:         productID,
		QuantityRequested: quantity,
		LotNumber:         lotNumber,
		SerialNumbers:     serialNumbers,
	})
	if err != nil {
		return fmt.Errorf("failed to add transfer item: %w", err)
	}
	return nil
}

// ApproveTransfer releases a transfer for dispatch. Nobody approves their own,
// whatever rights they hold.
func (s *Service) ApproveTransfer(ctx context.Context, transferID, actorID int64) error {
	transfer, err := s.repo.GetTransferOrder(ctx, transferID)
	if err != nil {
		return fmt.Errorf("transfer order not found: %w", err)
	}
	if transfer.Status != TransferStatusDraft {
		return refusef("can only approve DRAFT transfers, current status: %s", transfer.Status)
	}
	if actorID <= 0 || transfer.CreatedBy == actorID {
		return ErrOwnTransfer
	}
	lines, err := s.repo.GetTransferLines(ctx, transferID)
	if err != nil {
		return fmt.Errorf("failed to load transfer lines: %w", err)
	}
	if len(lines) == 0 {
		return refusef("a transfer must contain at least one line")
	}
	for _, line := range lines {
		if moneyIsNonPositive(line.QuantityRequested) {
			return refusef("transfer line %d must have a positive quantity", line.ID)
		}
	}
	if err := s.repo.ApproveTransfer(ctx, transferID, actorID); err != nil {
		return fmt.Errorf("failed to approve transfer: %w", err)
	}
	return nil
}

func (s *Service) DispatchTransfer(ctx context.Context, transferID int64, vehicleID, driverID, carrierID *int64) error {
	return s.atomically(ctx, func(s *Service) error { return s.dispatchTransfer(ctx, transferID, vehicleID, driverID, carrierID) })
}

func (s *Service) dispatchTransfer(ctx context.Context, transferID int64, vehicleID, driverID, carrierID *int64) error {
	transfer, err := s.repo.GetTransferOrder(ctx, transferID)
	if err != nil {
		return fmt.Errorf("transfer order not found: %w", err)
	}
	if transfer.Status != TransferStatusApproved {
		return refusef("can only dispatch APPROVED transfers, current status: %s", transfer.Status)
	}
	hasOwnTransport := vehicleID != nil && driverID != nil
	hasCarrier := carrierID != nil
	if !hasOwnTransport && !hasCarrier {
		return refusef("must assign either vehicle+driver or carrier")
	}
	if hasOwnTransport && hasCarrier {
		return refusef("cannot assign both vehicle+driver and carrier")
	}
	if err := s.repo.DispatchTransfer(ctx, transferID, vehicleID, driverID, carrierID); err != nil {
		return fmt.Errorf("failed to mark transfer dispatched: %w", err)
	}
	if err := s.repo.UpdateTransferStatus(ctx, transferID, TransferStatusDispatched, TransferStatusInTransit); err != nil {
		return fmt.Errorf("failed to mark transfer in transit: %w", err)
	}
	return nil
}

func (s *Service) ReceiveTransfer(ctx context.Context, transferID int64, receivedAt time.Time) error {
	return s.atomically(ctx, func(s *Service) error { return s.receiveTransfer(ctx, transferID, receivedAt) })
}

func (s *Service) receiveTransfer(ctx context.Context, transferID int64, receivedAt time.Time) error {
	transfer, err := s.repo.GetTransferOrder(ctx, transferID)
	if err != nil {
		return fmt.Errorf("transfer order not found: %w", err)
	}
	if transfer.Status != TransferStatusInTransit {
		return refusef("can only receive IN_TRANSIT transfers, current status: %s", transfer.Status)
	}
	lines, err := s.repo.GetTransferLines(ctx, transferID)
	if err != nil {
		return fmt.Errorf("failed to load transfer lines: %w", err)
	}
	if err := s.repo.UpdateTransferStatus(ctx, transferID, TransferStatusInTransit, TransferStatusReceived); err != nil {
		return fmt.Errorf("failed to mark transfer received: %w", err)
	}
	for _, line := range lines {
		if err := s.repo.UpdateTransferLineReceipt(ctx, line.ID, line.QuantityRequested); err != nil {
			return fmt.Errorf("failed to receive transfer line %d: %w", line.ID, err)
		}
	}
	_ = receivedAt // the repository records the receipt transition timestamp.
	return nil
}

func (s *Service) GetLoadUtilization(ctx context.Context, loadID int64) (*LoadUtilization, error) {
	load, err := s.repo.GetLoad(ctx, loadID)
	if err != nil {
		return nil, fmt.Errorf("load not found: %w", err)
	}
	items, err := s.repo.GetLoadItems(ctx, loadID)
	if err != nil {
		return nil, fmt.Errorf("failed to load items: %w", err)
	}
	rules, err := s.repo.ListPlanningRules(ctx, load.OriginWarehouseID)
	if err != nil {
		return nil, fmt.Errorf("failed to load planning rules: %w", err)
	}
	var weight, volume, quantity float64
	for _, item := range items {
		quantity += moneyFloat(item.Quantity)
		if item.WeightKg != nil {
			weight += moneyFloat(*item.WeightKg)
		}
		if item.VolumeCbm != nil {
			volume += moneyFloat(*item.VolumeCbm)
		}
	}
	result := &LoadUtilization{
		LoadID:        loadID,
		CurrentWeight: optionalMoneyFromFloat(&weight, 4),
		CurrentVolume: optionalMoneyFromFloat(&volume, 4),
		CurrentItems:  intFromFloat(quantity),
	}
	for _, rule := range rules {
		if result.MaxWeight == nil && rule.MaxLoadWeightKg != nil {
			result.MaxWeight = rule.MaxLoadWeightKg
		}
		if result.MaxVolume == nil && rule.MaxLoadVolumeCbm != nil {
			result.MaxVolume = rule.MaxLoadVolumeCbm
		}
		if result.MaxItems == nil && rule.MaxItemsPerLoad != nil {
			result.MaxItems = rule.MaxItemsPerLoad
		}
	}
	result.WeightUtilization = percentage(weight, moneyFloatPtr(result.MaxWeight))
	result.VolumeUtilization = percentage(volume, moneyFloatPtr(result.MaxVolume))
	if result.MaxItems != nil && *result.MaxItems > 0 {
		result.CapacityUtilization = percentage(quantity, float64Ptr(float64(*result.MaxItems)))
	}
	return result, nil
}

type LoadUtilization struct {
	LoadID              int64
	CurrentWeight       *accountingmoney.Money
	CurrentVolume       *accountingmoney.Money
	CurrentItems        *int
	MaxWeight           *accountingmoney.Money
	MaxVolume           *accountingmoney.Money
	MaxItems            *int
	CapacityUtilization float64
	WeightUtilization   float64
	VolumeUtilization   float64
}

func (s *Service) ListPendingTransfers(ctx context.Context, companyID int64) ([]*TransferOrder, error) {
	if companyID == 0 {
		return nil, refusef("company ID is required")
	}
	draft := TransferStatusDraft
	approved := TransferStatusApproved
	drafts, err := s.repo.ListTransferOrders(ctx, companyID, &draft)
	if err != nil {
		return nil, err
	}
	approvedTransfers, err := s.repo.ListTransferOrders(ctx, companyID, &approved)
	if err != nil {
		return nil, err
	}
	result := append(drafts, approvedTransfers...)
	sort.SliceStable(result, func(i, j int) bool { return result[i].CreatedAt.After(result[j].CreatedAt) })
	return result, nil
}

func (s *Service) GetRouteMetrics(ctx context.Context, routeID int64) (*RouteMetrics, error) {
	route, err := s.repo.GetRoute(ctx, routeID)
	if err != nil {
		return nil, fmt.Errorf("route not found: %w", err)
	}
	stops, err := s.repo.GetRouteStops(ctx, routeID)
	if err != nil {
		return nil, fmt.Errorf("failed to load route stops: %w", err)
	}
	result := &RouteMetrics{
		RouteID:           routeID,
		TotalStops:        len(stops),
		TotalDistance:     route.TotalDistanceKm,
		EstimatedDuration: route.EstimatedDurationMinutes,
		OptimizationScore: route.OptimizationScore,
	}
	var first, last *time.Time
	for _, stop := range stops {
		if stop.ActualArrivalAt != nil || stop.ActualDepartureAt != nil {
			result.CompletedStops++
		}
		for _, event := range []*time.Time{stop.ActualArrivalAt, stop.ActualDepartureAt} {
			if event == nil {
				continue
			}
			if first == nil || event.Before(*first) {
				first = event
			}
			if last == nil || event.After(*last) {
				last = event
			}
		}
	}
	if first != nil && last != nil && !last.Before(*first) {
		minutes := int(last.Sub(*first).Minutes())
		result.ActualDuration = &minutes
	}
	if result.TotalStops > 0 {
		result.EfficiencyRating = float64(result.CompletedStops) / float64(result.TotalStops) * 100
	}
	return result, nil
}

type RouteMetrics struct {
	RouteID           int64
	TotalStops        int
	CompletedStops    int
	TotalDistance     *float64
	EstimatedDuration *int
	ActualDuration    *int
	OptimizationScore *accountingmoney.Money
	EfficiencyRating  float64
}

func validRuleType(ruleType RuleType) bool {
	switch ruleType {
	case RuleTypeCapacity, RuleTypeWeight, RuleTypeTimeWindow, RuleTypeVehicleType, RuleTypeCustom:
		return true
	default:
		return false
	}
}

func uniqueShipmentIDs(items []*LoadItem) []int64 {
	seen := make(map[int64]struct{})
	result := make([]int64, 0, len(items))
	for _, item := range items {
		if item.ShipmentID == nil || *item.ShipmentID == 0 {
			continue
		}
		if _, ok := seen[*item.ShipmentID]; ok {
			continue
		}
		seen[*item.ShipmentID] = struct{}{}
		result = append(result, *item.ShipmentID)
	}
	return result
}

func moneyIsNonPositive(value accountingmoney.Money) bool {
	return moneyFloat(value) <= 0
}

func moneyFloat(value accountingmoney.Money) float64 {
	result, _ := strconv.ParseFloat(value.String(), 64)
	return result
}

func moneyFloatPtr(value *accountingmoney.Money) *float64 {
	if value == nil {
		return nil
	}
	result := moneyFloat(*value)
	return &result
}

func moneyFromFloat(value float64, scale int) accountingmoney.Money {
	result, _ := accountingmoney.Parse(strconv.FormatFloat(value, 'f', -1, 64), scale)
	return result
}

func optionalMoneyFromFloat(value *float64, scale int) *accountingmoney.Money {
	if value == nil {
		return nil
	}
	result := moneyFromFloat(*value, scale)
	return &result
}

func intFromFloat(value float64) *int {
	result := int(value)
	return &result
}

func float64Ptr(value float64) *float64 {
	return &value
}

func percentage(value float64, maximum *float64) float64 {
	if maximum == nil || *maximum <= 0 {
		return 0
	}
	return value / *maximum * 100
}
