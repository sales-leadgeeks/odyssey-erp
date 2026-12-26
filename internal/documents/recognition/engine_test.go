//go:build linux

package recognition

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
)

// contract is a picture of a page in Indonesian and English.
//
//go:embed testdata/contract.png
var contract []byte

func options(t *testing.T) Options {
	return Options{Languages: "ind+eng", Timeout: time.Minute, MaxPages: 10, MaxBytes: 5 << 20, MemoryMB: 1024, AtOnce: 1, Dir: t.TempDir()}
}

// pdf makes a file of pages. A page is a string that is written on it, or the bytes of a PNG that is drawn on it.
func pdf(t *testing.T, trailer string, pages ...any) []byte {
	t.Helper()
	var out bytes.Buffer
	var offsets []int
	object := func(format string, args ...any) {
		offsets = append(offsets, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", len(offsets), fmt.Sprintf(format, args...))
	}
	out.WriteString("%PDF-1.4\n")
	object("<< /Type /Catalog /Pages 2 0 R >>")
	kids := ""
	for i := range pages {
		kids += fmt.Sprintf("%d 0 R ", 4+3*i)
	}
	object("<< /Type /Pages /Count %d /Kids [ %s] >>", len(pages), kids)
	object("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	for i, page := range pages {
		first := 4 + 3*i
		object("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents %d 0 R /Resources << /Font << /F 3 0 R >> /XObject << /I %d 0 R >> >> >>", first+1, first+2)
		words, drawn := page.(string)
		content := fmt.Sprintf("BT /F 11 Tf 60 780 Td (%s) Tj ET", words)
		width, height := 1, 1
		pixels := []byte{255}
		if !drawn {
			picture, err := png.Decode(bytes.NewReader(page.([]byte)))
			require.NoError(t, err)
			width, height = picture.Bounds().Dx(), picture.Bounds().Dy()
			pixels = make([]byte, 0, width*height)
			for y := range height {
				for x := range width {
					pixels = append(pixels, color.GrayModel.Convert(picture.At(x, y)).(color.Gray).Y)
				}
			}
			content = fmt.Sprintf("q 535 0 0 %d 30 %d cm /I Do Q", 535*height/width, 800-535*height/width)
		}
		object("<< /Length %d >>\nstream\n%s\nendstream", len(content), content)
		var packed bytes.Buffer
		writer := zlib.NewWriter(&packed)
		_, _ = writer.Write(pixels)
		require.NoError(t, writer.Close())
		object("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode /Length %d >>\nstream\n%s\nendstream", width, height, packed.Len(), packed.String())
	}
	start := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R %s >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, trailer, start)
	return out.Bytes()
}

const typed = "Invoice 77 for the delivery of forty steel plates to the warehouse in Bekasi, payable in thirty days"

