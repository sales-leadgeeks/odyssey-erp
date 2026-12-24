package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestAnOldPictureIsReplaced: the page has another secret then, and says so instead
// of calling the code wrong.
func TestAnOldPictureIsReplaced(t *testing.T) {
	sess, err := shared.NewSessionManager(nil, "s", "", time.Hour, false).Load(context.Background(), httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	user := &User{ID: 1, Email: "user@example.com"}
	secret := func(age time.Duration, wantFresh bool) string {
		t.Helper()
		if age > 0 {
			sess.Set("mfa_setup_since", strconv.FormatInt(time.Now().Add(-age).Unix(), 10))
		}
		key, fresh, err := (&Handler{}).newKey(sess, user)
		if err != nil || fresh != wantFresh {
			t.Fatalf("after %s: fresh = %v, err = %v", age, fresh, err)
		}
		return key.Secret()
	}
	first := secret(0, true)
	if again := secret(29*time.Minute, false); again != first {
		t.Fatal("the picture changed while somebody installs the application")
	}
	if later := secret(31*time.Minute, true); later == first {
		t.Fatal("the old secret is still offered")
	}
}
