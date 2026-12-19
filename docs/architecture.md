# OHPCD Runner architecture

[English](architecture.md) | [简体中文](architecture.zh-CN.md)

This document describes the OHPCD Runner, the worker-side executor of the OHPCD CI service. Paths are relative to the repository root, and `protocol/PROTOCOL.md` is cited by section number.

## 1. Overview

The Runner is one static binary written in Go with the standard library only. It connects to a control plane, claims tasks, runs each one inside the isolation level the worker declared, and reports results, logs and artifacts. The same code runs as a Linux service, as a child process of a host application, or inside a HarmonyOS application package.

It has two task sources. With a control plane as the source it speaks runner-protocol. With GitHub as the source (experimental) it registers with a GitHub repository as a self-hosted Actions runner and receives its jobs from GitHub (section 10).

| Part | Where it lives | Role |
|---|---|---|
| Control plane | A separate service, not in this repository | Queues tasks, decides which worker claims, issues credentials, stores results. Its verifier writes `completed` or `failed` from the reported result (ADR-002). |
| Runner | This repository | Registers the worker, claims tasks, starts job processes, reports |
| Job processes | Child processes started by the Runner through an isolation backend | Run the steps of one task |
| Code hosting platform | External service | Serves the source archives and action archives that the Runner downloads on the host side |
| GitHub | External service | With GitHub as the task source: registration, the message queue that hands out jobs, job details, step status, logs and results |

| Design goal | How the code enforces it |
|---|---|
| Outbound only | Every request to the control plane is sent by the Runner through `pkg/protocol.Client`. Its only listener is the loopback task API on `127.0.0.1` (`internal/task/taskapi.go`). |
| The Runner does not grade its own work | It reports result summaries and artifacts. The verifier writes `completed` (ADR-002). |
| Isolation is measured | The level comes from the backend's self-check at startup. A configured level above the measured one is a configuration error (`internal/isolation/select_linux.go`). |
| Credentials are short-lived | A one-time ticket, a 24-hour worker token renewed on a bounded chain, and one credential per task (`internal/runner/runner.go`, `internal/task/credential.go`). |
| Rejected writes are not retried | `pkg/protocol.Client` has no automatic retry. HTTP 409 ends the task and discards its local state (`internal/task/task.go`). |

Non-goals, as stated in the code:

- Running a job in a container, Docker actions, local JavaScript actions and `shell: cmd`. A job that declares a container fails in the "Set up job" step (`internal/executor/ciactions.go`, `ciactions_container.go`).
- Choosing the worker group or the task a worker receives (ADR-006, `protocol/PROTOCOL.md` §3.2).
- Accepting results. The Runner only checks what it can observe locally (section 3).

```mermaid
flowchart TD
  A["Register with a ticket"] --> B["Claim: task, lease, credential grants"]
  B --> C["Start, then heartbeat with the task ID"]
  C --> D["Run steps through the isolation backend"]
  D -->|"executor returned an outcome"| E["Upload artifact, then job log"]
  E --> F["Send result: the task enters verifying"]
  F --> G["Verifier writes completed or failed"]
  D -->|"executor failed"| H["Send fail"]
  H --> I["Control plane re-queues or discards the task"]
  D -.->|"cancel_requested, ci.actions"| J["Run if: always() steps, send result cancelled"]
  J --> K["Task ends in dead_letter"]
  D -.->|"cancel_requested, other task types"| H
  D -.->|"HTTP 409: lease lost"| L["Stop, clean up, write nothing back"]
```

## 2. Components

The table lists each package and its non-test imports, so the dependency direction can be read from it. `pkg/protocol`, `internal/seal`, `internal/secrets`, `internal/miniyaml`, `internal/version`, `pkg/expr` and `pkg/logx` import the standard library only. No package imports a third-party module. `internal/testutil/fakecontrol`, a fake control plane for tests, imports `pkg/protocol` only and is not listed.

