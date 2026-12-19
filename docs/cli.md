# Command-line reference

[English](cli.md) | [简体中文](cli.zh-CN.md)

This document covers every subcommand, flag, standard output and exit code of the `ohpcd-runner` binary. For the accepted range, the validation rules and the platform default of each flag, see the [configuration reference](configuration.md).

## Invocation rules

| Item | Rule |
|---|---|
| Form | `ohpcd-runner <subcommand> [flags]`. Without a subcommand, the usage is written to standard error and the exit code is `2`. With an unknown subcommand, `未知子命令：<name>` and the usage are written to standard error, and the exit code is `2` |
| Flag syntax | Flags are parsed by the `flag` package of the Go standard library: `-url` and `--url` are equivalent. A non-boolean flag is written `--url value` or `--url=value`. A boolean flag without a value is true; to turn it off, write `--json=false` |
| Invalid flags | When the syntax is wrong, `ohpcd-runner: <reason>` is written to standard error and the exit code is `2`. When there are extra positional arguments, `多余的参数：...` is written and the exit code is `2` |
| Environment variables | Most flags have an equivalent environment variable `OHPCD_RUNNER_<uppercase name>` (the exceptions are in the table below). The command line takes precedence over environment variables, and environment variables take precedence over platform defaults |
| Sensitive values | There are no command-line flags for the ticket, the worker token and the GitHub registration token. The ticket is given through `--ticket-file`, an environment variable or the identity channel; the GitHub registration token through `--token-file` of `github register` |
| Standard streams | Logs are written to standard error (to a file with `--log-file`). Standard output carries only structured results: the replies of `--json`, `--events`, `netcheck` and `tasktool` |

## Subcommands

| Subcommand | Purpose | Network | Exit code |
|---|---|---|---|
| `version` (`-v`, `--version`) | Prints the version, the protocol, the isolation level and the capabilities that are the platform defaults. `--json` prints JSON | No | `0` |
| `help` (`-h`, `--help`) | Writes the usage to standard error | No | `0` |
| `self-check` | Self-check: child process, state directory, reachability of the control plane (probed only when `--url` is given) | During the probe | `0` when everything passes, `3` when something is wrong |
| `status` | Worker status: control plane address, hostname, isolation level, task types, worker id and token expiry. When the worker is not registered it prints `未注册——<reason>`. `--json` prints the same content as JSON, where `needs_register` and `reason` say why a new registration is needed | No | `0` |
| `register` | Registers with a one-time ticket, then exits | Yes | `0` on success; the other codes are in the table below |
| `run` | Main loop: registration, renewal, claim, execution | Yes | See the table below |
| `github register` | With GitHub as the task source (experimental): registers the runner with one GitHub repository and stores the registration in the state directory, then exits | Yes | `0` on success; the other codes are in the table below |
| `github run` | With GitHub as the task source: reads the saved registration, waits for the jobs of the repository and runs them, one at a time | Yes | See the table below |
| `github forget` | Deletes the GitHub registration saved on this machine. On GitHub the runner stays registered | No | `0` when there was no registration or it has been deleted |
| `tasktool` | Lets a task process talk to the control plane through the loopback API of this task | Loopback only | See "tasktool" |
| `netcheck` | Network self-check: root certificates, name resolution, TCP connection, TLS handshake (handshake only, no request is sent) | Yes | `0` when all pass, `1` when a check fails, `2` on a usage error |
| `seal` | Installs the syscall filter, then runs a command: `ohpcd-runner seal [--status-fd <number>] -- <command> [arguments...]` | No | `2` on a usage error, `1` when the filter cannot be installed, otherwise the same as the target command |
| `seal-inner` | Internal subcommand, started by `seal`; not for external use | No | — |

`github` without a subcommand writes `ohpcd-runner github: 缺少子命令（register / run / forget）` to standard error, an unknown one `未知的 github 子命令：<name>`. Both exit with code `2`.

