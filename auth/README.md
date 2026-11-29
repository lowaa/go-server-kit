# auth

Authentication building blocks for Go services, each behind a small application-specific API. No package depends on a database; the one that touches SQL (`login`) takes a pgx-shaped `Querier`.

```sh
go get github.com/lowaa/go-server-kit
```

| Package | |
|---|---|
| `auth` | Crypto and JWT primitives: password hashing, opaque tokens, JWT signing, CSRF tokens. |
| `authn` | The edge of a [huma](https://github.com/danielgtaylor/huma) API: every operation declares who may call it, users are resolved from a session cookie or bearer token, and browser writes are checked for CSRF. |
| `login` | The shared half of a login flow: GitHub or any OIDC issuer vouches for an identity, and open-redirect-safe return paths. Users and sessions stay with the service. |
| `audit` | Security events as a log line plus a counter, with the action set left to each app. |
| `clientip` | The client address behind proxies, reading `X-Forwarded-For` from the right and believing only trusted hops. |
| `email` | Outbound email behind a small interface: SMTP, log and outbox senders. |
| `ratelimit` | In-memory token-bucket limits per key, enough for a single replica. |

Test helpers live in `audit/audittest`, `authn/authntest` and `login/logintest`.

## Tests

This library's tests are plain Go and need no database or Docker: `go test ./auth/...` from the repo root. The repo's `./test.sh` runs them with everything else, including lint. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
