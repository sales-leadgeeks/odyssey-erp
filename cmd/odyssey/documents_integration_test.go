//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// upload posts a file with a form.
func (c *sweepClient) upload(t *testing.T, path, name, content, description string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(t, form.WriteField("csrf_token", c.csrf))
	require.NoError(t, form.WriteField("description", description))
	part, err := form.CreateFormFile("file", name)
	require.NoError(t, err)
	_, _ = part.Write([]byte(content))
	require.NoError(t, form.Close())
	return c.sendAs(form.FormDataContentType(), http.MethodPost, path, body.String())
}

// quiet reads the messages that wait, so that the next page shows the next one.
func (c *sweepClient) quiet() {
	for range 12 {
		c.do(http.MethodGet, "/profile", nil, nil)
	}
}

type library struct {
	*httpSuite
	company int64
}

// document creates a document through the page, and returns its id.
func (l library) document(c *sweepClient, title string, classification int64) int64 {
	l.t.Helper()
	category := l.id(`INSERT INTO document_categories(company_id,code,name,created_by) VALUES($1,$2,'Any',(SELECT MIN(id) FROM users)) RETURNING id`, l.company, title+l.suffix)
	if classification == 0 {
		require.Equal(l.t, http.StatusOK, c.do(http.MethodGet, "/documents/library/new", nil, nil).Code)
		classification = l.id(`SELECT id FROM document_classifications WHERE company_id=$1 ORDER BY id LIMIT 1`, l.company)
	}
	w := c.do(http.MethodPost, "/documents/library", url.Values{"title": {title}, "category_id": {fmt.Sprint(category)}, "classification_id": {fmt.Sprint(classification)}}, nil)
	require.Equal(l.t, http.StatusSeeOther, w.Code, w.Body.String())
	id := l.id(`SELECT COALESCE(MAX(id),0) FROM documents WHERE company_id=$1 AND title=$2`, l.company, title)
	require.NotZero(l.t, id)
	return id
}

func (l library) version(c *sweepClient, document int64) int64 {
	l.t.Helper()
	require.Equal(l.t, http.StatusSeeOther, c.upload(l.t, fmt.Sprintf("/documents/library/%d/versions", document), "notes.txt", "secret words", "first").Code)
	return l.id(`SELECT MAX(id) FROM document_versions WHERE document_id=$1`, document)
}

var writer = []string{"documents.view", "documents.upload", "documents.version", "documents.review", "documents.approve", "documents.sign"}

