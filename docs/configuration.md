# Configuration reference

[English](configuration.md) | [简体中文](configuration.zh-CN.md)

This document covers every setting of `ohpcd-runner`: how command-line flags and environment variables correspond, defaults, accepted ranges, the files in the state directory, the system conditions needed to run, and the precedence when one setting is given in more than one place.

## Sources and precedence

| Case | Rule |
|---|---|
| Command line and environment variables | The command line takes precedence. Before the flags are parsed, the environment variable `OHPCD_RUNNER_<uppercase name>` is read as the default of a flag |
| Environment variables and defaults | Leading and trailing white space is removed, and an empty value counts as not set. A switch accepts only `1`. An integer that is not well formed falls back to the default. A duration may be written in the Go syntax (`900s`, `15m`) or as a number of seconds |
| Validation | All values are validated together after the flags are parsed. An invalid value is a configuration error with exit code `4`, and the message starts with `配置错误：` |
| Isolation level | The level given with `--isolation` can only be set below the result of the self-check at startup. A level above the self-check result is a configuration error |
| Task heartbeat interval | The actual interval is the smallest of the interval given by the control plane, one third of the lease duration and `--task-heartbeat-seconds`, with a lower bound of `1` second |
| Install scripts | The scripts write the control plane address, the task limits and other settings into the service unit as `Environment=OHPCD_RUNNER_…`. Running a script again rewrites the unit file from the environment variables set at that time |
| Registration parameters | When any of the hostname, OS, protocol version, isolation level, task types, capabilities or concurrency changes, the worker has to register again with a ticket |

## Flags and environment variables

Settings without a range in the "Range and notes" column are not validated against a range. For an environment variable marked "only `1`", `true` and `yes` do not turn it on.

