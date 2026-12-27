# auth

Authentication building blocks for Go services, each behind a small application-specific API. Only `login` touches SQL: `IssuerBindings` takes a pgx-shaped `Querier`, which `login.FromEngine` makes from a [`db`](../db/README.md) engine or transaction.

```sh
go get github.com/lowaa/go-server-kit
```

| Package | |
|---|---|
| `auth` | Crypto and JWT primitives: password hashing, opaque tokens, JWT signing, CSRF tokens. `NewSigner` panics on a secret under 32 bytes (`MinDerivedKeySecret`), so an unset one stops the program at startup. |
| `authn` | The edge of a [huma](https://github.com/danielgtaylor/huma) API: every operation declares who may call it, users are resolved from a session cookie or bearer token, and browser writes are checked for CSRF. `BrowserGuard`'s checks also serve what isn't huma (`web/rpc`). |
| `login` | The shared half of a login flow: GitHub or any OIDC issuer vouches for an identity, and open-redirect-safe return paths. Users and sessions stay with the service. |
| `audit` | Security events as a log line plus a counter, with the action set left to each app. |
| `clientip` | The client address behind proxies, reading `X-Forwarded-For` from the right and believing only trusted hops. |
| `email` | Outbound email behind a small interface: SMTP, log and outbox senders. A message the mail server has accepted is sent: a session that then ends badly is logged, not returned as an error. The outbox never logs a message, and logs a mail server's refusal by its stage and reply code, not its words. The log sender writes whole messages, so it is for development only and warns when chosen; a backend `New` doesn't know is an error. SMTP refuses a server that offers no STARTTLS unless `SMTPAllowPlaintext` is set, for a local mail catcher. |
| `ratelimit` | In-memory token-bucket limits per key, enough for a single replica. |

Test helpers live in `audit/audittest`, `authn/authntest` and `login/logintest`. `authn/authntest` also checks an app's routes from its own tests: `CheckAuthentication` that a protected route refuses no session, an expired, tampered, unsigned or refresh token and another secret's token, yet accepts a valid one; `CheckCSRF` that a write refuses a missing, wrong or malformed CSRF token and a request from another origin, yet accepts the right token. `NewCredentials` mints the tokens with `auth.Signer`. An app that looks sessions up gives it a live one (`SessionID`), adds its own refused sessions each with its `CSRFToken`, and gives a sign-out route a `Reset` that makes the session live again. Both return a [`sectest`](../sectest/README.md) report.

## Tests

Run `go test ./auth/...` from the repo root. `login`'s tests run its SQL on Postgres, so they need Docker; the other packages' are plain Go. The repo's `./test.sh` runs them with everything else, including lint. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
