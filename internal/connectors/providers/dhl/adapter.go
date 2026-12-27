// Package dhl speaks the MyDHL API of DHL Express: shipments, pickups and tracking.
//
// DHL knows no key that makes a request count once. So a shipment and a pickup are asked for exactly once, and what an error
// says of it matters: connectors.ErrRefused and connectors.ErrNothingSent mean that DHL has done nothing, anything else that
// nobody knows.
package dhl

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const (
	live = "https://express.api.dhl.com/mydhlapi"
	test = live + "/test"
	// patience is how long DHL may take: a shipment with its papers takes longer than what others are asked for.
	patience = 45 * time.Second
	// lineLength is that of a line of an address, of which there are three.
	lineLength = 45
	maxAnswer  = 20 << 20
)

// Adapter implements the connector and connectors.Carrier.
type Adapter struct {
	logger  *slog.Logger
	options connectors.ProviderOptions
}

var _ connectors.Carrier = (*Adapter)(nil)

// NewAdapter returns the adapter.
func NewAdapter(logger *slog.Logger, options ...connectors.ProviderOptions) *Adapter {
	adapter := &Adapter{logger: logger}
	if len(options) > 0 {
		adapter.options = options[0]
	}
	return adapter
}

// Credentials is the secret of a connection.
type Credentials struct {
	APIKey        string `json:"api_key"`
	APISecret     string `json:"api_secret"`
	AccountNumber string `json:"account_number"`
	Test          bool   `json:"test"`     // the system for trying out
	BaseURL       string `json:"base_url"` // in the place of either
	WebhookSecret string `json:"webhook_secret"`
}

func (a *Adapter) credentials(conn *connectors.Connection) (Credentials, error) {
	secret, err := a.options.ResolveSecret(conn)
	if err != nil {
		return Credentials{}, err
	}
	var creds Credentials
	if err := json.Unmarshal([]byte(secret), &creds); err != nil {
		return Credentials{}, errors.New("dhl: the secret is no JSON object with texts")
	}
	if strings.TrimSpace(creds.APIKey) == "" || strings.TrimSpace(creds.APISecret) == "" {
		return Credentials{}, errors.New("dhl: api_key and api_secret are required")
	}
	if creds.BaseURL = strings.TrimRight(strings.TrimSpace(creds.BaseURL), "/"); creds.BaseURL == "" {
		creds.BaseURL = live
		if creds.Test || a.options.DevelopmentMode {
			creds.BaseURL = test
		}
	}
	parsed, err := url.Parse(creds.BaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return Credentials{}, errors.New("dhl: base_url must be an absolute URL")
	}
	if !a.options.DevelopmentMode && parsed.Scheme != "https" {
		return Credentials{}, errors.New("dhl: base_url must use HTTPS")
	}
	return creds, nil
}

// ValidateConnection checks the secret without asking DHL.
func (a *Adapter) ValidateConnection(_ context.Context, conn *connectors.Connection) error {
	_, err := a.credentials(conn)
	return err
}

// CheckHealth asks whether DHL fetches parcels in Jakarta, which shows whether it lets us in.
func (a *Adapter) CheckHealth(ctx context.Context, conn *connectors.Connection) (connectors.ConnectionStatus, error) {
	err := a.call(ctx, conn, http.MethodGet, "/address-validate?"+url.Values{"type": {"pickup"}, "countryCode": {"ID"}, "cityName": {"JAKARTA"}, "strictValidation": {"false"}}.Encode(), nil, nil)
	if err != nil {
		return connectors.StatusActionRequired, err
	}
	return connectors.StatusHealthy, nil
}

// RefreshToken has nothing to do.
func (a *Adapter) RefreshToken(context.Context, *connectors.Connection) error {
	return connectors.ErrUnsupportedOperation
}

// ExecuteCommand has nothing to do: a shipment is not asked for again and again, as commands are.
func (a *Adapter) ExecuteCommand(_ context.Context, _ *connectors.Connection, cmd *connectors.OutboxCommand) error {
	if cmd == nil {
		return errors.New("dhl: command is required")
	}
	return fmt.Errorf("dhl: unsupported command type: %s", cmd.CommandType)
}

