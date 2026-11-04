package app

import (
	"context"
	"errors"
	"testing"
)

func TestSystemUserCheckerCheck(t *testing.T) {
	dbErr := errors.New("connection refused")
	users := map[int64]bool{42: true, 43: false}
	var queried []int64
	checker := SystemUserChecker{active: func(_ context.Context, id int64) (bool, bool, error) {
		queried = append(queried, id)
		if id == 44 {
			return false, false, dbErr
		}
		active, found := users[id]
		return found, active, nil
	}}

	tests := []struct {
		name    string
		userID  int64
		wantErr error
	}{
		{name: "active user", userID: 42},
		{name: "unset", userID: 0, wantErr: ErrSystemUserNotConfigured},
		{name: "negative", userID: -1, wantErr: ErrSystemUserNotConfigured},
		{name: "inactive user", userID: 43, wantErr: ErrSystemUserInvalid},
		{name: "missing user", userID: 99, wantErr: ErrSystemUserInvalid},
		{name: "database error", userID: 44, wantErr: dbErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checker.Check(context.Background(), tc.userID)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Check(%d) = %v, want nil", tc.userID, err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Check(%d) = %v, want %v", tc.userID, err, tc.wantErr)
			}
		})
	}
	for _, id := range queried {
		if id <= 0 {
			t.Fatalf("an unset user id must not reach the database, queried %v", queried)
		}
	}
}

func TestSystemUserCheckerUserIsActive(t *testing.T) {
	dbErr := errors.New("connection refused")
	users := map[int64]bool{42: true, 43: false}
	checker := SystemUserChecker{active: func(_ context.Context, id int64) (bool, bool, error) {
		if id == 44 {
			return false, false, dbErr
		}
		active, found := users[id]
		return found, active, nil
	}}
	tests := []struct {
		name    string
		userID  int64
		want    bool
		wantErr error
	}{
		{name: "active user", userID: 42, want: true},
		{name: "inactive user", userID: 43},
		{name: "missing user", userID: 99},
		{name: "database error", userID: 44, wantErr: dbErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := checker.UserIsActive(context.Background(), tc.userID)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("UserIsActive(%d) err = %v, want %v", tc.userID, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("UserIsActive(%d) = %v, %v; want %v, nil", tc.userID, got, err, tc.want)
			}
		})
	}
}
