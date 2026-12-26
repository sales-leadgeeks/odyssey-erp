// Package snapbank reads the statements of bank accounts through SNAP, the national standard of open payment interfaces
// that Bank Indonesia prescribes to the banks.
//
// The contract is the one that ASPI publishes at apidevportal.aspi-indonesia.or.id: Bank Statement (service code 14,
// version 1.0) under api-services/riwayat-transaksi, tokens and signatures under api-services/keamanan. BCA describes its
// own at developer.bca.co.id: it takes whole days, has the last 31 and gives rows no number.
package snapbank

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

const (
	// Provider is the name of the connection.
	Provider = "snap_bank"

	tokenPath     = "/v1.0/access-token/b2b"
	statementPath = "/v1.0/bank-statement"

	// At BCA one answer holds 9000 rows at most.
	maxAnswer = 32 << 20
	// The standard allows a month in one request.
	daysAtOnce = 7
	// Days that were read before are read again, as a bank may book something late.
	daysAgain = 2
	maxPages  = 100
	mostRows  = 9000 // in an answer of BCA
)

// errTooMany says that the bank has more rows than it gives.
var errTooMany = errors.New("snap bank: the bank has more rows than it gives")

// ErrInvalidCredentials says that the secret of a connection cannot work. Its text names the field.
var ErrInvalidCredentials = errors.New("snap bank: invalid credentials")

// Credentials are the secret of a connection.
type Credentials struct {
	BaseURL      string `json:"base_url"` // all that stands before /v1.0
	ClientKey    string `json:"client_key"`
	ClientSecret string `json:"client_secret"`
	PrivateKey   string `json:"private_key"` // PEM; the bank has the public one
	PartnerID    string `json:"partner_id"`
	ChannelID    string `json:"channel_id"`
	// WholeDays gives the end of a period as the midnight at which its last day begins, as BCA wants it.
	WholeDays bool `json:"whole_days"`
	// HexSignatures writes signatures as in the examples of ASPI. BCA wants base64.
	HexSignatures bool `json:"hex_signatures"`

	key *rsa.PrivateKey
}

// Options says where connections come from.
type Options struct {
	ProviderOptions connectors.ProviderOptions
	Connection      func(context.Context, automation.ConnectionRef) (*connectors.Connection, error)
}

// Adapter implements bankfeeds.FeedPort.
type Adapter struct{ options Options }

var _ bankfeeds.FeedPort = (*Adapter)(nil)

// NewAdapter returns an adapter.
func NewAdapter(options Options) *Adapter { return &Adapter{options: options} }

func problem(category automation.ErrorCategory, code, message string, err error) error {
	if err == nil {
		err = errors.New(message)
	}
	return &automation.ProviderError{Category: category, Operation: Provider + ".statement", ProviderCode: code, Message: shared.CleanText(message, 256), Err: err}
}

func (a *Adapter) credentials(conn *connectors.Connection) (Credentials, error) {
	wrong := func(what string) (Credentials, error) {
		return Credentials{}, problem(automation.ErrorConfiguration, "", what, fmt.Errorf("%w: %s", ErrInvalidCredentials, what))
	}
	secret, err := a.options.ProviderOptions.ResolveSecret(conn)
	if err != nil {
		return wrong("the secret cannot be read")
	}
	var c Credentials
	if err := json.Unmarshal([]byte(secret), &c); err != nil {
		return wrong("the secret is no JSON object with the expected fields")
	}
	for _, field := range []struct{ name, value string }{{"base_url", c.BaseURL}, {"client_key", c.ClientKey}, {"client_secret", c.ClientSecret}, {"private_key", c.PrivateKey}, {"partner_id", c.PartnerID}, {"channel_id", c.ChannelID}} {
		if strings.TrimSpace(field.value) == "" {
			return wrong(field.name + " is missing")
		}
	}
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"))
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Scheme != "https" && (base.Scheme != "http" || !a.options.ProviderOptions.DevelopmentMode) {
		return wrong("base_url has to be an https address without a query")
	}
	c.BaseURL = base.String()
	content := decodeKey(c.PrivateKey)
	if content == nil {
		return wrong("private_key is not in PEM format")
	}
	key, err := x509.ParsePKCS8PrivateKey(content)
	if err != nil {
		key, err = x509.ParsePKCS1PrivateKey(content)
	}
	private, ok := key.(*rsa.PrivateKey)
	if err != nil || !ok {
		return wrong("private_key is no RSA key without a password")
	}
	c.key = private
	return c, nil
}