// VerifyCallbackSignature checks the signature over the body with the secret that both sides know, in hexadecimal digits
// after sha256= or in base64.
func (a *Adapter) VerifyCallbackSignature(_ context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) error {
	creds, err := a.credentials(conn)
	if err != nil {
		return err
	}
	if strings.TrimSpace(creds.WebhookSecret) == "" {
		return errors.New("dhl: webhook_secret is required for callbacks")
	}
	signature := connectors.Header(headers, "X-DHL-Signature", "X-Provider-Signature")
	var given []byte
	if digits, found := strings.CutPrefix(signature, "sha256="); found {
		given, err = hex.DecodeString(digits)
	} else {
		given, err = base64.StdEncoding.DecodeString(signature)
	}
	mac := hmac.New(sha256.New, []byte(creds.WebhookSecret))
	_, _ = mac.Write(payload)
	if err != nil || !hmac.Equal(given, mac.Sum(nil)) {
		return errors.New("dhl: callback signature mismatch")
	}
	return nil
}

// TranslateWebhook only reads which shipments a notice is about. DHL is asked for what has happened to them, so it does not
// matter what a notice says, how old it is, or whether it comes twice.
func (a *Adapter) TranslateWebhook(_ context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) ([]*connectors.CanonicalEvent, error) {
	type shipment struct {
		ID     string `json:"id"`
		Number string `json:"shipmentTrackingNumber"`
	}
	var notice struct {
		shipment
		Shipment  shipment   `json:"shipment"`
		Shipments []shipment `json:"shipments"`
	}
	if err := json.Unmarshal(payload, &notice); err != nil {
		return nil, errors.New("dhl: the notice cannot be read")
	}
	var numbers []string
	for _, one := range append(notice.Shipments, notice.Shipment, shipment{Number: notice.Number}) {
		for _, number := range []string{one.Number, one.ID} {
			if waybill.MatchString(number) && !slices.Contains(numbers, number) {
				numbers = append(numbers, number)
			}
		}
	}
	if len(numbers) == 0 {
		return nil, errors.New("dhl: the notice names no shipment")
	}
	about, err := json.Marshal(map[string][]string{"numbers": numbers})
	if err != nil {
		return nil, err
	}
	id := connectors.Header(headers, "X-DHL-Event-Id", "X-Provider-Event-Id", "X-Message-Reference")
	if id == "" {
		id = connectors.ProviderPayloadID(payload)
	}
	return []*connectors.CanonicalEvent{{CompanyID: conn.CompanyID, ConnectionID: conn.ID, EventType: connectors.ParcelsMoved, EventTime: time.Now(), CorrelationID: id, CausationID: id, Payload: about}}, nil
}

var waybill = regexp.MustCompile(`^\d{10}$`)

type object = map[string]any

func (a *Adapter) account(conn *connectors.Connection) (string, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return "", fmt.Errorf("%w: %w", connectors.ErrNothingSent, err)
	}
	if creds.AccountNumber = strings.TrimSpace(creds.AccountNumber); creds.AccountNumber == "" {
		return "", fmt.Errorf("%w: dhl: account_number is missing in the secret", connectors.ErrNothingSent)
	}
	return creds.AccountNumber, nil
}