| Flag | Environment variable | Default | Range and notes |
|---|---|---|---|
| `--url` | `OHPCD_RUNNER_URL` | None | Required by `run` and `register`. Written as `http(s)://host[:port]`; a trailing `/` is removed. It must not carry a user name and a password; one that does is a configuration error |
| `--allow-insecure-http` | `OHPCD_RUNNER_ALLOW_INSECURE_HTTP` | Off | Only `1`. When the control plane host is neither `localhost` nor a loopback address and `http` is used, the absence of this setting is a configuration error; with it the Runner starts as usual and logs a warning |
| `--ticket-file` | `OHPCD_RUNNER_TICKET_FILE` | None | Path of the one-time ticket file. The Runner reads it only when it is a regular file (a symbolic link is not followed) of at most 4 KiB whose permissions give nothing to group or others; otherwise it asks for a new ticket (exit code 5). Deleted once registration succeeds |
| None | `OHPCD_RUNNER_TICKET` | None | The ticket itself. Either this or the ticket file |
| `--state-dir` | `OHPCD_RUNNER_STATE_DIR` | `/var/lib/ohpcd-runner` | Must not be empty. The Runner creates it with mode `0700` |
| `--work-root` | `OHPCD_RUNNER_WORK_ROOT` | `<state directory>/work` | The Runner creates it with mode `0700`. A directory that already exists with wider permissions is tightened to `0700` at startup on Linux, and the Runner does not start when that fails |
| `--hostname` | `OHPCD_RUNNER_HOSTNAME` | `<prefix>-<host id>` | At most 253 characters. `localhost` counts as not set |
| `--os` | None | Platform default | One of `linux`, `windows`, `macos`, `harmonyos`, `arm`, `container`, `browser` |
| `--isolation` | `OHPCD_RUNNER_ISOLATION` | `auto` | `auto`, `strong`, `workspace`, `degraded` |
| `--capabilities` | `OHPCD_RUNNER_CAPABILITIES` | Platform default | Must not be empty; at most 64 characters per entry |
| `--task-types` | `OHPCD_RUNNER_TASK_TYPES` | All available types | Only available types may be selected, and at least one must remain. The available types are `ci.job`, `ci.actions` and the types of external executors |
| `--max-concurrent` | `OHPCD_RUNNER_MAX_CONCURRENT` | `1` | `1` to `64` |
| `--executor` | `OHPCD_RUNNER_EXECUTOR` | None | Written as `<type>=<command line>`, may be repeated; the environment variable separates entries with commas, and an entry that is not well formed is ignored. The type is at most 64 characters, the command line at most 4096 bytes |
| `--identity-fd` | `OHPCD_RUNNER_IDENTITY_FD` | None (file mode) | Must be `3` or a larger integer |
| `--memory-max` | `OHPCD_RUNNER_MEMORY_MAX` | `2G` | A number with an optional unit `K`, `M`, `G` or `T`. Used by the bwrap backend only |
| `--cpu-quota` | `OHPCD_RUNNER_CPU_QUOTA` | `200%` | A number followed by `%`. Used by the bwrap backend only |
| `--tasks-max` | `OHPCD_RUNNER_TASKS_MAX` | `512` | `8` to `100000`. Used by the bwrap backend only |
| `--base-path` | `OHPCD_RUNNER_PATH` | Platform default | `PATH` of task child processes |
| `--task-home` | `OHPCD_RUNNER_TASK_HOME` | None | When set, `HOME` of the task is this directory and `TMPDIR` is `tmp` below it. Takes effect only with the `workspace` backend |
| `--ca-bundle` | `OHPCD_RUNNER_CA_BUNDLE` | None (the system root certificates) | PEM file of root certificates |
| `--source-hosts` | `OHPCD_RUNNER_SOURCE_HOSTS` | None | At most 64 entries, each a `hostname` or a `hostname:port`, with the port from `1` to `65535`. IP addresses and wildcards are not accepted |
| `--log-level` | `OHPCD_RUNNER_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`; `warning` is accepted as well |
| `--log-file` | None | None (standard error) | The file has mode `0600`, the directory that holds it `0755` |
| `--log-max-bytes` | `OHPCD_RUNNER_LOG_MAX_BYTES` | `5242880` | `65536` to `1073741824`. A value of `0` or less falls back to the default |
| `--log-keep` | `OHPCD_RUNNER_LOG_KEEP` | `3` | `1` to `100` |
| `--step-timeout` | `OHPCD_RUNNER_STEP_TIMEOUT` | `900s` | `1s` to `24h`. Affects `ci.job` only |
| `--external-timeout` | `OHPCD_RUNNER_EXTERNAL_TIMEOUT` | `24h` | Not less than `1s`. Affects external executors only |
| `--artifact-max-bytes` | `OHPCD_RUNNER_ARTIFACT_MAX_BYTES` | `67108864` | `1024` to `1073741824` |
| `--job-log-max-bytes` | `OHPCD_RUNNER_JOB_LOG_MAX_BYTES` | `16777216` | `65536` to `67108864`. A value of `0` or less falls back to the default. Affects `ci.actions` only |
| `--poll-ms` | `OHPCD_RUNNER_POLL_MS` | `2000` | `200` to `3600000` |
| `--claim-wait-ms` | `OHPCD_RUNNER_CLAIM_WAIT_MS` | `10000` | `0` to `60000`; `0` turns long polling off |
| `--drain` | None | `0` (that is, `30s`) | Used by `run` only: the upper limit on waiting for running tasks to finish after `SIGINT` or `SIGTERM`. When it is exceeded, the Runner exits with code `3` |
| `--once` | None | Off | Used by `run` only: claims one task and exits when it has finished. Exit code `0` means the task was reported with job conclusion `success`, `1` means the task failed, `3` means no task was claimed or the task ended with an infrastructure error |
| `--events` | None | Off | Used by `run` and `github run`: state changes are written to standard output as one JSON object per line |
| `--json` | None | Off | `version`, `self-check`, `status` and `register` print JSON instead |
| `--task-heartbeat-seconds` | `OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS` | `10` | `1` to `300`. A value out of range falls back to the default without an error |
| None | `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` | `300` | Falls back to the default when it is above `3600`, not greater than `0`, or not well formed. Affects only the wrap-up steps of a `ci.actions` job after a cancel request |
| None | `OHPCD_RUNNER_NO_SEAL` | Off | Only `1`. Turns off the syscall filter for job steps |
| None | `OHPCD_RUNNER_DUMPABLE` | Off | Only `1`. Keeps the Runner process dumpable. It is used only to debug the Runner itself |