| Package | Responsibility | Imports (non-test) |
|---|---|---|
| `cmd/ohpcd-runner` | Entry point and subcommands: `version`, `self-check`, `status`, `register`, `run`, `github register`, `github run`, `github forget`, `netcheck`, `seal`, `tasktool`. Parses configuration, selects the isolation backend, wires the executors and the identity store. | `internal/config`, `internal/executor`, `internal/ghjob`, `internal/ghsource`, `internal/identchan`, `internal/isolation`, `internal/netcheck`, `internal/runner`, `internal/seal`, `internal/secrets`, `internal/version`, `pkg/logx`, `pkg/protocol` |
| `internal/config` | Defaults, validation and precedence: command-line flags, then `OHPCD_RUNNER_*` environment variables, then platform defaults. | `internal/secrets`, `pkg/logx`, `pkg/protocol` |
| `internal/runner` | Worker main loop: registration, token renewal, worker heartbeat, claim rounds, concurrency slots, backoff, shutdown. | `internal/config`, `internal/executor`, `internal/isolation`, `internal/secrets`, `internal/task`, `internal/version`, `pkg/logx`, `pkg/protocol` |
| `internal/task` | Lifecycle of one task: task heartbeat, start, executor call, artifact, job log, cleanup, result or failure. Also the loopback task API, source fetch and the task credential. | `internal/executor`, `internal/isolation`, `pkg/logx`, `pkg/protocol` |
| `internal/executor` | Executors for `ci.job`, `ci.actions` and external executors, and the classification of failures. | `internal/config`, `internal/isolation`, `internal/miniyaml`, `pkg/expr`, `pkg/logx`, `pkg/protocol` |
| `internal/ghsource` | GitHub task source: registration and token exchange, the conversion of the job message that GitHub sends into the input of the `ci.actions` executor, source archives and action archives through the GitHub API, the message loop, the renewal of the lease, and the reporting of step status, logs and results. | `internal/executor`, `pkg/logx` |
| `internal/ghjob` | Runs one job of the GitHub task source in the isolation backend and reports its outcome. | `internal/config`, `internal/executor`, `internal/ghsource`, `internal/isolation`, `pkg/logx`, `pkg/protocol` |
| `internal/isolation` | Backend selection and level measurement, the `bwrap` and `workspace` backends, stray-process cleanup. | `internal/config`, `internal/seal` |
| `internal/seal` | Syscall filter for job processes. | Standard library only |
| `internal/secrets` | Worker identity record and host ID. | Standard library only |
| `internal/identchan` | Identity channel: the token is kept by the host application and reached over a socket on file descriptor 3. | `internal/secrets` |
| `internal/netcheck` | Network self-check: root certificates, name resolution, TCP connection, TLS handshake. | `pkg/protocol` |
| `internal/miniyaml` | YAML subset parser for `action.yml`. | Standard library only |
| `internal/version` | Version, commit and build date. | Standard library only |
| `pkg/protocol` | Types and errors of runner-protocol 1.0 to 1.4, and the HTTP client. | Standard library only |
| `pkg/expr` | Parser and evaluator for the Actions expression subset and `${{ }}` templates. | Standard library only |
| `pkg/logx` | Structured logging with secret redaction, log rotation and the event writer. | Standard library only |

The call chain is `cmd/ohpcd-runner` → `internal/runner` → `internal/task` → `internal/executor` → `internal/isolation`. With GitHub as the task source it is `cmd/ohpcd-runner` → `internal/ghjob` → `internal/executor`, `internal/ghsource` and `internal/isolation`.

## 3. Lifecycle

| Stage | What the Runner does |
|---|---|
| Registration | Reads the one-time ticket from the file named by `--ticket-file`, from the environment or from the identity channel. Calls `POST /v1/runners/register` with hostname, OS, capabilities, `max_concurrent_tasks`, protocol version, isolation level and task types. Stores the returned `worker_id`, `tenant_id` and 24-hour `worker_token`, then deletes the ticket file. A stored registration that differs in hostname, protocol version, isolation level, task types, capabilities or concurrency limit is replaced by a new registration (`internal/runner/runner.go`). |
| Polling, claiming and execution | Calls `POST /v1/runners/claim`. Long polling lets the control plane wait up to `--claim-wait-ms` (default 10 s). Without long polling the Runner polls every `--poll-ms`. A claim returns the task, a lease (`fencing_token`, `lease_ttl_sec`) and credential grants. The Runner sends a task heartbeat at once, calls `start`, runs the executor chosen by `task.type` (section 4) and reports step progress. |
| Heartbeat and lease | Sends a worker heartbeat without a task ID at `heartbeat_interval_sec` (clamped to 1 s to 5 min). Sends a task heartbeat at the shortest of that interval, one third of the lease TTL and the configured cap (default 10 s). A task heartbeat renews the lease and returns `task_status`. The worker heartbeat also carries the version of the runner and its `cleaning` state (protocol 1.4, §3.25). |
| Cancellation | `task_status: cancel_requested` closes the cancel channel of the task. A `ci.actions` job stops the running step, runs the steps whose `if` still holds and reports conclusion `cancelled`. When the grace period (default 300 s) ends first, the task is stopped and sent to `/fail`. Other task types stop at once and send `/fail` with `is_infra_error: false`. |
| Reporting results | On success: artifact (`PUT .../artifact`), job log (`PUT .../logs`, best effort), then `POST .../result`. On failure: cleanup, a final progress report, then `POST .../fail`. An HTTP 409 stops the task. Its local state is discarded and nothing is written back. |
| Task-scoped credentials | Each grant is exchanged at `POST /v1/credentials/resolve` for a value that goes only into the step environment. With protocol 1.3 the claim may carry a `task_credential` for task-level requests. It lives in memory, is replaced by a task heartbeat and is dropped when the task ends. Scoped tokens are revoked when the result is accepted (`protocol/PROTOCOL.md` §3.7). |

