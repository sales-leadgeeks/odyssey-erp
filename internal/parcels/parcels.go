// Package parcels has a carrier take what is on a load, through the interface of the carrier: it books, keeps the label, has
// the parcels fetched, and records on the load what happens to them. Each connection has two switches for it, both off until
// somebody turns them on. It is part of the release profile full only.
//
// People only write down here what they want (Service). The worker asks the carrier, every minute (Worker). A carrier does
// not notice when it is asked twice for the same, so it is asked once; if no answer comes, the booking is UNCLEAR until the
// carrier knows its reference, or somebody has looked it up there.
package parcels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// The states of a booking, and of a pickup, which can also be on its way to being cancelled.
const (
	Waiting    = "WAITING"
	Asking     = "ASKING"
	Booked     = "BOOKED"
	Refused    = "REFUSED"
	Unclear    = "UNCLEAR"
	Cancelling = "CANCELLING"
	Cancelled  = "CANCELLED"
)

// How it goes with parcels.
const (
	Moving    = "MOVING"
	Failed    = "FAILED"
	Returned  = "RETURNED"
	Delivered = "DELIVERED"
)

const (
	rowsOfParcels = 5
	mostParcels   = 99
)

// say puts a text together in both languages, as "Indonesian / English".
func say(indonesian, english string, args ...any) string {
	for i, arg := range args {
		if text, ok := arg.(string); ok {
			args[i] = strings.Join(strings.Fields(strings.ReplaceAll(text, " / ", "/")), " ")
		}
	}
	return fmt.Sprintf(indonesian, args...) + " / " + fmt.Sprintf(english, args...)
}

func invalid(indonesian, english string, args ...any) error {
	return shared.NewValidationError("", say(indonesian, english, args...))
}

var errMovedOn = shared.NewValidationError("", "Pemesanan ini sudah berubah; lihat keadaannya sekarang / This booking has moved on; see how it is now")

// Service is what people do.
type Service struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewService returns the service.
func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool, queries: sqlc.New(pool)} }

// Draft is a form for the parcels that go to one place.
type Draft struct {
	LoadID     int64
	Load       string
	Connection string
	Stop       int32
	Documents  []sqlc.LoadDocumentsToBookRow
	Form       url.Values
	Goods      []sqlc.GoodsOfDeliveriesRow // for customs
	Rows       []int                       // of parcels
	carrier    sqlc.CarrierOfLoadRow
	currency   string
}

func ids(documents []sqlc.LoadDocumentsToBookRow, kind string) []int64 {
	var list []int64
	for _, d := range documents {
		if d.Kind == kind {
			list = append(list, d.DocumentID)
		}
	}
	return list
}

var errNotToBook = shared.NewValidationError("", "Muatan ini tidak dapat dipesankan sekarang: pilih dulu ekspedisi yang antarmukanya menyala, dan pesan sebelum muatan berangkat / This load cannot be booked now: choose a carrier first whose interface is switched on, and book before the load leaves")

