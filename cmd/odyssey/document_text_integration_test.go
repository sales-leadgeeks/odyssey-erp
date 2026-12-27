//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/documents/recognition"
	"github.com/odyssey-erp/odyssey-erp/internal/storage"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// extractor stands in for the engine.
type extractor func(ctx context.Context) (documents.Text, error)

func (e extractor) Extract(ctx context.Context, _ string, _ io.Reader) (documents.Text, error) {
	return e(ctx)
}

const contractText = "PERJANJIAN SEWA GUDANG\nPara pihak menyetujui pembayaran setiap bulan.\nThe tenant returns the warehouse in good condition.\nNomor 0815/SG/2026"

// texts are the documents of a company with a worker that reads them.
type texts struct {
	library
	worker  *documents.Service
	writer  *sweepClient
	picture string
}

func newTexts(t *testing.T) *texts {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	f.user("writer", company, writer...)
	picture, err := os.ReadFile("../../internal/documents/recognition/testdata/contract.png")
	require.NoError(t, err)
	x := &texts{library: library{f, company}, writer: f.signIn("writer"), picture: string(picture)}
	x.worker = documents.NewService(documents.NewRepository(f.pool), storage.NewLocalStorage(os.Getenv("DOCUMENT_STORAGE_DIR"))).KeepRetention(f.user("system", company), true)
	client := asynq.NewClient(asynq.RedisClientOpt{Addr: f.redis})
	t.Cleanup(func() { _ = client.Close() })
	x.worker.ReadTexts(jobs.DocumentTextQueue(client))
	return x
}

// engine is Tesseract where it is installed, and otherwise a stand-in that reads the same.
func (x *texts) engine() documents.OCRExtractor {
	engine := recognition.New(x.t.Context(), recognition.Options{Languages: "ind+eng", Timeout: time.Minute, MaxPages: 10, MaxBytes: 5 << 20, MemoryMB: 1024, AtOnce: 1, Dir: x.t.TempDir()})
	if missing := engine.Missing(); len(missing) > 0 {
		x.t.Logf("with a stand-in, as these are not installed: %v", missing)
		return extractor(func(context.Context) (documents.Text, error) {
			return documents.Text{Pages: []string{contractText}, Recognized: true}, nil
		})
	}
	return engine
}

// queued are the tasks that wait for the worker.
func (x *texts) queued() []*asynq.TaskInfo {
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: x.redis})
	defer func() { _ = inspector.Close() }()
	tasks, err := inspector.ListPendingTasks(jobs.QueueDocumentText)
	if err != nil && !errors.Is(err, asynq.ErrQueueNotFound) {
		require.NoError(x.t, err)
	}
	return tasks
}

// work does what the worker does with the task of a job.
func (x *texts) work(job int64) error {
	return jobs.HandleDocumentOCR(x.worker)(x.t.Context(), ocrTask(x.t, x.company, job))
}

// upload adds a version and returns it with the job that reads it.
func (x *texts) upload(document int64, name, content string) (version, job int64) {
	x.t.Helper()
	require.Equal(x.t, http.StatusSeeOther, x.writer.upload(x.t, fmt.Sprintf("/documents/library/%d/versions", document), name, content, "scan").Code)
	version = x.id(`SELECT MAX(id) FROM document_versions WHERE document_id=$1`, document)
	return version, x.id(`SELECT COALESCE(MAX(id),0) FROM doc_ocr_jobs WHERE document_version_id=$1`, version)
}

func (x *texts) job(id int64) string {
	return x.text(`SELECT CONCAT_WS(' ',status,NULLIF(problem,''),attempts) FROM doc_ocr_jobs WHERE id=$1`, id)
}

func page(c *sweepClient, path string) string {
	return c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}}).Body.String()
}

// again asks for a version to be read, as the button does.
func again(c *sweepClient, path string) string {
	c.quiet()
	w := c.do(http.MethodPost, path, nil, http.Header{"Accept": {"text/html"}})
	return page(c, w.Header().Get("Location"))
}

