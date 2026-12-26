package shared

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrSentTwice refuses a form that has been carried out: the same page was sent again.
var ErrSentTwice = errors.New("the form has been carried out already")

func init() {
	RegisterUserSafeMessage(ErrSentTwice, "Formulir ini sudah tercatat; yang kedua diabaikan. Untuk mencatat satu lagi, buka halamannya lagi. / This form has been recorded already, and the second one was ignored. To record another, open the page again.")
}

type onceKey struct{}

// Once is the key of a request, empty when it has none.
func Once(ctx context.Context) string {
	key, _ := ctx.Value(onceKey{}).(string)
	return key
}

// WithOnce names the page that a request comes from, or the Idempotency-Key of a program. Most actions change the
// status of a document, which happens once. A transfer or a payment in parts has none, and when the answer is lost,
// somebody sends the form again.
func WithOnce(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, onceKey{}, key)
}

// FirstTime refuses, with ErrSentTwice, what the same page has done before. It belongs into the transaction that does
// it: a second request waits for the first, and may go on if that has failed. Requests without a key are all new.
func FirstTime(ctx context.Context, tx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}) error {
	key := Once(ctx)
	if key == "" {
		return nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO idempotency_keys(key,module) VALUES($1,'FORM') ON CONFLICT DO NOTHING`, "form:"+key)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrSentTwice
	}
	return err
}