// locked keeps others from changing a load, and reads it then.
func locked(ctx context.Context, q *sqlc.Queries, companyID, loadID int64) (sqlc.LoadToBookRow, error) {
	if err := q.LockLoadToBook(ctx, sqlc.LockLoadToBookParams{LoadID: loadID, CompanyID: companyID}); err != nil {
		return sqlc.LoadToBookRow{}, err
	}
	load, err := q.LoadToBook(ctx, sqlc.LoadToBookParams{LoadID: loadID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		err = distribution.ErrLoadNotFound
	}
	return load, err
}

// draft reads what can be booked for one place of a load.
func (s *Service) draft(ctx context.Context, q *sqlc.Queries, companyID, loadID int64, stop int32) (Draft, error) {
	d := Draft{LoadID: loadID, Stop: stop, Rows: make([]int, rowsOfParcels)}
	load, err := locked(ctx, q, companyID, loadID)
	if err != nil {
		return d, err
	}
	d.Load = load.LoadNumber
	d.carrier, err = q.CarrierOfLoad(ctx, sqlc.CarrierOfLoadParams{LoadID: loadID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && load.State != distribution.LoadPlanned {
		return d, errNotToBook
	}
	if err != nil {
		return d, err
	}
	d.Connection = d.carrier.Name
	all, err := q.LoadDocumentsToBook(ctx, sqlc.LoadDocumentsToBookParams{LoadID: loadID, CompanyID: companyID})
	if err != nil {
		return d, err
	}
	for _, one := range all {
		if one.Stop == stop {
			d.Documents = append(d.Documents, one)
		}
	}
	if len(d.Documents) == 0 {
		return d, invalid("Untuk tujuan ini tidak ada lagi yang perlu dipesan", "There is nothing left to book for this place")
	}
	deliveries := ids(d.Documents, distribution.KindDelivery)
	if len(deliveries) == len(d.Documents) { // customs know the price of what is sold
		if d.Goods, err = q.GoodsOfDeliveries(ctx, sqlc.GoodsOfDeliveriesParams{Ids: deliveries, CompanyID: companyID}); err != nil {
			return d, err
		}
		for _, good := range d.Goods {
			if d.currency != "" && d.currency != good.Currency {
				d.Goods = nil // no invoice has two currencies
				break
			}
			d.currency = good.Currency
		}
	}
	return d, s.fill(ctx, q, companyID, load.OriginWarehouseID, &d)
}

// Draft is an empty form, with what is known already. again is a booking that the carrier has refused, or 0.
func (s *Service) Draft(ctx context.Context, companyID, loadID int64, stop int32, again int64) (d Draft, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if d, err = s.draft(ctx, s.queries.WithTx(tx), companyID, loadID, stop); err != nil || again == 0 {
			return err
		}
		before, err := s.queries.WithTx(tx).Booking(ctx, sqlc.BookingParams{ID: again, CompanyID: companyID})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (before.LoadID != loadID || before.State != Refused && before.State != Cancelled) {
			return nil
		}
		var asked connectors.CarrierBooking
		if err := errors.Join(err, json.Unmarshal(before.Asked, &asked)); err != nil {
			return err
		}
		into(d.Form, asked)
		return nil
	})
	return d, err
}

func party(form url.Values, who string, p connectors.CarrierParty) {
	for name, value := range map[string]string{"company": p.Company, "name": p.Name, "phone": p.Phone, "email": p.Email, "address": p.Address, "city": p.City, "postal": p.Postal, "country": p.Country} {
		form.Set(who+"_"+name, value)
	}
}

// into fills a form with what was asked before, except for the time.
func into(form url.Values, asked connectors.CarrierBooking) {
	party(form, "from", asked.Sender)
	if asked.Receiver.Company != "" {
		party(form, "to", asked.Receiver)
	}
	for i, p := range asked.Parcels {
		for name, value := range map[string]string{"count": strconv.Itoa(p.Count), "weight": p.Weight.String(), "length": p.Length.String(), "width": p.Width.String(), "height": p.Height.String()} {
			form.Set(fmt.Sprintf("%s_%d", name, i), value)
		}
	}
	for name, value := range map[string]string{"content": asked.Content, "place": asked.Place, "remark": asked.Remark, "origin": asked.Origin, "invoice": asked.Invoice, "terms": asked.Terms} {
		if value != "" {
			form.Set(name, value)
		}
	}
}

// soon is the next full hour, as a form has it.
func soon() string {
	return time.Now().In(shared.BusinessLocation).Add(time.Hour).Truncate(time.Hour).Format("2006-01-02T15:04")
}

// fill writes into a form what is known: who has sent parcels from here before, who gets them, and what the goods weigh.
func (s *Service) fill(ctx context.Context, q *sqlc.Queries, companyID, warehouseID int64, d *Draft) error {
	d.Form = url.Values{"ready": {soon()}, "close": {"17:00"}, "terms": {"DAP"}, "origin": {"ID"}, "count_0": {"1"}}
	from, err := q.SenderOfWarehouse(ctx, sqlc.SenderOfWarehouseParams{WarehouseID: warehouseID, CompanyID: companyID})
	if err != nil {
		return err
	}
	sender := connectors.CarrierParty{Company: from.Company, Name: from.Name, Address: from.Address, Country: "ID"}
	if string(from.Sender) != "null" {
		if err := json.Unmarshal(from.Sender, &sender); err != nil {
			return err
		}
	}
	party(d.Form, "from", sender)
	var receiver connectors.CarrierParty
	if first := d.Documents[0]; first.Kind == distribution.KindDelivery {
		to, err := q.CustomerOfDelivery(ctx, sqlc.CustomerOfDeliveryParams{ID: first.DocumentID, CompanyID: companyID})
		if err != nil {
			return err
		}
		receiver = connectors.CarrierParty{Company: to.Name, Name: to.Name, Phone: to.Phone, Email: to.Email, Address: to.Address, City: to.City, Postal: to.Postal, Country: strings.ToUpper(to.Country)}
		d.Form.Set("invoice", to.DocNumber)
	} else {
		to, err := q.WarehouseOfTransfer(ctx, sqlc.WarehouseOfTransferParams{ID: first.DocumentID, CompanyID: companyID})
		if err != nil {
			return err
		}
		receiver = connectors.CarrierParty{Company: to.Company, Name: to.Name, Address: to.Address, Country: "ID"}
	}
	party(d.Form, "to", receiver)
	weight, err := q.WeightOfDocuments(ctx, sqlc.WeightOfDocumentsParams{Deliveries: ids(d.Documents, distribution.KindDelivery), Transfers: ids(d.Documents, distribution.KindTransfer), CompanyID: companyID})
	if err != nil {
		return err
	}
	if weight != "0" {
		d.Form.Set("weight_0", weight)
	}
	for i, good := range d.Goods {
		if good.Weight != "0" {
			d.Form.Set(fmt.Sprintf("net_%d", i), good.Weight)
		}
	}
	return nil
}

var (
	twoLetters = regexp.MustCompile(`^[A-Z]{2}$`)
	hourMinute = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
	hsCode     = regexp.MustCompile(`^[0-9.]{4,18}$`)
	// Terms are the usual ones for parcels.
	terms = []string{"DAP", "DDP", "CPT", "CIP", "FCA", "EXW"}
)

func readParty(form url.Values, who, indonesian, english string) (connectors.CarrierParty, error) {
	text := func(name string, limit int) string {
		return shared.CleanText(strings.Join(strings.Fields(form.Get(who+"_"+name)), " "), limit)
	}
	p := connectors.CarrierParty{Company: text("company", 100), Name: text("name", 100), Phone: text("phone", 40), Email: text("email", 70), Address: text("address", 400), City: text("city", 45), Postal: text("postal", 12), Country: strings.ToUpper(text("country", 60))}
	if p.Company == "" || p.Name == "" || p.Phone == "" || p.Address == "" || p.City == "" {
		return p, invalid("%[1]s: isi perusahaan, nama, telepon, alamat, dan kota", "%[2]s: fill in the company, the name, the phone, the address and the city", indonesian, english)
	}
	if !twoLetters.MatchString(p.Country) {
		return p, invalid("%[1]s: tulis negara dengan dua huruf, misalnya ID atau SG", "%[2]s: write the country with two letters, such as ID or SG", indonesian, english)
	}
	if p.Country == "ID" && !regexp.MustCompile(`^\d{5}$`).MatchString(p.Postal) {
		return p, invalid("%[1]s: kode pos di Indonesia punya lima angka", "%[2]s: a postcode in Indonesia has five digits", indonesian, english)
	}
	return p, nil
}

func measure(form url.Values, name string, decimals, most int) (json.Number, error) {
	value, err := fx.ParseDecimal(strings.Replace(strings.TrimSpace(form.Get(name)), ",", ".", 1))
	if err != nil || value.Cmp(fx.Decimal{}) <= 0 || value.Cmp(fx.MustDecimal(strconv.Itoa(most))) > 0 || value.Round(decimals).Cmp(value) != 0 {
		return "", errors.New(name)
	}
	return json.Number(plain(value)), nil
}

// plain writes a number without zeros at its end.
func plain(value fx.Decimal) string {
	text := value.String()
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}

// readyAt reads when parcels can be fetched, and until when somebody is there.
func readyAt(form url.Values, pickup bool) (time.Time, string, error) {
	at, err := time.ParseInLocation("2006-01-02T15:04", strings.TrimSpace(form.Get("ready")), shared.BusinessLocation)
	if err != nil {
		return at, "", invalid("Tulis kapan paket siap, misalnya 2026-12-31T14:00", "Write when the parcels are ready, such as 2026-12-31T14:00")
	}
	if at.Before(time.Now()) || at.After(time.Now().AddDate(0, 0, 10)) {
		return at, "", invalid("Paket harus siap antara sekarang dan sepuluh hari lagi", "The parcels have to be ready between now and ten days from now")
	}
	until := strings.TrimSpace(form.Get("close"))
	if pickup && (!hourMinute.MatchString(until) || until <= at.Format("15:04")) {
		return at, "", invalid("Tulis sampai pukul berapa paket dapat dijemput, setelah paket siap, misalnya 17:00", "Write until what time the parcels can be fetched, after they are ready, such as 17:00")
	}
	if !pickup {
		until = ""
	}
	return at, until, nil
}

// read makes a booking of a form.
func (d Draft) read() (b connectors.CarrierBooking, err error) {
	form := d.Form
	text := func(name string, limit int) string {
		return shared.CleanText(strings.Join(strings.Fields(form.Get(name)), " "), limit)
	}
	b = connectors.CarrierBooking{Pickup: form.Get("pickup") != "", Place: text("place", 80), Remark: text("remark", 75), Content: text("content", 70)}
	if b.Sender, err = readParty(form, "from", "Pengirim", "Sender"); err != nil {
		return b, err
	}
	if b.Receiver, err = readParty(form, "to", "Penerima", "Receiver"); err != nil {
		return b, err
	}
	if b.Content == "" {
		return b, invalid("Tulis apa isi paketnya", "Write what the parcels contain")
	}
	if b.Ready, b.Close, err = readyAt(form, b.Pickup); err != nil {
		return b, err
	}
	many := 0
	for i := range rowsOfParcels {
		if strings.TrimSpace(form.Get(fmt.Sprintf("weight_%d", i))) == "" && (i > 0 || form.Get("count_0") == "") {
			continue
		}
		count, err := strconv.Atoi(strings.TrimSpace(form.Get(fmt.Sprintf("count_%d", i))))
		p := connectors.CarrierParcel{Count: count}
		var wrong [4]error
		p.Weight, wrong[0] = measure(form, fmt.Sprintf("weight_%d", i), 3, 1000)
		for j, side := range []struct {
			name string
			of   *json.Number
		}{{"length", &p.Length}, {"width", &p.Width}, {"height", &p.Height}} {
			*side.of, wrong[j+1] = measure(form, fmt.Sprintf("%s_%d", side.name, i), 1, 300)
		}
		if err := errors.Join(err, errors.Join(wrong[:]...)); err != nil || count < 1 || count > mostParcels {
			return b, invalid("Paket baris %d: isi jumlah, berat sampai 1000 kg, dan ukuran sampai 300 cm", "Parcels of row %d: fill in how many, a weight up to 1000 kg and sizes up to 300 cm", i+1)
		}
		many += count
		b.Parcels = append(b.Parcels, p)
	}
	if many == 0 || many > mostParcels {
		return b, invalid("Isi 1 sampai %d paket", "Fill in 1 to %d parcels", mostParcels)
	}
	b.Product = d.carrier.ProductDomestic
	if !b.Abroad() {
		return b, nil
	}
	b.Product = d.carrier.ProductAbroad
	if len(d.Goods) == 0 {
		return b, invalid("Hanya pengiriman penjualan dalam satu mata uang yang dapat dipesan ke luar negeri di sini; buat dokumennya di situs ekspedisi dan isi nomor resinya pada muatan", "Only deliveries of sales in one currency can be booked abroad here; make the papers on the site of the carrier and enter the tracking number on the load")
	}
	b.Currency, b.Origin, b.Invoice, b.Terms = d.currency, strings.ToUpper(text("origin", 60)), text("invoice", 35), text("terms", 60)
	if !twoLetters.MatchString(b.Origin) || b.Invoice == "" || !slices.Contains(terms, b.Terms) {
		return b, invalid("Untuk ke luar negeri: isi negara asal barang dengan dua huruf, nomor faktur, dan syarat penyerahan", "To go abroad: fill in the country where the goods were made with two letters, the number of the invoice and the terms of delivery")
	}
	for i, good := range d.Goods {
		pieces, err := fx.ParseDecimal(good.Quantity)
		if err != nil {
			return b, err
		}
		if pieces.Round(0).Cmp(pieces) != 0 {
			return b, invalid("%s: bea cukai hanya menerima jumlah bulat", "%s: customs only take whole pieces", good.Name)
		}
		one := connectors.CarrierGood{Name: shared.CleanText(good.Name, 500), Code: text(fmt.Sprintf("hs_%d", i), 18), Price: json.Number(good.Price)}
		if one.Pieces, err = strconv.ParseInt(plain(pieces), 10, 64); err != nil {
			return b, err
		}
		if one.Weight, err = measure(form, fmt.Sprintf("net_%d", i), 3, 1_000_000); err != nil {
			return b, invalid("%s: isi berat bersihnya", "%s: fill in the net weight", good.Name)
		}
		if one.Code != "" && !hsCode.MatchString(one.Code) {
			return b, invalid("%s: kode HS hanya berisi angka dan titik", "%s: an HS code has digits and points only", good.Name)
		}
		b.Goods = append(b.Goods, one)
	}
	return b, nil
}

// record writes into the history of a load.
func record(ctx context.Context, tx sqlc.DBTX, by distribution.Actor, load int64, action, about, reason string) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "distribution.load_" + action, Entity: "load", EntityID: strconv.FormatInt(load, 10), Meta: map[string]any{"goods": []string{about}, "reason": reason}})
}

