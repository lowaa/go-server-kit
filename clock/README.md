# clock

An injectable clock: services take a `clock.Clock` instead of calling
`time.Now`, so expiry, audit timestamps and timers are tested by moving a
`clock.Fake` (`Advance`, `BlockUntil`) rather than by waiting. `clock.Real`
is the wall clock; `clocktest` has `Fixed` and `Stepped` clocks for tests that
only read the time. `clock.WithDeadline` is `context.WithDeadline` measured on
any of them, and ends the same way: `context.DeadlineExceeded` once a Fake
is advanced past the deadline. `clock.WithTimeout` is the same at a duration
from the clock's now, and takes a nil clock as the wall clock.

```sh
go get github.com/lowaa/go-server-kit
```

## Tests

This library's tests are plain Go and need no Docker: `go test ./clock/...` from the repo root. The repo's `./test.sh` runs them with everything else, including lint. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