// decodeKey reads PEM, also when a field for passwords has taken the ends of its lines.
func decodeKey(text string) []byte {
	if block, _ := pem.Decode([]byte(text)); block != nil {
		return block.Bytes
	}
	_, text, _ = strings.Cut(strings.TrimSpace(text), "-----BEGIN ")
	_, text, _ = strings.Cut(text, "-----")
	text, _, whole := strings.Cut(text, "-----END ")
	content, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), ""))
	if err != nil || !whole {
		return nil
	}
	return content
}

// answer holds the fields of all answers that are read.
type answer struct {
	Code    string  `json:"responseCode"`
	Message string  `json:"responseMessage"`
	Token   string  `json:"accessToken"`
	More    string  `json:"hasMore"`
	Last    string  `json:"lastRecordDateTime"`
	Rows    []row   `json:"detailData"`
	Credits entries `json:"totalCreditEntries"`
	Debits  entries `json:"totalDebitEntries"`
}

// entries is what the bank has, and not only gives. ASPI calls the number an int and shows a text.
type entries struct {
	Count json.RawMessage `json:"numberOfEntries"`
}

// count is zero when the bank does not say, or not in a way that can be read.
func (e entries) count() int {
	n, _ := strconv.Atoi(strings.Trim(string(e.Count), `" `))
	return n
}

type row struct {
	Amount struct {
		Value    string `json:"value"`
		Currency string `json:"currency"`
	} `json:"amount"`
	Date   string `json:"transactionDate"`
	Remark string `json:"remark"`
	Number string `json:"transactionId"`
	Type   string `json:"type"`

	at    time.Time
	exact automation.ExactAmount
}

func timestamp(at time.Time) string {
	return at.In(shared.BusinessLocation).Format("2006-01-02T15:04:05-07:00")
}

func (c Credentials) written(signature []byte) string {
	if c.HexSignatures {
		return hex.EncodeToString(signature)
	}
	return base64.StdEncoding.EncodeToString(signature)
}

// call sends one request. Nothing of it changes anything at the bank, so any failure may be repeated later.
func (a *Adapter) call(ctx context.Context, c Credentials, path string, body any, headers map[string]string) (answer, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return answer{}, err
	}
	return a.send(ctx, c, path, payload, headers)
}

func (a *Adapter) send(ctx context.Context, c Credentials, path string, payload []byte, headers map[string]string) (answer, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(payload))
	if err != nil {
		return answer{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := a.options.ProviderOptions.HTTPClientOrDefault().Do(request)
	if err != nil {
		return answer{}, problem(automation.ErrorTransient, "", "the bank did not answer", err)
	}
	defer func() { _ = response.Body.Close() }()
	content, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer+1))
	if err != nil {
		return answer{}, problem(automation.ErrorTransient, "", "the answer of the bank broke off", err)
	}
	if len(content) > maxAnswer {
		return answer{}, problem(automation.ErrorPermanent, "", "the answer of the bank is too long", nil)
	}
	var said answer
	unreadable := json.Unmarshal(content, &said)
	// The code of an answer with a token is optional.
	if response.StatusCode == http.StatusOK && unreadable == nil && (strings.HasPrefix(said.Code, "200") || said.Code == "" && said.Token != "") {
		return said, nil
	}
	if unreadable != nil || said.Code == "" {
		said = answer{Message: "no answer in the format of the standard"}
	}
	category := automation.ErrorInvalidRequest
	switch status := response.StatusCode; {
	case status == http.StatusUnauthorized || status == http.StatusForbidden && path == tokenPath: // later, 403 is about the account
		category = automation.ErrorAuthentication
	case status == http.StatusTooManyRequests:
		category = automation.ErrorRateLimited
	case status == http.StatusOK:
		category = automation.ErrorPermanent
	case status >= 500 || status < 400:
		category = automation.ErrorTransient
	}
	return answer{}, problem(category, said.Code, fmt.Sprintf("%d %s", response.StatusCode, said.Message), nil)
}