### Task states

The state machine belongs to the control plane (`protocol/PROTOCOL.md` §4). The table lists the transitions the Runner takes part in.

| State | Entered when | Left when |
|---|---|---|
| `queued` | The control plane creates the task, re-queues a failed task after a backoff of 30 s, 2 min or 10 min, or finds an expired lease with attempts left | A worker claims the task |
| `claimed` | The control plane accepts a claim | The Runner calls `start` |
| `running` | The Runner calls `start` | The Runner sends `result`, `fail` or `ask-approval`, the lease expires, or the lease is handed back |
| `waiting_human` | The Runner calls `ask-approval` | The control plane records approval (back to `running`) or rejection (`dead_letter`) |
| `verifying` | The Runner sends `result` | The verifier accepts (`completed`) or rejects (`failed`) |
| `completed`, `failed` | The verifier | Final states |
| `lease_expired` | The control plane finds an expired lease | The control plane re-queues the task or sends it to `dead_letter` |
| `dead_letter` | Attempts are exhausted, an approval is rejected, a task is cancelled before being claimed, or a cancelled task is returned | Final state |
| `cancel_requested` | The control plane records a cancel request for a claimed task and returns it in `task_status` | The Runner returns the task, or the control plane reclaims the lease after 600 s |
| `waiting_children`, `waiting_answer`, `ready_to_resume` | The Runner hands the lease back through a task-tree request (protocol 1.1, §3.16 to §3.22) | The control plane makes the task claimable again with a `resume` payload |

### Decisions and checks

The control plane decides, and the Runner does not override:

- which task a worker may claim, and whether the worker's isolation level satisfies `isolation_requirement`. The Runner does not evaluate that field (`protocol/PROTOCOL.md` §5, rule 7);
- whether a registration, a credential or an approval is granted;
- how often a task is retried, and whether an error counts as an attempt (ADR-001);
- the final state of a task (ADR-002).

The Runner checks what it can observe locally and reports the outcome: the isolation the host provides (`Backend.SelfCheck`), whether a declared artifact exists and matches a declared `sha256`, and whether a required test report is present (`internal/executor/cijob.go`). A missing report fails the task. The Runner does not produce a pass.

## 4. Job execution pipeline

