# Contributing

Thanks for helping. Small pull requests about one thing are the easiest to
review.

## Set up

You need Go 1.26, a C compiler such as `gcc`, and Docker.

```bash
git clone https://github.com/DCchoudhury15/isowatch
cd isowatch
make db         # start PostgreSQL 18 in Docker
make test-db    # run every test
```

The first build takes a few minutes, because it compiles the real PostgreSQL
SQL parser. After that it is fast.

## Before you open a pull request

```bash
gofmt -l .          # must print nothing
go vet ./...
make test-db        # all tests, with a real database
make test-alerts    # only if you changed collector/alerts.yaml
```

CI runs the same commands, with PostgreSQL 18 and 19.

## Guidelines

- A bug fix comes with a test that fails without the fix. If the bug is about
  what PostgreSQL does, use the real database in the test.
- `checker/` must stay free of C code. The collector uses it, and the
  collector is built without cgo.
- IsoWatch must never change what the app gets back. When a statement is not
  understood, run it unchanged and count it as not tracked.
- An alert has to be right. Missing a problem is better than reporting one
  that did not happen.
- Use made up data only, in tests, examples and issues.
- Write docs in plain, simple English.

## Security updates

The [security workflow](.github/workflows/security.yml) runs `make vuln` every
Monday. When it fails, it names the problem and the version that fixes it:

- **Go itself:** set the `toolchain` line to the newest patch version of Go in
  all three `go.mod` files.
- **A package:** run `go get <package>@<version>` and `go mod tidy` in every
  module that uses it.
- **A part of the collector:** change its version in
  `collector/builder-config.yaml`, `Makefile`, `docker/collector.Dockerfile`
  and `.github/workflows/release.yml`.

Then run `make vuln` and the tests again, and [release](RELEASING.md) a patch
version.

## Security problems in IsoWatch

Please do not open a public issue. See [SECURITY.md](SECURITY.md).