// Book writes down that a carrier is to be asked. The form comes back with what is wrong with it.
func (s *Service) Book(ctx context.Context, by distribution.Actor, loadID int64, stop int32, form url.Values) (d Draft, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := s.queries.WithTx(tx)
		if d, err = s.draft(ctx, q, by.CompanyID, loadID, stop); err != nil {
			return err
		}
		d.Form = form
		var chosen []int64
		for _, one := range d.Documents {
			chosen = append(chosen, one.ID)
		}
		if seen := form["document"]; len(seen) != len(chosen) || slices.ContainsFunc(chosen, func(id int64) bool { return !slices.Contains(seen, strconv.FormatInt(id, 10)) }) {
			return invalid("Isi muatan untuk tujuan ini sudah berubah; periksa berat dan paketnya, lalu pesan lagi", "What the load has for this place has changed; check the weight and the parcels, and book again")
		}
		booking, err := d.read()
		if err != nil {
			return err
		}
		id, err := q.NextBooking(ctx)
		if err != nil {
			return err
		}
		if booking.Reference = fmt.Sprintf("%s-%d", d.Load, id); len(booking.Reference) > 35 {
			booking.Reference = fmt.Sprintf("ODY-%d", id)
		}
		asked, err := json.Marshal(booking)
		if err != nil {
			return err
		}
		pickup := ""
		if booking.Pickup {
			pickup = Waiting
		}
		if err := q.AddBooking(ctx, sqlc.AddBookingParams{ID: id, CompanyID: by.CompanyID, ConnectionID: d.carrier.ConnectionID, LoadID: loadID, Reference: booking.Reference, Asked: asked, Pickup: pickup, CreatedBy: by.UserID}); err != nil {
			return fmt.Errorf("parcels: book: %w", err)
		}
		if err := q.AddBookingDocuments(ctx, sqlc.AddBookingDocumentsParams{BookingID: id, Documents: chosen, CompanyID: by.CompanyID}); err != nil {
			return fmt.Errorf("parcels: book documents: %w", err)
		}
		return record(ctx, tx, by, loadID, "booked", booking.Reference, "")
	})
	return d, err
}