<!-- Source: cmd/ohpcd-runner/main.go, cmd/ohpcd-runner/netcheck.go, cmd/ohpcd-runner/github.go, cmd/ohpcd-runner/github_run.go, internal/seal/command.go -->

## Flags

"Common" means that the five subcommands `version`, `self-check`, `status`, `register` and `run` all accept the flag.

| Flag | Applies to | Environment variable | Default | Description |
|---|---|---|---|---|
| `--url <address>` | Common | `OHPCD_RUNNER_URL` | Empty | Base URL of the control plane. Required by `run` and `register`, written as `http(s)://host[:port]`. It must not carry a user name and a password; one that does is a configuration error |
| `--allow-insecure-http` | Common | `OHPCD_RUNNER_ALLOW_INSECURE_HTTP=1` | Off | Allows plain `http` to a control plane that is not on the local host, and logs a warning at startup |
| `--ticket-file <path>` | Common | `OHPCD_RUNNER_TICKET_FILE` | Empty | One-time ticket file. Deleted once registration succeeds. It must be a regular file of at most 4 KiB, and on Unix-like systems it must not be readable or writable by group or others (mode `0600`, for example). Anything else is treated as a missing ticket: the Runner asks for a new ticket and exits with code `5` |
| `--state-dir <path>` | Common | `OHPCD_RUNNER_STATE_DIR` | `/var/lib/ohpcd-runner` | State directory: identity file, host id |
| `--work-root <path>` | Common | `OHPCD_RUNNER_WORK_ROOT` | Empty (that is, `<state directory>/work`) | Root of the one-off directory that each task gets. A relative path is made absolute against the current directory of the runner at startup |
| `--hostname <name>` | Common | `OHPCD_RUNNER_HOSTNAME` | Empty (that is, `<prefix>-<stable id>`) | Hostname used for registration |
| `--isolation <level>` | Common | `OHPCD_RUNNER_ISOLATION` | `auto` | `auto`, `strong`, `workspace`, `degraded`. The level can only be set below the result of the self-check |
| `--executor <type>=<command line>` | Common | `OHPCD_RUNNER_EXECUTOR` | None | External executor. May be repeated; the environment variable separates entries with commas |
| `--ca-bundle <path>` | Common | `OHPCD_RUNNER_CA_BUNDLE` | Empty (the system root certificates are used) | PEM file of root certificates |
| `--log-level <level>` | Common | `OHPCD_RUNNER_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `--base-path <path>` | Common | `OHPCD_RUNNER_PATH` | Platform default (see the configuration reference) | `PATH` of task child processes |
| `--task-home <path>` | Common | `OHPCD_RUNNER_TASK_HOME` | Empty (`.home` inside the one-off directory) | `HOME` of task child processes. Takes effect only with the `workspace` backend. A relative path is made absolute against the current directory of the runner at startup |
| `--memory-max <value>` | Common | `OHPCD_RUNNER_MEMORY_MAX` | `2G` | Memory limit of each task. Used by the bwrap backend |
| `--cpu-quota <value>` | Common | `OHPCD_RUNNER_CPU_QUOTA` | `200%` | CPU limit of each task. Used by the bwrap backend |
| `--tasks-max <number>` | Common | `OHPCD_RUNNER_TASKS_MAX` | `512` | Process limit of each task. Used by the bwrap backend |
| `--log-file <path>` | Common | None | Empty (standard error) | Logs are written to a file with mode `0600`, rotated by size |
| `--log-max-bytes <bytes>` | Common | `OHPCD_RUNNER_LOG_MAX_BYTES` | `5242880` (5 MiB) | A log file is rotated when it reaches this size |
| `--log-keep <count>` | Common | `OHPCD_RUNNER_LOG_KEEP` | `3` | Number of old files kept after rotation |
| `--json` | Common | None | Off | `version`, `self-check`, `status` and `register` print JSON |
| `--step-timeout <duration>` | Common | `OHPCD_RUNNER_STEP_TIMEOUT` | `900s` | Default limit of one `ci.job` step |
| `--external-timeout <duration>` | Common | `OHPCD_RUNNER_EXTERNAL_TIMEOUT` | `24h` | Overall limit of an external executor |
| `--os <label>` | `run`, `register`, `status` | None | Platform default (see the configuration reference) | Operating system label that is registered |
| `--identity-fd [<number>]` | `run`, `register`, `status` | `OHPCD_RUNNER_IDENTITY_FD` | Empty (file mode) | Identity-channel mode. Without a value the number is `3`, and it must not be less than `3` |
| `--task-types a,b` | `run`, `register`, `status` | `OHPCD_RUNNER_TASK_TYPES` | All available types | Task types that are registered |
| `--capabilities a,b` | `run`, `register`, `status` | `OHPCD_RUNNER_CAPABILITIES` | Platform default (see the configuration reference) | Capability labels |
| `--max-concurrent <number>` | `run`, `register`, `status` | `OHPCD_RUNNER_MAX_CONCURRENT` | `1` | Concurrency slots, range `1` to `64` |
| `--source-hosts a,b` | `run` | `OHPCD_RUNNER_SOURCE_HOSTS` | Empty (only the built-in list) | Hosts allowed in addition for a direct source fetch, written as `hostname[:port]` |
| `--once` | `run` | None | Off | Claims one task and exits when it has finished |
| `--events` | `run`, `github run` | None | Off | State changes are written to standard output as one JSON object per line |
| `--drain <duration>` | `run` | None | `0` (that is, `30s`) | Upper limit on waiting for running tasks after `SIGINT` or `SIGTERM` |
| `--poll-ms <milliseconds>` | `run` | `OHPCD_RUNNER_POLL_MS` | `2000` | Interval between two claims when the control plane does not support long polling |
| `--claim-wait-ms <milliseconds>` | `run` | `OHPCD_RUNNER_CLAIM_WAIT_MS` | `10000` | How long a claim waits in long polling; `0` turns it off |
| `--task-heartbeat-seconds <seconds>` | `run` | `OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS` | `0` (that is, the environment variable or `10` is kept) | Upper limit on the heartbeat interval while a task runs |
| `--artifact-max-bytes <bytes>` | `run` | `OHPCD_RUNNER_ARTIFACT_MAX_BYTES` | `67108864` (64 MiB) | Size limit of an artifact |
| `--job-log-max-bytes <bytes>` | `run` | `OHPCD_RUNNER_JOB_LOG_MAX_BYTES` | `16777216` (16 MiB) | Size limit of the `ci.actions` job log file |

`netcheck` has its own set of flags: `--url <address>` (may be repeated; each address is checked by the rules for control plane addresses), `--host <hostname>[:port]` (may be repeated; default port `443`) and `--ca-bundle <path>` (defaults to `OHPCD_RUNNER_CA_BUNDLE`).

The `github` subcommands have their own set of flags:

| Flag | Applies to | Environment variable | Default | Description |
|---|---|---|---|---|
| `--repo <address>` | `github register` | None | None (required) | Address of the repository, written as `https://github.com/<owner>/<repository>`. Only `github.com` is supported |
| `--name <name>` | `github register` | None | None (required) | Name of the runner: letters, digits, `_` and `-`. It must be unique in the repository |
| `--labels <label,label>` | `github register` | None | None | Labels in addition to `self-hosted`, the system label and the architecture label. A workflow selects the runner by them with `runs-on` |
| `--os-label <label>` | `github register` | None | `Linux`, `macOS` or `Windows`, by the platform; `HarmonyOS` for the build for HarmonyOS PCs | System label |
| `--arch-label <label>` | `github register` | None | `X64`, `X86`, `ARM64` or `ARM`, by the platform | Architecture label |
| `--token-file <path>` | `github register` | None | None (required) | File with the registration token: a regular file of at most 4096 bytes with mode `0600`, holding the token on one line. Deleted once the registration succeeds |
| `--state-dir <path>` | `github register`, `github run`, `github forget` | `OHPCD_RUNNER_STATE_DIR` | `/var/lib/ohpcd-runner` | State directory. `github.json` is written to it or read from it |
| `--work-root <path>` | `github run` | `OHPCD_RUNNER_WORK_ROOT` | Empty (that is, `<state directory>/work`) | Root of the one-off directory that each job gets |
| `--isolation <level>` | `github run` | `OHPCD_RUNNER_ISOLATION` | Empty (that is, the `workspace` backend only) | `auto`, `strong`, `workspace`, `degraded`. Without a value the `workspace` backend only is used (an environment variable that is set but blank counts as no value), because job steps usually need the network, and the level registered is the one that backend reaches on this machine. A value above that level is a configuration error |
| `--cancel-grace <duration>` | `github run` | None | `1m` | How long the wrap-up steps may still run after GitHub has cancelled the job |
| `--ca-bundle <path>`, `--log-level <level>` | `github register`, `github run` | `OHPCD_RUNNER_CA_BUNDLE`, `OHPCD_RUNNER_LOG_LEVEL` | The same as for `run` | The same meaning as for `run` |
| `--base-path <path>`, `--task-home <path>`, `--memory-max <value>`, `--cpu-quota <value>`, `--tasks-max <number>`, `--job-log-max-bytes <bytes>` | `github run` | The same as for `run` | The same as for `run` | The same meaning as for `run`. `--memory-max`, `--cpu-quota` and `--tasks-max` have no effect with the `workspace` backend |
| `--events`, `--log-file <path>`, `--log-max-bytes <bytes>`, `--log-keep <count>` | `github run` | The same as for `run` | The same as for `run` | The same meaning as for `run`: state changes are written to standard output, one per line (see "Events"); the log is written to a file |
| `--json` | `github register`, `github forget` | None | Off | Prints the result as JSON |