// TestAccessEntriesOfADocumentCount in the lists, on its pages and for every change.
func TestAccessEntriesOfADocumentCount(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, inCompany bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		owner := f.user("owner", company, writer...)
		friend := f.user("friend", company, writer...)
		f.user("stranger", company, writer...)
		f.user("away", other, writer...)
		f.user("admin", company, append([]string{"documents.admin"}, writer...)...)
		team := f.role("team")
		member := f.user("member", company, writer...)
		f.works(member, company, team)
		visitor := f.user("visitor", company, writer...)
		f.works(visitor, other, team)
		l := library{f, company}
		o := f.signIn("owner")
		doc := l.document(o, "Plan", 0)
		version := l.version(o, doc)
		page := fmt.Sprintf("/documents/library/%d", doc)
		people := map[string]*sweepClient{"owner": o}
		for _, name := range []string{"friend", "stranger", "away", "admin", "member", "visitor"} {
			people[name] = f.signIn(name)
		}
		admin := people["admin"]
		readers := func() string {
			var can []string
			for _, name := range []string{"admin", "away", "friend", "member", "owner", "stranger", "visitor"} {
				c := people[name]
				codes := map[int]bool{}
				for _, path := range []string{page, page + "/versions", page + "/acl", fmt.Sprintf("%s/versions/%d/download", page, version)} {
					codes[c.do(http.MethodGet, path, nil, nil).Code] = true
				}
				listed := strings.Contains(c.do(http.MethodGet, "/documents/library?q=Plan", nil, nil).Body.String(), page+`"`)
				require.Len(t, codes, 1, "%s: %v", name, codes)
				require.Equal(t, codes[http.StatusOK], listed, name)
				if listed {
					can = append(can, name)
				}
			}
			return strings.Join(can, " ")
		}
		entry := func(principal string, id int64, permission, effect string) int64 {
			_, body := admin.tell(page+"/acl", url.Values{"principal": {fmt.Sprintf("%s:%d", principal, id)}, "permission": {permission}, "effect": {effect}})
			require.Contains(t, body, "Access entry added")
			return f.id(`SELECT MAX(id) FROM document_acls WHERE document_id=$1`, doc)
		}
		remove := func(id int64) {
			_, body := admin.tell(fmt.Sprintf("/documents/control/%d/access/%d/remove", doc, id), nil)
			require.Contains(t, body, "Access entry removed")
		}
		require.Equal(t, "admin friend member owner stranger visitor", readers(), "open to everybody with the permission")

		allowed := entry("USER", friend, "READ", "ALLOW")
		require.Equal(t, "admin friend owner", readers())
		// Refusing the only person who was let in does not open it to the others.
		_, refusal := admin.tell(page+"/acl", url.Values{"principal": {fmt.Sprintf("USER:%d", friend)}, "permission": {"READ"}, "effect": {"DENY"}})
		require.Contains(t, refusal, "Only this entry restricts the document")
		require.Equal(t, "admin friend owner", readers())
		role := entry("ROLE", team, "WRITE", "ALLOW")
		if inCompany {
			require.Equal(t, "admin friend member owner", readers(), "a role counts where it is held")
		} else {
			require.Equal(t, "admin friend member owner visitor", readers())
		}
		// Writing is for the team now, although others hold the permission of the module.
		uploads := func(name string) int64 {
			before := f.id(`SELECT COUNT(*) FROM document_versions WHERE document_id=$1`, doc)
			people[name].upload(t, page+"/versions", "more.txt", "x", "more")
			return f.id(`SELECT COUNT(*) FROM document_versions WHERE document_id=$1`, doc) - before
		}
		require.EqualValues(t, 1, uploads("member"))
		require.EqualValues(t, 0, uploads("friend"))
		require.EqualValues(t, 0, uploads("stranger"))
		require.NotContains(t, people["friend"].do(http.MethodGet, page+"/versions", nil, nil).Body.String(), `name="file"`, "no form that would be refused")

		refused := entry("USER", member, "READ", "DENY")
		require.NotContains(t, readers(), "member", "a refusal wins")
		require.EqualValues(t, 0, uploads("member"))
		f.exec(`UPDATE document_acls SET expires_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, refused)
		require.Contains(t, readers(), "member")
		entry("USER", member, "ADMIN", "DENY")
		require.NotContains(t, readers(), "member", "to refuse ADMIN refuses everything")
		entry("USER", member, "ADMIN", "ALLOW")
		require.Contains(t, readers(), "member", "another effect replaces the entry")
		remove(f.id(`SELECT id FROM document_acls WHERE document_id=$1 AND permission='ADMIN'`, doc))

		// An access that ends does not open the document to everybody.
		f.exec(`UPDATE document_acls SET expires_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, allowed)
		require.NotContains(t, readers(), "friend")
		require.NotContains(t, readers(), "stranger")
		allowed = entry("USER", friend, "READ", "ALLOW")
		require.Contains(t, readers(), "friend", "it can be given again")
		require.NotContains(t, readers(), "stranger")
		remove(role)
		remove(allowed)
		mine := entry("USER", owner, "READ", "DENY")
		require.NotContains(t, readers(), "owner", "also against the owner")
		remove(mine)
		require.Equal(t, "admin friend member owner stranger visitor", readers())

		// What a classification says counts for its documents.
		f.exec(`INSERT INTO document_acls(company_id,classification_id,principal_type,principal_id,permission,granted_by) SELECT company_id,classification_id,'USER',$2,'READ',$2 FROM documents WHERE id=$1`, doc, friend)
		require.Equal(t, "admin friend owner", readers())

		for name, code := range map[string]int{"stranger": http.StatusSeeOther, "away": http.StatusNotFound} {
			w := people[name].do(http.MethodPost, fmt.Sprintf("%s/versions/%d/submit-review", page, version), nil, nil)
			require.Contains(t, []int{code, http.StatusForbidden}, w.Code, name)
		}
		require.Equal(t, "DRAFT", f.text(`SELECT status FROM document_versions WHERE id=$1`, version))
		require.Equal(t, http.StatusForbidden, people["friend"].do(http.MethodPost, page+"/acl", url.Values{"principal": {fmt.Sprintf("USER:%d", friend)}, "permission": {"ADMIN"}}, nil).Code)
		require.EqualValues(t, 11, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='document' AND entity_id=$1::text AND action LIKE 'documents.access_%'`, fmt.Sprint(doc)), "each change of an entry is on record")
	})
}

// TestADocumentFromDraftToArchive: reviewed by somebody else, signed by somebody who
// proves who they are, published, superseded and archived.
func TestADocumentFromDraftToArchive(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	f.user("author", company, append([]string{"documents.admin"}, writer...)...)
	approver := f.user("approver", company, writer...)
	l := library{f, company}
	a, b := f.signIn("author"), f.signIn("approver")
	_, page := a.tell("/documents/control/classifications", url.Values{"code": {"strict"}, "name": {"Strict"}, "extensions": {"txt, .PDF"}, "max_megabytes": {"1"}, "requires_approval": {"1"}, "requires_signature": {"1"}})
	require.Contains(t, page, "Classification added")
	_, page = a.tell("/documents/control/classifications", url.Values{"code": {"STRICT"}, "name": {"Again"}})
	require.Contains(t, page, "code is in use")
	doc := l.document(a, "Policy", f.id(`SELECT id FROM document_classifications WHERE company_id=$1 AND code='STRICT'`, company))
	require.Regexp(t, `^DOC-20\d\d-00001$`, f.text(`SELECT document_number FROM documents WHERE id=$1`, doc))
	path := fmt.Sprintf("/documents/library/%d", doc)
	a.upload(t, path+"/versions", "tool.exe", "x", "no")
	a.upload(t, path+"/versions", "large.txt", strings.Repeat("x", 1<<20+1), "no")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM document_versions WHERE document_id=$1`, doc))
	version := l.version(a, doc)
	at := func(version int64, action string) string {
		return fmt.Sprintf("%s/versions/%d/%s", path, version, action)
	}
	publish := func(c *sweepClient, version int64) string {
		_, page := c.tell(fmt.Sprintf("/documents/control/%d/versions/%d/publish", doc, version), nil)
		return page
	}
	status := func(version int64) string {
		return f.text(`SELECT status FROM document_versions WHERE id=$1`, version)
	}
	require.Contains(t, publish(b, version), "approved first")

	a.do(http.MethodPost, at(version, "submit-review"), nil, nil)
	require.Equal(t, "UNDER_REVIEW", status(version))
	step := fmt.Sprint(f.id(`SELECT id FROM document_review_steps WHERE document_version_id=$1`, version))
	require.NotContains(t, a.do(http.MethodGet, path+"/versions", nil, nil).Body.String(), `name="step_id"`)
	require.Contains(t, b.do(http.MethodGet, path+"/versions", nil, nil).Body.String(), `name="step_id" value="`+step+`"`)
	a.quiet()
	_, page = a.tell(at(version, "review"), url.Values{"step_id": {step}, "decision": {"APPROVED"}})
	require.Contains(t, page, "author of a version does not approve")
	require.Equal(t, "UNDER_REVIEW", status(version))
	b.do(http.MethodPost, at(version, "review"), url.Values{"step_id": {step}, "decision": {"APPROVED"}, "comments": {"fine"}}, nil)
	require.Equal(t, "APPROVED", status(version))
	require.EqualValues(t, approver, f.id(`SELECT approved_by FROM document_versions WHERE id=$1 AND approved_at IS NOT NULL`, version))
	b.quiet()
	require.Contains(t, publish(b, version), "asks for a signature")

	sign := func(credential string) string {
		b.do(http.MethodPost, at(version, "challenge"), nil, nil)
		b.quiet()
		challenge := f.text(`SELECT challenge_id::text FROM document_signature_challenges WHERE document_version_id=$1 AND NOT used ORDER BY id DESC LIMIT 1`, version)
		require.Contains(t, b.do(http.MethodGet, path+"/versions", nil, nil).Body.String(), challenge)
		_, page := b.tell(at(version, "sign"), url.Values{"challenge_id": {challenge}, "meaning": {"Approved"}, "credential": {credential}})
		return page
	}
	require.Contains(t, sign("wrong"), "password or code is not right")
	require.Contains(t, sign(""), "password or code is not right")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM document_signatures WHERE document_version_id=$1`, version))
	require.Contains(t, sign(suitePassword), "signed successfully")
	require.Equal(t, "PASSWORD", f.text(`SELECT auth_method FROM document_signatures WHERE document_version_id=$1`, version))
	require.Contains(t, publish(b, version), "in force")
	require.Equal(t, "PUBLISHED PUBLISHED "+fmt.Sprint(version), f.text(`SELECT d.status||' '||v.status||' '||d.current_version_id FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE d.id=$1`, doc))

	// A newer draft does not replace what is in force; publishing it does.
	next := l.version(a, doc)
	require.EqualValues(t, version, f.id(`SELECT current_version_id FROM documents WHERE id=$1`, doc))
	f.exec(`UPDATE document_versions SET status='APPROVED' WHERE id=$1`, next)
	f.exec(`UPDATE document_classifications SET requires_signature=FALSE WHERE company_id=$1`, company)
	require.Contains(t, publish(b, next), "in force")
	require.Equal(t, "ARCHIVED "+fmt.Sprint(next), f.text(`SELECT status||' '||superseded_by_version_id FROM document_versions WHERE id=$1 AND superseded_at IS NOT NULL`, version))

	// The one before cannot come back by a wrong click.
	f.exec(`UPDATE document_versions SET status='APPROVED' WHERE id=$1`, version)
	require.NotContains(t, b.do(http.MethodGet, path+"/versions", nil, nil).Body.String(), "/publish")
	require.Contains(t, publish(b, version), "newer version is in force")
	f.exec(`UPDATE document_versions SET status='ARCHIVED' WHERE id=$1`, version)

	archive := fmt.Sprintf("/documents/control/%d/archive", doc)
	require.Equal(t, http.StatusForbidden, b.do(http.MethodPost, archive, url.Values{"action": {"archive"}}, nil).Code)
	a.do(http.MethodPost, archive, url.Values{"action": {"archive"}}, nil)
	require.Equal(t, "ARCHIVED", f.text(`SELECT status FROM documents WHERE id=$1`, doc))
	a.upload(t, path+"/versions", "late.txt", "x", "late")
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM document_versions WHERE document_id=$1`, doc))
	f.exec(`UPDATE document_versions SET status='DRAFT' WHERE id=$1`, next)
	a.do(http.MethodPost, at(next, "submit-review"), nil, nil)
	require.Equal(t, "DRAFT", status(next), "nothing happens to an archived document")
	require.Equal(t, http.StatusConflict, a.sendJSON(http.MethodPost, path+"/sessions", fmt.Sprintf(`{"VersionID":%d}`, next)).Code)
	f.exec(`UPDATE document_versions SET status='PUBLISHED' WHERE id=$1`, next)
	require.NotRegexp(t, `<form [^>]*action="`+path+`/versions(/\d+/(submit-review|challenge|sign|review))?"`, a.do(http.MethodGet, path+"/versions", nil, nil).Body.String())
	a.do(http.MethodPost, archive, url.Values{"action": {"restore"}}, nil)
	require.Equal(t, "PUBLISHED", f.text(`SELECT status FROM documents WHERE id=$1`, doc))
	require.Equal(t, "documents.archived,documents.published,documents.restored", f.text(`SELECT STRING_AGG(DISTINCT action,',' ORDER BY action) FROM audit_logs WHERE entity='document' AND entity_id=$1::text`, fmt.Sprint(doc)))

	// Many at once: every document its own number, every version too.
	category := f.text(`SELECT category_id::text FROM documents WHERE id=$1`, doc)
	classification := f.text(`SELECT classification_id::text FROM documents WHERE id=$1`, doc)
	var wg sync.WaitGroup
	for i := range 8 {
		peer := 100000 * (i + 1)
		c := &sweepClient{handler: a.handler, peer: &peer, cookie: a.cookie, csrf: a.csrf}
		wg.Go(func() {
			c.do(http.MethodPost, "/documents/library", url.Values{"title": {"Many"}, "category_id": {category}, "classification_id": {classification}}, nil)
			c.upload(t, path+"/versions", "many.txt", "x", "many")
		})
	}
	wg.Wait()
	require.Equal(t, "8 8", f.text(`SELECT COUNT(*)||' '||COUNT(DISTINCT document_number) FROM documents WHERE company_id=$1 AND title='Many'`, company))
	require.Equal(t, "10 10", f.text(`SELECT COUNT(*)||' '||MAX(version_number) FROM document_versions WHERE document_id=$1`, doc))
}

