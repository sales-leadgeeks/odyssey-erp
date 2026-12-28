package sourcing

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/docmail"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// What becomes of a request for quotation. An earlier release closed one before it was awarded.
const (
	RequestDraft     = "DRAFT"
	RequestIssued    = "ISSUED"
	RequestClosed    = "CLOSED"
	RequestAwarded   = "AWARDED"
	RequestCancelled = "CANCELLED"

	requestEntity = "procurement_rfq"
	requestRows   = 50
)

// RequestInput is what several suppliers are asked.
type RequestInput struct {
	Until     time.Time // the last day for an answer
	Terms     string
	Suppliers []int64
	Lines     []RequestLineInput
}

// RequestLineInput is a line of a request, perhaps for a line of a purchase request.
type RequestLineInput struct {
	ProductID, PRLineID int64
	Quantity            fx.Decimal // in the base unit
	Written             units.Written
	Note                string
}

func (in RequestInput) check() error {
	switch {
	case in.Until.IsZero():
		return refuse("Isi hari terakhir untuk menjawab / Enter the last day for an answer")
	case in.Until.Before(shared.BusinessToday()):
		return refuse("Hari terakhir untuk menjawab sudah lewat / The last day for an answer is over")
	case len(in.Suppliers) == 0:
		return refuse("Pilih paling sedikit satu pemasok / Choose at least one supplier")
	case len(in.Lines) == 0:
		return refuse("Isi paling sedikit satu baris / Fill in at least one line")
	}
	return nil
}

// endOf is the last moment of a day where the companies work.
func endOf(day time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: time.Date(day.Year(), day.Month(), day.Day(), 23, 59, 59, 0, shared.BusinessLocation), Valid: true}
}

// SaveRequest makes a request for quotation, or changes a draft.
func (s *Service) SaveRequest(ctx context.Context, by Actor, id int64, in RequestInput) (int64, error) {
	if err := in.check(); err != nil {
		return 0, err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q, action := sqlc.New(tx), "RFQ_CHANGE"
		if id == 0 {
			action = "RFQ_CREATE"
			base, err := q.CompanyCurrency(ctx, by.CompanyID)
			if err != nil {
				return err
			}
			number, err := shared.NextDocumentNumber(ctx, tx, shared.RFQNumbers, by.CompanyID, shared.BusinessToday())
			if err != nil {
				return err
			}
			if id, err = q.AddQuotationRequest(ctx, sqlc.AddQuotationRequestParams{CompanyID: by.CompanyID, ActorID: by.UserID, Number: number, Currency: base, Until: endOf(in.Until), Terms: in.Terms}); err != nil {
				return err
			}
		} else {
			request, err := q.LockQuotationRequest(ctx, sqlc.LockQuotationRequestParams{ID: id, CompanyID: by.CompanyID})
			if err != nil {
				return noRow(err)
			}
			if request.Status != RequestDraft {
				return ErrMovedOn
			}
			if err := errors.Join(q.ChangeQuotationRequest(ctx, sqlc.ChangeQuotationRequestParams{ID: id, CompanyID: by.CompanyID, Until: endOf(in.Until), Terms: in.Terms}), q.DropRequestedLines(ctx, id), q.DropAskedSuppliers(ctx, id)); err != nil {
				return err
			}
		}
		for i, line := range in.Lines {
			// Goods that somebody has ordered meanwhile are not asked for again by a form that was opened before.
			if line.PRLineID != 0 {
				request, err := q.PurchaseRequestOfLine(ctx, sqlc.PurchaseRequestOfLineParams{ID: line.PRLineID, ProductID: line.ProductID, CompanyID: by.CompanyID})
				if err != nil && !errors.Is(err, pgx.ErrNoRows) { // without a row it is about something else now
					return err
				}
				if err == nil && request.Status != string(procurement.PRStatusSubmitted) {
					return choices.Problem(i, "permintaan pembelian "+request.Number+" sudah dipesan; hapus barisnya, atau batalkan permintaan penawaran ini", "purchase request "+request.Number+" has been ordered already; remove its lines, or call this request off")
				}
			}
			added, err := q.AddRequestedLine(ctx, sqlc.AddRequestedLineParams{RfqID: id, CompanyID: by.CompanyID, ProductID: line.ProductID, Quantity: line.Quantity.Round(4).String(), Note: line.Note, Place: int32(i + 1), PrLineID: line.PRLineID}) // #nosec G115 -- lines of a form
			if err != nil {
				return err
			}
			if len(added) != 1 {
				return choices.Problem(i, "produk tidak dikenal", "unknown product")
			}
			if err := units.Keep(ctx, tx, units.AskedLines, added[0], line.Written); err != nil {
				return err
			}
		}
		slices.Sort(in.Suppliers)
		for _, supplier := range slices.Compact(in.Suppliers) {
			asked, err := q.AskSupplier(ctx, sqlc.AskSupplierParams{RfqID: id, CompanyID: by.CompanyID, SupplierID: supplier})
			if err != nil {
				return err
			}
			if asked != 1 {
				return errSupplier
			}
		}
		return audit(ctx, tx, by, action, requestEntity, id, map[string]any{"suppliers": len(in.Suppliers), "lines": len(in.Lines)})
	})
	return id, err
}

