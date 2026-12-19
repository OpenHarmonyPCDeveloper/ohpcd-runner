# Job runtime contract

[English](job-runtime.md) | [简体中文](job-runtime.zh-CN.md)

This document is for people who write workflow commands. It covers what a job gets on the worker: the working directory, environment variables, the output commands that are recognised, expressions, and what the Runner does on a timeout, a cancellation and a failure. The wire format of the `ci.actions` payload and of the job log is defined in the [protocol](../protocol/PROTOCOL.md) ([English](../protocol/PROTOCOL.en.md)), §3.13 and §3.14. With GitHub as the task source the same rules apply to the steps of a job; only the way results are returned differs (see the last section).

## Working directory and file layout

| Location | Content |
|---|---|
| Task directory | `<work-root>/task-<task ID>` with the `workspace` backend. With the bwrap backend the task process sees only `/work` inside the sandbox. The `cwd` and `working-directory` of a step can only be relative paths inside the task directory |
| Outside the task directory | The task process does not see the state directory of the worker or the files of the Runner itself. In the sandbox of a `strong` worker only `/work` and `/tmp` (tmpfs) are writable, and there is no network |
| File descriptor 3 | With the bwrap backend the task process sees one more open descriptor (number 3). The Runner uses it to confirm that the sandbox has started; the job does not need to handle it |
| Cleanup | When the task ends, whether it succeeded or failed, the task directory and the auxiliary directory are removed and the processes left by the task are stopped. When a directory cannot be removed, the runner restores the permissions of the directories inside it (a job can make a directory that even the owner cannot read), removes it again and retries a few times (7 seconds of waiting in total); the outcome of the task is not affected by this. When it still cannot be removed, the worker stops taking new tasks and tries again every 30 seconds. A directory that is still there after three of these rounds is renamed (`leftover-…`) and the worker takes tasks again; the renamed directory stays on the disk until someone removes it. These rules apply to tasks of the control plane; with GitHub as the task source the directory is removed once, and a warning is logged when that fails |
| `.home/`, `tmp/` | `HOME` and `TMPDIR` of the task with the `workspace` backend. With `--task-home`, directories below it are used instead |
| `.ohpcd-ci/steps/` | Step scripts written by `ci.actions` |
| `.ohpcd-ci/file-commands/` | The four file command files of `ci.actions`, one set per step: `set_env_<number>`, `set_output_<number>`, `add_path_<number>`, `step_summary_<number>` |
| `.ohpcd-ci/event.json` | The event content of `ci.actions`. `GITHUB_EVENT_PATH` points to it |
| `.ohpcd-ci/tmp/` | `RUNNER_TEMP` of `ci.actions` |
| `.ohpcd-ci/_actions/` | Remote actions downloaded by `ci.actions` |
| `.ohpcd-ci/job-result.json` | The result file of `ci.actions`, uploaded as the artifact. A job can change the path with `job.artifact.path` |
| `.ohpcd-resume/` | Present only for a resumed task: the progress of the previous run, `resume.json` |
| `<task directory>.etc/` | The auxiliary directory next to the task directory, for the Runner's own files: the job log of `ci.actions`, `job-log.ndjson`; the synthetic `/etc` of the bwrap backend; the cgroup evidence |

The steps of `ci.job` run one after another, and after a step fails no further step runs. External files can only be downloaded into the task directory by the Runner through `job.fetch` (the address must be `https`; `sha256` and `max_bytes` may be given). A `ci.job` has at most 200 steps, the `run` of one step is at most 16384 characters, and the default time limit of a step comes from `--step-timeout`.

The task directory is writable for the job, so the job can place symbolic links in it. When the Runner reads and writes files of the task directory in its own process (step scripts, file command files, the `GITHUB_*` files, action manifests, problem matcher files, the artifact and the result file, the placement of downloads, extraction), it always opens them with the task directory as the root. A link that points outside the task directory is not followed. When such a location is met, the job is treated as failed, and the description gives only the relative path inside the task directory. A link that points inside the task directory and whose target is a relative path is followed as usual. A link whose target is an absolute path is always treated as pointing outside the task directory. A problem matcher file or a local action directory whose path contains a symbolic link at any position is not used.