| Stage | Behaviour | Source |
|---|---|---|
| Prepare | The backend creates a one-off task directory and, next to it, an auxiliary directory for the Runner's own files. | `internal/isolation/types.go` |
| Parse | `ci.job`: 1 to 200 steps, `run` up to 16 KiB per step, `env` names without the `OHPCD_` prefix. `ci.actions`: up to 100 steps, `run` up to 256 KiB. A preflight pass rejects unsupported or invalid constructs before any step runs. | `internal/executor/cijob.go`, `ciactions.go` |
| Fetch inputs | The Runner downloads on the host side, not in the sandbox: `fetch` files, the source for `actions/checkout` (from the control plane, or directly from an allowed host of the code hosting platform in protocol 1.2), and archives for `uses` steps. Only `https` is accepted. | `internal/task/fetch.go`, `source.go`, `sourcedirect.go` |
| Resolve secrets | Each secret label is exchanged for the value of a scoped token. The value goes into the environment of the step and is registered with the log redactor. | `internal/task/task.go`, `internal/executor/cijob.go` |
| Run steps | The `run` text is written to a script file and passed to the shell: `sh -c` for `ci.job`, `bash -e {0}` by default for `ci.actions`. The backend starts each step in its own process group and captures its output. For `ci.job`, a step that exits non-zero or times out fails the task. | `internal/executor/cijob.go`, `ciactions.go`, `internal/isolation/workspace.go` |
| Evaluate expressions | `ci.actions` evaluates step `env` first, then `if`. A failure in either is a step failure that `continue-on-error` does not cover. After a failure or a cancel request, steps without `if` are skipped and `if: always()` steps run. | `internal/executor/ciactions.go`, `pkg/expr` |
| Environment and files | The step environment holds the backend's base environment, task identifiers, job `env` and secrets. `HOME` and `TMPDIR` are appended last, so a job cannot replace them. After a step the Runner processes `GITHUB_ENV`, `GITHUB_OUTPUT`, `GITHUB_PATH` and `GITHUB_STEP_SUMMARY`. | `internal/isolation/workspace.go`, `internal/executor/ciactions_commands.go` |
| Collect outcome | `ci.job`: a test report in `json` or `junit` format, the declared artifact and an optional result JSON. `ci.actions`: a result file with the job conclusion, at `.ohpcd-ci/job-result.json` by default. For `ci.actions` a failed step is not a task failure: the file is uploaded and reported, and `/fail` is sent only when the Runner cannot run the job (ADR-005). | `internal/executor/cijob.go`, `ciactions.go` |
| Return logs | Step output passes the redactor on its way to the Runner log. `ci.actions` also writes a job log in NDJSON with the record kinds `header`, `step`, `out` and `end`. | `pkg/logx`, `internal/executor/ciactions_log.go` |
| Clean up | The backend stops processes left by the task and removes the task and auxiliary directories. The cleanup result goes into the final progress report. When a directory cannot be removed, the Runner restores the permissions inside it and tries again. Until the directory is removed, or set aside under a name that starts with `leftover-` after three more rounds, the worker takes no new tasks. This applies when the control plane is the task source; with GitHub as the task source the directory is removed once. | `internal/isolation/reaper.go`, `internal/task/task.go`, `internal/runner/cleanup.go` |

`pkg/expr` evaluates the expression subset of `protocol/PROTOCOL.md` §3.13: the contexts allowed at each position (`EvalOptions.AllowedRoots`), the status functions `always`, `cancelled`, `failure` and `success`, and `hashFiles()`. The engine does not read files. The executor supplies `hashFiles()` through `EvalOptions.HashFiles`. The control plane implements the same subset, and `protocol/expr-cases.json` is the corpus on which both must agree.

## 5. Trust boundaries and security model

### Isolation levels (ADR-004)

| Level | Kernel boundary | What a job process gets | What it does not get |
|---|---|---|---|
| `strong` | Yes. bubblewrap starts each step in new user, PID, network, IPC and UTS namespaces with all capabilities dropped (`internal/isolation/bwrap.go`). | Read-only system directories, a synthetic `/etc`, the task directory at `/work`, a tmpfs `/tmp`, and per-step cgroup limits through a systemd scope. | Network access, other processes, the state directory. |
| `workspace` | No. | A one-off task directory with its own `.home` and `tmp`, and only the environment variables the Runner passes. | A kernel boundary. The job runs as the Runner's system user and can reach what that user can reach (`internal/isolation/reaper.go`). |
| `degraded` | No. | The `workspace` backend at the lower level. This is the default for the HarmonyOS build (`internal/config/defaults_ohos.go`). | The same as `workspace`. |

`strong` is registered only when the self-check finds namespaces, cgroup limits and network isolation in place (`internal/isolation/types.go`, `select_linux.go`). Rules that hold at every level:

- The worker token, scoped tokens and the task credential never enter the task directory or a step environment, and no secret appears in a log line. Every line is scrubbed against the registered secrets before it is written, including their JSON-escaped forms (`pkg/logx/logx.go`). A secret requested by the job is placed in the environment of that step only.
- Downloads are made by the Runner on the host side. The sandbox has no network, and it is not relaxed to give the job one (`protocol/PROTOCOL.md` §5, rule 12).
- A `ci.job` step receives a restricted token for the loopback task API. The API listens on `127.0.0.1` with a random port. With the restricted token a step can call `ctx`, `report` and the task-tree requests listed for the task, and cannot obtain a credential (`internal/task/taskapi.go`).

### Credential storage and rotation