// TestAScanIsReadAndFound goes from the upload of a picture to the search, and to those who may not find it.
func TestAScanIsReadAndFound(t *testing.T) {
	x := newTexts(t)
	x.worker.WithOCRExtractor(x.engine())
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)

	other, customer, _ := x.httpSuite.company("B")
	friend := x.user("friend", x.company, "documents.view")
	x.user("stranger", x.company, "documents.view")
	x.user("away", other, writer...)
	x.user("nobody", x.company, "sales.order.view")
	guest := x.user("guest", other)
	x.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, other, guest, customer)
	people := map[string]*sweepClient{"writer": x.writer}
	for _, name := range []string{"friend", "stranger", "away", "nobody", "guest"} {
		people[name] = x.signIn(name)
	}

	doc := x.document(x.writer, "Berkas lama", 0)
	version, job := x.upload(doc, "scan.png", x.picture)
	detail, versions := fmt.Sprintf("/documents/library/%d", doc), fmt.Sprintf("/documents/library/%d/versions", doc)
	text := fmt.Sprintf("%s/%d/ocr", versions, version)
	require.Equal(t, "PENDING 0", x.job(job))
	for _, path := range []string{detail, versions} {
		require.Contains(t, page(x.writer, path), "Waiting to be read")
	}
	require.NotContains(t, page(x.writer, versions), "Read the text", "it is on its way")
	tasks := x.queued()
	require.Len(t, tasks, 1)
	require.JSONEq(t, fmt.Sprintf(`{"company_id":%d,"job_id":%d}`, x.company, job), string(tasks[0].Payload))
	require.NoError(t, jobs.HandleDocumentOCR(x.worker)(t.Context(), asynq.NewTask(tasks[0].Type, tasks[0].Payload)))
	require.Equal(t, "COMPLETED 1", x.job(job))

	body := page(x.writer, versions)
	require.Contains(t, body, "Recognised from pictures")
	require.Contains(t, body, text+`"`)
	require.Contains(t, page(x.writer, detail), text+`"`)
	body = page(x.writer, text+"?q=gudang")
	require.Contains(t, body, "PERJANJIAN SEWA <mark>GUDANG</mark>")
	require.Contains(t, body, "can have mistakes")
	require.EqualValues(t, 1, x.id(`SELECT COUNT(*) FROM document_access_events WHERE document_version_id=$1 AND action='PREVIEW'`, version), "that it was read is on record")

	// Found by other forms of the words, in both languages, with the place; not by what is not in it.
	found := func(who, search string) bool {
		t.Helper()
		body := page(people[who], "/documents/library?q="+url.QueryEscape(search))
		listed := strings.Contains(body, detail+`"`)
		require.Equal(t, listed, strings.Contains(body, text+"?q="), "%s: %s", who, search)
		require.Equal(t, listed, strings.Contains(body, "<mark>"), "%s: %s", who, search)
		var answer []struct{ ID int64 }
		require.NoError(t, json.Unmarshal(people[who].do(http.MethodGet, "/documents/search?q="+url.QueryEscape(search), nil, nil).Body.Bytes(), &answer))
		require.Equal(t, listed, len(answer) == 1 && answer[0].ID == doc, "%s: %s", who, search)
		return listed
	}
	for _, search := range []string{"gudang", "sewa setuju", "bayar bulanan", "returning warehouses", `"good condition"`, "0815/SG/2026"} {
		require.True(t, found("writer", search), search)
	}
	for _, search := range []string{"kapal", "gudang kapal", `"condition good"`, "gudang -sewa", "<script>", "'"} {
		require.False(t, found("writer", search), search)
	}
	require.Contains(t, page(x.writer, "/documents/search?q=gudang"), "page 1")
	require.Contains(t, page(x.writer, "/documents/library?q=Berkas+lama"), detail+`"`, "the title counts as before")

	// Somebody of another company, without the permission, or from the portal sees nothing of it.
	require.True(t, found("stranger", "gudang"))
	require.False(t, found("away", "gudang"))
	for name, code := range map[string]int{"nobody": http.StatusForbidden, "guest": http.StatusNotFound} {
		for path, code := range map[string]int{"/documents/library?q=gudang": http.StatusForbidden, "/documents/search?q=gudang": http.StatusForbidden, text: code} {
			w := people[name].do(http.MethodGet, path, nil, nil)
			require.Equal(t, code, w.Code, "%s %s", name, path)
			require.NotContains(t, strings.ToLower(w.Body.String()), "perjanjian")
		}
	}
	require.Equal(t, http.StatusNotFound, people["away"].do(http.MethodGet, text, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, people["away"].do(http.MethodPost, text, nil, nil).Code)
	require.Equal(t, http.StatusForbidden, people["friend"].do(http.MethodPost, text, nil, nil).Code, "who may only look does not start anything")
	otherDocument := x.document(x.writer, "Lain", 0)
	require.Equal(t, http.StatusNotFound, x.writer.do(http.MethodGet, fmt.Sprintf("/documents/library/%d/versions/%d/ocr", otherDocument, version), nil, nil).Code)
	// Once the document, or its classification, is for some people only, the others do not find it any more.
	for _, column := range []string{"document_id", "classification_id"} {
		x.exec(`INSERT INTO document_acls(company_id,`+column+`,principal_type,principal_id,permission,granted_by) SELECT company_id,`+strings.Replace(column, "document_id", "id", 1)+`,'USER',$2,'READ',$2 FROM documents WHERE id=$1`, doc, friend)
		require.True(t, found("friend", "gudang"), column)
		require.True(t, found("writer", "gudang"), "the owner")
		require.False(t, found("stranger", "gudang"), column)
		require.Equal(t, http.StatusNotFound, people["stranger"].do(http.MethodGet, text, nil, nil).Code, column)
		x.exec(`DELETE FROM document_acls WHERE company_id=$1`, x.company)
	}

	// A newer version is current: the place is there, if it has the words, and otherwise in the older one.
	second, job := x.upload(doc, "new.txt", "Perjanjian a < b & c <baru>: gudang di Cikarang")
	require.NoError(t, x.work(job))
	require.Equal(t, "COMPLETED 1", x.job(job))
	body = page(x.writer, "/documents/library?q=gudang")
	require.Contains(t, body, fmt.Sprintf("%s/%d/ocr?q=gudang", versions, second))
	require.Contains(t, body, "a &lt; b &amp; c")
	require.Contains(t, page(x.writer, fmt.Sprintf("%s/%d/ocr?q=gudang", versions, second)), "a &lt; b &amp; c &lt;baru&gt;: <mark>gudang</mark> di Cikarang", "nothing is left out")
	require.Contains(t, page(x.writer, "/documents/library?q=sewa"), text+"?q=sewa")
	require.Contains(t, page(x.writer, versions), "From the file itself")

	// What is in a document is in the document, and nowhere else.
	require.NotContains(t, strings.ToLower(log.String()), "gudang")
	require.Zero(t, x.id(`SELECT (SELECT COUNT(*) FROM audit_logs a WHERE a::text ILIKE '%gudang%')+(SELECT COUNT(*) FROM notifications n WHERE n::text ILIKE '%gudang%')+(SELECT COUNT(*) FROM doc_ocr_jobs j WHERE j::text ILIKE '%gudang%')`))
}

