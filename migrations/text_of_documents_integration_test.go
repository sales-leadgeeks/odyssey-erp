//go:build integration

package migrations

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTextOfDocumentsBeforeAndAfter000264: what was read stays and is found in both languages, a long text comes in parts,
// and of several readings that wait one is left.
func TestTextOfDocumentsBeforeAndAfter000264(t *testing.T) {
	const name = "000264_text_of_documents"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	text := func(query string, args ...any) (out string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query, args...)
		require.NoError(t, err, query)
	}
	company := id(`INSERT INTO companies(code,name) VALUES('TD264','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('td264@example.test','x') RETURNING id`)
	class := id(`INSERT INTO document_classifications(company_id,code,name,created_by) VALUES($1,'X','x',$2) RETURNING id`, company, user)
	document := id(`INSERT INTO documents(company_id,classification_id,document_number,title,owner_id,created_by,updated_by) VALUES($1,$2,'D','Lease',$3,$3,$3) RETURNING id`, company, class, user)
	blob := id(`INSERT INTO storage_blobs(company_id,storage_key,storage_driver,size_bytes,checksum_sha256,created_by) VALUES($1,'td264','default',1,'x',$2) RETURNING id`, company, user)
	version := func(number int) int64 {
		return id(`INSERT INTO document_versions(company_id,document_id,version_number,classification_id,blob_id,created_by) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, company, document, number, class, blob, user)
	}
	short, long := version(1), version(2)
	add := `INSERT INTO doc_search_indices(document_id,document_version_id,title,content) VALUES($1,$2,'Lease',$3)`
	exec(add, document, short, "Para pihak menyetujui sewa")
	words := strings.TrimSpace(strings.Repeat("returns warehouse ", 7000)) // 125,999 letters
	exec(add, document, long, words)
	for _, status := range []string{"COMPLETED", "PENDING", "PROCESSING", "PENDING"} {
		exec(`INSERT INTO doc_ocr_jobs(company_id,document_version_id,blob_id,status) VALUES($1,$2,1,$3)`, company, short, status)
	}

	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "COMPLETED FAILED FAILED PENDING", text(`SELECT STRING_AGG(status,' ' ORDER BY id) FROM doc_ocr_jobs WHERE company_id=$1`, company))
	require.Equal(t, "1:50000 2:50000 3:25999", text(`SELECT STRING_AGG(page||':'||LENGTH(content),' ' ORDER BY page) FROM doc_search_indices WHERE document_version_id=$1`, long))
	require.Equal(t, words, text(`SELECT STRING_AGG(content,'' ORDER BY page) FROM doc_search_indices WHERE document_version_id=$1`, long))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_id=$1 AND words @@ WEBSEARCH_TO_TSQUERY('indonesian','setuju')`, document))
	require.EqualValues(t, 3, id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_id=$1 AND words @@ WEBSEARCH_TO_TSQUERY('english','returned')`, document))
	exec(`SAVEPOINT try`)
	_, err := tx.Exec(t.Context(), `INSERT INTO doc_ocr_jobs(company_id,document_version_id,blob_id,status) VALUES($1,$2,1,'PENDING')`, company, short)
	require.ErrorContains(t, err, "doc_ocr_jobs_one_open")
	exec(`ROLLBACK TO SAVEPOINT try`)
	// A file of many pages.
	exec(`INSERT INTO doc_search_indices(document_id,document_version_id,title,content,page) SELECT $1,$2,'Lease',REPEAT(MD5(g::text)||' ',1000),g FROM GENERATE_SERIES(2,40) g`, document, short)

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "2 rows, 126001 and 200000", text(`SELECT COUNT(*)||' rows, '||MIN(LENGTH(content))||' and '||MAX(LENGTH(content)) FROM doc_search_indices WHERE document_id=$1`, document))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_id=$1 AND to_tsvector('english', coalesce(title, '') || ' ' || coalesce(content, '') || ' ' || coalesce(keywords, '')) @@ plainto_tsquery('english','menyetujui')`, document))
	require.NoError(t, run(name+".up.sql"), "and forward again")
}
