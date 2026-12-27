package signin

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// TestPublishedPasswords: what stands in the documentation opens an account of the demonstration data, and none in production.
func TestPublishedPasswords(t *testing.T) {
	for _, password := range published {
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		if err := newChecker(t).Password(t.Context(), "somebody", string(hash), password); err != nil {
			t.Errorf("%s in development: %v", password, err)
		}
		if err := newChecker(t).RefusePublished().Password(t.Context(), "somebody", string(hash), password); !errors.Is(err, ErrWrongPassword) {
			t.Errorf("%s in production: %v", password, err)
		}
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte("a password of my own"), bcrypt.MinCost)
	if err := newChecker(t).RefusePublished().Password(t.Context(), "somebody", string(hash), "a password of my own"); err != nil {
		t.Error(err)
	}
}

// TestPublishedPasswordsAreAll compares the list with the programs that make accounts.
func TestPublishedPasswordsAreAll(t *testing.T) {
	for file, from := range map[string]string{"../../scripts/seed/main.go": "@odyssey.local\", \"", "../../scripts/seed/realistic/phase01_foundation.go": "GenerateFromPassword([]byte(\""} {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(string(text), from)
		if len(parts) < 2 {
			t.Errorf("%s makes no accounts any more", file)
		}
		for _, part := range parts[1:] {
			if password, _, _ := strings.Cut(part, "\""); !Published(password) {
				t.Errorf("%s: the password %q is missing in the list", file, password)
			}
		}
	}
}

// companies is a database that has some of its own, or none.
type companies bool

func (c companies) QueryRow(context.Context, string, ...any) pgx.Row { return c }
func (c companies) Scan(to ...any) error                             { *to[0].(*bool) = bool(c); return nil }

func TestDemonstrationData(t *testing.T) {
	for environment, fine := range map[string]bool{"": true, "development": true, "test": true, "production": false, "Production ": false, "staging": false, "finance-sandbox": false, "prod": false} {
		if err := DemonstrationData(t.Context(), companies(false), environment); (err == nil) != fine {
			t.Errorf("%q: %v", environment, err)
		}
	}
	if err := DemonstrationData(t.Context(), companies(true), "development"); err == nil {
		t.Error("somebody's own database takes the demonstration data")
	}
	for environment, work := range map[string]bool{"": true, "development": true, "test": true, "staging": true, "production": false, "Production": false, "prod": false, "finance-sandbox": false} {
		if PublishedPasswordsWork(environment) != work {
			t.Errorf("PublishedPasswordsWork(%q) = %v", environment, !work)
		}
	}
}

func newChecker(t *testing.T) *Checker {
	c, _ := newTestChecker(t)
	return c
}