The Runner also reads three environment variables without the prefix: `SSL_CERT_FILE` and `SSL_CERT_DIR` (the standard library uses them to change where the system root certificates are looked up, and `netcheck` prints them) and `XDG_RUNTIME_DIR` (the bwrap backend uses it to find the user manager of the worker user; the default is `/run/user/<uid>`). The `--host` flag of `netcheck` and the `--status-fd` flag of `seal` have no environment variable. See the [command-line reference](cli.md).

The `github` subcommands read the environment variables of their flags in the same way. `github run` reads `OHPCD_RUNNER_STATE_DIR`, `OHPCD_RUNNER_WORK_ROOT`, `OHPCD_RUNNER_ISOLATION`, `OHPCD_RUNNER_PATH`, `OHPCD_RUNNER_MEMORY_MAX`, `OHPCD_RUNNER_CPU_QUOTA`, `OHPCD_RUNNER_TASKS_MAX`, `OHPCD_RUNNER_TASK_HOME`, `OHPCD_RUNNER_JOB_LOG_MAX_BYTES`, `OHPCD_RUNNER_CA_BUNDLE`, `OHPCD_RUNNER_LOG_LEVEL`, `OHPCD_RUNNER_LOG_MAX_BYTES`, `OHPCD_RUNNER_LOG_KEEP`, `OHPCD_RUNNER_NO_SEAL` and `OHPCD_RUNNER_DUMPABLE`. `github register` reads `OHPCD_RUNNER_STATE_DIR`, `OHPCD_RUNNER_CA_BUNDLE` and `OHPCD_RUNNER_LOG_LEVEL`. Two defaults differ: `--isolation` is left empty, which means that none was given; `github run` then uses the `workspace` backend only and registers the level that backend reaches on this machine (`run` takes `auto`). And the wrap-up steps of a cancelled job get `--cancel-grace` of `github run` (`1m` by default). `github run` does not read `OHPCD_RUNNER_CANCEL_GRACE_SECONDS`.

<!-- Source: internal/config/config.go, internal/isolation/bwrap.go, internal/netcheck/netcheck.go, cmd/ohpcd-runner/main.go, cmd/ohpcd-runner/github.go, cmd/ohpcd-runner/github_run.go -->

## Files in the state directory

The owner of every file is the user that runs the Runner. Paths are relative to `--state-dir`.

| Path | Purpose | Permissions |
|---|---|---|
| `worker.json` | Worker identity: worker and tenant id, worker token, expiry, heartbeat and renewal parameters, hostname and registration parameters, control plane address | Must be `0600`. The file is refused when group or others can read it |
| `worker.json.<random>.tmp` | When the identity is written, this temporary file is written first and then renamed over `worker.json` | `0600` |
| `worker.json.prev` | The previous identity, renamed and kept when the control plane address changes | `0600` |
| `host-id` | Stable host id, 12 hexadecimal digits. It is used to build the default hostname when `--hostname` is not given | `0600` |
| `ticket.txt` | One-time ticket. The file name is decided by `--ticket-file`; the install scripts use this name | Deleted once registration succeeds. Owner is the worker user, mode `0600` |
| `ticket-not-removed.json` | A note written when the ticket file could not be removed: ticket path, reason, time | `0600` |
| `github.json` | Registration of the GitHub task source: the id, the name of the runner, the repository, the addresses of the GitHub services, and the long-lived private key of the runner. Present only after `github register` | Must be `0600`. The file is refused when group or others can read it |
| `github.json.<random>.tmp` | When the registration is written, this temporary file is written first and then renamed over `github.json` | `0600` |
| `work/` | Root of the task directories. Each task occupies `task-<task ID>/` (for a job of the GitHub task source `task-gh-<job ID>/`), with `task-<task ID>.etc/` next to it; both are removed when the task ends | `0700` |
| The log file and its rotated files `.1`, `.2` and so on | Present only with `--log-file`. A smaller number is newer | `0600` |
| `.config/systemd/user/ohpcd-runner.service` | Created only by the install scripts: the user-level service unit. The previous version is kept as `.prev` | `0600` |

