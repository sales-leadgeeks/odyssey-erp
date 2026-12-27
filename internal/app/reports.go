package app

import (
	"context"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
)

// ReportRights reads what somebody may do in a whole company, where a profile gives rights by company. A report is about
// all of it, so a role in one branch opens none.
func ReportRights(roles *rbac.Service, profile string) reporting.Rights {
	return func(ctx context.Context, companyID, userID int64) ([]string, error) {
		if ScopesPermissions(profile) {
			return roles.EffectivePermissionsInScope(ctx, userID, rbac.AccessScope{CompanyID: companyID}, time.Now().UTC())
		}
		return roles.EffectivePermissions(ctx, userID)
	}
}
