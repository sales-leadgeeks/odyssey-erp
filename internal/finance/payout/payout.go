// Package payout puts together what sends payments to suppliers through a provider: the server, where people send a
// batch, and the worker, which does it, need the same.
package payout

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/midtransiris"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Options says where payments may go.
type Options struct {
	Providers connectors.ProviderOptions
	Vault     *shared.Vault
	// TestOnly keeps money of a company where it is: a copy of the database of a company has its connections too.
	TestOnly bool
}

// Desk sends payments and knows what has become of them.
type Desk struct {
	*payments.Coordinator
	Provider    *midtransiris.Adapter
	connections *connectors.PGRepository
	accounts    *treasury.PGRepository
	pool        *pgxpool.Pool
	logger      *slog.Logger
}

// New returns the desk of an installation.
func New(pool *pgxpool.Pool, connections *connectors.PGRepository, accounts *treasury.PGRepository, options Options, logger *slog.Logger) *Desk {
	desk := &Desk{connections: connections, accounts: accounts, pool: pool, logger: logger}
	desk.Provider = midtransiris.NewAdapter(logger, options.Vault, midtransiris.Options{
		ProviderOptions: options.Providers,
		SandboxOnly:     options.TestOnly,
		ConnectionResolver: func(ctx context.Context, ref automation.ConnectionRef) (*connectors.Connection, error) {
			conn, err := connections.GetConnection(ctx, ref.CompanyID, ref.ConnectionID)
			if err != nil {
				return nil, err
			}
			return &conn, nil
		},
		ScopedBeneficiaryResolver: func(ctx context.Context, connection automation.ConnectionRef, ref string) (midtransiris.Beneficiary, error) {
			id, err := strconv.ParseInt(strings.TrimPrefix(ref, "bank-account:"), 10, 64)
			if err != nil {
				return midtransiris.Beneficiary{}, fmt.Errorf("%w: %q", midtransiris.ErrInvalidBeneficiary, ref)
			}
			account, err := accounts.GetSupplierBankAccount(ctx, connection.CompanyID, id)
			if err != nil {
				return midtransiris.Beneficiary{}, err
			}
			bank := account.RoutingNumber // the code of the bank
			if strings.TrimSpace(bank) == "" {
				bank = account.BankName
			}
			return midtransiris.Beneficiary{Name: account.Holder, Account: account.AccountNumber, Bank: bank}, nil
		},
	})
	router := payments.NewProviderRouter(map[string]payments.ExecutionPort{midtransiris.Provider: desk.Provider, "midtransiris": desk.Provider, "iris": desk.Provider})
	duties := payments.NewSeparationAuthorizer(automation.Settings{})
	duties.SettingsForCompany = automation.NewRepository(pool).Settings
	desk.Coordinator = payments.NewCoordinator(router, payments.NewPostgresStore(pool), duties)
	return desk
}

// Connection names a connection of a company for a payment.
func (d *Desk) Connection(ctx context.Context, companyID, connectionID int64) (automation.ConnectionRef, error) {
	conn, err := d.connections.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return automation.ConnectionRef{}, err
	}
	return automation.ConnectionRef{CompanyID: conn.CompanyID, ConnectionID: conn.ID, Provider: conn.Provider}, nil
}

// Work is for the worker. The dispatcher sends what people have released, and the watcher asks what has become of it;
// what was paid is in the books before the payment counts as paid.
func (d *Desk) Work(dispatcher *automation.Dispatcher) (*payments.Watcher, error) {
	d.SetGate(d.accounts.MaySend)
	books := payments.NewPostgresSettlementService(d.pool, treasury.NewTreasurySettlementEffects())
	d.SetBooks(books)
	if err := payments.RegisterPaymentExecutionHandlers(dispatcher, d.Coordinator, books); err != nil {
		return nil, err
	}
	return payments.NewWatcher(d.pool, d.Coordinator, d.accounts.FinishPayments, d.logger), nil
}
