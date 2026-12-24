package shared

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestFlashPersistsAcrossRedirectAndClearsAfterRead(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close redis client: %v", err)
		}
	})

	manager := NewSessionManager(client, "odyssey_session", "test-secret", time.Hour, false)
	ctx := context.Background()
	request := httptest.NewRequest(http.MethodPost, "/settings", nil)
	session, err := manager.Load(ctx, request)
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	session.AddFlash(FlashMessage{Kind: "success", Message: "Pengaturan berhasil disimpan"})
	response := httptest.NewRecorder()
	if err := manager.Commit(ctx, response, request, session); err != nil {
		t.Fatalf("commit redirect session: %v", err)
	}

	nextRequest := httptest.NewRequest(http.MethodGet, "/settings", nil)
	nextRequest.AddCookie(response.Result().Cookies()[0])
	nextSession, err := manager.Load(ctx, nextRequest)
	if err != nil {
		t.Fatalf("load redirected session: %v", err)
	}
	flash := nextSession.PopFlash()
	if flash == nil || flash.Message != "Pengaturan berhasil disimpan" {
		t.Fatalf("expected flash after redirect, got %#v", flash)
	}

	readResponse := httptest.NewRecorder()
	if err := manager.Commit(ctx, readResponse, nextRequest, nextSession); err != nil {
		t.Fatalf("commit read session: %v", err)
	}
	finalRequest := httptest.NewRequest(http.MethodGet, "/settings", nil)
	if cookies := readResponse.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("the session keeps its id, so the browser keeps its cookie, got %v", cookies)
	}
	finalRequest.AddCookie(response.Result().Cookies()[0])
	finalSession, err := manager.Load(ctx, finalRequest)
	if err != nil {
		t.Fatalf("load final session: %v", err)
	}
	if flash := finalSession.PopFlash(); flash != nil {
		t.Fatalf("expected flash to be cleared after read, got %#v", flash)
	}
}

// open is a browser that keeps its cookie, and commit ends one request of it.
func sessionBrowser(t *testing.T, ttl time.Duration) (*miniredis.Miniredis, *SessionManager, func(cookie string) *Session, func(*Session) string) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	manager := NewSessionManager(client, "s", "", ttl, true)
	open := func(cookie string) *Session {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: "s", Value: cookie})
		}
		sess, err := manager.Load(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}
	commit := func(sess *Session) string {
		w := httptest.NewRecorder()
		if err := manager.Commit(context.Background(), w, httptest.NewRequest(http.MethodGet, "/", nil), sess); err != nil {
			t.Fatal(err)
		}
		cookies := w.Result().Cookies()
		if len(cookies) == 0 {
			return "none"
		}
		if !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
			t.Fatalf("cookie = %+v", cookies[0])
		}
		return cookies[0].Value
	}
	return mr, manager, open, commit
}

func TestNobodyChoosesTheIDOfASession(t *testing.T) {
	_, _, open, commit := sessionBrowser(t, time.Hour)
	chosen := "0123456789"
	sess := open(chosen)
	if sess.ID == chosen {
		t.Fatal("an unknown id was taken over")
	}
	visitor := commit(sess)
	sess = open(visitor)
	sess.Set("csrf_token", "of the visitor")
	sess.AddFlash(FlashMessage{Message: "hello"})
	sess.SignIn(7, 3)
	user := commit(sess)
	if user == visitor || user == "none" {
		t.Fatalf("signing in kept the id: %q", user)
	}
	if old := open(visitor); old.User() != "" || old.ID == visitor {
		t.Fatal("the id of the visitor still works")
	}
	sess = open(user)
	if sess.User() != "7" || sess.Epoch() != 3 || sess.Get("csrf_token") != "" || sess.PopFlash().Message != "hello" {
		t.Fatalf("session after signing in: %+v", sess)
	}
}

func TestASessionThatEndedStaysEnded(t *testing.T) {
	_, manager, open, commit := sessionBrowser(t, time.Hour)
	sess := open("")
	sess.SignIn(7, 0)
	id := commit(sess)

	// Another request of the same browser is still under way.
	slow := open(id)
	out := open(id)
	manager.Destroy(out)
	if commit(out) != "" {
		t.Fatal("signing out has to clear the cookie")
	}
	slow.Set("company_id", "1")
	if cookie := commit(slow); cookie != "none" {
		t.Fatalf("a request that ended late sent the cookie %q", cookie)
	}
	if open(id).User() != "" {
		t.Fatal("a request that ended late signed the user in again")
	}

	// The same with an id that was replaced.
	sess = open("")
	sess.SignIn(7, 0)
	id = commit(sess)
	slow, renewed := open(id), open(id)
	renewed.Renew()
	next := commit(renewed)
	slow.Set("company_id", "1")
	if cookie := commit(slow); cookie != "none" {
		t.Fatalf("a request that ended late put the cookie back to %q", cookie)
	}
	if open(id).User() != "" || open(next).User() != "7" {
		t.Fatal("the renewed session has to go on, and only that")
	}
	if cookie := commit(open(next)); cookie != "none" {
		t.Fatal("an unchanged session sends no cookie")
	}
}

func TestASessionEndsHoweverOftenItIsUsed(t *testing.T) {
	mr, _, open, commit := sessionBrowser(t, time.Hour)
	sess := open("")
	sess.SignIn(7, 0)
	sess.signedInAt = time.Now().Add(-50 * time.Minute)
	id := commit(sess)
	sess = open(id)
	sess.Set("company_id", "1")
	commit(sess)
	if left := mr.TTL("session:" + id); left > 10*time.Minute || left < 9*time.Minute {
		t.Fatalf("using a session gave it another %v", left)
	}
	mr.FastForward(11 * time.Minute)
	if open(id).User() != "" {
		t.Fatal("the session outlived its time")
	}

	// One that an earlier release wrote goes on, and has its time from now.
	if err := mr.Set("session:old", `{"values":{"company_id":"2"},"user_id":"7"}`); err != nil {
		t.Fatal(err)
	}
	sess = open("old")
	if sess.User() != "7" || sess.Get("company_id") != "2" || sess.Epoch() != 0 {
		t.Fatalf("session of the earlier release: %+v", sess)
	}
	commit(sess)
	if left := mr.TTL("session:old"); left > time.Hour || left < 59*time.Minute {
		t.Fatalf("time left = %v", left)
	}
}
