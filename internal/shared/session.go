package shared

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// FlashMessage represents a one-time notification stored in session.
type FlashMessage struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// SessionManager orchestrates cookie based sessions backed by Redis.
type SessionManager struct {
	client     *redis.Client
	cookieName string
	ttl        time.Duration
	secure     bool
}

// Session holds per-request session data.
type Session struct {
	ID        string
	values    map[string]string
	userID    string
	flashes   []FlashMessage
	manager   *SessionManager
	isNew     bool
	dirty     bool
	destroyed bool

	replaces   string    // the id this session had before it was renewed
	signedInAt time.Time // when userID signed in
	epoch      int32     // users.session_epoch at that time
}

type sessionPayload struct {
	Values     map[string]string `json:"values"`
	UserID     string            `json:"user_id"`
	Flashes    []FlashMessage    `json:"flashes"`
	SignedInAt int64             `json:"signed_in_at,omitempty"`
	Epoch      int32             `json:"epoch,omitempty"`
}

// anonymousTTL is how long a visitor who has not signed in is remembered.
const anonymousTTL = 24 * time.Hour

// NewSessionManager constructs a SessionManager. Session ids are random and mean
// nothing outside Redis, so the secret is not used.
func NewSessionManager(client *redis.Client, cookieName string, _ string, ttl time.Duration, secure bool) *SessionManager {
	return &SessionManager{
		client:     client,
		cookieName: cookieName,
		ttl:        ttl,
		secure:     secure,
	}
}

// Attempts counts attempts in the store of the sessions.
func (sm *SessionManager) Attempts() *Attempts { return &Attempts{client: sm.client} }

// Load loads or creates a new session for request. An id that is not known gets
// a new one: nobody chooses the id of a session.
func (sm *SessionManager) Load(ctx context.Context, r *http.Request) (*Session, error) {
	cookie, err := r.Cookie(sm.cookieName)
	if err != nil {
		if errors.Is(err, http.ErrNoCookie) {
			return sm.newSession(), nil
		}
		return nil, err
	}

	payload, err := sm.client.Get(ctx, sm.redisKey(cookie.Value)).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return sm.newSession(), nil
		}
		return nil, err
	}

	var stored sessionPayload
	if err := json.Unmarshal(payload, &stored); err != nil {
		return nil, err
	}

	sess := sm.newSession()
	sess.ID = cookie.Value
	sess.values = stored.Values
	sess.userID = stored.UserID
	sess.flashes = stored.Flashes
	sess.epoch = stored.Epoch
	sess.isNew, sess.dirty = false, false
	if stored.SignedInAt > 0 {
		sess.signedInAt = time.Unix(stored.SignedInAt, 0)
	} else if sess.userID != "" {
		// Opened by an earlier release: its time starts now.
		sess.signedInAt, sess.dirty = time.Now(), true
	}
	if sess.userID != "" && time.Since(sess.signedInAt) >= sm.ttl {
		return sm.newSession(), nil
	}
	return sess, nil
}

// lifetime is how long the session may still be used.
func (sm *SessionManager) lifetime(sess *Session) time.Duration {
	if sess.userID == "" {
		return min(anonymousTTL, sm.ttl)
	}
	return max(time.Until(sess.signedInAt.Add(sm.ttl)), time.Second)
}

// Commit persists the session. The cookie is only sent with a new id: a request
// that began before the id was renewed must not bring the old one back.
func (sm *SessionManager) Commit(ctx context.Context, w http.ResponseWriter, r *http.Request, sess *Session) error {
	if sess == nil {
		return nil
	}

	if sess.destroyed {
		if err := sm.client.Del(ctx, sm.redisKey(sess.ID), sm.redisKey(sess.replaces)).Err(); err != nil {
			return err
		}
		sm.setCookie(w, "", time.Time{}, -1)
		return nil
	}

	if !sess.dirty && !sess.isNew {
		return nil
	}
	if sess.isNew && sess.replaces == "" && sess.userID == "" && len(sess.values) == 0 && len(sess.flashes) == 0 {
		// Nothing to remember. A page that was opened before the sign-in and still
		// brings the old id must not put an empty session in the place of the new one.
		return nil
	}
	data, err := json.Marshal(sessionPayload{Values: sess.values, UserID: sess.userID, Flashes: sess.flashes, SignedInAt: signedInUnix(sess), Epoch: sess.epoch})
	if err != nil {
		return err
	}
	lifetime := sm.lifetime(sess)
	if !sess.isNew {
		// Only while it exists: a request that ends after the sign-out does not
		// open the session again.
		if err := sm.client.SetXX(ctx, sm.redisKey(sess.ID), data, lifetime).Err(); err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		sess.dirty = false
		return nil
	}
	if err := sm.client.Set(ctx, sm.redisKey(sess.ID), data, lifetime).Err(); err != nil {
		return err
	}
	if sess.replaces != "" {
		if err := sm.client.Del(ctx, sm.redisKey(sess.replaces)).Err(); err != nil {
			return err
		}
	}
	sess.isNew, sess.dirty, sess.replaces = false, false, ""
	sm.setCookie(w, sess.ID, time.Now().Add(lifetime), 0)
	return nil
}

