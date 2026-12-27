// Package sample writes the files that the demonstration data names, so that they open.
package sample

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
)

// PDF returns a page with a heading and lines below it. Every page says that it is only a sample.
func PDF(title string, lines ...string) []byte {
	var text strings.Builder
	write := func(size, y int, line string) {
		line = strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(line)
		fmt.Fprintf(&text, "BT /F1 %d Tf 50 %d Td (%s) Tj ET\n", size, y, line)
	}
	y := 780
	for _, line := range wrap(title, 60) {
		write(16, y, line)
		y -= 22
	}
	y -= 10
	for _, line := range append(lines, "", "Contoh dari data demonstrasi, bukan dokumen yang sah.", "A sample of the demonstration data, not a valid document.") {
		for _, part := range wrap(line, 95) {
			write(10, y, part)
			y -= 15
		}
	}
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", text.Len(), text.String()),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, object := range objects {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	table := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, at := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", at)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, table)
	return out.Bytes()
}

func wrap(text string, width int) (lines []string) {
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && len(line)+1+len(word) > width {
			lines, line = append(lines, line), ""
		}
		line = strings.TrimSpace(line + " " + word)
	}
	return append(lines, line)
}

// Document stores a file where the application reads documents, and returns its key and checksum.
func Document(company int64, name string, content []byte) (key, sum string, err error) {
	dir := app.DocumentStorageDir(&app.Config{AppEnv: os.Getenv("APP_ENV"), DocumentStorageDir: os.Getenv("DOCUMENT_STORAGE_DIR")})
	key = fmt.Sprintf("company-%d/%s", company, name)
	digest := sha256.Sum256(content)
	return key, hex.EncodeToString(digest[:]), write(filepath.Join(dir, filepath.FromSlash(key)), content)
}

// BoardPack stores a file where the application reads board packs, and returns its path.
func BoardPack(id int64, content []byte) (string, error) {
	dir := os.Getenv("BOARD_PACK_STORAGE")
	if dir == "" {
		dir = filepath.Join("var", "boardpacks") // the default of the application
	}
	path := filepath.Join(dir, fmt.Sprintf("board-pack-%d.pdf", id))
	return path, write(path, content)
}

func write(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return os.WriteFile(path, content, 0o600)
}
