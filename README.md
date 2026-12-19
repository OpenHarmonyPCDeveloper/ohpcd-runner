# ohpcd-runner

[English](README.md) | [简体中文](README.zh-CN.md)

[![CI](https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner/actions/workflows/ci.yml/badge.svg)](https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner/actions/workflows/ci.yml) [![Release](https://img.shields.io/github/v/release/OpenHarmonyPCDeveloper/ohpcd-runner)](https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner/releases) [![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

The worker-side runner of the OHPCD CI service. It connects to a control plane over HTTPS, claims tasks, runs each one inside the isolation level the worker declared, and reports results, logs and artifacts back. HarmonyOS PCs are workers among others. It can also register with a GitHub repository as a self-hosted runner and run the jobs of that repository without a control plane (experimental).

The runner is one static binary written in Go with the standard library only. The same code runs as a Linux service, inside a HarmonyOS application package, or on an edge device.

## How it works

- **Outbound only.** The runner calls the control plane. Nothing connects into the worker, and the worker needs no inbound port.
- **It does not grade its own work.** The runner reports result summaries and artifacts. The `completed` state is written by the verifier, a separate service on the control-plane side.
- **Isolation is measured.** At startup the runner checks what the host provides. It registers as `strong` only when namespaces, cgroup limits and a network restriction are all in place. Otherwise it registers as `workspace` (a one-off directory) or `degraded`. A configured level above the measured one is refused.
- **Credentials are short-lived.** A worker registers with a one-time ticket, renews its token on a chain with an upper bound, and receives a credential for each task that works for that task only.
- **Two task sources.** Tasks come from a control plane, or from GitHub: registered with a GitHub repository as a self-hosted runner, the runner takes the jobs of the workflows of that repository directly (experimental).

The design is described in [docs/architecture.md](docs/architecture.md), and the reasons behind its main decisions in the [design records](docs/adr/README.md).

## What it runs

| Task type | Content |
|---|---|
| `ci.job` | Steps with shell commands, file downloads and artifacts |
| `ci.actions` | GitHub Actions jobs: `uses` steps with a built-in `actions/checkout`, composite and JavaScript actions, expressions, workflow commands, job logs, and cancellation with `always()` steps |
| External executors | Task handlers that a host application attaches |

The protocol is runner-protocol/1.3; minor version 1.4 adds two optional fields to the worker-level heartbeat. [`protocol/PROTOCOL.md`](protocol/PROTOCOL.md) is its reference text. It is still marked as a draft. [`protocol/expr-cases.json`](protocol/expr-cases.json) is the expression corpus on which the control plane and the runner must agree. What a job can rely on is listed in [docs/job-runtime.md](docs/job-runtime.md), and what is not supported yet in [docs/known-limitations.md](docs/known-limitations.md). With GitHub as the task source, the same executor runs the jobs of the workflows of the repository.

## Build

Go 1.27 or later. There are no other dependencies.

```bash
scripts/build.sh linux-amd64     # dist/linux-amd64/ohpcd-runner
scripts/build.sh linux-arm64
scripts/build.sh ohos --sign     # for a HarmonyOS application package; adds a signed binary to the output
```

Each output directory holds the binary, a `VERSION` file and `SHA256SUMS`. With `--sign`, the `ohos` build also holds `ohpcd-runner.signed`, the signed binary that goes into the application package. `scripts/sign-ohos.sh` signs it self-signed, or with a certificate when the certificate, the keystore and the key alias are given in environment variables (see [docs/development.md](docs/development.md)). Set the version with `VERSION=x.y.z`. The commit and the build time are recorded in the binary and shown by `ohpcd-runner version`. `make build` runs the first command.

## Run

The control plane is a separate service and is not part of this repository. There are two ways to use the runner: with a control plane, or registered with a GitHub repository as a self-hosted runner, which needs no control plane.

**As a Linux `strong` worker.** The worker host needs:

- the binary at `/opt/ohpcd-runner/bin/ohpcd-runner`, built with `scripts/build.sh linux-amd64`, or its path in `RUNNER_BIN`;
- `CONTROL_URL` set to the base URL of the control plane. The default, `http://127.0.0.1:8091`, reaches only a control plane running on the same host.

```bash
sudo CONTROL_URL=https://<control plane> bash deploy/strong_worker_host.sh
```

The script creates a dedicated system user, installs bubblewrap and sets up a user-level systemd service. The service keeps restarting until a registration ticket issued by the control plane is written to `/var/lib/ohpcd-runner/ticket.txt`, owned by the runner user with mode `0600`. The runner then registers and deletes the ticket file.

**A simulated HarmonyOS worker on Linux.** `deploy/ohos_sim_worker_host.sh` installs a second runner that registers with the identity of a HarmonyOS PC (`os = harmonyos`, isolation level `degraded`). Jobs run on the Linux host. It needs the same prerequisites.

**Inside a HarmonyOS application package, or from any other host process.** The host starts the binary as a child process and hands over the ticket through a file. In a HarmonyOS package the binary is also signed and declared in `module.json5`. Both ways are described in [docs/deployment.md](docs/deployment.md).

**As a self-hosted runner for a GitHub repository (experimental).** No control plane is needed. Generate a registration token on the *Runners* page of the repository, write it into a file with mode `0600`, and register:

```bash
ohpcd-runner github register --repo https://github.com/<owner>/<repository> --name <name> --labels <label> --token-file /path/to/registration.token --state-dir /path/to/state
ohpcd-runner github run --state-dir /path/to/state
```

The jobs of the workflows that name the label in `runs-on` then run on this machine. The steps are in "Connecting to GitHub directly" in [docs/deployment.md](docs/deployment.md); what differs from the official runner is in [docs/known-limitations.md](docs/known-limitations.md).

## Documentation

| Document | Content | Language |
|---|---|---|
| [docs/architecture.md](docs/architecture.md) | Components, lifecycle, trust boundaries, concurrency | English, [简体中文](docs/architecture.zh-CN.md) |
| [docs/roadmap.md](docs/roadmap.md) | What is done and what is planned next | English, [简体中文](docs/roadmap.zh-CN.md) |
| [docs/cli.md](docs/cli.md) | Subcommands, flags, environment variables, exit codes, events | English, [简体中文](docs/cli.zh-CN.md) |
| [docs/configuration.md](docs/configuration.md) | Every setting: where it is read from, defaults, precedence | English, [简体中文](docs/configuration.zh-CN.md) |
| [docs/job-runtime.md](docs/job-runtime.md) | What a job gets: working directory, environment, workflow commands, expressions, exit handling | English, [简体中文](docs/job-runtime.zh-CN.md) |
| [docs/deployment.md](docs/deployment.md) | Network check, host integration, HarmonyOS package, Linux workers, day-to-day operation | English, [简体中文](docs/deployment.zh-CN.md) |
| [docs/security.md](docs/security.md) | Worker identity, log redaction, syscall filtering, protection of the runner process | English, [简体中文](docs/security.zh-CN.md) |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Symptoms, the log lines to look for, what to do | English, [简体中文](docs/troubleshooting.zh-CN.md) |
| [docs/known-limitations.md](docs/known-limitations.md) | What does not work yet, and where behavior differs from GitHub Actions | English, [简体中文](docs/known-limitations.zh-CN.md) |
| [docs/development.md](docs/development.md) | Code structure, build and test | English, [简体中文](docs/development.zh-CN.md) |
| [protocol/PROTOCOL.md](protocol/PROTOCOL.md) | Protocol between the runner and the control plane | 简体中文, [English](protocol/PROTOCOL.en.md) |
| [docs/adr/](docs/adr/README.md) | Design records | 简体中文, [English](docs/adr/README.en.md) |

## Layout

| Path | Content |
|---|---|
| [`cmd/ohpcd-runner/`](cmd/ohpcd-runner/) | Entry point and subcommands |
| [`internal/`](internal/) | Runner packages: configuration, task lifecycle, execution, isolation, credentials, identity channel, the GitHub task source |
| [`pkg/`](pkg/) | Packages that other modules can import: expression engine, protocol client, logging |
| [`scripts/`](scripts/) | Build and signing scripts |
| [`protocol/`](protocol/) | Protocol text and the expression corpus |
| [`deploy/`](deploy/) | Host preparation and service installation for Linux workers |
| [`docs/`](docs/) | Documentation and design records |

## Develop

```bash
make check     # gofmt, go vet, go build, go test
```

The same commands run directly at the repository root: `gofmt -l .`, `go vet ./...`, `go build ./...`, `go test ./...`.

Tests that need bubblewrap, syscall filtering or `/bin/sh` run on Linux only and are skipped on Windows. See [docs/development.md](docs/development.md) and [CONTRIBUTING.md](CONTRIBUTING.md).

## Repositories

The project is published on two hosting platforms, and both hold the same content:

- GitHub: <https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner>. This is the primary repository; each release is published here first.
- GitCode: <https://gitcode.com/OpenHarmonyPCDeveloper/ohpcd-runner>. This is a mirror, synchronized after each release.

## Security

Report a vulnerability privately. See [SECURITY.md](SECURITY.md).

## License

Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Trademarks are covered by [TRADEMARKS.md](TRADEMARKS.md).