func signedInUnix(sess *Session) int64 {
	if sess.signedInAt.IsZero() {
		return 0
	}
	return sess.signedInAt.Unix()
}

func (sm *SessionManager) setCookie(w http.ResponseWriter, value string, expires time.Time, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sm.cookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Expires:  expires,
		HttpOnly: true,
		Secure:   sm.secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// Destroy marks the session for deletion.
func (sm *SessionManager) Destroy(sess *Session) {
	if sess == nil {
		return
	}
	sess.destroyed = true
}

// TTL exposes the configured session lifetime.
func (sm *SessionManager) TTL() time.Duration {
	return sm.ttl
}

// CookieName returns the cookie identifier used for sessions.
func (sm *SessionManager) CookieName() string {
	return sm.cookieName
}

// Session helpers

// Set stores a key-value pair.
func (s *Session) Set(key, value string) {
	if s.values == nil {
		s.values = make(map[string]string)
	}
	s.values[key] = value
	s.dirty = true
}

// Get retrieves a value.
func (s *Session) Get(key string) string {
	if s.values == nil {
		return ""
	}
	return s.values[key]
}

// Delete removes a value.
func (s *Session) Delete(key string) {
	if s.values == nil {
		return
	}
	delete(s.values, key)
	s.dirty = true
}

// SetUser associates the session with a user ID. Signing in is SignIn.
func (s *Session) SetUser(id string) {
	s.userID = id
	if s.signedInAt.IsZero() {
		s.signedInAt = time.Now()
	}
	s.dirty = true
}

// SignIn makes this the session of a user whose session epoch is epoch. It gets a
// new id and keeps nothing of the visitor before but messages.
func (s *Session) SignIn(userID int64, epoch int32) {
	s.Renew()
	s.values = make(map[string]string)
	s.userID, s.epoch, s.signedInAt = strconv.FormatInt(userID, 10), epoch, time.Now()
}

// Renew gives the session a new id; the old one stops working.
func (s *Session) Renew() {
	if !s.isNew && s.replaces == "" {
		s.replaces = s.ID
	}
	s.ID, s.isNew, s.dirty = s.manager.generateSessionID(), true, true
}

// Epoch is the session epoch of the user at the time of signing in. It ends when
// the account has another one.
func (s *Session) Epoch() int32 { return s.epoch }

// SetEpoch keeps this session when the others of the user end.
func (s *Session) SetEpoch(epoch int32) {
	s.epoch = epoch
	s.dirty = true
}

// User returns the current user ID.
func (s *Session) User() string {
	return s.userID
}

// AddFlash queues a flash message.
func (s *Session) AddFlash(msg FlashMessage) {
	s.flashes = append(s.flashes, msg)
	s.dirty = true
}

// PopFlash retrieves and clears the oldest flash message.
func (s *Session) PopFlash() *FlashMessage {
	if len(s.flashes) == 0 {
		if value := s.Get("flash"); value != "" {
			s.Delete("flash")
		}
		return nil
	}
	msg := s.flashes[0]
	s.flashes = s.flashes[1:]
	s.dirty = true
	return &msg
}

func (sm *SessionManager) newSession() *Session {
	return &Session{
		ID:      sm.generateSessionID(),
		values:  make(map[string]string),
		manager: sm,
		isNew:   true,
	}
}

func (sm *SessionManager) redisKey(id string) string {
	return "session:" + id
}

func (sm *SessionManager) generateSessionID() string { return rand.Text() }