When `github run` is given `--log-file`, the log is written to the file. When the exit code is not `0`, the reason is still written to standard error as one line. Nothing is written on a normal stop, but one line is written when a job that was running did not finish in time.

<!-- Source: cmd/ohpcd-runner/main.go (newCLI), cmd/ohpcd-runner/netcheck.go, cmd/ohpcd-runner/github.go, cmd/ohpcd-runner/github_run.go, internal/config/config.go -->

## Events (`--events`)

One JSON object per line. The fields shared by all events are `event` and `at`.

| `event` | Meaning | Other fields |
|---|---|---|
| `registered` | The worker is registered | `worker_id`, `hostname`, `isolation` |
| `ready` | The worker can claim tasks | `worker_id` |
| `heartbeat` | The main loop of the runner is running. One is written when the loop starts and then every `interval_ms` milliseconds | `worker_id`, `interval_ms` |
| `token_renewed` | The worker token has been renewed | `expires_at` |
| `task_started` | A task has started | `task_id`, `task_type` |
| `task_finished` | A task has ended | `task_id`, `task_type`, `outcome`, `is_infra`, `error`, `conclusion`, `cleaned`, `clean_error` |
| `cleanup_pending` | A directory of a task could not be removed; the worker takes no new tasks until it is removed or set aside | `task_id`, `path`, `clean_error` |
| `cleanup_set_aside` | A directory that could not be removed in three more rounds has been renamed, and the worker takes tasks again. The renamed directory stays on the disk until someone removes it | `task_id`, `path`, `moved_to`, `clean_error` |
| `cleanup_finished` | No directory that could not be removed is left on the list of the Runner; the worker takes tasks again | `duration_ms` |
| `auth_lost` | The control plane has rejected the worker token | `error` |
| `stopped` | The main loop has stopped | `error` (present when the drain times out, with the value `排空超时`) |
| `seal_unavailable` | A job step could not run under the syscall filter | `task_id`, `step`, `reason` |
| `control_unreachable` | Calls to the control plane have failed for 30 seconds in a row | `error`, `attempts` |
| `control_reachable` | The control plane is reachable again | `attempts`, `failed_for` |
| `duplicate_task` | The control plane has sent a task that is already running again; the Runner did not run it twice | `task_id`, `task_type`, `error` |
| `identity_channel_closed` | The identity channel is closed | — |