// token asks for one; it is good for a quarter of an hour, which is longer than reading takes.
func (a *Adapter) token(ctx context.Context, c Credentials) (string, error) {
	at := timestamp(time.Now())
	digest := sha256.Sum256([]byte(c.ClientKey + "|" + at))
	signature, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", problem(automation.ErrorConfiguration, "", "private_key cannot sign", err)
	}
	said, err := a.call(ctx, c, tokenPath, map[string]string{"grantType": "client_credentials"}, map[string]string{"X-TIMESTAMP": at, "X-CLIENT-KEY": c.ClientKey, "X-SIGNATURE": c.written(signature)})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(said.Token) == "" {
		return "", problem(automation.ErrorAuthentication, said.Code, "the bank gave no token", nil)
	}
	return said.Token, nil
}

// statement asks for one page of a period, the newest rows first.
func (a *Adapter) statement(ctx context.Context, c Credentials, token, account string, from, to time.Time) (answer, error) {
	number, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
	if err != nil {
		return answer{}, err
	}
	payload, err := json.Marshal(struct {
		Reference string `json:"partnerReferenceNo"`
		Account   string `json:"accountNo"`
		From      string `json:"fromDateTime"`
		To        string `json:"toDateTime"`
	}{fmt.Sprintf("%d%09d", time.Now().Unix(), number), account, timestamp(from), timestamp(to)})
	if err != nil {
		return answer{}, err
	}
	address, err := url.Parse(c.BaseURL + statementPath)
	if err != nil {
		return answer{}, err
	}
	at, hash := timestamp(time.Now()), sha256.Sum256(payload)
	mac := hmac.New(sha512.New, []byte(c.ClientSecret))
	_, _ = fmt.Fprintf(mac, "%s:%s:%s:%s:%s", http.MethodPost, address.EscapedPath(), token, hex.EncodeToString(hash[:]), at)
	said, err := a.send(ctx, c, statementPath, payload, map[string]string{
		"Authorization": "Bearer " + token, "X-TIMESTAMP": at, "X-SIGNATURE": c.written(mac.Sum(nil)),
		"X-PARTNER-ID": c.PartnerID, "X-EXTERNAL-ID": fmt.Sprintf("%09d", number), "CHANNEL-ID": c.ChannelID,
	})
	var problem *automation.ProviderError
	if errors.As(err, &problem) && strings.HasPrefix(problem.ProviderCode, "404") && strings.HasSuffix(problem.ProviderCode, "01") && len(problem.ProviderCode) == 7 {
		return answer{}, nil // "Transaction Not Found": there were none
	}
	return said, err
}

// read understands a row.
func (r *row) read() error {
	at, err := time.Parse(time.RFC3339, r.Date)
	if err != nil {
		if at, err = time.ParseInLocation("2006-01-02T15:04:05", r.Date, shared.BusinessLocation); err != nil {
			return fmt.Errorf("day %q", r.Date)
		}
	}
	value := strings.TrimSpace(r.Amount.Value)
	switch strings.ToUpper(strings.TrimSpace(r.Type)) {
	case "CREDIT":
	case "DEBIT":
		value = "-" + value
	default:
		return fmt.Errorf("type %q", r.Type)
	}
	amount, err := accountingmoney.Parse(value, 2)
	if err != nil || strings.HasPrefix(strings.TrimSpace(r.Amount.Value), "-") {
		return fmt.Errorf("amount %q", r.Amount.Value)
	}
	r.at = at.In(shared.BusinessLocation)
	r.exact = automation.ExactAmount{Amount: amount, Currency: strings.ToUpper(strings.TrimSpace(r.Amount.Currency))}
	return nil
}

// days returns all rows from the beginning of a day to the end of another. A bank that has more than it gives is asked
// for fewer days.
func (a *Adapter) days(ctx context.Context, c Credentials, token, account string, first, last time.Time) ([]row, error) {
	rows, err := a.pages(ctx, c, token, account, first, last)
	if !errors.Is(err, errTooMany) || !first.Before(last) {
		return rows, err
	}
	half := first.AddDate(0, 0, int(last.Sub(first).Hours()/48))
	early, err := a.days(ctx, c, token, account, first, half)
	if err != nil {
		return nil, err
	}
	late, err := a.days(ctx, c, token, account, half.AddDate(0, 0, 1), last)
	return append(late, early...), err
}

