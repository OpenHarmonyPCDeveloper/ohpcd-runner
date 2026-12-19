# Development guide

[English](development.md) | [简体中文](development.zh-CN.md)

Code structure, build and tests.

## Structure

```
cmd/ohpcd-runner/        Subcommands: version / self-check / status / register / run / github / tasktool / netcheck / seal
internal/
  config/                Configuration: command line > environment variables OHPCD_RUNNER_* > platform defaults; sensitive values only through files / environment variables
  ghsource/              GitHub task source: registers with a GitHub repository as a self-hosted runner (registration, token exchange, fetching jobs, reporting; see the architecture, section 10)
  ghjob/                 Runs one job of the GitHub task source in the isolation backend: the grace period after a cancellation, reporting the result
  secrets/               Worker identity worker.json (directory 0700, file 0600; refused when the permissions are too wide)
  identchan/             Identity channel: a socket that the host application passes to the Runner as descriptor 3. The token is kept by the host application (see [security model](security.md))
  isolation/             Backend selection and self-check; the workspace backend; the Linux bwrap backend; the root handle (TaskDir) the Runner uses to read and write the task directory on the host side
  seal/                  Syscall filter for job processes: the seal subcommand, the handshake, the filter rules for Linux arm64 / x86_64
  netcheck/              Network self-check: sources of the system root certificates, name resolution / connection / TLS handshake to the control plane
  miniyaml/              YAML subset parser for action.yml (no dependencies, 1 MiB limit)
  executor/              ci.job / ci.actions / external executors; the uses steps of ci.actions (built-in actions/checkout, composite actions, JavaScript actions) and safe extraction of tar.gz
  task/                  Lifecycle of one task: heartbeat, start, execution, fetch, artifact, job log, cleanup, result / fail; stops at once when the lease is lost
  transcript/            Real-time record: jobs/<task id>.ndjson in the state directory, with the step progress and the job output of each task, for the host application to display
  runner/                Main loop: concurrency slots, ticks, renewal, backoff before reconnecting, re-registration after 401, shutdown
  version/               Version / commit / build time
  testutil/fakecontrol/  Fake control plane for tests
pkg/                     Packages for other modules to reuse (packages under internal/ can be used by this module only)
  expr/                  Parsing + evaluation of the Actions expression subset + `${{ }}` templates (pure functions)
  protocol/              Types + client of runner-protocol 1.0 to 1.4 (the version number sent at registration is still 1.3; envelope unwrapping, typed errors: 401 / 409 / 429 can be told apart; redirects are not followed, no automatic retry);
                         the Go implementation of the control plane implements the server side with the same types
  logx/                  Logging + secret redaction; writing never blocks
```

`pkg/expr` and the control plane (its Go implementation) are two implementations of the same subset. [`protocol/expr-cases.json`](../protocol/expr-cases.json) pins down whether they agree. To change the behaviour of either side, change the corpus first and then make both sides pass it (PROTOCOL §3.13).

There is one rule for code in `executor/` and `task/` that reads and writes files: when the Runner process reads or writes a file **inside the task directory** on the host side, it always goes through the methods of `isolation.TaskDir` (`OpenFile` / `ReadFile` / `WriteFile` / `Create` / `MkdirAll` and others; inside they use an `os.Root` with the real path of the task directory as the root). Do not open a path built from `dir.Host` with the `os` package directly. The task directory is writable for the job, so the job can place symbolic links in it. Files opened through the root handle do not follow a link that points outside the task directory. Before reading a file written by the job (the `GITHUB_*` files, action manifests, problem matcher files), check its size first.

## Build

```bash
scripts/build.sh                 # Same as ohos: GOOS=linux GOARCH=arm64 -tags ohos → dist/ohos/ohpcd-runner
scripts/build.sh ohos --sign     # Then signs it with the binary-sign-tool of DevEco (self-signed by default, certificate-signed when the signing variables below are set) and writes the .permission section → ohpcd-runner.signed (required to go into a HAP)
scripts/build.sh linux-amd64     # Generic Linux: platform default = workspace; a strong worker when bubblewrap is installed and the self-check passes
scripts/build.sh all             # ohos + linux-arm64 + linux-amd64
```

