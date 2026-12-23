# go-server-kit

Building blocks for Go servers, one directory per library, all in one module (`README.md`). A library may import another one here by its path in this module.

- **Before pushing:** run `./test.sh`, `./quality.sh` and `./scan.sh` (`CONTRIBUTING.md`). They run go-quality's scripts, at the version `tools/go.mod` pins. `./mutation.sh` isn't one of them: it runs weekly.
- **Lint:** any finding fails. Fix it, or suppress that one place with the reason, in the tool's own syntax (go-quality's README).
- **Coverage and mutation:** don't rebaseline to get past a regression. Rebaseline only deliberately, alone in its commit, saying why. After a coverage improvement, run `./quality.sh --prune`.
- **Public repo:** no personal information, hostnames, IP addresses or secrets in code, tests, docs or commit messages.
- **Changing go-quality too:** `GOQUALITY_DIR=../go-quality ./test.sh` runs a local checkout instead of the pin.
