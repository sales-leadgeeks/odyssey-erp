// Package letterhead is the head of the documents that a company gives to others: who sends them, with its logo.
package letterhead

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"html/template"
	"image"
	"image/jpeg"
	"image/png"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/web"
)

// Head is what stands at the top of a document.
type Head struct {
	Name    string
	Address []string // its lines
	TaxID   string
	Logo    template.URL // the picture itself, empty without one
}

// Source knows the heads of companies.
type Source interface {
	Of(ctx context.Context, companyID int64) (Head, error)
}

// Of implements Source: the same head for every company.
func (h Head) Of(context.Context, int64) (Head, error) { return h, nil }

// Reader is the Source of the database.
type Reader struct{ queries *sqlc.Queries }

// NewReader returns a reader.
func NewReader(pool *pgxpool.Pool) *Reader { return &Reader{queries: sqlc.New(pool)} }

// Of implements Source.
func (r *Reader) Of(ctx context.Context, companyID int64) (Head, error) {
	row, err := r.queries.LetterheadOfCompany(ctx, companyID)
	if err != nil {
		return Head{}, fmt.Errorf("letterhead of company %d: %w", companyID, err)
	}
	head := Head{Name: row.Name, TaxID: strings.TrimSpace(row.TaxID)}
	for _, line := range strings.Split(row.Address, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			head.Address = append(head.Address, line)
		}
	}
	if len(row.Content) > 0 {
		head.Logo = template.URL("data:" + row.Kind + ";base64," + base64.StdEncoding.EncodeToString(row.Content)) //nolint:gosec // a picture that Draw has made
	}
	return head, nil
}

// Parse returns the template of a document, templates/reports/<name>, with the "letterhead" that it begins with.
func Parse(name string) (*template.Template, error) {
	return template.ParseFS(web.Templates, "templates/reports/"+name, "templates/reports/letterhead.html")
}

const (
	// Largest is how large a file with a logo can be, in bytes.
	Largest = 1 << 20
	widest  = 1600 // pixels on either side; on paper it is 6 cm wide
)

// Logo is a picture that a document can show.
type Logo struct {
	Kind    string
	Content []byte
}

// Draw reads a picture, and draws it again: nothing goes on paper or into a page but what is seen of it.
func Draw(content []byte) (Logo, error) {
	if len(content) == 0 {
		return Logo{}, shared.NewValidationError("logo", "Pilih berkas gambar / Choose a file with the picture")
	}
	if len(content) > Largest {
		return Logo{}, shared.NewValidationError("logo", "Logo paling besar 1 MB / A logo has 1 MB at most")
	}
	// The size is in the first bytes; a small file can hold a picture that fills the memory.
	size, kind, err := image.DecodeConfig(bytes.NewReader(content))
	if err != nil || (kind != "png" && kind != "jpeg") {
		return Logo{}, shared.NewValidationError("logo", "Logo harus gambar PNG atau JPEG / A logo has to be a PNG or JPEG picture")
	}
	if size.Width < 1 || size.Height < 1 || size.Width > widest || size.Height > widest {
		return Logo{}, shared.NewValidationError("logo", fmt.Sprintf("Logo paling besar %[1]d x %[1]d piksel, yang ini %[2]d x %[3]d / A logo has %[1]d x %[1]d pixels at most, this one has %[2]d x %[3]d", widest, size.Width, size.Height))
	}
	// A JPEG can be sent in thousands of passes over the whole picture, which take minutes. Programs make about ten.
	if kind == "jpeg" && bytes.Count(content, []byte{0xFF, 0xDA}) > 64 {
		return Logo{}, shared.NewValidationError("logo", "Gambar ini terlalu rumit untuk logo / This picture is too intricate for a logo")
	}
	picture, _, err := image.Decode(bytes.NewReader(content))
	if err != nil {
		return Logo{}, shared.NewValidationError("logo", "Gambar ini rusak / This picture is damaged")
	}
	var out bytes.Buffer
	logo := Logo{Kind: "image/" + kind}
	if kind == "png" {
		err = png.Encode(&out, picture)
	} else {
		err = jpeg.Encode(&out, picture, &jpeg.Options{Quality: 92})
	}
	if err != nil {
		return Logo{}, fmt.Errorf("draw logo: %w", err)
	}
	if out.Len() > 3*Largest { // noise, which no logo is
		return Logo{}, shared.NewValidationError("logo", "Gambar ini terlalu rumit untuk logo / This picture is too intricate for a logo")
	}
	logo.Content = out.Bytes()
	return logo, nil
}

// Store keeps the logos of companies. Whoever asks has checked that the user may change the company.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Get returns the logo of a company, pgx.ErrNoRows without one.
func (s *Store) Get(ctx context.Context, companyID int64) (Logo, error) {
	row, err := sqlc.New(s.pool).LogoOfCompany(ctx, companyID)
	return Logo{Kind: row.Kind, Content: row.Content}, err
}

// Save replaces the logo of a company.
func (s *Store) Save(ctx context.Context, companyID, userID int64, logo Logo) error {
	return s.change(ctx, companyID, userID, "company.logo.save", func(q *sqlc.Queries) error {
		return q.SaveCompanyLogo(ctx, sqlc.SaveCompanyLogoParams{CompanyID: companyID, Kind: logo.Kind, Content: logo.Content, UploadedBy: userID})
	})
}

// Remove takes the logo of a company away.
func (s *Store) Remove(ctx context.Context, companyID, userID int64) error {
	return s.change(ctx, companyID, userID, "company.logo.remove", func(q *sqlc.Queries) error {
		_, err := q.RemoveCompanyLogo(ctx, companyID)
		return err
	})
}

func (s *Store) change(ctx context.Context, companyID, userID int64, action string, do func(*sqlc.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := do(sqlc.New(tx)); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: userID, Action: action, Entity: "company", EntityID: fmt.Sprint(companyID), Meta: map[string]any{"company_id": companyID}})
	})
}
