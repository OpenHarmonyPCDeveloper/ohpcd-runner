# Design records

[English](README.en.md) | [简体中文](README.md)

A few trade-offs of the protocol and the Runner are recorded here. Each record states the context, the decision, the other options that were considered, and the effects.

| Number | Decision | Date |
|---|---|---|
| ADR-001 | Infrastructure errors do not count as retries | 2026-11-30 |
| ADR-002 | Adding the verifying state | 2026-11-30 |
| ADR-003 | When a task is claimed, the worker's concurrency count has to be updated atomically in the same transaction as the claim | 2026-11-30 |
| ADR-004 | Three names for the isolation levels (strong only for kernel-level isolation) | 2026-12-01 |
| ADR-005 | Run orchestration: one job is one task, and the conclusion of the job is written in the result file | 2026-12-02 |
| ADR-006 | Worker groups: the group is an attribute of the worker in the database, and the control plane filters by group when a task is claimed | 2026-12-08 |
| ADR-007 | GitHub task source: the runner connects to a repository as a self-hosted GitHub runner | 2026-12-13 |

Three things to know when reading:

- "technical design", "PRD" and "P1-SPEC" in the records refer to the internal planning documents from development. They are not released with this repository. For the protocol, [`protocol/PROTOCOL.md`](../../protocol/PROTOCOL.md) is authoritative; an English translation is at [`protocol/PROTOCOL.en.md`](../../protocol/PROTOCOL.en.md).
- "Migration 0xx" in the records is the migration number of the control plane database. Where Python modules are mentioned, the text describes the implementation of the control plane at that time.
- The records were written during development and keep the names used at that time. "ECS", "Merge", "Phase", "P0", "P1-1", "AC-M0-x", "M1", "SEC-9.5", "white paper", "overall assessment report" and the like refer to the control plane, milestones and review rounds. The related documents are not released with this repository.

New design records continue the numbering and are placed in this directory, with the file name in the form "number-short title".

Each record also has an English translation in this directory, with `.en.md` appended to the file name.
