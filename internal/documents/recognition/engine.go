// Package recognition reads the text of files with programs that are installed next to the worker: pdftotext and pdftoppm
// (Poppler) for PDF, and Tesseract for pictures. They run without a shell, one file at a time, each with an end to its
// time and memory, in a directory that goes away with the file. Whatever a file does to them stays there.
package recognition

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
)

// Options are the limits of an Engine. All of them have to be set.
type Options struct {
	Languages string        // as Tesseract names them: ind+eng
	Timeout   time.Duration // for a whole file, with fetching it
	MaxPages  int           // that are recognised; pages with a text of their own do not count
	MaxBytes  int64
	MemoryMB  int
	AtOnce    int
	Dir       string // where the directories of the files are made; empty is that of the system
}

// Engine implements documents.OCRExtractor.
type Engine struct {
	Options
	tesseract, pdftotext, pdftoppm, pdfinfo string // empty where a program is missing
	slots                                   chan struct{}
}

const (
	directory = "odyssey-text-" // begins the name of every directory that is made here
	// longSide is that of an A4 page at 300 dots per inch, which Tesseract reads best. Pages of any size are drawn as
	// large as that and never larger.
	longSide = "3508"
	// fewest letters that make a page one with a text of its own. The programs of scanners write their name on pictures.
	fewest = 50
	// embeddedPages is how many pages of a PDF are looked at.
	embeddedPages = 2000
)

// New looks for the programs. What is missing is said by Missing, and by Extract for a file that needs it.
func New(ctx context.Context, options Options) *Engine {
	e := &Engine{Options: options, slots: make(chan struct{}, max(options.AtOnce, 1))}
	if !supported {
		return e
	}
	find := func(name string) string {
		path, err := exec.LookPath(name)
		if err != nil {
			return ""
		}
		return path
	}
	e.pdftotext, e.pdftoppm, e.pdfinfo = find("pdftotext"), find("pdftoppm"), find("pdfinfo")
	if program := find("tesseract"); program != "" && speaks(ctx, program, options.Languages) {
		e.tesseract = program
	}
	return e
}

// speaks says whether Tesseract has the data of the languages. Without it every file would seem to be broken.
func speaks(ctx context.Context, program, languages string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	list, err := exec.CommandContext(ctx, program, "--list-langs").Output() // #nosec G204 -- the program that was found
	known := strings.Fields(string(list))
	return err == nil && !slices.ContainsFunc(strings.Split(languages, "+"), func(language string) bool { return !slices.Contains(known, language) })
}

