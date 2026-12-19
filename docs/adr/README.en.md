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

Notes for reading:

- For the protocol, [`protocol/PROTOCOL.md`](../../protocol/PROTOCOL.md) is authoritative; an English translation is at [`protocol/PROTOCOL.en.md`](../../protocol/PROTOCOL.en.md).
- Each record describes the situation at the time of its decision. Where a record differs from the implementation, [`protocol/PROTOCOL.md`](../../protocol/PROTOCOL.md) and the source code are authoritative.

New design records continue the numbering and are placed in this directory, with the file name in the form "number-short title".

Each record also has an English translation in this directory, with `.en.md` appended to the file name.