<!-- Source: internal/isolation/types.go, internal/isolation/workspace.go, internal/isolation/bwrap.go, internal/executor/cijob.go, internal/executor/ciactions.go -->

## Environment variables

The environment of a task process starts from nothing and does not inherit the variables of the Runner itself.

| Variable | Visible to | Value |
|---|---|---|
| `PATH` | All | `--base-path` |
| `LANG`, `LC_ALL`, `TERM` | All | `C.UTF-8`, `C.UTF-8`, `dumb` |
| `CI` | All | `1` from the backend; the default variables of `ci.actions` set it to `true` |
| `OHPCD_SANDBOX` | All | `workspace` or `bwrap` |
| `HOME`, `TMPDIR` | All | Placed last by the backend, so the `env` of the job cannot change them |
| `OHPCD_TASK_ID`, `OHPCD_TASK_TYPE` | All | Task id, task type |
| `OHPCD_TASK_API`, `OHPCD_TASK_TOKEN` | Always for external executors. For a step of `ci.job` only when the claim reply carries `task.protocol.task_api`, and then as a restricted token | The address of the loopback API of this task and its one-time token. Both stop working when the task ends |
| `OHPCD_TASK_DIR` | External executors | The path of the task directory as the task process sees it |
| `OHPCD_RESUME_FILE`, `OHPCD_RESUME_KIND` | Resumed tasks | The path of `resume.json`; `children` or `answer` |
| `job.env`, `job.secrets` | `ci.job` | `job.env` is passed as it is. `job.secrets` is exchanged for the values, which go into environment variables only: they are not written to files and do not enter logs |

`ci.actions` also has a set of default variables. The layers are applied in this order: the base variables of the backend, the default variables, the `env` of the job, `GITHUB_ENV`, the variables of the Runner itself, the `env` of a composite action, the `env` of the step. A layer on the right takes precedence. The directories accumulated through `GITHUB_PATH` go in front of `PATH`.

| Variable | Value |
|---|---|
| `CI`, `GITHUB_ACTIONS` | Both `true` |
| `GITHUB_ACTION` | The `id` of this step. `run` steps without an `id` get `__run`, `__run_2` and so on, in order |
| `GITHUB_ENV`, `GITHUB_OUTPUT`, `GITHUB_PATH`, `GITHUB_STEP_SUMMARY` | The absolute paths of the four file command files of this step |
| `GITHUB_EVENT_PATH` | The absolute path of `.ohpcd-ci/event.json`. Not set when the job has no event |
| `GITHUB_WORKSPACE` | The absolute path of the working directory |
| `RUNNER_OS`, `RUNNER_ARCH`, `RUNNER_NAME` | `Linux`, `Windows`, `macOS` or `HarmonyOS` (the build for HarmonyOS PCs reports `HarmonyOS`); `X64`, `ARM64`, `ARM` or `X86`; the hostname the worker registered with |
| `RUNNER_ENVIRONMENT`, `RUNNER_TEMP` | `self-hosted`; `.ohpcd-ci/tmp` |
| `GITHUB_EVENT_NAME`, `GITHUB_JOB`, `GITHUB_REF`, `GITHUB_REF_NAME`, `GITHUB_REF_TYPE`, `GITHUB_REF_PROTECTED`, `GITHUB_SHA` | Taken from the field of the same name in the `github` context. Not set when the context does not have it |
| `GITHUB_REPOSITORY`, `GITHUB_REPOSITORY_ID`, `GITHUB_REPOSITORY_OWNER`, `GITHUB_REPOSITORY_OWNER_ID`, `GITHUB_RUN_ID`, `GITHUB_RUN_NUMBER`, `GITHUB_RUN_ATTEMPT` | Same as above |
| `GITHUB_WORKFLOW`, `GITHUB_WORKFLOW_REF`, `GITHUB_WORKFLOW_SHA`, `GITHUB_ACTOR`, `GITHUB_ACTOR_ID`, `GITHUB_TRIGGERING_ACTOR` | Same as above |
| `GITHUB_HEAD_REF`, `GITHUB_BASE_REF`, `GITHUB_API_URL`, `GITHUB_SERVER_URL`, `GITHUB_GRAPHQL_URL` | Same as above |