// change does something to a booking of a load, which is locked first, as everybody does.
func (s *Service) change(ctx context.Context, by distribution.Actor, loadID, id int64, action, reason string, do func(q *sqlc.Queries, b sqlc.CarrierBooking) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := s.queries.WithTx(tx)
		if _, err := locked(ctx, q, by.CompanyID, loadID); err != nil {
			return err
		}
		b, err := q.BookingToChange(ctx, sqlc.BookingToChangeParams{ID: id, CompanyID: by.CompanyID})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && b.LoadID != loadID {
			return distribution.ErrLoadNotFound
		}
		if err != nil {
			return err
		}
		if err := do(q, b); err != nil {
			return err
		}
		return record(ctx, tx, by, loadID, action, b.Reference, reason)
	})
}

func because(reason string) (string, error) {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 200 {
		return "", invalid("Tuliskan alasannya, sampai 200 huruf", "Give a reason of up to 200 letters")
	}
	return reason, nil
}

// Cancel takes a booking back. What the carrier was not asked for yet it never hears of; if somebody was to come, the worker
// tells the carrier.
func (s *Service) Cancel(ctx context.Context, by distribution.Actor, loadID, id int64, reason string) error {
	reason, err := because(reason)
	if err != nil {
		return err
	}
	return s.change(ctx, by, loadID, id, "booking_cancelled", reason, func(q *sqlc.Queries, b sqlc.CarrierBooking) error {
		if b.State != Waiting && b.State != Booked || b.Standing == Delivered {
			return errMovedOn
		}
		if b.Pickup == Asking || b.Pickup == Unclear {
			return invalid("Penjemputannya belum jelas; katakan dulu apa yang diketahui tentangnya", "It is not clear whether somebody comes to fetch them; say first what is known of that")
		}
		return drop(ctx, q, b, reason, "")
	})
}

