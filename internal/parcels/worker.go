package parcels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

const (
	atOnce = 4               // carriers
	runFor = 2 * time.Minute // nothing is begun after that
	// Timeout is how long a run can take: the carrier may think about the last question for a while.
	Timeout = runFor + 3*time.Minute
)

// Carriers opens carriers. *connectors.Service is one.
type Carriers interface {
	Carrier(ctx context.Context, companyID, connectionID int64) (*connectors.Carriage, error)
}

// Loads is where it is recorded what has become of parcels. *distribution.Loads is one.
type Loads interface {
	Arrive(ctx context.Context, by distribution.Actor, id, document int64, at time.Time, kinds []string) error
	Fail(ctx context.Context, by distribution.Actor, id, document int64, reason string, back bool, kinds []string) error
}

// Worker asks the carriers.
type Worker struct {
	pool     *pgxpool.Pool
	queries  *sqlc.Queries
	carriers Carriers
	loads    Loads
	actor    int64
	logger   *slog.Logger
}

// NewWorker returns a worker that acts in the name of the system user.
func NewWorker(pool *pgxpool.Pool, carriers Carriers, loads Loads, systemUserID int64, logger *slog.Logger) *Worker {
	return &Worker{pool: pool, queries: sqlc.New(pool), carriers: carriers, loads: loads, actor: systemUserID, logger: logger}
}

// Registrar is the part of *outbox.Dispatcher that takes news.
type Registrar interface {
	Register(eventType string, handler outbox.Handler)
}

// Register takes the notices of carriers. They only say which parcels to ask about, so nothing in them has to be believed.
func (w *Worker) Register(news Registrar) {
	news.Register(connectors.ParcelsMoved, func(ctx context.Context, event outbox.Event) error {
		var about struct {
			Numbers []string `json:"numbers"`
		}
		if err := json.Unmarshal(event.Payload, &about); err != nil {
			return fmt.Errorf("parcels: read a notice: %w: %w", err, outbox.ErrPermanent)
		}
		if len(about.Numbers) == 0 {
			return nil // of an earlier release, which kept them as they came
		}
		return w.queries.LookForParcels(ctx, sqlc.LookForParcelsParams{ConnectionID: event.AggregateID, CompanyID: event.CompanyID, Numbers: about.Numbers})
	})
}

var noAnswer = say("Jawaban ekspedisi tidak sampai, jadi belum diketahui apakah pemesanan ini diterimanya", "The answer of the carrier did not arrive, so it is not known whether it has taken this booking")

// Run asks every carrier what it is to be asked now, several at once. What goes wrong with a carrier is stored with it and is
// no error of the run.
func (w *Worker) Run(ctx context.Context) error {
	lost, err := w.queries.LostBookings(ctx, noAnswer)
	failures := []error{err, w.queries.LostPickups(ctx, noAnswer), w.queries.TidyBookings(ctx)}
	for _, one := range lost {
		w.logger.WarnContext(ctx, "a carrier was asked, and the program stopped before the answer", slog.Int64("booking_id", one.ID))
	}
	due, err := w.queries.CarriersToWorkFor(ctx)
	if err != nil {
		return errors.Join(append(failures, fmt.Errorf("parcels: look for carriers: %w", err))...)
	}
	var mu sync.Mutex
	var working sync.WaitGroup
	free, until := make(chan struct{}, atOnce), time.Now().Add(runFor)
	for _, one := range due {
		free <- struct{}{}
		if ctx.Err() != nil || time.Now().After(until) {
			<-free
			break
		}
		working.Go(func() {
			defer func() { <-free }()
			if err := w.workFor(ctx, one.CompanyID, one.ConnectionID, until); err != nil {
				mu.Lock()
				failures = append(failures, fmt.Errorf("parcels: connection %d: %w", one.ConnectionID, err))
				mu.Unlock()
			}
		})
	}
	working.Wait()
	return errors.Join(failures...)
}

// down is an error of the carrier itself, and not about one booking: nothing else is asked of it in this run.
type down struct{ error }

func (d down) Unwrap() error { return d.error }

// run is the work for one connection.
type run struct {
	*Worker
	company, connection int64
	carrier             *connectors.Carriage
}

