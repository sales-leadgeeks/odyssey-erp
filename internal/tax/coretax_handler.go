package tax

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const coretaxPath = "/tax/coretax"

func (s *SettingsHandler) mountCoretax(r chi.Router) {
	allow := s.h.rbac.RequireAny
	r.With(allow(shared.PermTaxView, shared.PermTaxReportExport)).Get("/coretax", s.coretax)
	r.With(allow(shared.PermTaxReportExport)).Get("/coretax/files/{id}", s.coretaxFile("faktur-keluaran-%d.xml", s.repo.InvoiceFileContent))
	r.With(allow(shared.PermTaxConfigManage)).Get("/coretax/templates/{id}", s.coretaxFile("templat-coretax-%d.xml", func(ctx context.Context, _, id int64) (string, error) { return s.repo.TemplateContent(ctx, id) }))
	r.Group(func(r chi.Router) {
		r.Use(allow(shared.PermTaxReportExport))
		r.Post("/coretax/files", s.coretaxChange(func(r *http.Request, company, actor int64) (string, error) {
			_, err := s.repo.WriteInvoiceFile(r.Context(), company, coretaxPeriod(r), actor)
			return "Berkas dibuat; unduh dan impor ke Coretax / The file was written; download it and import it into Coretax", err
		}))
		r.Post("/coretax/files/{id}/withdraw", s.coretaxChange(func(r *http.Request, company, actor int64) (string, error) {
			return "Berkas dibatalkan; fakturnya masuk ke berkas berikutnya / The file was withdrawn; its invoices go into the next one", s.repo.WithdrawInvoiceFile(r.Context(), company, actor, pathID(r), r.PostFormValue("reason"))
		}))
		r.Post("/coretax/documents/{id}/replaced", s.coretaxChange(func(r *http.Request, company, actor int64) (string, error) {
			return "Dicatat: faktur pajaknya sudah diganti atau dibatalkan di Coretax / Noted: the tax invoice was replaced or cancelled in Coretax", s.repo.MarkReplaced(r.Context(), company, actor, pathID(r), r.PostFormValue("now"))
		}))
		r.Post("/coretax/numbers", s.coretaxChange(func(r *http.Request, company, actor int64) (string, error) {
			stored, voided, err := s.repo.EnterNumbers(r.Context(), company, coretaxPeriod(r), actor, r.PostFormValue("numbers"), r.PostFormValue("replace") == "1")
			indonesian, english := fmt.Sprintf("%d nomor disimpan", stored), fmt.Sprintf("%d numbers were stored", stored)
			if len(voided) > 0 {
				list := shared.CleanText(strings.Join(voided, ", "), 200)
				indonesian, english = indonesian+". Sudah dibatalkan di sini, jadi batalkan juga di Coretax: "+list, english+". Voided here, so cancel them in Coretax as well: "+list
			}
			return indonesian + " / " + english, err
		}))
	})
	r.Group(func(r chi.Router) {
		r.Use(allow(shared.PermTaxConfigManage))
		r.Post("/coretax/buyers", s.coretaxChange(func(r *http.Request, company, actor int64) (string, error) {
			customer, _ := strconv.ParseInt(r.PostFormValue("customer_id"), 10, 64)
			return "Data pembeli disimpan / The data of the buyer was saved", s.repo.SetBuyer(r.Context(), company, actor, Buyer{CustomerID: customer, Kind: r.PostFormValue("kind"), Number: r.PostFormValue("identity_number"), NITKU: r.PostFormValue("nitku"), Country: r.PostFormValue("country")})
		}))
		r.Post("/coretax/invoices", s.coretaxChange(func(r *http.Request, company, actor int64) (string, error) {
			invoice, _ := strconv.ParseInt(r.PostFormValue("invoice_id"), 10, 64)
			return "Faktur disimpan / The invoice was saved", s.repo.SetInvoiceDetails(r.Context(), company, actor, invoice, r.PostFormValue("transaction_code"), r.PostFormValue("description"), r.PostFormValue("service") == "1")
		}))
		r.Post("/coretax/products", s.coretaxChange(func(r *http.Request, company, actor int64) (string, error) {
			var products []ProductCode
			codes, services := r.PostForm["code"], r.PostForm["service"]
			for i, text := range r.PostForm["product_id"] {
				id, err := strconv.ParseInt(text, 10, 64)
				if err != nil || i >= len(codes) || i >= len(services) {
					return "", ErrInvalidInput
				}
				products = append(products, ProductCode{ID: id, Code: codes[i], Service: services[i] == "1"})
			}
			return "Kode barang disimpan / The codes of the products were saved", s.repo.SetProductCodes(r.Context(), company, actor, products)
		}))
		r.Post("/coretax/units", s.coretaxChange(sharedOnly(func(r *http.Request, company, actor int64) (string, error) {
			codes := map[int64]string{}
			for i, text := range r.PostForm["unit_id"] {
				id, _ := strconv.ParseInt(text, 10, 64)
				if values := r.PostForm["code"]; i < len(values) {
					codes[id] = values[i]
				}
			}
			return "Kode satuan disimpan / The codes of the units were saved", s.repo.SetUnitCodes(r.Context(), company, actor, codes)
		})))
		r.Post("/coretax/templates", s.coretaxChange(sharedOnly(s.addTemplate)))
		for _, step := range []string{"review", "delete"} {
			r.Post("/coretax/templates/{id}/"+step, s.coretaxChange(sharedOnly(func(r *http.Request, company, actor int64) (string, error) {
				return map[string]string{"review": "Templat berlaku / The template holds now", "delete": "Templat dihapus / The template was deleted"}[step], s.repo.ReviewTemplate(r.Context(), company, actor, pathID(r), step == "review")
			})))
		}
	})
}

