// Package projects plans work in projects and tasks, and books the hours that people
// spend on them.
package projects

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Refusals. Each has a text for the user.
var (
	ErrNotFound     = errors.New("projects: not found")
	ErrInvalidState = errors.New("projects: status does not allow it")
	ErrInvalid      = errors.New("projects: entry is not valid")
	ErrCode         = errors.New("projects: code is taken")
	ErrPerson       = errors.New("projects: person does not work in the company")
	ErrNotMember    = errors.New("projects: not a member of the project")
	ErrDates        = errors.New("projects: end before start")
	ErrClosed       = errors.New("projects: project does not take changes in its status")
	ErrOpenWork     = errors.New("projects: open work")
	ErrReason       = errors.New("projects: reason is required")
	ErrDay          = errors.New("projects: more than 24 hours in a day")
	ErrFuture       = errors.New("projects: day has not come")
	ErrOwnHours     = errors.New("projects: own hours")
	ErrApprover     = errors.New("projects: another person decides about these hours")
	ErrManager      = errors.New("projects: person is the manager")
	ErrNothing      = errors.New("projects: nothing chosen")
	ErrCircle       = errors.New("projects: links go in a circle")
	ErrThree        = errors.New("projects: start, end and duration")
	ErrWeek         = errors.New("projects: no working day")
	ErrSelf         = errors.New("projects: task waits for itself")
	ErrLinked       = errors.New("projects: link exists")
	ErrNoPlan       = errors.New("projects: nothing planned")
	ErrActive       = errors.New("projects: baseline is active")
	ErrNotYet       = errors.New("projects: has not happened")
)