The `outcome` of `task_finished` is `reported`, `failed`, `lease_lost`, `unreported` or `handed_back`. It says how the task ended; whether the job succeeded is in `conclusion`. `seal_unavailable`, `identity_channel_closed`, `cleanup_pending`, `cleanup_set_aside` and `cleanup_finished` are written to standard output without `--events` as well.

`task_started` also carries what is known about the task: `job_name`, `source` (`control_plane` or `github`), `repository`, `workflow`, `ref`, `sha`, `run_id`, `run_number`, `run_attempt`, `event_name`, `run_url` (the page of the run; with the GitHub task source when the repository URL and the run number are known) and `steps_total`. A field that the task source does not give is left out.

While a task runs, two events are written for each step:

| `event` | Meaning | Other fields |
|---|---|---|
| `step_started` | A step has started | `task_id`, `task_type`, `step`, `step_index` |
| `step_finished` | A step has ended | `task_id`, `task_type`, `step`, `step_index`, `conclusion`, `duration_ms` |

`step` is the name of the step as it is shown, and `step_index` is its number in the list of steps. For a `ci.actions` task the numbers are the same as in the job log: 0 is `Set up job`, the steps of the workflow start at 1, and the last one is `Complete job`. The steps of a `ci.job` task start at 1. An external executor has one step, named after the task type. `conclusion` is one of `success`, `failure`, `cancelled`, `timed_out` and `skipped`, with the GitHub task source as well.