| Credential | Lifetime | Where it is kept | Rotation |
|---|---|---|---|
| Registration ticket | One use | The ticket file, the environment, or the identity channel | None. The ticket file is deleted after registration. |
| `worker_token` | 24 hours | `worker.json` in file mode. The keystore of the host application in identity-channel mode. | Renewed at `POST /v1/runners/renew` when less than `renew_before_sec` (default 21600 s) remains. The renewal chain is capped by the control plane (default 30 days). After the cap a ticket is needed. |
| Scoped token | One task | Process memory | Revoked when the result is accepted |
| Task credential | One task | Process memory only | Replaced by a task heartbeat when less than a third of its validity remains. Dropped when the task ends. |
| GitHub registration token | One use, valid for one hour. Only with GitHub as the task source | The file named by `--token-file` | None. The file is deleted after the registration |
| GitHub runner credential | Until the runner is removed from the repository. Only with GitHub as the task source | `github.json` in the state directory, file `0600` | None in this version |
| GitHub job token | One job | Process memory. A step receives it only where the workflow uses `${{ github.token }}` | Issued by GitHub for each job |

### Syscall filter and identity channel

`internal/seal` installs a seccomp filter in each job step after `PR_SET_NO_NEW_PRIVS`. Four calls fail with `EPERM`: `ptrace`, `process_vm_readv`, `process_vm_writev` and `pidfd_getfd`. All other calls are allowed. The filter is inherited across `exec` and exists only on Linux arm64 and x86_64. It is not a sandbox. When it cannot be installed, the step is restarted without the filter and a notice is added to the step output. The task is not failed for that reason (`internal/isolation/seal.go`, `workspace.go`). `OHPCD_RUNNER_NO_SEAL=1` turns the filter off. When `run` starts on Linux, the Runner makes itself non-dumpable (`PR_SET_DUMPABLE 0`) unless `OHPCD_RUNNER_DUMPABLE=1` is set, so that other processes of the same user, including job processes, cannot read its memory through `ptrace` or `/proc/<pid>/mem` and cannot reopen its file descriptors (`internal/seal/hide_linux.go`). A failed setting only logs a warning (`cmd/ohpcd-runner/main.go`).

With `--identity-fd`, the host application passes one end of an `AF_UNIX` socketpair as file descriptor 3 and keeps the worker token. The Runner sends one JSON object per line (`load`, `save`, `clear`, `ticket`). A line is at most 64 KiB, and each request has a 10 s deadline. End of file, a write error, a timeout or unsolicited data marks the channel as broken. The Runner then claims no new task, lets running tasks finish and report, and exits with code 6 (`internal/identchan/identchan.go`, `cmd/ohpcd-runner/main.go`).

## 6. Concurrency model

| Goroutine | Created by | Work |
|---|---|---|
| Main loop | `runner.Run` | Waits on the worker context, the heartbeat ticker, `kick`, the poll timer and the results of claim rounds. |
| Claim round | Main loop, one per round | Sends one claim request, which may wait for long polling. It runs separately so that a pending claim does not block heartbeats or token renewal. |
| Task | Claim round, one per claimed task | Runs the lifecycle of one task and starts each job process through the backend. |
| Task heartbeat | Task goroutine | Sends the task heartbeat and handles `renewed`, `task_status` and a replaced credential. |
| Channel watcher | Identity channel store | Detects that the host application closed the channel while no request is pending. |

| Primitive | Purpose |
|---|---|
| `slots` | Buffered channel with capacity `MaxConcurrent` (default 1, range 1 to 64). A claimed task takes a slot, and a finished task releases it. |
| `kick` | Buffered channel of size 1. A released slot wakes the main loop for the next claim without waiting for the poll timer. |
| `cancel`, `cancelled`, `handed` | Per-task contexts and channels. `cancel` is cancelled when the lease is lost or the worker stops. `cancelled` and `handed` are closed once, when a cancel request arrives and when the lease is handed back. A detached context with a 20 s timeout sends the final report. |
| `leaseLost` | Atomic flag set by the first HTTP 409, so that one goroutine handles the loss. |
| `mu`, `reregMu` | Runner mutexes. `mu` guards the identity and the counters. `reregMu` serializes a new registration against token renewal. |

