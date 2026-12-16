# Contributing

[English](CONTRIBUTING.md) | [简体中文](CONTRIBUTING.zh-CN.md)

Thanks for helping build ohpcd-runner.

## Before you start

- Read `README.md`, [docs/architecture.md](docs/architecture.md) and `protocol/PROTOCOL.md`.
- For a protocol change, open an issue first. `protocol/PROTOCOL.md` is the
  reference text (it is still marked as a draft), and the control plane and
  the runner have to change together. When the semantics of an expression
  change, change `protocol/expr-cases.json` first and make both
  implementations pass it.
- For a larger change, open an issue that describes the problem and the
  approach before writing code.

## Development

Go 1.27 or later. There are no other dependencies.

```bash
make check                      # gofmt, go vet, go build, go test
scripts/build.sh linux-amd64    # dist/linux-amd64/ohpcd-runner
```

The same checks run directly at the repository root: `gofmt -l .`,
`go vet ./...`, `go build ./...`, `go test ./...`.

Tests that need bubblewrap, syscall filtering or `/bin/sh` run on Linux only.
[docs/development.md](docs/development.md) describes the code
structure and what the test suites cover.

## Documentation

Documentation lives under `docs/` and follows these rules:

- Each document under `docs/` exists in English, under the plain name, and
  in Chinese, under a name that ends in `.zh-CN.md`. The two versions have
  the same sections in the same order. A change to one is made to the other
  in the same pull request. `protocol/PROTOCOL.md` and the design records
  under `docs/adr/` are written in Chinese, with an English version in a file
  whose name ends in `.en.md`.
- A change in behaviour is a change in documentation. Update the document that
  describes the behaviour in the same pull request.
- State only what the code does. Cite the source file in an HTML comment next
  to a table that enumerates flags, variables or exit codes.

## Pull requests

1. Keep one logical change per pull request.
2. Add or update tests for the behaviour you change. The CI gate requires the
   full test suite to pass.
3. Do not commit secrets, credentials, private addresses or personal data.
   The tree is scanned for secrets before every release.
4. Follow the existing code style and keep comments in the same language and
   density as the surrounding code.

## Developer Certificate of Origin

This project uses the DCO instead of a CLA. Every commit must carry a
`Signed-off-by:` line:

```
git commit -s -m "your message"
```

By signing off you certify that you have the right to submit the patch under
the project's license (the full text is at https://developercertificate.org/).

## Code of conduct

Participation in this project is governed by the [Code of Conduct](CODE_OF_CONDUCT.md).
