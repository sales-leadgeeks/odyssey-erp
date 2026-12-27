// Package signin checks the passwords and second-step codes of users, for the
// sign-in form and for whatever asks for them again.
package signin

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const (
	attemptWindow      = 15 * time.Minute
	passwordAttempts   = 10 // wrong passwords for an account from one network
	codeAttempts       = 10 // wrong codes for an account; the password was right
	networkAttempts    = 20 // failed sign-ins from one network in a minute
	guessedFromAfar    = 50 // wrong passwords for an account in an hour, for the log
	codePeriod         = 30 // seconds
	recoveryCodes      = 10
	sealed             = "v1:"
	recoveryCodeLength = 16
)

var (
	ErrWrongPassword   = errors.New("signin: wrong password")
	ErrTooManyAttempts = errors.New("signin: too many attempts")
	// ErrNetworkBusy means that others in the same network have failed often.
	ErrNetworkBusy = errors.New("signin: too many attempts from one network")
	ErrWrongCode   = errors.New("signin: wrong code")
	ErrCodeUsed    = errors.New("signin: code has been used")
	// ErrUnavailable means that the second step cannot be checked or switched on
	// because APP_MASTER_KEY is missing or is another one.
	ErrUnavailable = errors.New("signin: second step is not available")
)

func init() {
	for err, message := range map[error]string{
		ErrWrongPassword:   "Password tidak tepat / The password is not right",
		ErrTooManyAttempts: "Terlalu banyak percobaan. Coba lagi dalam 15 menit / Too many attempts. Try again in 15 minutes",
		ErrNetworkBusy:     "Terlalu banyak percobaan dari jaringan Anda. Coba lagi dalam satu menit / Too many attempts from your network. Try again in a minute",
		ErrWrongCode:       "Kode tidak tepat / The code is not right",
		ErrCodeUsed:        "Kode ini sudah dipakai; tunggu kode berikutnya / This code has been used; wait for the next one",
		ErrUnavailable:     "Verifikasi dua langkah tidak dapat diperiksa sekarang; hubungi administrator server / The second step cannot be checked now; contact the administrator of the server",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Checker checks passwords and codes.
type Checker struct {
	attempts *shared.Attempts
	vault    *shared.Vault
	logger   *slog.Logger
	now      func() time.Time

	refusePublished bool
}

// NewChecker returns a checker. Without a vault, secrets that are encrypted
// cannot be read and no second step can be switched on.
func NewChecker(attempts *shared.Attempts, vault *shared.Vault, logger *slog.Logger) *Checker {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Checker{attempts: attempts, vault: vault, logger: logger, now: time.Now}
}

// nobodysHash takes as long to compare as a real one.
var nobodysHash = func() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte(rand.Text()), bcrypt.DefaultCost)
	if err != nil {
		panic(err)
	}
	return hash
}()

// SignIn checks the password of somebody who is not signed in. An account that
// does not exist has no hash, takes as long, and gets the same answers. Only
// failures count against the network, and what is still being checked, so the limit
// leaves room for an office that signs in together.
func (c *Checker) SignIn(ctx context.Context, email, network, hash, password string) error {
	place := "network:" + network
	n, err := c.attempts.Add(ctx, place, time.Minute)
	if err != nil {
		return err
	}
	if n > networkAttempts {
		return ErrNetworkBusy
	}
	if err := c.Password(ctx, strings.ToLower(strings.TrimSpace(email))+"|"+network, hash, password); err != nil {
		if errors.Is(err, ErrWrongPassword) {
			c.watch(ctx, email)
		}
		return err
	}
	return c.attempts.TakeBack(ctx, place)
}

// watch tells the log of an account that many networks guess at. Refusing it
// everywhere would let anybody lock its owner out.
func (c *Checker) watch(ctx context.Context, email string) {
	account := shared.Digest(strings.ToLower(strings.TrimSpace(email)))
	if n, err := c.attempts.Add(ctx, "afar:"+account, time.Hour); err == nil && n == guessedFromAfar {
		c.logger.WarnContext(ctx, "many wrong passwords for one account within an hour", slog.String("account_digest", account))
	}
}