// TestTheCertifiedProfileKeepsItsDocuments: v0.10-core stores access entries without
// enforcing them, as its certification describes, and serves none of the additions.
func TestTheCertifiedProfileKeepsItsDocuments(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	owner := f.user("owner", company, append([]string{"documents.admin"}, writer...)...)
	f.user("reader", company, "documents.view")
	l := library{f, company}
	c := f.signIn("owner")
	doc := l.document(c, "Plan", 0)
	page := fmt.Sprintf("/documents/library/%d", doc)
	_, body := c.tell(page+"/acl", url.Values{"principal_type": {"USER"}, "principal_id": {fmt.Sprint(owner)}, "permission": {"READ"}, "effect": {"ALLOW"}})
	require.Contains(t, body, "stored but not enforced")
	require.NotContains(t, body, "/documents/control")
	reader := f.signIn("reader")
	require.Equal(t, http.StatusOK, reader.do(http.MethodGet, page, nil, nil).Code)
	require.Contains(t, reader.do(http.MethodGet, "/documents/library", nil, nil).Body.String(), page)
	require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, fmt.Sprintf("/documents/control/%d/archive", doc), nil, nil).Code)
}

// TestTheListAgreesWithThePages: one function answers for a document, another for all
// of a company, and both mean the same.
func TestTheListAgreesWithThePages(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	users := []int64{f.user("u0", company), f.user("u1", company), f.user("u2", company)}
	roles := []int64{f.role("r0"), f.role("r1")}
	f.works(users[1], company, roles[0])
	f.works(users[2], company, roles[0])
	f.works(users[2], company, roles[1])
	f.exec(`INSERT INTO document_classifications(company_id,code,name,created_by) SELECT $1,'K'||g,'K',$2 FROM generate_series(1,8) g`, company, users[0])
	f.exec(`INSERT INTO documents(company_id,classification_id,document_number,title,owner_id,created_by,updated_by)
		SELECT $1,k.id,k.code||'-'||g,'x',(ARRAY[$2::bigint,$3::bigint,$4::bigint])[g%3+1],$2,$2 FROM document_classifications k,generate_series(1,40) g WHERE k.company_id=$1`, company, users[0], users[1], users[2])
	f.exec(`SELECT setseed(0.42)`)
	entries := func(target, from string, share float64) {
		f.exec(`INSERT INTO document_acls(company_id,`+target+`,principal_type,principal_id,permission,effect,granted_by,expires_at)
			SELECT $1,x.id,CASE WHEN p.r<3 THEN 'USER' ELSE 'ROLE' END,(ARRAY[$2::bigint,$3::bigint,$4::bigint,$5::bigint,$6::bigint])[p.r+1],w,CASE WHEN random()<0.3 THEN 'DENY' ELSE 'ALLOW' END,$2,CASE WHEN random()<0.3 THEN NOW()-INTERVAL '1 day' END
			FROM `+from+` x,(SELECT generate_series(0,4) r) p,UNNEST(ARRAY['READ','WRITE','SIGN','ADMIN','OLD']) w WHERE x.company_id=$1 AND random()<$7`,
			company, users[0], users[1], users[2], roles[0], roles[1], share)
	}
	entries("document_id", "documents", 0.03)
	entries("classification_id", "document_classifications", 0.02)
	for _, inCompany := range []bool{false, true} {
		for _, user := range users {
			require.Equal(t, "320 0", f.text(`SELECT COUNT(*)||' '||COUNT(*) FILTER (WHERE document_may(d.id,$2,'READ',$3)=(d.id IN (SELECT documents_hidden($1,$2,$3)))) FROM documents d WHERE company_id=$1`, company, user, inCompany))
			hidden := f.id(`SELECT COUNT(*) FROM documents_hidden($1,$2,$3)`, company, user, inCompany)
			require.Greater(t, hidden, int64(20))
			require.Less(t, hidden, int64(300))
		}
	}
}