| Event | What happens |
|---|---|
| `SIGINT` or `SIGTERM` | The worker context is cancelled (`signal.NotifyContext` in `cmd/ohpcd-runner/main.go`). No new claim is made. The context of each task is cancelled, the running step is killed, and the task sends its final report. The Runner exits after a drain of up to 30 s. |
| Cancel request from the control plane | A task heartbeat returns `cancel_requested` and `cancelled` is closed. The running step is killed. A `ci.actions` job runs its remaining `if: always()` steps under a timer of `CancelGrace` (default 300 s), then reports conclusion `cancelled`. |
| Lease lost | HTTP 409 sets `leaseLost`. The task context is cancelled, the step is killed, local state is cleaned up and nothing is written back. |
| Timeout | `RunSpec.Timeout` expires. `cmd.Cancel` kills the process group, and the step is recorded as timed out. |
| Stray process, `bwrap` backend | Each step has its own process group and, when available, its own systemd scope. A cancel kills the group and the scope (`internal/isolation/bwrap.go`). |
| Stray process, `workspace` backend | On Linux the Runner becomes a sub-reaper at startup. At task end it kills orphans that were reparented to it and are not its own children, and processes of the same user whose working directory is under the task directory. Both passes are repeated, at most 12 times. A background process that left its process group and moved its working directory outside the task directory is not found. On other platforms the cleanup does nothing (`internal/isolation/reaper.go`, `reaper_other.go`). At startup the backend also removes leftover `task-*` directories of an interrupted run (`SweepStale`), and in a work directory that carries its mark file also the directories that were set aside earlier (`leftover-*`). |

## 7. State and files

| Path under the state directory (default `/var/lib/ohpcd-runner`) | Purpose | Permissions |
|---|---|---|
| `worker.json` | Worker identity: `worker_id`, `tenant_id`, `worker_token`, expiry, heartbeat and renewal hints, registration fingerprint, control endpoint | File `0600` in a directory created with `0700`. A file with bits set for group or others is refused (`internal/secrets/store.go`). |
| `worker.json.prev` | The previous identity, kept when the record is replaced. Only the latest copy is kept. | Created by renaming the old file. |
| `host-id` | Stable host identifier | `0600` |
| `ticket.txt` | Registration ticket, written by the operator or by the deploy script | Owner is the worker user, `0600`. Deleted after registration. |
| `ticket-not-removed.json` | Note left when the ticket file could not be removed after registration. `ohpcd-runner status` reports it. | `0600` |
| `work/task-<task id>/` | One-off task directory: the working directory of the job, `.home`, `tmp`, and `.ohpcd-ci/` with step scripts, file commands, the result file and downloaded actions. A resumed task also gets `.ohpcd-resume/`. | Created by the backend and removed when the task ends. |
| `work/task-<task id>.etc/` | Auxiliary directory next to the task directory: synthetic `/etc` files for the sandbox, `cgroup.txt`, the job log | Created by the backend and removed when the task ends. |
| `github.json` | With GitHub as the task source: the registration (repository, runner id and name, labels, service addresses, the client id used to exchange tokens) and the long-lived private key | File `0600`, written to a temporary file first and then renamed. On reading, the file must be a regular file of at most 64 KiB without a permission bit for group or others (`internal/ghsource/store.go`) |
| `work/task-gh-<job id>/` | With GitHub as the task source: the one-off directory of one job | Created with mode `0700` and removed when the job ends |
| File named by `--log-file` | Runner log. The default output is standard error. | Rotated at 5 MiB per file. 3 older files are kept. |

## 8. Cross-platform support

| File with `//go:build linux` | What it provides | Other platforms |
|---|---|---|
| `internal/isolation/bwrap.go`, `select_linux.go` | The `bwrap` backend and the backend selection | Only the `workspace` backend, at the platform default level (`select_other.go`). |
| `internal/isolation/reaper_linux.go` | Sub-reaper and working-directory scan for stray processes | Not available. `BecomeSubreaper` returns an error (`reaper_other.go`). |
| `internal/seal/install_linux.go`, `hide_linux.go` | The syscall filter and the non-dumpable Runner | Unsupported (`install_other.go`, `hide_other.go`). |
| `internal/identchan/cloexec_linux.go` | Linux variant of the identity channel setup | `cloexec_other.go` |

### HarmonyOS

- The build tag `ohos` selects `internal/config/defaults_ohos.go`: default OS `harmonyos`, capabilities `harmonyos` and `shell`, default isolation level `degraded`, and a `PATH` made of HarmonyOS system directories.
- `scripts/build.sh ohos` builds with `GOOS=linux GOARCH=arm64 -tags ohos` and `CGO_ENABLED=0`. With `--sign` it calls `scripts/sign-ohos.sh`, which signs the binary with the `binary-sign-tool` from DevEco Studio and adds a permission section from `scripts/ohos-perm.json` (`ohos.permission.INTERNET`). The script comments state that the signature is required for executables in a HarmonyOS package on API 24 and later, that the binary is self-signed for development and signed with a certificate for release packages, and that the permission list must not exceed the permissions of the host application package.
- `scripts/build.sh` also builds `linux-amd64`, `linux-arm64` and `all`. It writes the binary, `VERSION` and `SHA256SUMS` to `dist/<target>/`.