// Password checks a password. who is counted: the account together with where
// the attempt comes from, or a signed-in user.
func (c *Checker) Password(ctx context.Context, who, hash, password string) error {
	key := "password:" + shared.Digest(who)
	n, err := c.attempts.Add(ctx, key, attemptWindow)
	if err != nil {
		return err
	}
	if n > passwordAttempts {
		return ErrTooManyAttempts
	}
	known := hash != ""
	if !known {
		hash = string(nobodysHash)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil || !known || c.refuses(password) {
		return ErrWrongPassword
	}
	return c.attempts.Forget(ctx, key)
}

// Own checks the password of a signed-in user again. The account stays locked for the
// transaction: whoever changes something with an old password must not undo a new one
// that is being set at the same moment.
func (c *Checker) Own(ctx context.Context, tx pgx.Tx, userID int64, password string) error {
	var hash string
	if err := tx.QueryRow(ctx, `SELECT password_hash FROM users WHERE id=$1 AND is_active FOR NO KEY UPDATE`, userID).Scan(&hash); err != nil {
		return err
	}
	return c.Password(ctx, fmt.Sprintf("user:%d", userID), hash, password)
}

// secondStepCode is what an authenticator shows; no password is that short.
var secondStepCode = regexp.MustCompile(`^[0-9]{6}$`)

// Prove checks that a signed-in user is present, by their password or a code of the
// second step, and returns which it was. A recovery code replaces a lost phone and
// proves nothing.
func (c *Checker) Prove(ctx context.Context, tx pgx.Tx, userID int64, credential string) (method string, err error) {
	credential = strings.TrimSpace(credential)
	if userID <= 0 || credential == "" {
		return "", ErrWrongPassword
	}
	if secondStepCode.MatchString(credential) {
		return c.Code(ctx, tx, userID, credential, false)
	}
	if err := c.Own(ctx, tx, userID, credential); errors.Is(err, pgx.ErrNoRows) {
		return "", ErrWrongPassword
	} else if err != nil {
		return "", err
	}
	return MethodPassword, nil
}

// AuditEntity marks the audit rows about signing in and the protection of an
// account.
const AuditEntity = "account_security"

// Methods of proving who somebody is.
const (
	MethodTOTP     = "TOTP"
	MethodRecovery = "RECOVERY_CODE"
	MethodPassword = "PASSWORD"
)

// Code checks a code of the second step and uses it up. Each works once, however
// many requests bring it.
func (c *Checker) Code(ctx context.Context, tx pgx.Tx, userID int64, code string, recoveryToo bool) (string, error) {
	key := fmt.Sprintf("code:%d", userID)
	n, err := c.attempts.Add(ctx, key, attemptWindow)
	if err != nil {
		return "", err
	}
	if n > codeAttempts {
		return "", ErrTooManyAttempts
	}
	var secret string
	var last int64
	err = tx.QueryRow(ctx, `SELECT COALESCE(totp_secret,''),totp_last_step FROM users WHERE id=$1 AND is_active AND mfa_enabled FOR NO KEY UPDATE`, userID).Scan(&secret, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrWrongCode
	}
	if err != nil {
		return "", err
	}
	code = strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(code))
	if recoveryToo && len(code) == recoveryCodeLength {
		used, err := tx.Exec(ctx, `UPDATE user_recovery_codes SET used_at=NOW() WHERE user_id=$1 AND code_hash=$2 AND used_at IS NULL`, userID, shared.Digest(code))
		if err != nil {
			return "", err
		}
		if used.RowsAffected() != 1 {
			return "", ErrWrongCode
		}
		return MethodRecovery, c.attempts.Forget(ctx, key)
	}
	plain, err := c.open(ctx, userID, secret)
	if err != nil {
		_ = c.attempts.TakeBack(ctx, key) // not the fault of the user
		return "", err
	}
	step, ok := c.match(plain, code)
	if !ok {
		return "", ErrWrongCode
	}
	if step <= last {
		return "", ErrCodeUsed
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET totp_last_step=$2 WHERE id=$1`, userID, step); err != nil {
		return "", err
	}
	return MethodTOTP, c.attempts.Forget(ctx, key)
}

// open reads a stored secret. One without the prefix was stored by an earlier
// release as it is.
func (c *Checker) open(ctx context.Context, userID int64, stored string) (string, error) {
	cipher, isSealed := strings.CutPrefix(stored, sealed)
	if !isSealed {
		return stored, nil
	}
	if c.vault != nil {
		plain, err := c.vault.DecryptSecure(cipher)
		if err == nil {
			return plain, nil
		}
	}
	c.logger.ErrorContext(ctx, "cannot read the second step of an account: APP_MASTER_KEY is missing or is not the one it was stored with", slog.Int64("user_id", userID))
	return "", ErrUnavailable
}

// match returns the time step a code belongs to: the current one, or one before
// or after for clocks that differ.
func (c *Checker) match(secret, code string) (int64, bool) {
	if secret == "" || len(code) != 6 {
		return 0, false
	}
	current := c.now().Unix() / codePeriod
	for _, step := range []int64{current, current - 1, current + 1} {
		want, err := totp.GenerateCode(secret, time.Unix(step*codePeriod, 0))
		if err == nil && hmac.Equal([]byte(want), []byte(code)) {
			return step, true
		}
	}
	return 0, false
}

// Enable switches the second step on with a secret that the user has proven to
// hold, and returns new recovery codes and the new session epoch.
func (c *Checker) Enable(ctx context.Context, tx pgx.Tx, userID int64, secret, code string) ([]string, int32, error) {
	if c.vault == nil {
		return nil, 0, ErrUnavailable
	}
	step, ok := c.match(secret, strings.ReplaceAll(code, " ", ""))
	if !ok {
		return nil, 0, ErrWrongCode
	}
	cipher, err := c.vault.EncryptSecure(secret)
	if err != nil {
		return nil, 0, err
	}
	var epoch int32
	if err := tx.QueryRow(ctx, `UPDATE users SET mfa_enabled=TRUE,totp_secret=$2,totp_last_step=$3,session_epoch=session_epoch+1,updated_at=NOW() WHERE id=$1 AND NOT mfa_enabled RETURNING session_epoch`, userID, sealed+cipher, step).Scan(&epoch); err != nil {
		return nil, 0, err
	}
	codes, err := c.Recovery(ctx, tx, userID)
	return codes, epoch, err
}

// Disable switches the second step off and ends the other sessions of the user.
func Disable(ctx context.Context, tx pgx.Tx, userID int64) (int32, error) {
	var epoch int32
	if err := tx.QueryRow(ctx, `UPDATE users SET mfa_enabled=FALSE,totp_secret=NULL,totp_last_step=0,session_epoch=session_epoch+1,updated_at=NOW() WHERE id=$1 RETURNING session_epoch`, userID).Scan(&epoch); err != nil {
		return 0, err
	}
	_, err := tx.Exec(ctx, `DELETE FROM user_recovery_codes WHERE user_id=$1`, userID)
	return epoch, err
}

// Reset switches the second step of an account off for somebody who has lost it.
func Reset(ctx context.Context, tx pgx.Tx, email string) error {
	var userID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE email=LOWER(BTRIM($1))`, email).Scan(&userID); err != nil {
		return err
	}
	if _, err := Disable(ctx, tx, userID); err != nil {
		return err
	}
	// The operator has no account here; the row stands with the account.
	return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: userID, Action: "second_step.reset_by_operator", Entity: AuditEntity, EntityID: strconv.FormatInt(userID, 10), Meta: map[string]any{}})
}

