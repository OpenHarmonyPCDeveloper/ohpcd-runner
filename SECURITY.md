# Security policy

[English](SECURITY.md) | [简体中文](SECURITY.zh-CN.md)

## Supported versions

Only the most recent release of ohpcd-runner receives security fixes.

## Reporting a vulnerability

Report a security problem by email to **goblinrs@foxmail.com**, or through the
private reporting form of this repository ("Security" tab, "Report a
vulnerability").

Please do not open a public issue for a security problem. Include a
description, the affected version or commit, steps to reproduce, and the
impact you believe it has. You can expect an initial reply within 3 working
days. If a fix is warranted, a patch release is issued and the reporter is
credited in the release notes unless they prefer otherwise.

## Scope

Of particular interest for this project:

- any way to obtain, forge or replay a worker credential, registration
  ticket, task-scoped credential or scoped token;
- any way to make a worker execute tasks outside its isolation level, or to
  escape the declared isolation (`strong` / `workspace` / `degraded`);
- any way to inject steps or secrets into a task payload or a workflow file;
- any way to make a job read the runner's own credential files or memory.

Out of scope: issues in third-party dependencies (the Go module has none;
report standard-library issues to the Go project), and findings that require
physical access to an unlocked machine.
