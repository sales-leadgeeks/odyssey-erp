package shared

// Distribution, warehouse, point of sale, project and platform permissions.
// The rows come from migrations; these names keep routes and seeds in step.
const (
	PermDistributionPlanningView      = "distribution.planning.view"
	PermDistributionPlanningManage    = "distribution.planning.manage"
	PermDistributionLoadsView         = "distribution.loads.view"
	PermDistributionLoadsCreate       = "distribution.loads.create"
	PermDistributionLoadsDispatch     = "distribution.loads.dispatch"
	PermDistributionRoutesView        = "distribution.routes.view"
	PermDistributionRoutesCreate      = "distribution.routes.create"
	PermDistributionRoutesOptimize    = "distribution.routes.optimize"
	PermDistributionTransfersView     = "distribution.transfers.view"
	PermDistributionTransfersCreate   = "distribution.transfers.create"
	PermDistributionTransfersApprove  = "distribution.transfers.approve"
	PermDistributionTransfersDispatch = "distribution.transfers.dispatch"
	PermDistributionTransfersReceive  = "distribution.transfers.receive"
	PermDistributionTransfersClose    = "distribution.transfers.close"

	PermWMSView        = "wms.view"
	PermWMSManage      = "wms.manage"
	PermPOSView        = "pos.view"
	PermPOSSell        = "pos.sell"
	PermPOSManage      = "pos.manage"
	PermProjectsView   = "projects.view"
	PermProjectsManage = "projects.manage"
	PermProjectsTime   = "projects.time"
	// Planning is a right of its own, and so is another baseline in the place of the active one.
	PermProjectsScheduleView     = "projects.schedule.view"
	PermProjectsScheduleManage   = "projects.schedule.manage"
	PermProjectsScheduleOverride = "projects.schedule.override"

	// PermSystemOperationsView opens the job queue and metrics pages.
	PermSystemOperationsView = "system.operations.view"
)

// OperationsScopes lists every permission declared above.
func OperationsScopes() []string {
	return []string{
		PermDistributionPlanningView,
		PermDistributionPlanningManage,
		PermDistributionLoadsView,
		PermDistributionLoadsCreate,
		PermDistributionLoadsDispatch,
		PermDistributionRoutesView,
		PermDistributionRoutesCreate,
		PermDistributionRoutesOptimize,
		PermDistributionTransfersView,
		PermDistributionTransfersCreate,
		PermDistributionTransfersApprove,
		PermDistributionTransfersDispatch,
		PermDistributionTransfersReceive,
		PermDistributionTransfersClose,
		PermWMSView,
		PermWMSManage,
		PermPOSView,
		PermPOSSell,
		PermPOSManage,
		PermProjectsView,
		PermProjectsManage,
		PermProjectsTime,
		PermProjectsScheduleView,
		PermProjectsScheduleManage,
		PermProjectsScheduleOverride,
		PermSystemOperationsView,
	}
}

// TripReaders are the permissions that open trips and shipments. Pages that link to one ask for the same.
func TripReaders() []string {
	return []string{PermLogisticsPlanView, PermLogisticsPlanManage, PermLogisticsDispatchManage, PermLogisticsFreightManage}
}

// LoadReaders are the permissions that open loads. Whoever arranges the stops does it on the page of a load.
func LoadReaders() []string {
	return []string{PermDistributionLoadsView, PermDistributionLoadsCreate, PermDistributionLoadsDispatch, PermDistributionRoutesView, PermDistributionRoutesCreate, PermDistributionRoutesOptimize}
}

// TransferReaders are the permissions that open transfer orders.
func TransferReaders() []string {
	return []string{PermDistributionTransfersView, PermDistributionTransfersCreate, PermDistributionTransfersApprove, PermDistributionTransfersDispatch, PermDistributionTransfersReceive, PermDistributionTransfersClose}
}