func (w *Worker) workFor(ctx context.Context, companyID, connectionID int64, until time.Time) error {
	r := &run{Worker: w, company: companyID, connection: connectionID}
	var err error
	if r.carrier, err = w.carriers.Carrier(ctx, companyID, connectionID); errors.Is(err, connectors.ErrConnectionDisabled) {
		return nil
	} else if err != nil {
		return err
	}
	tasks, err := w.queries.BookingsToWorkFor(ctx, sqlc.BookingsToWorkForParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil {
		return err
	}
	ran := sqlc.CarrierRanParams{ConnectionID: connectionID, CompanyID: companyID}
	var failures []error
	for _, task := range tasks {
		if ctx.Err() != nil || time.Now().After(until) {
			break
		}
		err := map[string]func(context.Context, int64) error{"BOOK": r.book, "FETCH": r.fetch, "DO_NOT_FETCH": r.doNotFetch, "FIND": r.find, "TRACK": r.track}[task.Task](ctx, task.ID)
		var itself down
		if errors.As(err, &itself) {
			ran.Failed, ran.Trouble = true, shared.CleanText(itself.Error(), 500)
			var busy connectors.TooBusy
			if errors.As(itself, &busy) {
				ran.Pause = busy.For.Seconds()
			}
			break
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("booking %d: %w", task.ID, err))
		}
	}
	ctx = context.WithoutCancel(ctx)
	return errors.Join(append(failures, r.queries.CarrierRan(ctx, ran), r.records(ctx))...)
}

func (r *run) by() distribution.Actor {
	return distribution.Actor{UserID: r.actor, CompanyID: r.company}
}

// undone says whether the carrier has certainly not done what it was asked for, and can be asked again.
func undone(err error) bool {
	var busy connectors.TooBusy
	return errors.Is(err, connectors.ErrNothingSent) || errors.As(err, &busy)
}

// stillWanted looks, right before the carrier is asked, whether the goods of a booking still wait: a delivery may have been
// cancelled meanwhile. do gets the reason why not, or nothing, and claims the booking. It is false if there is nothing to ask,
// also because somebody else does.
func (r *run) stillWanted(ctx context.Context, id int64, do func(q *sqlc.Queries, tx pgx.Tx, b sqlc.CarrierBooking, why string) error, states ...string) (still bool, err error) {
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := r.queries.WithTx(tx)
		b, err := q.Booking(ctx, sqlc.BookingParams{ID: id, CompanyID: r.company})
		if err != nil {
			return err
		}
		why, err := hindrance(ctx, q, b, states...) // locks the load, and then the booking is as it is
		if err != nil {
			return err
		}
		if b, err = q.BookingToChange(ctx, sqlc.BookingToChangeParams{ID: id, CompanyID: r.company}); err != nil {
			return err
		}
		still = why == ""
		return do(q, tx, b, why)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return still && err == nil, err
}

// book asks the carrier to take parcels. What came of it is stored even if the program is told to stop meanwhile.
func (r *run) book(ctx context.Context, id int64) error {
	var b sqlc.CarrierBooking
	still, err := r.stillWanted(ctx, id, func(q *sqlc.Queries, tx pgx.Tx, was sqlc.CarrierBooking, why string) (err error) {
		if why != "" {
			if was.State != Waiting {
				return pgx.ErrNoRows
			}
			return errors.Join(drop(ctx, q, was, why, why), record(ctx, tx, r.by(), was.LoadID, "booking_cancelled", was.Reference, why))
		}
		b, err = q.AskCarrier(ctx, sqlc.AskCarrierParams{ID: id, CompanyID: r.company})
		return err
	}, distribution.LoadPlanned)
	if err != nil || !still {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	var asked connectors.CarrierBooking
	if err := json.Unmarshal(b.Asked, &asked); err != nil {
		return err
	}
	answer, err := r.carrier.Book(ctx, asked)
	switch {
	case err == nil:
		return r.booked(ctx, b, asked, answer)
	case undone(err):
		return errors.Join(r.queries.CarrierNotAsked(ctx, sqlc.CarrierNotAskedParams{Trouble: say("Ekspedisi belum dapat dihubungi; dicoba lagi", "The carrier was not reached yet; it is tried again"), ID: id, CompanyID: r.company}), down{err})
	case errors.Is(err, connectors.ErrRefused):
		return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			q, trouble := r.queries.WithTx(tx), shared.CleanText(err.Error(), 600)
			return errors.Join(q.CarrierRefused(ctx, sqlc.CarrierRefusedParams{Trouble: trouble, ID: id, CompanyID: r.company}),
				q.FreeBookedDocuments(ctx, sqlc.FreeBookedDocumentsParams{BookingID: id, CompanyID: r.company}),
				record(ctx, tx, r.by(), b.LoadID, "booking_refused", b.Reference, "")) // the history is kept, and the words may quote the receiver
		})
	}
	r.logger.WarnContext(ctx, "a carrier did not answer a booking", slog.Int64("booking_id", id)) // what it says may name the receiver
	return errors.Join(r.queries.CarrierUnclear(ctx, sqlc.CarrierUnclearParams{Trouble: noAnswer + "\n" + shared.CleanText(err.Error(), 500), ID: id, CompanyID: r.company}), down{errors.New(noAnswer)})
}