// Book implements connectors.Carrier.
func (a *Adapter) Book(ctx context.Context, conn *connectors.Connection, b connectors.CarrierBooking) (connectors.CarrierAnswer, error) {
	account, err := a.account(conn)
	if err != nil {
		return connectors.CarrierAnswer{}, err
	}
	sender, receiver, err := parties(b)
	if err != nil {
		return connectors.CarrierAnswer{}, err
	}
	content := object{"packages": parcels(b), "isCustomsDeclarable": b.Abroad(), "description": b.Content, "unitOfMeasurement": "metric", "incoterm": "DAP"}
	images := []object{{"typeCode": "label", "templateName": "ECOM26_84_A4_001"}}
	if b.Abroad() {
		var total json.Number
		if content["exportDeclaration"], total, err = declaration(b); err != nil {
			return connectors.CarrierAnswer{}, err
		}
		content["incoterm"], content["declaredValue"], content["declaredValueCurrency"] = b.Terms, total, b.Currency
		images = append(images, object{"typeCode": "invoice", "templateName": "COMMERCIAL_INVOICE_P_10", "invoiceType": "commercial", "isRequested": true})
	}
	pickup := object{"isRequested": b.Pickup}
	if b.Pickup {
		pickup["closeTime"] = b.Close
		if b.Place != "" {
			pickup["location"] = b.Place
		}
		if b.Remark != "" {
			pickup["specialInstructions"] = []object{{"value": b.Remark}}
		}
	}
	var answer struct {
		Number    string `json:"shipmentTrackingNumber"`
		Pickup    string `json:"dispatchConfirmationNumber"`
		Documents []struct {
			Format  string `json:"imageFormat"`
			Kind    string `json:"typeCode"`
			Content []byte `json:"content"` // base64
		} `json:"documents"`
		Charges []struct {
			Of       string      `json:"currencyType"`
			Currency string      `json:"priceCurrency"`
			Price    json.Number `json:"price"`
		} `json:"shipmentCharges"`
		Warnings []string `json:"warnings"`
	}
	if err := a.call(ctx, conn, http.MethodPost, "/shipments", object{
		"plannedShippingDateAndTime": moment(b.Ready), "pickup": pickup, "productCode": b.Product, "getRateEstimates": true,
		"accounts": []object{{"typeCode": "shipper", "number": account}}, "customerReferences": []object{{"value": b.Reference, "typeCode": "CU"}},
		"customerDetails":       object{"shipperDetails": sender, "receiverDetails": receiver},
		"outputImageProperties": object{"encodingFormat": "pdf", "imageOptions": images}, "content": content,
	}, &answer); err != nil {
		return connectors.CarrierAnswer{}, err
	}
	if !waybill.MatchString(answer.Number) {
		return connectors.CarrierAnswer{}, errors.New("dhl: the answer names no shipment")
	}
	booked := connectors.CarrierAnswer{Number: answer.Number, Pickup: answer.Pickup, Warnings: answer.Warnings}
	for _, paper := range answer.Documents {
		booked.Papers = append(booked.Papers, connectors.CarrierPaper{Kind: paper.Kind, Format: strings.ToUpper(paper.Format), Content: paper.Content})
	}
	for _, charge := range answer.Charges { // what is billed, rather than a list price or another currency
		if booked.Price == "" || charge.Of == "BILLC" {
			booked.Price, booked.Currency = charge.Price.String(), charge.Currency
		}
	}
	return booked, nil
}

// moment writes a time as DHL wants it, in the time of the company.
func moment(at time.Time) string {
	return at.In(shared.BusinessLocation).Format("2006-01-02T15:04:05GMT-07:00")
}

func parties(b connectors.CarrierBooking) (sender, receiver object, err error) {
	if sender, err = party(b.Sender); err == nil {
		receiver, err = party(b.Receiver)
	}
	return sender, receiver, err
}

func party(p connectors.CarrierParty) (object, error) {
	lines, err := Lines(p.Address)
	if err != nil {
		return nil, err
	}
	address := object{"postalCode": p.Postal, "cityName": p.City, "countryCode": p.Country}
	for i, line := range lines {
		address[fmt.Sprintf("addressLine%d", i+1)] = line
	}
	contact := object{"companyName": p.Company, "fullName": p.Name, "phone": p.Phone}
	if p.Email != "" {
		contact["email"] = p.Email
	}
	return object{"postalAddress": address, "contactInformation": contact}, nil
}

// Lines divides an address into the three lines that a label has.
func Lines(address string) ([]string, error) {
	var lines []string
	for _, word := range strings.Fields(address) {
		last := len(lines) - 1
		switch {
		case len([]rune(word)) > lineLength:
			return nil, errTooLong
		case last >= 0 && len([]rune(lines[last]))+1+len([]rune(word)) <= lineLength:
			lines[last] += " " + word
		default:
			lines = append(lines, word)
		}
	}
	if len(lines) == 0 || len(lines) > 3 {
		return nil, errTooLong
	}
	return lines, nil
}

var errTooLong = fmt.Errorf("%w: dhl: an address has one to three lines of %d letters", connectors.ErrRefused, lineLength)

func parcels(b connectors.CarrierBooking) []object {
	var list []object
	for _, p := range b.Parcels {
		for range p.Count {
			list = append(list, object{"weight": p.Weight, "dimensions": object{"length": p.Length, "width": p.Width, "height": p.Height}})
		}
	}
	return list
}

// Find implements connectors.Carrier.
func (a *Adapter) Find(ctx context.Context, conn *connectors.Connection, reference string, since time.Time) (string, error) {
	account, err := a.account(conn)
	if err != nil {
		return "", err
	}
	day := func(at time.Time) string { return at.In(shared.BusinessLocation).Format(time.DateOnly) }
	found, err := a.tracking(ctx, conn, "/tracking?"+url.Values{"shipmentReference": {reference}, "shipmentReferenceType": {"CU"}, "shipperAccountNumber": {account},
		"dateRangeFrom": {day(since.AddDate(0, 0, -1))}, "dateRangeTo": {day(time.Now().AddDate(0, 0, 1))}}.Encode())
	if err != nil {
		return "", err
	}
	number := ""
	for _, one := range found {
		if waybill.MatchString(one.Number) && slices.ContainsFunc(one.References, func(r named) bool { return r.Value == reference }) {
			if number != "" && number != one.Number {
				return "", fmt.Errorf("dhl: there are two shipments for %s: %s and %s", reference, number, one.Number)
			}
			number = one.Number
		}
	}
	return number, nil
}