### Windows

- Tests that need `/bin/sh` run only on Unix-like platforms (`internal/isolation/workspace_test.go`, `internal/executor/cijob_test.go`, `internal/task/task_test.go`). `ci.job` and external executors need `/bin/sh` (`internal/executor/cijob.go`, `external.go`). `scripts/build.sh` defines no Windows target.
- Tests are skipped on Windows where creating a symbolic link needs a privilege, where directory permission bits have no effect, or where the task directory cannot be moved (`internal/executor/ciactions_archive_test.go`, `ciactions_expr_test.go`).
- Tests that need Windows PowerShell exist for `ci.actions` (`internal/executor/ciactions_log_run_test.go`). On Windows the executor chooses `pwsh`, then `powershell`, as the default shell (`internal/executor/ciactions.go`). Source files specific to Windows are `proc_windows.go` in `internal/isolation` and `perms_windows.go` in `internal/secrets`.
- Windows has no process groups. Right after the process of a step starts, it is placed in a job object, and the processes it starts afterwards belong to the same job (`internal/isolation/proc_windows.go`). When the step times out or the job is cancelled, the whole job is ended, so a step that was started through a launcher stops with the launcher. A process that the step left in the background on purpose keeps running after the step, as on Unix-like platforms.

## 9. Protocol versions

| Version | Added | Source |
|---|---|---|
| 1.0 | Register, claim, start, heartbeat, progress, artifact, result, fail, ask-approval, credential resolve, model key and token renewal (§3.1 to §3.12). The same source file also holds the parts that not every worker uses: `task_types` in registration, `task_status` in the heartbeat, the `ci.actions` payload (§3.13), the job log (§3.14) and the source archive (§3.15). | `pkg/protocol/protocol.go` |
| 1.1 | `protocol_version` in the registration request. The task tree with `resume` (§3.16 to §3.22). The states `waiting_children`, `waiting_answer` and `ready_to_resume`. A task heartbeat interval of at most 10 s. The restricted step token. | `pkg/protocol/protocol11.go` |
| 1.2 | Source fetched directly from the code hosting platform (§3.23): `source` in the claim, a source ticket endpoint, `source` in the result. It is not announced as a separate version number. | `pkg/protocol/protocol12.go` |
| 1.3 | The task credential and the identity channel (§3.24). The binary registers with `protocol_version: "1.3"`. | `pkg/protocol/protocol13.go` |
| 1.4 | Two optional fields in the worker-level heartbeat: the version of the runner and the `cleaning` state (§3.4, §3.25). The binary still registers with `protocol_version: "1.3"`. | `pkg/protocol/protocol14.go` |

Rules between versions:

- Each version only adds. Existing types, fields and values are not changed, and new fields are optional. A new field that cannot be decoded is treated as absent: a malformed `source` or `task_credential` does not fail the claim, and the Runner keeps the behaviour of the previous version (`pkg/protocol/protocol11.go`, `protocol12.go`, `protocol13.go`).
- A saved registration written by a Runner of another protocol version is replaced by a new registration at startup (`internal/runner/runner.go`). Tasks that require a newer version are dispatched only to workers registered with it (`protocol/PROTOCOL.md` §3.1).

## 10. GitHub task source (experimental, ADR-007)

With GitHub as the task source the Runner does not use a control plane. It registers itself with one GitHub repository as a self-hosted runner and receives the jobs of the workflows of that repository. `github.com` is the only supported host. The GitHub interfaces it uses have no public documentation and no compatibility promise. The implementation follows the official actions/runner client of version 2.339.0, which is also the version the Runner reports at registration. When GitHub changes these interfaces, this part has to change with them.

Status: verified against the GitHub service on Linux x86_64, namely registration, receiving jobs, renewing the lease, check-out through the GitHub API, step status, logs and results, a job cancelled while it was running, and a step that exits with a code other than `0`; and on a HarmonyOS PC, namely registration, receiving jobs, check-out through the GitHub API, compiling and running a C++ program with its test cases, step status, logs and results, and a step that exits with a code other than `0`. Not verified yet: the report that follows a job timeout, expressions in `if`, `with` and `env`, and remote actions.

