# Roadmap

[English](roadmap.md) | [简体中文](roadmap.zh-CN.md)

The roadmap states where the runner stands and what comes next. Items are ordered by priority and carry no dates. The issue tracker of this repository holds the concrete items. When a priority changes, this document changes first.

## Current version: 0.0.2

What is in place:

- Protocol 1.0 to 1.3 with the control plane: registration with tickets, token renewal, task trees, direct source download and task-scoped credentials (see [`../protocol/PROTOCOL.md`](../protocol/PROTOCOL.md)).
- Three kinds of tasks: `ci.job`, `ci.actions` and external executors (see [the job runtime contract](job-runtime.md)).
- Three isolation levels, measured at startup: `strong` (bubblewrap plus one systemd scope per task), `workspace` and `degraded`.
- Builds for Linux (amd64, arm64) and for HarmonyOS application packages. On a HarmonyOS PC the host application keeps the worker token through the identity channel (see [the security model](security.md)).
- A GitHub task source (experimental): the runner registers with a GitHub repository as a self-hosted runner and runs the jobs of the workflows of that repository without a control plane (see [the architecture](architecture.md), section 10). It has been verified against the GitHub service on Linux x86_64 and on a HarmonyOS PC: receiving jobs, check-out, compiling and running a C++ program with its test cases on the HarmonyOS PC, and reporting the result; what is not verified yet is in [known limitations](known-limitations.md).
- What a host application can show while a task runs: `step_started` and `step_finished` on standard output, the information about the task with `task_started`, and a live transcript of each task in `<state-dir>/jobs/` (see [the command line](cli.md)).

## Next

In order:

1. **Exercising the remaining parts of the GitHub task source against the GitHub service.** On a HarmonyOS PC, the host application registers the runner, starts it and runs jobs; this has been verified. Not yet exercised against GitHub: the report that follows a job timeout, expressions in `if`, `with` and `env`, remote actions, and the official actions that depend on service environment variables, such as uploading artifacts and using the cache.
2. **Production signing on HarmonyOS PCs.** Inside a production-signed application package the embedded runner does not start yet. It needs a developer certificate or a binary certificate. Until then a debug build is used.
3. **A final protocol text.** The protocol is still marked as a draft. Before it is finalized, the change log at its top is reorganized so that each version states what changed.
4. **Tools available to jobs on HarmonyOS PCs.** A binary that a job runs has to carry a code signature, and the compiler toolchain of the system is not on the `PATH` of the job. Detection and explanations are added so that a job which cannot work fails early and says why.
5. **Tickets read from a file by the install scripts.** The two install scripts take the ticket from an environment variable. They change to reading it from a file, so that it no longer appears on a command line.

## Candidates

These are known directions without a schedule. To move one forward, open an issue that describes the use case.

- Annotations and problem matchers: `::warning::` and similar commands produce annotation records, and `::add-matcher::` takes effect.
- Debug output: `::debug::` and a debug mode.
- Scope of the source download: other repositories, submodules, LFS objects and tags.
- Outbound network access for Linux `strong` workers, allowed by domain.
- Secret scanning in the continuous integration.
- A machine-readable description of the protocol messages (JSON Schema), for other implementations to check against.

## Not planned

- Docker actions and running jobs in containers. HarmonyOS PCs have no container runtime, and the sandbox of a Linux `strong` worker has no network.
- A JavaScript runtime built into the runner. JavaScript actions run with the `node` found on the worker.
- Windows workers. Windows is used for development and for part of the test suite.
