package qmshttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (h *Handler) moveComplaint() http.HandlerFunc {
	return h.form("/qms/complaints/{id}", "Tersimpan / Saved", func(ctx context.Context, r *http.Request, id int64) error {
		assignee := optionalID(r.PostFormValue("assigned_to"))
		if err := choices.NewService(h.pool).CheckColleague(ctx, currentCompany(r), assignee); err != nil {
			return err
		}
		return h.service.MoveComplaint(ctx, currentCompany(r), id, currentUser(r), r.PostFormValue("status"), r.PostFormValue("response"), assignee)
	})
}

func (h *Handler) escalate() http.HandlerFunc {
	return h.form("/qms/complaints/{id}", "Dibuat dari keluhan ini / Made from this complaint", func(ctx context.Context, r *http.Request, id int64) error {
		_, err := h.service.Escalate(ctx, currentCompany(r), id, currentUser(r), r.PostFormValue("kind"))
		return err
	})
}

func (h *Handler) moveAudit() http.HandlerFunc {
	return h.form("/qms/audits/{id}", "Tersimpan / Saved", func(ctx context.Context, r *http.Request, id int64) error {
		return h.service.MoveAudit(ctx, currentCompany(r), id, currentUser(r), qms.Status(r.PostFormValue("status")), qms.AuditReport{Number: r.PostFormValue("report_number"), Score: r.PostFormValue("score")})
	})
}

func (h *Handler) closeFinding() http.HandlerFunc {
	return h.form("/qms/audits/{id}", "Temuan ditutup / The finding was closed", func(ctx context.Context, r *http.Request, id int64) error {
		return h.service.CloseFinding(ctx, currentCompany(r), id, parseInt64(chi.URLParam(r, "findingID")), currentUser(r), r.PostFormValue("response"))
	})
}

// mountMeasurements registers the page of control charts, test equipment and laboratory samples.
func (h *Handler) mountMeasurements(r chi.Router) {
	const page = "/qms/measurements"
	r.With(h.rbac.RequireAny(shared.PermQMSInspectionView, shared.PermQMSAdmin)).Get("/measurements", h.measurements)
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSSpecificationManage, shared.PermQMSAdmin))
		r.Post("/measurements/charts", h.form(page, "Bagan dibuat / The chart was created", h.addChart))
		r.Post("/measurements/equipment", h.form(page, "Alat uji didaftarkan / The test equipment was registered", h.addEquipment))
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSInspectionExecute, shared.PermQMSAdmin))
		r.Post("/measurements/charts/{id}/values", h.form(page, "Nilai tercatat / The value was recorded", func(ctx context.Context, r *http.Request, id int64) error {
			value, err := shared.ParseAmount(r.PostFormValue("value"))
			if err != nil {
				return err
			}
			_, err = h.service.RecordSPCSample(ctx, currentCompany(r), qms.SPCSample{ChartID: id, Value: value, OperatorID: currentUser(r), Notes: strings.TrimSpace(r.PostFormValue("notes"))})
			return err
		}))
		r.Post("/measurements/samples", h.form(page, "Sampel dicatat / The sample was logged", h.addSample))
		r.Post("/measurements/samples/{id}/tests", h.form(page, "Hasil tercatat / The result was recorded", h.addTest))
		r.Post("/measurements/samples/{id}/finish", h.form(page, "Pengujian selesai / The tests are complete", func(ctx context.Context, r *http.Request, id int64) error {
			return h.service.FinishSample(ctx, currentCompany(r), id, currentUser(r))
		}))
	})
}

// form does something and goes back to a page, whose {id} is that of the address, with a message.
func (h *Handler) form(back, done string, do func(ctx context.Context, r *http.Request, id int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		id := parseInt64(chi.URLParam(r, "id"))
		page := strings.ReplaceAll(back, "{id}", strconv.FormatInt(id, 10))
		if err := do(r.Context(), r, id); err != nil {
			h.logger.Warn("quality", slog.String("path", r.URL.Path), slog.Any("error", err))
			h.redirectWithFlash(w, r, page, "danger", qms.UserMessage(err))
			return
		}
		h.redirectWithFlash(w, r, page, "success", done)
	}
}

func optionalID(raw string) *int64 {
	if id := parseInt64(raw); id > 0 {
		return &id
	}
	return nil
}

// errDate says that a date could not be read; without it, it would be left out without a word.
var errDate = &qms.ValidationError{Message: "Isi tanggal yang benar / Enter a proper date"}