// TestSigningAndRejectingAtOnce: a version that has been rejected is not signed.
func TestSigningAndRejectingAtOnce(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	f.user("author", company, append([]string{"documents.admin"}, writer...)...)
	l := library{f, company}
	a := f.signIn("author")
	doc := l.document(a, "Policy", 0)
	for i := range 8 {
		f.user(fmt.Sprint("signer", i), company, writer...)
		f.user(fmt.Sprint("judge", i), company, writer...)
		signer, judge := f.signIn(fmt.Sprint("signer", i)), f.signIn(fmt.Sprint("judge", i))
		version := l.version(a, doc)
		at := func(action string) string {
			return fmt.Sprintf("/documents/library/%d/versions/%d/%s", doc, version, action)
		}
		a.do(http.MethodPost, at("submit-review"), nil, nil)
		signer.do(http.MethodPost, at("challenge"), nil, nil)
		challenge := f.text(`SELECT challenge_id::text FROM document_signature_challenges WHERE document_version_id=$1`, version)
		step := f.text(`SELECT id::text FROM document_review_steps WHERE document_version_id=$1`, version)
		peers := [2]int{200000 + 1000*i, 400000 + 1000*i}
		signer.peer, judge.peer = &peers[0], &peers[1]
		var wg sync.WaitGroup
		wg.Go(func() {
			signer.do(http.MethodPost, at("sign"), url.Values{"challenge_id": {challenge}, "meaning": {"Read"}, "credential": {suitePassword}}, nil)
		})
		wg.Go(func() {
			judge.do(http.MethodPost, at("review"), url.Values{"step_id": {step}, "decision": {"REJECTED"}}, nil)
		})
		wg.Wait()
		require.Equal(t, "REJECTED", f.text(`SELECT status FROM document_versions WHERE id=$1`, version))
	}
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM document_signatures g JOIN document_review_steps s ON s.document_version_id=g.document_version_id JOIN document_review_decisions q ON q.review_step_id=s.id
		WHERE g.company_id=$1 AND g.signed_at>q.decided_at AND g.xmin::text::bigint>q.xmin::text::bigint`, company))
}

// TestAPortalUploadIsADocumentOrNothing: a file that the classification refuses leaves
// no empty document, and numbers that are taken are passed over.
func TestAPortalUploadIsADocumentOrNothing(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, customer, _ := f.company("A")
	user := f.user("buyer", company)
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, company, user, customer)
	c := f.signIn("buyer")
	send := func(name string) int {
		return c.upload(t, "/portal/customer/documents", name, "content", "order").Code
	}
	stored := func() string {
		return f.text(`SELECT COUNT(DISTINCT d.id)||' '||COUNT(v.id) FROM documents d LEFT JOIN document_versions v ON v.document_id=d.id WHERE d.company_id=$1`, company)
	}
	require.Equal(t, http.StatusOK, send("order.pdf"))
	require.Equal(t, "1 1", stored())
	f.exec(`UPDATE document_classifications SET allowed_extensions=ARRAY['pdf'] WHERE company_id=$1`, company)
	require.Equal(t, http.StatusOK, send("order.pdf"))
	require.Equal(t, http.StatusUnprocessableEntity, send("order.exe"))
	require.Equal(t, "2 2", stored())
	f.exec(`UPDATE document_numbering_rules SET sequence_current=1 WHERE company_id=$1`, company)
	require.Equal(t, http.StatusOK, send("order.pdf"))
	require.Equal(t, "3 3", stored())
	// An import has taken a long row of numbers.
	f.exec(`INSERT INTO documents(company_id,classification_id,document_number,title,owner_id,created_by,updated_by)
		SELECT d.company_id,d.classification_id,REPLACE(d.document_number,'0001',LPAD(g::text,4,'0')),'imported',d.owner_id,d.created_by,d.updated_by FROM documents d,generate_series(4,2500) g
		WHERE d.id=(SELECT MIN(id) FROM documents WHERE company_id=$1)`, company)
	f.exec(`UPDATE document_numbering_rules SET sequence_current=1 WHERE company_id=$1`, company)
	require.Equal(t, http.StatusOK, send("order.pdf"))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM documents WHERE company_id=$1 AND document_number LIKE '%2501%'`, company))
	require.EqualValues(t, 2502, f.id(`SELECT sequence_current FROM document_numbering_rules WHERE company_id=$1`, company))
}