// TestTheProgramsReadFiles runs what is installed: Tesseract with Indonesian and English, and Poppler.
func TestTheProgramsReadFiles(t *testing.T) {
	setting := options(t)
	engine := New(t.Context(), setting)
	if missing := engine.Missing(); len(missing) > 0 {
		t.Skipf("not installed: %v", missing)
	}
	read := func(file []byte) (documents.Text, error) {
		t.Helper()
		text, err := engine.Extract(t.Context(), "application/octet-stream", bytes.NewReader(file))
		left, listed := os.ReadDir(setting.Dir)
		require.NoError(t, listed)
		require.Empty(t, left, "nothing of the file stays")
		return text, err
	}
	saysContract := func(page string) {
		t.Helper()
		for _, words := range []string{"PERJANJIAN SEWA GUDANG", "menyetujui pembayaran setiap bulan", "returns the warehouse in good condition", "0815/SG/2026"} {
			require.Contains(t, page, words)
		}
	}

	text, err := read(contract)
	require.NoError(t, err)
	require.True(t, text.Recognized)
	require.Len(t, text.Pages, 1)
	saysContract(text.Pages[0])

	text, err = read(pdf(t, "", typed, typed))
	require.NoError(t, err)
	require.False(t, text.Recognized, "it has a text")
	require.Len(t, text.Pages, 2)
	require.Contains(t, text.Pages[1], "forty steel plates")

	// Pages with and without a text in one file. A scanner has written its name on the third.
	text, err = read(pdf(t, "", typed, contract, "Scanned with CamScanner", contract))
	require.NoError(t, err)
	require.True(t, text.Recognized)
	require.Zero(t, text.LeftOut)
	require.Len(t, text.Pages, 4)
	require.Contains(t, text.Pages[0], "forty steel plates")
	saysContract(text.Pages[1])
	require.Contains(t, text.Pages[2], "CamScanner")
	saysContract(text.Pages[3])
	engine.MaxPages = 1
	text, err = read(pdf(t, "", typed, contract, contract))
	require.NoError(t, err)
	saysContract(text.Pages[1])
	require.Equal(t, 1, text.LeftOut, "one more than is allowed")
	engine.MaxPages = 10

	locked := pdf(t, "/ID [<00> <00>] /Encrypt << /Filter /Standard /V 1 /R 2 /P -44 /O <"+strings.Repeat("ab", 32)+"> /U <"+strings.Repeat("cd", 32)+"> >>", typed)
	var archive bytes.Buffer
	office := zip.NewWriter(&archive)
	_, _ = office.Create("word/document.xml")
	require.NoError(t, office.Close())
	// A hundred and forty megabytes in a file of less than one.
	var bomb bytes.Buffer
	require.NoError(t, (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&bomb, image.NewGray(image.Rect(0, 0, 12000, 12000))))
	require.Less(t, bomb.Len(), 2<<20)
	engine.MemoryMB = 160
	for name, file := range map[string]struct {
		content []byte
		problem error
	}{
		"with a password":  {locked, documents.ErrTextLocked},
		"broken PDF":       {[]byte("%PDF-1.4\nnothing of the kind"), documents.ErrTextBroken},
		"broken picture":   {contract[:300], documents.ErrTextBroken},
		"too heavy":        {bomb.Bytes(), documents.ErrTextBroken},
		"another type":     {archive.Bytes(), documents.ErrNoText},
		"larger than that": {bytes.Repeat([]byte("a"), 5<<20+1), documents.ErrTextTooLarge},
	} {
		_, err := read(file.content)
		require.ErrorIs(t, err, file.problem, name)
	}
	engine.MemoryMB = 1024
	text, err = read(contract)
	require.NoError(t, err, "and the next file is read as before")
	saysContract(text.Pages[0])

	text, err = read([]byte("Surat jalan\nbarang keluar"))
	require.NoError(t, err)
	require.Equal(t, documents.Text{Pages: []string{"Surat jalan\nbarang keluar"}}, text)
}

// standIns puts programs of our own in place of the real ones. Each is the body of a script.
func standIns(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if name == "tesseract" {
			body = `[ "$1" = --list-langs ] && { echo ind; echo eng; exit 0; }` + "\n" + body
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700))
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin") // for what the scripts use
}

// gone waits until a process has ended whose number a stand-in has written down.
func gone(t *testing.T, file string) {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		content, err := os.ReadFile(file)
		_, scanned := fmt.Sscan(string(content), &pid)
		return err == nil && scanned == nil
	}, 10*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		state, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		return err != nil || strings.Contains(string(state), ") Z ")
	}, 10*time.Second, 10*time.Millisecond, "process %d still runs", pid)
}

func TestAProgramThatNeverEnds(t *testing.T) {
	child := filepath.Join(t.TempDir(), "child")
	standIns(t, map[string]string{"tesseract": "trap '' TERM INT\nsleep 1000 &\necho $! > " + child + "\nwait"})
	setting := options(t)
	setting.Timeout = time.Second
	begun := time.Now()
	_, err := New(t.Context(), setting).Extract(t.Context(), "", bytes.NewReader(contract))
	require.ErrorIs(t, err, documents.ErrTextTooSlow)
	require.Less(t, time.Since(begun), 20*time.Second)
	gone(t, child) // with what it has started

	// The worker is asked to stop: that says nothing about the file.
	require.NoError(t, os.Remove(child))
	setting.Timeout = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err = New(t.Context(), setting).Extract(ctx, "", bytes.NewReader(contract))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, documents.IsTextProblem(err))
}

// TestTimeRunsOutForSomePages: what was read until then is kept.
func TestTimeRunsOutForSomePages(t *testing.T) {
	standIns(t, map[string]string{
		"pdftotext": `printf '\f\f\f' > own.txt`,
		"pdftoppm":  `echo x > page.png; [ "$2" = 1 ] || sleep 1000`,
		"tesseract": `echo "the first page" > read.txt`,
	})
	setting := options(t)
	setting.Timeout = 2 * time.Second
	text, err := New(t.Context(), setting).Extract(t.Context(), "", strings.NewReader("%PDF-1.4"))
	require.NoError(t, err)
	require.Equal(t, documents.Text{Pages: []string{"the first page\n", "", ""}, Recognized: true, LeftOut: 2}, text)
}

