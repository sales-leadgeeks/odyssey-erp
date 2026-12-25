package shared

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// FormBody lets a page and other programs send the same request: the page as a form, the others as JSON. The
// handler reads a form in both cases.
type FormBody struct {
	Names   []string          // the fields; JSON may write warehouse_id as WarehouseID
	Amounts []string          // those of them that are numbers with decimals
	Lists   map[string]string // lists of objects and what their fields begin with in the form: "lines" → "line_"
}

// SentAsForm says that a page has sent the request.
func SentAsForm(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
}

// Middleware turns a JSON body into the fields of the form. It refuses an id that cannot be read: left out, it
// would mean something else than what was sent.
func (b FormBody) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !SentAsForm(r) {
			if err := b.readJSON(r); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
		}
		_ = r.PostFormValue("") // parses the form
		for _, name := range b.Names {
			if !strings.HasSuffix(name, "_id") {
				continue
			}
			for _, raw := range r.PostForm[name] {
				if raw = strings.TrimSpace(raw); raw != "" && raw != "0" && FormID(raw) == 0 {
					http.Error(w, "invalid "+name, http.StatusBadRequest)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// FormID reads the id of a record; 0 is none.
func FormID(raw string) int64 {
	id, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return id
}

func (b FormBody) readJSON(r *http.Request) error {
	body := map[string]any{}
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) { // a step needs no body
		return err
	}
	values := url.Values{}
	for name, value := range body {
		if prefix, rows := b.list(name, value); prefix != "" {
			if err := b.readList(values, prefix, rows); err != nil {
				return err
			}
			continue
		}
		if known, ok := b.known("", name); ok && value != nil {
			values.Set(known, b.written(known, value))
		}
	}
	if key := r.Header.Get("Idempotency-Key"); values.Get("idempotency_key") == "" && key != "" {
		values.Set("idempotency_key", key)
	}
	r.PostForm, r.Form = values, values
	return nil
}

func (b FormBody) list(name string, value any) (string, []any) {
	rows, ok := value.([]any)
	for list, prefix := range b.Lists {
		if ok && plainName(name) == plainName(list) {
			return prefix, rows
		}
	}
	return "", nil
}

// readList gives every field of a list as many values as the list has rows.
func (b FormBody) readList(values url.Values, prefix string, rows []any) error {
	for i, row := range rows {
		fields, ok := row.(map[string]any)
		if !ok {
			return errors.New("a list of something else than objects")
		}
		for _, name := range b.Names {
			if strings.HasPrefix(name, prefix) {
				values[name] = append(values[name], "")
			}
		}
		for name, value := range fields {
			if known, ok := b.known(prefix, name); ok && value != nil {
				values[known][i] = b.written(known, value)
			}
		}
	}
	return nil
}

func plainName(name string) string { return strings.ToLower(strings.ReplaceAll(name, "_", "")) }

func (b FormBody) known(prefix, name string) (string, bool) {
	i := slices.IndexFunc(b.Names, func(known string) bool { return plainName(known) == plainName(prefix+name) })
	if i < 0 {
		return "", false
	}
	return b.Names[i], true
}

// written is a value of JSON as somebody would type it: for an amount 1e0 is 1, and 0.30000000000000004 is
// 0.3. An id stays as it was sent, and as the check of its company has read it.
func (b FormBody) written(name string, value any) string {
	switch value.(type) {
	case map[string]any, []any: // is a text to the handler
		text, _ := json.Marshal(value)
		return string(text)
	}
	n, ok := value.(json.Number)
	if !ok || !slices.Contains(b.Amounts, name) {
		return fmt.Sprint(value)
	}
	f, err := n.Float64()
	if err != nil {
		return n.String()
	}
	text := strings.TrimRight(strconv.FormatFloat(f, 'f', 10, 64), "0")
	return strings.TrimSuffix(text, ".")
}
