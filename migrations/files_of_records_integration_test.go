//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFilesOfRecordsBeforeAndAfter000296: a link that somebody has put in by hand stays, a new one keeps to its company,
// and the release before does not get back what was taken off.
func TestFilesOfRecordsBeforeAndAfter000296(t *testing.T) {
	const name = "000296_files_of_records"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	user := id(`INSERT INTO users(email,password_hash) VALUES('fr296@example.test','x') RETURNING id`)
	version := func(code string) (company, version int64) {
		company = id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, code)
		class := id(`INSERT INTO document_classifications(company_id,code,name,created_by) VALUES($1,'S','x',$2) RETURNING id`, company, user)
		blob := id(`INSERT INTO storage_blobs(company_id,storage_key,storage_driver,size_bytes,checksum_sha256,declared_content_type,created_by) VALUES($1,$2,'local',1,$2,'text/plain',$3) RETURNING id`, company, code, user)
		document := id(`INSERT INTO documents(company_id,classification_id,document_number,title,owner_id,created_by,updated_by) VALUES($1,$2,'1','x',$3,$3,$3) RETURNING id`, company, class, user)
		return company, id(`INSERT INTO document_versions(company_id,document_id,version_number,blob_id,classification_id,created_by) VALUES($1,$2,1,$3,$4,$5) RETURNING id`, company, document, blob, class, user)
	}
	company, ours := version("FR296A")
	other, theirs := version("FR296B")
	const link = `INSERT INTO document_links(company_id,document_version_id,target_module,target_id,target_company_id,created_by) VALUES($1,$2,'x',$3,$4,$5) RETURNING id`
	odd := id(link, company, theirs, 1, other, user)

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM document_links WHERE id=$1 AND removed_at IS NULL`, odd))
	refused := func(args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), `SAVEPOINT s`)
		require.NoError(t, err)
		require.Error(t, tx.QueryRow(t.Context(), link, args...).Scan(new(int64)))
		_, err = tx.Exec(t.Context(), `ROLLBACK TO s`)
		require.NoError(t, err)
	}
	refused(company, theirs, 2, company, user)
	refused(company, ours, 2, other, user)
	stays, goes := id(link, company, ours, 2, company, user), id(link, company, ours, 3, company, user)
	id(`UPDATE document_links SET removed_at=NOW(),removed_by=$2 WHERE id=$1 RETURNING id`, goes, user)

	require.NoError(t, run(name+".down.sql"))
	require.EqualValues(t, 2, id(`SELECT COUNT(*) FROM document_links WHERE id=ANY($1)`, []int64{odd, stays, goes}))
	require.Zero(t, id(`SELECT COUNT(*) FROM document_links WHERE id=$1`, goes))
	require.NoError(t, run(name+".up.sql"))
}