| Stage | What the Runner does | Source |
|---|---|---|
| Register | `github register` reads the registration token from a file, generates an RSA key pair, registers the runner with the repository under a name and labels, and stores the result together with the private key in `github.json` | `internal/ghsource/register.go`, `store.go` |
| Wait for jobs | `github run` opens a session on the message service of GitHub and polls it with long polling. A job arrives as a job request, a cancellation as a cancellation message. A session that is no longer valid is opened again | `internal/ghsource/broker.go`, `listener.go` |
| Get the job | The Runner acknowledges the request, fetches the job details from the address named in the request and records the job as running. It renews the lease every 60 seconds and starts the job after the first renewal has succeeded | `internal/ghsource/runservice.go` |
| Convert | GitHub has expanded the workflow on its side already: the job message states what each step refers to. The Runner converts the message into the input of the `ci.actions` executor. Values that contain `${{ }}` arrive as expression tokens and are restored to `${{ }}`, so that they are evaluated on the worker | `internal/ghsource/jobmessage.go`, `jobconvert.go` |
| Run | `internal/ghjob` runs the job in the isolation backend, one job at a time, through the pipeline of section 4. The Runner downloads the source archive and the archives of remote actions through the GitHub API, not with `git` | `internal/ghjob/ghjob.go`, `internal/ghsource/archive.go` |
| Report | Each step updates its status on GitHub. Logs are uploaded in blocks of 2 MiB. The result of the job is reported with its conclusion and its outputs | `internal/ghsource/results.go`, `results_reporter.go` |

Rules of this source:

- Outbound only, as with the control plane. The worker needs no inbound port.
- One job at a time. A job that arrives while another one is running waits.
- When GitHub cancels the job, the running step is stopped, the wrap-up steps (`if: always()` and similar) still run, and the job is reported as cancelled. When the wrap-up steps have not finished when the grace period of `--cancel-grace` (60 seconds by default) ends, the job is stopped by force.
- When the lease cannot be renewed any more after the first renewal has succeeded, the job no longer belongs to this runner. It is stopped, and the result is reported with the conclusion `abandoned`.
- Reporting is best effort. A step whose status or log could not be reported does not change the conclusion of the job. Log output that cannot be uploaded in time is kept in memory up to 4 MiB; what goes beyond is dropped, and the next block that is uploaded ends with a line that says how much was dropped.
- A job that cannot run, because the message contains something this Runner cannot do (a job container, a service container, a background step), fails in the "Set up job" step on GitHub with one line of reason.

How to connect a runner to a repository is described in [Deployment and integration](deployment.md). The credentials of this source are listed in the table in section 5 and in the [security model](security.md).

## 11. Extension points

| Extension point | Contract | Built-in implementations | Wired in |
|---|---|---|---|
| Isolation backend | `isolation.Backend`: `Prepare`, `Run`, `Cleanup`, `SelfCheck`, `Caps`, `Level` and related methods | `bwrap`, `workspace` | `isolation.Select` (`internal/isolation/select_linux.go`) |
| Executor in the binary | `executor.Executor`: `Type()` and `Run(*Context)` | `ci.job`, `ci.actions` | The executor map in `cmd/ohpcd-runner/main.go` |
| External executor | A command started as `/bin/sh -c <command>`. The task description arrives on standard input. The result is the last JSON object on standard output. | None. The integrator supplies it. | `--executor <type>=<command>` (`internal/executor/external.go`) |
| Source fetch | `executor.SourceFetcher` and the function type `executor.ArchiveDownloader` | Relay through the control plane (§3.15). Direct fetch by archive or by `git` (§3.23). | The `Source` and `DownloadArchive` callbacks in `executor.Context` |
| Expression host function | `expr.HashFilesFunc` | `hashFiles()` in the `ci.actions` executor | `EvalOptions.HashFiles` |
| Identity storage | `secrets.Store`: `Load`, `Save`, `Clear` | `FileStore`, `MemoryStore`, the identity channel store | `cmd/ohpcd-runner/main.go` |

A new isolation backend, a built-in executor or a new task source is a change to this repository. An external executor needs no change to the Runner.

## Related documents

- [Protocol reference](../protocol/PROTOCOL.md): endpoints, payload formats and the task state machine.
- [Design records](adr/README.md): ADR-001 to ADR-007, the reasons for the decisions cited above.
- [Roadmap](roadmap.md): what is done and what is planned next.
