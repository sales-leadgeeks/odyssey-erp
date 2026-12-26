package shared

import (
	"context"
	"errors"
)

// ErrChangedMeanwhile refuses to save a page that shows a record as it was before somebody else changed it.
var ErrChangedMeanwhile = errors.New("the record has been changed since the page was opened")

func init() {
	RegisterUserSafeMessage(ErrChangedMeanwhile, "Data ini sudah diubah sejak halaman dibuka. Buka lagi halamannya untuk melihat keadaannya sekarang, lalu ulangi perubahan Anda di sana. / This has been changed since you opened the page. Open the page again to see how it is now, then make your change there.")
}

type staleKey struct{}

// WithStalePage marks a request to save a page that no longer shows the record as it is.
func WithStalePage(ctx context.Context) context.Context {
	return context.WithValue(ctx, staleKey{}, true)
}

// StillAsSeen says whether the record is still as on the page that this request saves; ErrChangedMeanwhile if not.
// The router finds out (editPages in internal/app), and whatever saves the record asks here.
func StillAsSeen(ctx context.Context) error {
	if stale, _ := ctx.Value(staleKey{}).(bool); stale {
		return ErrChangedMeanwhile
	}
	return nil
}
