package signin

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
)

// published are the passwords of the demonstration data. They stand in the documentation, so everybody knows them.
var published = []string{"admin123", "manager123", "accountant123", "password123"}

// Published says whether a password is one that everybody can read.
func Published(password string) bool { return slices.Contains(published, password) }

// PublishedText tells somebody who wants to use one.
const PublishedText = "Password ini tertulis di dokumentasi, jadi semua orang mengetahuinya; pilih yang lain / This password stands in the documentation, so everybody knows it; choose another"

// RefusePublished opens nothing with a published password any more, whoever still has one: earlier guides had operators load
// the demonstration data into production. The owner of such an account asks for a new password, and bootstrap-admin --force
// sets that of an administrator.
func (c *Checker) RefusePublished() *Checker {
	c.refusePublished = true
	return c
}

func (c *Checker) refuses(password string) bool {
	if !c.refusePublished || !Published(password) {
		return false
	}
	c.logger.Warn("an account still has a password of the demonstration data, which opens nothing in production", slog.String("remedy", "choose a new password, or switch the account off"))
	return true
}

// DemonstrationData refuses to load it where people work with real data: it brings accounts whose passwords everybody can read.
func DemonstrationData(environment string) error {
	switch strings.ToLower(strings.TrimSpace(environment)) {
	case "", "development", "test":
		return nil
	}
	return errors.New("the demonstration data is for development only, and APP_ENV is " + environment + ". A new installation begins with bootstrap-admin, see docs/DEPLOYMENT.md")
}