func optionalDate(raw string) (*time.Time, error) {
	if raw = strings.TrimSpace(raw); raw == "" {
		return nil, nil
	}
	day, err := time.Parse(time.DateOnly, raw)
	if err != nil {
		return nil, errDate
	}
	return &day, nil
}

func (h *Handler) may(r *http.Request, permissions ...string) bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("quality permissions", slog.Any("error", err))
	}
	return slices.ContainsFunc(permissions, func(p string) bool { return slices.Contains(granted, p) })
}

// failed answers a page that could not be read, or whose record is not there.
func (h *Handler) failed(w http.ResponseWriter, r *http.Request, err error, missing error) {
	if missing != nil && errors.Is(err, missing) {
		http.NotFound(w, r)
		return
	}
	h.logger.Error("quality page", slog.String("path", r.URL.Path), slog.Any("error", err))
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

func (h *Handler) newComplaint(w http.ResponseWriter, r *http.Request) {
	lists := choices.NewService(h.pool)
	customers, err := lists.Customers(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	colleagues, err := lists.Colleagues(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/complaint_new.html", "Keluhan baru / New complaint", map[string]any{"Customers": customers, "Colleagues": colleagues})
}

func (h *Handler) createComplaint(w http.ResponseWriter, r *http.Request) {
	severity := r.PostFormValue("severity")
	if !slices.Contains(qms.ComplaintSeverities, severity) {
		severity = "MEDIUM"
	}
	assignee := optionalID(r.PostFormValue("assigned_to"))
	if err := choices.NewService(h.pool).CheckColleague(r.Context(), currentCompany(r), assignee); err != nil {
		h.redirectWithFlash(w, r, "/qms/complaints/new", "danger", qms.UserMessage(err))
		return
	}
	complaint, err := h.service.CreateComplaint(r.Context(), qms.CreateComplaintRequest{CompanyID: currentCompany(r), CustomerID: parseInt64(r.PostFormValue("customer_id")), Title: strings.TrimSpace(r.PostFormValue("title")),
		Description: strings.TrimSpace(r.PostFormValue("description")), Severity: severity, AssignedTo: assignee, ActorID: currentUser(r)})
	if err != nil {
		h.logger.Warn("create complaint", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/complaints/new", "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/complaints/"+strconv.FormatInt(complaint.ID, 10), "success", "Keluhan dicatat / The complaint was recorded")
}

func (h *Handler) getComplaint(w http.ResponseWriter, r *http.Request) {
	company := currentCompany(r)
	complaint, err := h.service.GetComplaint(r.Context(), parseInt64(chi.URLParam(r, "id")), company)
	if err != nil {
		h.failed(w, r, err, qms.ErrComplaintNotFound)
		return
	}
	made, err := h.service.Escalations(r.Context(), company, complaint.ID)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	lists := choices.NewService(h.pool)
	colleagues, err := lists.Colleagues(r.Context(), company)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	assignee, err := lists.Who(r.Context(), complaint.AssignedTo)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	var customer string
	if err := h.pool.QueryRow(r.Context(), `SELECT COALESCE((SELECT code||' · '||name FROM customers WHERE id=$1 AND company_id=$2),'')`, complaint.CustomerID, company).Scan(&customer); err != nil {
		h.failed(w, r, err, nil)
		return
	}
	var next []string // the kinds that this complaint has not led to yet
	for _, kind := range []string{"NCR", "CAPA"} {
		if complaint.Status != qms.ComplaintClosed && !slices.ContainsFunc(made, func(e qms.Escalation) bool { return e.Kind == kind }) {
			next = append(next, kind)
		}
	}
	h.render(w, r, "pages/qms/complaint_detail.html", "Complaint "+complaint.ComplaintNumber, map[string]any{"Complaint": complaint, "Customer": customer, "Assignee": assignee, "Steps": qms.ComplaintSteps(complaint.Status),
		"Made": made, "Escalates": next, "Colleagues": colleagues, "Manages": h.may(r, shared.PermQMSComplaintManage, shared.PermQMSAdmin)})
}

// line is a control chart as it is drawn: the height of values between its limits.
type line struct {
	qms.Chart
	Points  string
	Dots    []dot
	Heights map[string]float64
}

type dot struct {
	X, Y    float64
	Value   float64
	Outlier bool
}

const (
	chartWidth  = 600.0
	chartHeight = 160.0
)

func drawn(chart qms.Chart) line {
	low, high := chart.LCL, chart.UCL
	for _, v := range chart.Samples {
		low, high = min(low, v.Value), max(high, v.Value)
	}
	margin := (high - low) * 0.1
	height := func(v float64) float64 {
		return math.Round(10*chartHeight*(high+margin-v)/(high-low+2*margin)) / 10
	}
	out := line{Chart: chart, Heights: map[string]float64{"UCL": height(chart.UCL), "UWL": height(chart.UWL), "Target": height(chart.TargetValue), "LWL": height(chart.LWL), "LCL": height(chart.LCL)}}
	step := chartWidth / float64(max(len(chart.Samples), 1))
	points := make([]string, len(chart.Samples))
	for i, v := range chart.Samples {
		at := dot{X: math.Round(10*(float64(i)+0.5)*step) / 10, Y: height(v.Value), Value: v.Value, Outlier: v.Outlier}
		out.Dots, points[i] = append(out.Dots, at), fmt.Sprintf("%g,%g", at.X, at.Y)
	}
	out.Points = strings.Join(points, " ")
	return out
}

func (h *Handler) measurements(w http.ResponseWriter, r *http.Request) {
	found, err := h.service.Measurements(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	charts := make([]line, len(found.Charts))
	for i, chart := range found.Charts {
		charts[i] = drawn(chart)
	}
	h.render(w, r, "pages/qms/measurements.html", "Pengukuran / Measurements", map[string]any{"Charts": charts, "Equipment": found.Equipment, "Samples": found.Samples,
		"Specifies": h.may(r, shared.PermQMSSpecificationManage, shared.PermQMSAdmin), "Measures": h.may(r, shared.PermQMSInspectionExecute, shared.PermQMSAdmin)})
}

func (h *Handler) addChart(ctx context.Context, r *http.Request, _ int64) error {
	chart := qms.SPCChart{CompanyID: currentCompany(r), Name: strings.TrimSpace(r.PostFormValue("name")), Characteristic: strings.TrimSpace(r.PostFormValue("characteristic")), IsActive: true}
	for name, limit := range map[string]*float64{"ucl": &chart.UCL, "lcl": &chart.LCL, "uwl": &chart.UWL, "lwl": &chart.LWL, "target": &chart.TargetValue} {
		value, err := shared.ParseAmount(r.PostFormValue(name))
		if err != nil {
			return err
		}
		*limit = value
	}
	_, err := h.service.CreateSPCChart(ctx, chart, currentUser(r))
	return err
}

func (h *Handler) addEquipment(ctx context.Context, r *http.Request, _ int64) error {
	_, err := h.service.RegisterATEIntegration(ctx, qms.ATEIntegration{CompanyID: currentCompany(r), EquipmentName: strings.TrimSpace(r.PostFormValue("name")), IPAddress: strings.TrimSpace(r.PostFormValue("address")), Protocol: strings.TrimSpace(r.PostFormValue("protocol"))}, currentUser(r))
	return err
}

func (h *Handler) addSample(ctx context.Context, r *http.Request, _ int64) error {
	source, priority := r.PostFormValue("source"), r.PostFormValue("priority")
	if !slices.Contains([]string{"INCOMING_MATERIAL", "WIP", "FINISHED_GOODS"}, source) || priority != "ROUTINE" && priority != "URGENT" {
		return shared.ErrInvalidInput
	}
	_, err := h.service.LogLabSample(ctx, qms.LabSample{CompanyID: currentCompany(r), SampleNumber: strings.TrimSpace(r.PostFormValue("number")), SourceType: source, Priority: priority, AssignedLab: strings.TrimSpace(r.PostFormValue("lab")), CollectedBy: currentUser(r)})
	return err
}

func (h *Handler) addTest(ctx context.Context, r *http.Request, id int64) error {
	test := qms.LabTest{SampleID: id, TestName: strings.TrimSpace(r.PostFormValue("name")), Method: strings.TrimSpace(r.PostFormValue("method")), ResultValue: strings.TrimSpace(r.PostFormValue("result")), IsPass: r.PostFormValue("passed") == "true", TestedBy: currentUser(r)}
	if test.TestName == "" || test.ResultValue == "" {
		return &qms.ValidationError{Message: "Isi nama uji dan hasilnya / Enter the name of the test and its result"}
	}
	_, err := h.service.RecordLabTest(ctx, currentCompany(r), test)
	return err
}

// assets lists what can be calibrated.
func (h *Handler) assets(ctx context.Context, companyID int64) ([]choices.Option, error) {
	rows, err := h.pool.Query(ctx, `SELECT id,code,name FROM assets WHERE company_id=$1 AND status NOT IN ('DECOMMISSIONED','SCRAPPED') ORDER BY code LIMIT 500`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[choices.Option])
}
