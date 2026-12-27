package view

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/web"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
)

// stringify renders any value as a string, including named string types whose
// underlying kind is string.
func stringify(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// Engine renders HTML templates.
type Engine struct {
	templates map[string]*template.Template
	served    func(string) bool
}

// TemplateData contains values shared across templates.
type TemplateData struct {
	Title       string
	CSRFToken   string
	Flash       *shared.FlashMessage
	CurrentPath string
	Lang        string
	Data        any
	// Seen is what the record of a page for changing it was like when it was read. The form sends it back in the
	// field "seen", so that nobody undoes what a colleague has changed meanwhile (editPages in internal/app).
	Seen string

	served func(string) bool
	viewer Viewer
	files  func() *Files
}

// Files are the files of the record that a page shows, or nil. The table of internal/attachments says which pages have
// them; partials/documents/files.html shows them.
type Files struct {
	Action          string // where new ones are sent; those that there are come below it
	Items           []File
	MayChange       bool
	NeedsReason     bool // to take one off
	Failed          bool // they could not be read
	Classifications []FileClass
	Megabytes       float64
}

// File is one of them.
type File struct {
	ID   int64
	Name string
	Size int64
	By   string
	At   time.Time
	Gone bool // disposed of
}

// FileClass is what a new file can be classified as.
type FileClass struct {
	ID   int64
	Name string
}

// Files reads the files of the record, once a page asks for them.
func (d TemplateData) Files() *Files {
	if d.files == nil {
		return nil
	}
	return d.files()
}

// Once is different on every page that is shown. A form that posts at once sends it in the field "once", so that the
// same page is not carried out twice (shared.FirstTime).
func (TemplateData) Once() string { return rand.Text() }

// Menu is what the viewer of the page may open.
func (d TemplateData) Menu() []MenuGroup { return menuFor(d.CurrentPath, d.served, d.viewer) }

// Shortcuts are the pages for something new that the viewer may open.
func (d TemplateData) Shortcuts() []MenuItem {
	return slices.DeleteFunc(slices.Clone(shortcuts), func(item MenuItem) bool {
		return d.served != nil && !d.served("GET "+item.Path) || d.viewer != nil && !d.viewer.May(item.Opens, item.Needs)
	})
}

// Option configures an Engine.
type Option func(*engineOptions)

type engineOptions struct {
	pathAllowed func(string) bool
}

// moment reads the kinds of dates and times that pages are given. Zero means none.
func moment(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case *time.Time:
		if t != nil {
			return *t
		}
	case pgtype.Timestamptz:
		if t.Valid {
			return t.Time
		}
	case pgtype.Date:
		if t.Valid {
			return t.Time
		}
	}
	return time.Time{}
}

// formatDate leaves out the time of a value that is a day.
func formatDate(v any) string {
	if t := moment(v); t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return formatMoment(v, "02 Jan 2006")
	}
	return formatLocal(v, "02 Jan 2006 15:04")
}

// formatLocal writes a moment as the clocks of the business show it, wherever the server is.
func formatLocal(v any, layout string) string {
	t := moment(v)
	if t.IsZero() {
		return ""
	}
	return t.In(shared.BusinessLocation).Format(layout)
}

// formatSize writes the size of a file.
func formatSize(bytes int64) string {
	switch {
	case bytes >= 1<<20:
		return strconv.FormatFloat(float64(bytes)/(1<<20), 'f', 1, 64) + " MB"
	case bytes >= 1<<10:
		return strconv.FormatInt(bytes>>10, 10) + " KB"
	}
	return strconv.FormatInt(bytes, 10) + " B"
}

func formatMoment(v any, layout string) string {
	t := moment(v)
	if t.IsZero() {
		return ""
	}
	return t.Format(layout)
}

// WithPathAllowed sets the predicate behind the pathAllowed template function,
// which templates use to leave out links to routes the active release profile
// answers with 404. It gets a path, or a method and a pattern: "GET /payroll/{id}". Without it every
// path is allowed.
func WithPathAllowed(allowed func(path string) bool) Option {
	return func(o *engineOptions) { o.pathAllowed = allowed }
}