// TestReadingsThatFail: the page says why, offers to try again where that can help, and nobody waits for what does not come.
func TestReadingsThatFail(t *testing.T) {
	x := newTexts(t)
	doc := x.document(x.writer, "Scan", 0)
	versions := fmt.Sprintf("/documents/library/%d/versions", doc)
	answer, failure, calls := documents.Text{}, error(nil), 0
	x.worker.WithOCRExtractor(extractor(func(context.Context) (documents.Text, error) { calls++; return answer, failure }))
	for _, tt := range []struct {
		problem documents.TextProblem
		says    string
		again   bool
	}{
		{documents.ErrNoEngine, "Text recognition is not installed on this server", true},
		{documents.ErrNoText, "No text can be read from this type of file", false},
		{documents.ErrTextLocked, "protected by a password", true},
		{documents.ErrTextBroken, "This file is damaged", true},
		{documents.ErrTextTooLarge, "too large to be read", true},
		{documents.ErrTextTooSlow, "Reading it took too long", true},
	} {
		version, job := x.upload(doc, "scan.png", x.picture)
		failure = tt.problem
		require.NoError(t, x.work(job), "the task is done; to try again is for people")
		require.Equal(t, "FAILED "+string(tt.problem)+" 1", x.job(job))
		body := page(x.writer, versions)
		require.Contains(t, body, tt.says)
		require.Equal(t, tt.again, strings.Contains(body, fmt.Sprintf(`action="%s/%d/ocr"`, versions, version)), tt.says)
		require.Zero(t, x.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, version))
		calls = 0
		require.NoError(t, x.work(job))
		require.Zero(t, calls, "what is finished is not done again by itself")
	}
	version, first := x.upload(doc, "scan.png", x.picture)
	path := fmt.Sprintf("%s/%d/ocr", versions, version)
	require.NoError(t, x.work(first))
	require.Contains(t, again(x.writer, path), "The file will be read")
	second := x.id(`SELECT MAX(id) FROM doc_ocr_jobs WHERE document_version_id=$1`, version)
	require.Greater(t, second, first)
	require.Contains(t, page(x.writer, versions), "Waiting to be read")
	answer, failure = documents.Text{Pages: []string{" ", "the second\x00 page \x02"}, Recognized: true, LeftOut: 3}, nil
	require.NoError(t, x.work(second))
	require.Equal(t, "2 the second page", x.text(`SELECT page||' '||content FROM doc_search_indices WHERE document_version_id=$1`, version))
	require.Contains(t, page(x.writer, versions), "3 pages not read")
	require.Contains(t, page(x.writer, path), "Page 2")
	empty, job := x.upload(doc, "white.png", x.picture)
	answer = documents.Text{Pages: []string{"\n"}, Recognized: true}
	require.NoError(t, x.work(job))
	require.Contains(t, page(x.writer, versions), "Has no text")
	require.Contains(t, page(x.writer, fmt.Sprintf("%s/%d/ocr", versions, empty)), "Has no text")

	// Something else than the file is wrong: it is tried again by itself, and only then given up.
	_, job = x.upload(doc, "scan.png", x.picture)
	failure = errors.New("the disk is full")
	require.ErrorIs(t, x.worker.ProcessOCRJob(t.Context(), x.company, job, false), failure)
	require.Equal(t, "PENDING 1", x.job(job))
	require.ErrorIs(t, x.worker.ProcessOCRJob(t.Context(), x.company, job, true), failure)
	require.Equal(t, "FAILED FAILED 2", x.job(job))
	body := page(x.writer, versions)
	require.Contains(t, body, "This file could not be read now")
	require.NotContains(t, body, "the disk is full")
	failure = nil
	_, job = x.upload(doc, "scan.png", x.picture)
	x.exec(`UPDATE storage_blobs SET storage_key=storage_key||'-lost' WHERE id=(SELECT blob_id FROM doc_ocr_jobs WHERE id=$1)`, job)
	require.NoError(t, x.work(job))
	require.Equal(t, "FAILED NO_FILE 1", x.job(job))
}

