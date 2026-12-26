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
- Whoever opens a page without a session signs in, and goes on to that page (`open` in the
  address of the form, which only takes pages of ours: `shared.OwnPage`).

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

## Coming from another site

A browser leaves the session cookie out when somebody follows a link on another site, such as
one in a web mail, because it is `SameSite=Strict`. The server answers such a page view with a
small page that opens the same address again (`internal/app/arrive.go`), and then the cookie is
there. It goes by the `Sec-Fetch-*` headers; a browser from before 2023 that does not send them
shows the form, and its user has to sign in again. So a page must not change anything when it is
opened (`TestOpeningAPageChangesNothing`).

## Single sign-on

Not under `v0.10-core`. A company can let its people sign in with its OpenID Connect provider,
such as Microsoft Entra ID, Google Workspace or Keycloak (`internal/auth/sso.go`). It needs
`APP_BASE_URL`, and `APP_MASTER_KEY` for the secret.

1. Register Odyssey with the provider as a web application with a client secret. The redirect
   address comes in step 3.
2. Under **Settings → Integrations** (`org.edit`) connect "OIDC/SSO" with
   `{"issuer": "https://…", "client_id": "…", "client_secret": "…"}`, and enable it. That asks
   the provider for its addresses, which all have to be `https://`, and says so if it does not
   answer.
3. The list now shows two addresses of this connection. Enter the one to send people back to as
   the redirect address with the provider, exactly as it is and as the only one. Give the other
   one, the link, to the people of the company. There is no button on the form, because the form
   does not know from which company somebody is. A new connection has other addresses.
4. Whoever uses the link for the first time signs in with their password once more, and
   confirms that this identity may sign in as them. Accounts are not made by the provider: an
   administrator adds the user first.
5. In a browser where they have not done so before, people are asked whether the account is theirs.
   Otherwise a page on another site could put them into an account of somebody else.

Who runs the identity provider can sign in as everybody who has linked their account. So:

- **Only people of that company alone.** Whoever has a role in another company, now or from a
  day on, or a role of `RBAC_GLOBAL_ROLES`, or the portal of another company, signs in with
  their password. This is asked again with every request: a second company ends the session.
- The subject of the token decides, never the email: that may change hands.
- Whoever is signed in stays who they are; for another account they sign out first.
- Whoever uses a second step takes it here as well.
- Such a session ends after 12 hours, because not every provider tells us when somebody
  leaves. Deactivate the account too; that counts at once. API keys go on until they are revoked.
- Disabling the connection ends its sessions at once. A new connection of the same provider,
  for a new secret, goes on with the same people.
- A new password takes the links away. People see theirs, and can remove them, under
  **Setup MFA**.

Accounts that a provider adds or closes (SCIM) are not used.

### When somebody signs out at the provider

The page of the connection shows a third address, for notices (back-channel logout). Enter it with
the provider, if it offers that. Within a minute the sessions of that person end that began
at the provider before the notice was made out, on all devices; whoever has signed in again since
stays in, and so do sessions that began with a password (`TestTheProviderSignsPeopleOut`).

### With the provider only

On the page of the connection somebody with `org.edit` can require it. Then people who work in this
company alone cannot use their password any more: the sessions that began with one end at once,
and the form leads to the provider. Somebody new enters the password that the administrator
gave them once, to link the account, and need not choose another one. A password alone links an
account that has no identity yet, and does nothing else: it removes no link and changes no second
step (`TestAPasswordOnlyLinks`). The owner of the account is told when an identity is linked.

- **Before**, somebody has to have signed in with this provider in the last 30 days, and at least
  one account has to be named that may still use its password, for the day on which the
  provider does not answer. It needs `org.edit` and the second step, and is no exception
  without them. The last one of them cannot be removed, closed or lose its role while the rule
  holds, and nobody with an exception switches their second step off. A role that ends on its
  day, an offboarding and the operator are not held up: then the page says that no way in is
  left, and people with `org.edit` are told every day (`TestSomebodyCanAlwaysTakeTheRuleBack`).
- **On that day** such a person signs in with their password and allows passwords again, or
  disables the connection, which has the same effect. Each time one of these accounts uses
  its password, people with `org.edit` are told, and the audit trail has `sign_in.exception`.
- It does not hold for people who also work in another company, or in all: they cannot use
  this provider. The page says how many there are. Nor for guests of the portal. The portal of
  another company does not let somebody in with the same account while the rule holds for them,
  as that would lift it.
- If nobody is left who can sign in, the operator removes the rule:
  `DELETE FROM company_sign_in WHERE company_id = …`.

## Forgotten passwords

Not under `v0.10-core`, and only where `APP_BASE_URL` is set. The form offers a link by email
(`internal/auth/forgotten.go`). The answer is the same for every address, after the same time. The link
works for 30 minutes, once; its token stands behind the `#`, so that it reaches no log, and
only a digest of it is stored. Three links an hour for an address, 30 requests an hour for a
network.

A new password ends all sessions and removes the links to identity providers. The second step
stays: whoever has lost that one, too, needs an administrator. Nobody is signed in by the link.
Accounts of the portal need at least 12 characters. A password chosen since the link was asked for
makes it worthless. Where the company requires its provider, the email leads there instead,
except for whoever has to link their account first. Whoever gets a new password from an administrator is told by
email, in case they did not ask.
