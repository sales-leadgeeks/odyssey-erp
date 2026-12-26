package documents

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/storage"
)

// Text is what was read from a file.
type Text struct {
	Pages      []string // one without text is empty
	Recognized bool     // at least one page was a picture
	LeftOut    int      // pages that were not read
}

// OCRExtractor reads the text of a file. An error that is a TextProblem says something about the file or the server, and
// trying again by itself does not help; any other error is tried again. No error quotes the file.
type OCRExtractor interface {
	Extract(ctx context.Context, contentType string, file io.Reader) (Text, error)
}

// TextProblem is why a file has no text.
type TextProblem string

const (
	ErrNoEngine     TextProblem = "NO_ENGINE"
	ErrNoText       TextProblem = "UNSUPPORTED"
	ErrTextLocked   TextProblem = "LOCKED"
	ErrTextBroken   TextProblem = "BROKEN"
	ErrTextTooLarge TextProblem = "TOO_LARGE"
	ErrTextTooSlow  TextProblem = "TOO_SLOW"
	ErrTextNoFile   TextProblem = "NO_FILE"
	ErrTextStopped  TextProblem = "STOPPED"
	ErrTextGone     TextProblem = "DISPOSED"
	ErrTextFailed   TextProblem = "FAILED"
)

var (
	// ErrSearchTooLong refuses a search that somebody has pasted, and ErrSearchTooHeavy one that the database has not
	// finished in time.
	ErrSearchTooLong  = errors.New("documents: search has too many words")
	ErrSearchTooHeavy = errors.New("documents: search takes too long")
)

var textProblems = map[TextProblem]struct{ log, page string }{
	ErrNoEngine:     {"no configured OCR extractor for this file", "Pengenalan teks tidak terpasang di server ini / Text recognition is not installed on this server"},
	ErrNoText:       {"no text can be read from this type of file", "Teks tidak dapat dibaca dari jenis berkas ini / No text can be read from this type of file"},
	ErrTextLocked:   {"the file is protected by a password", "Berkas ini dilindungi kata sandi / This file is protected by a password"},
	ErrTextBroken:   {"the file is damaged or too heavy", "Berkas ini rusak, atau terlalu berat untuk dibaca / This file is damaged, or too heavy to be read"},
	ErrTextTooLarge: {"the file is too large", "Berkas ini terlalu besar untuk dibaca / This file is too large to be read"},
	ErrTextTooSlow:  {"reading the file took too long", "Membacanya terlalu lama / Reading it took too long"},
	ErrTextNoFile:   {"the storage has no such file", "Berkasnya tidak ada di penyimpanan / The storage does not have the file"},
	ErrTextStopped:  {"reading the file stopped the worker several times", "Pembacaannya berhenti beberapa kali / Reading it stopped several times"},
	ErrTextGone:     {"the version was disposed of", "Versi ini sudah dimusnahkan / This version was disposed of"},
	ErrTextFailed:   {"the file could not be read", "Berkas ini tidak dapat dibaca sekarang / This file could not be read now"},
}

func init() {
	for problem, says := range textProblems {
		shared.RegisterUserSafeMessage(problem, says.page)
	}
	shared.RegisterUserSafeMessage(ErrSearchTooLong, "Cari paling banyak 20 kata dan 200 huruf sekaligus / Search for at most 20 words and 200 letters at once")
	shared.RegisterUserSafeMessage(ErrSearchTooHeavy, "Pencarian ini terlalu lama; pakai kata yang lebih sedikit atau kata lain / This search takes too long; use fewer or other words")
}

func (p TextProblem) Error() string { return "documents: " + textProblems[p].log }

// IsTextProblem says whether an error is about the file or the server, and stays the same if it is tried again.
func IsTextProblem(err error) bool {
	var problem TextProblem
	return errors.As(err, &problem)
}

const (
	// MostText is what is kept of one file: more than the thickest book has. All words of it are worked out anew when it is
	// stored, in one go.
	MostText = 10 << 20
	// partOfText and maxPage keep the words of a page within what one row of the search index holds.
	partOfText = 50_000
	maxPage    = 200_000
	// maxAttempts ends a file that takes the worker down with it each time.
	maxAttempts = 5
)

