# Contributing

## Before pushing

```sh
./test.sh       # lint, go vet and go test -race, then db's e2e suite (Docker)
./quality.sh    # the coverage ratchet
./scan.sh       # govulncheck and gitleaks, SARIF to security-reports/ (report-only)
```

CI runs the same scripts. `./mutation.sh` is slow, so CI runs it weekly on `main`, never for a pull request. That run reports a fallen score on its own, and it is fixed in its own change. Run it by hand only for work on mutation testing itself. `./health.sh` writes a report-only health report (hotspots, dead code, duplicates, weakly tested code) to `health-report/`, for audits. The scripts need bash, GNU coreutils, util-linux, procps and Docker (shellcheck runs from its image).

The scripts, the linters and their rules are [go-quality](https://github.com/lowaa/go-quality)'s, at the version `tools/go.mod` pins. Its README covers what each check does, how to suppress a finding, and how the coverage and mutation ratchets work. Dependabot moves the pin.

## Tests

- Use testify.
- Do a negative run of every non-trivial test: break the code, and watch the test fail.
- Synchronise on events, locks or channels, never on timing.

## Dependencies

Dependabot proposes weekly grouped updates, with a two-week cooldown for third-party ones. go-quality and the other lowaa libraries come straight away, in their own pull requests. A go-quality bump that reports new findings is fixed in the same pull request.
