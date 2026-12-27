package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Carrier is what the adapter of a carrier can do besides its notices. Weights are in kilograms, lengths in centimetres.
type Carrier interface {
	// Book has parcels carried. It is asked once: after an error that is neither ErrRefused nor ErrNothingSent nobody knows
	// whether the carrier has taken it.
	Book(ctx context.Context, conn *Connection, parcels CarrierBooking) (CarrierAnswer, error)
	// Find looks for a booking by our reference and returns its number, or nothing. A carrier that knows of none may only
	// not have heard of it yet.
	Find(ctx context.Context, conn *Connection, reference string, since time.Time) (string, error)
	// Fetch asks for somebody who takes parcels that are booked. It is asked once, as Book.
	Fetch(ctx context.Context, conn *Connection, number string, parcels CarrierBooking) (string, error)
	// DoNotFetch takes that back. It can be asked again, also when nobody would have come.
	DoNotFetch(ctx context.Context, conn *Connection, pickup, who, reason string) error
	// Track says what has happened to parcels until now, or nothing if the carrier has not seen them yet.
	Track(ctx context.Context, conn *Connection, number string) (CarrierTrack, error)
}

// ErrNothingSent is about a carrier that was not reached, or does not let us in: it has not done what it was asked for, and
// can be asked again.
var ErrNothingSent = errors.New("the carrier was not asked")

// ParcelsMoved is a notice of a carrier that something has happened to parcels.
const ParcelsMoved = "shipment.status_updated"

// CarrierParty is who sends parcels or gets them.
type CarrierParty struct {
	Company string `json:"company"`
	Name    string `json:"name"`
	Phone   string `json:"phone"`
	Email   string `json:"email,omitempty"`
	Address string `json:"address"`
	City    string `json:"city"`
	Postal  string `json:"postal"`
	Country string `json:"country"` // two letters
}

// CarrierParcel is a number of parcels that are alike.
type CarrierParcel struct {
	Count  int         `json:"count"`
	Weight json.Number `json:"weight"` // of each
	Length json.Number `json:"length"`
	Width  json.Number `json:"width"`
	Height json.Number `json:"height"`
}

// CarrierGood is goods that customs are told of.
type CarrierGood struct {
	Name   string      `json:"name"`
	Code   string      `json:"code,omitempty"` // HS
	Pieces int64       `json:"pieces"`
	Price  json.Number `json:"price"`  // of one
	Weight json.Number `json:"weight"` // of all of them
}

// CarrierBooking is what a carrier is asked to carry.
type CarrierBooking struct {
	Reference string          `json:"reference"`
	Product   string          `json:"product"` // what the carrier calls its service
	Ready     time.Time       `json:"ready"`
	Pickup    bool            `json:"pickup"`
	Close     string          `json:"close,omitempty"` // until when somebody is there, as 17:00
	Place     string          `json:"place,omitempty"` // where the parcels are
	Remark    string          `json:"remark,omitempty"`
	Sender    CarrierParty    `json:"sender"`
	Receiver  CarrierParty    `json:"receiver"`
	Parcels   []CarrierParcel `json:"parcels"`
	Content   string          `json:"content"`
	// For customs, if it leaves the country.
	Goods    []CarrierGood `json:"goods,omitempty"`
	Currency string        `json:"currency,omitempty"`
	Origin   string        `json:"origin,omitempty"` // country where the goods were made
	Invoice  string        `json:"invoice,omitempty"`
	Terms    string        `json:"terms,omitempty"` // such as DAP
}

// Abroad says whether parcels leave the country.
func (b CarrierBooking) Abroad() bool { return b.Sender.Country != b.Receiver.Country }

// CarrierPaper is a label, or another paper that goes with parcels.
type CarrierPaper struct {
	Kind, Format string
	Content      []byte
}

// CarrierAnswer is what a carrier says to a booking. Price is empty if it names none.
type CarrierAnswer struct {
	Number, Pickup  string
	Price, Currency string
	Papers          []CarrierPaper
	Warnings        []string
}

// CarrierNews is something that has happened to parcels.
type CarrierNews struct {
	At                time.Time
	Code, Said, Place string
	SignedBy          string
}

// CarrierTrack is all of it. Pieces is how many parcels the carrier lists, and Arrived of how many of them it says that they got
// there. References are those of the sender, if it names them.
type CarrierTrack struct {
	News            []CarrierNews
	Pieces, Arrived int
	References      []string
}

// Carriage is the connection to one carrier. Its errors name no secret.
type Carriage struct {
	Connection Connection
	adapter    Carrier
	vault      *shared.Vault
}

// Carrier opens a connection of a company to a carrier. One that is switched off is ErrConnectionDisabled.
func (s *Service) Carrier(ctx context.Context, companyID, connectionID int64) (*Carriage, error) {
	conn, adapter, err := s.connection(ctx, companyID, connectionID)
	if err != nil {
		return nil, err
	}
	carrier, ok := adapter.(Carrier)
	if !ok {
		return nil, fmt.Errorf("%w: %q is no carrier", ErrUnknownProvider, conn.Provider)
	}
	return &Carriage{Connection: conn, adapter: carrier, vault: s.vault}, nil
}

func (c *Carriage) clean(err error) error {
	if err == nil {
		return nil
	}
	text := withoutSecrets(c.vault, &c.Connection, err.Error())
	if text == err.Error() {
		return err
	}
	var busy TooBusy
	if errors.As(err, &busy) {
		return cleaned{text, busy}
	}
	for _, kind := range []error{ErrNothingSent, ErrRefused, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, kind) {
			return cleaned{text, kind}
		}
	}
	return errors.New(text)
}

// Book has parcels carried.
func (c *Carriage) Book(ctx context.Context, parcels CarrierBooking) (CarrierAnswer, error) {
	answer, err := c.adapter.Book(ctx, &c.Connection, parcels)
	return answer, c.clean(err)
}

// Find looks for a booking by our reference.
func (c *Carriage) Find(ctx context.Context, reference string, since time.Time) (string, error) {
	number, err := c.adapter.Find(ctx, &c.Connection, reference, since)
	return number, c.clean(err)
}

// Fetch asks for somebody who takes parcels.
func (c *Carriage) Fetch(ctx context.Context, number string, parcels CarrierBooking) (string, error) {
	pickup, err := c.adapter.Fetch(ctx, &c.Connection, number, parcels)
	return pickup, c.clean(err)
}

// DoNotFetch takes that back.
func (c *Carriage) DoNotFetch(ctx context.Context, pickup, who, reason string) error {
	return c.clean(c.adapter.DoNotFetch(ctx, &c.Connection, pickup, who, reason))
}

// Track says what has happened to parcels until now.
func (c *Carriage) Track(ctx context.Context, number string) (CarrierTrack, error) {
	track, err := c.adapter.Track(ctx, &c.Connection, number)
	return track, c.clean(err)
}