// numberOf reads an amount of any type that pages get, 0 for none.
func numberOf(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case *float64:
		if n != nil {
			return *n
		}
	case int:
		return float64(n)
	case int32:
		return float64(n)
	case int64:
		return float64(n)
	case pgtype.Numeric:
		f, _ := n.Float64Value()
		return f.Float64
	case string:
		f, _ := shared.ParseAmount(n)
		return f
	case *string:
		if n != nil {
			return numberOf(*n)
		}
	case fmt.Stringer: // exact amounts
		f, _ := shared.ParseAmount(n.String())
		return f
	}
	// A type of its own that is a number, such as an amount in rupiah.
	n := reflect.ValueOf(v)
	if n.Kind() == reflect.Pointer && !n.IsNil() {
		n = n.Elem()
	}
	switch {
	case n.CanInt():
		return float64(n.Int())
	case n.CanFloat():
		return n.Float()
	}
	return 0
}

// NewEngine parses templates at build-time.
func NewEngine(opts ...Option) (*Engine, error) {
	var options engineOptions
	for _, opt := range opts {
		opt(&options)
	}
	printer := message.NewPrinter(language.Indonesian)
	funcMap := template.FuncMap{
		"seq": func(start, end int) []int {
			values := make([]int, 0)
			for i := start; i <= end; i++ {
				values = append(values, i)
			}
			return values
		},
		"formatDate":     formatDate,
		"formatDateTime": func(v any) string { return formatLocal(v, "02 Jan 2006 15:04") },
		"formatTime":     func(v any) string { return formatMoment(v, "15:04") },
		"formatSize":     formatSize,
		"formatDecimal":  func(v any) string { return printer.Sprintf("%.2f", numberOf(v)) },
		// dict passes several values to a part: name, value, name, value.
		"dict": func(pairs ...any) (map[string]any, error) {
			if len(pairs)%2 != 0 {
				return nil, errors.New("dict: a name without a value")
			}
			values := make(map[string]any, len(pairs)/2)
			for i := 0; i < len(pairs); i += 2 {
				name, ok := pairs[i].(string)
				if !ok {
					return nil, errors.New("dict: names are texts")
				}
				values[name] = pairs[i+1]
			}
			return values, nil
		},
		// plainNumber is for the value of an input: 1250.5, whatever the language.
		"plainNumber":    func(v any) string { return strconv.FormatFloat(numberOf(v), 'f', -1, 64) },
		"formatQuantity": func(v any) string { return printer.Sprint(number.Decimal(numberOf(v), number.MaxFractionDigits(4))) },
		"formatCurrency": func(currency string, v any) string { return printer.Sprintf("%s %.2f", currency, numberOf(v)) },
		"toFloat": func(v any) float64 {
			if n, ok := v.(pgtype.Numeric); ok {
				f, _ := n.Float64Value()
				return f.Float64
			}
			if f, ok := v.(float64); ok {
				return f
			}
			return 0
		},
		// once is a key for a form that must do its work only once, however often it is sent.
		"once": uuid.NewString,
		"formatUUID": func(u any) string {
			if uid, ok := u.(pgtype.UUID); ok {
				if !uid.Valid {
					return ""
				}
				return uuid.UUID(uid.Bytes).String()
			}
			return fmt.Sprintf("%v", u)
		},
		"formatDateInput":     func(v any) string { return formatMoment(v, time.DateOnly) },
		"formatDateTimeInput": func(v any) string { return formatLocal(v, "2006-01-02T15:04") },
		"formatDatePtr":       func(v any) string { return formatMoment(v, "02 Jan 2006") },

		"val": func(v any) any {
			if v == nil {
				return nil
			}
			// actually let's use reflect
			val := reflect.ValueOf(v)
			if val.Kind() == reflect.Pointer {
				if val.IsNil() {
					return nil
				}
				return val.Elem().Interface()
			}
			return v
		},
		"eqStr": func(a, b any) bool {
			valA := a
			valB := b

			// Quick reflection to dereference
			if a != nil {
				va := reflect.ValueOf(a)
				if va.Kind() == reflect.Pointer && !va.IsNil() {
					valA = va.Elem().Interface()
				}
			}
			if b != nil {
				vb := reflect.ValueOf(b)
				if vb.Kind() == reflect.Pointer && !vb.IsNil() {
					valB = vb.Elem().Interface()
				}
			}

			return fmt.Sprintf("%v", valA) == fmt.Sprintf("%v", valB)
		},

		"deref": func(s *string) string {
			if s == nil {
				return ""
			}
			return *s
		},
		"isNegative": func(v any) bool {
			if n, ok := v.(pgtype.Numeric); ok {
				f, _ := n.Float64Value()
				return f.Float64 < 0
			}
			if f, ok := v.(float64); ok {
				return f < 0
			}
			if i, ok := v.(int64); ok {
				return i < 0
			}
			return false
		},
		"now": func() time.Time {
			return time.Now()
		},
		"countByStatus": func(items interface{}, status string) int {
			count := 0
			if items == nil {
				return count
			}
			// Use reflection to handle different types
			return count
		},
		"sub": func(a, b int) int {
			return a - b
		},
		"subf": func(a, b float64) float64 {
			return a - b
		},
		"add": func(a, b int) int {
			return a + b
		},
		"addf": func(a, b float64) float64 {
			return a + b
		},
		"mul": func(a, b int) int {
			return a * b
		},
		"mulf": func(a, b float64) float64 {
			return a * b
		},
		"div": func(a, b int) int {
			if b == 0 {
				return 0
			}
			return a / b
		},
		"divf": func(a, b float64) float64 {
			if b == 0 {
				return 0
			}
			return a / b
		},
		// lower/upper take any value rather than string: Go templates do not
		// convert a named string type (ap.APInvoiceStatus, orders.Status, ...)
		// to its underlying string when binding a func(string) parameter, so a
		// typed status passed to these helpers fails at execution time.
		"lower": func(v any) string { return strings.ToLower(stringify(v)) },
		"upper": func(v any) string { return strings.ToUpper(stringify(v)) },
		"default": func(val, def string) string {
			if strings.TrimSpace(val) == "" {
				return def
			}
			return val
		},
		"pathAllowed": func(path string) bool {
			return options.pathAllowed == nil || options.pathAllowed(path)
		},
		"isActive": func(currentPath, href string) bool {
			if currentPath == href {
				return true
			}
			if href != "/" && strings.HasPrefix(currentPath, href) {
				return true
			}
			return false
		},
	}

	base, err := template.New("root").Funcs(funcMap).ParseFS(web.Templates,
		"templates/layouts/*.html",
		"templates/partials/*.html",
		"templates/partials/*/*.html",
	)
	if err != nil {
		return nil, err
	}

	patterns := []string{
		"templates/pages/*.html",
		"templates/pages/*/*.html",
		"templates/pages/*/*/*.html",
	}

	templates := make(map[string]*template.Template)
	for _, pattern := range patterns {
		matches, err := fs.Glob(web.Templates, pattern)
		if err != nil {
			return nil, err
		}
		sort.Strings(matches)
		for _, match := range matches {
			clone, err := base.Clone()
			if err != nil {
				return nil, err
			}
			if _, err := clone.ParseFS(web.Templates, match); err != nil {
				return nil, err
			}
			name := strings.TrimPrefix(match, "templates/")
			templates[name] = clone
		}
	}

	if len(templates) == 0 {
		return nil, fmt.Errorf("no page templates found")
	}

	return &Engine{templates: templates, served: options.pathAllowed}, nil
}