// TestWhatReadingsKeepAndSay: a text that nobody could store is refused at once, what was read in part can be read again,
// and an error that comes back is not taken for a file that stops the worker.
func TestWhatReadingsKeepAndSay(t *testing.T) {
	x := newTexts(t)
	doc := x.document(x.writer, "Scan", 0)
	versions := fmt.Sprintf("/documents/library/%d/versions", doc)
	answer, failure := documents.Text{}, error(nil)
	x.worker.WithOCRExtractor(extractor(func(context.Context) (documents.Text, error) { return answer, failure }))
	version, job := x.upload(doc, "dense.pdf", "x")
	answer = documents.Text{Pages: []string{strings.Repeat("kata ", documents.MostText/10), strings.Repeat("kata ", documents.MostText/10), "one more"}}
	require.NoError(t, x.work(job))
	require.Equal(t, "FAILED TOO_LARGE 1", x.job(job))
	require.Zero(t, x.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, version))

	// Two pages were left out, as a program was missing. It is there now, and what was read is shown until the rest is.
	version, job = x.upload(doc, "scan.pdf", "x")
	path := fmt.Sprintf("%s/%d/ocr", versions, version)
	answer = documents.Text{Pages: []string{"the first page", "", ""}, LeftOut: 2}
	require.NoError(t, x.work(job))
	require.Contains(t, page(x.writer, versions), "2 pages not read")
	require.Contains(t, page(x.writer, versions), `action="`+path+`"`)
	require.Contains(t, again(x.writer, path), "The file will be read")
	require.Contains(t, page(x.writer, versions), `href="`+path+`"`)
	answer = documents.Text{Pages: []string{"the first page", "the second", "the third"}, Recognized: true}
	require.NoError(t, x.work(x.id(`SELECT MAX(id) FROM doc_ocr_jobs WHERE document_version_id=$1`, version)))
	require.EqualValues(t, 3, x.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, version))
	require.NotContains(t, page(x.writer, versions), `action="`+path+`"`, "nothing is left")

	_, job = x.upload(doc, "scan.png", x.picture)
	failure = errors.New("no space left on device")
	for try := range 6 { // as often as the queue does it
		require.ErrorIs(t, x.worker.ProcessOCRJob(t.Context(), x.company, job, try == 5), failure)
	}
	require.Equal(t, "FAILED FAILED 6 no space left on device", x.job(job)+" "+x.text(`SELECT error_message FROM doc_ocr_jobs WHERE id=$1`, job))

	// Somebody asks again in the moment in which a reading ends: it has ended, and nothing was disposed of.
	version, _ = x.upload(doc, "scan.png", x.picture)
	service := documents.NewService(documents.NewRepository(x.pool), nil)
	service.ReadTexts(func(context.Context, int64, int64, int) error { return nil })
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				_, _ = x.pool.Exec(context.Background(), `UPDATE doc_ocr_jobs SET status='COMPLETED' WHERE document_version_id=$1 AND status='PENDING'`, version)
			}
		}
	})
	for range 500 {
		if _, err := service.InitiateOCRJob(t.Context(), x.company, version, x.id(`SELECT id FROM users WHERE email=$1`, x.email("writer"))); err != nil {
			t.Errorf("asked in that moment: %v", err)
			break
		}
	}
	close(done)
	wg.Wait()
}

