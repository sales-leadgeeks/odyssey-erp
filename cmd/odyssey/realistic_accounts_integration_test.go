//go:build integration

package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
)

// TestRealisticDataHasAnAccountForEveryPosting: whoever tries the demo data can
// post every kind of document.
func TestRealisticDataHasAnAccountForEveryPosting(t *testing.T) {
	f := newHTTPSuite(t)
	for _, posting := range mappings.Postings {
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM account_mappings m JOIN accounts a ON a.id=m.account_id WHERE m.module=$1 AND m.key=$2 AND a.is_active AND a.type::text=ANY($3)`, posting.Module, posting.Key, posting.Types), posting.Key)
	}
}
