package qms

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// SupplierStanding implements procurement.Standing: nothing is ordered from a supplier that quality has rejected or put on
// hold. One that is approved on a condition, or was until a day that is over, is only worth a word.
func (s *Service) SupplierStanding(ctx context.Context, tx pgx.Tx, companyID, supplierID int64) (mind string, refused error) {
	q := s.repo.queries
	if tx != nil {
		q = sqlc.New(tx)
	}
	is, err := q.SupplierStanding(ctx, sqlc.SupplierStandingParams{Today: pgtype.Date{Time: shared.BusinessToday(), Valid: true}, CompanyID: companyID, SupplierID: supplierID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	because := strings.ReplaceAll(strings.TrimSpace(is.Reason), " / ", "/")
	if because != "" {
		because = ": " + because
	}
	switch Status(is.Status) {
	case SupplierStatusRejected:
		return "", refuse(fmt.Sprintf("Mutu menolak pemasok ini%s / Quality has rejected this supplier%s", because, because))
	case SupplierStatusOnHold:
		return "", refuse(fmt.Sprintf("Mutu menahan pemasok ini%s / Quality has put this supplier on hold%s", because, because))
	case SupplierStatusConditional:
		mind = fmt.Sprintf("Mutu menyetujui pemasok ini dengan syarat%s / Quality has approved this supplier on a condition%s", because, because)
	}
	if is.Over {
		indonesian, english, _ := strings.Cut(mind, " / ")
		mind = strings.TrimPrefix(fmt.Sprintf("%s. Persetujuan mutu untuk pemasok ini berakhir pada %s", indonesian, is.Until), ". ") + " / " +
			strings.TrimPrefix(fmt.Sprintf("%s. The approval of this supplier by quality has ended on %s", english, is.Until), ". ")
	}
	return mind, nil
}
