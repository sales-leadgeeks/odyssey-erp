package http

import (
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/httprate"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// pdfExporter turns a page into a PDF. Without one the build has no PDFs.
type pdfExporter interface {
	Serve(w http.ResponseWriter, r *http.Request, page, filename string, data any)
}

// parseFilters reads which statement is asked for. What could be read is returned next to
// the errors, so that the form keeps it.
func parseFilters(r *http.Request) (consol.Filters, map[string]string) {
	q, problems := r.URL.Query(), map[string]string{}
	var f consol.Filters
	var err error
	if f.GroupID, err = strconv.ParseInt(q.Get("group"), 10, 64); err != nil || f.GroupID <= 0 {
		f.GroupID, problems["group"] = 0, "Grup tidak valid / Choose a group"
	}
	f.Period = strings.TrimSpace(q.Get("period"))
	if _, err := time.Parse("2006-01", f.Period); f.Period == "" {
		problems["period"] = "Periode wajib diisi / Enter a period"
	} else if err != nil {
		problems["period"] = "Format periode tidak valid / Write the period as 2026-01"
	}
	if list := strings.TrimSpace(q.Get("entities")); !strings.EqualFold(list, "all") {
		for _, part := range strings.Split(list, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil || id <= 0 {
				problems["entities"] = "Daftar entitas tidak valid / Write the entities as numbers with commas"
				break
			}
			if !slices.Contains(f.Entities, id) {
				f.Entities = append(f.Entities, id)
			}
		}
	}
	return f, problems
}

// refuse answers an export that cannot be made with the reason.
func refuse(w http.ResponseWriter, logger *slog.Logger, problems map[string]string, err error) bool {
	switch {
	case len(problems) > 0:
		shared.WriteHTTPError(w, http.StatusBadRequest, strings.Join(mapValues(problems), "; "))
	case err != nil:
		logger.Error("build consolidated statement", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusBadRequest, message(err))
	default:
		return false
	}
	return true
}

func mapValues(m map[string]string) []string {
	values := make([]string, 0, len(m))
	for _, v := range m {
		values = append(values, v)
	}
	slices.Sort(values)
	return values
}

// exportLimit lets a user export ten times a minute.
func exportLimit() func(http.Handler) http.Handler {
	return httprate.Limit(10, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			if user := strings.TrimSpace(sess.User()); user != "" {
				return "user:" + user, nil
			}
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			return "ip:" + r.RemoteAddr, nil
		}
		return "ip:" + host, nil
	}))
}
