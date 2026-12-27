package imports

import (
	"context"
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Service keeps files while people look at them, and takes them over.
type Service struct {
	pool  *pgxpool.Pool
	kinds []Kind
	busy  chan struct{} // a file of the largest size takes some hundred megabytes while it is read
}

// NewService returns the service with the kinds that a release serves.
func NewService(pool *pgxpool.Pool, people Employees, salaries Salaries, serves func(route string) bool) *Service {
	s := &Service{pool: pool, busy: make(chan struct{}, 2)}
	for _, kind := range []Kind{accountKind, unitKind, categoryKind, productKind, customerKind, supplierKind, employeeKind(people, salaries)} {
		if serves(kind.Route) {
			s.kinds = append(s.kinds, kind)
		}
	}
	return s
}

// Kinds are those that somebody can take from files.
func (s *Service) Kinds(who Who) []Kind {
	return slices.DeleteFunc(slices.Clone(s.kinds), func(k Kind) bool { return !k.OpenTo(who) })
}

// Kind finds one of them.
func (s *Service) Kind(who Who, key string) (Kind, error) {
	kinds := s.Kinds(who)
	at := slices.IndexFunc(kinds, func(k Kind) bool { return k.Key == key })
	if at < 0 {
		return Kind{}, shared.ErrNotFound
	}
	return kinds[at], nil
}

// ErrBusy is returned while others look at large files.
var ErrBusy = errors.New("imports: too many files at the same time")

// ErrTaken is returned for a file that was taken over before.
var ErrTaken = errors.New("imports: the file has been taken over")

// ErrWrong is returned for a file with rows that cannot be taken over.
var ErrWrong = errors.New("imports: some rows are wrong")

func init() {
	shared.RegisterUserSafeMessage(ErrBusy, "Beberapa berkas sedang dibaca; coba lagi sebentar lagi / Several files are being read; try again in a moment")
	shared.RegisterUserSafeMessage(ErrTaken, "Berkas ini sudah diambil alih / This file has been taken over already")
	shared.RegisterUserSafeMessage(ErrWrong, "Perbaiki dahulu baris yang salah; belum ada yang diambil alih / Correct the wrong rows first; nothing was taken over")
}

func (s *Service) enter() (leave func(), err error) {
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case s.busy <- struct{}{}:
		return func() { <-s.busy }, nil
	case <-timer.C:
		return nil, ErrBusy
	}
}

// longestRead is far more than the largest file needs, and an end for one that was made to have none.
const longestRead = 30 * time.Second

func read(ctx context.Context, content []byte, kind Kind, who Who) (importfile.Table, error) {
	soon, stop := context.WithTimeout(ctx, longestRead)
	defer stop()
	table, err := importfile.Read(soon, content, kind.Columns(who), kind.Most)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = &importfile.FileError{Problems: []string{"Berkas ini terlalu lama dibaca; simpan hanya barisnya sebagai CSV UTF-8 / This file takes too long to read; save only its rows as CSV UTF-8"}}
	}
	return table, err
}

// Add keeps a file that can be read. One that cannot is refused with an *importfile.FileError, and nothing of it stays.
func (s *Service) Add(ctx context.Context, who Who, kind Kind, name string, content []byte) (int64, error) {
	leave, err := s.enter()
	if err != nil {
		return 0, err
	}
	defer leave()
	if _, err := read(ctx, content, kind, who); err != nil {
		return 0, err
	}
	return sqlc.New(s.pool).AddDataImport(ctx, sqlc.AddDataImportParams{CompanyID: who.CompanyID, Kind: kind.Key, FileName: cleanName(name), Content: content, UploadedBy: who.UserID})
}