type named struct {
	Value string `json:"value"`
}

type event struct {
	Date     string `json:"date"`
	Time     string `json:"time"`
	Offset   string `json:"GMTOffset"` // of newer versions
	Code     string `json:"typeCode"`
	Said     string `json:"description"`
	SignedBy string `json:"signedBy"`
	Areas    []struct {
		Code string `json:"code"`
		Name string `json:"description"`
	} `json:"serviceArea"`
}

type shipment struct {
	Number     string  `json:"shipmentTrackingNumber"`
	References []named `json:"shipperReferences"`
	Events     []event `json:"events"`
	Pieces     []struct {
		Events []event `json:"events"`
	} `json:"pieces"`
}

// tracking returns what DHL knows, or nothing if it knows of no such shipment yet.
func (a *Adapter) tracking(ctx context.Context, conn *connectors.Connection, path string) ([]shipment, error) {
	var answer struct {
		Shipments []shipment `json:"shipments"`
	}
	err := a.call(ctx, conn, http.MethodGet, path, nil, &answer)
	if errors.Is(err, errUnknown) {
		return nil, nil
	}
	return answer.Shipments, err
}

// arrived is the code of what got to its place.
const arrived = "OK"

// Track implements connectors.Carrier.
func (a *Adapter) Track(ctx context.Context, conn *connectors.Connection, number string) (track connectors.CarrierTrack, err error) {
	found, err := a.tracking(ctx, conn, "/shipments/"+url.PathEscape(number)+"/tracking?levelOfDetail=all")
	if err != nil {
		return track, err
	}
	for _, one := range found {
		if one.Number != "" && one.Number != number {
			continue
		}
		for _, e := range one.Events {
			at, err := e.at()
			if err != nil {
				a.logger.WarnContext(ctx, "dhl: an event without a time", slog.String("code", shared.CleanText(e.Code, 20)))
				continue
			}
			news := connectors.CarrierNews{At: at, Code: strings.ToUpper(shared.CleanText(strings.TrimSpace(e.Code), 20)), Said: shared.CleanText(strings.TrimSpace(e.Said), 300), SignedBy: shared.CleanText(strings.TrimSpace(e.SignedBy), 100)}
			if len(e.Areas) > 0 {
				news.Place = shared.CleanText(strings.TrimSpace(e.Areas[0].Name), 100)
			}
			track.News = append(track.News, news)
		}
		for _, reference := range one.References {
			track.References = append(track.References, shared.CleanText(strings.TrimSpace(reference.Value), 100))
		}
		for _, piece := range one.Pieces {
			track.Pieces++
			if slices.ContainsFunc(piece.Events, func(e event) bool { return strings.EqualFold(e.Code, arrived) }) {
				track.Arrived++
			}
		}
	}
	return track, nil
}

// at reads when something happened. DHL writes the time of the place; without its zone it is taken for that of the company.
func (e event) at() (time.Time, error) {
	if e.Offset != "" {
		if at, err := time.Parse("2006-01-02 15:04:05 -07:00", e.Date+" "+e.Time+" "+e.Offset); err == nil {
			return at, nil
		}
	}
	return time.ParseInLocation("2006-01-02 15:04:05", e.Date+" "+e.Time, shared.BusinessLocation)
}

// Fetch implements connectors.Carrier.
func (a *Adapter) Fetch(ctx context.Context, conn *connectors.Connection, number string, b connectors.CarrierBooking) (string, error) {
	account, err := a.account(conn)
	if err != nil {
		return "", err
	}
	sender, receiver, err := parties(b)
	if err != nil {
		return "", err
	}
	about := object{"productCode": b.Product, "isCustomsDeclarable": b.Abroad(), "unitOfMeasurement": "metric", "shipmentTrackingNumber": number, "packages": parcels(b)}
	if b.Abroad() {
		_, total, err := declaration(b)
		if err != nil {
			return "", err
		}
		about["declaredValue"], about["declaredValueCurrency"] = total, b.Currency
	}
	asked := object{"plannedPickupDateAndTime": moment(b.Ready), "closeTime": b.Close, "accounts": []object{{"typeCode": "shipper", "number": account}},
		"customerDetails": object{"shipperDetails": sender, "receiverDetails": receiver}, "shipmentDetails": []object{about}}
	if b.Place != "" {
		asked["location"] = b.Place
	}
	if b.Remark != "" {
		asked["remark"] = b.Remark
	}
	var answer struct {
		Numbers []string `json:"dispatchConfirmationNumbers"`
	}
	if err := a.call(ctx, conn, http.MethodPost, "/pickups", asked, &answer); err != nil {
		return "", err
	}
	if len(answer.Numbers) == 0 || answer.Numbers[0] == "" {
		return "", errors.New("dhl: the answer names no pickup")
	}
	return answer.Numbers[0], nil
}

