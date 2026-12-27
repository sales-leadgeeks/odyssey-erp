package jobs

import (
	"context"
	"errors"
	"log/slog"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TaskOldRows removes what the program has kept for itself and needs no more.
const TaskOldRows = "maintenance:old_rows"

const oldRowsAtOnce = 10_000 // so that nobody waits for a table that has not been tidied for years

// oldRows are the rows that go, for all companies alike.
var oldRows = []struct{ what, statement string }{
	// Nobody sends a page again that has been open for a month. The keys of documents and of the news for the ledger
	// (every other module) are the reason why those happen once, however late they come again: they stay.
	{"keys of forms", `DELETE FROM idempotency_keys WHERE key IN (SELECT key FROM idempotency_keys WHERE module='FORM' AND created_at<NOW()-INTERVAL '30 days' LIMIT $1)`},
	// A file with master data that nobody has taken over by the next day, see internal/masterdata/imports.
	{"files that nobody took over", `DELETE FROM data_imports WHERE id IN (SELECT id FROM data_imports WHERE taken_at IS NULL AND uploaded_at<NOW()-INTERVAL '1 day' LIMIT $1)`},
	// What a provider wrote names customers, and what it means was taken over when it came. The row stays, since it says
	// that this news was there already. One that was not understood waits for somebody with all that it says.
	{"notices of providers", `UPDATE connector_inbox_events SET raw_payload='{}' WHERE id IN (SELECT id FROM connector_inbox_events WHERE processed AND processed_at<NOW()-INTERVAL '90 days' AND raw_payload<>'{}' LIMIT $1)`},
	{"events of providers", `UPDATE connector_canonical_events SET payload='{}' WHERE id IN (SELECT id FROM connector_canonical_events WHERE created_at<NOW()-INTERVAL '90 days' AND payload<>'{}' LIMIT $1)`},
}

// HandleOldRows runs once a night. What an attempt has removed stays removed when it fails later.
func HandleOldRows(logger *slog.Logger, pool *pgxpool.Pool) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		var failed error
		for _, rows := range oldRows {
			removed := int64(0)
			for {
				tag, err := pool.Exec(ctx, rows.statement, oldRowsAtOnce)
				removed += tag.RowsAffected()
				if err != nil || tag.RowsAffected() < oldRowsAtOnce {
					failed = errors.Join(failed, err)
					break
				}
			}
			if removed > 0 {
				logger.Info("old rows removed", slog.String("what", rows.what), slog.Int64("rows", removed))
			}
		}
		return failed
	}
}
