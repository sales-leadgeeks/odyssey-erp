//go:build integration

package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
)

// TestTheLogoOfACompany goes on its documents, and is for those who may change companies.
func TestTheLogoOfACompany(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		f.user("boss", company, "master.view", "master.edit", "org.edit")
		boss := f.signIn("boss")
		f.user("editor", company, "master.view", "master.edit") // changes what is of their company, not companies
		f.user("viewer", company, "master.view")
		f.user("stranger", other, "master.view", "master.edit", "org.edit")
		path := fmt.Sprintf("/masterdata/companies/%d", company)
		upload := func(c *sweepClient, content []byte) (int, string) {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			require.NoError(t, form.WriteField("csrf_token", c.csrf))
			part, err := form.CreateFormFile("logo", "logo.png")
			require.NoError(t, err)
			_, _ = part.Write(content)
			require.NoError(t, form.Close())
			w := c.sendAs(form.FormDataContentType(), http.MethodPost, path+"/logo", body.String())
			if w.Code == http.StatusSeeOther {
				return w.Code, page(c, w.Header().Get("Location"))
			}
			return w.Code, w.Body.String()
		}
		var drawn bytes.Buffer
		require.NoError(t, png.Encode(&drawn, image.NewRGBA(image.Rect(0, 0, 60, 20))))
		stored := func() string {
			return f.text(`SELECT COALESCE((SELECT kind||' '||uploaded_by FROM company_logos WHERE company_id=$1),'none')`, company)
		}
		head := func() letterhead.Head {
			h, err := letterhead.NewReader(f.pool).Of(t.Context(), company)
			require.NoError(t, err)
			return h
		}

		require.Empty(t, head().Logo)
		require.Equal(t, http.StatusNotFound, boss.do(http.MethodGet, path+"/logo", nil, nil).Code)
		for name, want := range map[string]int{"viewer": http.StatusForbidden, "stranger": http.StatusNotFound} {
			code, _ := upload(f.signIn(name), drawn.Bytes())
			require.Equal(t, want, code, name)
		}
		_, said := upload(f.signIn("editor"), drawn.Bytes())
		require.Contains(t, said, "only an organization administrator can change it")
		require.NotContains(t, said, `name="logo"`)
		_, said = upload(boss, []byte("<svg/>"))
		require.Contains(t, said, "has to be a PNG or JPEG")
		_, said = upload(boss, bytes.Repeat([]byte("x"), letterhead.Largest+1))
		require.Contains(t, said, "1 MB at most")
		require.Equal(t, "none", stored())

		_, said = upload(boss, drawn.Bytes())
		require.Contains(t, said, "The logo was saved")
		require.Contains(t, said, `src="`+path+`/logo"`)
		require.Contains(t, stored(), "image/png")
		w := f.signIn("viewer").do(http.MethodGet, path+"/logo", nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "image/png", w.Header().Get("Content-Type"))
		_, err := png.Decode(w.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, f.signIn("stranger").do(http.MethodGet, path+"/logo", nil, nil).Code)

		// On a document of this company, and not on one of another.
		paper := &htmlPDF{}
		renderer, err := ar.NewCreditNotePDFRenderer(paper, letterhead.NewReader(f.pool))
		require.NoError(t, err)
		_, err = renderer.Render(t.Context(), company, ar.ARCreditNoteWithDetails{})
		require.NoError(t, err)
		require.Contains(t, paper.html, "data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n"))[:10])
		require.Contains(t, paper.html, f.text(`SELECT name FROM companies WHERE id=$1`, company))
		_, err = renderer.Render(t.Context(), other, ar.ARCreditNoteWithDetails{})
		require.NoError(t, err)
		require.NotContains(t, paper.html, "data:image")

		_, said = boss.tell(path+"/logo/remove", nil)
		require.Contains(t, said, "The logo was removed")
		require.Equal(t, "none", stored())
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='company' AND entity_id=$1::text AND company_id=$2 AND action LIKE 'company.logo.%'`, fmt.Sprint(company), company))
	})
}