// TestALongSearchCostsNobodyTheirTime: a pasted text is not searched for, and the page says so. What may be searched for is
// found quickly, also on pages that are made of its words.
func TestALongSearchCostsNobodyTheirTime(t *testing.T) {
	x := newTexts(t)
	x.user("reader", x.company, "documents.view")
	reader := x.signIn("reader")
	first := x.document(x.writer, "Text 1", 0)
	version := x.version(x.writer, first)
	x.exec(`INSERT INTO documents(company_id,classification_id,category_id,document_number,title,owner_id,created_by,updated_by) SELECT company_id,classification_id,category_id,document_number||'-'||g,'Text '||g,owner_id,created_by,updated_by FROM documents,generate_series(2,50) g WHERE id=$1`, first)
	x.exec(`INSERT INTO document_versions(company_id,document_id,version_number,classification_id,blob_id,created_by) SELECT d.company_id,d.id,1,d.classification_id,v.blob_id,d.created_by FROM documents d,document_versions v WHERE v.id=$1 AND d.company_id=$2 AND d.id<>v.document_id`, version, x.company)
	// Three hundred and fifty different words on the page of each, and one page that is made of a few.
	words := x.text(`SELECT STRING_AGG(TRANSLATE(MD5(g::text),'0123456789','ghijklmnop'),' ' ORDER BY g) FROM generate_series(1,350) g`)
	x.exec(`INSERT INTO doc_search_indices(document_id,document_version_id,title,content) SELECT document_id,id,'x',$2::text||' '||id FROM document_versions WHERE company_id=$1`, x.company, words)
	x.exec(`UPDATE doc_search_indices SET content=REPEAT('bapak gudang sewa bulan ',8300)||' kapal '||content WHERE document_version_id=$1`, version)
	within := func(limit time.Duration, path string) string {
		t.Helper()
		begun := time.Now()
		w := reader.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}})
		require.Equal(t, http.StatusOK, w.Code)
		require.Less(t, time.Since(begun), limit, path[:min(len(path), 80)])
		return w.Body.String()
	}
	pasted := url.QueryEscape(strings.Join(strings.Fields(words)[:300], " "))
	const says = "Search for at most 20 words and 200 letters at once"
	body := within(2*time.Second, "/documents/library?q="+pasted)
	require.Contains(t, body, says)
	require.NotContains(t, body, "Text 7<")
	require.Equal(t, http.StatusBadRequest, reader.do(http.MethodGet, "/documents/search?q="+pasted, nil, nil).Code)
	text := fmt.Sprintf("/documents/library/%d/versions/%d/ocr", first, version)
	body = within(4*time.Second, text+"?q="+pasted)
	require.Contains(t, body, says)
	require.Contains(t, body, "bapak gudang sewa bulan")
	require.NotContains(t, body, "<mark>")

	body = within(4*time.Second, "/documents/library?q="+url.QueryEscape(strings.Join(strings.Fields(words)[:6], " ")))
	require.Equal(t, 50, strings.Count(body, "document-found"))
	require.Contains(t, body, "<mark>")
	require.NotContains(t, body, says)
	body = within(4*time.Second, "/documents/library?q=bapak+gudang+sewa+bulan+kapal")
	require.Contains(t, body, "<mark>gudang</mark>")
	within(4*time.Second, text+"?q=bapak+gudang+sewa+bulan+kapal")

	// Twenty words that say nothing in English, on a hundred pages that are made of them. What is left of the search is that
	// all of them stand on the page.
	const empty = "the of and to in is it that for on with as at by this be are from an was" // "or" would be an operator
	x.exec(`INSERT INTO doc_search_indices(document_id,document_version_id,title,content,page) SELECT $1,$2,'x',REPEAT($3::text||' ',260),g FROM generate_series(2,101) g`, first, version, empty)
	body = within(4*time.Second, "/documents/library?q="+url.QueryEscape(empty))
	require.Contains(t, body, "document-found")
	require.NotContains(t, body, "takes too long")

	// Whatever else the database is slow with, it stops after five seconds.
	release := x.hold(`LOCK TABLE doc_search_indices IN ACCESS EXCLUSIVE MODE`)
	var wg sync.WaitGroup
	answers := map[string]*httptest.ResponseRecorder{"/documents/library?q=gudang": nil, "/documents/search?q=gudang": nil}
	var mu sync.Mutex
	for path := range answers {
		wg.Go(func() {
			w := x.signIn("reader").do(http.MethodGet, path, nil, http.Header{"Accept": {map[bool]string{true: "text/html", false: "application/json"}[strings.Contains(path, "library")]}})
			mu.Lock()
			defer mu.Unlock()
			answers[path] = w
		})
	}
	wg.Wait()
	release()
	require.Equal(t, http.StatusOK, answers["/documents/library?q=gudang"].Code)
	require.Equal(t, http.StatusBadRequest, answers["/documents/search?q=gudang"].Code)
	for _, w := range answers {
		require.Contains(t, w.Body.String(), "use fewer or other words")
	}
}