`heartbeat` says that the main loop of the runner is still running. It is written when the loop starts and then every `interval_ms` milliseconds (30000 at present), whether or not the control plane or GitHub can be reached. It is written by the main loop itself, so none is written while the loop hangs: a host application that has received none for several intervals can treat the runner as hung. The event is not written to the transcript of a task or to `runner.log`.

Hosts ignore events and fields that they do not know.

`duplicate_task`: the control plane sends a task again while the same task ID is already running. The Runner does not start a second execution. It emits this event and logs a warning, sends no heartbeat for this claim, claims again after one poll interval, and leaves the task to be reclaimed by the control plane when the lease expires.

`cleaned` in `task_finished` says whether a directory of the task has been left on the worker. When the task directory cannot be removed, the Runner restores the permissions of the directories inside it and retries a few times (7 seconds of waiting in total); the outcome of the task is not affected by this. When the directory still cannot be removed, `cleaned` is `false` and `clean_error` gives the reason, and the Runner writes `cleanup_pending` (`task_id` is present only for a task; for a directory left behind by an earlier run it is left out). From then on the worker claims no new tasks, its heartbeats carry `cleaning: true` and `available: false`, and it tries to remove the directory again every 30 seconds. A directory that is still there after three of these rounds is renamed — its new name starts with `leftover-` — and the Runner writes `cleanup_set_aside`; the renamed directory stays on the disk until someone removes it. When no such directory is left on its list, the Runner writes `cleanup_finished` and claims tasks again. The paths and the error are in `runner.log` as well, with the values held by the redaction table masked. With the GitHub task source the directory is removed once; when that fails only a warning is logged, and none of the three `cleanup_*` events is written.

`github run --events` writes the same shape; `worker_id` is the name of the runner in the saved registration. It uses `ready` (connected to GitHub for the first time), `heartbeat`, `task_started`, `task_finished`, `seal_unavailable` and `stopped` from the table above, and two more:

