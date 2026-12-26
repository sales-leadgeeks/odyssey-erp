package shared

import (
	"slices"
	"sort"
)

// literalPermissions are checked by routes under their name only.
var literalPermissions = []string{
	"api.manage", "webhooks.manage", "portal.manage",
	"finance.ap.edit",
	"mrp.view", "mrp.manage", "mrp.quality.approve", "mrp.policy.manage",
	"procurement.contract.create", "procurement.contract.submit", "procurement.contract.approve", "procurement.contract.terminate",
	"procurement.supplier_rating.create", "procurement.supplier_rating.publish",
	"procurement.price_history.view", "procurement.variance.view", "procurement.variance.approve",
}

// AllPermissionNames returns every permission the application checks, sorted
// and without duplicates. Provisioning an administrator from it, instead of
// from a list kept by hand, means a new route cannot be out of their reach.
// TestAllPermissionNamesIsComplete compares it with the source.
func AllPermissionNames() []string {
	names := slices.Concat(
		CoreScopes(), FinanceScopes(), FinanceAnalyticsScopes(), FinanceAuditScopes(), FinanceConsolidationScopes(), FinanceInsightsScopes(),
		FinanceAutomationScopes(), AllSalesDeliveryScopes(), HRScopes(), Phase1To6PermissionNames(), SourcingAndLogisticsScopes(), OperationsScopes(), ReportScopes(),
		literalPermissions,
	)
	sort.Strings(names)
	return slices.Compact(names)
}
