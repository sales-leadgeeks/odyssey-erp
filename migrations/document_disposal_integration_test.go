//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDisposalBeforeAndAfter000210: approvals that exist name who decided, retention that was started by hand keeps its
// dates, and a hold covers what its scope says and nothing else.
func TestDisposalBeforeAndAfter000210(t *testing.T) {
	const name = "000210_document_disposal"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('DD210','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('dd210@example.test','x') RETURNING id`)
	classification := func(code string) int64 {
		return id(`INSERT INTO document_classifications(company_id,code,name,created_by) VALUES($1,$2,'x',$3) RETURNING id`, company, code, user)
	}
	secret, open := classification("SECRET"), classification("OPEN")
	above := id(`INSERT INTO document_categories(company_id,code,name,created_by) VALUES($1,'A','x',$2) RETURNING id`, company, user)
	category := id(`INSERT INTO document_categories(company_id,code,name,parent_id,created_by) VALUES($1,'C','x',$2,$3) RETURNING id`, company, above, user)
	version := func(number string, classification int64, category any) (document, version int64) {
		blob := id(`INSERT INTO storage_blobs(company_id,storage_key,storage_driver,size_bytes,checksum_sha256,declared_content_type,created_by) VALUES($1,$2,'local',1,$2,'text/plain',$3) RETURNING id`, company, "dd210-"+number, user)
		document = id(`INSERT INTO documents(company_id,category_id,classification_id,document_number,title,owner_id,created_by,updated_by) VALUES($1,$2,$3,$4,'x',$5,$5,$5) RETURNING id`, company, category, classification, number, user)
		return document, id(`INSERT INTO document_versions(company_id,document_id,version_number,blob_id,classification_id,created_by) VALUES($1,$2,1,$3,$4,$5) RETURNING id`, company, document, blob, classification, user)
	}
	document, first := version("1", secret, category)
	_, second := version("2", open, nil)
	policy := id(`INSERT INTO retention_policies(company_id,code,name,trigger_event,retention_period_days,created_by) VALUES($1,'P','x','CREATION',1,$2) RETURNING id`, company, user)
	retention := id(`INSERT INTO document_retention(company_id,document_version_id,policy_id,trigger_date,expiry_date) VALUES($1,$2,$3,NOW(),NOW()) RETURNING id`, company, first, policy)
	request := id(`INSERT INTO disposition_requests(company_id,document_version_id,requested_by,reason,status,approved_by,approved_at) VALUES($1,$2,$3,'x','APPROVED',$3,NOW()) RETURNING id`, company, first, user)
	given := id(`INSERT INTO document_retention(company_id,document_version_id,policy_id,trigger_date,expiry_date,status) VALUES($1,$2,$3,NOW(),NOW(),'EXPIRED') RETURNING id`, company, second, policy)
	id(`INSERT INTO disposition_requests(company_id,document_version_id,requested_by,reason,status) VALUES($1,$2,$3,'x','FAILED') RETURNING id`, company, second, user)

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM document_retention WHERE id=$1 AND status='ACTIVE'`, given), "one that the release before gave up is proposed again")
	require.Equal(t, user, id(`SELECT decided_by FROM disposition_requests WHERE id=$1 AND decided_at=approved_at AND policy_id IS NULL`, request))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM document_retention WHERE id=$1 AND NOT automatic`, retention))
	id(`UPDATE document_retention SET trigger_date=NULL,expiry_date=NULL WHERE id=$1 RETURNING id`, given)
	require.EqualValues(t, 1, id(`SELECT document_version_kept($1)::int`, second), "without an end")
	require.Zero(t, id(`SELECT document_version_kept($1)::int`, first))
	held := func() []int64 {
		return []int64{id(`SELECT document_version_held($1)::int`, first), id(`SELECT document_version_held($1)::int`, second)}
	}
	require.Equal(t, []int64{0, 0}, held())
	for _, scope := range []struct {
		kind string
		id   int64
		want []int64
	}{{"DOCUMENT", document, []int64{1, 0}}, {"DOCUMENT_VERSION", second, []int64{0, 1}}, {"CATEGORY", category, []int64{1, 0}}, {"CATEGORY", above, []int64{1, 0}}, {"CLASSIFICATION", open, []int64{0, 1}}, {"COMPANY", company, []int64{1, 1}}, {"CATEGORY", 0, []int64{0, 0}}} {
		hold := id(`INSERT INTO legal_holds(company_id,name,issued_by,scope_type,scope_id) VALUES($1,$2,$3,$2,$4) RETURNING id`, company, scope.kind, user, scope.id)
		require.Equal(t, scope.want, held(), scope.kind)
		if scope.id == 0 { // names versions one by one
			id(`INSERT INTO legal_hold_references(company_id,legal_hold_id,document_version_id) VALUES($1,$2,$3) RETURNING id`, company, hold, second)
			require.Equal(t, []int64{0, 1}, held())
		}
		id(`UPDATE legal_holds SET status='RELEASED',name=name||id WHERE id=$1 RETURNING id`, hold)
		require.Equal(t, []int64{0, 0}, held())
	}
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
