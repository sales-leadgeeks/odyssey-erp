package shared

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrSentTwice refuses a form that has been carried out: the same page was sent again.
var ErrSentTwice = errors.New("the form has been carried out already")

func init() {
	RegisterUserSafeMessage(ErrSentTwice, "Formulir ini sudah tercatat; yang kedua diabaikan. Untuk mencatat satu lagi, buka halamannya lagi. / This form has been recorded already, and the second one was ignored. To record another, open the page again.")
}

type onceKey struct{}

// OnceOnly is the context of a request that carries out an action once: with the mark of the page that it comes from
// (the field "once", view.TemplateData.Once), or the Idempotency-Key of a program. Most actions change the status of a
// document, which happens once. A transfer or a payment in parts has none, and when the answer is lost, somebody sends
// the form again. Only a handler whose whole request is one such action asks for it. The form has to be read before.
func OnceOnly(r *http.Request, action string) context.Context {
	mark := cmp.Or(r.PostForm.Get("once"), r.Header.Get("Idempotency-Key"))
	if mark == "" {
		return r.Context()
	}
	who, _ := IdentityFromContext(r.Context())
	sum := sha256.Sum256([]byte(action + "\n" + strconv.FormatInt(who.UserID, 10) + "\n" + mark))
	return context.WithValue(r.Context(), onceKey{}, "form:"+hex.EncodeToString(sum[:]))
}

// Once is the key of an action that happens once, empty for others.
func Once(ctx context.Context) string {
	key, _ := ctx.Value(onceKey{}).(string)
	return key
}

// PartOfOnce is for steps inside of an action that has asked FirstTime for itself.
func PartOfOnce(ctx context.Context) context.Context { return context.WithValue(ctx, onceKey{}, "") }

// FirstTime refuses, with ErrSentTwice, what the same page has done before. It belongs into the transaction that does
// it: a second request waits for the first, and may go on if that has failed. Actions without a key are all new.
func FirstTime(ctx context.Context, tx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}) error {
	key := Once(ctx)
	if key == "" {
		return nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO idempotency_keys(key,module) VALUES($1,'FORM') ON CONFLICT DO NOTHING`, key)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrSentTwice
	}
	return err
}