Rules: the name of an environment variable may contain only letters, digits and underscores and may not start with a digit. The `OHPCD_` prefix is reserved; when the `env` of the job uses it, no step runs at all. `GITHUB_*` and `RUNNER_*` cannot be overridden by the job: the assignment is ignored and a notice is left. `NODE_OPTIONS` cannot be set through `GITHUB_ENV`. `RUNNER_DEBUG` and `RUNNER_TOOL_CACHE` are not set. `GITHUB_ACTION_PATH` exists only inside an action.

<!-- Source: internal/isolation/workspace.go, internal/isolation/bwrap.go, internal/executor/cijob.go, internal/executor/external.go, internal/executor/ciactions_expr.go, internal/executor/ciactions.go -->

## How steps run (`ci.actions`)

| Item | Rule |
|---|---|
| Script | `run` is written to a script file first and then passed to the shell. Without `shell` it is `bash -e {0}`, or `sh -e {0}` when there is no `bash` |
| Accepted `shell` values | `bash` (with `--noprofile --norc -o pipefail` added), `sh`, `pwsh`, `powershell`, `python`. A custom form must contain `{0}`. `cmd` is not supported; no step of the job runs |
| Exit code of a `pwsh` or `powershell` step | The script is dot-sourced from the command line, as the official runner does it. An `exit` statement in the script makes the process exit with `1`, whatever number it gives. On GitHub-hosted Windows machines the official runner reports `Process completed with exit code 1.` for such a step as well |
| Limits | A job has at most 100 steps. One script is at most 256 KiB. When the environment variables exceed 1024 KiB in total, the process cannot be started |
| `action.yml` | Only the common YAML forms are accepted (block mappings, block sequences, quoted scalars, block scalars, flow collections, comments). Anchors and aliases, tags, multiple documents and tab indentation are errors. The file is at most 1 MiB, nesting at most 64 levels |
| Service variables (GitHub task source) | With the GitHub task source, every step process also receives the service variables that the official runner takes from the job message: `ACTIONS_ID_TOKEN_REQUEST_URL` and `ACTIONS_ID_TOKEN_REQUEST_TOKEN` in every step; `ACTIONS_RUNTIME_URL`, `ACTIONS_RUNTIME_TOKEN`, `ACTIONS_RESULTS_URL`, `ACTIONS_CACHE_URL`, `ACTIONS_CACHE_SERVICE_V2` and `ACTIONS_CACHE_MODE` only in a step that runs a JavaScript action; `ACTIONS_ORCHESTRATION_ID` in every step when the switch for it on the GitHub side is on. They come after the `env` of the step, so a step cannot replace them, and they are not part of the `env` context. The official `actions/upload-artifact` and `actions/cache` rely on them and have not yet been run against GitHub with this runner; a JavaScript action needs `node` on the runner |

<!-- Source: internal/executor/ciactions.go, internal/miniyaml/miniyaml.go, internal/ghsource/jobconvert.go -->

## Output commands

A line in the output of a step that stands alone and has the form `::command [key=value,...]::data` is a workflow command. The command name is not case-sensitive. The old form `##[command key=value;...]data` is recognised as well. Command lines do not enter the log. A line longer than 64 KiB is no longer treated as a command. When the processing of a command fails (for example `set-output` without `name`, output written through it above 1 MiB in total, or a command that is disabled), the step fails, even when its exit code is `0`.

