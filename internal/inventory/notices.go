package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Notifier sends a notice to somebody.
type Notifier interface {
	Dispatch(context.Context, notifications.Message) error
}

// TellAboutExpiry tells those who may change the stock of a company about lots that expire within the days that the
// company chose, or have expired: once for each lot and date. It returns how many lots that were.
func TellAboutExpiry(ctx context.Context, pool *pgxpool.Pool, notifier Notifier, today time.Time) (int, error) {
	queries := sqlc.New(pool)
	lots, err := queries.LotsAboutToExpire(ctx, dateOf(&today))
	if err != nil {
		return 0, err
	}
	told := 0
	var failures []error
	for len(lots) > 0 {
		company, n := lots[0].CompanyID, 0
		for n < len(lots) && lots[n].CompanyID == company {
			n++
		}
		of := lots[:n]
		lots = lots[n:]
		ids, names := make([]int64, n), []string{}
		for i, lot := range of {
			if ids[i] = lot.ID; i < 5 {
				names = append(names, fmt.Sprintf("%s %s (%s, %s)", lot.ProductName, lot.LotNumber, lot.WarehouseName, lot.ExpiryDate.Time.Format("2006-01-02")))
			}
		}
		list := strings.Join(names, "; ")
		if n > len(names) {
			list += fmt.Sprintf(" (+%d)", n-len(names))
		}
		people, err := peopleWith(ctx, pool, company, shared.PermInventoryEdit)
		for _, person := range people {
			err = errors.Join(err, notifier.Dispatch(ctx, notifications.Message{RecipientID: person, Type: notifications.TypeLotsExpire, DedupeKey: fmt.Sprintf("lots-expire:%d:%s", company, today.Format(time.DateOnly)),
				URL: shared.InCompany("/inventory/lots", company), Title: "Lot segera kedaluwarsa / Lots expire soon", Body: list}))
		}
		if err == nil && len(people) > 0 { // otherwise again tomorrow
			err = queries.ToldAboutLots(ctx, ids)
			told += n
		}
		failures = append(failures, err)
	}
	return told, errors.Join(failures...)
}

// peopleWith lists the active users who hold a permission in a company now.
func peopleWith(ctx context.Context, pool *pgxpool.Pool, companyID int64, permission string) ([]int64, error) {
	rows, err := pool.Query(ctx, `SELECT DISTINCT u.id FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id=a.role_id JOIN permissions p ON p.id=rp.permission_id AND p.name=$2
		JOIN users u ON u.id=a.user_id AND u.is_active WHERE a.company_id=$1 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()) ORDER BY u.id`, companyID, permission)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}
