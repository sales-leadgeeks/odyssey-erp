# Sign-in and sessions

Code: `internal/auth` (pages), `internal/signin` (passwords and codes),
`internal/shared/session.go` (sessions), `internal/app/client_address.go` (proxies).

## Sessions

A session lives in Redis under a random id, which the browser keeps in an `HttpOnly`,
`SameSite=Strict` cookie. The cookie is `Secure` in production and wherever
`APP_BASE_URL` starts with `https://`.

- Signing in gives a new id; the one of the visitor stops working.
- A session ends `SESSION_TTL` after signing in, however often it is used. The default
  is 30 days; choose a shorter time where devices are shared.
- A new password, and switching the second step on or off, ends every other session
  of the account. `users.session_epoch` counts these changes, and a session carries the
  number it began with. To end all sessions of somebody by hand, add one to it.
- Deactivating an account ends its sessions with the next request.

## Attempts

| What | Limit | Counted for |
| --- | --- | --- |
| Failed sign-ins, and those still being checked | 20 a minute | the network of the visitor: an IPv4 address or an IPv6 /64 |
| Wrong passwords | 10 in 15 minutes | the account and that network together |
| Wrong codes of the second step | 10 in 15 minutes | the account; the password was right |
| Own password entered again (settings, signatures) | 10 in 15 minutes | the account |
| Requests without signing in | 60 a minute | the address |
| Requests of a signed-in user | 300 a minute, `REQUESTS_PER_USER_MINUTE` | the account |

An account that does not exist gets the same answers after the same time. An account
is not locked for everybody when somebody guesses its password from many networks,
because that would let anybody lock its owner out; the log warns at 50 wrong
passwords within an hour. Use the second step for accounts that matter.

## Behind a proxy

The address of a visitor is read from `X-Forwarded-For`, or from `X-Real-IP` when
there is no such header, but only when the request comes from one of our proxies.
Each proxy appends who asked it, so the last entry that is not one of them counts.

`TRUSTED_PROXIES` lists their addresses or networks. Without it, one proxy on the
same host or in a private network is assumed: the last entry counts, whatever it is.

- **No proxy, for example Compose on a developer's machine or an office network:** set
  `TRUSTED_PROXIES=127.0.0.1`. Without it, whoever is in the private network can name
  any address as if they were the proxy.
- **One nginx on the same host:** set `TRUSTED_PROXIES=127.0.0.1,::1`, and let the
  application listen on `127.0.0.1:8080` only. When the application runs in a
  container, it sees nginx as the gateway of the container network, such as
  `172.17.0.1`; list that address.
- **Several proxies in a row, or a load balancer or CDN:** list all of them, with the
  published networks of the provider. Otherwise all visitors count as one address, and
  soon get "too many requests".
- **Never list a network in which users sit.** Whoever is in a listed network can claim
  any address, and guess passwords without a limit. A mistake in the list stops the application. That is also why the port of the
  application must not be reachable for them.

## Second step

Everybody can switch it on under **Setup MFA** in their menu: scan the picture with an
authenticator, enter a code and the password. Ten recovery codes are shown once; each
replaces a code when the phone is lost. New codes, and switching it off, take the
password and a code.

- A code works once, also when several requests bring it.
- The secret is encrypted with `APP_MASTER_KEY`. Without that key nobody can switch
  the second step on, and with another key nobody who uses it can sign in: the page
  says that the server cannot check it, and the log names the key.
- The picture is good for 30 minutes; then the page shows another one and says so.
- Signing a controlled record takes the password or a code, not a recovery code. A
  code that was just used to sign in does not sign.

### For the operator of the server

Somebody who has lost phone and recovery codes needs the operator; administrators of
a company cannot help, because the account may work in other companies too. Make sure
who is asking, and then:

```bash
PG_DSN=... ./bootstrap-admin --reset-second-step person@example.com
```

Secrets that were stored before this release keep working as they are. Encrypt them
once the earlier release will not be started again, because it cannot read them:

```bash
PG_DSN=... APP_MASTER_KEY=... ./bootstrap-admin --seal-second-steps
```

## Audit

Signing in, new passwords and changes of the second step are written to the audit log
with the entity `account_security`. The log has no company of its own: these rows are
shown to the company of a user who works in no other.

## Single sign-on

Not available. The addresses `/auth/sso/*` lead back to the form, and an OIDC
connection cannot be created. It needs a rule for people who work in more than one
company: whoever runs the identity provider of one company must not be able to sign in
as somebody who also works in another.