var waybill = regexp.MustCompile(`^\d{10}$`)

// lacks is said of what a carrier does not have.
func lacks() string {
	return say("Ekspedisi tidak memilikinya", "The carrier does not have it")
}

// oneNumber turns the error of a number that another booking has into words.
func oneNumber(err error) error {
	var problem *pgconn.PgError
	if errors.As(err, &problem) && problem.ConstraintName == "carrier_bookings_number" {
		return invalid("Nomor resi ini milik pemesanan lain", "This tracking number is that of another booking")
	}
	return err
}

// Settle says what somebody has found out at the carrier about a booking without an answer: its number, or, if number is
// empty, that the carrier does not have it. A number that turned out to be that of other parcels can be corrected.
func (s *Service) Settle(ctx context.Context, by distribution.Actor, loadID, id int64, number string) error {
	number = strings.ReplaceAll(strings.TrimSpace(number), " ", "")
	if number != "" && !waybill.MatchString(number) {
		return invalid("Nomor resi DHL Express punya sepuluh angka", "A tracking number of DHL Express has ten digits")
	}
	action := map[bool]string{true: "booking_missing", false: "booking_found"}[number == ""]
	return oneNumber(s.change(ctx, by, loadID, id, action, number, func(q *sqlc.Queries, b sqlc.CarrierBooking) error {
		if number != "" && b.State == Booked && b.Typed && !b.Proven {
			return correct(ctx, q, b, number)
		}
		if b.State != Unclear {
			return errMovedOn
		}
		if number != "" {
			return found(ctx, q, b, number, false)
		}
		if err := q.FreeBookedDocuments(ctx, sqlc.FreeBookedDocumentsParams{BookingID: id, CompanyID: by.CompanyID}); err != nil {
			return err
		}
		return q.CarrierLacks(ctx, sqlc.CarrierLacksParams{Trouble: lacks(), ID: id, CompanyID: by.CompanyID})
	}))
}

