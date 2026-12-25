# go-server-kit

Building blocks for Go servers, as one module:

```sh
go get github.com/lowaa/go-server-kit
```

| Directory | What it is |
|---|---|
| [`db/`](db/README.md) | Postgres data layer: an engine abstraction with transaction and row helpers, tenancy that makes an unscoped query on a tenant table impossible, goose migrations with a start-up schema-version check, Postgres error classification, and a testcontainers harness (`dbtest`). |
| [`objectstore/`](objectstore/README.md) | Streaming, write-once objects on a local filesystem or S3-compatible service, with UUID tenant views, seekable reads, and separate overwrite, delete and listing capabilities. |
| [`auth/`](auth/README.md) | Authentication pieces: JWT and key handling, the shared half of a login flow, request identity for huma APIs, rate limiting, client IP resolution, security audit events and outbound email. |
| [`web/`](web/README.md) | HTTP basics: a server with explicit timeouts and graceful shutdown, logging, recovery and security-header middleware, and JSON response helpers. [`web/rpc`](web/rpc/README.md) is ConnectRPC servers and clients with access rules, limits, errors and streams decided once. |
| [`sectest/`](sectest/README.md) | Security checks an app runs from its own tests, in-process: security headers and cookie attributes here, sessions and CSRF in `auth/authn/authntest`, tenant isolation in `db/dbtest`. Each names the guarantee that broke. |
| [`clock/`](clock/README.md) | An injectable clock, with fakes, so time-dependent code is tested without waiting. |
| [`fsx/`](fsx/README.md) | Replaces a file atomically, so a reader sees the old file or the new one, with an exact mode and nothing left behind on failure. |
| [`logsafe/`](logsafe/README.md) | Writes errors to a log without what libraries quote in them (a refused value, a recipient, a token endpoint's answer), as a function and an `slog.Handler`. |
| [`llmusage/`](llmusage/README.md) | LLM usage tracking: cost, requests, tokens and the kind of work, exported as the same Prometheus metrics in every app. |
| [`deidentify/`](deidentify/README.md) | Replaces personal identifiers in text with typed tokens before it goes to a model, and puts them back in the model's JSON answer. |
| [`settings/`](settings/README.md) | Typed settings kept as an append-only log in Postgres, with defaults and a change history; built on `db`. |
| [`throttle/`](throttle/README.md) | Per-subject allowances (spending limits) counted in Postgres, so every replica shares one; built on `db`. |
| [`privacy/`](privacy/README.md) | GDPR/CCPA building blocks: consent, versioned legal documents, telemetry tiers, data subject requests, retention and a data inventory; built on `auth` and `db`. |
| [`llmclient/`](llmclient/README.md) | Asks an LLM (OpenRouter or Ollama) for schema-constrained JSON and runs tool-calling turns behind a provider-neutral interface, with a wrapper that de-identifies every request through `deidentify`. |

Each directory's README covers its packages. `CONTRIBUTING.md` covers the tests and checks.