| `event` | Meaning | Other fields |
|---|---|---|
| `github_unreachable` | Creating the session failed, or fetching a message failed. One line per error | `error` (which step failed and why), `attempts` (the number of errors in a row up to that moment) |
| `github_reachable` | GitHub is reachable again after an outage | `attempts` (the number of errors in that outage), `failed_for` |

For a GitHub job, `task_started` and `task_finished` also carry `job_name` (the job name shown on GitHub), and `task_type` is `ci.actions`; `task_started` carries the other fields listed above as well. The `outcome` of `task_finished` is `reported` or `unreported`. `conclusion` uses the wording of GitHub, and only four values occur at the level of a job: `succeeded`, `failed`, `canceled` and `abandoned` (the lease of the job was lost and the result was reported as abandoned). `succeededWithIssues` and `skipped` occur in step results only. `registered`, `token_renewed`, `auth_lost`, `control_unreachable`, `control_reachable`, `duplicate_task` and `identity_channel_closed` appear only with the control plane as the task source. `task_finished` does not carry `cleaned` here, and `cleanup_pending` and `cleanup_finished` are not written: when a job ends, the Runner removes the task directory once and only logs a warning when it could not be removed.

### Live transcripts

Events report changes of state. To show the progress and the output of a job while it runs, read the transcript of the task: `<state-dir>/jobs/<task id>.ndjson`, one JSON object per line, in the order in which things happened.

| `event` | Meaning | Other fields |
|---|---|---|
| `job_started` | The task has started | `task_id` and the fields of `task_started`, plus `steps` (the list of steps, each with `index` and `name`) |
| `step_started` | A step has started | `step_index`, `step` |
| `output` | Output of a step has arrived | `step_index`, `stream` (`stdout` or `stderr`), `text` |
| `output_truncated` | The output of the task has reached the limit; no more output is recorded | `limit_bytes` |
| `step_finished` | A step has ended | `step_index`, `step`, `conclusion`, `duration_ms` |
| `job_finished` | The task has ended; this is the last record | `outcome`, `conclusion`, `is_infra`, `error` |

Every record starts with `v` (the version of the format, `1`), `t` (the local time, in milliseconds) and `event`. `text` is the output that has arrived since the previous record of the same step and stream; join the records of a step and a stream to get its output. Output is masked before it is written: the secret values known to the runner for the job are replaced with `***`. `conclusion` uses the wording of the `step_finished` event, with the GitHub task source as well. The `outcome` of `job_finished` takes the same values as the `outcome` of `task_finished`.

The output of one task is limited to 2 MiB. Transcripts are kept for the last 20 tasks and for at most 7 days. A transcript is for display only; the job log on the control plane or on GitHub is the complete record. Records and fields will only be added, so ignore the ones you do not know.

<!-- Source: cmd/ohpcd-runner/main.go, cmd/ohpcd-runner/github_run.go, internal/runner/runner.go, internal/ghsource/listener.go, internal/ghjob/ghjob.go, internal/transcript/transcript.go -->

## Exit codes

| Exit code | Meaning | Typical cases |
|---|---|---|
| `0` | Success | `version`, `status`, a successful registration, a normal shutdown of `run`, a `--once` task that was reported with job conclusion `success`, or a task that was handed back to the control plane |
| `1` | The task failed, or the job conclusion is not `success` | The task claimed with `--once` is reported as failed, or the task completed but its job conclusion is not `success` |
| `2` | Usage error | A flag is written wrongly, there are extra arguments, the subcommand is unknown, or `tasktool` was used wrongly or with a request body that is too large |
| `3` | Infrastructure error, or the result could not be reported | The control plane is unreachable, an error occurred while claiming or executing, `--once` claimed no task or the task ended with an infrastructure error, the drain timed out, or `self-check` found a problem |
| `4` | Configuration error | The control plane address is missing, a control plane that is not on the local host is used with http, a value is out of range, or an environment variable required by `tasktool` is missing |
| `5` | A registration ticket is needed | There is no usable identity and no usable one-time ticket |
| `6` | The identity channel is closed | Occurs only in `--identity-fd` mode. No new task is claimed, and the Runner exits after the tasks it holds have finished and reported |