// openRequest locks a request that is in one of the states and still what the page showed.
func openRequest(ctx context.Context, q *sqlc.Queries, by Actor, id int64, was string, states ...string) (sqlc.LockQuotationRequestRow, error) {
	request, err := q.LockQuotationRequest(ctx, sqlc.LockQuotationRequestParams{ID: id, CompanyID: by.CompanyID})
	if err != nil {
		return request, noRow(err)
	}
	if !slices.Contains(states, request.Status) || seen(request.UpdatedAt) != was {
		return request, ErrMovedOn
	}
	return request, nil
}

// Issue lets suppliers answer a request. Nothing of it changes any more.
func (s *Service) Issue(ctx context.Context, by Actor, id int64, was string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		request, err := openRequest(ctx, q, by, id, was, RequestDraft)
		if err != nil {
			return err
		}
		if request.ResponseDueAt.Time.Before(time.Now()) {
			return refuse("Hari terakhir untuk menjawab sudah lewat; ubah dulu / The last day for an answer is over; change it first")
		}
		ordered, err := q.OrderedMeanwhile(ctx, sqlc.OrderedMeanwhileParams{RfqID: id, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if ordered != "" {
			return refuse("Permintaan pembelian " + ordered + " sudah dipesan; hapus barisnya, atau batalkan permintaan penawaran ini / Purchase request " + ordered + " has been ordered already; remove its lines, or call this request off")
		}
		if err := q.MoveQuotationRequest(ctx, sqlc.MoveQuotationRequestParams{ID: id, CompanyID: by.CompanyID, ToStatus: RequestIssued}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "RFQ_ISSUE", requestEntity, id, map[string]any{"number": request.Number})
	})
}

// CallOff ends a request without an award.
func (s *Service) CallOff(ctx context.Context, by Actor, id int64, was, reason string) error {
	reason, err := reasonOf(reason)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		request, err := openRequest(ctx, q, by, id, was, RequestDraft, RequestIssued, RequestClosed)
		if err != nil {
			return err
		}
		if _, err := q.AwardOfRequest(ctx, sqlc.AwardOfRequestParams{RfqID: id, CompanyID: by.CompanyID}); err == nil {
			return errAwardWaits
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := q.MoveQuotationRequest(ctx, sqlc.MoveQuotationRequestParams{ID: id, CompanyID: by.CompanyID, ToStatus: RequestCancelled, Reason: reason}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "RFQ_CANCEL", requestEntity, id, map[string]any{"number": request.Number, "reason": reason})
	})
}

var errAwardWaits = refuse("Pemenangnya sudah diajukan di rilis lama dan menunggu persetujuan / An award was submitted in an earlier release and waits for its approval")

