package gettingstarted

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// TestEachStepLooksAtItsOwnThing: with nothing all are missing, and what is there closes one.
func TestEachStepLooksAtItsOwnThing(t *testing.T) {
	missing := func(h has) (out []string) {
		for _, s := range steps {
			if len(s.missing(h)) > 0 {
				out = append(out, s.Key)
			}
		}
		return out
	}
	all := missing(has{})
	require.Len(t, all, len(steps))
	mapped := map[string]bool{}
	for _, p := range mappings.Postings {
		mapped[p.Key] = p.First()
	}
	chart := []string{"ASSET", "EQUITY", "EXPENSE", "LIABILITY", "REVENUE"}
	full := has{sqlc.CompanySetupRow{AccountTypes: chart, Period: true, TaxRate: true, TaxIdentity: true, Branch: true, Warehouse: true, Unit: true, People: 2, Worker: true}, mapped}
	require.Empty(t, missing(full))
	for i, one := range []has{
		{CompanySetupRow: sqlc.CompanySetupRow{AccountTypes: chart}}, {mapped: mapped}, {CompanySetupRow: sqlc.CompanySetupRow{Period: true}}, {CompanySetupRow: sqlc.CompanySetupRow{TaxRate: true}}, {CompanySetupRow: sqlc.CompanySetupRow{TaxIdentity: true}},
		{CompanySetupRow: sqlc.CompanySetupRow{Branch: true}}, {CompanySetupRow: sqlc.CompanySetupRow{Warehouse: true}}, {CompanySetupRow: sqlc.CompanySetupRow{Unit: true}}, {CompanySetupRow: sqlc.CompanySetupRow{People: 2}}, {CompanySetupRow: sqlc.CompanySetupRow{Worker: true}},
	} {
		require.NotContains(t, missing(one), all[i])
		require.Len(t, missing(one), len(steps)-1, all[i])
	}
	mapped["ar.invoice.revenue"] = false
	require.Equal(t, []string{"Pendapatan / Revenue"}, steps[1].missing(full))
}
