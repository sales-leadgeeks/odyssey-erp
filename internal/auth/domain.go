package auth

import "time"

// User represents an authenticated user account.
type User struct {
	ID           int64
	Email        string
	PasswordHash string
	IsActive     bool
	MFAEnabled   bool
	// SessionEpoch changes when every session of the user has to end.
	SessionEpoch int32
	CreatedAt    time.Time
	UpdatedAt    time.Time
}