// Missing names what is not installed, for the log of the worker.
func (e *Engine) Missing() (missing []string) {
	for name, path := range map[string]string{"tesseract (" + e.Languages + ")": e.tesseract, "pdftotext": e.pdftotext, "pdftoppm": e.pdftoppm, "pdfinfo": e.pdfinfo} {
		if path == "" {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing
}

// Tidy removes the directories of a worker that was killed: they hold copies of documents. No file is read for as long
// as those are old.
func (e *Engine) Tidy() error {
	found, err := filepath.Glob(filepath.Join(e.base(), directory+"*"))
	if err != nil {
		return err
	}
	var failures []error
	for _, path := range found {
		if info, err := os.Lstat(path); err == nil && info.IsDir() && time.Since(info.ModTime()) > e.Timeout+time.Minute {
			failures = append(failures, os.RemoveAll(path))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) base() string {
	if e.Dir == "" {
		return os.TempDir()
	}
	return e.Dir
}

// Extract reads a file. What it is, is seen from its content and not from what it is said to be.
func (e *Engine) Extract(ctx context.Context, _ string, file io.Reader) (documents.Text, error) {
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		return documents.Text{}, ctx.Err()
	}
	dir, err := os.MkdirTemp(e.base(), directory+"*") // nobody else may look into it
	if err != nil {
		return documents.Text{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	r := reading{Engine: e, dir: dir, caller: ctx}
	// Tidy takes the directory for that of a dead worker when this is over.
	ctx, cancel := context.WithTimeout(ctx, e.Timeout)
	defer cancel()
	head, err := r.fetch(ctx, file)
	if err != nil {
		return documents.Text{}, err
	}
	switch kind(head) {
	case "pdf":
		return r.pdf(ctx)
	case "picture":
		return r.picture(ctx, 1)
	case "tiff":
		return r.picture(ctx, r.frames())
	case "text":
		content, err := os.Open(filepath.Join(dir, "file")) // #nosec G304 -- in the directory made above
		if err != nil {
			return documents.Text{}, err
		}
		defer func() { _ = content.Close() }()
		return documents.PlainTextOCRExtractor{}.Extract(ctx, "text/plain", content)
	}
	return documents.Text{}, documents.ErrNoText
}

// fetch keeps a file where the programs find it, and returns how it begins. A storage that sends it slowly, or stops in
// the middle, does not hold it up for longer than the file has.
func (r reading) fetch(ctx context.Context, file io.Reader) ([]byte, error) {
	out, err := os.OpenFile(filepath.Join(r.dir, "file"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- in the directory of the file
	if err != nil {
		return nil, err
	}
	if source, ok := file.(io.Closer); ok {
		defer context.AfterFunc(ctx, func() { _ = source.Close() })() // ends a read that waits
	}
	var head bytes.Buffer
	size, err := io.Copy(out, io.TeeReader(io.LimitReader(until{ctx, file}, r.MaxBytes+1), &limited{Buffer: &head, left: 1024}))
	err = errors.Join(err, out.Close())
	switch {
	case err == nil:
	case r.caller.Err() != nil:
		return nil, r.caller.Err()
	case ctx.Err() != nil:
		return nil, documents.ErrTextTooSlow
	default:
		return nil, err
	}
	if size > r.MaxBytes {
		return nil, documents.ErrTextTooLarge
	}
	return head.Bytes(), nil
}

// until reads until a context ends.
type until struct {
	ctx context.Context
	io.Reader
}

func (u until) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.Reader.Read(p)
}

// limited keeps the first bytes that are written to it.
type limited struct {
	*bytes.Buffer
	left int
}

func (l *limited) Write(p []byte) (int, error) {
	if keep := min(l.left, len(p)); keep > 0 {
		_, _ = l.Buffer.Write(p[:keep])
		l.left -= keep
	}
	return len(p), nil
}

func kind(head []byte) string {
	if bytes.Contains(head, []byte("%PDF-")) {
		return "pdf"
	}
	if bytes.HasPrefix(head, []byte("II*\x00")) || bytes.HasPrefix(head, []byte("MM\x00*")) { // net/http does not know it
		return "tiff"
	}
	switch detected, _, _ := strings.Cut(http.DetectContentType(head), ";"); {
	case slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/bmp", "image/webp"}, detected):
		return "picture"
	case strings.HasPrefix(detected, "text/"):
		return "text"
	}
	return ""
}

// reading is one file in its directory.
type reading struct {
	*Engine
	dir    string
	caller context.Context // which ends when the worker does, and not when the time of the file is over
}

// picture reads a picture with so many pages, of which only a TIFF has more than one.
func (r reading) picture(ctx context.Context, count int) (documents.Text, error) {
	if r.tesseract == "" {
		return documents.Text{}, documents.ErrNoEngine
	}
	text := documents.Text{Pages: make([]string, min(count, r.MaxPages)), Recognized: true}
	all := make([]int, len(text.Pages))
	for i := range all {
		all[i] = i
	}
	read, problem, err := r.each(ctx, text.Pages, all, func(i int) (string, []string, error) {
		return "file", []string{"-c", "tessedit_page_number=" + strconv.Itoa(i)}, nil
	})
	if err != nil {
		return documents.Text{}, err
	}
	if read == 0 {
		return documents.Text{}, problem
	}
	text.LeftOut = count - read
	return text, nil
}

// frames counts the pages of a TIFF: each says where the next one begins.
func (r reading) frames() (count int) {
	const most = 10_000                                // the last can name the first as the next
	file, err := os.Open(filepath.Join(r.dir, "file")) // #nosec G304 -- in the directory of the file
	if err != nil {
		return 1
	}
	defer func() { _ = file.Close() }()
	head, entries, next := make([]byte, 8), make([]byte, 2), make([]byte, 4)
	_, err = file.ReadAt(head, 0)
	order := binary.ByteOrder(binary.LittleEndian)
	if head[0] == 'M' {
		order = binary.BigEndian
	}
	for at := int64(order.Uint32(head[4:])); err == nil && at != 0 && count < most; at = int64(order.Uint32(next)) {
		if _, err = file.ReadAt(entries, at); err == nil {
			count++
			_, err = file.ReadAt(next, at+2+12*int64(order.Uint16(entries)))
		}
	}
	return max(count, 1)
}

// each recognises pages one by one. Those that break, or for which there is no time or place left, are not counted: what the
// others say is not lost with them. A page keeps the text that it has when no more is found. problem is that of the last
// one that failed, and err what is not the fault of the file.
func (r reading) each(ctx context.Context, pages []string, which []int, draw func(page int) (name string, options []string, err error)) (read int, problem, err error) {
	for _, i := range which[:min(len(which), r.MaxPages)] {
		name, options, err := draw(i)
		var found []string
		if err == nil {
			found, err = r.recognise(ctx, name, options...)
		}
		switch {
		case r.caller.Err() != nil:
			return 0, nil, r.caller.Err()
		case err != nil && !documents.IsTextProblem(err):
			return 0, nil, err
		case err != nil:
			problem = err
		default:
			read++
			if page := strings.Join(found, "\n"); letters(page) >= letters(pages[i]) {
				pages[i] = page
			}
		}
		if errors.Is(err, documents.ErrTextTooSlow) {
			break
		}
	}
	return read, problem, nil
}

// pdf takes the text that a page has, and recognises the pages without one.
func (r reading) pdf(ctx context.Context) (documents.Text, error) {
	if r.pdftotext == "" {
		return documents.Text{}, documents.ErrNoEngine
	}
	if err := r.run(ctx, r.pdftotext, "-enc", "UTF-8", "-eol", "unix", "-l", strconv.Itoa(embeddedPages), "file", "own.txt"); err != nil {
		return documents.Text{}, err
	}
	own, err := r.pages("own.txt")
	if err != nil {
		return documents.Text{}, err
	}
	text := documents.Text{Pages: own, LeftOut: r.beyond(ctx, len(own))}
	var pictures []int
	written := false
	for i, page := range own {
		count := letters(page)
		written = written || count > 0
		if count < fewest {
			pictures = append(pictures, i)
		}
	}
	if len(pictures) == 0 {
		return text, nil
	}
	if r.tesseract == "" || r.pdftoppm == "" {
		if !written {
			return documents.Text{}, documents.ErrNoEngine
		}
		text.LeftOut += len(pictures)
		return text, nil
	}
	read, problem, err := r.each(ctx, own, pictures, func(i int) (string, []string, error) {
		number := strconv.Itoa(i + 1)
		return "page.png", nil, r.run(ctx, r.pdftoppm, "-f", number, "-l", number, "-scale-to", longSide, "-gray", "-png", "-singlefile", "file", "page")
	})
	if err != nil {
		return documents.Text{}, err
	}
	if read == 0 && !written {
		return documents.Text{}, problem
	}
	text.Recognized, text.LeftOut = read > 0, text.LeftOut+len(pictures)-read
	return text, nil
}

// beyond is how many pages a PDF has after those that were looked at, or one if that cannot be told.
func (r reading) beyond(ctx context.Context, looked int) int {
	if looked < embeddedPages {
		return 0
	}
	if r.pdfinfo != "" && r.run(ctx, r.pdfinfo, "file") == nil {
		said, _ := os.ReadFile(filepath.Join(r.dir, "said")) // #nosec G304 -- in the directory of the file
		for line := range strings.Lines(string(said)) {
			if count, found := strings.CutPrefix(line, "Pages:"); found {
				if all, err := strconv.Atoi(strings.TrimSpace(count)); err == nil {
					return max(all-looked, 0)
				}
			}
		}
	}
	return 1
}

// recognise reads a picture of the directory.
func (r reading) recognise(ctx context.Context, name string, options ...string) ([]string, error) {
	if err := r.run(ctx, r.tesseract, append([]string{name, "read", "-l", r.Languages}, options...)...); err != nil {
		return nil, err
	}
	return r.pages("read.txt")
}

// pages reads what a program has written, page by page.
func (r reading) pages(name string) ([]string, error) {
	path := filepath.Join(r.dir, name)
	written, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, documents.ErrTextBroken
	}
	if err != nil {
		return nil, err
	}
	if written.Size() > documents.MostText {
		return nil, documents.ErrTextTooLarge
	}
	content, err := os.ReadFile(path) // #nosec G304 -- in the directory of the file
	if err != nil {
		return nil, err
	}
	pages := strings.Split(string(content), "\f")
	if len(pages) > 1 && strings.TrimSpace(pages[len(pages)-1]) == "" { // each page ends with one
		pages = pages[:len(pages)-1]
	}
	return pages, nil
}

func letters(page string) (count int) {
	for _, r := range page {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			count++
		}
	}
	return count
}

// run runs a program in the directory. It learns nothing about the worker from its environment, and what it complains
// about is not passed on: that can quote the document.
func (r reading) run(ctx context.Context, program string, args ...string) error {
	complaints, err := os.Create(filepath.Join(r.dir, "complaints")) // #nosec G304 -- in the directory of the file
	if err != nil {
		return err
	}
	defer func() { _ = complaints.Close() }()
	said, err := os.Create(filepath.Join(r.dir, "said")) // #nosec G304 -- as above
	if err != nil {
		return err
	}
	defer func() { _ = said.Close() }()
	cmd := exec.CommandContext(ctx, program, args...) // #nosec G204 -- one of the programs found by New, with names given here
	cmd.Dir, cmd.Stdout, cmd.Stderr = r.dir, said, complaints
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C.UTF-8", "HOME=" + r.dir, "TMPDIR=" + r.dir, "OMP_THREAD_LIMIT=1"}
	if data := os.Getenv("TESSDATA_PREFIX"); data != "" {
		cmd.Env = append(cmd.Env, "TESSDATA_PREFIX="+data)
	}
	err = runWithin(cmd, limits{memory: uint64(r.MemoryMB) << 20, cpu: r.Timeout}) // #nosec G115 -- checked with the configuration
	var ended *exec.ExitError
	switch {
	case err == nil:
		return nil
	case r.caller.Err() != nil:
		return r.caller.Err()
	case ctx.Err() != nil:
		return documents.ErrTextTooSlow
	case !errors.As(err, &ended):
		return fmt.Errorf("run %s: %w", filepath.Base(program), err)
	}
	why, _ := os.ReadFile(complaints.Name()) // #nosec G304 -- as above
	if bytes.Contains(bytes.ToLower(why), []byte("password")) {
		return documents.ErrTextLocked
	}
	return documents.ErrTextBroken
}