func (a *Adapter) pages(ctx context.Context, c Credentials, token, account string, first, last time.Time) ([]row, error) {
	tooMany := func() error {
		return problem(automation.ErrorPermanent, "", "the bank has more rows for "+first.Format(time.DateOnly)+" than it gives", errTooMany)
	}
	var rows []row
	given := 0 // with those that are not wanted here
	to, reached := last.AddDate(0, 0, 1).Add(-time.Second), last.AddDate(0, 0, 1)
	if c.WholeDays {
		to = last
	}
	for range maxPages {
		page, err := a.statement(ctx, c, token, account, first, to)
		if err != nil {
			return nil, err
		}
		for i := range page.Rows {
			if err := page.Rows[i].read(); err != nil {
				return nil, problem(automation.ErrorPermanent, page.Code, "a row of the bank has no known "+err.Error(), nil)
			}
		}
		given += len(page.Rows)
		// The page before ended within the second that it had reached: that second is on this one, and whole.
		rows = slices.DeleteFunc(rows, func(r row) bool { return r.at.Equal(reached) })
		for _, r := range page.Rows {
			if !r.at.After(reached) {
				rows = append(rows, r)
			}
		}
		if !strings.EqualFold(strings.TrimSpace(page.More), "Y") {
			// BCA gives 9000 rows and does not say that there are more, other than by these numbers.
			total := page.Credits.count() + page.Debits.count()
			if total > given || total != given && len(page.Rows) >= mostRows {
				return nil, tooMany()
			}
			return rows, nil
		}
		until := row{Date: page.Last}
		until.Amount.Value, until.Type = "0", "CREDIT"
		if err := until.read(); err != nil || c.WholeDays || !until.at.Before(reached) || until.at.Before(first) {
			return nil, tooMany()
		}
		// A second more, as a bank may leave out the rows of the last one.
		reached, to = until.at, until.at.Add(time.Second)
	}
	return nil, tooMany()
}

// ValidateConnection asks the bank for a token.
func (a *Adapter) ValidateConnection(ctx context.Context, ref automation.ConnectionRef) error {
	_, _, err := a.open(ctx, ref)
	return err
}

func (a *Adapter) open(ctx context.Context, ref automation.ConnectionRef) (Credentials, string, error) {
	conn, err := a.options.Connection(ctx, ref)
	if err != nil {
		return Credentials{}, "", err
	}
	if conn.Status == connectors.StatusDisabled {
		return Credentials{}, "", problem(automation.ErrorConfiguration, "", "the connection is switched off", nil)
	}
	c, err := a.credentials(conn)
	if err != nil {
		return Credentials{}, "", err
	}
	token, err := a.token(ctx, c)
	return c, token, err
}

