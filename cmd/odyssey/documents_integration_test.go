//go:build integration

package main

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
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
		require.EqualValues(t, 7, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='document' AND entity_id=$1::text AND action LIKE 'documents.access_%'`, fmt.Sprint(doc)), "each change of an entry is on record")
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

	archive := fmt.Sprintf("/documents/control/%d/archive", doc)
	require.Equal(t, http.StatusForbidden, b.do(http.MethodPost, archive, url.Values{"action": {"archive"}}, nil).Code)
	a.do(http.MethodPost, archive, url.Values{"action": {"archive"}}, nil)
	require.Equal(t, "ARCHIVED", f.text(`SELECT status FROM documents WHERE id=$1`, doc))
	a.upload(t, path+"/versions", "late.txt", "x", "late")
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM document_versions WHERE document_id=$1`, doc))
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