In identity-channel mode (`--identity-fd`) the Runner neither reads nor writes `worker.json`. The worker token is kept by the host application.

<!-- Source: internal/secrets/store.go, internal/ghsource/store.go, internal/ghjob/ghjob.go, internal/isolation/workspace.go, internal/isolation/types.go, pkg/logx/rotate.go, deploy/strong_worker_host.sh -->

## Platform defaults

| Setting | Generic build | Build with the `ohos` tag |
|---|---|---|
| `--os` | `linux` | `harmonyos` |
| `--capabilities` | `linux,shell` | `harmonyos,shell` |
| Prefix of the default hostname | `runner` | `ohos` |
| Starting point when `--isolation` is `auto` | `workspace` | `degraded` |
| `--base-path` | `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin` | `/usr/local/bin:/bin:/usr/bin:/system/bin:/vendor/bin` |

<!-- Source: internal/config/defaults_generic.go, internal/config/defaults_ohos.go -->

## System requirements

| Condition | Requirement | When it is not met |
|---|---|---|
| System user | A dedicated system user. Job processes and the Runner run as the same system user | — |
| State directory | Writable by that user | The `state_dir` check of `self-check` fails; saving the worker identity reports an infrastructure error |
| `/bin/sh` | `ci.job`, `ci.actions` and external executors all run commands through it | The self-check fails, and the conclusion of `self-check` is "有问题，不能当工位" |
| Registration as `strong` | `/usr/bin/bwrap` and `/usr/bin/systemd-run` exist; the worker user has its own user manager (`/run/user/<uid>/bus`, which needs `loginctl enable-linger`); the namespace probe of bwrap passes | The worker registers as `workspace` only. With an explicit `--isolation strong` the Runner refuses to start |
| AppArmor | When the system sets `kernel.apparmor_restrict_unprivileged_userns=1`, bwrap needs an exemption of its own | bwrap cannot create namespaces, and the self-check reaches `workspace` only |
| Syscall filter | Linux arm64 or x86_64 | Job steps run as they would without the filter, and a notice is left |
| JavaScript actions | `node` is on the `PATH` of the task | The step with the JavaScript action fails |
| Network | The control plane can be reached by an outbound connection. The Runner does not read `HTTP_PROXY`, `HTTPS_PROXY` or `NO_PROXY` | Claims and heartbeats fail |
| Network for the GitHub task source | `github.com`, `api.github.com`, `codeload.github.com` and the GitHub Actions service addresses that GitHub returns at registration can be reached by an outbound connection over HTTPS | `github register` exits with code `3`. `github run` keeps retrying, and after too many failures in a row it exits with code `3` |

<!-- Source: internal/isolation/select_linux.go, internal/isolation/bwrap.go, internal/isolation/seal.go, internal/seal/seal.go, pkg/protocol/client.go, internal/ghsource/ghsource.go, internal/ghsource/archive.go, deploy/strong_worker_host.sh -->

## Related documents

[Command-line reference](cli.md) · [Job runtime contract](job-runtime.md) · [Deployment and integration](deployment.md) · [Troubleshooting](troubleshooting.md) · [Protocol](../protocol/PROTOCOL.md) ([English](../protocol/PROTOCOL.en.md)) · [Architecture](architecture.md) · [Design records](adr/README.md) ([English](adr/README.en.md))
