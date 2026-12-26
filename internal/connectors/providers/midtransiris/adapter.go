// Package midtransiris pays suppliers through Midtrans Payouts (Iris).
//
// The contract is that of the provider's own client, github.com/midtrans/midtrans-go/iris v1.3.8: a payout is created
// with the key of a creator, may need the approval of a person in the portal of the provider, and is asked about by the
// number that the provider gave it. It cannot be found by a reference of ours, which it only carries as a note. The
// BI-SNAP interface of the provider collects money from customers; it is no way to pay out.
package midtransiris

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const (
	Provider = "midtrans_iris"

	sandboxBaseURL    = "https://app.sandbox.midtrans.com/iris/api/v1"
	productionBaseURL = "https://app.midtrans.com/iris/api/v1"

	numberType         = "midtrans_iris_payout"
	maxProviderMessage = 256
)

var (
	ErrInvalidCredentials = errors.New("midtrans iris: invalid credentials")
	// ErrProductionEndpointDisabled refuses a key for real money outside production, before anything is sent.
	ErrProductionEndpointDisabled = errors.New("midtrans iris: production endpoint disabled in sandbox")
	ErrUnsupportedCurrency        = errors.New("midtrans iris: currency is not supported")
	ErrInvalidBeneficiary         = errors.New("midtrans iris: invalid beneficiary reference")
	ErrMissingProviderReference   = errors.New("midtrans iris: provider reference is missing")
)

// Credentials are the secret of a connection: the key of a creator, and whether it moves real money.
type Credentials struct {
	APIKey string `json:"api_key"`
	IsProd bool   `json:"is_prod"`
	// BaseURL is for a stand-in, in development only. Whoever could name another server elsewhere could have payments
	// booked that nobody made.
	BaseURL string `json:"base_url"`
}

// Beneficiary is who gets the money. Bank is the code that the provider gives the bank, such as bca.
type Beneficiary struct{ Name, Account, Bank string }

// Options says where credentials and beneficiaries come from.
type Options struct {
	ProviderOptions connectors.ProviderOptions
	// Live takes keys for real money, and only those: a payout of the sandbox would be booked as paid.
	Live        bool
	Connection  func(context.Context, automation.ConnectionRef) (*connectors.Connection, error)
	Beneficiary func(context.Context, automation.ConnectionRef, string) (Beneficiary, error)
}

// Adapter implements payments.ExecutionPort.
type Adapter struct {
	logger  *slog.Logger
	options Options
}

// NewAdapter returns an adapter.
func NewAdapter(logger *slog.Logger, options Options) *Adapter {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Adapter{logger: logger, options: options}
}

var (
	_ payments.ExecutionPort                 = (*Adapter)(nil)
	_ payments.InstructionReferenceLookup    = (*Adapter)(nil)
	_ payments.InstructionReferenceCanceller = (*Adapter)(nil)
)

// problem is an error with what it means for the payment.
func problem(operation string, category automation.ErrorCategory, code string, err error) error {
	return &automation.ProviderError{Category: category, Operation: Provider + "." + operation, ProviderCode: code, Message: clean(err.Error()), Err: err}
}

// clean keeps keys out of messages.
func clean(text string) string {
	text = strings.TrimSpace(text)
	for _, token := range []string{"IRIS-", "Mid-server-", "Basic "} {
		if at := strings.Index(text, token); at >= 0 {
			text = text[:at] + "[redacted]"
		}
	}
	if text = shared.CleanText(text, maxProviderMessage); text == "" {
		text = "provider request failed"
	}
	return text
}

// ValidateConnection asks the provider whether it takes the key.
func (a *Adapter) ValidateConnection(ctx context.Context, ref automation.ConnectionRef) error {
	_, err := a.call(ctx, ref, "validate", http.MethodGet, "/ping", nil, "")
	return err
}

type payout struct {
	BeneficiaryName    string `json:"beneficiary_name"`
	BeneficiaryAccount string `json:"beneficiary_account"`
	BeneficiaryBank    string `json:"beneficiary_bank"`
	Amount             string `json:"amount"`
	Notes              string `json:"notes"`
}

// answer holds the fields of all answers that are read.
type answer struct {
	Payouts []struct {
		Number string `json:"reference_no"`
		Status string `json:"status"`
	} `json:"payouts"`
	Number       string          `json:"reference_no"`
	Status       string          `json:"status"`
	Amount       string          `json:"amount"`
	Notes        string          `json:"notes"`
	CreatedAt    string          `json:"created_at"`
	UpdatedAt    string          `json:"updated_at"`
	ErrorMessage string          `json:"error_message"`
	Errors       json.RawMessage `json:"errors"`
}