- Go 1.27 or later. `GOROOT` / `GOPATH` / `GOCACHE` are taken from the environment. The version is `0.0.3` by default (`VERSION=x.y.z` overrides it). The commit and the build time are recorded in the binary separately (`ohpcd-runner version` lists them separately).
- `-trimpath -ldflags "-s -w"`. `SHA256SUMS` and `VERSION` are written next to the binary.
- Signing has two modes (`scripts/sign-ohos.sh`). By default the binary is self-signed; that serves debuggable development builds. A release package signs it with a certificate instead: set `OHPCD_SIGN_CERTFILE` (certificate chain, `.cer`), `OHPCD_SIGN_KEYSTORE` (key store, `.p12`) and `OHPCD_SIGN_KEYALIAS` (key alias), and `OHPCD_SIGN_KEYPWD` / `OHPCD_SIGN_KEYSTOREPWD` for the passwords. These are the signing materials of the application package itself; the passwords are passed to the tool through the environment only and are not logged. When one of the three variables is missing, the script stops with an error and does not fall back to a self-signature. After signing it reads the signature back and compares it with the requested mode; on its own, `scripts/sign-ohos.sh --check <ELF>` prints `self-sign`, `certificate` or `none`. Whether the embedded runner runs on a HarmonyOS PC inside a package signed this way has not been verified on a device yet. The content of the `.permission` section is in [`scripts/ohos-perm.json`](../scripts/ohos-perm.json): **it may only be a subset of the permissions the host HAP has applied for. If it goes beyond them, the installation of the whole HAP fails**.
- The module path is `github.com/OpenHarmonyPCDeveloper/ohpcd-runner`, and `go.mod` is at the repository root. The outputs are in `dist/<target>/`.

## Tests

```bash
go test ./...                               # On the local machine; the cases that need bubblewrap, the syscall filter or /bin/sh are skipped on Windows
```

Run the full suite on Linux. The user-level scope path of a strong worker is reached only as a user other than root. The main areas covered:

- **Protocol client** (`pkg/protocol`): real HTTP against a fake control plane.
- **Task lifecycle** (`internal/runner`, `internal/task`): lease lost, re-registration after 401, shutdown, backoff, renewal, heartbeats at full capacity; cancellation (the cancel request reaching the executor, a forced stop when the grace period ends, cancellation before the start, cancellation while waiting for a human approval).
- **Job execution** (`internal/executor`): shell command lines of `ci.job` and `ci.actions` (with a separate set of cases for Windows PowerShell semantics), step failure / timeout / abort, running the wrap-up steps after a cancellation, the size budget of the result file, `uses` steps (the built-in `actions/checkout`, composite actions, remote / JavaScript actions, safe extraction), repository secrets (masking in the output, the positions where `secrets` can be used, the `secrets` context).
- **Job log**: the two streams merged in order of arrival, virtual steps, truncation at the limit, the log file outside the sandbox, best-effort upload.
- **GitHub task source** (`internal/ghsource`, `internal/ghjob`): registration and token exchange, the conversion of the job message, source archives and action archives through the API, fetching jobs and renewing the lease, reporting step status and logs, how a cancellation and a lost lease end. One end-to-end case runs from opening the session to reporting the result against a server that imitates GitHub.
- **Isolation** (`internal/isolation`): namespaces, no network, cgroup evidence, killing the group on abort, level determined by the self-check, cleanup of task directories.
- **Other packages**: the expression corpus (`pkg/expr`), parsing of action metadata (`internal/miniyaml`), the identity file (`internal/secrets`), the identity channel (`internal/identchan`), log redaction (`pkg/logx`), the network self-check (`internal/netcheck`), the syscall filter (`internal/seal`).

Paths that run on Linux only: starting `node` inside the bwrap sandbox to run a JavaScript action, extracting a source archive that contains symbolic links, pinning branch / tag references to a commit when `git` is present on the host, and the user-level scope of a strong worker.