// Mailer sends a document to its supplier (docmail.Sender).
type Mailer interface {
	Send(ctx context.Context, kind jobs.DocumentKind, companyID, documentID, userID int64, once string) (string, error)
}

// Mail sends an issued request to one supplier, or to all when supplier is 0. It returns how many it went to and the names
// of those without an address.
func (s *Service) Mail(ctx context.Context, mailer Mailer, by Actor, id, supplier int64, once string) (sent int, without []string, err error) {
	request, err := s.Request(ctx, by.CompanyID, id)
	if err != nil {
		return 0, nil, err
	}
	if supplier != 0 && !slices.ContainsFunc(request.Suppliers, func(a Asked) bool { return a.SupplierID == supplier }) {
		return 0, nil, ErrNotFound
	}
	for _, asked := range request.Suppliers {
		if supplier != 0 && asked.SupplierID != supplier {
			continue
		}
		address, err := mailer.Send(ctx, jobs.DocumentQuotationRequest, by.CompanyID, asked.ID, by.UserID, once)
		if errors.Is(err, docmail.ErrNoRecipient) {
			without = append(without, asked.Name)
			continue
		}
		if err != nil {
			return sent, without, err
		}
		if err := s.q.RequestWasSent(ctx, sqlc.RequestWasSentParams{ID: asked.ID, CompanyID: by.CompanyID, SentTo: address}); err != nil {
			return sent, without, err
		}
		sent++
	}
	return sent, without, nil
}

// AnswerInput is what a supplier answered.
type AnswerInput struct {
	Declined               bool
	On                     time.Time
	Currency               string
	ValidUntil             time.Time // zero when the supplier did not say
	PaymentTerms, Referred string    // the number of its quotation
	Note                   string
	Lines                  map[int64]OfferInput // by line of the request; what is not offered is missing
}

// OfferInput is what a supplier takes for a line.
type OfferInput struct {
	Price fx.Decimal
	Days  int
	Note  string
}

// SaveAnswer keeps the answer of a supplier until the request is awarded. Everybody who writes into one is remembered:
// they do not award.
func (s *Service) SaveAnswer(ctx context.Context, by Actor, id, supplier int64, was string, in AnswerInput) error {
	today := shared.BusinessToday()
	switch {
	case in.On.IsZero() || in.On.After(today):
		return refuse("Isi hari jawabannya, paling lambat hari ini / Enter the day of the answer, today at the latest")
	case !in.Declined && len(in.Lines) == 0:
		return refuse("Isi harga paling sedikit satu baris, atau catat bahwa pemasok menolak / Enter the price of at least one line, or note that the supplier declined")
	case !in.ValidUntil.IsZero() && in.ValidUntil.Before(in.On):
		return refuse("Penawaran tidak dapat berakhir sebelum dijawab / An offer cannot end before the day of the answer")
	}
	rate := fx.MustDecimal("1")
	if !in.Declined {
		base, err := s.base(ctx, by.CompanyID)
		if err != nil {
			return err
		}
		if rate, err = s.rateOf(ctx, base, in.Currency, today); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		request, err := openRequest(ctx, q, by, id, was, RequestIssued)
		if err != nil {
			return err
		}
		if known, err := q.AskedOnce(ctx, sqlc.AskedOnceParams{RfqID: id, SupplierID: supplier, CompanyID: by.CompanyID}); err != nil {
			return err
		} else if !known {
			return ErrNotFound
		}
		if !in.Declined {
			offer, err := q.SaveOffer(ctx, sqlc.SaveOfferParams{RfqID: id, SupplierID: supplier, CompanyID: by.CompanyID, ActorID: by.UserID, Currency: in.Currency, Rate: rate.Round(10).String(), RateDate: date(today), PaymentTerms: in.PaymentTerms, Reference: in.Referred, ValidUntil: date(in.ValidUntil)})
			if err != nil {
				return err
			}
			if err := q.DropOfferedLines(ctx, offer); err != nil {
				return err
			}
			for _, line := range slices.Sorted(maps.Keys(in.Lines)) {
				one := in.Lines[line]
				added, err := q.AddOfferedLine(ctx, sqlc.AddOfferedLineParams{BidID: offer, CompanyID: by.CompanyID, RfqLineID: line, Price: one.Price.Round(4).String(), Days: int32(one.Days), Note: one.Note}) // #nosec G115 -- checked where it is read
				if err != nil {
					return err
				}
				if added != 1 {
					return ErrMovedOn
				}
			}
		}
		if _, err := q.SupplierAnswered(ctx, sqlc.SupplierAnsweredParams{RfqID: id, SupplierID: supplier, CompanyID: by.CompanyID, ActorID: by.UserID, Declined: in.Declined, AnsweredOn: date(in.On), Note: in.Note}); err != nil {
			return err
		}
		if err := q.QuotationRequestChanged(ctx, sqlc.QuotationRequestChangedParams{ID: id, CompanyID: by.CompanyID}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "RFQ_ANSWER", requestEntity, id, map[string]any{"number": request.Number, "supplier_id": supplier, "declined": in.Declined, "lines": len(in.Lines)})
	})
}

