package parcels

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Settings is what a company lets each connection to a carrier do. It implements connectors.CarrierSettings.
type Settings struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

var _ connectors.CarrierSettings = (*Settings)(nil)

// NewSettings returns the settings.
func NewSettings(pool *pgxpool.Pool) *Settings {
	return &Settings{pool: pool, queries: sqlc.New(pool)}
}

// SettingsView is what the page of a connection shows.
type SettingsView struct {
	CarrierID          int64
	Book, Follow       bool
	Domestic, Abroad   string
	RanAt, PausedUntil *time.Time
	Trouble            string
	Carriers           []sqlc.CarriersToChooseRow
	Bookings           []sqlc.BookingsWithTroubleRow
}

func orNil(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}

// Show implements connectors.CarrierSettings.
func (s *Settings) Show(ctx context.Context, companyID, connectionID int64, typed url.Values) (any, error) {
	row, err := s.queries.CarrierSettings(ctx, sqlc.CarrierSettingsParams{ConnectionID: connectionID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		row.ProductDomestic, row.ProductAbroad = "N", "P"
	} else if err != nil {
		return nil, fmt.Errorf("parcels: read settings: %w", err)
	}
	view := SettingsView{CarrierID: row.CarrierID.Int64, Book: row.Book, Follow: row.Follow, Domestic: row.ProductDomestic, Abroad: row.ProductAbroad, RanAt: orNil(row.RanAt), PausedUntil: orNil(row.PausedUntil), Trouble: row.Trouble}
	if view.PausedUntil != nil && view.PausedUntil.Before(time.Now()) {
		view.PausedUntil = nil
	}
	if typed != nil {
		view.CarrierID, view.Book, view.Follow, view.Domestic, view.Abroad = shared.FormID(typed.Get("carrier_id")), typed.Get("book") != "", typed.Get("follow") != "", typed.Get("product_domestic"), typed.Get("product_abroad")
	}
	if view.Carriers, err = s.queries.CarriersToChoose(ctx, sqlc.CarriersToChooseParams{CompanyID: companyID, Chosen: view.CarrierID}); err != nil {
		return nil, fmt.Errorf("parcels: read carriers: %w", err)
	}
	if view.Bookings, err = s.queries.BookingsWithTrouble(ctx, sqlc.BookingsWithTroubleParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
		return nil, fmt.Errorf("parcels: read bookings: %w", err)
	}
	return view, nil
}

var product = regexp.MustCompile(`^[0-9A-Z]$`)

// Save implements connectors.CarrierSettings.
func (s *Settings) Save(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error {
	to := sqlc.SaveCarrierSettingsParams{CarrierID: shared.FormID(form.Get("carrier_id")), Book: form.Get("book") != "", Follow: form.Get("follow") != "",
		ProductDomestic: strings.ToUpper(strings.TrimSpace(form.Get("product_domestic"))), ProductAbroad: strings.ToUpper(strings.TrimSpace(form.Get("product_abroad"))), ConnectionID: connectionID, CompanyID: companyID}
	if !product.MatchString(to.ProductDomestic) || !product.MatchString(to.ProductAbroad) {
		return invalid("Kode layanan DHL punya satu huruf atau angka, misalnya P", "The code of a service of DHL is one letter or digit, such as P")
	}
	if (to.Book || to.Follow) && to.CarrierID == 0 {
		return invalid("Pilih ekspedisi yang muatannya dipesan lewat koneksi ini", "Choose the carrier whose loads are booked through this connection")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		before, err := q.CarrierSettings(ctx, sqlc.CarrierSettingsParams{ConnectionID: connectionID, CompanyID: companyID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("parcels: read settings: %w", err)
		}
		_, err = q.SaveCarrierSettings(ctx, to)
		var problem *pgconn.PgError
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return connectors.ErrConnectionNotFound
		case errors.As(err, &problem) && problem.ConstraintName == "carrier_settings_carrier":
			return invalid("Ekspedisi ini sudah dipesan lewat koneksi lain", "This carrier is booked through another connection already")
		case errors.As(err, &problem) && problem.Code == "23514": // no carrier: there is none of that number
			return invalid("Ekspedisi ini tidak dapat dipakai sekarang", "This carrier cannot be used now")
		case err != nil:
			return fmt.Errorf("parcels: save settings: %w", err)
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "carrier", Entity: "connection", EntityID: strconv.FormatInt(connectionID, 10), Meta: map[string]any{
			"carrier_id": to.CarrierID, "book": to.Book, "book_before": before.Book, "follow": to.Follow, "follow_before": before.Follow, "product_domestic": to.ProductDomestic, "product_abroad": to.ProductAbroad}})
	})
}
