# ADR-004: Three names for the isolation levels (strong only for kernel-level isolation)

> English translation of [004-isolation-levels.md](004-isolation-levels.md). The Chinese document is the authoritative text; if the two differ, the Chinese one prevails.

- Status: adopted (2026-12-01); **implemented in code** (P1-1, 2026-12-01: `migrations/002_isolation_workspace.sql`, `domain/isolation.py`, the claim predicate in `lease/repo.py`; all 138 tests pass, and the migration has been applied to both databases)
- Date: 2026-12-01
- Related: PRD §9.3 ephemeral sandbox, technical design §10 Linux ephemeral sandbox, §11 degraded isolation of host-backend, AC-M0-9, AC-M0-12

## Context

Technical design §10.1 labels the "one-off isolated work directory" of a Linux worker as `isolation_level=strong` directly, and PRD SEC-9.3 follows it. But what a one-off directory provides is a **clean state** (tasks do not interfere with each other, and it is cleaned up as soon as one ends), not **containment**: without a kernel boundary, the code of a task can read all the files and credentials of the worker user and use its network.

Confusing the two has consequences at the scheduling level: **untrusted code** such as a fork PR is considered fit to be dispatched to any `strong` worker, while in fact that worker offers it no protection at all. This contradicts the position of the white paper: "make risks visible, and do not pass something off as strong isolation".

## Decision

The isolation levels change from two to three, with names that tell the truth:

| Level | Meaning | Hard conditions | Tasks it can take |
|---|---|---|---|
| `strong` | A kernel-enforced boundary | Namespace isolation (containers / bubblewrap and other user namespaces solutions) + cgroup resource limits + outbound network restrictions | Any source, including fork PRs, external contributions and Agent-generated code |
| `workspace` | Clean state, no kernel boundary | One-off work directory + Tool Runner allow list + forced cleanup after the task | Trusted branches of the platform's own repositories, and low-risk tasks |
| `degraded` | Degraded isolation of host-backend | Separate work directory + restricted tool set + forced cleanup after the task (if snapshot restore cannot be done, it is written down as "not implemented") | Owned by the tenant itself and low risk; untrusted code has to be triggered after approval |

Scheduling rules:

- A task carries `isolation_requirement` (a separate column, already in the P0 schema), with one of the three levels above as its value;
- The claim query matches only `worker level >= task requirement`. Workers that do not match do not take part in claiming;
- The default requirement of a task is decided by **the trust level of the task's source**: a trusted branch of this repository → `workspace`; a fork PR / a first-time contributor / Agent-generated code → `strong`;
- The admission conditions for `degraded` workers to take CI work are in the overall assessment report §7.4 (no long-lived platform credentials, task-level read-only credentials, a one-off directory, the consent of the device owner, and approval required for first-time contributor PRs).

## Comparison with the current state (verified read-only on 2026-12-01)

- When this record was written, all CI workers ran inside the host application on HarmonyOS PCs and had no kernel-level boundary, that is, all of them were `degraded`. There were no Linux workers.
- When unprivileged user namespaces and bubblewrap are available on a Linux host, a Linux `strong` worker can be set up.
- A container solution that only provides a consistent environment and no containment does not change the level of a worker.

## Why not other options

| Alternative | Reason for rejecting it |
|---|---|
| Keep two levels and keep calling the one-off directory `strong` | The scheduler would on this basis dispatch untrusted code to an environment without a boundary |
| Two levels renamed `basic` / `degraded` | The residual risk of a Linux one-off directory (a separate user, and a cgroup can be added) differs from that of the HarmonyOS host-backend (inside the application sandbox, with a restricted tool set), and merging them loses information |
| No levels; rely on a task allow list | The allow list is on the control plane and the level is on the worker side. For the two to match, there has to be an enumeration that can be compared |

## Effect on the baseline

- The `isolation_level` / `isolation_requirement` enums: `strong` / `workspace` / `degraded`
- The title of technical design §10 and §10.1: a Linux one-off directory worker registers as `workspace` by default; only after namespaces + cgroup + network restrictions are added does it register as `strong`
- AC-M0-9: the cleanup standard of the one-off directory is unchanged. AC-M0-12: the labels of the three kinds of worker are 100% accurate, and one item is added: "the number of times an untrusted task is dispatched to a non-strong worker = 0"
- PRD §9.3 and §11.3 (AC-M0-12), technical design §10 / §11.2 and `_shared-baseline.md` have to be written back (the list of write-backs is in the overall assessment report §12)
