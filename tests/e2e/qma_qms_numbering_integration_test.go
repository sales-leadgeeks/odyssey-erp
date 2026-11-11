//go:build integration

package e2e

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// qmaQMSNumberingService returns a QMS service whose clock is fixed in year.
func qmaQMSNumberingService(h *qmaQMSHarness, year int) *qms.Service {
	svc := qms.NewService(qms.NewRepository(h.pool))
	svc.WithNow(func() time.Time { return time.Date(year, time.March, 1, 9, 0, 0, 0, time.UTC) })
	return svc
}

func qmaNCRRequest(f rc11Fixture, title string) qms.CreateNCRRequest {
	return qms.CreateNCRRequest{
		CompanyID: f.CompanyID, Title: title, Description: "qma numbering",
		SourceType: "INTERNAL", Category: "MATERIAL", Severity: "MAJOR",
		DetectedBy: f.AdminID, ActorID: f.AdminID,
	}
}

// requireSequentialNumbers asserts numbers are exactly <prefix>00001 ..
// <prefix>000NN with no duplicate.
func requireSequentialNumbers(t *testing.T, prefix string, numbers []string) {
	t.Helper()
	sorted := append([]string(nil), numbers...)
	sort.Strings(sorted)
	want := make([]string, len(numbers))
	for i := range want {
		want[i] = fmt.Sprintf("%s%05d", prefix, i+1)
	}
	require.Equal(t, want, sorted)
}

// TestQMAQMSNumberingConcurrent creates ten NCRs and ten complaints at once
// for a fresh company with the clock fixed in 2031: every number is
// distinct, the series starts at 00001 in the injected year and the highest
// suffix is 10 (the COUNT(*)+1 numbering handed out duplicates and failed
// on the unique key; complaints used a UnixNano remainder).
func TestQMAQMSNumberingConcurrent(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	svc := qmaQMSNumberingService(h, 2031)
	ctx := context.Background()
	const n = 10

	run := func(create func(i int) (string, error)) []string {
		var wg sync.WaitGroup
		numbers := make([]string, n)
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				numbers[i], errs[i] = create(i)
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			require.NoError(t, err, "create %d", i)
		}
		return numbers
	}

	ncrs := run(func(i int) (string, error) {
		ncr, err := svc.CreateNCR(ctx, qmaNCRRequest(f, fmt.Sprintf("QMA NCR seq %d", i)))
		return ncr.Number, err
	})
	requireSequentialNumbers(t, "NCR-2031-", ncrs)
	require.Equal(t, 10, h.count(`SELECT MAX(SUBSTRING(number FROM '[0-9]+$')::int) FROM ncrs WHERE company_id=$1 AND number LIKE 'NCR-2031-%'`, f.CompanyID))
	require.Equal(t, "10", h.str(`SELECT seq::text FROM document_sequences WHERE company_id=$1 AND doc_type='NCR' AND period='2031'`, f.CompanyID))

	complaints := run(func(i int) (string, error) {
		c, err := svc.CreateComplaint(ctx, qms.CreateComplaintRequest{
			CompanyID: f.CompanyID, CustomerID: f.CustomerID, Title: fmt.Sprintf("QMA complaint seq %d", i),
			Description: "qma numbering", Severity: "LOW", ActorID: f.AdminID,
		})
		return c.ComplaintNumber, err
	})
	requireSequentialNumbers(t, "CMPL-2031-", complaints)

	capa, err := svc.CreateCAPA(ctx, qms.CreateCAPARequest{
		CompanyID: f.CompanyID, Title: "QMA CAPA seq", SourceType: "INTERNAL", Priority: "MEDIUM",
		OwnerID: f.AdminID, ActorID: f.AdminID,
	})
	require.NoError(t, err)
	require.Equal(t, "CAPA-2031-00001", capa.Number)
	audit, err := svc.CreateAudit(ctx, qms.CreateAuditRequest{
		CompanyID: f.CompanyID, Title: "QMA audit seq", AuditType: "INTERNAL", LeadAuditorID: f.AdminID, ActorID: f.AdminID,
	})
	require.NoError(t, err)
	require.Equal(t, "AUD-2031-00001", audit.Number)
}

// TestQMAQMSNumberingLegacyGap starts the sequence from the highest legacy
// suffix (not the row count) and retries once past a legacy number the
// sequence does not know about; two collisions in a row surface as
// qms.ErrNumberCollision.
func TestQMAQMSNumberingLegacyGap(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	const year = 2032
	svc := qmaQMSNumberingService(h, year)
	ctx := context.Background()
	prefix := fmt.Sprintf("NCR-%d-", year)
	period := strconv.Itoa(year)

	legacy := func(suffix int) {
		t.Helper()
		h.id(`INSERT INTO ncrs(company_id,number,title,detected_by,created_by) VALUES($1,$2,'QMA legacy NCR',$3,$3) RETURNING id`,
			f.CompanyID, fmt.Sprintf("%s%05d", prefix, suffix), f.AdminID)
	}
	seq := func() string {
		t.Helper()
		return h.str(`SELECT seq::text FROM document_sequences WHERE company_id=$1 AND doc_type='NCR' AND period=$2`, f.CompanyID, period)
	}
	create := func(title string) (qms.NonConformanceReport, error) {
		return svc.CreateNCR(ctx, qmaNCRRequest(f, title))
	}

	legacy(1)
	legacy(3)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM document_sequences WHERE company_id=$1 AND doc_type='NCR' AND period=$2`, f.CompanyID, period))

	first, err := create("QMA gap first")
	require.NoError(t, err)
	require.Equal(t, prefix+"00004", first.Number, "start = MAX(3) + 1, not COUNT(2) + 1")
	require.Equal(t, "4", seq())

	legacy(5) // a legacy row the sequence does not know about
	second, err := create("QMA gap second")
	require.NoError(t, err)
	require.Equal(t, prefix+"00006", second.Number, "seq 5 collides, one retry takes 6")
	require.Equal(t, "6", seq())

	third, err := create("QMA gap third")
	require.NoError(t, err)
	require.Equal(t, prefix+"00007", third.Number)

	legacy(8)
	legacy(9)
	_, err = create("QMA gap collision")
	require.ErrorIs(t, err, qms.ErrNumberCollision, "the retry is bounded to one attempt")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM ncrs WHERE company_id=$1 AND title='QMA gap collision'`, f.CompanyID))
	require.Equal(t, 8, h.count(`SELECT COUNT(*) FROM ncrs WHERE company_id=$1 AND number ~ $2`, f.CompanyID, "^"+regexp.QuoteMeta(prefix)))
}
