# go-web

Small building blocks for Go HTTP services.

- `httpx`: helpers so handlers write JSON responses and errors the same way, rather than duplicating encode and error-shape logic.
- `middleware`: global interceptors (logging, panic recovery, security headers) applied to every route.
- `server`: a wrapper around `*http.Server` with explicit timeouts (never the zero value, which leaves connections unbounded) and a graceful, `Shutdown`-based stop.

```sh
go get github.com/lowaa/go-server-kit
```

## Tests

`./test.sh` runs lint and the tests. The tests are plain Go and need no Docker; the lint needs Docker for shellcheck. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