// PlainTextOCRExtractor reads files that are text already, in parts, as they have no pages. For anything else there has to
// be an engine: see the package recognition.
type PlainTextOCRExtractor struct{}

// Extract implements OCRExtractor.
func (PlainTextOCRExtractor) Extract(ctx context.Context, contentType string, reader io.Reader) (Text, error) {
	if err := ctx.Err(); err != nil {
		return Text{}, err
	}
	data, err := io.ReadAll(io.LimitReader(reader, MostText+1))
	if err != nil {
		return Text{}, fmt.Errorf("read OCR input: %w", err)
	}
	switch {
	case len(data) > MostText:
		return Text{}, ErrTextTooLarge
	case !isTextContentType(contentType):
		return Text{}, ErrNoEngine
	case !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0:
		return Text{}, ErrNoText
	}
	var text Text
	for rest := strings.TrimSpace(string(data)); rest != ""; {
		end := len(rest)
		if end > partOfText {
			if end = strings.LastIndexAny(rest[:partOfText], " \n\t"); end < partOfText/2 { // hardly a text
				for end = partOfText; !utf8.RuneStart(rest[end]); end-- {
				}
			}
		}
		text.Pages = append(text.Pages, rest[:end])
		rest = strings.TrimSpace(rest[end:])
	}
	return text, nil
}

func isTextContentType(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if contentType == "" {
		return true
	}
	return strings.HasPrefix(contentType, "text/") || contentType == "application/json" ||
		contentType == "application/xml" || contentType == "application/rtf" ||
		contentType == "application/x-yaml" || contentType == "text/csv"
}

// ReadTexts lets the pages show and search the text of documents. With a queue, the text of each file that is uploaded is
// read by the worker; without one nothing new is read, and the pages say so.
func (s *Service) ReadTexts(queue func(ctx context.Context, companyID, jobID int64, attempt int) error) {
	s.texts, s.queueText = true, queue
}

// ShowsTexts reports whether ReadTexts was called, and ReadsTexts whether files are read.
func (s *Service) ShowsTexts() bool { return s.texts }

// ReadsTexts reports whether files are read.
func (s *Service) ReadsTexts() bool { return s.queueText != nil }

// queueJob tells the worker about a job. If that fails the job waits, and ResumeReadings tells it again.
func (s *Service) queueJob(ctx context.Context, companyID, jobID int64, attempt int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := s.queueText(ctx, companyID, jobID, attempt)
	if err != nil {
		slog.WarnContext(ctx, "documents: queue the reading of a file", slog.Int64("job_id", jobID), slog.Any("error", err))
	}
	return err
}