// TestAFileIsReadOnce, however many ask for it at the same time.
func TestAFileIsReadOnce(t *testing.T) {
	x := newTexts(t)
	doc := x.document(x.writer, "Scan", 0)
	version, job := x.upload(doc, "scan.png", x.picture)
	path := fmt.Sprintf("/documents/library/%d/versions/%d/ocr", doc, version)
	var calls atomic.Int32
	reading := make(chan struct{})
	x.worker.WithOCRExtractor(extractor(func(context.Context) (documents.Text, error) {
		calls.Add(1)
		<-reading
		return documents.Text{Pages: []string{"once"}}, nil
	}))
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := x.work(job); err != nil {
			t.Error(err)
		}
	})
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 10*time.Second, 5*time.Millisecond)
	require.NoError(t, x.work(job), "a second worker leaves it to the first")
	require.Contains(t, page(x.writer, fmt.Sprintf("/documents/library/%d/versions", doc)), "Being read")
	x.atOnce("writer", path, nil) // and two who press a button get that one
	require.EqualValues(t, 1, x.id(`SELECT COUNT(*) FROM doc_ocr_jobs WHERE document_version_id=$1`, version))
	close(reading)
	wg.Wait()
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, "COMPLETED 1", x.job(job))
	x.exec(`UPDATE doc_ocr_jobs SET status='FAILED' WHERE id=$1`, job)
	x.atOnce("writer", path, nil)
	require.EqualValues(t, 2, x.id(`SELECT COUNT(*) FROM doc_ocr_jobs WHERE document_version_id=$1`, version), "one more")

	// What was read before is replaced, all of its pages.
	x.exec(`INSERT INTO doc_search_indices(document_id,document_version_id,title,content,page) VALUES($1,$2,'Scan','a page that is not there any more',2)`, doc, version)
	x.worker.WithOCRExtractor(extractor(func(context.Context) (documents.Text, error) {
		return documents.Text{Pages: []string{"other words"}}, nil
	}))
	require.NoError(t, x.work(x.id(`SELECT MAX(id) FROM doc_ocr_jobs WHERE document_version_id=$1`, version)))
	require.Equal(t, "other words", x.text(`SELECT STRING_AGG(content,', ') FROM doc_search_indices WHERE document_version_id=$1`, version))
}

