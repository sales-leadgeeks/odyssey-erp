// Package recognition reads the text of files with programs that are installed next to the worker: pdftotext and pdftoppm
// (Poppler) for PDF, and Tesseract for pictures. They run without a shell, one file at a time, each with an end to its
// time and memory, in a directory that goes away with the file. Whatever a file does to them stays there.
package recognition

import (
	"bytes"
	"context"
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
	Timeout   time.Duration // for a whole file
	MaxPages  int           // that are recognised; pages with a text of their own do not count
	MaxBytes  int64
	MemoryMB  int
	AtOnce    int
	Dir       string // where the directories of the files are made; empty is that of the system
}

// Engine implements documents.OCRExtractor.
type Engine struct {
	Options
	tesseract, pdftotext, pdftoppm string // empty where a program is missing
	slots                          chan struct{}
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
	e.pdftotext, e.pdftoppm = find("pdftotext"), find("pdftoppm")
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
	for name, path := range map[string]string{"tesseract (" + e.Languages + ")": e.tesseract, "pdftotext": e.pdftotext, "pdftoppm": e.pdftoppm} {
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
	head, err := e.copy(filepath.Join(dir, "file"), file)
	if err != nil {
		return documents.Text{}, err
	}
	r := reading{Engine: e, dir: dir, caller: ctx}
	ctx, cancel := context.WithTimeout(ctx, e.Timeout)
	defer cancel()
	switch kind(head) {
	case "pdf":
		return r.pdf(ctx)
	case "picture":
		return r.picture(ctx)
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

// copy keeps a file where the programs find it, and returns how it begins.
func (e *Engine) copy(path string, file io.Reader) ([]byte, error) {
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- in a directory made by the caller
	if err != nil {
		return nil, err
	}
	var head bytes.Buffer
	size, err := io.Copy(out, io.TeeReader(io.LimitReader(file, e.MaxBytes+1), &limited{Buffer: &head, left: 1024}))
	if err := errors.Join(err, out.Close()); err != nil {
		return nil, err
	}
	if size > e.MaxBytes {
		return nil, documents.ErrTextTooLarge
	}
	return head.Bytes(), nil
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
	if bytes.HasPrefix(head, []byte("II*\x00")) || bytes.HasPrefix(head, []byte("MM\x00*")) { // TIFF, which net/http does not know
		return "picture"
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

func (r reading) picture(ctx context.Context) (documents.Text, error) {
	pages, err := r.recognise(ctx, "file")
	if err != nil {
		return documents.Text{}, err
	}
	return documents.Text{Pages: pages, Recognized: true}, nil
}

// pdf takes the text that a page has, and recognises the pages without one. Those that break, or for which there is no
// time or place left, are counted: what the others say is not lost with them.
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
	text := documents.Text{Pages: own}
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
		text.LeftOut = len(pictures)
		return text, nil
	}
	read, problem := 0, error(nil)
	for _, i := range pictures[:min(len(pictures), r.MaxPages)] {
		number := strconv.Itoa(i + 1)
		err := r.run(ctx, r.pdftoppm, "-f", number, "-l", number, "-scale-to", longSide, "-gray", "-png", "-singlefile", "file", "page")
		var found []string
		if err == nil {
			found, err = r.recognise(ctx, "page.png")
		}
		switch {
		case r.caller.Err() != nil:
			return documents.Text{}, r.caller.Err()
		case err != nil && !documents.IsTextProblem(err):
			return documents.Text{}, err // not the fault of the file
		case err != nil:
			problem = err
		default:
			read++
			if page := strings.Join(found, "\n"); letters(page) >= letters(own[i]) {
				own[i] = page
			}
		}
		if errors.Is(err, documents.ErrTextTooSlow) {
			break
		}
	}
	if read == 0 && !written {
		return documents.Text{}, problem
	}
	text.Recognized, text.LeftOut = read > 0, len(pictures)-read
	return text, nil
}

// recognise reads a picture of the directory. A TIFF can have several pages.
func (r reading) recognise(ctx context.Context, name string) ([]string, error) {
	if r.tesseract == "" {
		return nil, documents.ErrNoEngine
	}
	if err := r.run(ctx, r.tesseract, name, "read", "-l", r.Languages); err != nil {
		return nil, err
	}
	return r.pages("read.txt")
}

// pages reads what a program has written, page by page.
func (r reading) pages(name string) ([]string, error) {
	content, err := os.ReadFile(filepath.Join(r.dir, name)) // #nosec G304 -- in the directory of the file
	if errors.Is(err, os.ErrNotExist) {
		return nil, documents.ErrTextBroken
	}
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
	cmd := exec.CommandContext(ctx, program, args...) // #nosec G204 -- one of the programs found by New, with names given here
	cmd.Dir, cmd.Stderr = r.dir, complaints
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
	said, _ := os.ReadFile(complaints.Name()) // #nosec G304 -- as above
	if bytes.Contains(bytes.ToLower(said), []byte("password")) {
		return documents.ErrTextLocked
	}
	return documents.ErrTextBroken
}