// cleanName is the last part of a name, without what cannot be shown.
func cleanName(name string) string {
	name = shared.CleanText(path.Base(strings.ReplaceAll(name, `\`, "/")), 200)
	if name == "" || name == "." || name == "/" || !utf8.ValidString(name) {
		return "file"
	}
	return name
}

// Upload is a file that somebody has sent.
type Upload struct {
	ID                 int64
	Kind               Kind
	FileName           string
	Taken              bool
	UploadedAt         pgtype.Timestamptz
	New, Changed, Same int32 // of one that was taken over
}

func (s *Service) upload(who Who, row sqlc.GetDataImportRow) (Upload, error) {
	kind, err := s.Kind(who, row.Kind) // the right can be gone since the file was sent
	return Upload{ID: row.ID, Kind: kind, FileName: row.FileName, Taken: row.TakenAt.Valid, UploadedAt: row.UploadedAt, New: row.RowsNew.Int32, Changed: row.RowsChanged.Int32, Same: row.RowsSame.Int32}, err
}

// Preview says what a file would do now. Only whoever has sent it sees it. For one that was taken over there is no plan.
func (s *Service) Preview(ctx context.Context, who Who, id int64) (Upload, *Plan, error) {
	q := sqlc.New(s.pool)
	row, err := q.GetDataImport(ctx, sqlc.GetDataImportParams{ID: id, CompanyID: who.CompanyID, UploadedBy: who.UserID})
	if err != nil {
		return Upload{}, nil, err
	}
	up, err := s.upload(who, row)
	if err != nil || up.Taken {
		return up, nil, err
	}
	leave, err := s.enter()
	if err != nil {
		return up, nil, err
	}
	defer leave()
	plan, err := readPlan(ctx, q, up.Kind, who, row.Content, false)
	return up, plan, err
}

func readPlan(ctx context.Context, q *sqlc.Queries, kind Kind, who Who, content []byte, lock bool) (*Plan, error) {
	table, err := read(ctx, content, kind, who)
	if err != nil {
		return nil, err
	}
	return newPlan(ctx, q, kind, who, table, lock)
}

// Take writes all records of a file, or none. Digest is that of the plan that somebody has looked at: if the file does
// something else by now, it is not taken over.
func (s *Service) Take(ctx context.Context, who Who, id int64, digest string) (plan *Plan, err error) {
	leave, err := s.enter()
	if err != nil {
		return nil, err
	}
	defer leave()
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		row, err := q.LockDataImport(ctx, sqlc.LockDataImportParams{ID: id, CompanyID: who.CompanyID, UploadedBy: who.UserID})
		if err != nil {
			return err
		}
		up, err := s.upload(who, sqlc.GetDataImportRow(row))
		if err != nil {
			return err
		}
		if up.Taken {
			return ErrTaken
		}
		// Two files of a kind wait for each other, so that neither looks at half of the other.
		if err := q.OneImportAtATime(ctx, sqlc.OneImportAtATimeParams{Kind: up.Kind.Key, CompanyID: who.CompanyID}); err != nil {
			return err
		}
		if plan, err = readPlan(ctx, q, up.Kind, who, row.Content, true); err != nil {
			return err
		}
		if plan.Digest != digest {
			return ErrMeanwhile
		}
		if plan.Count[Wrong] > 0 {
			return ErrWrong
		}
		if err := up.Kind.save(ctx, tx, who, plan); err != nil {
			return err
		}
		if err := shared.Changed(q.FinishDataImport(ctx, sqlc.FinishDataImportParams{ID: id, CompanyID: who.CompanyID, RowsNew: count(plan, New), RowsChanged: count(plan, Changed), RowsSame: count(plan, Same)})); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: "data_import.take", Entity: "data_import", EntityID: strconv.FormatInt(id, 10),
			Meta: map[string]any{"kind": up.Kind.Key, "file": up.FileName, "new": plan.Count[New], "changed": plan.Count[Changed], "same": plan.Count[Same]}})
	})
	// Somebody has made a record with one of the codes, or removed one that a row names, after the plan was compared.
	var refused *pgconn.PgError
	if errors.As(err, &refused) && (refused.Code == "23505" || refused.Code == "23503") {
		err = errors.Join(ErrMeanwhile, err)
	}
	return plan, err
}

func count(p *Plan, state State) int32 { return int32(p.Count[state]) } //nolint:gosec // at most the rows of a file

// Drop throws a file away that was not taken over.
func (s *Service) Drop(ctx context.Context, who Who, id int64) error {
	return shared.Changed(sqlc.New(s.pool).DropDataImport(ctx, sqlc.DropDataImportParams{ID: id, CompanyID: who.CompanyID, UploadedBy: who.UserID}))
}

// Past is a file that was taken over.
type Past struct {
	sqlc.ListDataImportsRow
	Name string // of the kind
}

// History lists the last files that were taken over, of the kinds that somebody may change.
func (s *Service) History(ctx context.Context, who Who) ([]Past, error) {
	names := map[string]string{}
	keys := []string{}
	for _, kind := range s.Kinds(who) {
		names[kind.Key], keys = kind.Name, append(keys, kind.Key)
	}
	rows, err := sqlc.New(s.pool).ListDataImports(ctx, sqlc.ListDataImportsParams{CompanyID: who.CompanyID, Kinds: keys})
	past := make([]Past, len(rows))
	for i, row := range rows {
		past[i] = Past{row, names[row.Kind]}
	}
	return past, err
}