// TestABranchIsRefusedButNotLetIn: an entry about a role lets in who has it in the
// whole company, and keeps out also who has it in one branch.
func TestABranchIsRefusedButNotLetIn(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, _, _ := f.company("A")
	branch := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'B') RETURNING id`, company, "B"+f.suffix)
	owner := f.user("owner", company, writer...)
	hired := f.user("hired", company, writer...)
	contractors := f.role("contractors")
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id) VALUES($1,$2,$3,$4)`, company, hired, contractors, branch)
	l := library{f, company}
	doc := l.document(f.signIn("owner"), "Prices", 0)
	c := f.signIn("hired")
	code := func(effect string) int {
		f.exec(`DELETE FROM document_acls WHERE document_id=$1`, doc)
		f.exec(`INSERT INTO document_acls(company_id,document_id,principal_type,principal_id,permission,effect,granted_by) VALUES($1,$2,'ROLE',$3,'READ',$4,$5)`, company, doc, contractors, effect, owner)
		return c.do(http.MethodGet, fmt.Sprintf("/documents/library/%d", doc), nil, nil).Code
	}
	require.Equal(t, http.StatusNotFound, code("DENY"))
	require.Equal(t, http.StatusNotFound, code("ALLOW"))
}

// TestPublishingTwoVersionsAtOnce: the newer one is in force, whoever comes first, and
// a signature meanwhile neither fails nor stops it.
func TestPublishingTwoVersionsAtOnce(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	f.user("author", company, append([]string{"documents.admin"}, writer...)...)
	f.user("signer", company, writer...)
	l := library{f, company}
	a, signer := f.signIn("author"), f.signIn("signer")
	doc := l.document(a, "Handbook", 0)
	for i := range 15 {
		first, second := l.version(a, doc), l.version(a, doc)
		f.exec(`UPDATE document_versions SET status='APPROVED' WHERE id=ANY($1)`, []int64{first, second})
		signer.do(http.MethodPost, fmt.Sprintf("/documents/library/%d/versions/%d/challenge", doc, first), nil, nil)
		challenge := f.text(`SELECT challenge_id::text FROM document_signature_challenges WHERE document_version_id=$1`, first)
		peer := 600000 + i
		signer.peer = &peer
		var wg sync.WaitGroup
		for _, v := range []int64{first, second} {
			wg.Go(func() {
				a.do(http.MethodPost, fmt.Sprintf("/documents/control/%d/versions/%d/publish", doc, v), nil, nil)
			})
		}
		wg.Go(func() {
			signer.do(http.MethodPost, fmt.Sprintf("/documents/library/%d/versions/%d/sign", doc, first), url.Values{"challenge_id": {challenge}, "meaning": {"Read"}, "credential": {suitePassword}}, nil)
		})
		wg.Wait()
		require.Equal(t, fmt.Sprint(second), f.text(`SELECT current_version_id::text FROM documents WHERE id=$1`, doc))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM document_versions WHERE document_id=$1 AND status='PUBLISHED'`, doc))
	}
	require.EqualValues(t, 0, f.id(`SELECT deadlocks FROM pg_stat_database WHERE datname=current_database()`))
}

type wordsOfSuite struct{}

func (wordsOfSuite) Extract(context.Context, string, io.Reader) (string, error) { return "words", nil }

// TestATaskReadsADocumentOfItsCompany: the task names the company with the job, and one that an
// earlier release has queued without it still finds its way.
func TestATaskReadsADocumentOfItsCompany(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("writer", company, writer...)
	l := library{f, company}
	c := f.signIn("writer")
	service := documents.NewService(documents.NewRepository(f.pool), &watchedStore{})
	service.WithOCRExtractor(wordsOfSuite{})
	job := func(title string) int64 {
		version := l.version(c, l.document(c, title, 0))
		return f.id(`INSERT INTO doc_ocr_jobs(company_id,document_version_id,blob_id,status) SELECT company_id,id,blob_id,'PENDING' FROM document_versions WHERE id=$1 RETURNING id`, version)
	}
	for _, tt := range []struct {
		name string
		task func(job int64) *asynq.Task
		want string
	}{
		{"of its company", func(job int64) *asynq.Task { return ocrTask(t, company, job) }, "COMPLETED"},
		{"without a company", func(job int64) *asynq.Task {
			return asynq.NewTask(jobs.TaskDocumentOCR, fmt.Appendf(nil, `{"job_id":%d}`, job))
		}, "COMPLETED"},
		{"of another company", func(job int64) *asynq.Task { return ocrTask(t, other, job) }, "PENDING"},
	} {
		id := job(tt.name)
		err := jobs.HandleDocumentOCR(service)(t.Context(), tt.task(id))
		require.Equal(t, tt.want != "COMPLETED", err != nil, "%s: %v", tt.name, err)
		require.Equal(t, tt.want, f.text(`SELECT status FROM doc_ocr_jobs WHERE id=$1`, id), tt.name)
	}

	// A version that is read a second time is found once, by its new words.
	id := job("twice")
	version := f.id(`SELECT document_version_id FROM doc_ocr_jobs WHERE id=$1`, id)
	repository := documents.NewRepository(f.pool)
	document := f.id(`SELECT document_id FROM document_versions WHERE id=$1`, version)
	for _, words := range []string{"first", "second"} {
		_, err := repository.IndexDocumentSearch(t.Context(), document, version, "twice", words, "")
		require.NoError(t, err)
	}
	require.Equal(t, "1 second", f.text(`SELECT COUNT(*)||' '||MAX(content) FROM doc_search_indices WHERE document_version_id=$1`, version))
}

func ocrTask(t *testing.T, company, job int64) *asynq.Task {
	t.Helper()
	task, err := jobs.NewDocumentOCRTask(company, job)
	require.NoError(t, err)
	return task
}
