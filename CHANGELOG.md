# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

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
