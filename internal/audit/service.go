package audit

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrCompanyRequired is returned when a timeline query has no positive
// company. Every timeline query is scoped to one company.
var ErrCompanyRequired = errors.New("audit: company required")

// Repository exposes audit data in domain terms. PostgreSQL encodings are
// translated by the concrete repository adapter. Every method filters by
// TimelineQuery.CompanyID (see sql/queries/audit.sql for the rule).
type Repository interface {
	AuditTimelineWindow(ctx context.Context, query TimelineQuery) ([]TimelineStorageRow, error)
	AuditTimelineAll(ctx context.Context, query TimelineQuery) ([]TimelineStorageRow, error)
	AuditTimelineLimited(ctx context.Context, query TimelineQuery) ([]TimelineStorageRow, error)
}

type TimelineQuery struct {
	CompanyID  int64
	From       time.Time
	To         time.Time
	Actor      string
	Entity     string
	Action     string
	OffsetRows int
	LimitRows  int
}

type TimelineStorageRow struct {
	At         time.Time
	Actor      string
	Action     string
	Entity     string
	EntityID   string
	JournalNo  string
	PeriodCode string
}

// Result membungkus hasil timeline dengan informasi paging.
type Result struct {
	Rows   []TimelineRow
	Paging PagingInfo
}

// Service mengoordinasikan pengambilan data audit.
type Service struct {
	repo Repository
}

// NewService membuat service audit timeline baru.
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// Timeline mengambil data audit dengan paging.
func (s *Service) Timeline(ctx context.Context, filters TimelineFilters) (Result, error) {
	if s.repo == nil {
		return Result{}, fmt.Errorf("audit: repository not configured")
	}
	if filters.CompanyID <= 0 {
		return Result{}, ErrCompanyRequired
	}
	pageSize := filters.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 50 {
		pageSize = 50
	}
	page := filters.Page
	if page <= 0 {
		page = 1
	}
	offset := (page - 1) * pageSize
	params := TimelineQuery{
		CompanyID:  filters.CompanyID,
		From:       filters.From,
		To:         filters.To,
		Actor:      filters.Actor,
		Entity:     filters.Entity,
		Action:     filters.Action,
		OffsetRows: offset,
		LimitRows:  pageSize + 1,
	}
	rows, err := s.repo.AuditTimelineWindow(ctx, params)
	if err != nil {
		return Result{}, err
	}
	hasNext := len(rows) > pageSize
	if hasNext {
		rows = rows[:pageSize]
	}
	resultRows := make([]TimelineRow, 0, len(rows))
	for _, row := range rows {
		resultRows = append(resultRows, mapTimelineRow(row))
	}
	paging := PagingInfo{Page: page, PageSize: pageSize, HasNext: hasNext}
	if page > 1 {
		paging.PrevPage = page - 1
	}
	if hasNext {
		paging.NextPage = page + 1
	}
	return Result{Rows: resultRows, Paging: paging}, nil
}

// Export mengambil seluruh data timeline tanpa paging.
func (s *Service) Export(ctx context.Context, filters TimelineFilters) ([]TimelineRow, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("audit: repository not configured")
	}
	if filters.CompanyID <= 0 {
		return nil, ErrCompanyRequired
	}
	rows, err := s.repo.AuditTimelineAll(ctx, exportQuery(filters))
	if err != nil {
		return nil, err
	}
	return toTimelineRows(rows), nil
}

// ExportLimited returns at most limit timeline rows, newest first, with the
// limit applied in SQL. The PDF export passes MaxPDFRows+1 so that a result
// longer than MaxPDFRows tells it the timeline was cut.
func (s *Service) ExportLimited(ctx context.Context, filters TimelineFilters, limit int) ([]TimelineRow, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("audit: repository not configured")
	}
	if filters.CompanyID <= 0 {
		return nil, ErrCompanyRequired
	}
	if limit <= 0 {
		return nil, fmt.Errorf("audit: export limit must be positive, got %d", limit)
	}
	query := exportQuery(filters)
	query.LimitRows = limit
	rows, err := s.repo.AuditTimelineLimited(ctx, query)
	if err != nil {
		return nil, err
	}
	return toTimelineRows(rows), nil
}

func exportQuery(filters TimelineFilters) TimelineQuery {
	return TimelineQuery{
		CompanyID: filters.CompanyID,
		From:      filters.From,
		To:        filters.To,
		Actor:     filters.Actor,
		Entity:    filters.Entity,
		Action:    filters.Action,
	}
}

func toTimelineRows(rows []TimelineStorageRow) []TimelineRow {
	result := make([]TimelineRow, 0, len(rows))
	for _, row := range rows {
		result = append(result, mapTimelineRow(row))
	}
	return result
}

func mapTimelineRow(row TimelineStorageRow) TimelineRow {
	return TimelineRow{
		At:        row.At,
		Actor:     row.Actor,
		Action:    row.Action,
		Entity:    row.Entity,
		EntityID:  row.EntityID,
		Period:    row.PeriodCode,
		JournalNo: row.JournalNo,
	}
}
