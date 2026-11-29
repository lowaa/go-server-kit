# go-throttle

A database-backed per-key allowance (spending limits): how often one
subject, a user say, may take an action, with the count kept in Postgres so
every replica of a service shares one allowance per subject and a restart
forgets nothing. See the package comment in `throttle.go` for the table the
service creates in its own schema and the API.

```sh
go get github.com/lowaa/go-server-kit
```

It builds on [go-db](../db/README.md) (the `engine` package).

## Tests

`./test.sh` runs lint and the tests. The tests run against real Postgres,
started by go-db's `dbtest` harness with testcontainers, so they need Docker.
`testdata/migrations` holds the throttle table's migration for those tests; a
service's own migration creates the real table.
[`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