func init() {
	for err, text := range map[error]string{
		ErrNotFound:     "Tidak ditemukan di perusahaan ini / Not found in this company",
		ErrInvalidState: "Statusnya sudah berubah atau tidak mengizinkan ini; muat ulang halaman / Its status has changed or does not allow this; reload the page",
		ErrInvalid:      "Isian belum lengkap atau tidak sah / The entry is incomplete or not valid",
		ErrCode:         "Kode ini sudah dipakai / This code is taken",
		ErrPerson:       "Orang ini tidak bekerja di perusahaan ini / This person does not work in this company",
		ErrNotMember:    "Hanya anggota proyek yang dapat dipilih di sini / Only members of the project can do this or be chosen",
		ErrDates:        "Tanggal selesai mendahului tanggal mulai / The end is before the start",
		ErrClosed:       "Proyek ini tidak menerima perubahan; buka lagi dahulu / This project does not take changes; open it first",
		ErrOpenWork:     "Masih ada tugas, tonggak atau jam kerja yang belum selesai / There are tasks, milestones or hours that are not finished",
		ErrReason:       "Tuliskan alasannya / Enter the reason",
		ErrDay:          "Lebih dari 24 jam dalam sehari / More than 24 hours in one day",
		ErrFuture:       "Hari itu belum tiba / That day has not come yet",
		ErrOwnHours:     "Jam kerja sendiri diputuskan oleh orang lain / Somebody else decides about your own hours",
		ErrApprover:     "Jam kerja ini diputuskan oleh manajer proyek; pilih manajer lain bila ia tidak bisa / The manager of the project decides about these hours; choose another manager if they cannot",
		ErrManager:      "Pilih manajer lain dahulu / Choose another manager first",
		ErrNothing:      "Pilih setidaknya satu baris / Choose at least one row",
		ErrCircle:       "Tugas itu sudah menunggu tugas ini, langsung atau melalui tugas lain / That task already waits for this one, directly or through others",
		ErrThree:        "Isi paling banyak dua dari mulai, selesai dan lama; yang ketiga dihitung / Fill in at most two of start, end and duration; the third is calculated",
		ErrWeek:         "Pilih setidaknya satu hari kerja / Choose at least one working day",
		ErrSelf:         "Tugas tidak dapat menunggu dirinya sendiri / A task cannot wait for itself",
		ErrLinked:       "Hubungan ini sudah ada / This link is there already",
		ErrNoPlan:       "Belum ada tugas dengan tanggal, lama atau hubungan / No task has a date, a duration or a link yet",
		ErrActive:       "Rencana acuan ini sudah berlaku / This baseline is active already",
		ErrNotYet:       "Yang belum terjadi tidak dapat dicatat; tugas selesai bila statusnya DONE / What has not happened cannot be recorded; a task has ended when its status is DONE",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

// Statuses of a project, and where each leads. Reopening one that has ended takes a
// reason.
const (
	StatusDraft     = "DRAFT"
	StatusOpen      = "OPEN"
	StatusOnHold    = "ON_HOLD"
	StatusCompleted = "COMPLETED"
	StatusCancelled = "CANCELLED"
)

var next = map[string][]string{
	StatusDraft:     {StatusOpen, StatusCancelled},
	StatusOpen:      {StatusOnHold, StatusCompleted, StatusCancelled},
	StatusOnHold:    {StatusOpen, StatusCancelled},
	StatusCompleted: {StatusOpen},
	StatusCancelled: {StatusOpen},
}

// Next returns the statuses that a project can change to.
func Next(status string) []string { return next[status] }

// ended reports that a project takes no changes.
func ended(status string) bool { return status == StatusCompleted || status == StatusCancelled }

// TaskStatuses are the statuses of a task.
var TaskStatuses = []string{"OPEN", "IN_PROGRESS", "DONE", "CANCELLED"}

// Project is a project of a company.
type Project struct {
	ID        int64      `json:"id"`
	ManagerID *int64     `json:"manager_id,omitempty"`
	Code      string     `json:"code"`
	Name      string     `json:"name"`
	Currency  string     `json:"currency"`
	Status    string     `json:"status"`
	Manager   string     `json:"-"`
	OpenTasks int        `json:"-"`
	Hours     string     `json:"-"` // approved
	Ends      *time.Time `json:"-"` // the last end of a task
}

// Task is a piece of work in a project.
type Task struct {
	ID, ProjectID      int64
	Code, Name, Status string
	AssigneeID         *int64     `json:",omitempty"`
	Assignee           string     `json:"-"`
	Starts, Ends       *time.Time `json:",omitempty"`
	Estimate           string     `json:",omitempty"`
	Spent              string     `json:"-"` // approved hours
	// Of start, end and duration at most two are entered; the timetable has the rest. Duration is in working days.
	Duration          *int       `json:",omitempty"`
	MilestoneID       *int64     `json:",omitempty"`
	Started, Finished *time.Time `json:",omitempty"` // when it really did
}

// Member works on a project at a rate.
type Member struct {
	UserID int64
	Name   string
	Rate   string
	Here   bool // still works in the company
}

// Milestone is a date that matters.
type Milestone struct {
	ID          int64
	ProjectID   int64
	Name        string
	Description string
	DueDate     string
	Status      string
}

// Timesheet is what somebody worked on a task on one day. Numbers are exact text.
type Timesheet struct {
	ID, CompanyID, ProjectID, TaskID, EmployeeID int64
	WorkDate                                     string
	Hours                                        json.Number
	Description                                  string
	Billable                                     bool
	BillableRate                                 json.Number
	Status                                       string
	Currency, BaseCurrency                       string
	BaseAmount, FXRate                           json.Number
	FXRateSource, FXRateLockedAt                 string

	Project, Task, Person string `json:"-"`
	Note, DecidedBy       string `json:"-"`
	Mine                  bool   `json:"-"` // the viewer decides about it
}

// ResourceAllocation plans hours of an employee for a project.
type ResourceAllocation struct {
	ID             int64
	ProjectID      int64
	EmployeeID     int64
	AllocatedHours float64
	StartDate      string
	EndDate        string
}

// ProjectExpense is a cost that somebody reports for a project.
type ProjectExpense struct {
	ID          int64
	ProjectID   int64
	EmployeeID  int64
	Amount      float64
	Currency    string
	Description string
	ReceiptURL  string
	Status      string
}

// Actor is who does something, in the company of their session. Manages says that they
// hold projects.manage there.
type Actor struct {
	UserID, CompanyID int64
	Manages           bool
}

// Rates finds the exchange rate of a day.
type Rates interface {
	Resolve(ctx context.Context, base, quote string, date time.Time) (fx.FXQuote, error)
}

// Service keeps projects.
type Service struct {
	pool  *pgxpool.Pool
	audit *shared.AuditLogger
	rates Rates
}

// NewService returns a service. Without rates, hours in a foreign currency cannot be
// approved.
func NewService(pool *pgxpool.Pool, rates Rates) *Service {
	return &Service{pool: pool, audit: shared.NewAuditLogger(pool), rates: rates}
}

func (s *Service) record(ctx context.Context, tx pgx.Tx, actor Actor, action, entity string, id int64, meta map[string]any) error {
	if meta == nil {
		meta = map[string]any{}
	}
	meta["company_id"] = actor.CompanyID
	return s.audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: actor.UserID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// worksHere is the condition that user u works in company $1, now or later.
const worksHere = `EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$1 AND (a.valid_to IS NULL OR a.valid_to>NOW()))`

func (s *Service) works(ctx context.Context, tx pgx.Tx, company, user int64) error {
	var here bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u WHERE u.id=$2 AND u.is_active AND `+worksHere+`)`, company, user).Scan(&here)
	if err == nil && !here {
		return ErrPerson
	}
	return err
}

// Person can be chosen in a form.
type Person struct {
	ID   int64
	Name string
}

// People lists who works in the company.
func (s *Service) People(ctx context.Context, company int64) ([]Person, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id,COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.is_active AND `+worksHere+` ORDER BY 2,1`, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Person])
}

// known turns failures of the database that a user can do something about into refusals.
func known(err error) error {
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &pg) && pg.Code == "23505":
		return ErrCode
	case errors.As(err, &pg) && pg.ConstraintName == "project_tasks_two_of_three_check":
		return ErrThree
	case errors.As(err, &pg) && slices.Contains([]string{"22001", "22003", "22007", "22008", "22P02", "23514"}, pg.Code):
		return ErrInvalid
	}
	return err
}

// day reads a date from a form. Blank is no date.
func day(text string) (*time.Time, error) {
	if text = strings.TrimSpace(text); text == "" {
		return nil, nil
	}
	date, err := time.Parse(time.DateOnly, text)
	if err != nil || date.Year() < 1970 || date.Year() > time.Now().Year()+50 {
		return nil, ErrInvalid // a slip of the pen, which would stretch the schedule
	}
	return &date, nil
}

// amount reads a number that is not negative, with at most so many decimals. Blank is
// nothing.
func amount(text string, decimals int) (*string, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	text, err := shared.ParseAmountText(text)
	if err != nil {
		return nil, err
	}
	if _, after, _ := strings.Cut(text, "."); strings.HasPrefix(text, "-") || len(after) > decimals {
		return nil, ErrInvalid
	}
	return &text, nil
}