// Submit creates one payout. Unless the answer says for certain that there is none, the error is ambiguous.
func (a *Adapter) Submit(ctx context.Context, ref automation.ConnectionRef, instruction payments.Instruction) (payments.Submission, error) {
	// Before anything is sent it is certain that nothing arrives, and the caller has to know that.
	unsent := func(category automation.ErrorCategory, code string, err error) (payments.Submission, error) {
		return payments.Submission{}, problem("submit", category, code, err)
	}
	if err := instruction.Validate(); err != nil {
		return unsent(automation.ErrorInvalidRequest, "INSTRUCTION", err)
	}
	if instruction.Reference.Connection != ref {
		return unsent(automation.ErrorInvalidRequest, "CONNECTION", fmt.Errorf("%w: instruction connection mismatch", automation.ErrInvalidReference))
	}
	if instruction.Amount.Currency != "IDR" {
		return unsent(automation.ErrorInvalidRequest, "CURRENCY", fmt.Errorf("%w: got %q", ErrUnsupportedCurrency, instruction.Amount.Currency))
	}
	to, err := a.options.Beneficiary(ctx, ref, instruction.BeneficiaryRef)
	if errors.Is(err, ErrInvalidBeneficiary) {
		return unsent(automation.ErrorInvalidRequest, "BENEFICIARY", err)
	}
	if err != nil {
		return unsent(automation.ErrorTransient, "BENEFICIARY", err)
	}
	if strings.TrimSpace(to.Name) == "" {
		to.Name = instruction.BeneficiaryName
	}
	if strings.TrimSpace(to.Name) == "" || strings.TrimSpace(to.Account) == "" || strings.TrimSpace(to.Bank) == "" {
		return unsent(automation.ErrorInvalidRequest, "BENEFICIARY", fmt.Errorf("%w: name, bank and account are required", ErrInvalidBeneficiary))
	}
	order := payout{BeneficiaryName: to.Name, BeneficiaryAccount: to.Account, BeneficiaryBank: to.Bank, Amount: instruction.Amount.Amount.String(), Notes: instruction.EndToEndReference}
	made, err := a.call(ctx, ref, "submit", http.MethodPost, "/payouts", map[string]any{"payouts": []payout{order}}, instruction.Reference.ObjectID)
	if err != nil {
		return payments.Submission{}, err
	}
	if len(made.Payouts) != 1 || strings.TrimSpace(made.Payouts[0].Number) == "" {
		return payments.Submission{}, problem("submit", automation.ErrorAmbiguous, "MISSING_REFERENCE", ErrMissingProviderReference)
	}
	return payments.Submission{Reference: numbered(ref, made.Payouts[0].Number), Status: strings.ToUpper(made.Payouts[0].Status), OccurredAt: time.Now()}, nil
}

func numbered(ref automation.ConnectionRef, number string) automation.ExternalReference {
	return automation.ExternalReference{Connection: ref, ObjectType: numberType, ObjectID: strings.TrimSpace(number)}
}

// Lookup cannot find a payout by a reference of ours.
func (a *Adapter) Lookup(_ context.Context, _ automation.ConnectionRef, _ automation.ExternalReference) (payments.Settlement, error) {
	return payments.Settlement{}, problem("lookup", automation.ErrorPermanent, "NUMBER", ErrMissingProviderReference)
}

// LookupWithInstruction asks what has become of a payout.
func (a *Adapter) LookupWithInstruction(ctx context.Context, ref automation.ConnectionRef, instruction, number automation.ExternalReference) (payments.Settlement, error) {
	if number.Connection != ref || instruction.Connection != ref {
		return payments.Settlement{}, fmt.Errorf("%w: lookup connection mismatch", automation.ErrInvalidReference)
	}
	known, err := a.call(ctx, ref, "lookup", http.MethodGet, "/payouts/"+url.PathEscape(number.ObjectID), nil, "")
	if err != nil {
		return payments.Settlement{}, err
	}
	amount, err := accountingmoney.Parse(known.Amount, 2)
	if err != nil {
		return payments.Settlement{}, problem("lookup", automation.ErrorPermanent, "INVALID_AMOUNT", err)
	}
	return payments.Settlement{
		Reference: numbered(ref, number.ObjectID), Instruction: instruction, Status: meaning(known.Status), SettledAmount: automation.ExactAmount{Amount: amount, Currency: "IDR"},
		SettledAt: timeOf(known.UpdatedAt, known.CreatedAt), EndToEndReference: known.Notes,
	}, nil
}