// Request is a request for quotation as its page shows it, with the offers side by side.
type Request struct {
	sqlc.GetQuotationRequestRow
	Base      string // the currency of the company, in which offers are compared
	Suppliers []Asked
	Lines     []Wanted
	Award     *Awarded
	Problem   error // why offers cannot be compared, such as a missing rate
}

// Asked is a supplier that was asked.
type Asked struct {
	sqlc.AskedSuppliersRow
	Offers bool   // has answered with prices
	Rate   string // of its currency on the day that counts
	RateOn time.Time
	Over   bool   // its offer has ended
	Total  string // of what it offers, in the currency of the company
	All    bool   // it offers every line
}

// Answered says whether there is an answer, be it a no.
func (a Asked) Answered() bool { return a.Offers || a.Status == "DECLINED" }

// Wanted is a line of a request with the offers for it, one for each supplier in their order.
type Wanted struct {
	sqlc.RequestedLinesRow
	Offers []Offer
}

func (w Wanted) furtherUnit() units.Unit {
	return units.Unit{ID: w.UnitID, Name: w.Unit, Num: w.Num, Den: w.Den}
}

// Offer is what one supplier takes for a line. ID is 0 when it offers nothing.
type Offer struct {
	ID          int64
	Price, Base string // for one of the unit that was asked for, as offered and in the currency of the company
	Days        int32
	Note        string
	Cheapest    bool // of those that count today
	Chosen      bool // in the award
}

// Awarded is who got the request, and what came of it.
type Awarded struct {
	sqlc.AwardOfRequestRow
	Results []sqlc.ResultsOfAwardRow
}

// Seen goes into the forms of the page.
func (r Request) Seen() string { return seen(r.UpdatedAt) }

// Waiting counts the suppliers that have not answered.
func (r Request) Waiting() (waiting int) {
	for _, asked := range r.Suppliers {
		if !asked.Answered() {
			waiting++
		}
	}
	return waiting
}

// Over says whether the last day for an answer has passed.
func (r Request) Over() bool { return r.ResponseDueAt.Time.Before(time.Now()) }

// Wrote says whether somebody has written into an answer, and so does not award.
func (r Request) Wrote(user int64) bool {
	return slices.ContainsFunc(r.Suppliers, func(a Asked) bool { return a.FirstBy == user || slices.Contains(a.EnteredBy, user) })
}

// Request returns a request of the company.
func (s *Service) Request(ctx context.Context, companyID, id int64) (Request, error) {
	return requestOn(ctx, s.q, s.today, companyID, id)
}

