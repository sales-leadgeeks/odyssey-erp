package shared

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestRegisterUserSafeMessage(t *testing.T) {
	sentinel := errors.New("test: registered sentinel")
	RegisterUserSafeMessage(sentinel, "Registered message.")

	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "registered sentinel", err: sentinel, want: "Registered message."},
		{name: "wrapped registered sentinel", err: fmt.Errorf("repo: %w", sentinel), want: "Registered message."},
		{name: "built-in sentinel", err: ErrNotFound, want: "The requested item was not found."},
		{name: "unknown error", err: errors.New("pq: boom"), want: "An unexpected error occurred. Please try again."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := UserSafeMessage(tc.err); got != tc.want {
				t.Fatalf("UserSafeMessage=%q want %q", got, tc.want)
			}
		})
	}
}

func TestACodeThatIsTakenSaysSo(t *testing.T) {
	taken := fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505", ConstraintName: "suppliers_code_key", Message: "duplicate key value violates unique constraint \"suppliers_code_key\""})
	if got := UserSafeMessage(taken); !strings.Contains(got, "already used") || strings.Contains(got, "suppliers") {
		t.Fatalf("UserSafeMessage() = %q", got)
	}
	for _, other := range []*pgconn.PgError{{Code: "23503", ConstraintName: "x_code_key"}, {Code: "23505", ConstraintName: "payroll_payments_one"}} {
		if got := UserSafeMessage(other); strings.Contains(got, "already used") {
			t.Fatalf("UserSafeMessage(%v) = %q", other, got)
		}
	}
}