// Transactions returns the rows of up to a week of finished days. The cursor is the last day that was read. Today is left
// out: until a day is over, a bank may still change its rows, and they are told apart by what they say.
func (a *Adapter) Transactions(ctx context.Context, request bankfeeds.SyncRequest) (bankfeeds.TransactionPage, error) {
	if request.From.IsZero() {
		return bankfeeds.TransactionPage{}, problem(automation.ErrorConfiguration, "", "the first day is missing", nil)
	}
	first := day(request.From)
	if request.Cursor != "" {
		read, err := time.ParseInLocation(time.DateOnly, request.Cursor, shared.BusinessLocation)
		if err != nil {
			return bankfeeds.TransactionPage{}, fmt.Errorf("snap bank: cursor %q: %w", request.Cursor, err)
		}
		if read = read.AddDate(0, 0, -daysAgain); read.After(first) {
			first = read
		}
	}
	yesterday := day(shared.BusinessToday()).AddDate(0, 0, -1)
	if first.After(yesterday) {
		return bankfeeds.TransactionPage{NextCursor: request.Cursor}, nil
	}
	last := first.AddDate(0, 0, daysAtOnce-1)
	if last.After(yesterday) {
		last = yesterday
	}
	c, token, err := a.open(ctx, request.Connection)
	if err != nil {
		return bankfeeds.TransactionPage{}, err
	}
	rows, err := a.days(ctx, c, token, request.Account.ObjectID, first, last)
	if err != nil {
		return bankfeeds.TransactionPage{}, err
	}
	page := bankfeeds.TransactionPage{NextCursor: last.Format(time.DateOnly), HasMore: last.Before(yesterday)}
	times := map[string]int{}
	for _, r := range rows {
		// On a holiday, BCA gives the rows up to the next working day.
		if r.at.Before(first) || !r.at.Before(last.AddDate(0, 0, 1)) || r.exact.Amount.Cmp(accountingmoney.Money{}) == 0 {
			continue
		}
		// The number may be missing, or stand on a transfer and on its fee. What is left equal is counted: whole days are
		// read, so the count is the same whenever they are.
		text := strings.Join(strings.Fields(r.Remark), " ")
		what := []string{request.Account.ObjectID, r.at.Format(time.DateOnly), r.exact.Amount.String(), r.exact.Currency, r.Number}
		if strings.TrimSpace(r.Number) == "" {
			what = append(what, r.at.Format(time.TimeOnly), text)
		}
		same := strings.Join(what, "\x00")
		times[same]++
		mark := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d", same, times[same]))
		page.Transactions = append(page.Transactions, bankfeeds.Transaction{
			Account: request.Account, Amount: r.exact, BookedAt: r.at, ValueDate: r.at, Description: text, Number: strings.TrimSpace(r.Number), Mark: "snap:" + hex.EncodeToString(mark[:]), ProviderStatus: "BOOKED",
		})
	}
	slices.Reverse(page.Transactions) // the oldest first
	return page, nil
}

func day(at time.Time) time.Time {
	return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, shared.BusinessLocation)
}

// Ports are the providers of bank feeds of an installation.
func Ports(pool *pgxpool.Pool, connections *connectors.PGRepository, options connectors.ProviderOptions) *bankfeeds.ProviderRouter {
	return bankfeeds.NewProviderRouter(map[string]bankfeeds.FeedPort{Provider: NewAdapter(Options{ProviderOptions: options, Connection: func(ctx context.Context, ref automation.ConnectionRef) (*connectors.Connection, error) {
		id, err := sqlc.New(pool).ConnectionOfBankFeed(ctx, sqlc.ConnectionOfBankFeedParams{ID: ref.ConnectionID, CompanyID: ref.CompanyID})
		if err != nil {
			return nil, err
		}
		conn, err := connections.GetConnection(ctx, ref.CompanyID, id)
		return &conn, err
	}})})
}

// Connector is the adapter on the settings page, where people connect a bank.
type Connector struct{ *Adapter }

var _ connectors.ProviderAdapter = Connector{}

// ValidateConnection asks the bank for a token.
func (c Connector) ValidateConnection(ctx context.Context, conn *connectors.Connection) error {
	credentials, err := c.credentials(conn)
	if err == nil {
		_, err = c.token(ctx, credentials)
	}
	return err
}

// CheckHealth is asked right after ValidateConnection, which has looked at everything.
func (Connector) CheckHealth(context.Context, *connectors.Connection) (connectors.ConnectionStatus, error) {
	return connectors.StatusHealthy, nil
}

// RefreshToken has nothing to do: a token is asked for whenever one is needed.
func (Connector) RefreshToken(context.Context, *connectors.Connection) error { return nil }

// VerifyCallbackSignature refuses every notice. The worker asks the bank; nothing comes to us.
func (Connector) VerifyCallbackSignature(context.Context, *connectors.Connection, map[string]string, []byte) error {
	return connectors.ErrUnsupportedOperation
}

// ExecuteCommand refuses: statements are only read.
func (Connector) ExecuteCommand(context.Context, *connectors.Connection, *connectors.OutboxCommand) error {
	return connectors.ErrUnsupportedOperation
}

// TranslateWebhook has nothing to translate.
func (Connector) TranslateWebhook(context.Context, *connectors.Connection, map[string]string, []byte) ([]*connectors.CanonicalEvent, error) {
	return nil, connectors.ErrUnsupportedOperation
}
