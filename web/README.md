# web

Small building blocks for Go HTTP services.

- `httpx`: helpers so handlers write JSON responses and errors the same way, rather than duplicating encode and error-shape logic.
- `middleware`: global interceptors (logging, panic recovery, security headers) applied to every route. `Logging` and `Recover` log the matched route template (`route="GET /things/{id}"`), not the path, and `Recover` logs a panic's type, stack id and source line, not its value: paths and panic values can carry request data. `WithPaths()` and `WithPanicValues()` ask for them where they can't.
- `server`: a wrapper around `*http.Server` with explicit timeouts (a zero one is its default, and only `NoLimit` is none) and a graceful, `Shutdown`-based stop. `Options` also sends `net/http`'s own errors to the app's `slog.Handler`.
- [`rpc`](rpc/README.md): ConnectRPC servers and clients: who may call each method, forged requests, errors, limits, retries, streams and telemetry, the same access rules and errors for plain routes beside them, with checks for an app's tests in `rpc/rpctest`.

```sh
go get github.com/lowaa/go-server-kit
```

## Tests

This library's tests are plain Go and need no Docker: `go test ./web/...` from the repo root. The repo's `./test.sh` runs them with everything else, including lint. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