| Command | Effect |
|---|---|
| `::add-mask::<value>` | Masks the value: from this line on, every occurrence of the value in the output of the job and in the job log is written as `***`. A job can register at most 100 values through this command, at most 64 KiB in total. Values beyond the limits are not registered; a notice is left and an annotation is recorded |
| `::set-output name=<name>::<value>` | Writes an output of this step. It is merged with `GITHUB_OUTPUT`, and for the same name `GITHUB_OUTPUT` wins. The output written through this command by one step is limited to 1 MiB in total; above that the step fails |
| `::save-state name=<name>::<value>` | The line is accepted and has no effect |
| `::set-env name=<name>::<value>` | Disabled by default. When the process environment holds `ACTIONS_ALLOW_UNSECURE_COMMANDS=true`, the variable enters the environment from the next step on |
| `::add-path::<path>` | Disabled by default, allowed under the same condition as above. From the next step on it goes in front of `PATH`. It shares the limit on the number of directories with `GITHUB_PATH` |
| `::add-matcher::<file>` | Registers a problem matcher. An output line that matches is replaced by a notice line `##[level]...`, and an annotation is recorded |
| `::remove-matcher owner=<name>::` or `::remove-matcher::<file>` | Removes a matcher by owner or by file |
| `::debug::<text>` | Not shown |
| `::warning::<text>`, `::error::<text>`, `::notice::<text>` | Writes a line `##[warning]`, `##[error]` or `##[notice]` in the log and records an annotation. The message is at most 4096 characters |
| `::group::<name>`, `::endgroup::` | Groups lines: `##[group]<name>` and `##[endgroup]` are written in the log |
| `::echo::on` or `::echo::off` | When on, the command lines that were processed are echoed into the log as well. The default is off |
| `::stop-commands::<marker>` | Until the line with the marker appears again, no command in the output is processed. A job can register at most 1000 markers, 64 KiB in total. The command that reaches a limit does not take effect, and a notice is left |

In keys and data, `%0D`, `%0A` and `%25` are turned back into a carriage return, a line feed and a percent sign; in keys, `%3A` and `%2C` as well. A job records at most 50 annotations.

| File | Format | Effect |
|---|---|---|
| `GITHUB_ENV` | One `name=value` per line, or multiple lines as `name<<delimiter` up to a line that is exactly the delimiter | From the next step on, the variables are in the environment and in the `env` context. When the format is wrong, the step fails and nothing in the file takes effect. The step also fails when the file itself is above 1 MiB |
| `GITHUB_OUTPUT` | Same format | Becomes `steps.<id>.outputs.<name>`. Keys and values together are limited to 1 MiB; above that the step fails |
| `GITHUB_PATH` | One directory per line | From the next step on, the directories go in front of `PATH`, a later one further in front. A job collects at most 1000 directories through it (`::add-path::` shares this limit; a directory that is written again does not count twice): the file that would add a new directory beyond the limit does not take effect, and the step fails. The step also fails when the file itself is above 1 MiB |
| `GITHUB_STEP_SUMMARY` | Markdown text | Appended to the job summary. One file is limited to 1 MiB and the summary to 32 KiB in total. A file that exceeds the limit is not included, and a notice is left |

When the job deletes the file, it is treated as having no content, and a notice is left. When the place of a file is not a regular file (it has been replaced by a directory or a named pipe), the step fails: the Runner does not wait when it opens these files.

<!-- Source: internal/executor/ciactions_commands.go, internal/executor/ciactions_expr.go, internal/executor/ciactions_matcher.go, internal/executor/ciactions_annotation.go -->

## Expressions

An expression is written as `${{ expression }}`. The operators are `!`, `==`, `!=`, `<`, `<=`, `>`, `>=`, `&&` and `||`; there is no arithmetic. The literals are `true`, `false`, `null`, `NaN` and `Infinity`. `null`, `false`, `0`, `NaN` and the empty string are treated as false. An expression is at most 21000 characters, with at most 50 levels of nesting. The results of `format`, `join` and `toJSON` and the strings produced by template evaluation are at most 1 MiB; above that the evaluation fails. One evaluation also has two overall limits: at most 1000 function calls, and at most 4 MiB in total for the strings returned by function calls and for the text rendered by a template that mixes text and expressions. One evaluation is the outermost evaluation of one `${{ … }}`; nested calls and the expressions inside one template share it. Calls that are never evaluated do not count (the side skipped by `&&` or `||`, the value that `case` does not choose), and neither do values read from a context or literals. Above either limit the evaluation fails.

