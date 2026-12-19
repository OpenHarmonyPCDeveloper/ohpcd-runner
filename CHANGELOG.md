# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.0.4] - 2026-12-19

### Added

- A `heartbeat` event on standard output. `run --events` and `github run
  --events` write one when the main loop starts and then every 30 seconds
  (`worker_id`, `interval_ms`), whether or not the control plane or GitHub can
  be reached. It is written by the main loop itself, so none is written while
  the loop hangs: a host application that has received none for several
  intervals can treat the runner as hung. The event is not written to the
  transcript of a task or to `runner.log`. See `docs/cli.md`.

### Changed

- `docs/troubleshooting.md` says that the sweep at startup, which ends the
  processes and removes the task directories left by an earlier run, runs on
  Linux builds only. On other systems, what an earlier run left behind has to
  be removed by hand.

## [0.0.3] - 2026-12-19

### Added

- Protocol minor version 1.4 (additions only). The worker-level heartbeat
  carries two optional fields: `runner_version` (the version of the runner
  binary, so that the control plane can refresh the version of the worker from
  the heartbeat) and `cleaning` (`true` while the runner is in the "cleanup
  pending" state described below). Heartbeats that carry a task id do not have
  them. The runner still registers with `protocol_version: "1.3"`, because the
  current control plane accepts registrations up to 1.3; both additions are safe
  for a control plane that does not know them. See `PROTOCOL.md` §3.4 and §3.25.
- Cleanup at the end of a task retries, and pauses claiming while a directory
  cannot be removed, instead of leaving it behind without a word. When the
  one-off directory of a task cannot be removed, the runner first restores the
  permissions of the directories inside it — a job can make a directory that
  even the owner of the worker cannot read — and removes it again, then
  retries quickly (it waits 1, 2 and 4 seconds, 7 seconds in total; it does
  not retry while the runner is shutting down or the lease is lost). If the
  directory still cannot be removed, the result of the task is reported as
  usual — the outcome is decided by the job — and the final progress report
  states `cleaned: false` with a `clean_error` reason. The runner then stops
  claiming new tasks, reports `cleaning: true` and `available: false` in its
  heartbeats, and tries again every 30 seconds. When a directory still cannot
  be removed after three of these rounds, the runner renames it
  (`leftover-<UTC time>-<original name>`, next to where it was), stops
  keeping it on its list and takes tasks again; the renamed directory stays on
  the disk until someone removes it. When even the renaming fails, the runner
  keeps taking no tasks. On Linux builds (the builds for HarmonyOS PC
  included), task directories left by an earlier run that the sweep at startup
  cannot remove are handled in the same way. These rules apply to tasks of the
  control plane; with GitHub as the task source the runner still removes the
  directory once and only logs a warning when that fails. The paths and the
  system error are written to `runner.log`, with the values held by the
  redaction table masked.
- Events on standard output for `run`: `task_finished` carries `cleaned`
  (whether a directory of the task was left behind) and, when one was,
  `clean_error`. A new `cleanup_pending` event (`task_id` for a task, `path`,
  `clean_error`) is written when the runner stops taking tasks because of a
  directory that could not be removed; a new `cleanup_set_aside` event
  (`task_id`, `path`, `moved_to`, `clean_error`) is written when such a
  directory has been renamed; and a new `cleanup_finished` event
  (`duration_ms`) is written when the runner takes tasks again. The three
  `cleanup_*` events are written without `--events` as well, like
  `seal_unavailable`, so that a host application can show why the runner is
  not taking tasks.
- `scripts/sign-ohos.sh` signs with a certificate as well as self-signed.
  When `OHPCD_SIGN_CERTFILE`, `OHPCD_SIGN_KEYSTORE` and `OHPCD_SIGN_KEYALIAS`
  are set, it signs with the signing material of the application package; the
  passwords are given in `OHPCD_SIGN_KEYPWD` and `OHPCD_SIGN_KEYSTOREPWD` and
  are masked in the output. When one of the three variables is missing, the
  script stops with an error and does not fall back to a self-signature. After
  signing it reads the signature back and compares it with the requested mode.
  `scripts/sign-ohos.sh --check <ELF>` prints the kind of signature of a
  binary: `self-sign`, `certificate` or `none`. `scripts/build.sh ohos --sign`
  passes these environment variables on. Whether the embedded runner runs
  inside a package signed with a certificate has not been verified on a
  HarmonyOS PC yet; see `docs/roadmap.md`.

### Changed

- On a HarmonyOS PC the runner reports `HarmonyOS`: the `runner.os` context, the
  `RUNNER_OS` default environment variable, the `os` field of the `self-check`
  output and the label it registers on GitHub.
  Until now it reported `Linux`. GitHub only knows three operating-system labels,
  so `HarmonyOS` is registered as a custom label and the runner no longer carries
  the `Linux` label. A workflow that branches on `runner.os == 'Linux'` takes its
  other branch on a HarmonyOS PC, and a job has to ask for a HarmonyOS PC with
  `runs-on: [self-hosted, harmonyos]`. A runner registered with an earlier
  version keeps its labels until it is removed and registered again.
- The documentation and the comments in the code describe the current
  behaviour only: notes about when something was introduced and
  comparisons with earlier behaviour are gone. The protocol document has
  a section on versions and compatibility in place of a revision history,
  and the design records match the implementation.
- A message that says that a job uses something the executor does not
  support no longer speaks of a version of the runner. The messages now
  read `作业用了执行器还不支持的写法`, `执行器不支持 cmd shell` and
  `执行器还不能在容器里执行作业`; `docs/troubleshooting.md` quotes the
  current texts.

### Fixed

- `scripts/sign-ohos.sh` masks the passwords in the output of the signing
  tool also when they contain `|` or `\`.

### Security

- The ticket file (`--ticket-file`) is checked before it is read. It has to
  be a regular file of at most 4 KiB, and on Unix-like systems it must not be
  readable or writable by group or others (mode `0600`). A file that does not
  meet these conditions is not read: the runner reports that it needs a new
  ticket and exits with code `5`. The message names the path and the reason,
  never the content of the file.

## [0.0.2] - 2026-12-17

### Added

- Step events on standard output: while a task runs, `run --events` and
  `github run --events` write `step_started` and `step_finished` for every step
  (`step`, `step_index`, and for `step_finished` `conclusion` and
  `duration_ms`).
- `task_started` carries the information known about the task: `job_name`,
  `source`, `repository`, `workflow`, `ref`, `sha`, `run_id`, `run_number`,
  `run_attempt`, `event_name`, `run_url` and `steps_total`. A field that the
  task source does not give is left out.
- A live transcript of each task for host applications, in
  `<state-dir>/jobs/<task id>.ndjson`: one JSON object per line with the
  information about the task, the start and the end of each step, the output
  of the job (masked like the job log) and the end of the task. The output of
  one task is limited to 2 MiB; transcripts are kept for the last 20 tasks and
  for at most 7 days. See `docs/cli.md`.

### Fixed

- Windows: when a step times out or the job is cancelled, the process of the
  step is ended together with every process it started. Until now only the
  direct child was ended, so a step that ran through a launcher (for example
  the `bash` that comes with Git) kept running and kept writing to the job log
  after it was supposed to have stopped.

## [0.0.1] - 2026-12-17

First public release.

### Added

- runner-protocol/1.3: registration with tickets bound to a host name, token
  renewal, task trees, direct source download and task-scoped credentials.
  `protocol/PROTOCOL.md` is the reference text; it is still marked as a draft.
- `ci.job` tasks: steps, file downloads, artifacts and job logs.
- `ci.actions` tasks: `uses` steps with a built-in `actions/checkout`,
  composite and JavaScript actions, an expression subset, workflow commands,
  and cancellation with `always()` steps.
- Three isolation levels, measured at startup: `strong` with bubblewrap and a
  systemd scope per task, `workspace` with a one-off directory, and
  `degraded`.
- Builds for Linux (amd64, arm64) and for HarmonyOS application packages.
- The identity channel: on a HarmonyOS PC the host application keeps the
  worker token and hands it to the runner over a socket.
- A GitHub task source (experimental): `github register`, `github run` and
  `github forget`. Registered with a GitHub repository as a self-hosted runner,
  the runner fetches the jobs of that repository and runs them without a control
  plane. `github run --events` reports its state in the same form as `run`, and
  `--log-file` writes its log to a file, so a host application can show its
  state. It has been verified against GitHub on Linux x86_64 and on a
  HarmonyOS PC. Steps receive the service environment variables the official
  runner sets (`ACTIONS_RUNTIME_URL`, `ACTIONS_RESULTS_URL`, the ID token
  request URL and token). The official artifact and cache actions depend on
  them; they have not been run against GitHub yet.
- Diagnostics: `ohpcd-runner netcheck` for the connection to the control
  plane, `ohpcd-runner seal` to run a command under the syscall filter used
  for job processes.
- Install scripts for a Linux `strong` worker and for a simulated HarmonyOS
  worker. Both have an uninstall command: `remove` stops the service and keeps
  the worker user, its state directory and the registration; `PURGE=1` also
  removes them.
- Documentation: architecture, the command line, configuration, job runtime
  conventions, deployment, troubleshooting, development, the security model and
  known limitations, under `docs/`.
- Design records for the main decisions, under `docs/adr/`.

### Security

- The runner reads and writes files in the task directory through a handle
  rooted at that directory. Symbolic links placed there by a job cannot make
  the runner read or write files outside the task directory: a path that
  escapes fails the job. The runner follows only links whose target is a
  relative path; a link with an absolute target is treated as pointing
  outside the task directory. Hard links are not restricted.
- Files written by a job (`GITHUB_*` files, action manifests, matcher files)
  are checked for size before the runner reads them, and are opened without
  blocking: a file replaced by a named pipe is reported as a job failure instead
  of stalling the runner.
- After opening the task directory, the runner confirms that the open handle
  refers to the directory it inspected.
- When a job changes the task directory so that the runner cannot read or write
  a file there (a directory in the place of a file, a file in the place of a
  parent directory, insufficient permissions), the task fails as a job failure
  and not as an infrastructure error.
- Directories collected from `GITHUB_PATH` are deduplicated in constant time per
  entry and limited to 1000 per job. The deprecated `::add-path::` command
  shares the limit.
- Error messages returned by `hashFiles()` name the path relative to the
  working directory and the cause, never a path on the host.
- Values registered with `::add-mask::`, outputs written with `::set-output::`,
  tokens registered with `::stop-commands::`, and the results of `format`,
  `join`, `toJSON` and templates are bounded, so a job cannot grow the runner's
  own memory or CPU use without limit. The limits are listed in
  `protocol/PROTOCOL.md`.
- The control plane URL must not contain a user name or password. A password
  found in an older identity record is never printed.
- On a `strong` worker the sandbox signals the runner once the job starts, so a
  job that prints a `bwrap:` error line is reported as a job failure and not as
  a failed sandbox setup.
- A task that the control plane sends again while it is already running is not
  started a second time. The runner reports a `duplicate_task` event.
- GitHub task source: the registration token is read from a file with mode
  `0600` and is deleted once the registration has succeeded. The registration
  and its long-lived private key are stored in `github.json` with mode `0600`,
  written to a temporary file first and then renamed. Before the registration
  is read, the runner makes its process non-dumpable; when that fails,
  `github run` does not start. Registration does not go through a proxy and
  does not follow redirects. Step logs waiting for upload are held in memory
  with an upper bound. The error messages of a result are redacted before the
  result is reported.