func requestOn(ctx context.Context, q *sqlc.Queries, rateOf rateFinder, companyID, id int64) (r Request, err error) {
	if r.GetQuotationRequestRow, err = q.GetQuotationRequest(ctx, sqlc.GetQuotationRequestParams{ID: id, CompanyID: companyID}); err != nil {
		return r, noRow(err)
	}
	if r.Base, err = q.CompanyCurrency(ctx, companyID); err != nil {
		return r, err
	}
	asked, err := q.AskedSuppliers(ctx, id)
	if err != nil {
		return r, err
	}
	lines, err := q.RequestedLines(ctx, id)
	if err != nil {
		return r, err
	}
	offered, err := q.OfferedLines(ctx, sqlc.OfferedLinesParams{RfqID: id, CompanyID: companyID})
	if err != nil {
		return r, err
	}
	chosen := map[int64]bool{}
	award, err := q.AwardOfRequest(ctx, sqlc.AwardOfRequestParams{RfqID: id, CompanyID: companyID})
	if err == nil {
		r.Award = &Awarded{AwardOfRequestRow: award}
		if r.Award.Results, err = q.ResultsOfAward(ctx, sqlc.ResultsOfAwardParams{AwardID: award.ID, CompanyID: companyID}); err != nil {
			return r, err
		}
		won, err := q.AwardedOffers(ctx, sqlc.AwardedOffersParams{AwardID: award.ID, CompanyID: companyID})
		if err != nil {
			return r, err
		}
		for _, offer := range won {
			chosen[offer] = true
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return r, err
	}
	r.compare(ctx, rateOf, asked, lines, offered, chosen)
	return r, nil
}

// compare puts the offers side by side at the rate of today, or once the request is awarded at that of the award.
func (r *Request) compare(ctx context.Context, rateOf rateFinder, asked []sqlc.AskedSuppliersRow, lines []sqlc.RequestedLinesRow, offered []sqlc.OfferedLinesRow, chosen map[int64]bool) {
	today := shared.BusinessToday()
	rates := make([]fx.Decimal, len(asked))
	for i, row := range asked {
		one := Asked{AskedSuppliersRow: row, Offers: row.BidID != 0, RateOn: today, All: true}
		if one.Offers {
			var err error
			if rates[i] = decimal(row.Rate); r.Status == RequestAwarded {
				one.RateOn = row.RateDate.Time
			} else if rates[i], err = rateOf(ctx, r.Base, row.Currency); err != nil {
				r.Problem = fmt.Errorf("rate of %s: %w", row.Currency, err)
			}
			one.Rate = short(rates[i].String())
			one.Over = r.Status != RequestAwarded && row.ValidUntil.Valid && row.ValidUntil.Time.Before(today)
		}
		r.Suppliers = append(r.Suppliers, one)
	}
	totals := make([]fx.Decimal, len(asked))
	for _, line := range lines {
		wanted, best := Wanted{RequestedLinesRow: line, Offers: make([]Offer, len(asked))}, -1
		for i := range asked {
			at := slices.IndexFunc(offered, func(o sqlc.OfferedLinesRow) bool { return o.BidID == asked[i].BidID && o.RfqLineID == line.ID })
			if at < 0 {
				r.Suppliers[i].All = false
				continue
			}
			row := offered[at]
			wanted.Offers[i] = Offer{ID: row.ID, Price: short(row.Price), Days: row.Days, Note: row.Note, Chosen: chosen[row.ID]}
			if rates[i].IsZero() {
				continue // which r.Problem says
			}
			base := decimal(row.Price).Mul(rates[i]).Round(4)
			wanted.Offers[i].Base = base.String()
			totals[i] = totals[i].Add(base.Mul(decimal(line.Quantity)))
			if !r.Suppliers[i].Over && (best < 0 || base.Cmp(decimal(wanted.Offers[best].Base)) < 0) {
				best = i
			}
		}
		for i := range wanted.Offers { // several can be as cheap
			wanted.Offers[i].Cheapest = best >= 0 && wanted.Offers[i].Base != "" && !r.Suppliers[i].Over && decimal(wanted.Offers[i].Base).Cmp(decimal(wanted.Offers[best].Base)) == 0
		}
		r.Lines = append(r.Lines, wanted)
	}
	for i := range r.Suppliers {
		r.Suppliers[i].Total = totals[i].Round(2).String()
	}
}

// Orders makes orders out of an award (procurement.Service).
type Orders interface {
	CreateOrderTx(ctx context.Context, tx pgx.Tx, input procurement.CreatePOInput) (procurement.PurchaseOrder, error)
	// MayOrderFrom refuses a supplier that quality has blocked.
	MayOrderFrom(ctx context.Context, tx pgx.Tx, companyID, supplierID int64) error
}

// SetOrders lets awards make orders.
func (s *Service) SetOrders(orders Orders) { s.orders = orders }

// AwardInput is who gets what.
type AwardInput struct {
	All       int64           // one supplier for every line, or 0
	Lines     map[int64]int64 // otherwise the offer chosen for each line of the request
	Contract  bool            // makes contracts, and orders if not
	Warehouse int64           // where ordered goods go
	Until     time.Time       // the last day of a contract
	Reason    string          // when it is not the cheapest everywhere
}

// chosen is a line of a request with the offer that wins it.
type chosen struct {
	line     Wanted
	offer    Offer
	supplier int // its place among those asked
}

// choose finds the offers that an award names.
func (r Request) choose(in AwardInput) ([]chosen, error) {
	var won []chosen
	dearer := false
	for _, line := range r.Lines {
		i := slices.IndexFunc(r.Suppliers, func(a Asked) bool { return a.SupplierID == in.All })
		if in.All == 0 {
			want := in.Lines[line.ID]
			if want == 0 {
				continue
			}
			i = slices.IndexFunc(line.Offers, func(o Offer) bool { return o.ID == want })
		}
		if i < 0 {
			return nil, ErrMovedOn
		}
		offer, supplier := line.Offers[i], r.Suppliers[i]
		if offer.ID == 0 {
			return nil, refuse(fmt.Sprintf("%s tidak menawarkan %s; pilih per baris / %s does not offer %s; choose line by line", plain(supplier.Name), plain(line.Sku), plain(supplier.Name), plain(line.Sku)))
		}
		if supplier.Over {
			return nil, refuse(fmt.Sprintf("Penawaran %s sudah berakhir / The offer of %s has ended", plain(supplier.Name), plain(supplier.Name)))
		}
		dearer = dearer || !offer.Cheapest
		won = append(won, chosen{line: line, offer: offer, supplier: i})
	}
	if len(won) == 0 {
		return nil, refuse("Pilih paling sedikit satu penawaran / Choose at least one offer")
	}
	if dearer && strings.TrimSpace(in.Reason) == "" {
		return nil, refuse("Yang dipilih bukan yang termurah; tuliskan alasannya / What you chose is not the cheapest; say why")
	}
	return won, nil
}

// AwardRequest gives a request to suppliers, all of it or line by line, and makes draft orders or draft contracts, one for
// each supplier. Whoever wrote into an answer does not award.
func (s *Service) AwardRequest(ctx context.Context, by Actor, id int64, was string, in AwardInput) error {
	today := shared.BusinessToday()
	switch {
	case !in.Contract && in.Warehouse <= 0:
		return refuse("Pilih gudang tujuan pesanan / Choose the warehouse that the orders go to")
	case in.Contract && in.Until.Before(today):
		return refuse("Isi hari terakhir kontraknya / Enter the last day of the contract")
	case len(in.Reason) > 1000:
		return refuse("Alasannya terlalu panjang / The reason is too long")
	}
	find, known := s.remembering()
	if _, err := requestOn(ctx, s.q, find, by.CompanyID, id); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := sqlc.New(tx)
		if _, err := openRequest(ctx, q, by, id, was, RequestIssued, RequestClosed); err != nil {
			return err
		}
		r, err := requestOn(ctx, q, known, by.CompanyID, id)
		if err != nil {
			return err
		}
		switch {
		case r.Wrote(by.UserID):
			return ErrOwnAnswers
		case r.Award != nil:
			return errAwardWaits
		case r.Status == RequestIssued && r.Waiting() > 0 && !r.Over():
			return refuse("Masih ada pemasok yang dapat menjawab; tunggu jawabannya atau hari terakhirnya / Some suppliers can still answer; wait for them or for the last day")
		case r.Problem != nil:
			return r.Problem
		}
		won, err := r.choose(in)
		if err != nil {
			return err
		}
		if err := s.keepRates(ctx, q, by, r); err != nil {
			return err
		}
		kind := "ORDER"
		if in.Contract {
			kind, in.Warehouse = "CONTRACT", 0
		}
		if err := q.DropUselessAward(ctx, sqlc.DropUselessAwardParams{RfqID: id, CompanyID: by.CompanyID}); err != nil {
			return err
		}
		award, err := q.AddAward(ctx, sqlc.AddAwardParams{RfqID: id, CompanyID: by.CompanyID, ActorID: by.UserID, Kind: kind, WarehouseID: in.Warehouse, Note: strings.TrimSpace(in.Reason)})
		if err != nil {
			return err
		}
		lines := make([]int64, len(won))
		for i, one := range won {
			if lines[i], err = q.AddAwardedLine(ctx, sqlc.AddAwardedLineParams{AwardID: award, CompanyID: by.CompanyID, BidLineID: one.offer.ID}); err != nil {
				return err
			}
		}
		for place := range r.Suppliers {
			var mine []chosen
			var rows []int64
			for i, one := range won {
				if one.supplier == place {
					mine, rows = append(mine, one), append(rows, lines[i])
				}
			}
			if len(mine) == 0 {
				continue
			}
			if err := s.orders.MayOrderFrom(ctx, tx, by.CompanyID, r.Suppliers[place].SupplierID); err != nil {
				return err
			}
			if in.Contract {
				err = s.contractFrom(ctx, tx, by, r, award, mine, in.Until)
			} else {
				err = s.orderFrom(ctx, tx, by, r, award, mine, rows, in.Warehouse)
			}
			if err != nil {
				return err
			}
		}
		if !in.Contract {
			requests, err := q.CloseOrderedRequests(ctx, sqlc.CloseOrderedRequestsParams{CompanyID: by.CompanyID, AwardID: award})
			if err != nil {
				return err
			}
			for _, request := range requests {
				if request.Status != string(procurement.PRStatusSubmitted) {
					return refuse("Permintaan pembelian " + request.Number + " sudah dipesan; batalkan permintaan penawaran ini, atau buat kontrak / Purchase request " + request.Number + " has been ordered already; call this request off, or make a contract")
				}
			}
		}
		if err := q.MoveQuotationRequest(ctx, sqlc.MoveQuotationRequestParams{ID: id, CompanyID: by.CompanyID, ToStatus: RequestAwarded}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "RFQ_AWARD", requestEntity, id, map[string]any{"number": r.Number, "kind": kind, "lines": len(won), "reason": in.Reason})
	})
}