func TestProgramsLearnNothingAndSayNothing(t *testing.T) {
	t.Setenv("PG_DSN", "postgres://secret")
	seen := filepath.Join(t.TempDir(), "seen")
	standIns(t, map[string]string{"tesseract": "env > " + seen + "; pwd >> " + seen + "; ulimit -c >> " + seen + "\necho 'the salary of the director' >&2\nexit 1"})
	_, err := New(t.Context(), options(t)).Extract(t.Context(), "", bytes.NewReader(contract))
	require.ErrorIs(t, err, documents.ErrTextBroken)
	require.NotContains(t, err.Error(), "salary")
	environment, err := os.ReadFile(seen)
	require.NoError(t, err)
	require.Contains(t, string(environment), directory)
	require.NotContains(t, string(environment), "secret")
}

func TestFilesAreReadOneAtATime(t *testing.T) {
	dir := t.TempDir()
	standIns(t, map[string]string{"tesseract": "mkdir " + dir + "/busy || exit 1\nsleep 0.2\nrmdir " + dir + "/busy\necho read > read.txt"})
	engine := New(t.Context(), options(t))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			text, err := engine.Extract(t.Context(), "", bytes.NewReader(contract))
			if err != nil || text.Pages[0] != "read\n" {
				t.Errorf("text=%v err=%v", text, err)
			}
		})
	}
	wg.Wait()
}

func TestWithoutPrograms(t *testing.T) {
	standIns(t, map[string]string{"pdftotext": `printf 'Scanned by an app\f\f' > own.txt`})
	alone, _, _ := strings.Cut(os.Getenv("PATH"), ":")
	t.Setenv("PATH", alone)
	engine := New(t.Context(), options(t))
	require.Equal(t, []string{"pdftoppm", "tesseract (ind+eng)"}, engine.Missing())
	_, err := engine.Extract(t.Context(), "", bytes.NewReader(contract))
	require.ErrorIs(t, err, documents.ErrNoEngine)
	text, err := engine.Extract(t.Context(), "", strings.NewReader("%PDF-1.4"))
	require.NoError(t, err)
	require.Equal(t, 2, text.LeftOut, "what there is, is read, and the rest is counted")

	// Tesseract without the data of a language is as good as none.
	standIns(t, map[string]string{"tesseract": "echo read > read.txt"})
	setting := options(t)
	setting.Languages = "ind+eng+jpn"
	_, err = New(t.Context(), setting).Extract(t.Context(), "", bytes.NewReader(contract))
	require.ErrorIs(t, err, documents.ErrNoEngine)
}

// TestAWorkerThatIsKilled leaves no program behind, and the next one removes the copy of the document.
func TestAWorkerThatIsKilled(t *testing.T) {
	if dir := os.Getenv("KILLED_WORKER"); dir != "" { // this is the worker
		setting := options(t)
		setting.Dir = dir
		_, _ = New(t.Context(), setting).Extract(t.Context(), "", bytes.NewReader(contract))
		return
	}
	program := filepath.Join(t.TempDir(), "program")
	standIns(t, map[string]string{"tesseract": "echo $$ > " + program + "\nexec sleep 1000"})
	setting := options(t)
	worker := exec.Command(os.Args[0], "-test.run=^TestAWorkerThatIsKilled$") // #nosec G204 -- this test
	worker.Env = append(os.Environ(), "KILLED_WORKER="+setting.Dir)
	require.NoError(t, worker.Start())
	require.Eventually(t, func() bool { _, err := os.Stat(program); return err == nil }, 30*time.Second, 10*time.Millisecond)
	require.NoError(t, worker.Process.Signal(syscall.SIGKILL))
	_ = worker.Wait()
	gone(t, program)

	left := func() (names []string) {
		entries, err := os.ReadDir(setting.Dir)
		require.NoError(t, err)
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	require.Len(t, left(), 1, "a copy of the document")
	require.NoError(t, os.Mkdir(filepath.Join(setting.Dir, "of-somebody-else"), 0o700))
	engine := New(t.Context(), setting)
	require.NoError(t, engine.Tidy())
	require.Len(t, left(), 2, "another worker may be reading it")
	old := time.Now().Add(-setting.Timeout - 2*time.Minute)
	for _, name := range left() {
		require.NoError(t, os.Chtimes(filepath.Join(setting.Dir, name), old, old))
	}
	require.NoError(t, engine.Tidy())
	require.Equal(t, []string{"of-somebody-else"}, left())
}