func (r *run) booked(ctx context.Context, b sqlc.CarrierBooking, asked connectors.CarrierBooking, answer connectors.CarrierAnswer) error {
	pickup, trouble := "", ""
	if asked.Pickup {
		if pickup = Booked; answer.Pickup == "" {
			pickup, trouble = Refused, say("Ekspedisi tidak menyebut nomor penjemputan", "The carrier names no number of a pickup")
			for _, warning := range answer.Warnings {
				trouble += "\n" + shared.CleanText(warning, 200)
			}
		}
	}
	// A price that cannot be stored is no reason to forget the number.
	if price, err := fx.ParseDecimal(answer.Price); err != nil || price.Cmp(fx.Decimal{}) < 0 || price.Cmp(fx.MustDecimal("1000000000000000")) >= 0 {
		answer.Price = ""
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := r.queries.WithTx(tx)
		if _, err := q.CarrierBooked(ctx, sqlc.CarrierBookedParams{TrackingNumber: answer.Number, Proven: true, Price: answer.Price, Currency: shared.CleanText(answer.Currency, 3), Pickup: pickup, PickupNumber: shared.CleanText(answer.Pickup, 40), PickupTrouble: trouble, ID: b.ID, CompanyID: r.company}); err != nil {
			return fmt.Errorf("store %s: %w", answer.Number, err)
		}
		for _, paper := range answer.Papers {
			if len(paper.Content) == 0 {
				continue
			}
			if err := q.AddPaper(ctx, sqlc.AddPaperParams{BookingID: b.ID, CompanyID: r.company, Kind: shared.CleanText(paper.Kind, 40), Format: shared.CleanText(paper.Format, 10), Content: paper.Content}); err != nil {
				return err
			}
		}
		if err := q.NumberBookedDocuments(ctx, sqlc.NumberBookedDocumentsParams{TrackingNumber: answer.Number, BookingID: b.ID, CompanyID: r.company}); err != nil {
			return err
		}
		return record(ctx, tx, r.by(), b.LoadID, "booking_taken", b.Reference, answer.Number)
	})
}

// find looks for a booking whose answer never came. That the carrier does not know it proves nothing: it may only not have
// got so far. So it stays unclear until the carrier knows it, or somebody has settled it.
func (r *run) find(ctx context.Context, id int64) error {
	b, err := r.queries.Booking(ctx, sqlc.BookingParams{ID: id, CompanyID: r.company})
	if err != nil {
		return err
	}
	number, err := r.carrier.Find(ctx, b.Reference, b.AskedAt.Time)
	if err != nil {
		return r.later(ctx, b, err)
	}
	if number == "" {
		return r.later(ctx, b, nil)
	}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := r.queries.WithTx(tx)
		// While the carrier was asked, somebody may have settled it and booked again. What it is now decides.
		if _, err := locked(ctx, q, r.company, b.LoadID); err != nil {
			return err
		}
		if b, err = q.BookingToChange(ctx, sqlc.BookingToChangeParams{ID: id, CompanyID: r.company}); err != nil {
			return err
		}
		if b.State != Unclear && b.State != Refused {
			return errMovedOn
		}
		if b.State == Refused { // somebody has said that the carrier does not have it
			if _, err := q.CarrierHasItAfterAll(ctx, sqlc.CarrierHasItAfterAllParams{TrackingNumber: number, Trouble: afterAll(number), ID: id, CompanyID: r.company}); err != nil {
				return err
			}
			return record(ctx, tx, r.by(), b.LoadID, "booking_turned_up", b.Reference, number)
		}
		if err := found(ctx, q, b, number, true); err != nil {
			return err
		}
		return record(ctx, tx, r.by(), b.LoadID, "booking_found", b.Reference, number)
	})
	if errors.Is(err, errMovedOn) || errors.Is(err, pgx.ErrNoRows) { // somebody was faster
		return nil
	}
	if err = oneNumber(err); err != nil {
		var taken *shared.ValidationError
		if errors.As(err, &taken) {
			return r.queries.LookAgain(ctx, sqlc.LookAgainParams{Trouble: noted(number + ": " + taken.Error()), ID: id, CompanyID: r.company})
		}
	}
	return err
}