// ErrOwnAnswers refuses an award by somebody who has written into an answer.
var ErrOwnAnswers = errors.New("sourcing: own answers")

func init() {
	shared.RegisterUserSafeMessage(ErrOwnAnswers, "Anda mencatat jawaban pemasok untuk permintaan ini; orang lain yang memilih pemenangnya / You have entered answers to this request; somebody else awards it")
}

// keepRates stores the rates at which the offers were compared.
func (s *Service) keepRates(ctx context.Context, q *sqlc.Queries, by Actor, r Request) error {
	kept := map[string]bool{}
	for _, asked := range r.Suppliers {
		if !asked.Offers || kept[asked.Currency] {
			continue
		}
		kept[asked.Currency] = true
		if err := q.ValueOffersAt(ctx, sqlc.ValueOffersAtParams{RfqID: r.ID, CompanyID: by.CompanyID, Currency: asked.Currency, Rate: asked.Rate, RateDate: date(asked.RateOn)}); err != nil {
			return err
		}
	}
	return q.ValueOfferedLines(ctx, sqlc.ValueOfferedLinesParams{RfqID: r.ID, CompanyID: by.CompanyID})
}

func (s *Service) orderFrom(ctx context.Context, tx pgx.Tx, by Actor, r Request, award int64, won []chosen, rows []int64, warehouse int64) error {
	supplier, q := r.Suppliers[won[0].supplier], sqlc.New(tx)
	input, days := procurement.CreatePOInput{CompanyID: by.CompanyID, SupplierID: supplier.SupplierID, Currency: supplier.Currency, ExpectedWarehouseID: warehouse, Note: r.Number}, 0
	for _, one := range won {
		quantity, err := shared.ParseAmount(one.line.Quantity)
		price, err2 := shared.ParseAmount(one.offer.Price)
		if err := errors.Join(err, err2); err != nil {
			return err
		}
		quantity, price, written, err := one.line.furtherUnit().Write(quantity, price, one.line.Sku, 4)
		if err != nil {
			return err
		}
		days = max(days, int(one.offer.Days))
		input.Lines = append(input.Lines, procurement.POLineInput{ProductID: one.line.ProductID, TaxID: one.line.TaxID, Qty: quantity, Price: price, Note: one.offer.Note, Written: written})
	}
	input.ExpectedDate = shared.BusinessToday().AddDate(0, 0, days)
	order, err := s.orders.CreateOrderTx(ctx, tx, input)
	if err != nil {
		return err
	}
	if err := q.OrderCameFromAward(ctx, sqlc.OrderCameFromAwardParams{ID: order.ID, CompanyID: by.CompanyID, AwardID: award}); err != nil {
		return err
	}
	lines, err := q.LinesOfNewOrder(ctx, sqlc.LinesOfNewOrderParams{ID: order.ID, CompanyID: by.CompanyID})
	if err != nil {
		return err
	}
	if len(lines) != len(rows) {
		return fmt.Errorf("sourcing: order %d has %d lines and not %d", order.ID, len(lines), len(rows))
	}
	for i, line := range lines { // in the order in which they were made
		if err := q.LineCameFromAward(ctx, sqlc.LineCameFromAwardParams{ID: line, CompanyID: by.CompanyID, AwardLineID: rows[i]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) contractFrom(ctx context.Context, tx pgx.Tx, by Actor, r Request, award int64, won []chosen, until time.Time) error {
	supplier := r.Suppliers[won[0].supplier]
	in := ContractInput{SupplierID: supplier.SupplierID, Currency: supplier.Currency, From: shared.BusinessToday(), To: until, NoticeDays: 30, PaymentTerms: supplier.PaymentTerms, Note: r.Number}
	for _, one := range won {
		agreed := decimal(one.line.BaseQuantity) // contracts are about the base unit
		in.Lines = append(in.Lines, ContractLineInput{ProductID: one.line.ProductID, Price: units.Unit{}.PriceFrom(one.line.furtherUnit(), decimal(one.offer.Price), 4), Days: int(one.offer.Days), AgreedQuantity: &agreed})
	}
	if err := in.check(); err != nil {
		return err
	}
	contract, err := s.addContract(ctx, tx, by, in, 0, 0, "", 1)
	if err != nil {
		return err
	}
	if err := sqlc.New(tx).ContractCameFromAward(ctx, sqlc.ContractCameFromAwardParams{ID: contract, CompanyID: by.CompanyID, AwardID: award, Writers: supplier.EnteredBy}); err != nil {
		return err
	}
	return audit(ctx, tx, by, "create", contractEntity, contract, map[string]any{"supplier_id": in.SupplierID, "lines": len(in.Lines), "request": r.Number})
}
