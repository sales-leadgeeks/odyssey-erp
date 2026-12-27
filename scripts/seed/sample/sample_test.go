package sample

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPDF: the page opens, and says that it is a sample. pdftotext reads it as a viewer does, where it is installed.
func TestPDF(t *testing.T) {
	content := PDF("Agreement (first) with a \\ and a title that is long enough to go on in a second line", "One line.")
	if !bytes.HasPrefix(content, []byte("%PDF-1.4\n")) || !bytes.HasSuffix(content, []byte("%%EOF\n")) {
		t.Fatalf("no PDF: %.40q", content)
	}
	program, err := exec.LookPath("pdftotext")
	if err != nil {
		return
	}
	file := filepath.Join(t.TempDir(), "x.pdf")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	text, err := exec.CommandContext(t.Context(), program, file, "-").CombinedOutput() // #nosec G204 -- a program of the test machine
	for _, want := range []string{"Agreement (first) with a \\", "second line", "One line.", "not a valid document"} {
		if err != nil || !strings.Contains(string(text), want) {
			t.Errorf("%v: %q is missing in %q", err, want, text)
		}
	}
}

// TestWhereFilesGo: below the directories that the application reads.
func TestWhereFilesGo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCUMENT_STORAGE_DIR", filepath.Join(dir, "documents"))
	t.Setenv("BOARD_PACK_STORAGE", filepath.Join(dir, "packs"))
	key, sum, err := Document(7, "docs/a.pdf", []byte("x"))
	if err != nil || key != "company-7/docs/a.pdf" || len(sum) != 64 {
		t.Fatalf("Document() = %q, %q, %v", key, sum, err)
	}
	path, err := BoardPack(3, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(dir, "documents", "company-7", "docs", "a.pdf"), path} {
		if _, err := os.Stat(file); err != nil {
			t.Error(err)
		}
	}
}