func afterAll(number string) string {
	return say("Ekspedisi ternyata memilikinya, dengan nomor %s. Jika barangnya sudah dipesan lagi, ada dua kiriman dan mungkin dua kurir: pakai satu, dan batalkan yang lain pada ekspedisi", "The carrier has it after all, with the number %s. If the goods were booked again, there are two shipments and maybe two couriers: use one, and cancel the other at the carrier", number)
}

// later looks again some time later. A refusal is about this booking only, anything else about the carrier.
func (r *run) later(ctx context.Context, b sqlc.CarrierBooking, cause error) error {
	var trouble pgtype.Text // as it is
	if errors.Is(cause, connectors.ErrRefused) {
		trouble, cause = noted(shared.CleanText(cause.Error(), 600)), nil
	}
	err := r.queries.LookAgain(context.WithoutCancel(ctx), sqlc.LookAgainParams{Trouble: trouble, ID: b.ID, CompanyID: r.company})
	if cause != nil {
		return errors.Join(err, down{cause})
	}
	return err
}

func (r *run) fetch(ctx context.Context, id int64) error {
	var b sqlc.CarrierBooking
	still, err := r.stillWanted(ctx, id, func(q *sqlc.Queries, _ pgx.Tx, was sqlc.CarrierBooking, why string) (err error) {
		if why != "" {
			return q.PickupAnswered(ctx, sqlc.PickupAnsweredParams{Pickup: Cancelled, Trouble: why, ID: id, CompanyID: r.company, Was: Waiting})
		}
		b, err = q.AskForPickup(ctx, sqlc.AskForPickupParams{ID: id, CompanyID: r.company})
		return err
	}, distribution.LoadPlanned, distribution.LoadInTransit)
	if err != nil || !still {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	var asked connectors.CarrierBooking
	if err := json.Unmarshal(b.Asked, &asked); err != nil {
		return err
	}
	number, err := r.carrier.Fetch(ctx, b.TrackingNumber, asked)
	to := sqlc.PickupAnsweredParams{Pickup: Booked, PickupNumber: shared.CleanText(number, 40), ID: id, CompanyID: r.company, Was: Asking}
	switch {
	case err == nil:
		return r.queries.PickupAnswered(ctx, to)
	case undone(err):
		to.Pickup = Waiting
		return errors.Join(r.queries.PickupAnswered(ctx, to), down{err})
	case errors.Is(err, connectors.ErrRefused):
		to.Pickup, to.Trouble = Refused, shared.CleanText(err.Error(), 600)
		return r.queries.PickupAnswered(ctx, to)
	}
	to.Pickup, to.Trouble = Unclear, noAnswer+"\n"+shared.CleanText(err.Error(), 500)
	return errors.Join(r.queries.PickupAnswered(ctx, to), down{errors.New(noAnswer)})
}

// doNotFetch tells the carrier that nobody is to come. That can be said twice, so it is said until there is an answer.
func (r *run) doNotFetch(ctx context.Context, id int64) error {
	b, err := r.queries.Booking(ctx, sqlc.BookingParams{ID: id, CompanyID: r.company})
	if err != nil {
		return err
	}
	company := "Odyssey"
	var asked connectors.CarrierBooking
	if err := json.Unmarshal(b.Asked, &asked); err == nil && asked.Sender.Name != "" {
		company = asked.Sender.Name
	}
	err = r.carrier.DoNotFetch(ctx, b.PickupNumber, company, b.PickupReason)
	to := sqlc.PickupAnsweredParams{Pickup: Cancelled, ID: id, CompanyID: r.company, Was: Cancelling}
	switch {
	case errors.Is(err, connectors.ErrRefused): // somebody still comes
		to.Pickup, to.Trouble = Booked, shared.CleanText(err.Error(), 600)
	case err != nil:
		to.Pickup, to.Trouble = Cancelling, shared.CleanText(err.Error(), 600)
		return errors.Join(r.queries.PickupAnswered(context.WithoutCancel(ctx), to), r.later(ctx, b, err))
	}
	return r.queries.PickupAnswered(context.WithoutCancel(ctx), to)
}

// problems are the codes of the carrier after which somebody may have to do something. What it says is shown in its words.
var problems = []string{"BA", "CA", "CD", "CM", "CS", "DS", "HP", "MC", "MS", "ND", "NH", "OH", "RD", "RR", "SC", "SS", "TD", "UD"}

const (
	codeArrived  = "OK"
	codeReturned = "RT"
)

// standing works out how it goes, from everything that has happened and in whatever order it became known: the first arrival or
// return decides, and without one the last thing that happened. What arrives after a return is back at the sender. all says that
// every parcel has got there; the last one says when.
func standing(news []sqlc.NewsOfBookingRow, all bool) (string, time.Time) {
	how, at := "", time.Time{}
	last := time.Time{}
	for _, one := range news {
		if one.Code == codeArrived {
			last = one.HappenedAt.Time
		}
	}
	for _, one := range news { // the oldest first
		at = one.HappenedAt.Time
		switch {
		case one.Code == codeReturned:
			return Returned, at
		case one.Code == codeArrived && all:
			return Delivered, last
		case slices.Contains(problems, one.Code):
			how = Failed
		default:
			how = Moving
		}
	}
	return how, at
}

// complete says whether an arrival is that of all parcels. The carrier has to say it of each one that was booked and that it
// lists. A booking of one parcel needs no list.
func complete(track connectors.CarrierTrack, booked int) bool {
	return booked == 1 && track.Pieces <= 1 || track.Arrived >= max(booked, track.Pieces)
}

func (r *run) track(ctx context.Context, id int64) error {
	b, err := r.queries.Booking(ctx, sqlc.BookingParams{ID: id, CompanyID: r.company})
	if err != nil {
		return err
	}
	track, err := r.carrier.Track(ctx, b.TrackingNumber)
	if err != nil {
		return r.later(ctx, b, err)
	}
	var asked connectors.CarrierBooking
	if err := json.Unmarshal(b.Asked, &asked); err != nil {
		return err
	}
	booked := 0
	for _, p := range asked.Parcels {
		booked += p.Count
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := r.queries.WithTx(tx)
		now, err := q.BookingToChange(ctx, sqlc.BookingToChangeParams{ID: id, CompanyID: r.company})
		if err != nil || now.TrackingNumber != b.TrackingNumber { // corrected meanwhile
			return err
		}
		trouble := ""
		if named := len(track.References) > 0; named {
			if !slices.ContainsFunc(track.References, func(one string) bool { return strings.EqualFold(one, b.Reference) }) {
				if err := q.ForeignParcels(ctx, sqlc.ForeignParcelsParams{ID: id, CompanyID: r.company}); err != nil {
					return err
				}
				if !b.Typed {
					return q.LookAgain(ctx, sqlc.LookAgainParams{Trouble: noted(say("Ekspedisi sendiri memberi nomor %s untuk pemesanan ini, tetapi menyebut referensi lain. Sampai jelas, tidak ada yang dicatat sendiri; tanyakan ekspedisi, atau catat kedatangannya pada muatan", "The carrier itself gave the number %s for this booking, but names another reference with it. Until that is clear nothing is recorded by itself; ask the carrier, or record the arrival on the load", b.TrackingNumber)), ID: id, CompanyID: r.company})
				}
				return q.LookAgain(ctx, sqlc.LookAgainParams{Trouble: noted(say("Nomor %s milik paket lain: ekspedisi menyebut referensi lain. Tidak ada yang dicatat pada muatan; perbaiki nomornya", "The number %s is that of other parcels: the carrier names another reference. Nothing is recorded on the load; correct the number", b.TrackingNumber)), ID: id, CompanyID: r.company})
			}
			b.Proven = true
		} else if !b.Proven && len(track.News) > 0 {
			trouble = say("Ekspedisi tidak menyebut referensi untuk nomor ini, jadi kedatangannya tidak dicatat sendiri; catat pada muatan", "The carrier names no reference for this number, so an arrival is not recorded by itself; record it on the load")
		}
		if err := q.ProvenParcels(ctx, sqlc.ProvenParcelsParams{Proven: b.Proven, ID: id, CompanyID: r.company}); err != nil {
			return err
		}
		for _, one := range track.News {
			if err := q.AddCarrierNews(ctx, sqlc.AddCarrierNewsParams{BookingID: id, CompanyID: r.company, HappenedAt: stamp(one.At), Code: one.Code, Said: one.Said, Place: one.Place, SignedBy: one.SignedBy}); err != nil {
				return err
			}
		}
		news, err := q.NewsOfBooking(ctx, sqlc.NewsOfBookingParams{BookingID: id, CompanyID: r.company})
		if err != nil {
			return err
		}
		if how, at := standing(news, complete(track, booked)); how != "" {
			if err := q.BookingStands(ctx, sqlc.BookingStandsParams{Standing: how, StandingAt: stamp(at), Pieces: int32(max(booked, track.Pieces)), PiecesArrived: int32(track.Arrived), ID: id, CompanyID: r.company}); err != nil {
				return err
			}
		}
		return q.LookAgain(ctx, sqlc.LookAgainParams{Trouble: noted(trouble), ID: id, CompanyID: r.company})
	})
}

