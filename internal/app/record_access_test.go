package app

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func collectFields(t *testing.T, r *http.Request) map[string][]int64 {
	t.Helper()
	fields, err := requestFields(httptest.NewRecorder(), r)
	if err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestRequestFieldsFindsWhatAHandlerWouldRead(t *testing.T) {
	const multipartBody = "--b\r\nContent-Disposition: form-data; name=\"supplier_id\"\r\n\r\n7\r\n--b--\r\n"
	supplier := ownedBy("suppliers")
	for name, tc := range map[string]struct{ target, contentType, body string }{
		"form":                      {"/x", "application/x-www-form-urlencoded", "supplier_id=7"},
		"form with charset":         {"/x", "application/x-www-form-urlencoded; charset=utf-8", "supplier_id=7"},
		"repeated form field":       {"/x", "application/x-www-form-urlencoded", "supplier_id=&supplier_id=+7"},
		"multipart":                 {"/x", "multipart/form-data; boundary=b", multipartBody},
		"query string":              {"/x?supplier_id=7", "application/x-www-form-urlencoded", "a=b"},
		"json":                      {"/x", "application/json", `{"supplier_id":7}`},
		"json sent as text":         {"/x", "text/plain", `{"supplier_id":7}`},
		"json without a type":       {"/x", "", `{"supplier_id":7}`},
		"json nested":               {"/x", "application/json", `{"lines":[{"note":"x"},{"supplier_id":7}]}`},
		"json after a nested value": {"/x", "application/json", `{"a":{"b":[1,[2]]},"supplier_id":7}`},
		"json in camel case":        {"/x", "application/json", `{"supplierId":7}`},
		"json in capitals":          {"/x", "application/json", `{"Supplier_ID":7}`},
		"json with a folded letter": {"/x", "application/json", `{"ſupplier_id":7}`},
		"json repeated":             {"/x", "application/json", `{"supplier_id":0,"supplier_id":7}`},
		"json with rubbish behind":  {"/x", "application/json", `{"supplier_id":7} }`},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.contentType)
			if got := collectFields(t, r)[supplier]; !slices.Equal(got, []int64{7}) {
				t.Fatalf("suppliers = %v", got)
			}
			if tc.body[0] == '{' {
				if body, _ := io.ReadAll(r.Body); string(body) != tc.body {
					t.Fatalf("the handler gets %q", body)
				}
			}
		})
	}
	r := httptest.NewRequest(http.MethodGet, "/hr/x?asset_id=3", nil)
	if got := collectFields(t, r)[ownedBy("fixed_assets")]; !slices.Equal(got, []int64{3}) {
		t.Fatalf("a field means what it means under the path, got %v", got)
	}
}

func TestRequestFieldsRefusesABodyItCannotRead(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(strings.Repeat(" ", maxRecordBody+1)))
	if _, err := requestFields(httptest.NewRecorder(), r); err == nil {
		t.Fatal("expected an error")
	}
}

// TestEveryRecordInAFormHasAnOwner reads the names that handlers take ids from
// out of their source. A new one belongs into recordFields, or into
// otherFields with the reason.
func TestEveryRecordInAFormHasAnOwner(t *testing.T) {
	read := regexp.MustCompile(`(?:FormValue|Form\.Get|Query\(\)\.Get)\("(\w+)"\)|Form\["(\w+)"\]|\(r(?:\.PostForm)?, *"(\w+)"`)
	tag := regexp.MustCompile(`json:"(\w+)`)
	pathParam := regexp.MustCompile(`(?:URLParam|ParamID|pathID)\(r, *"(\w+)"`)
	recordName := regexp.MustCompile(`(?:_id|Id|ID)s?$`)
	plain := func(name string) string { return strings.ReplaceAll(strings.ToLower(name), "_", "") }
	known := func(name string) bool {
		for other := range otherFields {
			if plain(other) == plain(name) {
				return true
			}
		}
		return slices.ContainsFunc(recordFields, func(f recordField) bool {
			return f.prefix == "" && slices.Contains(strings.Fields(strings.ReplaceAll(f.names, "_", "")), plain(name))
		})
	}
	byPrefix := func(name string) bool {
		return slices.ContainsFunc(recordFields, func(f recordField) bool {
			return slices.Contains(strings.Fields(strings.ReplaceAll(f.names, "_", "")), plain(name))
		})
	}
	sources, decodes := map[string][]string{}, map[string]bool{}
	err := filepath.WalkDir("../", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "sqlc") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		module := filepath.Dir(path)
		sources[module] = append(sources[module], string(source))
		if strings.Contains(string(source), "json.NewDecoder(r.Body)") || strings.Contains(string(source), "MaxBytesReader(w, r.Body, 2*") || strings.Contains(string(source), "DecodeJSON(r") {
			decodes[module] = true
		}
		return nil
	})
	seen := map[string]bool{}
	for module, files := range sources {
		for _, source := range files {
			names := read.FindAllStringSubmatch(pathParam.ReplaceAllString(source, ""), -1)
			if decodes[module] {
				names = append(names, tag.FindAllStringSubmatch(source, -1)...)
			}
			for _, match := range names {
				name := strings.Join(match[1:], "")
				if !recordName.MatchString(name) || seen[module+name] {
					continue
				}
				seen[module+name] = true
				if !known(name) && !byPrefix(name) {
					t.Errorf("%s reads %q: which company does it belong to?", module, name)
				}
			}
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) < 80 {
		t.Fatalf("found only %d names, the search no longer fits the code", len(seen))
	}
}