// Seal encrypts the secrets that an earlier release stored as they are.
func Seal(ctx context.Context, tx pgx.Tx, vault *shared.Vault) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id,totp_secret FROM users WHERE totp_secret<>'' AND totp_secret NOT LIKE $1 ORDER BY id FOR NO KEY UPDATE`, sealed+"%")
	if err != nil {
		return 0, err
	}
	type account struct {
		ID     int64
		Secret string
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[account])
	if err != nil {
		return 0, err
	}
	for _, a := range accounts {
		cipher, err := vault.EncryptSecure(a.Secret)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET totp_secret=$2 WHERE id=$1`, a.ID, sealed+cipher); err != nil {
			return 0, err
		}
	}
	return len(accounts), nil
}

// Recovery replaces the recovery codes of a user. They are shown once and stored
// as hashes; 80 random bits need no slow one.
func (c *Checker) Recovery(ctx context.Context, tx pgx.Tx, userID int64) ([]string, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM user_recovery_codes WHERE user_id=$1`, userID); err != nil {
		return nil, err
	}
	codes := make([]string, recoveryCodes)
	for i := range codes {
		code := rand.Text()[:recoveryCodeLength]
		if _, err := tx.Exec(ctx, `INSERT INTO user_recovery_codes(user_id,code_hash) VALUES($1,$2)`, userID, shared.Digest(code)); err != nil {
			return nil, err
		}
		codes[i] = code[:4] + "-" + code[4:8] + "-" + code[8:12] + "-" + code[12:]
	}
	return codes, nil
}