func noted(text string) pgtype.Text { return pgtype.Text{String: text, Valid: true} }

func stamp(at time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: at, Valid: true} }

// records writes on the loads what has become of parcels.
func (r *run) records(ctx context.Context) error {
	due, err := r.queries.BookingsToRecord(ctx, sqlc.BookingsToRecordParams{CompanyID: r.company, ConnectionID: r.connection})
	if err != nil {
		return err
	}
	var failures []error
	for _, one := range due {
		err := r.recordOne(ctx, one)
		if err == nil {
			err = r.queries.BookingRecorded(ctx, sqlc.BookingRecordedParams{StandingAt: one.StandingAt, ID: one.ID, CompanyID: r.company})
		} else {
			r.logger.WarnContext(ctx, "record what became of parcels", slog.Int64("booking_id", one.ID), slog.Any("error", err))
			err = r.queries.BookingNotRecorded(ctx, sqlc.BookingNotRecordedParams{Trouble: shared.CleanText(say("Belum dapat dicatat pada muatan", "It cannot be recorded on the load yet")+"\n"+shared.UserMessage(err), 600), ID: one.ID, CompanyID: r.company})
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// recordOne records the arrival of deliveries, or that something did not get there. What a transfer brings, people count and
// receive on its page; goods that come back, too.
func (r *run) recordOne(ctx context.Context, b sqlc.BookingsToRecordRow) error {
	documents, err := r.queries.DocumentsOfBooking(ctx, sqlc.DocumentsOfBookingParams{BookingID: b.ID, CompanyID: r.company})
	if err != nil {
		return err
	}
	reason := ""
	if b.Standing != Delivered {
		news, err := r.queries.NewsOfBooking(ctx, sqlc.NewsOfBookingParams{BookingID: b.ID, CompanyID: r.company})
		if err != nil {
			return err
		}
		for _, one := range news {
			if one.HappenedAt.Time.Equal(b.StandingAt.Time) && (one.Code == codeReturned || b.Standing == Failed) {
				reason = one.Said
			}
		}
		reason = r.carrier.Connection.Name + " " + b.TrackingNumber + ": " + reason
	}
	for _, d := range documents {
		if d.State != distribution.DocumentOnWay { // somebody was faster
			continue
		}
		if b.Standing != Delivered {
			err = r.loads.Fail(ctx, r.by(), b.LoadID, d.ID, reason, false, []string{d.Kind})
		} else if d.Kind == distribution.KindDelivery {
			at := b.StandingAt.Time
			if d.ActualDispatchAt.Valid && at.Before(d.ActualDispatchAt.Time) { // it was only recorded later that the load has left
				at = d.ActualDispatchAt.Time
			}
			if at.After(time.Now()) { // the time of another zone
				at = time.Now()
			}
			err = r.loads.Arrive(ctx, r.by(), b.LoadID, d.ID, at, []string{distribution.KindDelivery})
		}
		if err != nil && !errors.Is(err, distribution.ErrLoadMovedOn) {
			return err
		}
	}
	return nil
}