func correct(ctx context.Context, q *sqlc.Queries, b sqlc.CarrierBooking, number string) error {
	if err := q.CorrectBookingNumber(ctx, sqlc.CorrectBookingNumberParams{TrackingNumber: number, ID: b.ID, CompanyID: b.CompanyID}); err != nil {
		return err
	}
	if err := q.CorrectNumberOfDeliveries(ctx, sqlc.CorrectNumberOfDeliveriesParams{TrackingNumber: number, BookingID: b.ID, CompanyID: b.CompanyID, Was: b.TrackingNumber}); err != nil {
		return err
	}
	return q.NumberBookedDocuments(ctx, sqlc.NumberBookedDocumentsParams{TrackingNumber: number, BookingID: b.ID, CompanyID: b.CompanyID})
}

// TakeUp uses a booking that somebody had called missing and that the carrier has after all.
func (s *Service) TakeUp(ctx context.Context, by distribution.Actor, loadID, id int64) error {
	err := s.change(ctx, by, loadID, id, "booking_found", "", func(q *sqlc.Queries, b sqlc.CarrierBooking) error {
		if b.State != Refused || !b.MissingAt.Valid || b.TrackingNumber == "" {
			return errMovedOn
		}
		load, err := locked(ctx, q, by.CompanyID, loadID)
		if err != nil {
			return err
		}
		settings, err := q.CarrierSettings(ctx, sqlc.CarrierSettingsParams{ConnectionID: b.ConnectionID, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if !load.CarrierID.Valid || load.CarrierID != settings.CarrierID {
			return invalid("Muatan ini sekarang dibawa pihak lain; pilih lagi ekspedisi %s dulu, atau bereskan kiriman ini di sana", "Somebody else carries this load now; choose the carrier %s again first, or settle this shipment there", settings.Carrier)
		}
		many, err := q.OpenBookedDocuments(ctx, sqlc.OpenBookedDocumentsParams{BookingID: id, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if why, err := hindrance(ctx, q, b, distribution.LoadPlanned); err != nil {
			return err
		} else if why != "" || many == 0 {
			return errMovedOn
		}
		var asked connectors.CarrierBooking
		if err := json.Unmarshal(b.Asked, &asked); err != nil {
			return err
		}
		if asked.Pickup {
			b.Pickup = Waiting
		}
		return found(ctx, q, b, b.TrackingNumber, true)
	})
	var problem *pgconn.PgError
	if errors.As(err, &problem) && problem.ConstraintName == "carrier_booking_documents_once" {
		return invalid("Barangnya sudah dipesan lagi; batalkan dulu pemesanan itu", "The goods were booked again; cancel that booking first")
	}
	return oneNumber(err)
}

// DealtWith notes that somebody has cleared up at the carrier what TakeUp is not to use.
func (s *Service) DealtWith(ctx context.Context, by distribution.Actor, loadID, id int64) error {
	return s.change(ctx, by, loadID, id, "booking_settled", "", func(q *sqlc.Queries, b sqlc.CarrierBooking) error {
		if b.State != Refused || !b.MissingAt.Valid || b.TrackingNumber == "" {
			return errMovedOn
		}
		return q.BookingDealtWith(ctx, sqlc.BookingDealtWithParams{ID: id, CompanyID: by.CompanyID})
	})
}

// found notes the number of a booking whose answer never came. Its label was in that answer. proven says that the carrier has
// named our reference with it.
func found(ctx context.Context, q *sqlc.Queries, b sqlc.CarrierBooking, number string, proven bool) error {
	pickup, trouble := b.Pickup, ""
	if pickup == Asking || pickup == Waiting {
		pickup, trouble = Unclear, say("Jawaban ekspedisi tidak sampai", "The answer of the carrier did not arrive")
	}
	if _, err := q.CarrierBooked(ctx, sqlc.CarrierBookedParams{TrackingNumber: number, Proven: proven, Pickup: pickup, PickupTrouble: trouble, ID: b.ID, CompanyID: b.CompanyID}); errors.Is(err, pgx.ErrNoRows) {
		return errMovedOn
	} else if err != nil {
		return err
	}
	return q.NumberBookedDocuments(ctx, sqlc.NumberBookedDocumentsParams{TrackingNumber: number, BookingID: b.ID, CompanyID: b.CompanyID})
}

// hindrance says why the goods of a booking are not to go any more, or nothing. The load is locked and in one of the states.
func hindrance(ctx context.Context, q *sqlc.Queries, b sqlc.CarrierBooking, states ...string) (string, error) {
	load, err := locked(ctx, q, b.CompanyID, b.LoadID)
	if err != nil {
		return "", err
	}
	if !slices.Contains(states, load.State) {
		return say("Muatan %s tidak menunggu ekspedisi lagi", "Load %s does not wait for a carrier any more", load.LoadNumber), nil
	}
	documents, err := q.DocumentsOfBooking(ctx, sqlc.DocumentsOfBookingParams{BookingID: b.ID, CompanyID: b.CompanyID})
	if err != nil {
		return "", err
	}
	for _, d := range documents {
		if d.State != distribution.DocumentWaiting && (d.State != distribution.DocumentOnWay || !slices.Contains(states, distribution.LoadInTransit)) {
			return say("%s tidak menunggu pengiriman lagi", "%s does not wait to be sent any more", d.Number), nil
		}
	}
	if len(documents) == 0 {
		return say("Tidak ada barang lagi untuk pemesanan ini", "There are no goods for this booking any more"), nil
	}
	return "", nil
}

// drop takes a booking back that the carrier takes no goods for.
func drop(ctx context.Context, q *sqlc.Queries, b sqlc.CarrierBooking, reason, trouble string) error {
	if err := q.NumberBookedDocuments(ctx, sqlc.NumberBookedDocumentsParams{BookingID: b.ID, CompanyID: b.CompanyID}); err != nil {
		return err
	}
	if err := q.FreeBookedDocuments(ctx, sqlc.FreeBookedDocumentsParams{BookingID: b.ID, CompanyID: b.CompanyID}); err != nil {
		return err
	}
	return q.CancelBooking(ctx, sqlc.CancelBookingParams{Reason: reason, Trouble: trouble, ID: b.ID, CompanyID: b.CompanyID})
}

// Fetch has somebody come for parcels that are booked and that nobody comes for yet.
func (s *Service) Fetch(ctx context.Context, by distribution.Actor, loadID, id int64, form url.Values) error {
	ready, until, err := readyAt(form, true)
	if err != nil {
		return err
	}
	return s.change(ctx, by, loadID, id, "pickup_asked", "", func(q *sqlc.Queries, b sqlc.CarrierBooking) error {
		if b.State != Booked || b.Pickup != "" && b.Pickup != Refused && b.Pickup != Cancelled || b.Standing != "" {
			return errMovedOn
		}
		var asked connectors.CarrierBooking
		if err := json.Unmarshal(b.Asked, &asked); err != nil {
			return err
		}
		if asked.Receiver.Company == "" {
			return errMovedOn // it is long over
		}
		asked.Pickup, asked.Ready, asked.Close, asked.Place = true, ready, until, shared.CleanText(strings.TrimSpace(form.Get("place")), 80)
		text, err := json.Marshal(asked)
		if err != nil {
			return err
		}
		return q.SetPickup(ctx, sqlc.SetPickupParams{Pickup: Waiting, Asked: text, ID: id, CompanyID: by.CompanyID})
	})
}

// DoNotFetch takes that back.
func (s *Service) DoNotFetch(ctx context.Context, by distribution.Actor, loadID, id int64, reason string) error {
	reason, err := because(reason)
	if err != nil {
		return err
	}
	return s.change(ctx, by, loadID, id, "pickup_cancelled", reason, func(q *sqlc.Queries, b sqlc.CarrierBooking) error {
		to := sqlc.SetPickupParams{Pickup: Cancelling, PickupNumber: b.PickupNumber, Reason: reason, ID: id, CompanyID: by.CompanyID}
		switch {
		case b.State != Booked && b.State != Cancelled:
			return errMovedOn
		case b.Pickup == Waiting:
			to.Pickup = Cancelled
		case b.Pickup != Booked:
			return errMovedOn
		}
		return q.SetPickup(ctx, to)
	})
}

// SettlePickup says what somebody has found out at the carrier about a pickup without an answer, as Settle does.
func (s *Service) SettlePickup(ctx context.Context, by distribution.Actor, loadID, id int64, number string) error {
	number = shared.CleanText(strings.TrimSpace(number), 40)
	action := map[bool]string{true: "pickup_missing", false: "pickup_found"}[number == ""]
	return s.change(ctx, by, loadID, id, action, number, func(q *sqlc.Queries, b sqlc.CarrierBooking) error {
		if b.State != Booked || b.Pickup != Unclear {
			return errMovedOn
		}
		to := sqlc.SetPickupParams{Pickup: Booked, PickupNumber: number, ID: id, CompanyID: by.CompanyID}
		if number == "" {
			to.Pickup, to.Trouble = Refused, lacks()
		}
		return q.SetPickup(ctx, to)
	})
}
