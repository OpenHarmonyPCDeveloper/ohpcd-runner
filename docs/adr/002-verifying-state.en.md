# ADR-002: Adding the verifying state

> English translation of [002-verifying-state.md](002-verifying-state.md). The Chinese document is the authoritative text; if the two differ, the Chinese one prevails.

- Status: adopted (P0)
- Date: 2026-11-30
- Related: technical design §3 state machine, PRD §8.6 independent verification

## Context

The main path of technical design §3 is `running → completed` (verification passes). But verification does not finish in an instant: after the worker reports the result, the independent verifier has to run tests, check the artifacts and check the budget, which may take from a few seconds to a few minutes. The original state machine has no state for the task during this time.

The lack of a dedicated state brings three problems:

1. **A misleading dashboard**: during verification the task shows "running" and cannot be told apart from tasks that are really executing
2. **Unclear lease semantics**: does the worker still hold the lease during verification? Are heartbeats still renewed? Will the reaper reclaim the task by mistake?
3. **Risk of re-entry**: if the lease expires during verification and the task is reclaimed and dispatched again, the task is executed twice

## Decision

A `verifying` state is added. It is entered when the worker reports the result, and left when the verification reaches a conclusion:

```
running --report_result--> verifying --verify_pass--> completed
                                      --verify_fail--> failed
```

Lease semantics:

- `verifying` is a state that **holds the lease** (in the same group as `claimed`/`running`/`waiting_human`)
- During verification **the worker-side heartbeat stops renewing the lease**, and **the verifier renews it** instead. Ownership of the lease is handed from the worker to the verifier at `report_result` (`lease_owner` does not change, but the party that renews becomes the system)
- So a worker going offline during verification does not cause the task to be reclaimed. If the verifier itself crashes, the task goes back to `queued` and is dispatched again after the lease expires (running it again is safer than marking it completed by mistake)

## Why not other options

| Alternative | Reason for rejecting it |
|---|---|
| No new state; the task stays `running` during verification | None of the three problems above has a solution |
| A new state, but the lease is released during verification | The task becomes "unowned", the reaper reclaims it, and it runs again |
| Verification runs synchronously (it is completed within the `report_result` request) | Verification may run for several minutes, and a synchronous call would time out. A crash of the verifier would also affect the reporting endpoint |

## Effect on the baseline

The `task_status` enum gains `'verifying'`, and the `LEASED` set contains it. The other state names and transitions are unchanged. `_shared-baseline.md` §3 has to be written back.