// TestAWorkerThatStopsInTheMiddle: the next one takes the file over, also when the queue has forgotten it. One that stops
// the worker each time is given up.
func TestAWorkerThatStopsInTheMiddle(t *testing.T) {
	x := newTexts(t)
	doc := x.document(x.writer, "Scan", 0)
	_, job := x.upload(doc, "scan.png", x.picture)
	stopping, stop := context.WithCancel(t.Context())
	x.worker.WithOCRExtractor(extractor(func(ctx context.Context) (documents.Text, error) { stop(); return documents.Text{}, ctx.Err() }))
	require.ErrorIs(t, x.worker.ProcessOCRJob(stopping, x.company, job, true), context.Canceled)
	require.Equal(t, "PENDING 1", x.job(job), "it was asked to stop, which is not the fault of the file")

	// Killed: nobody has written down that it ended. The lock went with its connection.
	x.exec(`UPDATE doc_ocr_jobs SET status='PROCESSING' WHERE id=$1`, job)
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: x.redis})
	defer func() { _ = inspector.Close() }()
	sweep := func() []*asynq.TaskInfo {
		t.Helper()
		_, err := inspector.DeleteAllPendingTasks(jobs.QueueDocumentText)
		require.NoError(t, err)
		tidied := false
		handler := jobs.HandleDocumentTextSweep(x.worker, 5*time.Minute, func() error { tidied = true; return nil })
		require.NoError(t, handler(t.Context(), asynq.NewTask(jobs.TaskDocumentTextSweep, nil)))
		require.NoError(t, handler(t.Context(), asynq.NewTask(jobs.TaskDocumentTextSweep, nil)))
		require.True(t, tidied)
		return x.queued()
	}
	require.Empty(t, sweep(), "somebody may be reading it")
	x.exec(`UPDATE doc_ocr_jobs SET started_at=NOW()-INTERVAL '11 minutes' WHERE id=$1`, job)
	require.Len(t, sweep(), 1, "once, however often that is looked at")
	x.worker.WithOCRExtractor(extractor(func(context.Context) (documents.Text, error) {
		return documents.Text{Pages: []string{"at last"}}, nil
	}))
	require.NoError(t, x.work(job))
	require.Equal(t, "COMPLETED 2", x.job(job))
	require.Empty(t, sweep())

	_, job = x.upload(doc, "scan.png", x.picture)
	x.exec(`UPDATE doc_ocr_jobs SET status='PROCESSING',attempts=5 WHERE id=$1`, job)
	require.NoError(t, x.work(job))
	require.Equal(t, "FAILED STOPPED 6", x.job(job))

	// A queue that does not answer does not refuse an upload.
	service := documents.NewService(documents.NewRepository(x.pool), storage.NewLocalStorage(os.Getenv("DOCUMENT_STORAGE_DIR")))
	service.ReadTexts(func(context.Context, int64, int64, int) error { return errors.New("no answer") })
	version, err := service.UploadAndCreateVersion(t.Context(), strings.NewReader("x"), 1, "text/plain", documents.CreateVersionRequest{CompanyID: x.company, DocumentID: doc, ActorID: x.id(`SELECT id FROM users WHERE email=$1`, x.email("writer")), FileName: "x.txt", Description: "x"})
	require.NoError(t, err)
	require.Equal(t, "PENDING", x.text(`SELECT status FROM doc_ocr_jobs WHERE document_version_id=$1`, version.ID))
	x.exec(`UPDATE doc_ocr_jobs SET created_at=NOW()-INTERVAL '11 minutes' WHERE document_version_id=$1`, version.ID)
	require.Len(t, sweep(), 1)
}

