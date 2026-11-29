# go-clock

An injectable clock: services take a `clock.Clock` instead of calling
`time.Now`, so expiry, audit timestamps and timers are tested by moving a
`clock.Fake` (`Advance`, `BlockUntil`) rather than by waiting. `clock.Real`
is the wall clock; `clocktest` has `Fixed` and `Stepped` clocks for tests that
only read the time.

```sh
go get github.com/lowaa/go-server-kit
```

## Tests

`./test.sh` runs lint and the tests. The tests are plain Go and need no Docker; the lint needs Docker for shellcheck. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
