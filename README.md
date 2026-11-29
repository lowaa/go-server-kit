# go-server-kit

Building blocks for Go servers, as one module:

```sh
go get github.com/lowaa/go-server-kit
```

| Directory | What it is |
|---|---|
| [`db/`](db/README.md) | Postgres data layer: an engine abstraction, tenancy that makes an unscoped query on a tenant table impossible, goose migrations, Postgres error classification, and a testcontainers harness (`dbtest`). |
| [`auth/`](auth/README.md) | Authentication pieces: JWT and key handling, the shared half of a login flow, request identity for huma APIs, rate limiting, client IP resolution, security audit events and outbound email. |
| [`web/`](web/README.md) | HTTP basics: a server with explicit timeouts and graceful shutdown, logging, recovery and security-header middleware, and JSON response helpers. |
| [`clock/`](clock/README.md) | An injectable clock, with fakes, so time-dependent code is tested without waiting. |
| [`llmusage/`](llmusage/README.md) | LLM usage tracking: cost, requests, tokens and the kind of work, exported as the same Prometheus metrics in every app. |
| [`deidentify/`](deidentify/README.md) | Replaces personal identifiers in text with typed tokens before it goes to a model, and puts them back in the model's JSON answer. |

Each directory's README covers its packages. `CONTRIBUTING.md` covers the tests and checks.