// TestTheTextGoesWithTheFile: with its disposal, not before, and not back again by somebody who was still reading.
func TestTheTextGoesWithTheFile(t *testing.T) {
	x := newTexts(t)
	administrator := append([]string{"documents.admin"}, writer...)
	x.user("first", x.company, administrator...)
	x.user("second", x.company, administrator...)
	first, second := x.signIn("first"), x.signIn("second")
	x.worker.WithOCRExtractor(extractor(func(context.Context) (documents.Text, error) {
		return documents.Text{Pages: []string{contractText}, Recognized: true}, nil
	}))
	doc := x.document(x.writer, "Old lease", 0)
	version, job := x.upload(doc, "scan.png", x.picture)
	require.NoError(t, x.work(job))
	versions := fmt.Sprintf("/documents/library/%d/versions", doc)
	listed := func() bool { return strings.Contains(page(x.writer, "/documents/library?q=gudang"), versions) }
	require.True(t, listed())
	approve := func(version int64) {
		t.Helper()
		first.tell(fmt.Sprintf("/documents/control/%d/versions/%d/dispose", doc, version), url.Values{"reason": {"over"}, "early": {"1"}})
		_, body := second.tell(retentionPage+"/decide", url.Values{"decision": {"approve"}, "request_id": {x.text(`SELECT MAX(id)::text FROM disposition_requests WHERE document_version_id=$1`, version)}})
		require.Contains(t, body, "Disposal approved")
	}
	disposed := func(version int64) bool {
		return x.id(`SELECT COUNT(*) FROM document_versions WHERE id=$1 AND disposed_at IS NOT NULL`, version) == 1
	}

	approve(version)
	first.tell(retentionPage+"/holds", url.Values{"name": {"Audit"}, "scope": {"COMPANY"}, "reason": {"audit"}})
	require.NoError(t, x.worker.ExecuteApprovedDispositions(t.Context()))
	require.False(t, disposed(version))
	require.True(t, listed(), "a legal hold keeps the text as well")
	first.tell(fmt.Sprintf("%s/holds/%d/release", retentionPage, x.id(`SELECT id FROM legal_holds WHERE company_id=$1`, x.company)), url.Values{"reason": {"done"}})
	approve(version)
	require.NoError(t, x.worker.ExecuteApprovedDispositions(t.Context()))
	require.True(t, disposed(version))
	require.False(t, listed())
	require.Zero(t, x.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, version))
	path := fmt.Sprintf("%s/%d/ocr", versions, version)
	require.NotContains(t, page(x.writer, path), "PERJANJIAN")
	require.Contains(t, again(x.writer, path), "This version was disposed of")

	// Disposed of while the worker reads it.
	version, job = x.upload(doc, "scan.png", x.picture)
	approve(version)
	x.worker.WithOCRExtractor(extractor(func(ctx context.Context) (documents.Text, error) {
		return documents.Text{Pages: []string{contractText}}, x.worker.ExecuteApprovedDispositions(ctx)
	}))
	require.NoError(t, x.work(job))
	require.True(t, disposed(version))
	require.Equal(t, "FAILED DISPOSED 1", x.job(job))
	require.Zero(t, x.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, version))
}

// TestWithoutTextRecognition: where it is switched off the page says so and nothing waits, and the other profiles have
// nothing of it.
func TestWithoutTextRecognition(t *testing.T) {
	t.Setenv("DOCUMENT_TEXT", "false")
	x := newTexts(t)
	doc := x.document(x.writer, "Scan", 0)
	version, job := x.upload(doc, "scan.png", x.picture)
	require.Zero(t, job)
	require.Empty(t, x.queued())
	versions := fmt.Sprintf("/documents/library/%d/versions", doc)
	path := fmt.Sprintf("%s/%d/ocr", versions, version)
	body := page(x.writer, versions)
	require.Contains(t, body, "Text recognition is switched off on this server")
	require.NotContains(t, body, `action="`+path)
	require.Equal(t, http.StatusServiceUnavailable, x.writer.do(http.MethodPost, path, nil, nil).Code)

	t.Setenv("DOCUMENT_TEXT", "true")
	for _, profile := range []string{"v0.10-core", "v0.11-finance"} {
		f := newHTTPSuiteFor(t, profile)
		company, _, _ := f.company("A")
		f.user("writer", company, writer...)
		l, c := library{f, company}, f.signIn("writer")
		doc := l.document(c, "Plan", 0)
		version := l.version(c, doc)
		f.exec(`INSERT INTO doc_search_indices(document_id,document_version_id,title,content) VALUES($1,$2,'Plan','secret words')`, doc, version)
		versions := fmt.Sprintf("/documents/library/%d/versions", doc)
		require.Zero(t, f.id(`SELECT COUNT(*) FROM doc_ocr_jobs WHERE document_version_id=$1`, version), profile)
		for _, path := range []string{versions, fmt.Sprintf("/documents/library/%d", doc)} {
			body := page(c, path)
			require.NotContains(t, body, "/ocr", profile)
			require.NotContains(t, body, "Teks", profile)
		}
		require.NotContains(t, page(c, "/documents/library?q=secret"), versions, profile)
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			require.Equal(t, http.StatusNotFound, c.do(method, fmt.Sprintf("%s/%d/ocr", versions, version), nil, nil).Code, profile)
		}
	}
}