| Where an expression may be written | Contexts available |
|---|---|
| `job.env` | `github`, `needs`, `strategy`, `matrix`, `vars`, `inputs`, `secrets` |
| `defaults.run` | The contexts in the row above, plus `env` |
| `job.outputs`, and `name`, `run`, `with`, `shell`, `working-directory`, `env`, `timeout-minutes` of a step | The contexts in the row above, plus `job`, `runner`, `steps` |
| `if` and `uses` of a step | Same as the row above, without `secrets` |

`steps.<id>` has `outputs`, `outcome` and `conclusion`. `job.status` is `success`, `failure` or `cancelled`. `runner` has `name`, `os`, `arch`, `temp` and `environment`. `github.token` is `null`. For a secret the job did not receive, `secrets.<name>` is the empty string.

| Function | Arguments |
|---|---|
| `contains`, `startsWith`, `endsWith` | 2 |
| `format` | 1 to 255 |
| `join` | 1 to 2 |
| `toJSON`, `fromJSON` | 1 |
| `case` | 3 to 255, and the number may be odd |
| `hashFiles` | 1 to 255. Cannot be used in `job.outputs` |
| `success`, `failure`, `cancelled`, `always` | Status functions. They take no arguments |

<!-- Source: pkg/expr/expr.go, pkg/expr/parse.go, internal/executor/ciactions_expr.go -->

## Timeouts, cancellation and failures

| Case | Step (`ci.actions`) | Job conclusion | Report |
|---|---|---|---|
| The exit code of a step is not `0` | `outcome` and `conclusion` are both `failure` | `failure`. Each later step has its `if` evaluated; one without `if` is recorded as `skipped` | The result file is uploaded as usual and reported through `/result`, not through `/fail` |
| A step with `continue-on-error: true` fails | `outcome` is `failure`, `conclusion` is `success` | Not affected | — |
| A step exceeds `timeout-minutes` | `failure`, with `error` set to `timed_out` | `failure` | Same as the first row |
| The job exceeds `timeout_sec` (21600 seconds by default) | The step that is stopped is recorded as `cancelled` | `timed_out` | Same as the first row |
| The control plane requests a cancellation | The running step is recorded as `cancelled`. Among the later steps, those whose `if: always()` or `if: cancelled()` is true still run; the others are skipped | `cancelled` | Result file, job log and `/result` as usual. When the wrap-up steps have not finished after the grace period (300 seconds by default), they are stopped by force and `/fail` is sent |
| A step of `ci.job` fails or times out | No later step runs | — | `/fail` with `is_infra_error=false` |
| `ci.job` or an external executor receives a cancellation | Stops at once | — | `/fail` with `is_infra_error=false` and the message `操作已被取消` |
| The lease is lost (a heartbeat gets `409`) | Stops at once. The process is stopped | — | Nothing more is written back to the control plane for this task |
| The Runner receives `SIGTERM` or `SIGINT` | The process is stopped | — | `/fail` with `is_infra_error=true` and the message `工位关停，任务中断` |
| The job asks a person a question, requests an approval, or hands the task back | Stops after the current step has run. No later step runs | — | Neither `/result` nor `/fail` is sent. Only local cleanup is done |

Constructs that are valid on GitHub but not supported here (`uses: docker://…`, `shell: cmd`, running in a container) are rejected in the preflight pass. No step runs, the conclusion is `failure`, and the `error` in the result file starts with `unsupported: `.

<!-- Source: internal/task/task.go, internal/executor/ciactions.go, internal/executor/cijob.go -->

## Exit codes and error classification

