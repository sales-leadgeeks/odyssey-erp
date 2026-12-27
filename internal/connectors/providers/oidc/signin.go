package oidc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
)

// discoveryTime is how long the addresses and keys of a provider are used without asking for them again. A key that is
// not known is asked for at once.
const discoveryTime = time.Hour

// afterFailure is how long nobody asks again a provider that did not answer.
const afterFailure = 30 * time.Second

type known struct {
	provider *oidc.Provider
	err      error
	until    time.Time
}

// Attempt is what one sign-in is bound to. The provider gives it back, or proof of it.
type Attempt struct {
	Redirect, State, Nonce, Verifier string
	Issuer                           string // as the provider names itself on the way back, if it does
}

// Identity is what the provider says about a person. Subject never changes; the email is shown and decides nothing.
type Identity struct {
	Issuer, Subject, Email string
	Session                string // what the provider calls this session, if it does
}

func (a *Adapter) discovered(ctx context.Context, creds Credentials) (*oidc.Provider, error) {
	if found, ok := a.providers.Load(creds.Issuer); ok && time.Now().Before(found.(known).until) {
		return found.(known).provider, found.(known).err
	}
	provider, err := a.provider(ctx, creds)
	if err == nil {
		err = a.overHTTPS(provider)
	}
	if err != nil {
		err = fmt.Errorf("oidc: provider discovery failed: %w", err)
		if ctx.Err() == nil {
			// Not in the place of what somebody else has found out meanwhile.
			failure := known{nil, err, time.Now().Add(afterFailure)}
			if other, there := a.providers.LoadOrStore(creds.Issuer, failure); there && (other.(known).err != nil || time.Now().After(other.(known).until)) {
				a.providers.CompareAndSwap(creds.Issuer, other, failure)
			}
		}
		return nil, err
	}
	a.providers.Store(creds.Issuer, known{provider, nil, time.Now().Add(discoveryTime)})
	return provider, nil
}

// overHTTPS refuses a provider that would have people, the secret or its keys travel without it.
func (a *Adapter) overHTTPS(provider *oidc.Provider) error {
	var addresses struct {
		Keys string `json:"jwks_uri"`
	}
	if err := provider.Claims(&addresses); err != nil {
		return err
	}
	for _, address := range []string{provider.Endpoint().AuthURL, provider.Endpoint().TokenURL, addresses.Keys} {
		if !a.options.DevelopmentMode && !strings.HasPrefix(address, "https://") {
			return errors.New("the provider has addresses without HTTPS")
		}
	}
	return nil
}

func (a *Adapter) client(ctx context.Context, conn *connectors.Connection, redirect string) (oauth2.Config, *oidc.Provider, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return oauth2.Config{}, nil, err
	}
	provider, err := a.discovered(ctx, creds)
	if err != nil {
		return oauth2.Config{}, nil, err
	}
	return oauth2.Config{ClientID: creds.ClientID, ClientSecret: creds.ClientSecret, Endpoint: provider.Endpoint(), RedirectURL: redirect, Scopes: []string{oidc.ScopeOpenID, "email"}}, provider, nil
}

// SignInURL is where somebody signs in at the provider.
func (a *Adapter) SignInURL(ctx context.Context, conn *connectors.Connection, attempt Attempt) (string, error) {
	client, _, err := a.client(ctx, conn, attempt.Redirect)
	if err != nil {
		return "", err
	}
	return client.AuthCodeURL(attempt.State, oidc.Nonce(attempt.Nonce), oauth2.S256ChallengeOption(attempt.Verifier)), nil
}

// SignIn asks the provider who came back with a code. A code that another provider gave is not sent to this one.
func (a *Adapter) SignIn(ctx context.Context, conn *connectors.Connection, attempt Attempt, code string) (Identity, error) {
	client, provider, err := a.client(ctx, conn, attempt.Redirect)
	if err != nil {
		return Identity{}, err
	}
	if creds, err := a.credentials(conn); err != nil || attempt.Issuer != "" && attempt.Issuer != creds.Issuer {
		return Identity{}, errors.New("oidc: another provider answers")
	}
	tokens, err := client.Exchange(oidc.ClientContext(ctx, a.httpClient()), code, oauth2.VerifierOption(attempt.Verifier))
	if err != nil {
		return Identity{}, fmt.Errorf("oidc: exchange the code: %w", err)
	}
	raw, _ := tokens.Extra("id_token").(string)
	if raw == "" {
		return Identity{}, errors.New("oidc: the provider sent no ID token")
	}
	token, err := provider.Verifier(&oidc.Config{ClientID: client.ClientID}).Verify(ctx, raw)
	if err != nil {
		return Identity{}, fmt.Errorf("oidc: verify the ID token: %w", err)
	}
	if token.Nonce != attempt.Nonce || token.Subject == "" {
		return Identity{}, errors.New("oidc: the ID token is not for this sign-in")
	}
	var claims struct {
		Email   string `json:"email"`
		Session string `json:"sid"`
	}
	if err := token.Claims(&claims); err != nil {
		return Identity{}, fmt.Errorf("oidc: read the ID token: %w", err)
	}
	return Identity{Issuer: token.Issuer, Subject: token.Subject, Email: claims.Email, Session: claims.Session}, nil
}
