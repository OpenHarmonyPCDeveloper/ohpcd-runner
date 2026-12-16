# Runner protocol (runner-protocol/1.3 · draft RFC)

> English translation of [PROTOCOL.md](PROTOCOL.md). The Chinese document is the authoritative text; if the two differ, the Chinese one prevails.

> Status: **draft**. This file is the external contract of the control plane and the basis for the Runner implementation.
> Evening of 12-01: two backward-compatible extensions (§3.1 `task_types`, §3.4 `task_status`), prompted by two findings made while implementing the Runner: "a worker that can only run ci.job would claim tasks of other types" and "after requesting approval the Runner had no way to learn the decision".
> Evening of 12-02: backward-compatible extension (§3.1 `renew_before_sec`, new §3.12 renewal). The reason: after the 24-hour worker token expired, a worker could only register again with a ticket, and on HarmonyOS devices a ticket has to be entered by a person, so a worker could not stay online for long.
> 12-03: new §3.13, Actions jobs (`payload.type = ci.actions`). The control plane added the missing part of the Actions server (run orchestration, ADR-005); each job is one task, and the conclusion is written in the result file.
> 12-06: backward-compatible extension (new §3.14, job log). The build record page has to show the complete output of each step of a job, but the result file only keeps the last 1 KiB of each step; the artifact endpoint has one slot per task, so a separate endpoint was added. Later the same day the `out` record gained `elapsed_ms` (the number of milliseconds between the start of this step and the arrival of this piece of output), which the page shows in front of each output line as the elapsed time. Old logs without this key can still be read.
> 12-07: backward-compatible extension (a new section "uses steps" in §3.13, and the new source fetch endpoint in §3.15). `uses:` steps in an Actions job are now run by the Runner (the built-in `actions/checkout`, and local and remote actions). The payload gained the optional `job.source` (source description) and `job.actions_base_url` (action site). When neither is given, only the `actions/checkout` step fails, with the reason; the other steps run as usual.
> Evening of 12-07: backward-compatible extension (labels for repository secrets in §3.10, the `secrets` context in §3.13). Actions jobs can now use repository secrets: the control plane lists the secrets a job references in `credentials_scope` under the label `repo:<repository id>:<secret name>`, and the Runner exchanges them all before the job starts. Secrets go only into expression evaluation; in logs and results they are always written as `***`.
> Late night of 12-07: backward-compatible extension (the new value `cancel_requested` for `task_status` in §3.4, and rule 9 of the execution rules in §3.13). After a run was cancelled, an Actions job used to have no choice but to leave: the lease was taken back, the Runner got a 409, and wrap-up steps such as `if: always()` never had a chance to run. Now the control plane keeps the lease at first and returns `cancel_requested` in the heartbeat. The Runner stops the step that is running, runs the wrap-up steps, and then hands in the job result as usual (conclusion `cancelled`). The wrap-up steps get a grace period (5 minutes by default); when it ends and they have not finished, they are stopped by force and the job is reported as a failure. §4 records the full set of cancellation rules on the control plane side (an unclaimed task ends at once; for a task on a worker, the task ends with the Runner's report after cancellation is requested, the task is not dispatched again when the worker loses contact, and a 600-second grace period is the backstop).
> Afternoon of 12-07: backward-compatible extension (a new section "Workflow commands" in §3.13). Commands such as `::add-mask::`, `::set-output::`, `::group::`, `::warning::` and `::stop-commands::` in the output of a step used to be ordinary text: they went into the log as written and had no effect. The Runner now handles them by the rules of actions/runner: masking, passing outputs and grouping log lines. The lines written to the log have the same format as the raw GitHub log (the page uses them to fold groups and to mark warnings and errors). The claim flow for the payload has not changed, and old workers still run these jobs (they just do not process these commands).
> Early evening of 12-07: backward-compatible extension (`annotations` and `annotations_dropped` added to the result file in §3.13, and a new paragraph on annotations). The `::warning::`, `::error::` and `::notice::` commands, hits of problem matchers, and errors and notices written by the Runner itself used to leave only one line in the job log. Each of them is now also recorded as an annotation, which is handed in with the job result file (attached to the step where it appeared, with file, line and column). For a job without annotations, the result file is byte for byte the same as before.
> Night of 12-07: backward-compatible extension (the "Expressions" section of §3.13 rewritten, `hashFiles()` added). Expressions were completed to match the semantics of GitHub: context names, function names and property names are not case-sensitive (except the first level of `env`), dynamic indexes and object filters, `case`, the number of arguments of a function is checked when the expression is parsed, `toJSON` indents with 2 spaces, and the way to write strings (two single quotes in a row stand for one quote, and a backslash is not an escape). `hashFiles()` was added on the Runner (it finds files by pattern in the working directory of the task and hashes them; reading is limited to the task directory). There is no arithmetic in expressions (`1 + 2` is a syntax error). The claim flow for the payload and the shape of the result file have not changed; dynamic indexes and object filters, which used to be judged "unsupported", now run.
> Night of 12-07 (a little later): backward-compatible extension (one more optional key `position` in `job` in §3.13). When a worker did not have enough free slots, which of several tasks created at the same time was claimed first depended on the physical position of the task rows in the database and was not deterministic. The control plane now claims them in the order of the jobs in the run (matrix jobs start in order, as on GitHub). The key is used only by the control plane for sorting; the Runner does not read it. Old control planes without the key work as before.
> Night of 12-07 (third batch): backward-compatible extension (five more optional keys in `job` in §3.13). `container` and `services` (the job container and service containers), and `environment` (the job environment): the Runner recognises them and validates the way they are written, and the result file gained `environment` and `environment_url`. This version of the Runner cannot yet run a job in a container; a job that needs a container runtime fails in the Set up job step and states the reason (see "Job container and service containers"). `secret_aliases` and `called_job_id` (see "Secret aliases and the job id in the called workflow"): when the control plane expands a job-level `uses` (calling another workflow) into ordinary jobs and dispatches them, these two keys let the secret names and `github.job` of the called workflow match GitHub as written. All of them are optional keys; tasks without them are the same as before.
> 12-08: backward-compatible extension (labels for environment secrets in §3.10). The control plane gained environments and deployment protection rules (required reviewers, wait timers, deployment branches and tags): when a job declares an environment (`jobs.<id>.environment`), it has to pass these rules before it starts. After the rules have passed, the secrets of the environment are listed in `credentials_scope` under the label `env:<environment id>:<secret name>`. When a repository secret has the same name, the environment secret wins (the Runner exchanges the repository secrets first and the environment secrets after them). Variables of the environment reach the job through the `vars` context. Tasks that do not get such labels (environment jobs whose protection rules have not been passed) run as usual; only their `secrets` does not have the entries of the environment.
> 12-08 (a little later): backward-compatible extension (`context.vars` in §3.13 now carries the repository variables). The control plane gained repository variables (the repository level of the `vars` context of Actions, modelled on the configuration variables of GitHub): all variables of the repository are written in plain text into `context.vars` of the task payload (keys are always upper case); when a variable has the same name as an environment variable referenced by the job, the environment variable wins; and a name the job references but that is not set is filled in with the empty string (as on GitHub: a variable that is not set reads as the empty string). Runs that need manual approval (from forks) get them as well. GitHub restricts secrets only for builds on forks. The shape of the payload has not changed and old Runners work as usual; there are simply values in `vars` from now on.
> 12-09: backward-compatible extension, document version raised to 1.1. **Additions only: a Runner that speaks only 1.0 keeps working**, and a Runner that speaks 1.1 also keeps working with a control plane that does not have these features yet (when the reply has no new fields, it behaves as 1.0). This version brings the task tree: a task can delegate work to child tasks, ask a person a question, request approval or hand back the worker, and resume when the results are in. For this purpose the registration request has one more optional field `protocol_version` (§3.1), the claim reply has `task.tree`, `task.protocol` and the top-level `resume` (§3.2), and there are five new endpoints (§3.16 delegate, §3.17 ask a person, §3.18 request approval, §3.19 hand back the worker, §3.21 fetch the artifact of a child task) and three task states that do not occupy the worker (§3.22). The `task_status` of the heartbeat reply therefore has three more values (§3.4). On the Runner side there is also: an upper bound on the interval of heartbeats that carry a task while the task is running (10 seconds by default, §3.4), and steps of `ci.job` can call four kinds of task-tree requests with a restricted token (delegate, ask a person, request approval, hand back the worker; §3.16 to §3.19). Nothing in what 1.0 already had was changed (only the version number in the document title was raised to 1.1).
> 12-09 (security fix): a backward-compatible tightening (§3.1, "Tickets bound to a hostname"). When a registration ticket is issued, it can be bound to a hostname. A re-registration with the same hostname accepts only a ticket issued for it, and revokes the earlier tokens of this worker. Runners that speak 1.0 or 1.1 need no change: they present a ticket as usual when they register again; the ticket only has to be issued for that hostname.
> 12-09 (a little later): backward-compatible extension, protocol minor version 1.2. **Additions only: a Runner that speaks only 1.1 keeps working.** "Direct source download" was added (§3.23): the claim reply has one more optional top-level field `source` (§3.2), there is one new endpoint `POST …/source-ticket` (§3.23), and the request body of `/result` has one more optional `source` object (§3.7). For a task whose reply has no `source`, everything stays as it was: the source is still fetched by the control plane and handed to the worker through §3.15. This version was not released on its own: the protocol version number of the Runner went straight to 1.3 (see the next entry and the end of §3.23).
> 12-10: document version raised to 1.3. **Additions only: Runners that speak 1.0 or 1.1 keep working.** This version brings task-scoped credentials. When a Runner that speaks 1.3 claims a task, the reply has one more item, `task_credential`. It is valid only for this one task and this one time it is held, and from then on the task-level requests of this task all use it. The long-lived worker token appears only in three places: claim, heartbeat and renewal. The fencing header and the rule "stop on 409" are unchanged, and workers on old versions are not affected (the requirement applies to a worker from the day it registers as 1.3, and there is a global switch to fall back). The same section also describes the identity channel on the worker side: the worker token is kept in the system keystore and handed to the Runner through descriptor 3; it is no longer written to disk. Direct source download (§3.23) is released together with this version. Everything about task-scoped credentials and the identity channel is in §3.24. Of what 1.1 already had, only three places were corrected (the statement about the maximum number of days of the renewal chain, and two places that said "written to disk"); everything else is unchanged (only the version number in the document title was raised to 1.3).
> The original is kept in this repository; this file is authoritative.
> The differences from the first design draft are listed in "Differences from the technical design" at the end of this document. In this document, "technical design", "M1" and "SEC-9.5" are the names used during development for the design draft, the milestones and the review rounds.

## 1. General rules

- **The worker only makes outbound connections**: the Runner always calls the control plane over HTTPS/JSON, and the control plane never connects into the worker. The worker needs no inbound port and holds no inbound credential of the control plane.
- **Each credential covers one part**:
  1. `ticket_secret`: a one-time registration ticket, used only for `POST /v1/runners/register` and consumed on use.
  2. `worker_token`: the identity of the worker. It is issued at registration, is valid for 24 hours and is sent in `Authorization: Bearer`. Before it expires it can be exchanged for a new token (§3.12; no ticket is needed). The renewal chain has an upper bound (30 days by default, configurable on the control plane, §3.12); after it a ticket is needed to register again.
  3. `scoped_token`: a task-level short-lived credential, issued with the task when it is claimed. Its lifetime is aligned with the lease. It can only be used to exchange for the plaintext value of the one label it is granted (`POST /v1/credentials/resolve`).
  4. `task_credential` (added on 12-10, protocol 1.3): the task-scoped credential, issued to a worker that speaks 1.3 when it claims a task. It is valid only for this one task and this one time it is held. From then on the task-level requests of this task all use it, and the worker token no longer appears on the path of task execution (§3.24).
- **Platform secrets are not handed out**: the claim response holds only credential labels and the scoped token. The plaintext secret appears once only, when the harness exchanges it with the scoped token, and is revoked when the task ends.
- **The old holder must yield**: every task-level write carries the current `fencing_token` (request header `X-Ohpcd-Fencing-Token`). A `409 fencing_conflict` means that the lease has been reclaimed or has moved to a new generation. The Runner must **stop the task at once, discard its local state and claim again**, and must never retry the original write.
- **The executor does not grade its own work**: the Runner reports only result summaries and artifacts. `completed` can only be written by an independent verifier.

## 2. Transport and envelope

- Base URL: the root path of the control plane; all endpoints are below `/v1`.
- Request and response bodies are JSON (except uploads of artifacts and job logs: raw byte bodies). UTF-8. Times are ISO8601 UTC, ending with `Z`, throughout.
- Response envelope:

```json
{"ok": true,  "data": {...}, "error": null}
{"ok": false, "data": null,  "error": {"code": "fencing_conflict", "message": "...", "fencing_token": 0}}
```

- HTTP status codes: 200 success; 401 token invalid, expired or missing; 403 user not on the allow list, or ticket does not match the registered hostname; 404 not found; 409 lease conflict, duplicate request or state mismatch; 413 request body too large; 422 invalid input; 429 worker at capacity; 502 model gateway error; 503 gateway not configured or storage failure.

## 3. Endpoints

### 3.1 Register `POST /v1/runners/register` (authentication: ticket)

```json
{
  "ticket_secret": "<注册票据>",
  "hostname": "linux-strong-01",
  "os": "linux",
  "capabilities": ["linux", "shell", "python"],
  "max_concurrent_tasks": 2,
  "version": "runner-protocol/1.0",
  "isolation_level": "strong",
  "task_types": ["ci.job"]
}
```

`os` ∈ `linux | windows | macos | harmonyos | arm | container | browser`.
`isolation_level` ∈ `strong | workspace | degraded` (ADR-004: `strong` is only for environments with a kernel-level boundary; HarmonyOS PC and macOS are always `degraded` and must not report otherwise).

Response `data`:

```json
{
  "worker_id": "uuid",
  "tenant_id": "uuid",
  "worker_token": "<24h 工位令牌，只在此处出现一次>",
  "expires_at": "2026-12-02T12:00:00Z",
  "heartbeat_interval_sec": 45,
  "renew_before_sec": 21600
}
```

`renew_before_sec` (optional field, read as 21600 when absent): when fewer than this many seconds remain before the token expires, the Runner should renew it (§3.12).

`task_types` (optional, default `[]` = no limit): the task types (`payload.type`) for which the worker **has an executor**. Claims pick only from these types, so a Linux worker that can only run `ci.job` does not claim a task of another type and waste a retry on it. An invalid entry (not a string, or empty) gets 422. After registration it can only be updated by registering again. When an upgrade of the Runner brings a new executor (or the configuration has changed), the Runner must find at startup that "the registered `task_types` differ from the current ones" and register again, otherwise it cannot claim tasks of the new type.

Registering again with the same `(tenant_id, hostname)` is a re-registration: the worker id stays the same, the load counters are reset to zero, and a new token is issued. Errors: `ticket_invalid` / `ticket_expired` / `ticket_revoked` / `ticket_exhausted` (401); an invalid field gets 422.

**Tickets bound to a hostname** (added on 12-09; security fix, migration 024. Checked by the control plane at registration): when a ticket is issued (`POST /v1/runners/join-tickets`), an optional `hostname` can be given (1 to 253 characters, validated by the same rule as the hostname at registration: not empty, no leading or trailing white space, no control characters; otherwise 422). Such a ticket can then only register this hostname. Without it the ticket is not bound. The rules at registration:

- The ticket is bound to a hostname: it can only register this hostname. Using it to register another hostname → 403 `ticket_hostname_mismatch`.
- The ticket is not bound to a hostname: it can only register a hostname that has "no worker record yet in this tenant". When the hostname already has a worker record (the re-registration above: after a reinstall, a lost token or a change of protocol version), a ticket issued for this hostname has to be used; otherwise the answer is again 403 `ticket_hostname_mismatch`.
- After a successful re-registration, all `worker_token` values issued earlier for this worker are revoked (the old token gets 401 `auth_token_revoked` at once), and the new token in the reply is used as usual. Renewal (§3.12) is not affected. A long-running Runner only has to switch to the new token after it registers again; nothing else is needed.
- The hostname is reported by the Runner itself when it registers. This rule is not device authentication: anyone who holds a ticket issued for a hostname can register with that hostname on any machine.

The message of the error code `ticket_hostname_mismatch` is `这台主机名已经有工位记录，需要用为这个主机名签发的票据`. A rejected registration leaves no trace (the use count of the ticket is not decreased, and worker records are not changed).

**Worker groups** (added on 12-08; control plane ADR-006, corresponding to runner groups in GitHub Actions): which group a worker belongs to is decided by the control plane. When a worker registers with a ticket, it enters the group named when the ticket was issued (when the ticket names none, the default group of the tenant). Neither the registration request nor its reply carries the group. The Runner does not need to declare, and cannot declare, which group it belongs to; registering again does not change the group of the worker.

**Protocol version** (added on 12-09, protocol 1.1; optional field, additions only): the request body can carry `"protocol_version": "1.1"`, which states that this worker speaks 1.1. `version` still carries the binary version, with the same meaning. The control plane records `protocol_version` on the worker and reads a missing value as 1.0. Tasks that require 1.1 are dispatched only to workers whose `protocol_version` is 1.1 or higher (§3.2).

On the Runner side: a Runner that speaks 1.1 sends `protocol_version: "1.1"` with every registration and records the protocol version in the registration it saves. When it finds at startup that the saved registration was left by a Runner of an older version (the protocol version is not recorded, or the recorded one is not the version it speaks now), it handles this by the rule "the registration must match the facts" (§5, rule 10): it registers once more, so that the control plane learns that this worker now speaks 1.1, and does not repeat this afterwards. The worker id stays the same (registering again with the same `(tenant_id, hostname)` updates the record). Registering again needs a ticket, so the first start after the upgrade has to be given a ticket once (the hostname already has a worker record, so this ticket has to be issued for that hostname; see "Tickets bound to a hostname" above).

### 3.2 Claim `POST /v1/runners/claim` (authentication: worker token)

```json
{"capabilities": ["linux", "shell"], "isolation_level": "strong", "available_slots": 1}
```

Response `data` (when there is no task, `task` and `lease` are `null` and `grants` is an empty array):

```json
{
  "task": {
    "task_id": "uuid", "mode": "batch", "priority": 0, "type": "ci.job",
    "capabilities_required": ["shell"],
    "payload": {"type": "ci.job", "acceptance": {}, "...": "..."},
    "credentials_scope": ["git:read"],
    "deadline_at": null,
    "isolation_requirement": "strong"
  },
  "lease": {"fencing_token": 7, "lease_expires_at": "...", "lease_ttl_sec": 300},
  "grants": [{"label": "git:read", "grant_id": "uuid", "token": "<scoped_token>", "expires_at": "..."}]
}
```

Matching rules: the task type is in the `task_types` the worker registered (no limit when none was registered) + the capabilities are a subset + the isolation level is sufficient (a `strong` worker can claim everything; `workspace` can claim `workspace`/`degraded`; `degraded` only `degraded`) + the backoff has elapsed + the deadline has not passed + **the group of the worker can use the repository of the task** (added on 12-08: the group is open to all repositories, or the repository of the task is granted to this group; for a task whose workflow names a group with `group:` in `runs-on`, only workers in that group can claim it) + priority. The worker group is decided by the control plane from the records in the database; the claim request does not carry the group. When the worker is at capacity the answer is 429 `worker_at_capacity` (the Runner should treat itself as busy and not retry until a slot is free).

**Long polling** (added on 12-08; optional field, additions only):

- The request body can carry `"wait_ms": <0..control-plane limit>`: when there is no task to claim, the control plane holds this request for at most this long. When a task is queued in the meantime it is claimed and answered at once. When the time has passed and there is still no task, the reply is the same empty reply as now, with `"claim_wait_ms": <the limit actually waited this time, in milliseconds>` added to `data`.
- Without `wait_ms` (or with 0) the behaviour is exactly as before: the empty reply is returned at once, without `claim_wait_ms`. When the control plane's own waiting limit (20 seconds by default) is smaller than the requested `wait_ms`, the control plane's limit applies, and `claim_wait_ms` carries the limit that was actually used.
- The rule on the worker side: a `claim_wait_ms` greater than 0 means that the control plane did wait for the worker, so the worker sends its next claim right after (with a short gap in between). When the reply has no such field, the control plane does not support long polling (an old version), and the worker falls back to claiming at its own polling interval (2 seconds by default).
- While waiting, the worker has to keep sending heartbeats and renewing its token. A claim request must not block the main loop of the worker. When the worker shuts down, it interrupts the claim request in flight. When a slot becomes free, it does not interrupt the claim request in flight (it may have just claimed a task, and cutting it off would leave that task waiting until the lease expires); it sends another claim at once after that request returns.
- A client that disconnects or a control plane that shuts down both end the wait early. Every repeated claim is an independent short transaction. No database connection is held and the worker row is not locked while waiting.

**Task tree and protocol requirement** (added on 12-09, protocol 1.1; optional fields, additions only): the `task` object has two new optional fields and the reply has one new optional field at the top level. Each is present only when it has a value.

```json
"tree": {"tree_id": "...", "depth": 0, "parent_task_id": null},
"protocol": {"min_version": "1.1", "task_api": ["delegate", "ask", "return", "request-approval"]}
```

- `tree`: present only when the task is in a task tree. For the root task `depth` is 0 and `parent_task_id` is `null`; for a child task `depth` is the `depth` of its parent plus one.
- `protocol`: present only when the task requires 1.1. `task_api` lists the kinds of task-tree requests that the job of this task may call through the loopback task API of the Runner. In this version it is fixed to these four (`delegate` / `ask` / `return` / `request-approval`; §3.16, §3.17, §3.19, §3.18). The loopback task API and the command-line wrapper `tasktool` call them with kinds of the same names.
- `resume` (top level of the reply, next to `task` and `lease`): present only when the task is resumed. For its shape see §3.20.

The matching rules of the control plane therefore gain one more: when a task requires 1.1, it is dispatched only to workers whose `protocol_version` is 1.1 or higher (§3.1). Workers that speak only 1.0 cannot claim a task that carries `protocol`.

On the Runner side: when none of the three fields is present, or when the control plane does not support 1.1 at all, the behaviour is exactly as with 1.0. A malformed `tree` or `protocol` (not an object, `depth` not an integer, and the like) does not affect the claim: `tree` is treated as absent and `protocol` as absent, so the job does not get the loopback task API (§3.16). **A malformed `resume` must not be treated as absent**: running a resumed task from the start again would delegate the child tasks a second time. The Runner therefore executes no step at all and reports an infrastructure error (`/fail` with `is_infra_error: true`, §3.20).

**Direct source download** (added on 12-09, protocol minor version 1.2; optional field, additions only): the top level of `data` in the reply can also carry an optional `source`, next to `grants`, present only when it has a value. With it the control plane tells the worker that the source of this task is fetched by the worker itself from the code hosting platform (for the shape and the rules see §3.23). **When the reply has no `source`, or when it is malformed (not an object, `mode` not a string, and the like), it is treated as absent**: the claim succeeds as usual, the source is still relayed by the control plane through §3.15, and the worker behaves exactly as with 1.1.

### 3.3 Start `POST /v1/runners/tasks/{task_id}/start` (worker token + fencing header)

No request body. `claimed → running`: this is the only way a task leaves the "claimed" state. Result, failure and request approval accept a task only in the `running` state; when this step is skipped they all return 409. The control plane records `started_at` here and writes the event `task.started`. Response `data`: `{"status": "running"}`.

### 3.4 Heartbeat `POST /v1/runners/heartbeat` (worker token)

```json
{"task_id": "uuid 或 null", "fencing_token": 7, "running_tasks": 1, "available": true, "progress": {"step": 3}}
```

Response `data`: `{"lease_expires_at": "...", "renewed": true, "task_status": "running"}`. An idle worker has to send heartbeats as well (`task_id` is empty), otherwise it is judged offline. When `task_id` is present, the lease is renewed at the same time. When the lease is already lost the answer is 409 `fencing_conflict`.

`available` (corrected on 12-08): whether the worker has a free concurrency slot at this moment. The control plane writes it into the `available` flag of the worker and looks at this flag first when a task is claimed. **Task-level heartbeats must fill it in truthfully as well**: for a worker whose concurrency limit is greater than 1, it is `true` as long as it still has a free slot. (Earlier the Runner always filled in `false` in task-level heartbeats. While a task was running on a worker, its other free slots therefore could not get tasks and had to wait for the next worker-level heartbeat to recover.)

`task_status` (present only when a task is carried, otherwise `null`): the state of the task at this moment: `claimed` / `running` / `waiting_human` / `verifying`, plus `cancel_requested` (see below). After the Runner has requested approval, the task waits in `waiting_human` for a person to decide, and **during this time only the heartbeat gets through** (all task-level write-backs get 409). The heartbeat is how the Runner tells "still waiting" from "approved (back to `running`)". When the request is rejected, the lease has already been released and the heartbeat gets 409.

`cancel_requested` (added on 12-07): the control plane has requested the cancellation of this task (the run was cancelled), but **the lease is still valid** and it is waiting for the Runner to hand this task back. It is not the same thing as a 409: the Runner does not discard the task but winds it down according to the task type.

- `ci.actions` job: stop the step that is running, and evaluate the following steps as usual. Steps without `if` are skipped; steps with `if: always()` / `cancelled()` run as usual (so wrap-up steps can run). The Runner then writes the result file, uploads the job log and sends `/result`, and the job conclusion is `cancelled` (§3.13, rule 9 of the execution rules). The wrap-up steps do not necessarily come to an end: a grace period is counted from the moment `cancel_requested` is received (5 minutes by default; the worker environment variable `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` can change it, up to 1 hour). When the task has still not finished, it is stopped by force and goes to `/fail` instead.
- Other task types: stop at once and send `/fail`.
- Received while waiting for a manual approval: stop waiting for the decision, stop at once in the same way, and send `/fail`.

All of these `/fail` calls carry `is_infra_error: false` (a cancellation is not an infrastructure failure), and `error` states that the task was cancelled ("The operation was cancelled" and the like). The wrap-up progress report (§3.5, `phase: "failed"`) carries `cancelled: true`, and when the task was stopped only because the grace period ended (the wrap-up steps did not finish) it also carries `cancel_grace_exceeded: true`. When the control plane does not return this value, the Runner behaves as before: for a cancelled task there is only a 409 to see, and it stops at once (see the general rules).

**States related to the task tree** (added on 12-09, protocol 1.1): `task_status` has three more values: `waiting_children` / `waiting_answer` / `ready_to_resume` (§3.22). When a task enters one of these three states, the lease has already been handed back to the control plane and the worker is no longer occupied. When the Runner receives one of them in a heartbeat, it knows that the lease has been handed back: it stops the job of this task, writes nothing more back for it (there is no `/result` or `/fail` to send) and cleans up the working directory (§3.22). For the same reason its later heartbeats and write-backs for this task get 409. That is normal and not a loss of contact.

**Heartbeats that carry a task must be frequent** (added on 12-09, protocol 1.1): while a task is running, heartbeats that carry `task_id` are sent at intervals of at most 10 seconds (the Runner environment variable `OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS` can change it, 1 to 300 seconds). Cancellation requests (`cancel_requested` above) and the hand-back states reach the worker only through heartbeats, and one beat every 45 seconds is too slow. A Runner that speaks 1.1 in fact uses the shortest of three: the `heartbeat_interval_sec` given by the control plane, one third of the lease TTL, and this upper bound. The heartbeat of an idle worker (`task_id` empty) still follows `heartbeat_interval_sec` and is not affected.

### 3.5 Progress / checkpoint `POST /v1/runners/tasks/{task_id}/report` (worker token + fencing header)

```json
{"progress": {"step": 3, "note": "running tests"}, "checkpoint_ref": "cp/9a7b/0004"}
```

### 3.6 Artifact `PUT /v1/runners/tasks/{task_id}/artifact` (worker token + fencing header)

The request body is the raw bytes. `X-Ohpcd-Sha256` can be sent to declare the digest (a mismatch is rejected with 422). Response `data`: `{"result_ref": "...", "sha256": "...", "bytes": 12345}`.
A storage failure of the control plane (disk full / read-only directory / permissions) → 503 `storage_error`: the Runner reports `fail` as an **infrastructure error** (the task does not count as an attempt and is rescheduled after a backoff).
A task has only this one artifact slot. The result file of an Actions job (§3.13) occupies it, so the complete step log of the job goes through §3.14 instead.

### 3.7 Result `POST /v1/runners/tasks/{task_id}/result` (worker token + fencing header)

```json
{"result_summary": {"success": true, "result": {...}, "tests": {"passed": true, "failed": 0}},
 "result_ref": "<3.5 返回的 result_ref>",
 "cost": {"token_in": 3200, "token_out": 610, "money": 0.012}}
```

The task enters `verifying` and all scoped tokens of the task are revoked. **This is a self-reported summary**: whether the task becomes `completed` is decided by the verifier.
After it has entered `verifying`, the lease no longer belongs to the worker, and task-level writes all get 409. Anything that has to be handed in besides the result (the job log, §3.14) must be uploaded before this point.

A task in a task tree (added on 12-09, protocol 1.1) has one more destination. When it still has delegations that have not ended, handing it in through `/result` does not take it to verification. It goes to `waiting_children` instead and waits for the child tasks, and the `status` in `data` of the reply is `waiting_children`. That is normal and not an error. See §3.19 and §3.22 for details.

The request body has one more optional `source` object (added on 12-09, protocol minor version 1.2): how the source of this task was **actually** fetched, whether the direct download succeeded or it fell back to relaying through the control plane after the direct download failed, and what the reason for falling back was. For the shape see §3.23. A task that has not fetched source (the job has no `actions/checkout`) does not carry it.

### 3.8 Fail `POST /v1/runners/tasks/{task_id}/fail` (worker token + fencing header)

```json
{"error": "构建失败：…", "is_infra_error": false}
```

`is_infra_error=true` (network, disk or model gateway failure) does not count towards attempts (ADR-001). Response `data`: `{"status": "queued" | "dead_letter"}`.

### 3.9 Request approval `POST /v1/runners/tasks/{task_id}/ask-approval` (worker token + fencing header)

```json
{"action": "publish", "target": "registry/ohpcd", "reason": "发布适配包"}
```

The task enters `waiting_human`. The response `data` is the approval request (`status` is `pending` or `auto_rejected`; the latter means that the text of the request looked like a prompt injection, was rejected automatically, and the task has ended, so **the Runner must not continue**). After approval the task returns to `running`, and reporting continues with the **same** fencing_token.

Protocol 1.1 (12-09) also has `request-approval` (§3.18). It and this section are two different things, and both exist: `ask-approval` of this section leaves the task in `waiting_human` and **does not release the worker**; after approval the same process goes on. `request-approval` **releases the worker** while a person approves, and after approval the task is queued again and resumed when it is claimed. The behaviour of this section has not changed.

### 3.10 Exchange for plaintext `POST /v1/credentials/resolve` (authentication: scoped token)

No request body. Response `data`: `{"label": "git:read", "value": "<plaintext value>"}`. Every exchange is audited. After the task has left the worker the answer is 401.

There are three kinds of labels. An ordinary label (such as `git:read`) refers to one entry in the credential store of the tenant. A **repository secret** uses the reserved form `repo:<repository id>:<secret name>`, and an **environment secret** uses the reserved form `env:<environment id>:<secret name>`. Both are managed by the control plane per repository: the repository access page shows only the name and the update time, and a value cannot be read back after it has been written. When it schedules a `ci.actions` job, the control plane lists every secret referenced by the expressions of the job (`secrets.<secret name>`) in the `credentials_scope` of the task. A secret that exists in the repository is listed with the label of the repository secret. When the job declares an environment (`jobs.<id>.environment`), the protection rules of the environment (required reviewers, wait timers, deployment branches and tags) have all passed, and this run does not need manual approval, a secret of the same name in the environment is also listed, with the label of the environment secret. Grants are issued as usual when the task is claimed; exchanging for the plaintext value, revocation and auditing are the same as for ordinary labels.

When a repository secret and an environment secret have the same name, the environment secret wins: before the job starts, the Runner exchanges the repository secrets first and the environment secrets after them, no matter which comes first in the credential scope. The label of an environment secret is granted only to such a job (the control plane checks when it issues the grant: the task must have been scheduled by build orchestration for a job that "declares this environment and has passed the protection rules"; otherwise no grant is given). Jobs that are waiting for a review, and runs triggered by a pull request from a fork (after approval), do not get environment secrets. Secrets go only into expression evaluation; in logs and results they are always written as `***`.

### 3.11 Fetch the model key `POST /v1/runners/tasks/{task_id}/llm-key` (worker token + fencing header)

Meaningful only when `payload.llm.required` of the task is true. Response `data`: `{"key": "<LiteLLM virtual key>", "key_id": "<sha256>"}`. The plaintext key appears only here once; it does not enter the task payload or the audit. When the task is over budget → 403 `budget_exceeded` (no key can be obtained from then on). When the control plane has no model gateway configured → 503 `llm_not_configured`.

### 3.12 Renew `POST /v1/runners/renew` (authentication: worker token, which must still be valid)

No request body. A `worker_token` that is **not yet expired and not revoked** is exchanged for a new one (again 24 hours); no ticket is needed. Response `data` has the same shape as `register` (without `heartbeat_interval_sec`):

```json
{"worker_id": "uuid", "tenant_id": "uuid", "worker_token": "<新令牌，只在此处出现一次>", "expires_at": "…", "renew_before_sec": 21600}
```

Rules:

- When to renew: when the remaining validity is less than `renew_before_sec` (present in the registration and the renewal response). The Runner can simply check on the beat of its heartbeat.
- After a renewal: the old token that was presented stays alive for another 10 minutes only (when the response is lost on the way, the Runner can still use it to renew once more), and the other tokens of this worker that are still valid are revoked at once. When the Runner receives the new token it must **save it and replace the old one at once**: write it to the keystore (§5, rule 4; a Runner that runs inside the host application hands it to the host application through the identity channel for safekeeping, §3.24), not to a file.
- The upper bound of the renewal chain is configured on the control plane (`worker_token_max_lineage_days`, 30 days by default, 0 = no upper bound), counted from the last registration with a ticket. When the bound is exceeded the answer is 401 `auth_token_lineage_expired`: the only way forward is to register again with a ticket (registering again starts a new chain). A shorter bound is safer and costs more operations (a ticket has to be issued by a person); the deployer chooses.
- An expired token (`auth_token_expired`) or a revoked one (`auth_token_revoked`) cannot be renewed: there is no grace period of the "expired but still renewable" kind.
- Audit: the worker chain records `worker.token_renewed` (only the jti and the expiry time, without the token).

### 3.13 Actions job `payload.type = "ci.actions"` (added on 12-03; the expression engine was connected on the same day)

The control plane is that half of the Actions server (ADR-005): it compiles the workflow into a job DAG. **Each job is one task**, and the worker runs the steps. To claim this kind of task, `task_types` at registration has to contain `ci.actions` (the Runner registers it by default). These tasks always have `isolation_requirement = strong` and `max_attempts = 1`. `credentials_scope` lists only the repository secrets this job uses (for the label form see §3.10); a job that uses no secrets has `[]`.

The step loop of the Runner follows `StepsRunner.cs` of actions/runner. For each step it first evaluates the step `env`, then `if`, then runs the step, then processes the file commands this step has written (`GITHUB_ENV` / `GITHUB_OUTPUT` / `GITHUB_PATH` / `GITHUB_STEP_SUMMARY`), and evaluates `continue-on-error` **only after a failure**. A failed step does not interrupt the loop: the `if` of every later step is evaluated as usual, and a step without a status function (including one without `if`) is recorded as `skipped`. The same applies after a cancellation has been requested for the job (see rule 9 under "Execution rules" below).

`task.payload` in the claim response:

```json
{
  "type": "ci.actions",
  "job": {
    "id": "test",
    "name": "test (ubuntu-latest)",
    "needs": ["build"],
    "runs_on": ["linux"],
    "env": {"VER": "${{ inputs.ver }}"},
    "defaults": {"run": {"shell": "bash", "working-directory": "."}},
    "timeout_sec": 21600,
    "continue_on_error": false,
    "source": {"available": true, "repository": "ohpcd/demo", "ref": "refs/heads/main", "sha": "…"},
    "outputs": {"ver": "${{ steps.unit.outputs.ver }}"},
    "steps": [
      {"uses": "actions/checkout@v4", "id": "checkout"},
      {"name": "unit", "run": "echo \"ver=1.2.3\" >> \"$GITHUB_OUTPUT\"", "id": "unit", "env": {"FLAGS": "-q"},
       "if": "github.event_name == 'push'", "continue-on-error": "${{ fromJSON(env.RETRY) }}", "timeout-minutes": 1.5},
      {"run": "echo failed", "if": "failure()"}
    ],
    "matrix": {"os": "ubuntu-latest"},
    "context": {
      "github": {"run_id": "uuid", "run_number": 3, "run_attempt": 1, "repository": "ohpcd/demo",
                 "ref": "refs/heads/main", "sha": "…", "event_name": "push", "workflow": "ci",
                 "job": "test", "actor": "octocat", "event": {"after": "…"}},
      "needs": {"build": {"result": "success", "outputs": {"ver": "1.2.3"}}},
      "vars": {"APP_NAME": "shop", "DEPLOY_MODE": ""}, "inputs": {},
      "strategy": {"fail-fast": true, "job-index": 0, "job-total": 2}
    },
    "actions_base_url": "https://github.com",
    "artifact": {"path": ".ohpcd-ci/job-result.json"}
  },
  "acceptance": {"artifact": {"required": true},
                 "assertions": [{"path": "conclusion", "op": "exists"}, {"path": "steps", "op": "exists"}]}
}
```

| Field | Meaning |
|---|---|
| `id` / `name` | Job id (the key under `jobs` in the workflow) / display name (with the combination suffix after the matrix is expanded) |
| `needs` | Ids of the jobs it depends on |
| `runs_on` | Capability requirements (= `capabilities_required` of the task; `ubuntu-*` → `linux`, `macos-*` → `macos`, `windows-*` → `windows`) |
| `env` | Job-level env (the workflow level is already merged in). Values are always strings and can contain `${{ … }}` |
| `defaults` | `defaults.run` (workflow level and job level merged by key): `shell` / `working-directory`; can contain `${{ … }}` |
| `timeout_sec` | Timeout of the job, in **seconds** (`jobs.<id>.timeout-minutes` × 60; 21600 by default; the control plane accepts constants only) |
| `continue_on_error` | Job-level switch (boolean) |
| `outputs` | The outputs the job declares: key → text as written (the value is often `${{ steps.<id>.outputs.<key> }}`); evaluated by the Runner after all steps have run |
| `steps[]` | Steps; the key names are the same as in Actions, see the table below |
| `matrix` | Values of this row (after the matrix is expanded); it is the `matrix` context on the Runner side. The compile-time validation of the control plane uses the values after `${{ matrix.<axis> }}` has been replaced by constants |
| `context` | A context snapshot with the same shape as GitHub, **fixed by the control plane at the moment of scheduling**: `github` (identity of the run and the repository, `event`), `needs` (only the jobs it depends on: `result` + `outputs`), `vars` / `inputs`, `strategy` (see below) |
| `source` | Source description, used by the built-in `actions/checkout` (see "uses steps" below): `available` (boolean), `repository` (`owner/name`), `ref` (the version to check out), `sha` (commit). When the whole key is absent, or `available` is not `true`, the control plane has not provided source: the `actions/checkout` step fails and states the reason, and the other steps are not affected |
| `actions_base_url` | The site from which remote actions (`uses: <owner>/<repo>@<version>`) are downloaded: `https://host[/prefix]`, without query string, fragment or user name. Optional, `https://github.com` by default. When it is written but not valid, it counts as an error (the preflight does not pass) |
| `container` | Job container (`jobs.<id>.container`): an image name string, or an object with `image` (the other keys of the object, `credentials`, `env`, `ports`, `volumes` and `options`, are not read by this version of the Runner). Optional; not written = the job runs directly on the worker. For how it is executed see "Job container and service containers" below |
| `services` | Service containers (`jobs.<id>.services`): service name → object with `image`. An `image` that is the empty string = this service is not started (the way to write a conditional service). Optional |
| `environment` | The environment the job declares (`jobs.<id>.environment`): an environment name string, or an object with `name` (required) and `url` (optional). Optional; not written = this job is not linked to an environment. See "Job environment" below |
| `secret_aliases` | Secret aliases (present only on jobs expanded from a job-level `uses`): secret name → `{"secret": <repository secret name>}` or `{"value": <fixed value>}`, one of the two. Optional; see "Secret aliases and the job id in the called workflow" below |
| `called_job_id` | The job id of the job above inside the workflow that calls it; `github.job` takes this value. Optional (again only on expanded jobs); not written = `github.job` is `id` |
| `position` | Position of the job in the run (in the order of the workflow file, with the jobs it depends on first). Optional; used only by the control plane to sort tasks when they are claimed. Tasks created at the same time are claimed in this order; the Runner does not read it |
| `artifact.path` | Relative path of the result file in the working directory (`.ohpcd-ci/job-result.json` by default) |

`context.github` keys: `event_name` `event` `sha` `ref` `ref_name` `ref_type` `repository` `repository_owner` `workflow` `workflow_ref` `workflow_sha` `run_id` `run_number` `run_attempt` `actor` `triggering_actor` `head_ref` `base_ref` `job` (= the job id, not the display name; the Runner does not read `job` here and determines it itself, see "Secret aliases and the job id in the called workflow" below). `actor` / `triggering_actor` are user name strings. At run time the Runner adds `action`, `event_path`, `workspace`, `env` and `path`, and `token` is always null. The sub-steps of a composite action also have `action_path`, `action_status`, `action_repository` and `action_ref` (see "uses steps" below). The keys related to the hosting provider (`api_url` / `server_url` / `graphql_url` / `ref_protected` / `repository_id` / `repository_owner_id` / `actor_id`) are present only when the ingress layer carried them in the event; nothing is made up.

`context.strategy`: for a matrix job it is `fail-fast` (`true` when not written), `job-index` (starting from 0) and `job-total`, plus `max-parallel` when `max-parallel` was written; for a job that is not a matrix job it is `{}`.

`context.vars` (carries the repository variables from 12-08 on): all variables of the repository (keys are always upper case; modelled on the configuration variables of GitHub, plain text and not secret) + the variables of the environment the job references (when names are the same, the environment variable wins) + the names the job references but that are not set (the value is the empty string. As on GitHub, a variable that is not set reads as the empty string and not as null). When there are none at all it is `{}`. It is a snapshot taken at the moment of scheduling: variables changed afterwards do not affect tasks that have already been dispatched. Apart from `vars` nothing else changes: expressions that reference it (`${{ vars.APP_NAME }}`, `${{ vars['APP_NAME'] }}`) are evaluated by the rules in "Expressions" of §3.13, and names are not case-sensitive.

**Job container and service containers**. GitHub's rule: a job that uses a job container or service containers must run on a Linux Runner, and a self-hosted Runner must be a Linux machine with Docker installed. The Runner recognises `job.container` / `job.services`, but **this version cannot yet run a job in a container**. When a job needs a container runtime (the job container has an image, or at least one service container has an image), the Runner looks for `docker` and then `podman` on the host, and in both cases the job fails in the Set up job step. No step runs, the result file has `conclusion: failure` and `steps: []`, and `preflight_failed` is reported:

- Not found: `error` is `unsupported: job.container、job.services（redis）（作业容器与服务容器需要 Docker，这台工位上没有找到 docker 或 podman；GitHub Actions 的规则相同：自托管 Runner 必须是装有 Docker 的 Linux 机器）`.
- Found: `error` states that this worker has a container runtime, but this version of the Runner cannot yet run a job in a container.

In other words, such a job is not dispatched to the worker and run there as if it had "no container written". The position lists only the ones that are used (when there are service containers only, there is no `job.container`), and services are sorted by name. The text contains only key names and service names, without image names (an image can be computed from a secret). When `job.container` is written as an object without `image` (or `image` is the empty string), that is an error and the preflight does not pass in the same way; an empty `image` of a service container is not one.

**Job environment**. On GitHub a job can declare an environment (`jobs.<job>.environment`). The protection rules of the environment (required reviewers, wait timers, deployment branches and tags), its secrets and its variables are handled by the control plane, and the job is dispatched to a worker only after all the rules have passed. On the Runner side there are only two things: the environment name is written to `environment` in the result file; `url` is evaluated after all steps have ended (with the same contexts as the `outputs` of the job, see "Expressions" above; a failed evaluation counts as a job failure, in Complete job; it is not evaluated when the job times out), and the result is written to `environment_url`. Expressions can be written in the environment name; the contexts that can be used are `github`, `needs`, `strategy`, `matrix`, `vars` and `inputs` (the control plane has usually evaluated them before dispatching the task). An empty environment name is an error, and the preflight does not pass.

**Secret aliases and the job id in the called workflow**. The control plane expands a job-level `uses` (a job that calls another workflow) into ordinary jobs for dispatch, and writes `id` as "caller / job in the called workflow" (for example `deploy/build`). The secret names and job ids written in the called workflow have to match GitHub as written, so these two keys exist only on expanded jobs:

- `secret_aliases`: what `secrets.<name>` in the called workflow evaluates to. `{"secret": <name>}` takes the one with this name among the repository secrets the job has received (names are not case-sensitive). `{"value": <value>}` is a fixed value that is not secret (the caller passes a literal, or an expression that contains no secret). Before the job starts, the Runner rewrites the `secrets` context accordingly: when a repository secret that an alias points to has not been given to this job, the value is the empty string (as on GitHub: a secret that is not passed is empty), even when the repository happens to have a secret with the same name. Fixed values are not registered for masking. The name an alias points to is looked up only among the repository secrets the task has received, so it cannot pick up the value that another alias has just been exchanged for. Each job has at most 100 aliases. A secret name has at most 64 characters and may consist of letters, digits and underscores only, and may not start with a digit. A fixed value has at most 4096 characters.
- `called_job_id`: `github.job` is this value, not `id` (at most 200 characters). `context.github.job` in the payload does not count. The Runner always determines it itself: without `called_job_id` it is `id`.

When these two keys are written wrongly (`secret_aliases` is not an object, a name is not valid, or an entry is not one of `{"secret"}` and `{"value"}`; `called_job_id` is not a string or is too long), that is a task-level failure, the same as a mistake in `job.id` or `job.steps` (`/fail` of §3.8; no result file is written), and the error points to the position (for example `job.secret_aliases.a 必须是 {secret: 名字} 或 {value: 值}`).

Keys of `steps[]`:

| Key | Value | Default |
|---|---|---|
| `run` | The script text; can contain `${{ … }}` (one of the two with `uses`) | — |
| `name` | Step name; can contain `${{ … }}` | `Run <first line of the script>` (as in Actions); for a `uses` step it is `Run <the uses value>` (for example `Run actions/checkout@v4`) |
| `id` | Step id | — |
| `uses` | Action: `actions/checkout@<version>`, `./<path>`, `$/<path>` or `<owner>/<repo>[/path]@<version>`; see "uses steps" below. Can contain `${{ … }}` (evaluated when the step runs) | — |
| `with` | Inputs of the action: key → string; values can contain `${{ … }}`. May be written only on a step that has `uses` | None |
| `shell` | The `shell` value (see below); can contain `${{ … }}`. When not given, `defaults.run.shell` is used | Platform default: `bash` on Linux / macOS, `pwsh` on Windows |
| `env` | Step-level env, layered on top of the job level; values can contain `${{ … }}` | `{}` |
| `working-directory` | Relative path inside the working directory (it may not leave it and may not use backslashes; `.` is the task working directory); can contain `${{ … }}`. A directory that does not exist is created first | `defaults.run.working-directory`; when that is not given either, the task working directory |
| `if` | `true` / `false`, or a string: an expression (`github.event_name == 'push'`; `${{ }}` can be left out) or a whole `${{ … }}` | `true` |
| `continue-on-error` | `true` / `false`, or an expression string | `false` |
| `timeout-minutes` | A number in **minutes** (it can be a decimal: `0.5` = 30 seconds), or an expression string (the result of the evaluation has to be positive) | Limited by the job timeout only |

**Numbers in positions start from 1**: the compile errors of the control plane (`jobs.build.steps[1].timeout-minutes 必须是正数`), the positions in errors reported by the Runner (`unsupported: steps[1].uses`) and `steps[].number` in the result file are the same number. `steps[1]` is the first step, the same as the step number on the GitHub page.

**Expressions**. The places where an expression can be written, and the contexts visible there (the same as "Context availability" in the GitHub documentation):

| Position | Contexts available |
|---|---|
| `job.env.<key>` | `github` `needs` `strategy` `matrix` `vars` `inputs` `secrets` |
| `job.defaults.run.shell` / `.working-directory` | All of the row above + `env` (at this time only the job-level env) |
| `job.outputs.<key>`; `continue-on-error`, `name`, `run`, `shell`, `working-directory`, `env`, `timeout-minutes` and `with.<key>` of a step | All of the row above + `job` `runner` `steps` |
| `if` and `uses` of a step | All of the row above without `secrets` (secrets cannot enter a condition directly, nor be concatenated into the reference of an action); `if` also has the status functions `success()`, `failure()`, `cancelled()` and `always()` |
| `runs.env.<key>` of a composite action | The context of the step that calls it (the same as `env` of a step: at this time the `env` of this step has already been evaluated) |
| Any place of a sub-step of a composite action (`if`, `run`, `uses`, `with`, `env`, and so on) | The same as a step in a job, with three differences: `inputs` is the inputs of **this action**; `steps` contains only the sub-steps of this action; `github` has the additional `action_path`, `action_status`, `action_repository` and `action_ref`. The status functions in the `if` of a sub-step look at the result of this action itself |
| `outputs.<key>.value` of a composite action | Evaluated after all sub-steps have ended; the context is the same as for sub-steps; there are no status functions |
| `job.environment` (environment name) | `github` `needs` `strategy` `matrix` `vars` `inputs` |
| `job.environment.url` | All of what `outputs` of a job has (`github` `needs` `strategy` `matrix` `vars` `inputs` `env` `job` `runner` `steps`); there are no status functions, `secrets` cannot be referenced, and `hashFiles()` cannot be used |

- The syntax and the functions are the ones the control plane validates at compile time (corpus `protocol/expr-cases.json`; the control plane and the Runner are checked against each other on the same file): literals; reading a context value (dot access, index access, dynamic index `a[b.c]`, object filter `a.*` and `a[*]`); comparison and logical operators (`==` `!=` `<` `<=` `>` `>=` `&&` `||` `!`); the functions `contains`, `startsWith`, `endsWith`, `format`, `join`, `toJSON`, `fromJSON` and `case`; the status functions in `if`; and `hashFiles()` on the Runner (see below). There is no arithmetic in expressions: `1 + 2` is a syntax error. The number of arguments of a function is checked when the expression is parsed; too few or too many is an error. The results of `format`, `join` and `toJSON`, and the string that `${{ … }}` evaluates to inside a piece of text, are at most 1 MiB (1048576 bytes; a limit set by us, against nested growth, where the result of an outer function is many times longer than that of the inner one). Above that the evaluation fails. In addition, each evaluation has two further total limits: at most 1000 function calls, and at most 4 MiB (4194304 bytes) in total for the strings returned by function calls (this includes `join` and `case`, which return an argument as it is) together with the whole text that a piece of text with several expressions renders to (a limit set by us, against joining many operations that each stay within the limit). One evaluation is the outermost evaluation of one `${{ … }}`; the nested calls inside it and the expressions inside the mixed text share this budget. What is not evaluated does not count (the side that `&&` / `||` skips, a value that `case` does not choose), and neither do values read from the context or literals. Above the limits the evaluation fails as well. The control plane and the Runner read the values and count in the same way.
- How to write them: a string is enclosed in single quotes, and two single quotes in a row inside a string stand for one quote (`'it''s'` is `it's`); a backslash is an ordinary character and there is no escaping (`'a\nb'` is 4 characters); a double-quoted string is equivalent to a single-quoted one (our extension). Context names, function names and property names are all case-insensitive (`GitHub.event_name` and `tojson()` both work). The exception is the first level of keys of `env`, which is case-sensitive on Linux / macOS workers (and not on Windows workers). A property that cannot be read, or an index that is not valid or out of range, is null and not an error (as a string it is the empty string): `a.x.y`, `arr[5]` and `arr[-1]` all give null. `toJSON` outputs multi-line JSON indented with 2 spaces. When a piece of text contains exactly one `${{ … }}`, the type of the expression is kept: when the result is an array or an object and a string is required here (the values of `env`, `run`, `with` and so on), the evaluation fails and this step fails. When it is mixed with other text, an array is output as `Array` and an object as `Object`.
- Not writing `if` is the same as `success()`: after a step has failed, all later steps are `skipped` by default; only those where `if: failure()` / `always()` is true run. The same applies after a cancellation has been requested for the job: steps without `if` and steps with `if: failure()` (when no step has failed) are skipped, and steps with `if: always()` / `cancelled()` run as usual (see rule 9 under "Execution rules" below).
- The `job` context has only `status` (`success`; `failure` after a step has failed outright; `cancelled` after a cancellation has been requested for the job, and later failed wrap-up steps do not change it back to `failure`). The `runner` context: `name`, `os`, `arch`, `temp` and `environment`. The `steps` context contains only steps that have an `id` and have already run: `steps.<id>.outputs.<key>` / `.outcome` / `.conclusion` (the same two fields as in the result file). The `matrix` context = `job.matrix`.
- The `env` context holds the variables set by the workflow, the job and the step, plus the variables written through `GITHUB_ENV`; it differs from step to step. It does not include the base environment of the backend or the layer of "Default environment variables" below. The `env` of a step is visible to the `if` / `run` of that step, but it is not yet visible while the step `env` itself is being evaluated. The sub-steps of a composite action and JavaScript actions also get the `runs.env` of that action.
- The `secrets` context holds the repository secrets this job has received. `secrets.<secret name>` gives the value of the secret (a string); a secret the job has not received gives the empty string and no error. References are not case-sensitive, as on GitHub: `secrets.token` and `secrets.TOKEN` are the same secret (secret names in the repository are always stored in upper case, and the names in the labels that the control plane lists in the credential scope are upper case as well); index access (`secrets['token']`) is not case-sensitive either; `contains(secrets, 'token')` is false. When the first argument of `contains` is an object the result is always false (as on GitHub); to test whether a secret exists, use `secrets.<secret name> != ''`. Secrets go only into expression evaluation. They do not enter environment variables and are not written to any file. To use one, assign the value to a variable (`env: { TOKEN: ${{ secrets.TOKEN }} }`). The positions where `secrets` can be written are in the table above (a reference to `secrets` in the `if` of a step is found in the preflight, and no step runs). Inside a composite action it is not visible either; to pass one in, the step that calls the action has to pass it through `with`. In the job log, the output tails in the result file, the job summary and the display name of a step (when `name` references a secret, it is masked after evaluation), secret values are always written as `***` (masking is done on the worker; the plaintext exists only in the memory of the worker process at some point).
- `hashFiles(<pattern>, …)` is computed on the Runner: it finds files by pattern in the working directory of the task, computes the SHA-256 of the content of each file, and then computes these 32-byte digests in order into an outer SHA-256. The result is the 64-digit hexadecimal text of the outer digest. When no file matches, the result is the empty string.
  - Where it can be used: `if`, `env`, `with`, `run`, `name`, `working-directory`, `continue-on-error`, `timeout-minutes` and `shell` of a step, and the same places inside a composite action, together with `runs.env` and `outputs` of the composite action. Where it cannot be used: `env` of the job, `defaults.run`, `outputs` of the job and `uses` of a step. When it is written there, the preflight finds it and no step runs (it is an error, not "unsupported").
  - Patterns are relative to the working directory: `*` matches any run of characters within one segment (not `/`), `?` is one character, `[abc]`, `[a-z]` and `[!abc]` are one character, `{a,b}` is any one of several forms, and a leading `./` can be left out. When `**` occupies a segment on its own (`src/**`, `**/*.json`) it matches zero or more levels of directories; when it is written in the same segment with other characters (`a**.txt`) it is only an ordinary `*`. Only regular files are computed. A pattern that leaves the working directory (`../`, an absolute path) matches no file.
  - Symbolic links are not followed by default. When the first argument is `--follow-symbolic-links` (not case-sensitive) they are followed, but the target has to be inside the task directory. Files are always opened starting from the task directory, and a file outside the task directory cannot be read (the working directory has to be inside the task directory). No directory named `.git` is entered, and neither is `.ohpcd-ci`, the Runner's own directory under the task directory.
  - The matched files are sorted by the byte order of their relative paths, so the result is deterministic. The whole computation is limited to 120 seconds; a timeout or a file that cannot be read is an evaluation error (handled according to the field, the same as "Order of evaluation and error handling" above: `name` uses the text as written, `timeout-minutes` does not take effect, and the others fail this step).

Order of evaluation and error handling:

1. Job start: `job.env` (evaluated one by one in key order) → `defaults.run.shell` / `working-directory` → write the `GITHUB_EVENT_PATH` file. On an error (a failed evaluation, a `working-directory` that leaves the boundary after evaluation, a `shell` that is `cmd` or a custom shell without `{0}`): no step runs, `conclusion: failure` and `steps: []`, `error` points to the position, and `preflight_failed` is reported.
2. Each step: step `env` → `if` (false → `skipped`) → `name` (a failed evaluation is not fatal; the text as written is used) → `timeout-minutes` (a failed evaluation only records `notes` and sets no step timeout) → `shell` / `working-directory` / `run` (a failed evaluation, or a `working-directory` / `shell` that is not valid after evaluation = this step fails) → process → file commands → `continue-on-error` is evaluated only after a failure. For a `uses` step, the "`shell` / `working-directory` / `run`" in the middle is replaced by evaluating `uses` and `with`; there is no `shell`.
3. After all steps: `job.outputs`. When the evaluation of a key fails: the job conclusion becomes `failure` (when it was already a failure it stays so), and `error` names the key.

A failed evaluation of `if` or of the step `env` also fails this step, but it is **not affected by `continue-on-error`** (as in actions/runner: these two evaluations come before `continue-on-error`, and the latter is not evaluated at all).

**Result file** (written by the Runner to `job.artifact.path` and then uploaded through §3.6):

```json
{
  "conclusion": "failure",
  "steps": [
    {"number": 1, "name": "unit", "id": "unit", "outcome": "success", "conclusion": "success",
     "started_at": "2026-12-03T04:00:00.000Z", "completed_at": "2026-12-03T04:00:01.834Z",
     "exit_code": 0, "duration_ms": 1834, "stdout_tail": "…", "stderr_tail": ""},
    {"number": 2, "name": "lint", "outcome": "skipped", "conclusion": "skipped",
     "started_at": null, "completed_at": null, "exit_code": null},
    {"number": 3, "name": "Run make install", "outcome": "failure", "conclusion": "failure",
     "started_at": "2026-12-03T04:00:01.900Z", "completed_at": "2026-12-03T04:00:02.317Z",
     "exit_code": 2, "duration_ms": 417, "stdout_tail": "…", "stderr_tail": "…"},
    {"number": 4, "name": "report", "outcome": "skipped", "conclusion": "skipped",
     "started_at": null, "completed_at": null, "exit_code": null}
  ],
  "annotations": [
    {"annotation_level": "failure", "message": "missing semicolon", "path": "src/app.js", "start_line": 12, "end_line": 12,
     "start_column": 5, "end_column": 5, "title": "semi", "step": 3, "source": "matcher", "code": "semi"},
    {"annotation_level": "warning", "message": "deprecated API", "path": "src/app.js", "start_line": 40, "step": 3, "source": "command"}
  ],
  "outputs": {},
  "summary": "## unit\n1834 ms\n",
  "error": "步骤 3（Run make install）以退出码 2 失败"
}
```

- `conclusion`: the job conclusion, `success | failure | cancelled | timed_out`. The control plane reads only this field; when it is not in the set, `result_summary.success` is used as a fallback.
- `steps[]`: in order of execution. `outcome` is the result of the step itself (before `continue-on-error`), and `conclusion` is the conclusion after it; the values of both are `success | failure | skipped | cancelled`. When a step fails and `continue-on-error` is true: `outcome: failure` and `conclusion: success`. `number` starts from 1; `started_at` / `completed_at` are ISO8601 UTC; `exit_code` is the exit code of the process (`null` when no process was started or it was killed; for `uses` steps: for a JavaScript action it is the exit code of the node process, for a composite action it is the exit code of the one among the failed sub-steps that started a process, and for the built-in `actions/checkout` it is always `null`); `duration_ms` is how long the process ran (for `uses` steps, the time from the start to the end of this step); `stdout_tail` / `stderr_tail` are the tails of the output, at most 1 KiB each (the complete output of each step is in the job log, see §3.14); `error` appears only when this step has something to say (`timed_out`, `cancelled`, `被信号 SIGTERM 终止`, `找不到 shell 可执行文件：…`, `工作目录建不出（…）`, the reason of a failed evaluation, a format error in a file command); `notes` holds notices that do not affect the conclusion (a `timeout-minutes` that did not take effect, an ignored `GITHUB_ENV` assignment, and so on), at most 4. A step whose `if` is false is recorded as `skipped` (without start and end times). Steps that were not reached after the job timed out are not written (a job for which cancellation was requested goes through all the later steps; see rule 9 under "Execution rules").
- `outputs`: the values of the outputs the job declares (strings). The control plane keeps only the keys that were declared and passes them to `context.needs` of the jobs downstream.
- `summary`: the job summary, made by joining the `GITHUB_STEP_SUMMARY` of each step in step order (Markdown). When no step wrote one, this key is absent.
- `annotations`: the annotations of this job, in the order they appeared (see "Annotations" below). When there are none, this key is absent. `annotations_dropped`: the number of entries not recorded because of the limit (50 per job) or the budget of the result file. When it is 0 this key is absent.
- `error`: job-level description (a string or `null`): which step failed and why, the limit of a timeout, an unsupported form.
- `environment` / `environment_url`: present only when the job declares an environment (`job.environment`). `environment` is the environment name (at most 255 characters). `environment_url` is the deployment address evaluated when the job ends (present only when `url` was written and did not evaluate to the empty string; at most 2048 characters). When a secret value appears in it, it is written as `***`.
- Size: the whole file is at most 56 KiB (the control plane keeps only results up to 64 KiB; above that only the conclusion is left). When that is exceeded, all `stdout_tail` are dropped first, then all `stderr_tail`, then `summary` and `notes`, then the text of the annotations is cut to 512 characters and annotations are dropped from the last one backwards (the number dropped is recorded in `annotations_dropped`); only when that is still not enough are the values of `outputs` cut to 512 characters. Step conclusions and exit codes are always kept.

**Reporting**: `result_summary` of `POST …/result` (§3.7) is always

```json
{"success": false, "conclusion": "failure", "result": <结果文件的内容原样>}
```

The root of the acceptance assertions is `result_summary.result`, so the content of the result file has to be put into `result` **as it is**. During execution, progress is reported through §3.5: each step reports `running` when it starts and `done` / `failure` / `cancelled` / `skipped` when it ends (with `step`, `steps_total`, `step_name` and `duration_ms`; a step that is skipped after a failure or after a cancellation also reports `skipped`). When the preflight does not pass, or job initialisation (item 1 of the order of evaluation above) fails, one `preflight_failed` is reported (with `job` and `error`).

The complete output of each step of the job is not here: it is written separately as the job log and uploaded through §3.14. The sub-steps of a composite action do not have a step number of their own; their result shows only in the step that calls the action.

**Preflight** (no step runs at all): after parsing the payload, the Runner checks it as a whole first. When there is a problem it executes no step; `conclusion` is `failure`, `error` states the reason and points to the position (several problems are joined with `；`), and the result file is written and reported as usual.

- Starting with `unsupported: `: forms that are valid on GitHub and are not executed at this stage: `uses: docker://<image>`; `uses: actions/checkout@…` with an unsupported input (when the value is a literal, such as `fetch-depth: 0`); `shell: cmd`.
- The rest are errors: a syntax error in an expression (a `${{` without a matching `}}`, `${{ }}` mixed with other text in `if`, arithmetic such as `1 + 2`, and so on); an unknown function (including a misspelled function name); a wrong number of arguments of a function; a reference to a context that is not visible at this position (`env` or `steps` in the `env` of the job, `secrets` in `if` or `uses`, a misspelled root); a status function (`success()` and the like) written outside `if`; `hashFiles()` written where it cannot be used (`env` of the job, `defaults.run`, `outputs` of the job, `uses` of a step); a custom shell without `{0}`; a `working-directory` that leaves the boundary or uses a backslash; an environment variable name that is not valid, or that takes the `OHPCD_` prefix (reserved by the Runner); a `uses` value that is not valid (a remote action without `@version`, a path containing `..`, and so on); an input in the `with` of `actions/checkout` that it does not have; `job.actions_base_url` that is not `https://host[/prefix]`.
- Problems that are known only after an expression has been evaluated are not stopped here: they count as a failure of that step, or (when `defaults.run` evaluates to something not valid) as a failure of job initialisation. The same applies to problems of the action itself. When the directory of the action does not exist, `action.yml` is wrong, or the action is a Docker action, a local JavaScript action, or checkout with an unsupported input (when the value contains an expression), **that step** fails and the job goes on as usual.

**Default environment variables**. The process of every step carries the variables below, with the same names as on GitHub. The values come from `context` and from the Runner itself. **A key that is not in the context is not set**; nothing is made up:

| Variable | Value |
|---|---|
| `CI` | `true` (overrides `CI=1` of the base environment of the backend) |
| `GITHUB_ACTIONS` | `true` |
| `GITHUB_ACTION` | The `id` of this step. A script step without `id` is `__run`; when it appears again in the same job it is `__run_2`, `__run_3`, and so on |
| `GITHUB_ENV` / `GITHUB_OUTPUT` / `GITHUB_PATH` / `GITHUB_STEP_SUMMARY` | The four file command files of this step (see below), `.ohpcd-ci/file-commands/<set_env / set_output / add_path / step_summary>_<two-digit step number>` in the task working directory |
| `GITHUB_EVENT_PATH` | `.ohpcd-ci/event.json`, whose content is the JSON of `context.github.event`. Not set when the context has no `event` |
| `GITHUB_EVENT_NAME` / `GITHUB_JOB` / `GITHUB_REF` / `GITHUB_REF_NAME` / `GITHUB_REF_TYPE` / `GITHUB_SHA` / `GITHUB_REPOSITORY` / `GITHUB_REPOSITORY_OWNER` / `GITHUB_RUN_ID` / `GITHUB_RUN_NUMBER` / `GITHUB_RUN_ATTEMPT` / `GITHUB_WORKFLOW` / `GITHUB_WORKFLOW_REF` / `GITHUB_WORKFLOW_SHA` / `GITHUB_ACTOR` / `GITHUB_TRIGGERING_ACTOR` / `GITHUB_HEAD_REF` / `GITHUB_BASE_REF` | The `github.*` context of the same name (`GITHUB_JOB` is the job id) |
| `GITHUB_API_URL` / `GITHUB_SERVER_URL` / `GITHUB_GRAPHQL_URL` / `GITHUB_REF_PROTECTED` / `GITHUB_REPOSITORY_ID` / `GITHUB_REPOSITORY_OWNER_ID` / `GITHUB_ACTOR_ID` | `github.api_url` / `server_url` / `graphql_url` / `ref_protected` / `repository_id` / `repository_owner_id` / `actor_id`. Present only when integrated |
| `GITHUB_WORKSPACE` | The task working directory (the path inside the sandbox). After the built-in `actions/checkout` has written `path`, it is that subdirectory that was checked out |
| `RUNNER_OS` | `Linux` / `Windows` / `macOS` (a HarmonyOS worker reports `Linux`) |
| `RUNNER_ARCH` | `X64` / `ARM64` / `ARM` / `X86` |
| `RUNNER_NAME` | Worker name (the hostname at registration) |
| `RUNNER_ENVIRONMENT` | `self-hosted` |
| `RUNNER_TEMP` | `.ohpcd-ci/tmp` (the task working directory is a one-off empty directory anyway, so nothing else is cleaned) |

Present on GitHub but not set here: `RUNNER_DEBUG` (there is no debug mode) and `RUNNER_TOOL_CACHE` (there is no tool cache; the same applies to the `runner.tool_cache` / `runner.debug` contexts). These variables do not enter the `env` context. `GITHUB_ACTION_PATH` is set only inside an action. The processes of the sub-steps of a composite action and of JavaScript actions carry it; its value is the action directory (the path inside the sandbox), the same as `github.action_path`. It is not set elsewhere. `GITHUB_*` / `RUNNER_*` cannot be overridden: assignments to them in the `env` of any level of the workflow or in `GITHUB_ENV` are ignored (one line is recorded in the `notes` of that step). `CI` can be overridden.

**File commands**. Before each step starts, the Runner creates four empty files (UTF-8) and gives their paths to the four variables above. After the step has ended they are processed:

| File | Format | Effect |
|---|---|---|
| `GITHUB_ENV` | One `name=value` per line; or multiple lines as `name<<delimiter`, with the value starting on the next line, until a line that is exactly `delimiter`. Empty lines are skipped | From the **next step** on, the variables are in the environment and in the `env` context (the step that writes them does not see them itself). Assignments to `GITHUB_*` / `RUNNER_*` and to `NODE_OPTIONS` are ignored |
| `GITHUB_OUTPUT` | Same as above | `steps.<id>.outputs.<name>` (so this step needs an `id`). For the same name, what is written later overrides what was written earlier |
| `GITHUB_PATH` | One directory per line; empty lines are skipped | From the next step on, the directories are added at the front of `PATH`; a later one is further in front. A directory that is added again counts only once, and the last time counts |
| `GITHUB_STEP_SUMMARY` | Markdown | Appended to the job summary (`summary` in the result file). An empty file is skipped. A file above 1 MiB is not taken (one line is recorded in `notes`), and the job does not fail because of it |

The parsing rules follow `FileCommandManager` of actions/runner. A line in `GITHUB_ENV` / `GITHUB_OUTPUT` that has neither `=` nor the form `name<<delimiter`, or whose name is empty, is a format error and **fails this step**. The same applies when the delimiter of a multi-line value is not found. When the outputs of one step exceed 1 MiB in total, or the environment of the next step exceeds 1 MiB in total, that is also a failure (a limit set by us, to keep the result file or the process environment from being blown up). When one of the four files itself is above 1 MiB, the Runner does not read its content: the step that writes `GITHUB_ENV` or `GITHUB_PATH` fails (that file does not take effect); `GITHUB_OUTPUT` is handled as exceeding the total limit; the `GITHUB_STEP_SUMMARY` file is not included and a notice is left. A job collects at most 1000 directories in total through `GITHUB_PATH` (a directory already on record does not count again when written again): the file that would add a new directory beyond that does not take effect, and the step that writes it fails.

**Workflow commands** (added on 12-07). A line that stands alone in the output of the step process (stdout and stderr both count) and has the form `::command key=value,...::data` is processed by the Runner following `ActionCommandManager` of actions/runner. The command line itself does not enter the log. What the column "Left in the log" in the table below says is what the log (§3.14) contains. Lines that are not commands go into the log as they are. Rules for writing them:

- White space at the start of the line does not count. The command name is not case-sensitive. A command is a command only when it is in the table below (`::unrecognised name::` goes through the whole line as ordinary output).
- The old form `##[command key=value;...]data` is recognised as well (as `ActionCommand.TryParse` of actions/runner does). It counts wherever it appears **at any position** in a line; the text after the closing bracket is the data, and the properties are separated by semicolons. `%3B` and `%5D` in the data and in property values are also turned back into `;` and `]`. Only a line that cannot be parsed by the new form is tried with the old form.
- Properties are separated by commas, and each is `key=value`. Keys are not case-sensitive; an item whose key or value is missing does not count. `%0D`, `%0A`, `%3A`, `%2C` and `%25` in values are turned back into a carriage return, a line feed, a colon, a comma and a percent sign (upper case only; in the data only `%0D`, `%0A` and `%25` are turned back).
- By default the command line is not echoed (as on GitHub). After `::echo::on` it is echoed; `add-mask` and `debug` / `warning` / `error` / `notice` are never echoed.

| Command | Effect | Left in the log |
|---|---|---|
| `add-mask::<value>` | Registers the value with the masker of this job: from then on, in all output of this job, in the output tails in the result file and in the job-level outputs, this value is always written as `***` (the scope is the whole job, as on GitHub). When the value contains a line feed, the whole value and each line without leading and trailing white space are registered once each. A job registers at most 100 values and at most 64 KiB in total through this command (a limit set by us). At the limit, this entry is not registered; a `##[warning]` reminder is left in the log and an annotation is recorded. This step does not fail because of it. Repository secrets are not subject to this limit | None (`::add-mask::***` when echoing is on). When the value is empty: `##[warning]Can't add secret mask for empty string in ##[add-mask] command.`. At the limit: `##[warning]` with a sentence of explanation (the value was not registered and will not be blocked in later output) |
| `set-output name=<name>::<value>` | The output `<name>` of this step. Later steps read it through `steps.<id>.outputs.<name>`. It is merged with what is written through `GITHUB_OUTPUT`, and for the same name `GITHUB_OUTPUT` wins. The output this step writes through it is limited to 1 MiB in total (the same as `GITHUB_OUTPUT`), counted as "name + value", and to 10000 entries. Above that, command processing fails (see below) | The command line when echoing is on. Without `name`: this step fails |
| `save-state name=<name>::<value>` | Taken and not stored. The `pre` / `post` hooks are not executed, so stored state would be of no use | Same as above |
| `set-env name=<name>::<value>`, `add-path::<path>` | Disabled by default (as on GitHub since October 2020); this step fails. They take effect when `ACTIONS_ALLOW_UNSECURE_COMMANDS=true` is in the process environment of this step (written in the `env` of the job, for example): `set-env` enters the environment from the next step on (`NODE_OPTIONS` still may not be changed; a `##[error]` line is left in the log, and this step does not fail because of it), and `add-path` is added at the front of `PATH` from the next step on | The command line when echoing is on |
| `group::<title>`, `endgroup::` | Log grouping. The page folds the lines in between into one group (as on GitHub) | `##[group]<title>`, `##[endgroup]` |
| `debug::<text>` | Debug information. There is no debug mode, so it is never shown (as on GitHub when `ACTIONS_STEP_DEBUG` is not on) | None |
| `warning::`, `error::`, `notice::<text>` (with the properties `file`, `line`, `col`, `endLine`, `endColumn` and `title`) | One annotation, recorded in `annotations` of the result file (see "Annotations" below). The text is at most 4096 characters | `##[warning]<text>`, `##[error]<text>`, `##[notice]<text>` |
| `echo::on`, `echo::off` | Whether command lines are echoed from then on. The scope is the output of this one process | The command line is echoed when echoing is on |
| `stop-commands::<marker>` … `::<marker>::` | The lines in between are no longer processed as commands. All of them go into the log as ordinary output (also those that look like commands). The marker may not be empty, `pause-logging`, or a command name (none of this is case-sensitive); otherwise this step fails. When `ACTIONS_ALLOW_UNSECURE_STOPCOMMAND_TOKENS=true` is in the process environment, this is not checked. A marker longer than 6 characters is registered for masking (it does not use up an `add-mask` slot. A job registers at most 1000 markers and 64 KiB in total, a limit set by us. At the limit, this command does not take effect; a `##[warning]` reminder is left in the log and an annotation is recorded, and this step does not fail because of it) | Both lines go into the log as they are (the marker is `***` in the log). The command line that was not registered does not enter the log |
| `add-matcher::<file>`, `remove-matcher owner=<name>::` (or `remove-matcher::<file>`) | Problem matchers (as in actions/runner). `add-matcher` reads a JSON file in the working directory (`{"problemMatcher": [ … ]}`; it may carry a BOM) and registers the matchers in it on **this job**. They stay in effect for later steps. A newly registered one is placed in front (compared first), and an old matcher with the same name (not case-sensitive) is displaced. From then on every line of output of this job (lines not processed as commands) first has its terminal color codes removed and is then compared with the matchers one by one. When a line matches, it is replaced in the log by a notice line, and the original line is not written again. Rules for the definition: `owner` is required. `severity` can only be `error` / `warning` / `notice` (`error` when not written). There is at least one `pattern`, each of the form `{"regexp": …, "file": n, "line": n, "column": n, "severity": n, "code": n, "message": n, "fromPath": n, "loop": true}`. The numbers say which capture group is used (0 is the whole match). The same property can be set only once in a matcher, and at least one pattern sets `message`. When there are several `pattern` entries it is a multi-line match: a later one is compared only after the earlier ones have matched in order. When the last pattern does not match, the match in progress is broken off. `loop: true` can be written only on the last pattern. It means that the match in progress is kept after a hit, so that later lines can match again (one entry per hit). `remove-matcher` removes by owner, or reads a file and removes the owners listed in the file (only owners are recognised; the definitions are not validated) | A matched line: `##[error]` / `##[warning]` / `##[notice]` + the original line without color codes (the same shape as the lines written by the `warning` / `error` commands, which the page shows as notice lines as well). When the text is white space, or the level is not one of these three: the line goes through as ordinary output. When no file path is given, or when the owner and the file of `remove-matcher` are both given or both not given: only a `##[warning]` reminder is left, and this step does not count as failed |

When the processing of a command fails (the output written by `set-output` exceeds 1 MiB or 10000 entries in total; `set-output` / `save-state` / `set-env` without a name; the disabled `set-env` / `add-path` used; a value of `echo` that is not `on` / `off`; a marker of `stop-commands` that is not valid; the file of `add-matcher` cannot be read, because it is not in the working directory, does not exist, is a symbolic link or is too large; or the content is not valid JSON, the definition does not pass validation or the regular expression cannot be compiled; or the file cannot be read when `remove-matcher` removes by file), two lines are left in the log, `##[error]Unable to process command '<command line>' successfully.` and `##[error]<reason>`, and **this step fails**. That is so even when the exit code of the process is 0: the `error` of the step is that reason, and `exit_code` is recorded as usual. When the process itself also fails, `error` is still the reason the process failed, and the command error is recorded in the `notes` of this step. After an error the other commands are processed as usual. The sub-steps of a composite action and the processes of JavaScript actions are handled in the same way. The scope is the process: the `echo` switch and `stop-commands` apply only to the current process, while values registered by `add-mask` are shared by the whole job.

**Annotations** (`annotations` in the result file; actions/runner records all of these as issues). There are three sources, and all are attached to **the step where they appear** (`step` is the step number; sub-steps of a composite action are recorded on the step that calls the action):

- `source: "command"`: `::warning::` / `::error::` / `::notice::` in the output of a step (the new form and the old form `##[warning]…` both count; lines while `stop-commands` is in effect do not). `annotation_level` is `warning` / `failure` / `notice` (`error` is recorded as `failure`, the value of annotations in GitHub check results). `message` is the text (at most 4096 characters). `title` and `path` (the `file` property) are present only when given. Lines and columns are adjusted as `ValidateLinesAndColumns` of actions/runner does. When only `endLine` is given, `line` is taken as `endLine`. When only `endColumn` is given, `col` is taken as `endColumn`. When a column is given without `line`, or when a column is given although `line` and `endLine` differ (compared as the original text of the properties), the column and the end column are both removed. When `endLine` is smaller than `line`, both lines are removed. When `endColumn` is smaller than `col`, both columns are removed. Line and column numbers may be negative and may carry leading and trailing white space (as with `int.TryParse`); anything that is not a number does not count.
- `source: "matcher"`: a hit of a problem matcher (the one whose line is replaced by a notice line in the log; hits whose text is white space or whose level is not supported are not recorded). `start_line` / `start_column` accept only non-negative integers without sign and without white space; anything else is discarded. `code` has its leading and trailing white space removed. `path` is the file that matched. A relative path is first completed by the directory of `fromPath`. When the result is inside the working directory, it is written as a path relative to the working directory (with `/` as the separator). The rest are kept as they are (the absolute path on the worker side is not carried along).
- `source: "runner"`: errors and notices that the Runner itself writes to the log. These are the two lines of a failed command processing (`Unable to process command '…' successfully.` and the reason), an `add-mask` value that is empty, an `add-mask` value that was not registered because the limit was reached, a `stop-commands` marker that was not registered because the limit was reached, `add-matcher` without a file, wrong arguments of `remove-matcher`, `set-env` changing `NODE_OPTIONS`, and `The operation was canceled.` of the step that was terminated by the cancellation.

`message`, `path`, `title` and `code` go through the same masking as the log (repository secrets and values registered through `::add-mask::` are always `***`; values registered by later steps also block the annotations of earlier steps). At most 50 entries are recorded per job. The rest are dropped, and only their number is recorded in `annotations_dropped` (a limit set by us). Unlike GitHub: there, there is another kind of annotation attached to the job as a whole (job-level annotations, reported only when the server turns them on). There is none here. Everything recorded is on some step.

Differences from GitHub (all intentional): there is no debug mode (`debug` is never shown). The matcher file has to be in the working directory (GitHub also accepts any absolute path). One file is at most 256 KiB, and one job has at most 64 matchers at the same time. The regular expressions are Go's RE2 (no lookahead, lookbehind or backreferences; there is no backtracking, so there is also no step of "remove the matcher after a regular expression timeout"). `save-state` is not stored. A job registers at most 100 values and 64 KiB in total through `::add-mask::` (beyond the limit nothing more is registered, and a reminder line is left), and at most 1000 markers and 64 KiB in total through `::stop-commands::` (beyond the limit the command does not take effect, and a reminder line is left). The results of `format`, `join`, `toJSON` and string templates are at most 1 MiB. One evaluation makes at most 1000 function calls and produces at most 4 MiB of strings in total. A line above 64 KiB is no longer treated as a command (it is output as it is; a limit set by us, only so that output is not accumulated in memory; a line that arrives in pieces and exceeds the limit is not compared with the matchers either). Two more points to know when writing a workflow: the job log does not print the text of the script (GitHub prints the script line by line in the folded group of the step; this is not repeated here. The log header of the step contains only the step name and the `shell` value), so the value of an `::add-mask::` written directly in the script does not reach the log through the log header. The evaluated script is in the step file on the worker (see "The `shell` value" below), so a value that has to be masked should still come from `secrets` or from an environment variable. Output values of steps are not masked. They stay only in the memory of the worker for later steps to read. Only the job-level `outputs` are masked before they are written to the result file (the plaintext of a secret does not enter anything that is uploaded).

**The `shell` value**: the content of `run` is written to a script file (`.ohpcd-ci/steps/NN.<extension>`, where NN is the two-digit step number; the content of the file is the text of `run` after evaluation, with one line feed added at the end; the file is created with mode 0600 and is removed when the step ends). The script **path** is then handed to the shell. The script is not inlined into the command line, so that multi-line scripts, `$0` and the behaviour of error line numbers are the same as in Actions. The command lines follow `ScriptHandlerHelpers.cs` of actions/runner one by one. `{0}` is the path of the script inside the sandbox:

| Value of `shell:` | Actual command line |
|---|---|
| Not written (Linux / macOS worker) | `bash -e {0}`; when there is no bash on PATH → `sh -e {0}` |
| Not written (Windows worker) | Same as `pwsh`; when there is no pwsh on PATH → same as `powershell` |
| `bash` | `bash --noprofile --norc -e -o pipefail {0}` |
| `sh` | `sh -e {0}` |
| `pwsh` / `powershell` | `pwsh -ExecutionPolicy Unrestricted -command "[Console]::OutputEncoding=[Text.Encoding]::UTF8; . '{0}'"` (`powershell` the same) |
| `python` | `python {0}` |
| Custom (such as `bash -x {0}`) | Split by white space, with `{0}` replaced by the script path |
| `cmd` | Not supported at this stage (it needs the rules for assembling a native Windows command line) |

Not writing `shell` and writing `bash` explicitly differ in one `pipefail` only, as in Actions. One line is added before and after a PowerShell script (as `FixUpScriptContents` of actions/runner does): at the start `$ErrorActionPreference = 'stop'` (a cmdlet error stops the script), and at the end `$LASTEXITCODE` is used as the exit code of the process (only the failure of a native command counts as a failure).

Three places differ from actions/runner, all added for self-hosted machines (the system setup of the GitHub-hosted images avoids them in the first place). `-ExecutionPolicy Unrestricted` is process-level (the default execution policy of the machine would block a dot-sourced script). The console output encoding is set to UTF-8 (the default is the OEM code page, and on a Chinese system the error text of PowerShell itself decodes to garbage as UTF-8). The script file carries a BOM (Windows PowerShell reads a file without BOM as ANSI, and UTF-8 Chinese literals would be read wrongly).

Known difference: in Windows PowerShell 5.1, when a dot-sourced script ends with `exit N`, the exit code of the process is always 1 (`$LASTEXITCODE` itself is correct). In PowerShell 7 it is N. The runner of GitHub uses the same engine and the same dot-sourcing call for `powershell`, so it behaves the same. Use `pwsh` when the exit code has to be exact.

**uses steps** (added on 12-07). A `uses` step is run by the Runner and does not depend on the Node version of actions/checkout. The worker holds no repository access token, and there is no network in the sandbox, so **the source archive and the action archive are both downloaded by the Runner process on the host side** (at every isolation level) and handed to the job through the task directory. The sandbox itself is not relaxed.

| Form | Meaning |
|---|---|
| `actions/checkout@<version>` | The built-in checkout step: fetches the source archive of this task from the control plane through §3.15. Whatever version is written after `@` makes no difference (nothing is downloaded) |
| `./<path>` | Local action: `<path>/action.yml`, relative to the **task working directory** (also when nested in a remote composite action, as `ActionManager.cs` of actions/runner does) |
| `$/<path>` | Action in the same repository: in a workflow, relative to the working directory after checkout; in a composite action, relative to the root of its own repository |
| `<owner>/<repo>[/path]@<version>` | Remote action: downloaded from `job.actions_base_url`; see below |
| `docker://<image>` | Not supported (preflight `unsupported`) |

The values of `uses` and `with` can contain `${{ … }}`, evaluated when the step runs. The "Context availability" table of GitHub has no row for `steps.uses` (the documentation states that the `env` context cannot be used in `uses`). Writing an expression in `uses` is allowed here; it is an extension. The values of `with` and the expressions in `uses` are validated statically in the preflight (syntax, functions, contexts visible at this position; `uses` may not reference `secrets` and may not use `hashFiles()`). Whether the form that the expression in `uses` evaluates to is valid is judged only when the step runs. When either evaluation fails, or the evaluated `uses` form is not valid, this step fails.

**Log header**. When an action step starts, the Runner first writes a folded group to the job log, in the format of `Handler.cs` (`PrintActionDetails`) of actions/runner:

```
##[group]Run actions/checkout@v4
with:
  ref: main
env:
  FLAGS: ***
##[endgroup]
```

Under `with:` it lists the inputs the user wrote for this step (empty values are not listed); for inputs whose name looks like a secret (containing token / password / secret / key / credential) the value is written as `***`. Under `env:` it lists the `env` of this step itself, with all values `***` (there is no secret masking as in Actions here, so the values are not written to the log). A script sub-step inside a composite action has another log header: `##[group]Run <name>`, `shell: <shell and arguments as written>`, `env:`, `##[endgroup]` (as `ScriptHandler.cs` does; the script content is not printed again).

**Built-in `actions/checkout`**.

- The source comes only from the control plane. This step uses `job.source` to fetch a `tar.gz` through §3.15 and extracts it in the task directory. When `job.source` is absent, or `available` is not `true`: this step fails, and `error` is "The control plane did not provide source (payload.job.source does not give available: true): the built-in actions/checkout cannot obtain the repository".
- Inputs of `with` (the list is taken from the `action.yml` of actions/checkout@v4, 21 in total):
  - `repository`: can only be equal to `job.source.repository` (not case-sensitive; usually written as `${{ github.repository }}`). When another repository is written: `unsupported: steps[N].with.repository(…)`, and this step fails.
  - `ref`: the version to check out; `job.source.ref` by default.
  - `path`: the subdirectory inside the task directory to check out to. It has to be a relative path inside the task directory (it may not leave it, may not use backslashes and may not fall inside `.ohpcd-ci`). The default is the task directory itself. After it is written, `GITHUB_WORKSPACE` / `github.workspace` point to this subdirectory, and local actions are also looked up from here through `./`. The default working directory of later steps does not change (it is still the task working directory, as on GitHub, where `path` does not change the working directory).
  - `clean`: `true` by default. Before the checkout, what was in the destination is cleared (`.ohpcd-ci` is left alone). With `false` it is kept.
  - Some inputs accept only one value, and any other value fails this step (`unsupported: steps[N].with.<key>`): `fetch-depth` accepts only `1`. `fetch-tags`, `lfs`, `submodules` and `allow-unsafe-pr-checkout` accept only `false`. `sparse-checkout-cone-mode` accepts only `true`. `ssh-user` accepts only `git`. `persist-credentials` accepts only `false`. All of them may be left out.
  - Not supported; writing them fails this step (`unsupported: steps[N].with.<key>`): `filter`, `sparse-checkout`, `ssh-key`, `ssh-known-hosts`, `token`, `set-safe-directory` and `github-server-url`.
  - `show-progress` / `ssh-strict`: accepted, with no effect.
  - A key that is not in this list is an error: `steps[N].with.<键>：actions/checkout 没有这个输入`.

  When the value is a literal, this is judged in the preflight (the whole job does not run). When the value contains an expression, it is judged only when the step runs.
- Outputs: `steps.<id>.outputs.ref` (the version checked out) and `steps.<id>.outputs.commit` (= `job.source.sha`), with the same names as in its `action.yml`. There is also `steps.<id>.outputs.sha` with the same value.
- Log: `Syncing repository: <repository>`, `  PATH: ./`, `  REF: <version>`, `  REF SHA: <commit>`, `Checking out the ref`. After success, `Working directory is now '<path>'` is written.
- Extraction (`ciactions_archive.go`) always treats the archive as untrusted data. Paths that leave the boundary (absolute paths, `..`, backslashes), symbolic links that point outside the extraction directory, hard links / devices / pipes, overwriting an existing file, and touching `.ohpcd-ci` are all rejected, and this step fails. Files are always created anew, with permissions normalised to 0644, or 0755 when the execute bit is set (setuid / setgid / sticky are removed). Limits: 256 MiB compressed, 2 GiB extracted, 200,000 entries, 15 minutes in total for fetching and extracting (also subject to the time limits of this step and of the job). The archive is extracted as it is (the repository root is at the top level, see §3.15). No so-called wrapper directory is stripped: repositories that have only one directory at the top level (only `.github/`, for example) do exist. On failure, what was extracted this time is deleted.

**Composite actions** (`runs.using: composite` in `action.yml` or `action.yaml`; applies to both local and remote actions).

- `runs.steps` are executed in order. Each sub-step has the same semantics as a step in a job (`env` → `if` → run → file commands; `continue-on-error` is evaluated only after a failure). When the `if` / `env` of a sub-step fails to evaluate: that sub-step fails and the later sub-steps are not executed (as `CompositeActionHandler.cs` of actions/runner does). After a sub-step has failed, the later sub-steps are handled according to their own `if`, and `github.action_status` is `failure` from then on.
- Contexts of a sub-step: `inputs` is the inputs of this action (a value given with `with` is laid over `inputs.<name>.default`; an input that is neither given nor has a default is not in `inputs`). `steps` contains only the sub-steps of this action. `github.action_path` is the action directory. `github.action_status` is the result of this action so far (`success` / `failure` / `timed_out`). `github.action_repository` / `action_ref` are the repository and the version of a remote action; for a local `./` action they are null. Giving an input that the action has not declared does not affect the run; the `notes` of this step contain one `Unexpected input(s) …`.
- `runs.env`: added to the environment and the `env` context of every sub-step (as `CompositeActionHandler.cs` of actions/runner does: the `env` context of a sub-step = global env + env at the level of the action + the sub-step's own `env`, with the one on the right taking precedence). It is evaluated before entering the action, so `${{ inputs.<name> }}` written inside it reads the **workflow-level** `inputs`, not the inputs of this action. To reference an input of the action, write it in the `env` of a sub-step. When the evaluation fails: this step fails.
- `outputs.<name>.value`: evaluated after all sub-steps have ended (whether or not something failed on the way) and becomes `steps.<id>.outputs.<name>`. When the evaluation fails: this step fails.
- The description of a failure names the sub-step: `动作 ./.github/actions/build 的子步骤 2（Run make）：以退出码 2 失败`.
- Nesting: a sub-step of a composite action can `uses` a composite action again, up to 10 levels. Beyond that the step is reported as failed with `unsupported` (this is what stops it when actions refer to each other in a cycle).
- Not supported: `runs.using: docker`, and local actions (`./`, `$/`) that are JavaScript actions (a local JavaScript action usually does not carry its build output). Both fail this step (`unsupported: steps[N].uses(…)`).

**Remote actions** (`<owner>/<repo>[/path]@<version>`).

- Address: the site is `job.actions_base_url` (`https://github.com` by default). For `github.com`: `https://codeload.github.com/<owner>/<repo>/tar.gz/<version>`. For other sites: `<site>/api/v3/repos/<owner>/<repo>/tarball/<version>` (the form of "Download a repository archive" in the GitHub REST API; whether sites that are not GitHub are compatible is **not verified**).
- Version: a commit (40 hexadecimal digits, not case-sensitive) is used directly. A branch / tag is first resolved to a commit on the host with `git ls-remote` (without any credentials). When there is no git on the host, or it cannot be resolved, the version as written is used for the download, and `Commit:unknown` is written to the log.
- Download and destination: the Runner process downloads on the host side (without a token; only https is accepted; at most 3 redirects, and they may only stay on the same site) and extracts to `.ohpcd-ci/_actions/<owner>/<repo>/<version>[/path]` in the task directory (the same `_actions` layout as actions/runner). Within one job, one action is downloaded only once. Log: `Download action repository '<owner>/<repo>@<version>' (SHA:<commit>)`.
- Restrictions of the form: `owner`, `repo` and each segment of the path may use only letters, digits and `. _ -` (`owner` also follows the user name rules of GitHub), and may not be `.` or `..`. The version may in addition contain `/`.
- Limits: 32 MiB compressed, 128 MiB extracted, 20,000 entries, 3 minutes. `action.yml` / `action.yaml` is at most 1 MiB. The top-level directory of the archive (`<repo>-<version>/`) is stripped. When the top level is not a single directory, the archive is rejected. The extraction rules are the same as above.
- 404: this step fails (`动作 <owner>/<repo>@<版本>：找不到这个动作（HTTP 404）：…`). Other HTTP errors, no connection, timeout: infrastructure error, goes to `/fail`.
- Types: `composite` as above. `node` / `node12` / `node16` / `node20` / `node24` are JavaScript actions: `runs.main` is run with **the `node` on PATH inside the sandbox** (the runner of GitHub brings node20 / node24 with it; no node is built in here, and the one installed on the worker is used). Inputs are passed through `INPUT_<NAME>` (spaces replaced by `_`, upper case), `GITHUB_ACTION_PATH` points to the action directory, and outputs go through the file commands `GITHUB_OUTPUT` and the others as usual. When `node` cannot be found: this step fails, and `error` is "node not found: a JavaScript action (using: node20) has to be run with node, and there is none on the PATH of this worker". `pre` / `post` hooks are not executed (there is a notice in the `notes` of this step). `docker`: not supported.

**Known differences from GitHub** (trade-offs of a self-hosted environment):

1. There is no `.git` in the source archive: commands that depend on the commit history (`git log`, `git describe`, `git diff`) cannot be used in the job. `hashFiles()` can be used (see "Expressions"); it only does not enter `.ohpcd-ci`, the Runner's own directory under the task directory (in the upstream Runner these files are all outside the working directory).
2. `actions/checkout` can only check out the repository of this task. It does not fetch submodules, LFS objects or tags, and does not do sparse or partial checkout.
3. When `actions/checkout` is written with `path`, `GITHUB_WORKSPACE` / `github.workspace` become the subdirectory that was checked out. On GitHub, `path` only puts the checkout into a subdirectory of the working directory and `GITHUB_WORKSPACE` does not change (understood from the documentation; not verified in the source of actions/runner).
4. JavaScript actions use the `node` on the worker and do not distinguish node20 / node24. `pre` / `post` hooks are not executed.
5. Local JavaScript actions and Docker actions are not supported.
6. Remote actions are downloaded from `actions_base_url` in one of the two forms above; expressions are allowed in `uses` (an extension).
7. There is no secret masking: env values in the log header and inputs that look like secrets are always `***`. Content the job itself outputs is not masked.
8. How long wrap-up steps may run after a cancellation is defined here: the grace period is 5 minutes by default, and the worker environment variable `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` can change it (§3.4). GitHub has not published its limit.

**Not verified** (implemented following the source of actions/runner, without comparing with the actual output on GitHub): whether the name of the folded group of a local action in the log carries the `./` prefix (it is written here as carried, for example `Run ./.github/actions/x`); whether the lines `PATH:` / `REF:` / `REF SHA:` / `Checking out the ref` are word for word the same as the output of the real actions/checkout; what `inputs` in `runs.env` of a composite action refers to on GitHub (here it refers to the workflow-level `inputs`); and the rule for resolving `$/` at the top level of a workflow (here it is the same as the working directory).

**Execution rules**:

1. **A failed step is not a failed task.** When any step fails (a non-zero exit code; a failed evaluation of `if` / `env` / `run` / `uses` / `with`; a format error in a file command; a failure decided by the action itself, such as a missing action directory, a wrong `action.yml` or an unsupported input) and `continue-on-error` is not true: record `outcome: failure` / `conclusion: failure` for that step, `job.status` becomes `failure`, the later steps are handled according to their own `if` (see "Expressions"), the result file is written (`conclusion: failure`), uploaded, and `/result` is sent. The task is `completed` as usual, and the run level records the job as `failure`. Do not call `/fail`.
2. `POST …/fail` is sent only when **the Runner itself cannot run** (the sandbox cannot be created, the disk is full, the result file cannot be written), and then with `is_infra_error: true` (the task goes back to the queue and does not count as an attempt). A declared shell that cannot be found on PATH, or a working directory that cannot be created, is **a failure of that step**, not a failed task. When the control plane fails (5xx) or the network is down while source is fetched or an action is downloaded (§3.15), that also goes to `/fail`.
3. Job timeout (`job.timeout_sec`): the process tree is stopped, `conclusion: timed_out`, the step that was killed is recorded as `cancelled`, later steps are not written, and the result file is written and reported as usual (when the job timeout is hit only after a cancellation was requested, the conclusion is still `cancelled`). The control plane also has a hard deadline as a backstop (`deadline_at` = 24h of queuing + the job timeout + 15 minutes). When it is reached, the task is cancelled and the job is recorded as `timed_out`.
4. Step timeout (`timeout-minutes`): that step gets `outcome: failure` (`error: "timed_out"`), and `continue-on-error` applies as usual. The later steps follow rule 1. The job timeout is a hard limit; however long the `timeout-minutes` of a step is, it cannot go past it.
5. `if` evaluates to false: that step is recorded as `skipped`. It does not count as a failure, and the job goes on.
6. A step with `continue-on-error` true fails: `outcome: failure` and `conclusion: success`. The job conclusion is not affected by it (as in Actions).
7. `env`: the base environment the Runner gives the sandbox ← default environment variables (see above) ← job-level `env` ← what `GITHUB_ENV` has accumulated ← `runs.env` of the composite action ← step-level `env` (the one on the right takes precedence: what is written through `GITHUB_ENV` overrides the job level, `runs.env` overrides the layers before it, and the step level overrides everything, as in actions/runner). `PATH` additionally gets the directories accumulated through `GITHUB_PATH` put at the very front. The `OHPCD_` prefix is reserved by the Runner (`OHPCD_TASK_ID` / `OHPCD_TASK_TYPE`).
8. Working directory: `working-directory` of the step → `defaults.run.working-directory` → the task working directory. All are relative paths inside the task working directory, and one that does not exist is created first. A `path` on the built-in `actions/checkout` does not change the default here.
9. **Cancellation**: when a run is cancelled, the control plane does not take back the lease at first. It returns `task_status: cancel_requested` in the heartbeat instead (§3.4). The Runner stops the step that is running. It records `outcome` / `conclusion: cancelled` and `error: "cancelled"`, with no exit code; it does not process the file commands that step has written; and the end of this step in the log is `##[error]The operation was canceled.`. The loop then runs through as usual: for every later step, `env` and `if` are evaluated as usual. Steps without `if` and steps with `if: failure()` (when no step has failed) are recorded as `skipped`, and steps with `if: always()` / `cancelled()` are executed (the `timeout-minutes` of the step itself still applies). `job.status` is `cancelled`, and so is the job conclusion (later failed wrap-up steps, or a job timeout hit at this time, do not change it). The job-level `error` is "The operation was cancelled" (when there is another job-level description it is not overwritten). The result file is written as usual, the job log is uploaded and `/result` is sent, and the run level records the job as `cancelled`. The wrap-up steps may run for one more grace period at most (§3.4). When it ends and they have not finished, they are stopped by force and reported as a failure. When the control plane still takes back the lease directly the old way (it does not return `cancel_requested`), the next heartbeat / write-back of the Runner gets 409 `fencing_conflict`. By the general rules the Runner stops that job at once, cleans up the working directory and does not hand in a job result. Heartbeats continue as usual during execution, so that this is found in time.
10. The working directory is an empty one-off directory (§5, rule 5). The source is fetched from the control plane through §3.15 by the built-in `actions/checkout` (see "uses steps" above), and the worker itself does not access the repository. From protocol minor version 1.2 on (12-09, §3.23) there is one exception: when the claim reply carries `source.mode = direct`, the source is instead fetched by the worker itself directly from the code hosting platform.

### 3.14 Job log `PUT /v1/runners/tasks/{task_id}/logs` (added on 12-06; worker token + fencing header)

The complete output of each step of a `ci.actions` job (§3.13) is written as a **job log** and uploaded before the task ends. The result file only has room for the last 1 KiB of the output of each step, so the complete output has to be sent separately. The artifact endpoint (§3.6) has only one file slot per task, and the result file occupies it, so this endpoint was opened separately.

```
PUT /v1/runners/tasks/{task_id}/logs
Authorization: Bearer <worker_token>
X-Ohpcd-Fencing-Token: <fencing_token>
Content-Type: application/x-ndjson
X-Ohpcd-Sha256: <请求体的 sha256，十六进制>

<日志文件的原始字节>
```

Response `data`: `{"bytes": 12345, "sha256": "…"}` (the number of bytes the control plane accepted and the digest it computed itself).

| Rejection | Meaning |
|---|---|
| 413 `log_too_large` | Above the limit the control plane has set for job logs |
| 422 | `X-Ohpcd-Sha256` does not match the request body |
| 503 `storage_error` | Storage failure of the control plane (disk full / read-only directory / permissions) |

401 and 409 are the same as for the other endpoints.

**Preconditions and timing**

- The task is in `running` (the lease is still held by the worker), and the result file has already been uploaded successfully through §3.6.
- The Runner uploads **after the artifact has been uploaded successfully and before `POST …/result`** (§3.7). After `/result` the task enters `verifying`, the lease no longer belongs to the worker, and anything uploaded then gets 409. The progress reports of §3.5 likewise accept a task only in `claimed` / `running`.
- The time the upload takes delays `/result` by the same amount (the task stays that much longer at the control plane before it enters `verifying`).

**Size**: the limit on the Runner side is `OHPCD_RUNNER_JOB_LOG_MAX_BYTES` (16 MiB by default; the valid range is 64 KiB to 64 MiB. The equivalent command-line flag is `--job-log-max-bytes`). It is counted by **the number of bytes of the whole log file**, including the JSON wrapping and the base64, which is the size of the request body at upload. It is not "how many bytes of output there are": in the file the output is base64, so the same output takes up about 4/3 more file than the raw output. **The whole log never exceeds this limit**: when the file has been written up to 8 KiB below the limit, no more output is recorded. These 8 KiB are left for the start / end records of the remaining steps after the limit and for the final line (see "Limit" below). `OHPCD_CONTROL_JOB_LOG_MAX_BYTES` of the control plane limits the number of bytes of the request body. **The two values should be kept equal** (both are 16 MiB by default).

**Upload and failure handling**: the upload is **best effort**. In this it differs from the artifact upload (§3.6).

- When it cannot be uploaded (rejected, network error, timeout), the job conclusion is not affected: the Runner sends `POST …/result` as usual, does not call `/fail`, does not count it as an infrastructure error, and does not retry.
- The Runner records one entry in its own log and writes the situation into the `job_log` field of the wrap-up progress report (§3.5, `phase: "done"`):

  ```json
  "job_log": {"bytes": 12345, "sha256": "…", "uploaded": true, "error": ""}
  ```

  `bytes` / `sha256` are the size and the digest of the whole log as computed by the Runner. They are written even when the upload failed, for comparison. `uploaded` says whether it was uploaded. `error` is the reason it was not uploaded, and the empty string when it was. `job_log` is an added field and is absent only on tasks that have no job log: tasks of `ci.job` and of external executors do not carry it. When the log of `ci.actions` could not be written (disk full and the like), it carries `uploaded: false` and the reason.
- Two exceptions are consistent with the other write-backs: 409 `fencing_conflict` means the lease is lost. The Runner stops at once, writes nothing more back, and this log is therefore not uploaded either. After a 401 the task cannot be reported; that is handled by the usual rules for an invalid token.
- When the log cannot be written (the file cannot be created, or writing fails halfway), the job is likewise not affected: the Runner does not upload it and reports the result as usual.
- Jobs without a log: those stopped by force when cancelled (the wrap-up steps did not end within the grace period, §3.4. A cancelled job that winds down normally does reach this step, and its log is uploaded as usual), loss of the lease, worker shutdown, and a Runner that cannot run itself (the cases that go to `/fail`). These tasks never reach the upload step.

**File format**: NDJSON, that is UTF-8, separated by `\n`, one JSON object per line, with no empty lines. Every object carries `"v": 1`. Example (a job with two steps, where step 2 fails):

```
{"v":1,"kind":"header","task_id":"<任务号>","job":"<作业展示名>"}
{"v":1,"kind":"step","step":0,"phase":"start","name":"Set up job"}
{"v":1,"kind":"step","step":0,"phase":"end","outcome":"success","conclusion":"success","duration_ms":1,"exit_code":null}
{"v":1,"kind":"step","step":1,"phase":"start","name":"Environment","shell":"bash"}
{"v":1,"kind":"out","step":1,"stream":"out","data":"<base64>","elapsed_ms":12}
{"v":1,"kind":"out","step":1,"stream":"err","data":"<base64>","elapsed_ms":340}
{"v":1,"kind":"step","step":1,"phase":"end","outcome":"success","conclusion":"success","duration_ms":1234,"exit_code":0}
{"v":1,"kind":"step","step":2,"phase":"start","name":"Run make install","shell":"bash"}
{"v":1,"kind":"step","step":2,"phase":"end","outcome":"failure","conclusion":"failure","duration_ms":417,"exit_code":2}
{"v":1,"kind":"step","step":3,"phase":"start","name":"Complete job"}
{"v":1,"kind":"step","step":3,"phase":"end","outcome":"success","conclusion":"success","duration_ms":0,"exit_code":null}
{"v":1,"kind":"end","truncated":false}
```

| `kind` | When present | Other fields |
|---|---|---|
| `header` | The first line of the whole file; there is only one | `task_id`, the task id; `job`, the display name of the job (`job.name`) |
| `step` with `phase: "start"` | Before each step starts | `step`, the step number; `name`, the display name, the same as `steps[].name` in the result file; `shell`, the `shell` value actually used for this step (the text after the expressions have been evaluated; when no level of the workflow writes it, it is the platform default: `bash` on Linux / macOS, `pwsh` on Windows) |
| `step` with `phase: "end"` | After each step ends | `step`; `outcome` / `conclusion` / `duration_ms` / `exit_code` are the same as for the same step in the result file |
| `out` | For each piece of output | `step`, the step this piece of output belongs to; `stream` is `out` (stdout) or `err` (stderr); `data` is the **standard base64 of the raw bytes** of this piece (not the URL-safe variant); `elapsed_ms` is how many milliseconds had passed since the start of this step when this piece of output arrived (an integer, not negative; when the starting point is not available this key is absent) |
| `end` | The last line of the whole file; there is only one | `truncated`: whether content was dropped because the limit was exceeded (output, or step records that did not fit after the limit) |

Rules for reading the log:

- **Step numbers**: real steps start from 1 and are the same number as `steps[].number` in the result file and as the step numbers on the page. There are two more virtual steps, as on GitHub: `Set up job`, numbered 0 (preflight and initialisation), comes before all real steps. `Complete job`, numbered "number of steps + 1" (evaluation of outputs and wrap-up), comes after all real steps. The `outcome` / `conclusion` of a virtual step is `failure` only when it goes wrong itself, and `success` otherwise (as on GitHub; it does not take the job conclusion). When the preflight does not pass or an initialisation evaluation fails, `Set up job` is `failure`. When the evaluation of the outputs fails, `Complete job` is `failure`. When a step fails, or the job is cancelled or times out, both are `success`. Their `exit_code` is `null`, and `duration_ms` is the duration of their own section.
- **Every step has one start record and one end record**, in pairs and in order, including skipped steps. Only two kinds are not in the log: steps that were not reached after the job timed out (the same as in the result file), and steps that did not fit after the limit (see "Limit" below; it never happens that only one of the pair is missing). A job that does not run a single step because the preflight does not pass has only the two virtual steps: `Set up job` is `failure` and `Complete job` is `success`.
- **The values in the end record are taken from the result file**: `exit_code` is `null` when there is no exit code (no process was started, or it was killed by a signal). `duration_ms` is present only when a process was started; a step without a process does not have this key (except for the virtual steps). `uses` steps also have this key when they contain a composite action, a JavaScript action or the built-in `actions/checkout`.
- **The `shell` key**: skipped steps, steps that fail before the shell is determined, and `uses` steps (which have no shell) do not have this key.
- **Output is recorded in order of arrival**, with stdout and stderr merged into one stream. One `out` record belongs to only one stream and does not mix two streams in the same record. Small pieces of output are merged, and each record is at most 8 KiB after decoding. So the number of records is neither the number of write operations nor the number of lines.
- **Text in the output that is the same as a record does not affect parsing**: every line is an independent JSON object. Output appears only in `data`, and becomes lines of text only after decoding.
- **`elapsed_ms`**: how many milliseconds had passed since **the start of this step** (the moment the `start` record of this step was written) when this piece of output arrived. It is an integer, not negative, and starts again from 0 for every step. It is what the page shows in front of each output line as the "time since the start of the step". When one record merges output that arrived in several pieces, the time when the earliest of them arrived is used. Within one step it never decreases. When the starting point is not available (the step has not started, which should not happen) this key is absent, and a reader has to tolerate its absence.
- **Limit**: when the log file has been written up to 8 KiB below `OHPCD_RUNNER_JOB_LOG_MAX_BYTES`, no more output is recorded. The beginning is kept and what comes after is dropped. These 8 KiB are left for the start / end records of the remaining steps and for the final line, so these are still written and the whole file still does not exceed the limit. `truncated` in the final line is `true`. When no content has been dropped it is `false`. When there are especially many steps after the limit (several dozen or more) and even these 8 KiB are not enough, the steps that do not fit are left out of the log as a whole pair of start / end records. The final line is always there, and `truncated` is again `true`.
- **It is a snapshot**: the protocol is request / response plus heartbeat, and progress reports (§3.5) do not carry output. So while a job is running only step states can be seen, and the complete output can be seen only after the job has ended. Live logs need a separate incremental channel.

**Where the file is placed**: the log is written in an auxiliary directory **outside** the task directory (`<task directory>.etc`, at the same level as the task directory), which is created and written by the Runner process. The task directory is handed to the job writable, so a job could change what is inside it. The bwrap sandbox mounts only the task directory and cannot see the auxiliary directory. The working directory backend has no kernel boundary; the log is only not placed in the task working directory, and this does not stop the same system user. When the task ends, the auxiliary directory is cleaned up together with the task directory (§5, rule 5), so the log has to be uploaded before the cleanup.

**Relation to `stdout_tail` / `stderr_tail` in the result file**: the two are produced independently and have nothing to do with each other. The `stdout_tail` / `stderr_tail` of each step in the result file are still the tail of each of the two output streams of that step (at most 1 KiB each, the two streams kept apart, without their order). They are not affected by the log limit and are not left out because the log exists. The page relies on the job log. When the log cannot be obtained (not uploaded, rejected, already cleaned up), it falls back to these two tails, which at least show what came out at the end of each step.

### 3.15 Fetch source `GET /v1/runners/tasks/{task_id}/source/archive` (added on 12-07; worker token + fencing header)

The built-in `actions/checkout` step of a `ci.actions` job (§3.13, "uses steps") uses it to fetch the source of **the repository of this task**. The worker holds no repository access token and there is no network in the sandbox, so the source is fetched and packed by the control plane and handed to the worker through a task-level endpoint.

```
GET /v1/runners/tasks/{task_id}/source/archive?ref=<ref>&sha=<提交号>
Authorization: Bearer <worker_token>
X-Ohpcd-Fencing-Token: <fencing_token>
Accept: application/gzip
```

| Query parameter | Meaning |
|---|---|
| `ref` | The version to check out: `with.ref`, or `job.source.ref` when it is not written. Passed back as it is; the parameter is absent when it is empty |
| `sha` | `job.source.sha`, passed back as it is; the parameter is absent when it is empty |

Which of the two parameters prevails is decided by the control plane. The Runner does not interpret them.

- Success: `200`, `Content-Type: application/gzip`. The body is a **streamed tar.gz**. This reply does not use the JSON envelope of §2. The archive holds **the content of the repository root at the top level** and **no `.git`**. The Runner extracts it as it is and strips no wrapper directory such as `<repo>-<ref>/` (when the control plane side gets an archive with a wrapper directory, it has to strip it itself before handing the archive over). Repositories that have only one directory at the top level do exist, and guessing that "a single top-level directory is a wrapper" would extract such a repository wrongly. Submodules, LFS objects and tags are not in the archive.
- Rejection: the same envelope as the other endpoints. 401 when the token is invalid. 409 `fencing_conflict` (the task no longer belongs to this worker; the Runner stops at once). When there is no source to give for this task (the repository cannot be fetched, the ref does not exist, and so on), the answer is a 4xx whose `code` / `message` are decided by the control plane. A 5xx is an error of the control plane itself.
- Timing: the request is made only when the job reaches the `actions/checkout` step (not at claim time), once for each `actions/checkout` step in the job. On the control plane side, fetching the repository and packing it should be done as a stream.
- The prefix and the authentication are the same as for the other task-level endpoints: the control plane checks that this task is indeed held by that worker (fencing header). When the check fails, the request is rejected with 409 / 401.

Handling on the Runner side (`internal/task/source.go`, `internal/executor/ciactions_uses.go`):

- 4xx: **this step fails**, and `error` is "The control plane did not give a source archive (HTTP <status code> <code>): <message>". The job conclusion is `failure`. The result file is written as usual and `/result` is sent.
- 5xx, no connection to the control plane, a reply whose `Content-Type` is not gzip (`application/x-gzip` / `application/octet-stream` are also accepted), or fetching the archive took longer than the time limit below: **infrastructure error**, `POST …/fail` (`is_infra_error: true`; the task goes back to the queue and does not count as an attempt).
- 409 / 401: handled by the general rules (stop / invalid token).
- The archive itself is defective (not gzip, incomplete data, a path that leaves the boundary, above a limit, and so on): this step fails, and the reason is written in the `error` of this step.
- Time and size: at most 15 minutes in total for fetching and extracting, and not more than the time remaining for this step and for the job. 256 MiB compressed, 2 GiB extracted, 200,000 entries. The download and the extraction are streamed: the Runner process receives and extracts on the host side directly into the checkout directory of this step, without an intermediate file. The steps of a job are executed one by one, and no other step is running while the archive is fetched and extracted, so there is no risk of the job rewriting it.

From protocol minor version 1.2 on (12-09, §3.23), this endpoint is the "relayed through the control plane" way of fetching. When the control plane requires a task to fetch directly, the worker first fetches directly from the hosting platform itself. Only when that fails, and when the control plane allows falling back, does it come back here and fetch as this section describes. After falling back, the replies and the classification of errors are exactly as written above.

### 3.16 Delegate `POST /v1/runners/tasks/{task_id}/delegate` (added on 12-09, protocol 1.1; worker token + fencing header)

A task that is being executed (called the parent task below) delegates a piece of work as a child task. Authentication and preconditions are the same as for the task-level write endpoints of 1.0: worker token + fencing header, the task is in `running`, and the lease belongs to this worker and this generation; otherwise 409 `fencing_conflict`. The endpoints from this section to §3.21 are meaningful only for **tasks in a task tree** (the claim reply carries `task.tree`, §3.2). A task that is not in a task tree gets 409 `not_in_tree` when it calls them. New fields are present only when they have a value.

The request body is an object with only one item, `requirement`: the requirement of the child task, with the same shape as the requirement of a new AI task:

```json
{"requirement": {
  "title": "给构建脚本补安装说明",
  "body": "做什么、交付物是什么、怎么验收",
  "payload": {"steps": [{"run": "echo hello"}]},
  "task_type": "docs-web",
  "deliverables": ["docs/install.md"],
  "acceptance": {},
  "capabilities": ["docs"],
  "risk_level": "low",
  "data_sensitivity": "normal",
  "team_id": null,
  "deadline_at": "2026-12-10T08:00:00Z"
}}
```

| Field | Required | Limit | Default |
|---|---|---|---|
| `title` | Yes | 200 characters | — |
| `body` | Yes | 16000 characters | — |
| `payload` | Required for task types whose execution method is `shell` | 256 KiB after serialisation | The same as the `payload` of a new AI task (the job content for `ci.job`) |
| `task_type` | No | — | The type of the parent task is used; it has to be a registered type that is not disabled |
| `deliverables` | No | 20 items, 200 characters each | Empty array |
| `acceptance` | No | 16 KiB after serialisation | The acceptance default of the task type |
| `capabilities` | No | 20 items | The capabilities required by the task type |
| `risk_level` | No | `low` / `medium` / `high` | The default of the task type; when given, it may not be lower than it |
| `data_sensitivity` | No | `normal` / `sensitive` | The default of the task type; when given, it may not be lower than it |
| `team_id` | No | — | The team of the parent task |
| `deadline_at` | No | — | The deadline of the parent task |

Checks at the rule level. The request is rejected when any one of them fails. All checks are recorded and listed one by one in the reply:

| `check` | Meaning |
|---|---|
| `tree_open` | The task tree is in progress (not stopped by the budget, cancelled or ended) |
| `max_depth` | The depth of the child task does not exceed `delegation.max_depth` |
| `max_children` | The number of unfinished delegations of the parent task plus one does not exceed `delegation.max_children` |
| `max_tree_nodes` | The number of nodes of the task tree plus one does not exceed `delegation.max_tree_nodes` |
| `budget` | No cost of the task tree has reached its limit |
| `cross_team` | Fails when another team is named and `delegation.cross_team` is forbidden |
| `injection` | The text of the requirement raises no suspicion in the injection screening (the screening of §3.9 is reused) |
| `requirement` | The fields are valid (length, values, the task type exists, risk level and sensitivity not below the defaults of the type; a type whose execution method is `shell` has to give `payload`) |

Success (200), `data`:

```json
{"delegation_id": "...", "state": "open", "child_task_id": "...", "child_status": "queued",
 "routing": {"min_isolation": "workspace", "worker_group_id": null, "team_id": "..."}}
```

Rejected (422, `error.code` is `delegation_rejected`):

```json
{"ok": false, "data": null, "error": {
  "code": "delegation_rejected",
  "message": "委派被拒绝：已达到最大深度 4",
  "delegation_id": "...",
  "rule_check": [{"check": "max_depth", "ok": false, "limit": 4, "actual": 5},
                 {"check": "max_children", "ok": true, "limit": 8, "actual": 3}]
}}
```

Every check carries `check` and `ok`. A numeric one also carries `limit` and `actual`. A rejected delegation is also kept on record (`state` is `rejected` and there is no `child_task_id`), and an audit entry is written.

After the parent task has sent a delegation it goes on executing. It can delegate several times in a row and finally hands back the worker by §3.17, §3.18 or §3.19. **A delegation by itself does not hand back the worker**: when it is rejected, the lease is still held by the worker as well.

**On the Runner side**. These requests are not sent by the Runner itself. They come from the job of the parent task through the loopback task API of the Runner (it listens only on 127.0.0.1, with a one-time token per task). A step of `ci.job` or the handler of an external executor calls `POST $OHPCD_TASK_API/delegate` (header `Authorization: Bearer $OHPCD_TASK_TOKEN`; the request body as it is), or uses the command-line wrapper `ohpcd-runner tasktool delegate <body.json|->` (the request body is taken from a file, or from standard input with `-`). The Runner does not interpret the request body and does not rewrite the reply:

- Success: the loopback API replies 200, and the `data` of the control plane's reply is inside as it is. `tasktool` writes the `data` to standard output as JSON, with exit code 0.
- Rejected by the control plane (422 `delegation_rejected`, 409 `not_in_tree`, and so on): the loopback API replies with the **status code of the control plane as it is**, and the `error` object is brought back as it is (`delegation_id` and `rule_check` are both inside). It also carries the header `X-Ohpcd-Relayed: control-plane`, which says that this is a rejection by the control plane. `tasktool` writes the `error` object to standard output as it is, with exit code 3. A rejection is the task's own business (the depth has reached its limit, the budget is used up, and so on). The job can branch on it and then go on.
- The request did not complete: the loopback API cannot be reached, the token is invalid or not allowed to call this kind, the lease is no longer held, or the control plane is unreachable. `tasktool` exits with code 4, and the reason is written to standard error.
- The request body is not valid JSON: the Runner does not forward it to the control plane, and the loopback API replies 400 `task_failed`. The request body is limited to 1 MiB (`requirement.payload` may be 256 KiB after serialisation). In both cases `tasktool` exits with code 2.

Exit code 3 of `tasktool` is not the same thing as "3 = infrastructure error" of the main command of the Runner. The handler of an external executor should not take the exit code of `tasktool` as its own exit code as it is. When the request is rejected it should read the `error` on standard output and then decide how to exit.

**Who can call**. Only for a task whose claim reply carries `task.protocol` does every step of `ci.job` get `OHPCD_TASK_API` and `OHPCD_TASK_TOKEN` (§3.2). The other tasks do not have these two variables injected, as with the behaviour of 1.0. What the steps get is a **restricted task token**: it accepts only `GET /ctx`, `POST /report` and the task-tree requests listed in `task.protocol.task_api` (in this version `delegate` / `ask` / `return` / `request-approval`). Exchanging for plaintext (`secret`), the request approval of 1.0 (`approval`) and fetching the model key (`llm-key`) are always refused, so a script in a step cannot exchange for the plaintext of a credential. The handler of an external executor still gets the full token, with the same permissions as in 1.0 plus the four task-tree requests above.

### 3.17 Ask a person `POST /v1/runners/tasks/{task_id}/ask` (added on 12-09, protocol 1.1; worker token + fencing header)

Authentication and preconditions are the same as in §3.16. A task that is being executed asks a person a question and then **hands back the worker** to wait for the answer. Request body:

```json
{"question": {"title": "用哪个版本号？", "body": "上游已经发了 1.0.1", "options": ["1.0.0", "1.0.1"], "deadline_at": null}}
```

| Field | Required | Limit |
|---|---|---|
| `title` | Yes | 200 characters |
| `body` | No | 16000 characters |
| `options` | No | An array of strings, at most 12 items, 1–200 characters each; when options are given, the answer has to pick one of them |
| `deadline_at` | No | Defaults to the current time plus the rule `approval.timeout_minutes` |

Response (200) `data`:

```json
{"question_id": "...", "state": "open", "task_status": "waiting_answer", "deadline_at": "..."}
```

**From this moment on the lease no longer belongs to the worker**: the task enters `waiting_answer` (§3.22), and the worker's concurrency occupancy is released. The Runner has to stop the job of this task and must not send `/result` or `/fail` for it afterwards. Once the answer has arrived, the task goes to `ready_to_resume`, and the claim reply carries `resume` when it is claimed (§3.20; `answer.status` is `answered`, and `timeout` when nobody has answered by the deadline).

When the text of the question looks like a prompt injection, the practice of §3.9 is followed. The reply is

```json
{"question_id": "...", "state": "auto_rejected", "task_status": "dead_letter"}
```

The task has ended. The Runner must not go on executing and likewise writes nothing more back.

**On the Runner side**: the request is made by the job through the loopback task API (`POST $OHPCD_TASK_API/ask` or `ohpcd-runner tasktool ask`). The request body and the reply are passed through as they are, and rejections are told apart from failures as in §3.16. When `state` is `open` or `auto_rejected`, the task has already been handed back: the reply is handed to the job first as usual (`tasktool` exits with code 0, and `data` is on standard output). **After the current step has finished running**, the steps after it are no longer executed, the result is no longer reported, the worker's concurrency occupancy is released, and the task directory is cleaned up (§3.22). **An unrecognised `state` (and a reply without `state`) is always handled as handed back**: once a question to a person has succeeded, there is no case in which "the job can go on". When the request is rejected by the control plane (422 invalid input, 409 `not_in_tree`), the lease is still held by the worker, and the job can change the question and ask again, or go on with what follows.

### 3.18 Request approval `POST /v1/runners/tasks/{task_id}/request-approval` (added on 12-09, protocol 1.1; worker token + fencing header)

This and the `ask-approval` of §3.9 are two different things, and both exist: `ask-approval` (1.0) leaves the task in `waiting_human`, **without releasing the worker**, and after the approval the same process goes on. `request-approval` (1.1) **releases the worker** while a person approves, and after the approval the task is queued again and resumes when it is claimed. Authentication and preconditions are the same as in §3.16. Request body:

```json
{"action": {"category": "publish_external", "action": "npm publish", "target": "registry/ohpcd", "reason": "发布适配包", "deadline_at": null}}
```

| Field | Required | Values and limits |
|---|---|---|
| `category` | Yes | `publish_external` (publishing externally), `change_production_or_public_repo` (changing production or a public repository), `install_system_software` (installing system-level software), `other` |
| `action` | Yes | 200 characters |
| `target` | No | 1024 characters |
| `reason` | No | 4000 characters |
| `deadline_at` | No | Defaults to the current time plus the rule `approval.timeout_minutes` |

Of the four kinds of action that need approval, "the cost of one task tree exceeds the threshold" is judged by the control plane itself and is not declared by the worker, so there is no matching category here.

There are three kinds of response (200) `data`:

| `state` | Meaning | What the Runner does |
|---|---|---|
| `open` | A person has to approve. The task enters `waiting_answer` | The same as `open` in §3.17: hand back the worker, stop the job, write nothing more back |
| `not_required` | The category is not in the `approval.required_actions` in effect, and no approval is needed | Do nothing. The job goes on |
| `auto_rejected` | The text looks like a prompt injection. The task has ended (`dead_letter`) | Stop the job |

```json
{"question_id": "...", "state": "open", "task_status": "waiting_answer", "deadline_at": "..."}
{"question_id": null, "state": "not_required", "task_status": "running"}
```

After the approval the task resumes (§3.20, `answer.status` is `approved`). When the request is rejected or is undecided at the deadline, the task ends as a failure and does not resume.

**On the Runner side**: the request is made by the job through the loopback task API (`POST $OHPCD_TASK_API/request-approval`, or `ohpcd-runner tasktool request-approval <body.json|->`), and the request body and the reply are passed through as they are. This kind is open to the restricted token only when `task.protocol.task_api` of the claim reply lists it. When it is not listed, the loopback API answers 403 `forbidden` directly (in the same way as exchanging for plaintext, the request approval of 1.0 and fetching the model key are refused: the request is not forwarded to the control plane), and `tasktool` exits with code 4.

**All three replies are 200, and `tasktool` exits with 0 as a success in every case**. The caller reads `state` in `data` of the reply:

- `not_required`: no approval is needed, nothing has to be done, and the job goes on executing.
- `open`, `auto_rejected`: the task has already been handed back to the control plane, and the caller should end at once. The reply is handed to the job first as usual (`data` of `tasktool` is on standard output). **After the current step has finished running**, the steps after it are no longer executed, the result is no longer reported, the worker's concurrency occupancy is released, and the task directory is cleaned up (§3.22). A script must not look only at the exit code of `tasktool`: exiting with 0 does not mean that it can go on.
- `state` of the reply is a value that is not recognised, or the reply has no `state`: **always handled as handed back**, in the same way as for `open`. Only the one reply `not_required` lets the job go on.

When the request is rejected by the control plane (422 invalid input, 409 `not_in_tree`), the rejection is brought back as it is according to the rules of §3.16 (`tasktool` exits with code 3, and the `error` object is on standard output). The lease is still held by the worker, and the job can branch on it and go on with what follows.

The Runner also offers this endpoint to executors through the executor interface (the Go interface `executor.Context.RequestApproval`). `open`, `auto_rejected` and an unrecognised or missing `state` all end as handed back (the same decision as for the loopback task API), and with `not_required` the executor goes on as usual. A rejection of the request by the control plane counts as a failure of the task itself, and not being able to reach the control plane counts as an infrastructure error.

### 3.19 Hand back the worker `POST /v1/runners/tasks/{task_id}/return` (added on 12-09, protocol 1.1; worker token + fencing header)

Authentication and preconditions are the same as in §3.16. A task that is being executed hands back the worker and waits for the results of its child tasks. Request body:

```json
{"intent": "wait_children", "summary": {"note": "已委派两件事"}, "notes": "续做时先看两个子任务的结果"}
```

- `intent` is only `wait_children` in this version.
- `summary` is optional, a JSON object, at most 32 KiB after serialisation. `notes` is optional, at most 4000 characters. Both are brought back as they are when the task resumes (`own_summary` and `own_notes` of §3.20; the limits are the ones given here: `summary` at most 32 KiB and `notes` at most 4000 characters).
- When the task has no delegation that is still open, the answer is 409 `no_open_delegation` (such a task should go through `/result` of 1.0).

Response (200) `data`: `{"task_status": "waiting_children", "open_children": 2}`. The lease ends here: the task enters `waiting_children` (§3.22), and the Runner stops the job, writes nothing more back and releases the worker. Once all the delegations have ended, the task goes to `ready_to_resume`, and the claim reply carries `resume` when it is claimed (§3.20).

**Going without `return` is also possible**: when a task hands in normally through `/result` of 1.0 and still has a delegation that has not ended, the control plane does not send it to verification. It goes to `waiting_children` instead, and `result_summary` is taken as the summary for the resumed run. When there is no delegation that has not ended, it is handled as in 1.0 (it enters `verifying`). So `status` in the response to `/result` may be `waiting_children`, which is normal (§3.7).

A child task always hands in through `/result` itself: `result_summary` is the result for the parent task, and the artifact uploaded through §3.6 is the artifact reference for the parent task.

**On the Runner side**: the request is made by the job through the loopback task API (`POST $OHPCD_TASK_API/return` or `ohpcd-runner tasktool return`), and the request body and the reply are passed through as they are.

- Success means the worker has been handed back: the reply is handed to the job first (`tasktool` exits with code 0). After the current step has finished running, the steps after it are no longer executed. No `/result` or `/fail` is sent, the concurrency occupancy is released, and the task directory is cleaned up. A heartbeat for this task getting 409 afterwards is normal (§3.22).
- Rejected by the control plane (409 `no_open_delegation`, 409 `not_in_tree`, 422): `tasktool` exits with code 3, and the `error` object is on standard output. **The lease is still held by the worker, and the job goes on executing**: the job can delegate again, or finish as usual, and the Runner hands in through `/result` of 1.0.

### 3.20 Resume (`resume` in the claim reply; added on 12-09, protocol 1.1)

A child task counts as ended when it enters a terminal state (`completed`, `failed`, `dead_letter`). Once all the delegations of a parent task have ended, the parent task goes to `ready_to_resume` and can be claimed. The claim reply carries `resume` (§3.2). The same applies to a task waiting for an answer once the answer has arrived.

For a task claimed for a resumed run, the rest of the flow is the same as the first time (`start`, execution, write-back). The Runner does not distinguish whether it is a resumed run, and does one thing only: **before the first step starts, it fetches the progress of the last run and puts it into the task directory**.

```
<任务目录>/.ohpcd-resume/resume.json                    认领应答里 resume 的原文
<任务目录>/.ohpcd-resume/children/<子任务编号>/artifact   子任务上传的产物（带产物引用的才下载，§3.21）
```

`<child task id>` is `children[].task_id` (with path separators and the like replaced by underscores). The environment of every step also has `OHPCD_RESUME_FILE` (the path of `resume.json` as the task process sees it) and `OHPCD_RESUME_KIND` (`children` or `answer`). A task that is not a resumed run has no such directory and does not have these two variables injected.

Waiting for child tasks:

```json
"resume": {
  "kind": "children",
  "own_summary": {"note": "已委派两件事"},
  "own_notes": "续做时先看两个子任务的结果",
  "children": [
    {"task_id": "...", "delegation_id": "...", "state": "completed",
     "summary": {"success": true, "result": {}, "tests": {}},
     "artifact": {"ref": "...", "sha256": "...", "bytes": 12345}},
    {"task_id": "...", "delegation_id": "...", "state": "failed", "error": "构建失败：…"}
  ]
}
```

- `children[].state` is `completed`, `failed` or `cancelled` (ended because it was cancelled).
- `summary` is the `result_summary` the child task handed in through `/result`, brought back as it is. Above 64 KiB it is truncated and `truncated: true` is added.
- `error` is the error description or the reason for the cancellation that the child task handed in through `/fail`. Only failed and cancelled child tasks have it.
- `artifact` is the reference of the artifact the child task uploaded through §3.6. The field is absent when the child task uploaded no artifact.

Waiting for an answer:

```json
"resume": {
  "kind": "answer",
  "question": {"question_id": "...", "kind": "ask", "title": "…", "body": "…", "options": ["1.0.0", "1.0.1"]},
  "answer": {"status": "answered", "value": "1.0.1", "note": "上游昨天发的", "by": "...", "at": "..."}
}
```

Values of `answer.status`:

| Value | Meaning |
|---|---|
| `answered` | The question has been answered. `value` is the option chosen or free text (at most 4000 characters); `note` is optional |
| `approved` | The request for approval was approved |
| `timeout` | Nobody answered the question by the deadline. `value` is `null`, and the task decides for itself what to do next |

When a request for approval is rejected or is undecided at the deadline, there is no resumed run: the task ends as a failure directly. `question.kind` is `ask` or `approval`.

The parent task's own intermediate artifacts are not kept across leases: state that has to be carried on is written into `summary` and `notes` of `return` (`summary` at most 32 KiB and `notes` at most 4000 characters, §3.19) and brought back as it is when the task resumes.

On the Runner side (`internal/task/resume.go`):

- `resume` is not valid (not an object, `kind` is neither `children` nor `answer`, or an item in `children` cannot be decoded): not a single step is executed, and it is reported as an **infrastructure error**: `/fail` with `is_infra_error: true`. It must not be handled as "there is none": a task that is resumed and runs again from the beginning would delegate the child tasks once more.
- The artifacts of the child tasks cannot be fetched: also reported as an infrastructure error, see §3.21.
- `resume.json` is written with the text of `resume` from the claim reply as it is, so fields the control plane adds later are also brought to the job unchanged.

### 3.21 Fetch the artifact of a child task `GET /v1/runners/tasks/{task_id}/resume-artifacts/{child_task_id}` (added on 12-09, protocol 1.1; worker token + fencing header)

Preconditions: the worker holds the lease of `task_id`, and `child_task_id` is in the same task tree and listed in `resume.children` of this claim.

- Success: `200`. The body is the **raw bytes** of the artifact (this reply does not use the JSON envelope of §2), with `X-Ohpcd-Sha256` (the sha256 of the body) and `Content-Length`.
- No artifact: 404 `artifact_not_found`.
- Storage failure of the control plane: 503 `storage_error`.

On the Runner side: before the first step starts, the artifacts of the child tasks in `resume.children` that carry `artifact` are fetched once each and written into the task directory (§3.20). After the download they are checked, and any mismatch counts as a failure of this attempt: `X-Ohpcd-Sha256` equals the sha256 of the body; when `artifact.sha256` is given in the claim reply, the two are equal; when `artifact.bytes` is given, the lengths are equal. On failure it retries, at most 4 times in total (the first attempt and three retries, 1, 2 and 4 seconds apart). A lost lease, an invalid token or a worker shutdown is not retried. When it still fails after the retries, it is reported as an **infrastructure error**: `/fail` with `is_infra_error: true`. The task goes back to the queue and does not count as an attempt: a task must not resume with incomplete progress. The size limit of a single artifact is the same as the limit when a worker uploads an artifact (64 MiB by default).

### 3.22 States related to the task tree (added on 12-09, protocol 1.1)

Three states are added. In all three the task **holds no lease and occupies no worker**:

| State | Meaning | Where it goes |
|---|---|---|
| `waiting_children` | The parent task has handed back the worker and waits for its child tasks | All delegations ended → `ready_to_resume` |
| `waiting_answer` | The task has handed back the worker after asking a person a question or requesting approval | Answer or approval received → `ready_to_resume`; request rejected or deadline reached → `dead_letter` |
| `ready_to_resume` | Can resume, waiting to be claimed | Claimed → `claimed` → `running` |

A task in one of these three states ends directly when it is cancelled (there is no worker to wait for). How the cost is recorded: the token usage of a task tree is the `cost.token_in` and `cost.token_out` that each task hands in through `/result`. For each task the maximum is taken per field, and the values are then summed over the tree. The `cost.money` reported by the worker itself is not counted in the task tree. The time used is computed by the control plane from the start and end time of the leases, one record per task, summed over the tree. Time spent waiting for a person or for child tasks is not counted.

The `task_status` in a heartbeat reply may be one of these three values (§3.4). When the worker receives one of them, it means that the lease has been handed back, and it should stop the job at hand.

**How the Runner side ends** (handing back the worker). There are four paths by which the lease is handed back to the control plane, and the ending is the same for all:

| Path | When |
|---|---|
| A question to a person succeeds | §3.17, whatever the `state` of the reply is (including an unrecognised or missing `state`) |
| A request for approval needs a person's approval | §3.18, `state` is `open`, `auto_rejected`, or an unrecognised / missing value |
| Handing back the worker succeeds | §3.19 |
| A heartbeat brings back a handed-back state | §3.4, `task_status` is `waiting_children` / `waiting_answer` / `ready_to_resume` |

After the Runner has marked the task as handed back:

1. **Stop once the current step has finished**. The steps after it are no longer executed. When this step does not end for a long time, there is a grace period (the same as the grace period for a cancellation, §3.4), and at its end the job is stopped by force.
2. **Do not write back a result**. No `/result` or `/fail` is sent, and no progress report either: the lease is no longer held by the worker, and a report would only get 409.
3. **Release and clean up**. Stop the heartbeat of this task, release the worker's concurrency occupancy, and clean up the task directory (§5, rule 5).
4. **A 409 afterwards is normal**. When a task that has been handed back receives `409 fencing_conflict` again, it is not handled as "lease lost". When the job calls a task-tree API after the hand-back, the loopback API answers 409 `handed_back` (`tasktool` exits with code 4).

What this version does not do: the parent task's own intermediate artifacts are not kept across leases (§3.20). A single delegation cannot be cancelled on its own (a child task is cancelled through the existing `POST /v1/tasks/{task_id}/cancel`). A delegation of the kind "send and do not wait for the result" is not supported: for a parent task to hand in as completed (and enter verification), it has to wait first until all of its delegations have ended, or cancel them first.

### 3.23 Direct source download (added on 12-09, protocol minor version 1.2; additions only)

The way of §3.15 is that the source is always fetched and packed by the control plane and relayed to the worker through a task-level endpoint. With many workers, the outbound bandwidth of the control plane becomes the bottleneck: the source of every job passes through it once. This version gives the control plane one more choice: **let the worker fetch the source from the code hosting platform itself**, and the control plane only tells it where to fetch. Everything is optional: when the control plane does not put `source` in the claim reply, the worker behaves exactly as in 1.1.

#### `source` in the claim reply

The response `data` of `POST /v1/runners/claim` (§3.2) has one more optional top-level field, at the same level as `grants`:

```json
"source": {"mode": "direct", "provider": "github", "method": "archive", "url": "https://<托管平台>/…", "fallback": "relay"}
```

| Field | Required | Meaning |
|---|---|---|
| `mode` | Yes | `direct`: the worker fetches from the hosting platform directly; `relay`: relayed through the control plane (that is, §3.15). **When the reply has no `source`, it is the same as `relay`** |
| `provider` | No | The identifier of the hosting platform (`github` / `gitee` / `gitlab` / …), used only for logs and troubleshooting |
| `method` | Required when `mode = direct` | `archive`: fetch the archive by commit; `git`: use git for a shallow fetch by commit (only for public repositories). See "The two ways of fetching" below |
| `url` | No | The address to fetch the source from. **Given only when no credential is needed** (the archive address of a public repository, or the repository address for the git way); not given when a credential is needed, and the worker exchanges for a time-limited address with the endpoint below when it fetches |
| `fallback` | No | What to do when the direct download fails: `relay` (fall back to relaying through the control plane) or `none` (no fallback; handled as an infrastructure error). **No such field = `relay`** |

- A malformed `source` does not affect the claim: it is handled as absent, and the source is relayed through the control plane as before (§3.2).
- When `mode = direct` and `method` is missing, or the worker does not recognise its value: handled as "direct download failed", following the rules under "When the direct download fails" below.
- When `url` carries a time-limited credential that is valid only for this task, it is a secret (see "Keeping credentials and addresses confidential" below).
- At present the `source` given by the control plane has both keys `provider` and `fallback`, and `fallback` is always `relay`. The worker still handles missing keys as in the table above (no `fallback` means `relay`).
- The worker fetches source only from hostnames in the allow list (by default github.com, codeload.github.com, atomgit.com and gitcode.com. The last two are two domains of the same platform. The worker can add more). The list is compared by hostname, without regard to case, and the port is compared as well: the hostname in the address has to be written the way the platform usually writes it (`github.com:443` and `github.com` in the list are not the same item). An address that is not in the list (loopback addresses, local network addresses and IP literals are all in this group) is handled as "direct download failed", and the reason given is "the hostname of the source address is not in the allow list". The list accepts hostnames only, and an IP address cannot be added to it in the settings of the worker either. Both the `url` in the claim reply and the address exchanged for it are subject to this rule, in the same way for the archive way and the git way.

#### Exchange for a time-limited download address `POST /v1/runners/tasks/{task_id}/source-ticket` (task credential + fencing header)

The archive address of a private repository carries a credential that is valid only once, so it should not be put into the claim reply (a long time may pass between the claim and the actual fetch, and the address would have expired long before). So when the claim reply has no `url`, the worker exchanges for one with the control plane when it fetches the source (once for each fetch of the source):

```
POST /v1/runners/tasks/{task_id}/source-ticket
Authorization: Bearer <task_credential>
X-Ohpcd-Fencing-Token: <fencing_token>
Accept: application/json
```

This is a task-level endpoint: a worker registered as 1.3 sends `task_credential` (§3.24), and a worker registered as 1.2 sends `worker_token`. There is no request body. On success, `data`:

```json
{"method": "archive", "url": "https://<托管平台>/…?<限时凭据>", "expires_at": "2026-12-09T13:00:00Z", "fallback": "relay"}
```

| Field | Meaning |
|---|---|
| `method` | The way of fetching, `archive` / `git`. When given, it prevails (it must be present when `method` is not written in `source` of the claim reply) |
| `url` | The time-limited download address. **It is a secret**: valid only for this one repository of this one task, before `expires_at` |
| `expires_at` | When the address stops being valid (RFC 3339) |
| `fallback` | What to do when the direct download fails this time, with the same meaning as `source.fallback` of the claim reply. When given, it prevails; when not given, the one from the claim reply is used |

When the request is rejected, the envelope is the same as for the other endpoints (§2):

| Status | `code` | Meaning | What the worker does |
|---|---|---|---|
| 401 | `auth_required` | No credential sent | Handled according to the general rules |
| 401 | `auth_invalid_token` / `auth_token_expired` / `auth_token_revoked` | The credential sent is invalid, expired or revoked | Handled according to the general rules; when the credential sent is the task credential, follow rule 5 of the Runner rules in §3.24 (stop the task; do not clear the worker identity) |
| 401 | `task_credential_mismatch` | The credential of another task was used on the path of this task | The same as above |
| 401 | `worker_token_not_allowed` | A worker registered as 1.3 used `worker_token` (§3.24) | The same as above, and send a heartbeat that carries the task id at once to exchange for a credential (§3.24) |
| 409 | `fencing_conflict` | The task no longer belongs to this worker | Stop according to the general rules |
| 409 | `source_mode_conflict` | **Not a rejection because of an error**. It has two meanings: one, the control plane has decided that this task is not currently within the conditions for a direct download (the direct download switch was turned off after the claim, or the registration of the repository changed); two, there is no need to exchange for an address (the repository is public, or the way of fetching is git in the first place) | Do not stop the task. The same as "direct download failed", handled according to the `fallback` rule: when it falls back to relaying through the control plane, `source.error` in the result is `source_mode_conflict` |
| 422 | `validation_error` | The task id in the path is not a valid id; or no fencing header was sent, or the one sent is not an integer | The same as "direct download failed", handled according to the `fallback` rule |
| 429 | `source_ticket_limit` | The number of times this task may exchange for an address is used up (at most 20 per task) | The same as above; no retry |
| 502 | `upstream_error` | The hosting platform cannot give an address for the moment (rate limiting, failure) | The same as above |
| 503 | `ingress_not_configured` | The control plane has no ingress layer configured, so no address can be given | The same as above |

The worker exchanges for an address once for each fetch of the source and does not keep the address for the next step. Exchanging for the address and the download that follows have a time limit of the worker's own (10 minutes by default). When the time is up and the fetch is not finished, it is handled as "direct download failed".

#### The two ways of fetching

**The archive way** (`method = archive`). The worker sends `GET` to the address (`Accept: application/gzip`) and fetches the tar.gz packed by commit. The shape of the archive, the extraction rules, and the size and time limits are exactly the same as in §3.15 (the content of the repository root at the top level, without `.git`; the same safe extractor is used; 256 MiB compressed, 2 GiB extracted, 200,000 entries). There are also a few constraints that apply to the direct download only:

- Only `https` is used. The address must not carry a user name and password (`https://user:pass@host/…` is rejected).
- The request carries no credential header (no `Authorization`, no `Cookie`): the worker holds no token of the hosting platform. The credential of a private repository is in the query string of the address, so the address is a secret.
- There are at most 3 redirects, and they may only land on **the same hostname**. A redirect to another hostname, or to an address that is not https, counts as a direct download failure. This rule is stricter than the "same site" rule for downloading the action archive (§3.13): when the archive address of the platform redirects to another hostname (for example `github.com/…/archive/…` redirecting to `codeload.github.com`), the control plane has to give the final address directly.
- The archive first lands in the auxiliary directory **outside the task directory** (§5, rule 5). Only after the worker has checked the size, made sure the transfer is complete and made sure it is gzip is the archive handed to the extractor; it is deleted once extracted. An archive above 256 MiB compressed counts as "direct download failed" (not as "the archive is defective" as in §3.15): nothing has been written into the task directory at this point, so there is still time to fall back to relaying through the control plane.

**The git way** (`method = git`, only for public repositories). For a hosting platform that has no archive interface, the worker fetches with the git on the machine:

1. In a temporary directory outside the task directory, `git fetch --depth=1 --no-tags <repository address> <commit>`: fetch only the one commit the task gives (`job.source.sha`, which has to be the full 40-character commit).
2. `git rev-parse --verify <commit>^{commit}` checks that what was fetched is indeed the commit wanted. **A mismatch counts as a failed fetch**: this step fails and does not fall back (see the table below).
3. `git archive --format=tar <commit>` exports it (without `.git`). It is compressed to gzip and handed to the same extractor.

Constraints: the repository address accepts `https` only, with no user name and password and no query string, and the hostname has to be in the allow list as well. **No credential is put into the git address**, so no credential gets into command-line arguments either. git does not read the system-level or user-level configuration of the host (so the credential helper and the proxy of the host user cannot be used). Only https is allowed as a transport, and the redirects of the platform are not followed (git has no setting for "follow redirects to the same hostname only", so none are followed at all. For a repository that the platform redirects, the control plane gives the final address directly; otherwise it is handled as "direct download failed"). When git cannot be found on the machine, it counts as "no usable tool to fetch the source".

Implementation on the Runner side: `internal/task/sourcedirect.go` (direct download). `internal/task/source.go`, which relays through the control plane, and `internal/executor/ciactions_uses.go`, which extracts, are unchanged: fetching the source is still the same interface for an executor.

#### When the direct download fails

| Case | Handling |
|---|---|
| The hosting platform answers 404 / 410 (there is no such commit, or access is no longer allowed); in the git way the commit that was fetched does not match | **This step fails and does not fall back**: consistent with the present behaviour in §3.15, where the control plane answers 4xx. The job conclusion is `failure`, and the result file is written and `/result` is sent as usual. `source.fallback` is `false`, and `source.error` states the reason |
| The hosting platform answers 429 (rate limiting) or 5xx; the hosting platform cannot be reached, or the request times out; a redirect is not allowed; the address is not valid; the hostname of the address is not in the allow list; the archive exceeds the size limit or was not transferred completely; there is no usable tool to fetch the source on the machine (git cannot be found); when exchanging for an address the control plane answers 422 `validation_error`, 429 `source_ticket_limit`, 502 `upstream_error`, 503 `ingress_not_configured`, 409 `source_mode_conflict`, or is unreachable | `fallback = relay`: **fall back to relaying through the control plane**. The worker goes to §3.15 instead, and the job goes on as usual. `source` records `mode: relay`, `method: control` and `fallback: true`, and `error` states the reason for falling back. `fallback = none`: **infrastructure error**, `POST …/fail` (`is_infra_error: true`, §3.8), without touching §3.15 |
| When exchanging for an address the control plane answers 401 / 409 `fencing_conflict` | Handled according to the general rules (invalid credential / stop); no fallback. When the credential sent is the task credential, follow rule 5 of the Runner rules in §3.24 and do not clear the worker identity |

After falling back, the control plane still answers according to the rules of §3.15: when the control plane answers 4xx (the source really does not exist), this step fails as before, and when it answers 5xx or is unreachable, it is an infrastructure error as before. So a task with `fallback = relay` degrades at worst to the behaviour of 1.1 and is never worse: for such tasks the control plane still has to be able to give the source archive as in §3.15.

#### `source` in `/result`

The request body of `POST …/result` (§3.7) has one more optional object. It records how the source of this task was **actually** fetched. From it the control plane works out the ratio of direct downloads to relays, checks the bandwidth account, and knows the reason when the worker has fallen back to relaying:

```json
"source": {"mode": "direct", "method": "archive", "archive_sha256": "<64 位十六进制>", "archive_bytes": 123456, "fallback": false}
```

| Field | Meaning |
|---|---|
| `mode` | The way of fetching actually used: `direct` (fetched directly), or `relay` (relayed through the control plane, including a fallback after a direct download failed) |
| `method` | `archive` (direct download of the archive), `git` (direct shallow fetch with git), `control` (relayed through the control plane, that is, §3.15) |
| `archive_sha256` | Optional. The sha256 of the fetched archive. The worker can compute it only after reading the whole archive. The git way has no archive, so it is not carried |
| `archive_bytes` | Optional. The number of bytes of the archive after compression; not carried in the git way |
| `fallback` | `true` = at least once in this task the direct download failed and the worker fell back to relaying through the control plane |
| `error` | Optional. The reason of the most recent direct download failure (one that fell back, or one that caused a failure): at most 200 characters, **without any address, hostname, credential or query string**, stating the conclusion only ("the hosting platform returned HTTP 429", "the hosting platform cannot be reached") |

- The source is fetched once for each `actions/checkout` in a job: `mode` / `method` / `archive_sha256` / `archive_bytes` record how the **last** fetch was made, `fallback` is `true` as soon as it happened once, and `error` is the reason of the most recent failure.
- A task that has not fetched the source does not carry `source`.
- The request body of `/fail` (§3.8) did not get `source` in this version: when the direct download fails and falling back is not allowed, the reason is written into `error` of `/fail`.

#### Keeping credentials and addresses confidential

The download address exchanged for (and `source.url` in the claim reply, if it carries a credential) **is a secret** and is treated in the same way as `scoped_token` in §5, rule 4:

- It stays in the memory of the Runner process only. It is not written to the task directory, logs or artifacts. The exchanged address is not put into any command-line argument, and the job (steps, environment variables) cannot see it.
- It enters the log redaction table: when this address appears in a log, the hostname and path, and the value of every parameter in the query string, are masked (replaced with `***`; parameter names are not secret and may remain). It is removed from the redaction table when the task ends.
- `source.error` of `/result` and the reasons in logs state the conclusion only, without the address, hostname, credential or query string.
- The address is no longer used after it has expired: the worker exchanges for a new address each time it fetches the source.

#### Version number

This version **is not released on its own**: the protocol version of the Runner is raised to `1.3` together with the task-scoped credentials (§3.24). A Runner that speaks 1.3 registers with `protocol_version: "1.3"` (§3.1) and at the same time has all the optional fields and optional endpoints of this section. The control plane gives instructions for a direct download only when the protocol version the worker registered with is 1.2 or higher. An old worker that speaks 1.1 keeps working with a control plane that sends `source` (it does not recognise the field and relays through the control plane as before).

### 3.24 Task-scoped credentials and the identity channel (added on 12-10, protocol 1.3)

The document version is raised to 1.3, **additions only**: a Runner that speaks 1.0 / 1.1 needs no change, and registration, the claim reply and the task-level endpoints are the same as before. A Runner that speaks 1.3 registers with `protocol_version: "1.3"` (§3.1), and the claim reply has one more item, the **task credential** (`task_credential`). It is valid only for "this one task, this one time it is held", and from then on the task-level requests of this task all use it instead. The long-lived `worker_token` appears in only three places: claim, heartbeat and renewal. This is done so that the long-lived token no longer appears on the code path where a task is executed: if what has been taken is the task credential, it can affect only this one task, and it becomes invalid as soon as the task ends.

The fencing header (`X-Ohpcd-Fencing-Token`) and the agreement in the general rules that "on receiving `409 fencing_conflict`, stop the task and discard the local state" are **kept as they are**. The task credential answers the question "is the one who comes entitled to speak for this task". The fencing header answers the question "would this write overwrite the data of a holder of a newer generation". Both questions have to be asked.

**The new field in the claim reply** (optional; at the same level as `grants`, not inside `task`):

```json
"task_credential": {"token": "<任务级凭据>", "expires_at": "2026-12-11T08:00:00Z"}
```

- `token`: a compact token with the same signing method as `worker_token` and `scoped_token`, signed with the same key of the control plane as well. The three kinds of token are of different types and cannot stand in for one another. The credential states (protected by the signature, so it cannot be changed): type `task`, worker id, tenant id, task id, fencing generation (the same as `lease.fencing_token` in the same reply), issue number, issue time and expiry time. The plaintext appears only in the claim reply and in a heartbeat reply that renews it, and the control plane stores only its digest.
- `expires_at`: the expiry time, a backstop only (see "Validity and renewal" below).
- When it is present: the protocol version the worker registered with is 1.3, and the global switch of the control plane is on (see "Transition agreements and the global switch" below). In other cases the key is absent, and the reply is word for word the same as before.

**Which requests carry which kind of token**:

- Only `worker_token` is accepted, for claim (§3.2), heartbeat (§3.4) and renewal (§3.12). The task credential cannot be used as a worker token. Calling these three endpoints with it gets 401 `auth_invalid_token`.
- Task-level endpoints, where a Runner that speaks 1.3 sends `task_credential` and still sends the fencing header: start execution (§3.3), progress (§3.5), artifact (§3.6), result (§3.7), fail (§3.8), request approval (§3.9), fetch the model key (§3.11), job log (§3.14), fetch the source archive (§3.15), delegate (§3.16), ask a person (§3.17), request approval and release the worker (§3.18), hand back the worker (§3.19), fetch the artifact of a child task (§3.21). The task-level endpoint added by the direct source download of protocol minor version 1.2 (§3.23, merged in separately), namely exchanging for a time-limited download address, is handled according to this rule as well.
- Unchanged: registration uses a ticket. `POST /v1/credentials/resolve` accepts `scoped_token` only. The task credential cannot be exchanged for the plaintext of any credential.

**How the control plane checks**. Every request that carries `task_credential` is judged in the following order, and it is rejected when any step fails:

1. The signature is correct, the type is `task`, and it has not expired;
2. The record of this credential exists and it has not been revoked;
3. The task is still held at this moment by the worker written in the credential, and it is the generation written in the credential;
4. The task id in the request path and the fencing generation in the request header are both the same as written in the credential.

**Replies**:

| Case | Reply |
|---|---|
| Wrong signature, wrong type, not registered, revoked, expired | 401, with the same error codes as for the worker token (`auth_invalid_token` / `auth_token_revoked` / `auth_token_expired`) |
| The credential of one task is used on the endpoint path of another task | 401 `task_credential_mismatch` |
| The credential itself is valid, but the task is no longer held by the worker, the generation has changed, or the fencing generation in the request header does not match the one in the credential | 409 `fencing_conflict` (the same reply as for a lease conflict; the Runner follows the handling in the general rules) |
| The worker is registered as 1.3 and still calls a task-level endpoint with `worker_token` | 401 `worker_token_not_allowed` |

Sending no fencing header is still 422. The control plane does not tell apart details in the reply that could be used for probing, such as "wrong signature" and "not registered", and it does not echo the credential.

**As soon as the task leaves the worker, the credential becomes invalid**, regardless of the expiry time. After the task leaves the worker in any way (reporting a result or a failure, being cancelled, being taken back because the lease expired, handing back the worker, asking a person a question, requesting approval and releasing the worker, being claimed again, or the administrator revoking this worker), using the original credential again gets 401 `auth_token_revoked` or 409 `fencing_conflict`.

Audit: the control plane records three kinds of event. They contain only identifiers, time and the reason, and no credential: `task_credential.issued` (recorded on the task chain), `task_credential.revoked` (task chain) and `task_credential.rejected` (worker chain; for the same credential and the same reason only the first time is recorded).

**Validity and renewal**. Whether a credential can be used is decided by step 3 of the checks above; the expiry time is a backstop only:

- When the task has a deadline (`task.deadline_at`), the expiry time is the earlier of "deadline + 1 hour" and "issue time + limit". When there is no deadline, it is "issue time + limit". The limit is configured on the control plane (`task_credential_ttl_seconds`, environment variable `OHPCD_CONTROL_TASK_CREDENTIAL_TTL_SECONDS`, 24 hours by default).
- When a heartbeat that carries the task id (which still uses `worker_token`) finds that the remaining validity of the credential is less than one third of its own validity, a new one is attached to the reply:

  ```json
  {"lease_expires_at": "...", "renewed": true, "task_status": "running",
   "task_credential": {"token": "<新的任务级凭据>", "expires_at": "..."}}
  ```

  When no renewal is needed there is no `task_credential` key. The Runner switches to the new one as soon as it receives it. The old one remains usable until its own expiry time, and requests in flight do not have to be redone.

**Transition agreements and the global switch**:

- The order of upgrading is control plane first and workers after. Workers that have not been upgraded (registered as 1.0 / 1.1) are not affected and can call task-level endpoints with `worker_token` as usual.
- As soon as the Runner on a worker is upgraded and registers again as 1.3, the task credential is required of it: calling a task-level endpoint with its `worker_token` gets 401 `worker_token_not_allowed`. Registering again needs a ticket issued for this hostname (§3.1). The worker id does not change.
- The global switch `task_credential_enforce` (control plane environment variable `OHPCD_CONTROL_TASK_CREDENTIAL_ENFORCE`, on by default) is for falling back when something goes wrong. After it is turned off, the claim reply no longer carries `task_credential`, the task-level endpoints no longer refuse `worker_token`, and all workers go back to the behaviour of 1.1 and earlier. Task credentials issued before it was turned off remain usable within their validity. So the Runner needs one rule only: **use `task_credential` when the claim reply has it, and `worker_token` when it does not**.
- When the switch is turned on while a task is executing (no credential was obtained at the claim): task-level requests from this worker that carry `worker_token` start to be rejected (401 `worker_token_not_allowed`), and the next heartbeat that carries the task id issues a `task_credential` to make up for it (see rule 5 of the Runner rules below).

**Rules on the Runner side** (protocol 1.3):

1. A Runner that speaks 1.3 sends `protocol_version: "1.3"` at every registration. When the saved registration does not record 1.3, it registers once more according to "The registration has to match the facts" (§5, rule 10).
2. `task_credential` is kept in the memory of the Runner process only: it is not written to the task directory, logs or artifacts, it is added to the log redaction table, and it is cleared when the task ends. **It is not handed to job steps**: job steps still use only the restricted token on the loopback address (§3.16) and cannot see the task credential.
3. Each task remembers its own credential and fencing generation. The task-level requests of this task all carry it, and the fencing header is still sent. Claim, heartbeat (with or without the task id) and renewal still use `worker_token`.
4. When a heartbeat reply has `task_credential`, switch to the new one (including the one issued to make up for it in the case of "the switch is turned on while a task is executing" above).
5. **A 401 is handled according to which kind of token was used this time**:
   - A request sent with `task_credential` gets 401 or 409: stop this task, discard the local state and do not retry (the same as the general rules). **The worker identity must not be cleared and the Runner must not register again because of this**: an invalid task credential does not mean an invalid worker identity.
   - Calling a task-level endpoint with `worker_token` gets 401 `worker_token_not_allowed`: likewise do not clear the worker identity. Send a heartbeat that carries the task id at once, and after obtaining `task_credential`, send the request again with it. When the heartbeat itself gets 409, handle it as a lease that has been lost.
   - Claim, heartbeat or renewal gets 401 (`worker_token` is no longer valid): handle it as before (§5, rule 8).
6. After a task has run job steps and has ended, renew `worker_token` once at once and save the new one (§3.12): an old token taken during the task can therefore be used for 10 minutes at most. A failed renewal does not affect the result the task has already reported. When the renewal chain reaches its limit, register again as in §3.12. Renewal has to be rate limited, and tasks that end one after another do not each need a renewal (the interval is decided by the implementation of the Runner).

**The identity channel on the worker side** (protocol 1.3; implemented by the host application and the Runner at the two ends). The worker token is stored in the system keystore and is no longer written as a file: when the Runner starts, it asks the host application for the token through a dedicated channel and keeps it in memory only.

- **Channel**: when the host application starts the Runner, it creates a pair of AF_UNIX sockets (`socketpair`, byte stream) and passes one end to the Runner as **file descriptor 3**. The host application holds the other end and does not close it while the Runner is running. A pipe is not used: other processes of the same identity (including job processes) can open a pipe again through `/proc/<pid>/fd/<number>`, but not a socket. When the Runner starts a job process, it binds only descriptors 0, 1 and 2, so this channel is not passed to job processes.
- **Messages**: one JSON object per line, one request and one reply, and the reply carries back the same `id`.

  | Sent by the Runner | Reply of the host application |
  |---|---|
  | `{"id":1,"op":"load"}` | `{"id":1,"ok":true,"identity":{…}}`; or `{"id":1,"ok":true,"identity":null}` (no identity yet); or `{"id":1,"ok":false,"error":"…"}` |
  | `{"id":2,"op":"save","identity":{…}}` | `{"id":2,"ok":true}` |
  | `{"id":3,"op":"clear"}` | `{"id":3,"ok":true}` |
  | `{"id":4,"op":"ticket"}` (step 2) | `{"id":4,"ok":true,"ticket":"…"}`; or `{"id":4,"ok":true,"ticket":null}` |

  The fields of `identity` are the same as those in `worker.json` now. The host application stores the whole identity as one entry in the system keystore.

- **Rules**:
  1. When the Runner starts, it first sends `load`. When there is an identity and the registration parameters have not changed, it starts work as usual and does not need to register again.
  2. After a registration or a renewal succeeds, the Runner hands the new identity to the host application through `save`. The host application writes it into the keystore first and then replies.
  3. When the control plane answers 401 for `worker_token`, the Runner has the host application delete the identity through `clear`, and then enters "waiting for a ticket".
  4. Tickets (step 2): when the Runner needs to register, it asks the host application through `ticket`, and the ticket no longer passes through a file on disk. Step 1 is unchanged: the ticket file is deleted at once after the registration succeeds.

- **A few accompanying agreements** (added on 12-10, written from the implementation of the Runner):
  - **The control plane address has changed**: the identity record (`worker.json` in file mode, or the copy handed to the host application to save in channel mode) has one more optional field, `control_endpoint`: the normalised scheme, host and effective port. When the Runner starts, it compares it with the current control plane address, comparing only these three items (case, a trailing slash and an omitted default port do not count as different). When they match, the saved identity is used directly. When they do not match, or when the old record has no such item, file mode does not load the old identity and renames `worker.json` to `worker.json.prev` to keep a copy (only the latest one is kept). Channel mode neither uses nor clears the saved identity. In both modes a ticket is needed to register again. So after a change of control plane, a worker token issued by the old control plane is not carried to the new address.
  - **The ticket file could not be deleted**: when the ticket file cannot be deleted after the registration succeeds, `ticket_file_not_removed` of `ohpcd-runner status --json` is `true` (`ticket_file` is the path of that file). A ticket is for one use. When one is left on disk, the user should be prompted to delete it by hand.
  - **Rate limiting of renewal**: for the renewal after a task that has run job steps ends (item 6 above), each worker does it at most once a minute.
  - **Connection reuse**: connections from the Runner to the control plane are reused when idle (the connection pool holds at most 4 connections, and an idle connection is closed by the worker side after 30 seconds). The Runner still does not read the proxy settings in the environment, and requests that carry credentials do not follow redirects.
  - **When the channel is found closed**: before every claim the main loop first checks whether the channel has broken, and claims no more when it has. When the channel breaks only after the claim request has been sent, the task claimed on that occasion is not started. When the channel breaks, the Runner also writes one `identity_channel_closed` event to standard output (fields `event`, `at`, `worker_id`; written even when `--events` is off). Each job step that ran without the filter gets one `seal_unavailable` event (fields `event`, `at`, `task_id`, `step`, `reason`, `worker_id`). The explanatory text in events is redacted in the same way as the log.
  - **The same task is sent twice** (added on 12-12, written from the implementation of the Runner): when the Runner claims the same task id again while it is executing that task, it does not start a second execution and claims again after one polling interval. It sends no heartbeat this time, and the task is taken back by the control plane when the lease expires and is queued again. The Runner also writes one `duplicate_task` event to standard output (fields `event`, `at`, `task_id`, `task_type`, `error`, `worker_id`).

- **What the Runner does when the channel is closed**: it does not write the token anywhere on disk and does not fall back to saving it in a file. It claims no new task. It finishes the tasks at hand and reports them, and then exits with a dedicated exit code (**exit code 6**, new in 1.3 and used for this one case only; exit code 5 is still "waiting for a ticket"). The host application starts it again, and the interface shows "The identity channel is closed".
- **After the Runner restarts**: the worker token is in the keystore and is not affected. After the Runner starts again, it gets it back by sending `load`. After the renewal chain expires, a ticket is needed as before. Tasks that are being executed are not kept (they are not kept now either): the Runner remembers which tasks are running in memory only, and after a restart the leases of these tasks expire (300 seconds), and the control plane takes them back and queues them again. `task_credential` is likewise in memory only and is not saved.
- **Other state on disk**:

  | State | Handling |
  |---|---|
  | `worker.json` (contains the worker token) | Moved into the keystore and read and written through the channel. When the old file is still there at the first start after the upgrade, the host application reads it, writes it into the keystore and then deletes the old file |
  | `host-id` (the stable identifier of the host) | Kept. It is not a secret. Without it, every start would register as a new worker |
  | Work directory | Unchanged: one per task, cleaned up after the task ends |
  | Runner log file | Unchanged: mode 0600, content redacted; `task_credential` also has to enter the redaction table |
  | Ticket file | Step 1 is unchanged (deleted after the registration succeeds); step 2 changes to being provided through the channel |
  | Renewal chain | Recorded on the control plane. The expiry time and the renewal threshold saved by the Runner go into the keystore together with the identity |
  | Tasks in progress | Not saved (unchanged) |
  | Configuration (control plane address, hostname and so on) | Unchanged |

- **A Runner that does not run inside the host application keeps saving to a file**: a Runner that runs directly on a Linux server has no host application and no such channel, so the identity is still written as the file `worker.json` (file permissions are effective between different users). When the Runner finds at startup that descriptor 3 is a socket, it uses the channel; otherwise it uses the file. A start-up parameter can also state explicitly on which descriptor the channel is. Such a Runner can use the task credential of protocol 1.3 as well (it does not depend on the identity channel).
- **Syscall filter for job processes** (Runner side, accompanying the identity channel): inside the host application, a job process and the Runner have the same application identity, and the job process can read the memory of the Runner process. Keeping the token in memory only does not stop it. So before starting each job step, the Runner first installs a syscall filter on the job process, forbidding `ptrace`, `process_vm_readv`, `process_vm_writev` and `pidfd_getfd` (the last one can take away the file descriptors of another process). When the system does not allow it to be installed, a warning is written, the task is executed as usual, and the status shows that this step ran without the filter. Side effect: debugging tools in a job (debuggers, tools that trace system calls) cannot be used.
- **The Runner process is non-dumpable** (Runner side, accompanying the one above): the syscall filter does not block the path of opening `/proc/<pid>/mem` directly without going through these calls. Other processes of the same user can read the memory of a dumpable process, unless the system has also enabled restrictions such as Yama (there are none on HarmonyOS). So when the `run` subcommand starts, the Runner first makes its own process non-dumpable (`prctl(PR_SET_DUMPABLE, 0)`). From then on processes of the same user cannot open `/proc/<pid>/mem` of the Runner, and cannot open its file descriptors again through `/proc/<pid>/fd` either. Job steps are not affected (they are newly executed process images and are dumpable as usual). The cost is that the Runner itself no longer produces core dump files and a debugger cannot attach to it (when investigating a problem of the Runner itself, use the environment variable `OHPCD_RUNNER_DUMPABLE=1` to turn this measure off). **This measure protects the Runner itself only**: when the host application process and other processes of the same user (a terminal session the user has open, for example) remain dumpable, a job process can still read their memory. The host application holds the worker token, so it should make itself non-dumpable as well (added on 12-10; the implementation on the host application side is the responsibility of the host application).

## 4. Task state machine (control plane side; the part the Runner needs to know)

```
queued ─claim→ claimed ─start→ running ─result→ verifying ─验收通过→ completed
                                          ├─fail→ queued（退避）或 dead_letter
                                          └─ask-approval→ waiting_human ─批准→ running
                                                                        └拒绝→ dead_letter
任何持有租约的状态 ─租约过期→ lease_expired → queued 或 dead_letter
```

Fixed parameters: lease TTL 300 seconds; heartbeat 45 seconds; reaper 45 seconds; `max_attempts` defaults to 3; backoff 30 seconds / 2 minutes / 10 minutes.

**Cancellation (12-07)**. When the control plane cancels a task, there are two cases, according to whether the task has been claimed:

- Not claimed (`queued` / `lease_expired`): goes to `dead_letter` at once.
- Held by a worker (`claimed` / `running` / `verifying` / `waiting_human`): it is only a **request for cancellation**. The lease and the fencing token both stay unchanged, and the heartbeat answers `task_status: cancel_requested` (§3.4). How the task then ends depends on the Runner:
  - The job result is handed in as usual (conclusion `cancelled`): when a cancellation of the task has been requested beforehand, it ends as cancelled whether verification passes or not. The task goes to `dead_letter`, and `error` is the reason given when the cancellation was requested. It does not count as a failed attempt and is not retried. The conclusion of the run is `cancelled`.
  - It goes to `/fail` (`is_infra_error: false`): goes to `dead_letter` as cancelled, without a retry and without counting as a failed attempt.
  - The Runner is unreachable and the lease expires: the task is not dispatched again and goes directly to `dead_letter` as cancelled.
  - The task is still on the worker after the grace period has passed (control plane environment variable `OHPCD_CONTROL_CANCEL_GRACE_SECONDS`, 600 seconds by default): the control plane takes back the lease (the fencing token is increased by one), and heartbeats and write-backs of the Runner get 409 from then on, handled according to the general rules.

When a cancellation is requested, credential grants are not revoked and approval requests are not voided: the wrap-up steps still need them. These are done only when the task ends. The budget circuit breaker is not in this group: it still takes back the lease at once.

**Tasks in a task tree** (12-09, protocol 1.1): `running` has three more places to go, and in all of them the task holds no lease and occupies no worker. Handing back the worker (§3.19), or handing in through `/result` with a delegation that has not ended → `waiting_children`. Asking a person a question or requesting approval (§3.17, §3.18) → `waiting_answer`. When either has a result → `ready_to_resume`; after being claimed it goes back to `claimed` → `running` and resumes with `resume` (§3.20). See §3.22 for details.

## 5. What the Runner side has to do

1. **Heartbeat**: send one every `heartbeat_interval_sec`. Send a heartbeat that carries `task_id` at once after a task has been claimed.
2. **Reconnect with backoff**: when the control plane is unreachable, retry with exponential backoff (1s → 2s → … up to 60s, with jitter) and never give up. A task out of contact for longer than the TTL is reclaimed by the control plane, and the Runner gets 409 after it recovers, handled according to the general rules.
3. **Report the isolation truthfully**: claim `strong` only when there is a kernel-level boundary (bubblewrap / containers on Linux). Otherwise report `workspace` (one-off directory) or `degraded`.
4. **Credentials do not touch the disk**: `worker_token` is stored in the platform keystore (a Runner running inside the host application hands it to the host application to write through the identity channel, §3.24). `scoped_token` and `task_credential` (protocol 1.3) stay in the memory of the process only and are cleared after the task ends. They must not be written to the task directory, logs or artifacts.
5. **One-off directory**: one separate work directory per task, cleaned up after the task reaches a terminal state (by any path). The result of the cleanup is written into the last progress report (`progress.cleaned = true`). The auxiliary directory next to the work directory (the synthesised `/etc`, isolation evidence and the job log) is cleaned up as well.
6. **Do not retry a rejected write**: give up the local state of the task as soon as a 409 is received.
7. **Untrusted code goes only to strong**: a task with `isolation_requirement = strong` cannot be claimed at all by a Runner whose self-assessed level is below strong. The control plane guarantees this. The Runner must not run it at a lower level on its own.
8. **Renew before expiry**: when the remaining validity of the token is < `renew_before_sec`, call §3.12 to renew. After success, save the new token in place of the old one at once (write it into the keystore, §5, rule 4). A 401 from the renewal is handled like any other 401 (register again when there is a ticket; otherwise exit and wait for a ticket to be provided).
9. **The conclusion of an Actions job is written in the result file** (§3.13): a failed step → result file `failure` + `/result`, without calling `/fail`. `/fail is_infra_error=true` is used only when the Runner itself cannot run (a failure of the control plane or no network when fetching the source or downloading an action also counts, see rule 2 under "Execution rules" in §3.13). The content of the result file is put into `result_summary.result` as it is.
10. **The registration has to match the facts**: when the Runner finds at startup that the `task_types` or `isolation_level` in the saved registration no longer match the present state (an upgrade brought a new executor, the configuration was changed, or the host gained or lost the sandbox conditions), it registers again. When there is no ticket, it exits and waits for a ticket to be provided. Starting work with an outdated registration means either claiming no tasks of new types, or claiming tasks it cannot run.
11. **The log of an Actions job is best effort** (§3.14): the complete output of each step is written as a job log, and the file is placed outside the task directory. It is uploaded after the artifact has been uploaded successfully and before `/result`. Neither a log that cannot be written nor one that cannot be uploaded counts as a failure: the job conclusion is reported as usual, and the situation is written into the `job_log` field of the wrap-up progress report.
12. **Downloads are done on the host side only** (§3.13, "uses steps", and §3.15): the source archive and the action archive are both downloaded and extracted by the Runner process outside the sandbox, and then handed to the job through the task directory. The sandbox of strong isolation has no network, and the sandbox must not be relaxed to let the job reach the network. The action address comes from the workflow. It can be accessed only after being put together and checked according to the rules stated in §3.13.
13. **The registration carries the protocol version** (§3.1, protocol 1.1): the registration request carries `protocol_version`. When the saved registration was left by a Runner of an old version, register again, so that the control plane knows that this worker now speaks 1.1.
14. **Heartbeats that carry a task must be frequent** (§3.4, protocol 1.1): while a task is running, the interval between heartbeats that carry `task_id` is at most 10 seconds (when the control plane gives a shorter interval, follow the control plane). The heartbeat of an idle worker is not affected.
15. **Stop after handing back the worker** (§3.22, protocol 1.1): after a question to a person or the handing back of the worker succeeds, the steps after the current one are no longer executed once it has finished running. No result is written back, the concurrency occupancy is released, and the task directory is cleaned up. A 409 afterwards is not handled as a lost lease.
16. **Preparing a resumed run comes before the first step** (§3.20, §3.21, protocol 1.1): fetch `resume` and the artifacts of the child tasks into the task directory. When they cannot be fetched, or `resume` is not valid, not a single step is executed, and it is reported as an infrastructure error.
17. **Steps use the restricted token** (§3.16, protocol 1.1): the task token obtained by a step of `ci.job` can call only `ctx`, `report` and the task tree requests listed in `task_api`, and cannot be exchanged for the plaintext of a credential.
18. **A direct source download is done on the host side only, and a failed fetch falls back according to the rules** (§3.23, protocol minor version 1.2): when the claim reply asks for a direct download (`source.mode = direct`), the Runner fetches from the hosting platform directly outside the sandbox. It uses https only, sends no credential header in the request, does not let redirects leave the same hostname, and lands the archive outside the task directory first and extracts it only after checking it. When the fetch fails, it decides according to the rules of §3.23 whether to fall back to relaying through the control plane (`fallback = relay`) or to report an infrastructure error (`fallback = none`). When the platform answers 404 / 410, this step fails and there is no fallback.
19. **The exchanged download address is a secret, and the result states truthfully how the source was fetched** (§3.23, protocol minor version 1.2): the address exchanged for through `source-ticket` stays in the memory of the process only, enters the log redaction table, is not written to the task directory, logs or artifacts, and does not get into command-line arguments. `/result` carries `source`, and the reason text contains no address and no credential.
20. **The task credential and the identity channel of protocol 1.3** (§3.24): a Runner that speaks 1.3 sends `task_credential` with task-level requests, and still sends `worker_token` with claim, heartbeat and renewal. When a request sent with the task credential is rejected (401 / 409), stop the task, and do not clear the worker identity or register again. When running inside the host application, the worker token is stored and read through the identity channel on descriptor 3 and is not written to a file.
21. **The task directory is the root when reading and writing it** (12-12): the task directory is writable for the job, and the job can put symbolic links in it. When the Runner process reads and writes files in the task directory on the host side (step scripts, file command files, `GITHUB_*` files, action manifests, problem matcher files, artifacts and the result file, putting downloads in place, extraction), it never follows a symbolic link on the path that points outside the task directory. Such a location is handled as a failure of the job (not counted as an infrastructure error), and the description contains only the relative path inside the task directory. The Runner follows only links whose target is written as a relative path. A link whose target is written as an absolute path is handled as pointing outside the task directory. A task id may contain only letters, digits, underscores and hyphens. When a claim reply has a wrongly formed one, the task is not started, and it is reported as an infrastructure error. The task id is not echoed in the description.

## 6. Differences from the technical design

| Technical design | This protocol | Reason |
|---|---|---|
| The claim request carries only capabilities and slots | `isolation_level` is added | Three-level isolation matching, ADR-004 |
| The progress report `/report` carries `stage` and `state_digest` | Simplified to `progress` + `checkpoint_ref` | Migrating checkpoints across workers is left to M1 |
| `PUT .../artifact` is added | In the original design the artifact reference was filled in by the worker itself | Artifacts have to land in storage that the control plane can check, or the verifier cannot read them |
| `POST .../fail` is added | In the original design failures were mixed into result | A failure goes through backoff and re-queue, which is a different path from "waiting for verification" |
| The worker token stays permanently | Valid for 24h and reissued on registration; it can be renewed before expiry (§3.12), and the renewal chain has a limit (30 days by default, configurable) | Shortens the window for leaks; the ticket needed at expiry is a fresh endorsement of the worker |
| Approval is manual approval only | A suspected injection is rejected automatically | Control plane side backstop of SEC-9.5 |