// Part executes a partial as the page uses it, for a page that gets one of its parts anew.
func (e *Engine) Part(page, part string, data any) (template.HTML, error) {
	tpl, ok := e.templates[page]
	if !ok {
		return "", fmt.Errorf("template %s not found", page)
	}
	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, part, data); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil // #nosec G203 -- the template has escaped it
}

// Render executes a named template with TemplateData, responding with 200.
func (e *Engine) Render(w http.ResponseWriter, name string, data TemplateData) error {
	return e.RenderStatus(w, name, data, http.StatusOK)
}

// RenderStatus executes a named template and responds with the given status.
//
// The body is rendered into a buffer before anything is written, so callers
// must not set the status themselves: doing so commits the response on the
// first write and a template failure part-way through would then be served as
// a success with truncated or empty HTML.
//
// When this returns a non-nil error, nothing has been written to w and the
// caller is free to send an error response instead.
func (e *Engine) RenderStatus(w http.ResponseWriter, name string, data TemplateData, status int) error {
	if e == nil {
		return fmt.Errorf("template engine not initialised")
	}
	tpl, ok := e.templates[name]
	if !ok {
		return fmt.Errorf("template %s not found", name)
	}
	data.served, data.viewer = e.served, viewerOf(w)
	if record := writerAs[interface{ Seen() string }](w); record != nil {
		data.Seen = record.Seen()
	}
	if record := writerAs[interface{ Files() *Files }](w); record != nil {
		data.files = record.Files
	}
	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, name, data); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	// The response is committed at this point. A write failure here means the
	// client went away, which no caller can act on, so it is not reported.
	_, _ = buf.WriteTo(w)
	return nil
}
