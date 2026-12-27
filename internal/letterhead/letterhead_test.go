package letterhead

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"html/template"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func picture(t *testing.T, width, height int, encode func(*bytes.Buffer, image.Image) error) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(1, 1, color.RGBA{200, 10, 10, 255})
	var out bytes.Buffer
	require.NoError(t, encode(&out, img))
	return out.Bytes()
}

func asPNG(out *bytes.Buffer, img image.Image) error  { return png.Encode(out, img) }
func asJPEG(out *bytes.Buffer, img image.Image) error { return jpeg.Encode(out, img, nil) }

func TestDrawTakesPicturesOnly(t *testing.T) {
	small := picture(t, 40, 20, asPNG)
	// The head of a small file says that it is 60,000 pixels wide and high.
	bomb := bytes.Clone(small)
	binary.BigEndian.PutUint32(bomb[16:], 60000)
	binary.BigEndian.PutUint32(bomb[20:], 60000)
	binary.BigEndian.PutUint32(bomb[29:], crc32.ChecksumIEEE(bomb[12:29]))
	photo := picture(t, 40, 20, asJPEG)
	secret := append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x0F}, append([]byte("GPS -6.2,106"), photo[2:]...)...) // where it was taken
	secret[5] = byte(2 + len("GPS -6.2,106"))

	for name, c := range map[string]struct {
		content []byte
		kind    string
		says    string
	}{
		"a PNG":                       {small, "image/png", ""},
		"a JPEG":                      {photo, "image/jpeg", ""},
		"a JPEG that knows its place": {secret, "image/jpeg", ""},
		"more behind the picture":     {append(bytes.Clone(small), "<script>alert(1)</script>"...), "image/png", ""},
		"nothing":                     {nil, "", "Choose a file"},
		"a drawing with a script":     {[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), "", "has to be a PNG or JPEG"},
		"a page":                      {[]byte("<html>"), "", "has to be a PNG or JPEG"},
		"a picture that is cut off":   {small[:len(small)-30], "", "is damaged"},
		"one that fills the memory":   {bomb, "", "this one has 60000 x 60000"},
		"a wide one":                  {picture(t, 1601, 2, asPNG), "", "1600 x 1600 pixels at most"},
		"a JPEG in many passes":       {append(bytes.Clone(photo), bytes.Repeat([]byte{0xFF, 0xDA}, 64)...), "", "too intricate"},
		"a large file":                {make([]byte, Largest+1), "", "1 MB at most"},
	} {
		t.Run(name, func(t *testing.T) {
			logo, err := Draw(c.content)
			if c.says != "" {
				require.ErrorContains(t, err, c.says)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.kind, logo.Kind)
			require.NotContains(t, string(logo.Content), "GPS")
			require.NotContains(t, string(logo.Content), "script")
			size, _, err := image.DecodeConfig(bytes.NewReader(logo.Content))
			require.NoError(t, err)
			require.Equal(t, image.Config{Width: 40, Height: 20}, image.Config{Width: size.Width, Height: size.Height})
		})
	}
}

func TestEveryDocumentHasTheHead(t *testing.T) {
	for _, name := range []string{"business_document_pdf.html", "sales_order_pdf.html", "ar_credit_note_pdf.html", "ap_debit_note_pdf.html", "payroll_payslip_pdf.html"} {
		tpl, err := Parse(name)
		require.NoError(t, err)
		require.Contains(t, tpl.Lookup(name).Tree.Root.String(), `{{template "letterhead" .Head}}`, name)
		require.NotContains(t, tpl.Lookup(name).Tree.Root.String(), "Odyssey", name)
		var out strings.Builder
		require.NoError(t, tpl.ExecuteTemplate(&out, "letterhead", Head{Name: "PT <Contoh>", Address: []string{"Jl. Satu"}, TaxID: "01", Logo: template.URL("data:image/png;base64,AAAA")}))
		require.Contains(t, out.String(), `<img src="data:image/png;base64,AAAA"`)
		require.Contains(t, out.String(), "PT &lt;Contoh&gt;")
	}
}