// Cancel needs the number as well.
func (a *Adapter) Cancel(context.Context, automation.ConnectionRef, automation.ExternalReference) (payments.Settlement, error) {
	return payments.Settlement{}, problem("cancel", automation.ErrorPermanent, "NUMBER", ErrMissingProviderReference)
}

// CancelWithInstruction rejects a payout that nobody has approved in the portal yet.
func (a *Adapter) CancelWithInstruction(ctx context.Context, ref automation.ConnectionRef, instruction, number automation.ExternalReference) (payments.Settlement, error) {
	if number.Connection != ref || instruction.Connection != ref {
		return payments.Settlement{}, fmt.Errorf("%w: cancel connection mismatch", automation.ErrInvalidReference)
	}
	said, err := a.call(ctx, ref, "cancel", http.MethodPost, "/payouts/reject", map[string]any{"reference_nos": []string{number.ObjectID}, "reject_reason": "Cancelled in Odyssey"}, number.ObjectID+"-cancel")
	if err != nil {
		return payments.Settlement{}, err
	}
	if !strings.EqualFold(said.Status, "ok") || len(said.Errors) > 0 && string(said.Errors) != "null" && string(said.Errors) != "[]" {
		return payments.Settlement{}, problem("cancel", automation.ErrorAmbiguous, "NOT_REJECTED", fmt.Errorf("not rejected: %s", strings.Join(strings.Fields(said.Status+" "+said.ErrorMessage+" "+strings.TrimPrefix(string(said.Errors), "null")), " ")))
	}
	return payments.Settlement{Reference: numbered(ref, number.ObjectID), Instruction: instruction, Status: payments.SettlementStatusCancelled, SettledAt: time.Now()}, nil
}

// GenerateFile has nothing to do with a provider.
func (a *Adapter) GenerateFile(context.Context, automation.ConnectionRef, []payments.Instruction) (payments.ExportArtifact, error) {
	return payments.ExportArtifact{}, fmt.Errorf("midtrans iris: generate file: %w", connectors.ErrUnsupportedOperation)
}

// meaning translates the states of the provider: queued, approved, processed, completed, failed, rejected.
func meaning(status string) string {
	switch status = strings.ToUpper(strings.TrimSpace(status)); status {
	case "QUEUED", "REQUESTED", "APPROVED", "PROCESSED", "PROCESSING":
		return payments.SettlementStatusPending
	case "COMPLETED":
		return payments.SettlementStatusSettled
	case "FAILED", "REJECTED":
		return payments.SettlementStatusFailed
	default:
		return status // which nobody understands, so that nothing is booked
	}
}

func timeOf(values ...string) time.Time {
	for _, value := range values {
		for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05 -0700", "2006-01-02 15:04:05"} {
			if at, err := time.ParseInLocation(layout, strings.TrimSpace(value), shared.BusinessLocation); err == nil {
				return at
			}
		}
	}
	return time.Time{}
}

// call asks the provider something. What creates or changes a payout carries a key, so that the provider does it once.
func (a *Adapter) call(ctx context.Context, ref automation.ConnectionRef, operation, method, path string, body any, once string) (answer, error) {
	var known answer
	credentials, err := a.credentials(ctx, ref)
	if err != nil {
		return known, problem(operation, automation.ErrorConfiguration, "CREDENTIALS", err)
	}
	var content []byte
	if body != nil {
		if content, err = json.Marshal(body); err != nil {
			return known, problem(operation, automation.ErrorInvalidRequest, "ENCODE", err)
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, credentials.BaseURL+path, bytes.NewReader(content))
	if err != nil {
		return known, problem(operation, automation.ErrorConfiguration, "ENDPOINT", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credentials.APIKey+":")))
	unknown := automation.ErrorTransient // whether a question was answered matters to nobody
	if once != "" {
		request.Header.Set("X-Idempotency-Key", once)
		unknown = automation.ErrorAmbiguous
	}
	response, err := a.options.ProviderOptions.HTTPClientOrDefault().Do(request)
	if err != nil {
		return known, problem(operation, unknown, "TRANSPORT", err)
	}
	defer func() { _ = response.Body.Close() }()
	content, err = io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return known, problem(operation, unknown, "READ", err)
	}
	decodeErr := json.Unmarshal(content, &known)
	if response.StatusCode < 200 || response.StatusCode > 299 {
		message := known.ErrorMessage
		if len(known.Errors) > 0 && string(known.Errors) != "null" {
			message += " " + string(known.Errors)
		}
		if strings.TrimSpace(message) == "" {
			message = http.StatusText(response.StatusCode)
		}
		category := unknown
		switch response.StatusCode { // these say that nothing was done
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			category = automation.ErrorInvalidRequest
		case http.StatusUnauthorized, http.StatusForbidden:
			category = automation.ErrorAuthentication
		case http.StatusTooManyRequests:
			category = automation.ErrorRateLimited
		case http.StatusNotFound:
			if once == "" {
				category = automation.ErrorPermanent
			}
		}
		return known, problem(operation, category, fmt.Sprint(response.StatusCode), errors.New(message))
	}
	if decodeErr != nil && path != "/ping" {
		return known, problem(operation, unknown, "INVALID_RESPONSE", decodeErr)
	}
	return known, nil
}