| Category | How it is decided | What the control plane does |
|---|---|---|
| Task failure (`is_infra_error=false`) | The exit code of a step is not `0`. The task payload is not valid. A required test report or a declared artifact is missing. A file command has the wrong format. The job moved or replaced its own task directory. The job replaced a file or directory in the task directory with a symbolic link that points outside the task directory while the Runner is about to read or write through it | Counts towards the number of retries |
| Infrastructure error (`is_infra_error=true`) | The sandbox or the scope cannot be started. There is no `/bin/sh`. A child process cannot be started. The one-off directory cannot be created. While the source is fetched or an action is downloaded, the control plane is unreachable or replies `5xx`. A credential cannot be exchanged for its value. The runtime environment fails, for example a full disk or a read-only file system. The worker shuts down. An internal error of the executor | Does not count towards the number of retries. The task is always re-queued, until `deadline_at` (ADR-001) |
| Exit code of an external executor | `0` is success. `3` is an infrastructure failure. Any other code is a task failure, and the message is taken from the tail of standard error | Handled as one of the two categories above |

By ADR-001, an infrastructure error does not use up the `attempts` of a task and is bounded by `deadline_at` only. The `infra_failures` counter is used for alerts only.

<!-- Source: internal/task/task.go, internal/executor/executor.go, internal/executor/cijob.go, internal/executor/external.go, adr/README.md -->

## How results and logs are returned

| Content | Where it goes |
|---|---|
| Result of `ci.job` | The JSON that `job.result.from` points to goes into `result_summary.result`. The file that `job.artifact.path` points to is uploaded as the artifact. `job.tests.report` is parsed as declared into a test summary |
| Result file of `ci.actions` | Holds `conclusion`, `steps[]`, `annotations`, `outputs`, `summary` and `error`. Each step has `number`, `name`, `outcome`, `conclusion`, `exit_code`, `duration_ms`, `stdout_tail`, `stderr_tail` and `notes`. The two output tails are 1024 bytes each and are masked before they are written |
| Job log of `ci.actions` | The NDJSON file `job-log.ndjson`: one `header` record, one `step` record at the start and one at the end of each step, the output merged in order of arrival into `out` records (`data` is base64, with `elapsed_ms`), and one `end` record at the end. The size limit comes from `--job-log-max-bytes`; above the limit only the beginning is kept and marked `truncated` |
| Upload of the job log | Uploaded through `PUT /v1/runners/tasks/<task ID>/logs` after the artifact and before `/result`. Best effort: when the log cannot be written or uploaded, the job conclusion is not affected, and the reason goes into the `job_log` field of the final progress report |
| Output tails of `ci.job` and of external executors | When a step fails or times out, the message carries `stdout_tail` and `stderr_tail`. They enter the audit with the failure report |
| Masking | Repository secrets and values registered with `::add-mask::` are written as `***` in the job log, the result file and the output tails |

With GitHub as the task source, the Runner reports the status of each step, the logs and the result to GitHub directly, through the interfaces of GitHub Actions. What differs from the official runner is in [known limitations](known-limitations.md).

<!-- Source: internal/executor/ciactions.go, internal/executor/ciactions_log.go, internal/executor/cijob.go, internal/task/task.go, pkg/protocol/client.go -->

## Examples

```bash
# Write the output and an environment variable of one step for later steps
echo "version=1.2.3" >> "$GITHUB_OUTPUT"
echo "BUILD_MODE=release" >> "$GITHUB_ENV"
# A multi-line value
cat >> "$GITHUB_OUTPUT" <<'EOF'
notes<<EON
First line
Second line
EON
EOF
# Groups, notices, masking
echo "::group::Install dependencies"
echo "::warning::This check was skipped"
echo "::add-mask::$(cat signing-key.txt)"
echo "::endgroup"
```

## Related documents

[Command-line reference](cli.md) · [Configuration reference](configuration.md) · [Deployment and integration](deployment.md) · [Troubleshooting](troubleshooting.md) · [Protocol](../protocol/PROTOCOL.md) ([English](../protocol/PROTOCOL.en.md)) · [Architecture](architecture.md) · [Design records](adr/README.md) ([English](adr/README.en.md))
