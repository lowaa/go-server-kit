# logsafe

Writes errors to a log without what they quote. A library's error often repeats what it was given, which can be someone's personal data: Postgres the value it refused, a mail server the recipient, a token endpoint its whole answer.

```sh
go get github.com/lowaa/go-server-kit
```

```go
logHandler := logsafe.NewHandler(slog.NewJSONHandler(os.Stderr, nil))
```

Pass that handler to everything that logs, this module's packages included. Every attribute that is an error is then written as its `logsafe.Text`: the app's own words, with each library error it wraps written as its codes.

| Error | Written as |
|---|---|
| Postgres (`pgconn.PgError`) | `postgres: SQLSTATE 23505, constraint person_email_key, table person` |
| pgx, an argument it can't encode, or a connection string it can't parse | `postgres: unable to encode an argument`, `postgres: invalid connection string` |
| A mail server's reply (`textproto.Error`) | `smtp: reply 550` |
| A token endpoint (`oauth2.RetrieveError`) | `oauth2: token request refused: status 400: invalid_grant`; a code the OAuth specifications don't have is left out |
| `url.Error` | `Post "https://id.example.com/token": ...`, without user, query or fragment |
| `strconv`, `encoding/json` and `time` parse errors | the function, type or layout, without the value |

So `fmt.Errorf("add person: %w", err)` is logged as `add person: postgres: SQLSTATE 23505, ...`. An error type that puts its cause in words of its own, not the cause's message, is written as its type and the cause's safe text.

`logsafe.Error(err)` is `err` with that text as its message, for a boundary that writes the message where no handler sees the error. `errors.Is` and `errors.As` still work on it.

## What it can't see

- **Text.** A library's error is recognised by its type, so wrap it with `%w`. One flattened with `%v` or `err.Error()` is a string like any other, and is kept, as are a record's message and attributes that aren't errors.
- **Other libraries, and the app's own errors.** Their words are kept, whatever they quote.
- **A URL's path**, which is kept. Don't put personal data in one.

[`privacy/logpolicy`](../privacy/README.md) applies the same text to errors, then redacts whatever is still in double quotes, so an app using it (or `privacy/otellog`) doesn't need this handler too.

## Tests

This library's tests are plain Go and need no Docker: `go test ./logsafe/...` from the repo root. The repo's `./test.sh` runs them with everything else, including lint. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