func (a *Adapter) credentials(ctx context.Context, ref automation.ConnectionRef) (Credentials, error) {
	var credentials Credentials
	conn, err := a.options.Connection(ctx, ref)
	if err != nil {
		return credentials, err
	}
	if conn == nil || conn.CompanyID != ref.CompanyID || conn.ID != ref.ConnectionID {
		return credentials, fmt.Errorf("%w: connection scope mismatch", automation.ErrInvalidReference)
	}
	secret, err := a.options.ProviderOptions.ResolveSecret(conn)
	if err != nil {
		return credentials, fmt.Errorf("%w: %w", ErrInvalidCredentials, err)
	}
	if err := json.Unmarshal([]byte(secret), &credentials); err != nil {
		return credentials, fmt.Errorf(`%w: the secret has to look like {"api_key": "IRIS-…", "is_prod": true}`, ErrInvalidCredentials)
	}
	development := a.options.ProviderOptions.DevelopmentMode
	switch {
	case strings.TrimSpace(credentials.APIKey) == "":
		return credentials, fmt.Errorf("%w: api_key is required", ErrInvalidCredentials)
	case credentials.IsProd && !a.options.Live:
		return credentials, fmt.Errorf("%w: %w", ErrProductionEndpointDisabled, ErrInvalidCredentials)
	case !credentials.IsProd && a.options.Live:
		return credentials, fmt.Errorf("%w: this key moves no real money, so nothing may be booked for it; is_prod has to be true", ErrInvalidCredentials)
	case credentials.BaseURL != "" && !development:
		return credentials, fmt.Errorf("%w: base_url is for development only", ErrInvalidCredentials)
	}
	if credentials.BaseURL = strings.TrimRight(credentials.BaseURL, "/"); credentials.BaseURL == "" {
		if credentials.BaseURL = sandboxBaseURL; credentials.IsProd {
			credentials.BaseURL = productionBaseURL
		}
	}
	return credentials, nil
}

// Connector lets people connect the provider, and see whether it takes their key, on the page of integrations.
// Payments go through the methods above.
type Connector struct{ *Adapter }

var _ connectors.ProviderAdapter = Connector{}

// ValidateConnection asks the provider whether it takes the key.
func (c Connector) ValidateConnection(ctx context.Context, conn *connectors.Connection) error {
	// The secret of this one, which may not be stored yet.
	options := c.options
	options.Connection = func(context.Context, automation.ConnectionRef) (*connectors.Connection, error) { return conn, nil }
	return NewAdapter(c.logger, options).ValidateConnection(ctx, automation.ConnectionRef{CompanyID: conn.CompanyID, ConnectionID: conn.ID, Provider: conn.Provider})
}

// CheckHealth is asked right after ValidateConnection, which has looked at everything.
func (c Connector) CheckHealth(context.Context, *connectors.Connection) (connectors.ConnectionStatus, error) {
	return connectors.StatusHealthy, nil
}

// RefreshToken has nothing to do.
func (Connector) RefreshToken(context.Context, *connectors.Connection) error { return nil }

// VerifyCallbackSignature refuses every notice. The worker asks for results; nothing comes to us.
func (Connector) VerifyCallbackSignature(context.Context, *connectors.Connection, map[string]string, []byte) error {
	return connectors.ErrUnsupportedOperation
}

// ExecuteCommand refuses: payments are sent by the payment batches.
func (Connector) ExecuteCommand(context.Context, *connectors.Connection, *connectors.OutboxCommand) error {
	return connectors.ErrUnsupportedOperation
}

// TranslateWebhook has nothing to translate.
func (Connector) TranslateWebhook(context.Context, *connectors.Connection, map[string]string, []byte) ([]*connectors.CanonicalEvent, error) {
	return nil, connectors.ErrUnsupportedOperation
}