The `github` subcommands use four of these codes:

| Exit code | `github register` | `github run` | `github forget` |
|---|---|---|---|
| `0` | The runner is registered | Stopped by `SIGINT` or `SIGTERM`, after the job that was running has ended and its result has been reported. If it has not finished when the time limit is reached, the Runner exits as well, and the `stopped` event carries the reason | There was no registration, or it has been deleted |
| `2` | Usage error | Usage error | Usage error |
| `3` | GitHub did not register the runner (a runner with this name exists already, for example), or the registration could not be saved | GitHub no longer accepts this runner: it has been deleted from the repository, its registration has been revoked, its version has been rejected, or polling has failed too many times in a row. Also a local error | The registration file could not be deleted |
| `4` | Invalid input or local environment: a flag, the token file, the state directory (it already holds a registration), or an unusable file of root certificates | Invalid input or local environment: there is no saved registration, the registration file cannot be used, the file of root certificates is unusable, or the process could not be made non-dumpable | The registration file cannot be read |

When GitHub no longer accepts the runner because it has been deleted from the repository, its registration has been revoked or its version has been rejected, `github run` says at exit that `github forget` and a new registration are needed.

<!-- Source: cmd/ohpcd-runner/main.go -->

## `tasktool`

It can only be used inside a task process: the environment must hold `OHPCD_TASK_API` and `OHPCD_TASK_TOKEN`. If one is missing, it exits with code `4`.

| Form | Purpose |
|---|---|
| `report <progress.json\|-> [--progress '{…}']` | Reports progress |
| `secret <label> [--json]` | Exchanges a label for the credential value. By default only the value is printed |
| `approval <action> [target] [--reason <reason>]` | Requests a human approval and waits for the decision, without a timeout |
| `llm-key [--raw]` | Fetches the model key |
| `ctx` | Fetches the task context |
| `delegate`, `ask`, `request-approval`, `return`, each with `<body.json\|->` | Task-tree requests: the request body is passed to the control plane as it is, and the `data` of the reply is written to standard output as JSON |

| Exit code of `tasktool` | Meaning |
|---|---|
| `0` | Success |
| `1` | The loopback API rejected one of the first five forms with `400` |
| `2` | Usage error; the request body of a task-tree request is too large (reply `413`) |
| `3` | Any other failure of the first five forms; the control plane rejected a task-tree request (the reply carries `X-Ohpcd-Relayed`, and the error object is on standard output) |
| `4` | An environment variable is missing; a task-tree request received another reply that is not `200` |

<!-- Source: cmd/ohpcd-runner/main.go (cmdTaskTool) -->

## Examples

```bash
ohpcd-runner version
ohpcd-runner self-check --url https://ci.example.com
ohpcd-runner netcheck --url https://ci.example.com --host git.example.com:8443
ohpcd-runner register --url https://ci.example.com --ticket-file /path/to/ticket.txt
ohpcd-runner run --url https://ci.example.com --state-dir /path/to/state --work-root /path/to/state/work --ticket-file /path/to/ticket.txt --events
ohpcd-runner status --json
ohpcd-runner github register --repo https://github.com/<owner>/<repository> --name <name> --labels <label> --token-file /path/to/registration.token --state-dir /path/to/state
ohpcd-runner github run --state-dir /path/to/state --work-root /path/to/work
ohpcd-runner github forget --state-dir /path/to/state
```

## Related documents

[Configuration reference](configuration.md) · [Job runtime contract](job-runtime.md) · [Deployment and integration](deployment.md) · [Troubleshooting](troubleshooting.md) · [Protocol](../protocol/PROTOCOL.md) ([English](../protocol/PROTOCOL.en.md)) · [Architecture](architecture.md) · [Design records](adr/README.md) ([English](adr/README.en.md))
