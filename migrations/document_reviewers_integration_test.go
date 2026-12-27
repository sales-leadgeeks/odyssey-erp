//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDocumentReviewsBeforeAndAfter000283And000284: a review that was open goes on, two people do not take one place each
// twice, and the older release can finish what is open when it comes back.
func TestDocumentReviewsBeforeAndAfter000283And000284(t *testing.T) {
	const comments, name = "000284_document_comments", "000283_document_reviewers"
	tx, run := rewind(t, "000296_files_of_records", comments, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	steps := func(version int64) (out string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT STRING_AGG(step_order||':'||status,' ' ORDER BY step_order) FROM document_review_steps WHERE document_version_id=$1`, version).Scan(&out))
		return out
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query, args...)
		require.NoError(t, err, query)
	}
	refused := func(constraint, query string, args ...any) {
		t.Helper()
		exec(`SAVEPOINT try`)
		_, err := tx.Exec(t.Context(), query, args...)
		require.ErrorContains(t, err, constraint)
		exec(`ROLLBACK TO SAVEPOINT try`)
	}
	company, other := id(`INSERT INTO companies(code,name) VALUES('DR265','x') RETURNING id`), id(`INSERT INTO companies(code,name) VALUES('DR265B','x') RETURNING id`)
	user, second := id(`INSERT INTO users(email,password_hash) VALUES('dr265@example.test','x') RETURNING id`), id(`INSERT INTO users(email,password_hash) VALUES('dr265b@example.test','x') RETURNING id`)
	class := id(`INSERT INTO document_classifications(company_id,code,name,created_by) VALUES($1,'X','x',$2) RETURNING id`, company, user)
	document := id(`INSERT INTO documents(company_id,classification_id,document_number,title,owner_id,created_by,updated_by) VALUES($1,$2,'D','Lease',$3,$3,$3) RETURNING id`, company, class, user)
	blob := id(`INSERT INTO storage_blobs(company_id,storage_key,storage_driver,size_bytes,checksum_sha256,created_by) VALUES($1,'dr265','default',1,'x',$2) RETURNING id`, company, user)
	version := func(number int) int64 {
		return id(`INSERT INTO document_versions(company_id,document_id,version_number,classification_id,blob_id,created_by,status) VALUES($1,$2,$3,$4,$5,$6,'UNDER_REVIEW') RETURNING id`, company, document, number, class, blob, user)
	}
	step := `INSERT INTO document_review_steps(company_id,document_version_id,step_order,name,reviewer_user_id,status) VALUES($1,$2,$3,'Review',$4,$5) RETURNING id`
	before := version(1)
	id(step, company, before, 1, second, "APPROVED")
	id(step, company, before, 2, second, "PENDING") // an import may have asked the same person twice

	require.NoError(t, run(name+".up.sql"))
	require.NoError(t, run(comments+".up.sql"))
	require.Equal(t, "1:APPROVED 2:PENDING", steps(before))
	after := version(2)
	exec(`INSERT INTO document_reviews(document_version_id,company_id,in_turn,approvals_needed,asked_by) VALUES($1,$2,TRUE,2,$3)`, after, company, user)
	refused("document_reviews_company_id_document_version_id_fkey", `INSERT INTO document_reviews(document_version_id,company_id,in_turn,approvals_needed,asked_by) VALUES($1,$2,TRUE,1,$3)`, before, other, user)
	named := `INSERT INTO document_review_steps(company_id,document_version_id,step_order,name,reviewer_user_id,status,turn) VALUES($1,$2,$3,'Review',$4,$5,1) RETURNING id`
	passed := id(named, company, after, 1, user, "PASSED_ON")
	id(named, company, after, 2, second, "PENDING")
	refused("document_review_steps_person", named, company, after, 3, second, "WAITING")
	exec(`INSERT INTO document_review_steps(company_id,document_version_id,step_order,name,reviewer_user_id,status,turn,passed_from,passed_by) VALUES($1,$2,3,'Review',$3,'WAITING',2,$4,$3)`, company, after, user, passed)

	comment := id(`INSERT INTO document_comments(company_id,document_version_id,page,body,written_by) VALUES($1,$2,3,'x',$3) RETURNING id`, company, after, user)
	answer := `INSERT INTO document_comments(company_id,document_version_id,answers,page,body,written_by) VALUES($1,$2,$3,$4,'x',$5)`
	refused("document_comments_company_id_document_version_id_answers_fkey", answer, company, before, comment, nil, user)
	refused("document_comments_company_id_document_version_id_fkey", answer, other, after, nil, nil, user)
	refused("document_comments_check", answer, company, after, comment, 4, user)

	require.NoError(t, run(comments+".down.sql"))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "1:APPROVED 2:PENDING", steps(before))
	require.Equal(t, "2:PENDING 3:PENDING", steps(after), "everybody who is left can decide at once")
	require.NoError(t, run(name+".up.sql"), "and forward again")
	require.NoError(t, run(comments+".up.sql"))
}