// DoNotFetch implements connectors.Carrier.
func (a *Adapter) DoNotFetch(ctx context.Context, conn *connectors.Connection, pickup, who, reason string) error {
	err := a.call(ctx, conn, http.MethodDelete, "/pickups/"+url.PathEscape(pickup)+"?"+url.Values{"requestorName": {who}, "reason": {reason}}.Encode(), nil, nil)
	if errors.Is(err, errUnknown) {
		return nil // nobody will come
	}
	return err
}

// errUnknown is an answer that there is no such thing.
var errUnknown = errors.New("dhl knows of no such thing")

// call asks DHL for something, once if it is a POST. An error other than ErrRefused, ErrNothingSent and TooBusy leaves open
// whether DHL has done it.
func (a *Adapter) call(ctx context.Context, conn *connectors.Connection, method, path string, body, answer any) error {
	creds, err := a.credentials(conn)
	if err != nil {
		return fmt.Errorf("%w: %w", connectors.ErrNothingSent, err)
	}
	var sent []byte
	if body != nil {
		if sent, err = json.Marshal(body); err != nil {
			return fmt.Errorf("%w: dhl: write request: %w", connectors.ErrNothingSent, err)
		}
	}
	policy := a.options.RetryPolicyOrDefault()
	if method == http.MethodPost {
		policy.MaxAttempts = 1
	}
	client := *a.options.HTTPClientOrDefault()
	client.Timeout = patience
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, received, err := connectors.DoWithRetry(ctx, &client, method, creds.BaseURL+path, sent, http.Header{
		"Accept": {"application/json"}, "Content-Type": {"application/json"},
		"Authorization":     {"Basic " + base64.StdEncoding.EncodeToString([]byte(creds.APIKey+":"+creds.APISecret))},
		"Message-Reference": {strings.ToLower(rand.Text()) + "odyssey"}, // of 28 to 36 letters
	}, policy)
	if err != nil {
		if notSent(err) {
			return fmt.Errorf("%w: dhl: %w", connectors.ErrNothingSent, err)
		}
		return fmt.Errorf("dhl: no answer: %w", err)
	}
	text := said(received)
	switch status := resp.StatusCode; {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%w: DHL does not let us in (%d: %s)", connectors.ErrNothingSent, status, text)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("dhl: %w", connectors.TooBusy{For: 15 * time.Minute})
	case status == http.StatusNotFound && method != http.MethodPost:
		return fmt.Errorf("%w: %s", errUnknown, text)
	case status < 200 || status > 299:
		return connectors.Refused(status, fmt.Errorf("DHL answered %d: %s", status, text))
	}
	if answer == nil {
		return nil
	}
	if len(received) > maxAnswer {
		return errors.New("dhl: the answer is too long")
	}
	if err := json.Unmarshal(connectors.Storable(received), answer); err != nil {
		return errors.New("dhl: the answer cannot be read")
	}
	return nil
}

// notSent says whether an error came before anything was sent.
func notSent(err error) bool {
	var way *net.OpError
	var paper *tls.CertificateVerificationError
	var name *net.DNSError
	return errors.As(err, &way) && way.Op == "dial" || errors.As(err, &paper) || errors.As(err, &name)
}

// said is what DHL writes about an error, without the rest.
func said(received []byte) string {
	var problem struct {
		Title   string   `json:"title"`
		Message string   `json:"message"`
		Detail  string   `json:"detail"`
		More    []string `json:"additionalDetails"`
	}
	if json.Unmarshal(received, &problem) != nil {
		return shared.CleanText(string(bytes.TrimSpace(received)), 300)
	}
	parts := []string{}
	for _, part := range append([]string{problem.Title, problem.Message, problem.Detail}, problem.More...) {
		if part = strings.TrimSpace(part); part != "" && !slices.Contains(parts, part) {
			parts = append(parts, part)
		}
	}
	return shared.CleanText(strings.Join(parts, "; "), 500)
}