// InitiateOCRJob asks for the text of a version of the company. If somebody has done so already and it is not finished,
// it is that job which is returned.
func (s *Service) InitiateOCRJob(ctx context.Context, companyID, versionID, actorID int64) (int64, error) {
	if companyID <= 0 || versionID <= 0 || actorID <= 0 {
		return 0, errors.New("documents: company, version, and actor ids are required")
	}
	if !s.ReadsTexts() {
		return 0, ErrNoEngine
	}
	version, err := s.repo.GetDocumentVersion(ctx, companyID, versionID)
	if err != nil {
		return 0, err
	}
	if version.BlobID == nil {
		return 0, ErrTextNoFile
	}
	var job int64
	var attempts int32
	for range 3 { // one that is open can end before it is found, and then there is place for a new one
		job, err = s.repo.queries.CreateDocumentOCRJob(ctx, sqlc.CreateDocumentOCRJobParams{CompanyID: companyID, VersionID: versionID, ActorID: actorID})
		if !errors.Is(err, pgx.ErrNoRows) {
			break
		}
		var open sqlc.OpenDocumentOCRJobRow
		if open, err = s.repo.queries.OpenDocumentOCRJob(ctx, sqlc.OpenDocumentOCRJobParams{CompanyID: companyID, VersionID: versionID}); !errors.Is(err, pgx.ErrNoRows) {
			job, attempts = open.ID, open.Attempts
			break
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrTextGone
	}
	if err != nil {
		return 0, fmt.Errorf("documents: create OCR job: %w", err)
	}
	_ = s.queueJob(ctx, companyID, job, int(attempts)) // or it is resumed later
	return job, nil
}

// ResumeReadings queues readings that were lost: the queue did not answer, or the worker stopped and the queue does not
// know of them any more. One that is still queued or running is not disturbed by a second task.
func (s *Service) ResumeReadings(ctx context.Context, untouchedFor time.Duration) error {
	if !s.ReadsTexts() {
		return nil
	}
	lost, err := s.repo.queries.LostDocumentOCRJobs(ctx, int32(untouchedFor/time.Minute)) // #nosec G115 -- minutes of a setting
	if err != nil {
		return err
	}
	for _, job := range lost {
		if err := s.queueJob(ctx, job.CompanyID, job.ID, int(job.Attempts)); err != nil {
			return err // the queue does not answer
		}
	}
	return nil
}

// ErrForeignOCRJob is a job whose version belongs to another company, or has another file.
var ErrForeignOCRJob = errors.New("documents: OCR job does not match document version")

// ProcessOCRJob reads the file of a job and stores its text. Two workers that get the same job do not both do it, and one
// that stopped in the middle leaves it to the next. last says that nobody tries again after an error.
func (s *Service) ProcessOCRJob(ctx context.Context, companyID, jobID int64, last bool) error {
	if companyID <= 0 || jobID <= 0 {
		return errors.New("documents: company and OCR job id required")
	}
	if s.repo == nil || s.storage == nil {
		return errors.New("documents: OCR worker dependencies are not configured")
	}
	if _, err := s.repo.GetOCRJob(ctx, companyID, jobID); err != nil {
		return err
	}
	// The lock ends with the connection, and so with a worker that is killed.
	conn, err := s.repo.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var mine bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('doc_ocr_job',$1))`, jobID).Scan(&mine); err != nil || !mine {
		return err
	}
	defer func() {
		unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlock, `SELECT pg_advisory_unlock(hashtextextended('doc_ocr_job',$1))`, jobID); err != nil {
			_ = conn.Conn().Close(unlock)
		}
	}()
	job, err := s.repo.queries.StartDocumentOCRJob(ctx, sqlc.StartDocumentOCRJobParams{ID: jobID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // it is finished
	}
	if err != nil {
		return fmt.Errorf("documents: mark OCR job processing: %w", err)
	}
	var text Text
	// An attempt that could say why it ended has not stopped the worker.
	if err = ErrTextStopped; job.Attempts <= maxAttempts || job.ErrorMessage.Valid {
		text, err = s.readFile(ctx, job)
	}
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute) // the worker may be stopping
	defer cancel()
	switch {
	case err == nil:
		if err := s.keepText(after, job, text); err != nil {
			return fmt.Errorf("documents: keep text: %w", err)
		}
		return nil
	case !IsTextProblem(err) && !errors.Is(err, ErrForeignOCRJob) && (!last || ctx.Err() != nil):
		return errors.Join(err, s.repo.queries.DocumentOCRJobWaits(after, sqlc.DocumentOCRJobWaitsParams{ID: jobID, CompanyID: companyID, ErrorMessage: err.Error()}))
	}
	problem := ErrTextFailed
	_ = errors.As(err, &problem)
	message := err.Error()
	finished := shared.Changed(s.repo.queries.FinishDocumentOCRJob(after, sqlc.FinishDocumentOCRJobParams{ID: jobID, CompanyID: companyID, Attempts: job.Attempts, Status: "FAILED", Problem: string(problem), ErrorMessage: message}))
	if finished != nil {
		return errors.Join(err, finished)
	}
	if IsTextProblem(err) {
		return nil // the page says it, and to try again is for people
	}
	return err
}

func (s *Service) readFile(ctx context.Context, job sqlc.DocOcrJob) (Text, error) {
	version, err := s.repo.GetDocumentVersion(ctx, job.CompanyID, job.DocumentVersionID)
	if err != nil && !errors.Is(err, ErrDocumentVersionNotFound) {
		return Text{}, err
	}
	if err != nil || version.BlobID == nil || *version.BlobID != job.BlobID {
		return Text{}, ErrForeignOCRJob
	}
	blob, err := s.repo.GetBlob(ctx, job.CompanyID, job.BlobID)
	if err != nil {
		return Text{}, err
	}
	file, err := s.storage.Get(ctx, blob.StorageKey)
	var missing storage.ErrNotFound
	if errors.As(err, &missing) {
		return Text{}, ErrTextNoFile
	}
	if err != nil {
		return Text{}, fmt.Errorf("documents: load OCR blob: %w", err)
	}
	defer func() { _ = file.Close() }()
	contentType := blob.DetectedContentType
	if contentType == "" {
		contentType = blob.DeclaredContentType
	}
	text, err := s.ocrExtractor.Extract(ctx, contentType, file)
	size := 0
	for _, page := range text.Pages {
		size += len(page)
	}
	if err == nil && size > MostText {
		return Text{}, ErrTextTooLarge
	}
	return text, err
}

// keepText stores the text of a version in place of what was read before, unless the version was disposed of meanwhile.
func (s *Service) keepText(ctx context.Context, job sqlc.DocOcrJob, text Text) error {
	return s.repo.InTx(ctx, func(tx *Repository) error {
		// The document first, as for disposing: a row of the text refers to it.
		if _, err := tx.db.Exec(ctx, `SELECT 1 FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE v.id=$1 AND v.company_id=$2 FOR KEY SHARE OF d`, job.DocumentVersionID, job.CompanyID); err != nil {
			return err
		}
		var disposed bool
		if err := tx.db.QueryRow(ctx, `SELECT disposed_at IS NOT NULL FROM document_versions WHERE id=$1 AND company_id=$2 FOR UPDATE`, job.DocumentVersionID, job.CompanyID).Scan(&disposed); err != nil {
			return err
		}
		done := sqlc.FinishDocumentOCRJobParams{ID: job.ID, CompanyID: job.CompanyID, Attempts: job.Attempts, Status: "COMPLETED", Recognized: text.Recognized, LeftOut: int32(min(text.LeftOut, 1<<30))} // #nosec G115 -- bounded
		if disposed {
			done.Status, done.Problem, done.ErrorMessage, done.Recognized, done.LeftOut = "FAILED", string(ErrTextGone), ErrTextGone.Error(), false, 0
		} else {
			if err := tx.queries.DropTextOfVersion(ctx, job.DocumentVersionID); err != nil {
				return err
			}
			for i, page := range text.Pages {
				if page = cleaned(page); page == "" {
					continue
				}
				if err := tx.queries.AddTextOfVersion(ctx, sqlc.AddTextOfVersionParams{VersionID: job.DocumentVersionID, CompanyID: job.CompanyID, Page: int32(i + 1), Content: page}); err != nil { // #nosec G115 -- pages of a file with a limit
					return err
				}
			}
		}
		return shared.Changed(tx.queries.FinishDocumentOCRJob(ctx, done))
	})
}

// cleaned leaves out what the database cannot keep or no page shows. The marks of a search are such characters, so that
// nothing in a text looks like one.
func cleaned(page string) string {
	page = strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, page)
	if len(page) > maxPage {
		page = strings.ToValidUTF8(page[:maxPage], "")
	}
	return strings.TrimSpace(page)
}

// CompanyOfOCRJob returns whose a job is that is known by its id alone.
func (s *Service) CompanyOfOCRJob(ctx context.Context, jobID int64) (int64, error) {
	if s.repo == nil {
		return 0, errors.New("documents: OCR worker dependencies are not configured")
	}
	return s.repo.CompanyOfOCRJob(ctx, jobID)
}

// Reading is what became of the text of a version, for its page.
type Reading struct {
	State      string // WAITING, RUNNING, DONE or FAILED; empty when nobody has asked for it
	Since      time.Time
	Problem    string // why there is no text
	Again      bool   // to try again can help
	Pages      int64  // that have a text
	Recognized bool
	LeftOut    int32
}

// Readings says for the versions of a document how far their text is.
func (s *Service) Readings(ctx context.Context, companyID, documentID int64) (map[int64]Reading, error) {
	rows, err := s.repo.queries.ReadingsOfDocument(ctx, sqlc.ReadingsOfDocumentParams{CompanyID: companyID, DocumentID: documentID})
	if err != nil {
		return nil, err
	}
	readings := make(map[int64]Reading, len(rows))
	for _, row := range rows {
		one := Reading{State: map[string]string{"PENDING": "WAITING", "PROCESSING": "RUNNING", "COMPLETED": "DONE"}[row.Status], Since: row.Since.Time, Pages: row.Pages, Recognized: row.Recognized, LeftOut: row.LeftOut}
		one.Again = row.LeftOut > 0 // the programs for it may be there now, or the time
		if one.State == "" {
			problem, known := textProblems[TextProblem(row.Problem)]
			if !known { // of an earlier release
				problem = textProblems[ErrTextFailed]
			}
			one.State, one.Problem = "FAILED", problem.page
			one.Again = row.Problem != string(ErrNoText) && row.Problem != string(ErrTextGone)
		}
		readings[row.VersionID] = one
	}
	return readings, nil
}

// Piece is a part of a text. Found ones are what somebody has searched for.
type Piece struct {
	Text  string
	Found bool
}

// Marks that ts_headline puts around what it finds. cleaned takes them out of every text.
const (
	markStart, markStop = "\x02", "\x03"
	wholeText           = "HighlightAll=true, StartSel=" + markStart + ", StopSel=" + markStop
)

func pieces(marked string) (parts []Piece) {
	for i, part := range strings.Split(marked, markStart) {
		found, rest, closed := strings.Cut(part, markStop)
		if i == 0 || !closed {
			parts = append(parts, Piece{Text: part})
			continue
		}
		parts = append(parts, Piece{Text: found, Found: true}, Piece{Text: rest})
	}
	return parts
}

// mark finds in a text the words that a search has found in it.
func mark(text, marked string) []Piece {
	var words []string
	for _, piece := range pieces(marked) {
		if piece.Found && !slices.Contains(words, regexp.QuoteMeta(piece.Text)) {
			words = append(words, regexp.QuoteMeta(piece.Text))
		}
	}
	if len(words) == 0 {
		return []Piece{{Text: text}}
	}
	slices.SortFunc(words, func(a, b string) int { return len(b) - len(a) }) // the longer of two that begin alike
	var parts []Piece
	end := 0
	for _, place := range regexp.MustCompile(`(^|[^\pL\pN])(`+strings.Join(words, "|")+`)`).FindAllStringSubmatchIndex(text, -1) {
		if next, _ := utf8.DecodeRuneInString(text[place[5]:]); unicode.IsLetter(next) || unicode.IsDigit(next) {
			continue // the beginning of another word
		}
		parts = append(parts, Piece{Text: text[end:place[4]]}, Piece{Text: text[place[4]:place[5]], Found: true})
		end = place[5]
	}
	return append(parts, Piece{Text: text[end:]})
}

// excerpt cuts out the place where most of the words that a search has found stand together. Nothing if there are none.
func excerpt(text []Piece) (cut []Piece) {
	const before, after = 60, 200 // letters
	type place struct{ at, piece int }
	var places []place
	size := 0
	for i, piece := range text {
		if piece.Found {
			places = append(places, place{size, i})
		}
		size += len(piece.Text)
	}
	if len(places) == 0 {
		return nil
	}
	near, next, most, best := map[string]int{}, 0, 0, 0
	word := func(i int) string { return strings.ToLower(text[places[i].piece].Text) }
	for i := range places {
		for ; next < len(places) && places[next].at < places[i].at+after; next++ {
			near[word(next)]++
		}
		if len(near) > most {
			most, best = len(near), i
		}
		if near[word(i)]--; near[word(i)] == 0 {
			delete(near, word(i))
		}
	}
	from, to := places[best].at-before, places[best].at+after
	at := 0
	for _, piece := range text {
		start, end := max(from-at, 0), min(to-at, len(piece.Text))
		at += len(piece.Text)
		if start >= end {
			continue
		}
		if !piece.Found { // whole words only
			const near = 40 // not every writing has blanks
			if start > 0 {
				start += max(strings.IndexAny(piece.Text[start:min(start+near, end)], " \n\t"), 0)
			}
			if end < len(piece.Text) {
				if last := max(end-near, start); strings.ContainsAny(piece.Text[last:end], " \n\t") {
					end = last + strings.LastIndexAny(piece.Text[last:end], " \n\t")
				}
			}
			piece.Text = strings.ToValidUTF8(piece.Text[start:end], "")
		}
		cut = append(cut, piece)
	}
	if from > 0 {
		cut = append([]Piece{{Text: "… "}}, cut...)
	}
	if to < size {
		cut = append(cut, Piece{Text: " …"})
	}
	return cut
}

// CheckSearch refuses more than anybody types. Every word costs the database time on every page that has it.
func (s *Service) CheckSearch(search string) error {
	words := strings.FieldsFunc(search, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if s.texts && (len(words) > 20 || utf8.RuneCountInString(strings.TrimSpace(search)) > 200) {
		return ErrSearchTooLong
	}
	return nil
}

// searching reads something for a search, for a few seconds at most: whatever words somebody finds that the database is slow
// with, the others go on with their work.
func (s *Service) searching(ctx context.Context, search string, read func(repo *Repository) error) error {
	if !s.texts || search == "" {
		return read(s.repo)
	}
	if err := s.CheckSearch(search); err != nil {
		return err
	}
	err := s.repo.InTx(ctx, func(repo *Repository) error {
		if _, err := repo.db.Exec(ctx, `SET LOCAL statement_timeout='5s'`); err != nil {
			return err
		}
		return read(repo)
	})
	var stopped *pgconn.PgError
	if errors.As(err, &stopped) && stopped.Code == "57014" && ctx.Err() == nil {
		return ErrSearchTooHeavy
	}
	return err
}

// PageOfText is a page of a file, or a part of one without pages.
type PageOfText struct {
	Number int32
	Pieces []Piece
}

// TextPages is how many pages TextOf returns at most.
const TextPages = 20

// TextOf returns the text of a version from a page on, with the words of a search marked. That somebody has read it is
// recorded as it is for a download: without that nothing is returned.
func (s *Service) TextOf(ctx context.Context, companyID, versionID, actorID int64, from int32, search, ipAddress, userAgent string) ([]PageOfText, error) {
	search = strings.TrimSpace(search)
	var rows []sqlc.TextOfVersionRow
	err := s.searching(ctx, search, func(repo *Repository) (err error) {
		rows, err = repo.queries.TextOfVersion(ctx, sqlc.TextOfVersionParams{CompanyID: companyID, VersionID: versionID, FirstPage: from, RowLimit: TextPages, Search: search, Marks: wholeText})
		return err
	})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if err := s.repo.RecordAccessEvent(ctx, DocumentAccessEvent{CompanyID: companyID, DocumentVersionID: versionID, ActorID: actorID, Action: "PREVIEW", IPAddress: ipAddress, UserAgent: userAgent}); err != nil {
		return nil, fmt.Errorf("documents: record reading: %w", err)
	}
	pages := make([]PageOfText, len(rows))
	for i, row := range rows {
		pages[i] = PageOfText{Number: row.Page, Pieces: mark(row.Content, row.Marked)}
	}
	return pages, nil
}

// FoundIn is where a search was found in the text of a document.
type FoundIn struct {
	VersionID     int64
	VersionNumber int32
	Page          int32
	Pieces        []Piece
}

// WhereFound looks for a search in the texts of documents that the caller has listed for a viewer: it does not ask again
// who may read them.
func (s *Service) WhereFound(ctx context.Context, companyID int64, listed []Document, search string) (map[int64]FoundIn, error) {
	if search = strings.TrimSpace(search); !s.texts || search == "" || len(listed) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(listed))
	for i, document := range listed {
		ids[i] = document.ID
	}
	var rows []sqlc.FindInDocumentsRow
	err := s.searching(ctx, search, func(repo *Repository) (err error) {
		rows, err = repo.queries.FindInDocuments(ctx, sqlc.FindInDocumentsParams{CompanyID: companyID, Documents: ids, Search: search, Marks: wholeText})
		return err
	})
	if err != nil {
		return nil, err
	}
	found := make(map[int64]FoundIn, len(rows))
	for _, row := range rows {
		found[row.DocumentID] = FoundIn{VersionID: row.VersionID, VersionNumber: row.VersionNumber, Page: row.Page, Pieces: excerpt(mark(row.Content, row.Marked))}
	}
	return found, nil
}
