package app

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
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
		"form with brackets":        {"/procurement/x", "application/x-www-form-urlencoded", "supplier_id[]=7"},
		"form":                      {"/procurement/x", "application/x-www-form-urlencoded", "supplier_id=7"},
		"form with charset":         {"/procurement/x", "application/x-www-form-urlencoded; charset=utf-8", "supplier_id=7"},
		"repeated form field":       {"/procurement/x", "application/x-www-form-urlencoded", "supplier_id=&supplier_id=+7"},
		"multipart":                 {"/procurement/x", "multipart/form-data; boundary=b", multipartBody},
		"query string":              {"/procurement/x?supplier_id=7", "application/x-www-form-urlencoded", "a=b"},
		"json":                      {"/procurement/x", "application/json", `{"supplier_id":7}`},
		"json sent as text":         {"/procurement/x", "text/plain", `{"supplier_id":7}`},
		"json without a type":       {"/procurement/x", "", `{"supplier_id":7}`},
		"json nested":               {"/procurement/x", "application/json", `{"lines":[{"note":"x"},{"supplier_id":7}]}`},
		"json after a nested value": {"/procurement/x", "application/json", `{"a":{"b":[1,[2]]},"supplier_id":7}`},
		"json in camel case":        {"/procurement/x", "application/json", `{"supplierId":7}`},
		"json in capitals":          {"/procurement/x", "application/json", `{"Supplier_ID":7}`},
		"json with a folded letter": {"/procurement/x", "application/json", `{"ſupplier_id":7}`},
		"json repeated":             {"/procurement/x", "application/json", `{"supplier_id":0,"supplier_id":7}`},
		"json with rubbish behind":  {"/procurement/x", "application/json", `{"supplier_id":7} }`},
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
	r := httptest.NewRequest(http.MethodPost, "/hr/checklists/x?asset_id=3", nil)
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

// TestRequestFieldsLeavesNothingUnread sends JSON as something else. Whatever
// requestFields does not see, the handler must not get either.
func TestRequestFieldsLeavesNothingUnread(t *testing.T) {
	junk := strings.Repeat("a", 11<<20)
	for name, tc := range map[string]struct{ method, contentType, body string }{
		"multipart without a boundary": {http.MethodPost, "multipart/form-data", `{"supplier_id":7}`},
		"another multipart":            {http.MethodPost, "multipart/mixed", `{"supplier_id":7}`},
		"json behind a long form":      {http.MethodPost, "application/x-www-form-urlencoded", junk + `{"supplier_id":7}`},
		"a form nobody parses":         {http.MethodDelete, "application/x-www-form-urlencoded", `{"supplier_id":7}`},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "/procurement/x", strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.contentType)
			collectFields(t, r)
			if body, _ := io.ReadAll(r.Body); len(body) != 0 {
				t.Fatalf("the handler can still read %d bytes", len(body))
			}
		})
	}
}

func TestRequestFieldsBoundsItsWork(t *testing.T) {
	var body strings.Builder
	body.WriteString(`{"lines":[`)
	for i := range 100_000 {
		fmt.Fprintf(&body, `{"supplier_id":%d},`, i+1)
	}
	body.WriteString(`{}]}`)
	// It takes a tenth of a second. The fastest of three counts, because other programs may
	// need the processor at the same time.
	fastest := time.Hour
	for range 3 {
		r := httptest.NewRequest(http.MethodPost, "/procurement/x", strings.NewReader(body.String()))
		start := time.Now()
		if _, err := requestFields(httptest.NewRecorder(), r); !errors.Is(err, errTooManyRecords) {
			t.Fatalf("err = %v", err)
		}
		if fastest = min(fastest, time.Since(start)); fastest < time.Second {
			return
		}
	}
	if fastest > 5*time.Second {
		t.Fatalf("took %s", fastest)
	}
}

// TestEveryRecordInAFormHasAnOwner reads the ids that handlers take out of
// forms and JSON from their source. A new one belongs into recordForms, or into
// otherFields with the reason. What is only read from the query string filters a
// list and needs no entry.
func TestEveryRecordInAFormHasAnOwner(t *testing.T) {
	reasons := map[string]bool{}
	for name, reason := range otherFields {
		module, field, scoped := strings.Cut(name, " ")
		if !scoped {
			module, field = "", name
		}
		if reason == "" {
			t.Errorf("no reason for %s", name)
		}
		reasons[module+" "+plainName(field)] = true
	}
	read := moduleFields(t, "../")
	if len(read) < 40 {
		t.Fatalf("found ids in %d modules only, the search no longer fits the code", len(read))
	}
	for module, names := range read {
		fields := map[string]string{}
		for _, form := range plainForms() {
			if slices.Contains(form.modules, module) {
				maps.Copy(fields, form.fields)
			}
		}
		for name := range names {
			plain := plainName(name)
			if fields[plain] == "" && !reasons[module+" "+plain] && !reasons[" "+plain] {
				t.Errorf("%s reads %q: which company does it belong to?", module, name)
			}
		}
	}
	for _, form := range recordForms {
		for name := range form.fields {
			if form.prefix == "/pos" && name != "terminal_id" {
				continue // read by Line.UnmarshalJSON and Ticket.UnmarshalJSON
			}
			if !slices.ContainsFunc(form.modules, func(m string) bool {
				for read := range read[m] {
					if plainName(read) == plainName(name) {
						return true
					}
				}
				return false
			}) {
				t.Errorf("no handler below %s reads %q", form.prefix, name)
			}
		}
	}
}

func TestTextThatCannotBeStoredIsRefused(t *testing.T) {
	send := func(method, target, contentType, body string) error {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		_, err := requestFields(httptest.NewRecorder(), r)
		return err
	}
	const form, object = "application/x-www-form-urlencoded", "application/json"
	for body, contentType := range map[string]string{"name=a%00b": form, "name=%ff": form, "a%00=1": form, `{"a":["b\u0000"]}`: object} {
		if err := send(http.MethodPost, "/projects", contentType, body); !errors.Is(err, errUnreadable) {
			t.Errorf("%s: %v", body, err)
		}
	}
	for body, contentType := range map[string]string{"name=%C3%A9%0A": form, `{"a":"é\n"}`: object} {
		if err := send(http.MethodPost, "/projects", contentType, body); err != nil {
			t.Errorf("%s: %v", body, err)
		}
	}
	handler := refuseUnreadable(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for target, want := range map[string]int{"/a?q=%00": 400, "/a?q=%ff": 400, "/a?q=%C3&q=%A9": 400, "/a%00": 400, "/a?q=%C3%A9": 204, "/a?q=%": 204} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != want {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
}