type coretaxStep func(r *http.Request, company, actor int64) (string, error)

// sharedOnly refuses a change to what every company uses by somebody who may only change a company.
func sharedOnly(step coretaxStep) coretaxStep {
	return func(r *http.Request, company, actor int64) (string, error) {
		if !mdshared.ScopeFrom(r.Context()).Shared {
			return "", mdshared.ErrSharedRecord
		}
		return step(r, company, actor)
	}
}

func coretaxPeriod(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.FormValue("period_id"), 10, 64)
	return id
}

func (s *SettingsHandler) coretaxChange(step coretaxStep) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		done, err := step(r, taxCompanyID(r), taxActorID(r))
		if err != nil {
			s.coretaxPage(w, r, err)
			return
		}
		if session := shared.SessionFromContext(r.Context()); session != nil {
			session.AddFlash(shared.FlashMessage{Kind: "success", Message: done})
		}
		path := coretaxPath
		if period := coretaxPeriod(r); period > 0 {
			path += "?period_id=" + strconv.FormatInt(period, 10)
		}
		http.Redirect(w, r, path, http.StatusSeeOther)
	}
}

func (s *SettingsHandler) addTemplate(r *http.Request, _, actor int64) (string, error) {
	day, err := from(r, "template_from")
	if err != nil {
		return "", err
	}
	file, _, err := r.FormFile("template")
	if err != nil {
		return "", invalid("Pilih berkas resminya, paling besar 2 MB", "Choose the official file, at most 2 MB")
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, 2<<20+1))
	if err != nil {
		return "", err
	}
	if len(content) == 0 || len(content) > 2<<20 {
		return "", invalid("Pilih berkas resminya, paling besar 2 MB", "Choose the official file, at most 2 MB")
	}
	return "Templat disimpan; orang lain harus meninjaunya / The template was saved; somebody else has to review it", s.repo.AddTemplate(r.Context(), taxCompanyID(r), NewTemplate{Version: strings.TrimSpace(r.PostFormValue("version")), SourceURL: strings.TrimSpace(r.PostFormValue("source_url")), Rate: strings.TrimSpace(r.PostFormValue("vat_rate")), From: day, Content: content, ActorID: actor})
}

func (s *SettingsHandler) coretax(w http.ResponseWriter, r *http.Request) { s.coretaxPage(w, r, nil) }

// coretaxPage shows what waits for a number, and after a mistake what was wrong.
func (s *SettingsHandler) coretaxPage(w http.ResponseWriter, r *http.Request, wrong error) {
	ctx, company := r.Context(), taxCompanyID(r)
	periods, err := s.h.service.Periods(ctx, company)
	period := coretaxPeriod(r)
	if period == 0 && len(periods) > 0 {
		period = periods[0].ID
	}
	var page CoretaxPage
	if err == nil {
		page, err = s.repo.Coretax(ctx, company, period)
	}
	granted, err2 := s.h.rbac.Granted(r)
	if err := errors.Join(err, err2); err != nil {
		s.h.logger.Error("coretax", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	holds := map[string]bool{}
	for _, permission := range granted {
		holds[permission] = true
	}
	data := map[string]any{"Page": page, "Periods": periods, "PeriodID": period, "Codes": TransactionCodes, "Kinds": BuyerKinds, "User": taxActorID(r), "Numbers": "",
		"Manages": holds[shared.PermTaxConfigManage], "Exports": holds[shared.PermTaxReportExport], "Shares": holds[shared.PermTaxConfigManage] && mdshared.ScopeFrom(ctx).Shared}
	status := http.StatusOK
	if wrong != nil {
		status = http.StatusBadRequest
		data["Problem"], data["Numbers"] = shared.UserMessage(wrong), r.PostFormValue("numbers")
		var lines *NumbersError
		if errors.As(wrong, &lines) {
			data["Problem"], data["Lines"] = "Tidak ada yang disimpan; perbaiki baris-baris ini / Nothing was stored; correct these lines", lines.Lines
		}
		s.h.logger.Warn("coretax refused", slog.Any("error", wrong))
	}
	var token string
	var flash *shared.FlashMessage
	if session := shared.SessionFromContext(ctx); session != nil {
		flash = session.PopFlash()
		if s.h.csrf != nil {
			token, _ = s.h.csrf.EnsureToken(ctx, session)
		}
	}
	if err := s.h.templates.RenderStatus(w, "pages/tax/coretax.html", view.TemplateData{Title: "Faktur pajak Coretax / Tax invoices for Coretax", CurrentPath: coretaxPath, CSRFToken: token, Flash: flash, Data: data}, status); err != nil {
		s.h.logger.Error("render coretax", slog.Any("error", err))
	}
}

// coretaxFile sends a file that is stored here, under a name with its id.
func (s *SettingsHandler) coretaxFile(name string, content func(ctx context.Context, companyID, id int64) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := pathID(r)
		text, err := content(r.Context(), taxCompanyID(r), id)
		s.sendCoretaxFile(w, fmt.Sprintf(name, id), text, err)
	}
}

func (s *SettingsHandler) sendCoretaxFile(w http.ResponseWriter, name, content string, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		s.h.logger.Error("coretax file", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, content)
}
