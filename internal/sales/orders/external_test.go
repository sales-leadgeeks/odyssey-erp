package orders

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

const (
	mpCompany    = int64(3)
	mpConnection = int64(70)
	mpSystemUser = int64(42)
)

func remoteConstraintViolation() error {
	return fmt.Errorf("create order mapping: %w", &pgconn.PgError{
		Code: "23505", ConstraintName: MarketplaceRemoteMappingConstraint,
	})
}

// --- Service.CreateWithMapping ------------------------------------------

// TestCreateWithMappingWritesMappingInOrderTransaction: the mapping row is
// written inside the transaction that inserts the order, for the new order.
func TestCreateWithMappingWritesMappingInOrderTransaction(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
	m := ExternalOrderMapping{ConnectionID: mpConnection, RemoteEntityType: "order", RemoteEntityID: "9001"}

	order, err := svc.CreateWithMapping(context.Background(), validOrderRequest(mpCompany, 5, orderLine(1, 1)), mpSystemUser, m)
	require.NoError(t, err)
	require.Len(t, repo.mappings, 1)
	got := repo.mappings[0]
	require.True(t, got.inTx, "the mapping must be written inside the order transaction")
	require.Equal(t, order.ID, got.orderID)
	require.Equal(t, mpCompany, got.companyID)
	require.Equal(t, m, got.mapping)
	require.Equal(t, mpSystemUser, repo.orders[order.ID].CreatedBy)
}

// TestCreateWithMappingPropagatesMappingError: a mapping insert failure fails
// the whole create (the transaction rolls back in Postgres).
func TestCreateWithMappingPropagatesMappingError(t *testing.T) {
	repo := newMemoryRepo()
	repo.mappingErr = remoteConstraintViolation()
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
	_, err := svc.CreateWithMapping(context.Background(), validOrderRequest(mpCompany, 5, orderLine(1, 1)), mpSystemUser,
		ExternalOrderMapping{ConnectionID: mpConnection, RemoteEntityType: "order", RemoteEntityID: "9001"})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, MarketplaceRemoteMappingConstraint, pgErr.ConstraintName)
}

// TestCreateWithMappingValidatesFirst: an invalid request writes nothing.
func TestCreateWithMappingValidatesFirst(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
	req := validOrderRequest(mpCompany, 5, orderLine(1, 1))
	req.Currency = "RUPIAH"
	_, err := svc.CreateWithMapping(context.Background(), req, mpSystemUser,
		ExternalOrderMapping{ConnectionID: mpConnection, RemoteEntityType: "order", RemoteEntityID: "9001"})
	require.Error(t, err)
	require.Empty(t, repo.orders)
	require.Empty(t, repo.mappings)
}

// TestMarketplaceRemoteMappingConstraintName guards the pinned name against
// accidental edits: it is the Postgres auto-name of
// UNIQUE(connection_id, remote_entity_type, remote_entity_id), truncated to
// 63 bytes (see migrations/000109).
func TestMarketplaceRemoteMappingConstraintName(t *testing.T) {
	require.Equal(t, "connector_object_mappings_connection_id_remote_entity_type__key", MarketplaceRemoteMappingConstraint)
	require.LessOrEqual(t, len(MarketplaceRemoteMappingConstraint), 63)
	require.True(t, strings.Contains(MarketplaceRemoteMappingConstraint, "remote"))
}
