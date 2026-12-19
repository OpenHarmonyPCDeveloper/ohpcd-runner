# Deployment and integration

[English](deployment.md) | [简体中文](deployment.zh-CN.md)

This document describes how to deploy `ohpcd-runner` as a long-running service, or how another program starts it: two ways to install it on Linux, the isolation conditions of a Linux `strong` worker, tickets and registration, connecting to GitHub directly, the network check, integration by starting it from a host process or by packaging it into a HarmonyOS application package, and day-to-day operation. For the meaning of each flag, see the [command-line reference](cli.md) and the [configuration reference](configuration.md).

## Two ways to install

| Way | Script | What you get |
|---|---|---|
| Linux `strong` worker | `deploy/strong_worker_host.sh` | A dedicated system user, bubblewrap and a user-level systemd service. Tasks run in a bubblewrap sandbox and in a scope with resource limits. The sandbox has no network |
| Simulated HarmonyOS worker | `deploy/ohos_sim_worker_host.sh` | A second system user and a system-level systemd service, registered with `os=harmonyos` and isolation level `degraded`. Tasks run on the Linux host itself. It is used to debug jobs when no HarmonyOS PC is at hand |

The two ways do not affect each other: user, state directory and service unit are different for each. Both scripts must be run as `root`, and both may be run again.

## Prerequisites

| Condition | Description |
|---|---|
| Operating system | Linux with systemd. A `strong` worker also needs bubblewrap and `systemd-run` |
| Binary | Build it on a development machine first, then copy it to `/opt/ohpcd-runner/bin/ohpcd-runner` on the worker host, or give the path with `RUNNER_BIN`. The script exits when the binary does not exist |
| Build environment | Go 1.27 or later. There are no other dependencies |
| bubblewrap | The script installs it with `apt-get` when `/usr/bin/bwrap` does not exist. On other distributions install it first and make sure that `/usr/bin/systemd-run` exists. The bwrap backend of the Runner was verified with bubblewrap 0.9.0 |
| Ticket | A one-time registration ticket issued by the control plane. For a first installation, or when the hostname is already registered with the control plane, the ticket must be issued for this hostname |
| Control plane address | The base URL of the control plane. The environment variable `CONTROL_URL` of the script defaults to port `8091` on the loopback address of the local host, which reaches only a control plane on the same host. Write the address as `http(s)://host[:port]` only; it must not carry a user name and a password |

```bash
scripts/build.sh linux-amd64     # output in dist/linux-amd64/, with VERSION and SHA256SUMS
scripts/build.sh linux-arm64
```

<!-- Source: scripts/build.sh, deploy/strong_worker_host.sh, deploy/ohos_sim_worker_host.sh, go.mod -->

## Installation

```bash
# Linux strong worker

sudo CONTROL_URL=https://ci.example.com bash deploy/strong_worker_host.sh
sudo CONTROL_URL=https://ci.example.com TICKET="$(cat ticket-file)" bash deploy/strong_worker_host.sh

# Simulated HarmonyOS worker

sudo CONTROL_URL=https://ci.example.com bash deploy/ohos_sim_worker_host.sh
sudo CONTROL_URL=https://ci.example.com TICKET="$(cat ticket-file)" bash deploy/ohos_sim_worker_host.sh
```

`TICKET` may be left out: after the installation, write the ticket to `ticket.txt` under the state directory (owner is the worker user, mode `0600`). The service restarts again and again until the ticket file is in place. Once it is, the Runner registers and deletes the file. A ticket is used only when the Runner has no usable identity. Do not put the ticket itself on the command line (`TICKET=<ticket>` stays in the shell history): read it from a file as above, or use the `ticket.txt` method.

| Environment variable | Default | Effect |
|---|---|---|
| `CONTROL_URL` | Port `8091` on the loopback address of the local host | Base URL of the control plane. The script writes it into the service unit |
| `TICKET` | None | When given, the ticket is written into the state directory |
| `RUNNER_BIN` | `/opt/ohpcd-runner/bin/ohpcd-runner` | Path of the binary |
| `RUNNER_USER`, or `SIM_RUNNER_USER` for the simulated HarmonyOS worker | `ohpcdrunner`, `ohpcdohossim` | Dedicated system user |
| `STATE_DIR`, or `SIM_STATE_DIR` for the simulated HarmonyOS worker | `/var/lib/ohpcd-runner`, `/var/lib/ohpcd-runner-ohos-sim` | State directory |
| `RUNNER_HOSTNAME`, or `SIM_HOSTNAME` for the simulated HarmonyOS worker | The short hostname of the host, `ohos-sim-01` | Hostname used for registration |
| `ISOLATION`, or `SIM_ISOLATION` for the simulated HarmonyOS worker | `strong`, `degraded` | Isolation level that is registered |
| `SIM_CAPABILITIES` | `harmonyos,shell` | Capability labels of the simulated HarmonyOS worker |
| `SLICE_MEM`, `SLICE_CPU`, `SLICE_TASKS` | `6G`, `600%`, `4096` | Used for the `strong` worker only: limits of the whole slice of the worker user |
| `TASK_MEM`, `TASK_CPU`, `TASK_TASKS_MAX` | `2G`, `200%`, `512` | Used for the `strong` worker only: limits of each task |

## What the scripts create

| Step | `strong` worker | Simulated HarmonyOS worker |
|---|---|---|
| User | The system user `ohpcdrunner`, whose home directory is the state directory and whose shell is `nologin` | The system user `ohpcdohossim`; otherwise the same |
| Directories | The state directory and `work/` with mode `0700`; `.config/systemd/user/` with mode `0755` | The state directory and `work/` with mode `0700` |
| bubblewrap | Installed with `apt-get` when it is missing | Not needed |
| AppArmor | When the system restricts unprivileged user namespaces, `/etc/apparmor.d/ohpcd-bwrap` is written and loaded. It allows bwrap only | Not needed |
| User manager | `loginctl enable-linger`, so that the worker user has its own user manager and tasks can create a scope | Not needed |
| Worker-level limits | Memory, CPU and process limits are set for `user-<uid>.slice` | None |
| Service unit | The user-level `ohpcd-runner.service` | The system-level `ohpcd-runner-ohos-sim.service` |
| Ticket | `ticket.txt` is written when `TICKET` is given | Same as on the left |
| Start | The user-level systemd is reloaded, and the service is enabled and restarted | systemd is reloaded, and the service is enabled and restarted |
| Assertion | The log must contain `隔离后端已选定`, and `"level"` must equal the configured level. Otherwise the script exits with a code other than `0` and prints the rollback command | Same as on the left |

<!-- Source: deploy/strong_worker_host.sh, deploy/ohos_sim_worker_host.sh -->

## Key settings of the service unit

| Setting | `strong` worker (user-level unit) | Simulated HarmonyOS worker (system-level unit) |
|---|---|---|
| Unit file | `<state directory>/.config/systemd/user/ohpcd-runner.service` with mode `0600` | `/etc/systemd/system/ohpcd-runner-ohos-sim.service` with mode `0644` |
| Start command | `ohpcd-runner run --ticket-file <state directory>/ticket.txt` | Additionally `--os harmonyos --capabilities <capabilities> --isolation <level>` |
| Restart | `Restart=always`, `RestartSec=5` | Same as on the left |
| Environment variables passed to the Runner | `OHPCD_RUNNER_URL`, `STATE_DIR`, `WORK_ROOT`, `HOSTNAME`, `ISOLATION`, `MEMORY_MAX`, `CPU_QUOTA`, `TASKS_MAX`, `MAX_CONCURRENT=1`, `LOG_LEVEL=info` | Without `ISOLATION`, `MEMORY_MAX`, `CPU_QUOTA` and `TASKS_MAX`; otherwise the same |
| Hardening options | Deliberately without any sandbox option: options of the mount kind and of the seccomp kind both stop bwrap from creating unprivileged namespaces | `UMask=0077`, `NoNewPrivileges=yes`, `ProtectSystem=strict`, `ProtectHome=yes`, `PrivateTmp=yes`, `ReadWritePaths=<state directory>`, `RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6` |
| Previous unit | Kept as `.prev` before it is rewritten | Same as on the left |

<!-- Source: deploy/strong_worker_host.sh, deploy/ohos_sim_worker_host.sh -->

Why the user-level unit of a `strong` worker has no sandbox option:

**Do not add any sandbox option to this user unit** (`ProtectSystem` / `ProtectHome` / `PrivateTmp` / `RestrictSUIDSGID` / `LockPersonality` / `NoNewPrivileges` / `RestrictNamespaces`). In practice, both kinds stop bwrap from creating unprivileged namespaces. An option of the mount kind makes the unprivileged user manager put the service into a user namespace first (inside which bwrap cannot create its own). An option of the seccomp kind turns on NNP implicitly, and the task process started by `systemd-run --scope` is a child of the Runner and inherits NNP. NNP stops bwrap, at `exec`, from switching to the AppArmor profile that allows userns. The protection comes from the dedicated system user, the state directory with mode 0700, bwrap and the task scope.

## Verification after installation

| Check | How | Expected |
|---|---|---|
| The service runs at the configured level | Read the output of the install script | It ends with `完成：<hostname> 已运行` |
| Registration | `journalctl _UID=<uid> _SYSTEMD_USER_UNIT=ohpcd-runner.service -f`; for the simulated HarmonyOS worker, `journalctl -u ohpcd-runner-ohos-sim.service -f` | The log contains `工位已注册`, and `ticket.txt` in the state directory has been deleted |
| Worker status | Run `ohpcd-runner status` as the worker user | It shows the worker id, the tenant and the token expiry. When it shows `未注册`, the reason is given as well |
| Isolation self-check | `ohpcd-runner self-check` | The last line is `结论：可以当工位` |
| Network | `ohpcd-runner netcheck --url https://ci.example.com` | The last line is `ok=true` |

The log of a user-level unit has to be filtered with `_UID` and `_SYSTEMD_USER_UNIT`; `journalctl -u` does not match it. When you operate the service as the worker user, set `XDG_RUNTIME_DIR=/run/user/<uid>`, for example:

```bash
runuser -u ohpcdrunner -- env XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user restart ohpcd-runner
```

## Upgrade and removal

| Task | How |
|---|---|
| Upgrade | Replace `/opt/ohpcd-runner/bin/ohpcd-runner` with the newly built binary, then run the install script again, or restart the service with the command above |
| Ticket for an upgrade | No ticket is needed when hostname, OS, protocol version, isolation level, task types, capabilities and concurrency are all unchanged. When the protocol version of the new binary differs from the one in the saved identity, the worker has to register again with a ticket |
| Roll back the unit file | Copy `.prev` back to the original file, run `daemon-reload`, then restart the service |
| Remove the simulated HarmonyOS worker | `sudo bash deploy/ohos_sim_worker_host.sh remove` stops the service and deletes the service unit. With `PURGE=1` the state directory and the system user are deleted as well. The script refuses to delete when the state directory is not below `/var/lib/` |
| Remove the `strong` worker | `sudo bash deploy/strong_worker_host.sh remove` stops the service, stops the leftover task scopes and deletes the service unit. The worker user, the state directory and the worker registration are kept, so running the install script again later needs no ticket. With `PURGE=1` the linger setting and the worker-level limits are also removed, and the state directory and the system user are deleted. The script refuses to delete when the state directory is not below `/var/lib/` |
| What remains after removal | Neither install script deletes the binary, the bubblewrap package or `/etc/apparmor.d/ohpcd-bwrap`. They are shared by the Runners on the same host. Delete them by hand when no Runner runs on the host any more |

Removal does not delete the worker registration in the control plane. There the worker shows as offline.

## Requirements when the control plane is not on the local host

| Requirement | Description |
|---|---|
| Protocol | The control plane address must use `https`. Otherwise the Runner exits with a configuration error (exit code `4`). Use `--allow-insecure-http` to allow plain `http` only for tests in an isolated network |
| Certificate | The certificate must be verifiable with the system root certificates of the worker host, or a PEM file of root certificates is given with `OHPCD_RUNNER_CA_BUNDLE`. Write the address with the domain name of the certificate, not with an IP address |
| Path forwarding | The Runner appends `/v1/...` to the address itself. A reverse proxy has to forward these paths unchanged |
| Redirects | The Runner does not follow redirects. The address must be the final one |
| Connection direction | The Runner only connects to the control plane on its own initiative, and the worker needs no inbound port. The Runner does not use `HTTP_PROXY` or `HTTPS_PROXY`, and the worker host must be able to reach the control plane directly |
| Check before installation | Run `ohpcd-runner netcheck --url https://ci.example.com` on the worker host, as the same user that runs the Runner. It only resolves, connects and shakes hands; it sends no request, so it does not check path forwarding or whether the control plane works |
| Install script | Pass the address to the script with `CONTROL_URL`. The script writes it into the service unit as `Environment=OHPCD_RUNNER_URL=…` |

When the control plane issues its certificate with a private CA, the root certificate file is not only given to `netcheck` before the installation. The Runner in the service unit must use it as well. Open the override configuration of the unit as the worker user:

```bash
runuser -u ohpcdrunner -- env XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user edit ohpcd-runner
```

Write the following two lines, save, then restart the service. The root certificate file must be at a location the worker user can read.

```ini
[Service]
Environment=OHPCD_RUNNER_CA_BUNDLE=/etc/ohpcd-runner/ca.pem
```

## Isolation conditions of a Linux strong worker

| Hard condition | Implementation |
|---|---|
| Namespaces | `bwrap --unshare-user/pid/net/ipc/uts --unshare-cgroup-try --cap-drop ALL --disable-userns`. System directories such as `/usr` are bound read-only, `/etc` is synthetic (without the host accounts), and only `/work` (the one-off directory) and `/tmp` (tmpfs) are writable |
| cgroup limits | One `systemd-run --user --scope` per task: `MemoryMax` / `MemorySwapMax=0` / `CPUQuota` / `TasksMax`. Before entering the sandbox, the process in the scope writes the actual cgroup and the limits to an evidence file, which goes into the audit chain with the final progress report |
| Outbound network | `--unshare-net`: the sandbox has loopback only. Until an outbound proxy that allows by domain name is in place, jobs that need the network are not given to strong workers |

The task directory is mounted at `/work` in the sandbox. Paths as the task process sees them (command arguments, paths in environment variables) can only be inside the sandbox, and the host paths as the Runner process sees them do not exist in the sandbox.

The Runner tells a sandbox that could not be set up apart from a job failure by a startup signal from inside the sandbox: a short piece of shell runs first inside the sandbox, writes one byte to file descriptor 3 and then `exec`s the job command (process id, arguments, environment, working directory and standard input and output all stay the same).
A failure after this signal has been received counts as a failure of the job. Lines in standard error that start with `bwrap: ` are then no longer used as evidence, so a job cannot pass itself off as a failed sandbox start by printing such lines.
The job process therefore sees one more open descriptor (number 3). Almost no job is affected by it.
The Runner judges this way only when its startup self-check confirms that the signal can be received. When the signal cannot be received, it falls back to judging by the `bwrap` error lines in standard error, and the description of the self-check says that a `bwrap: ` line printed by the job itself is then still treated as a failure to start the sandbox.
This has been verified with bubblewrap 0.9.0.

## Tickets and registration

Registration: the control plane side issues a ticket to a file, the Runner registers as soon as it reads it, and **the file is deleted once registration succeeds** (a ticket is for one use and is not left on disk).

```bash
# On the control plane side: issue a ticket and write it to a file (see the documentation of the control plane for how to issue one). File mode 0600, owner is the worker user

# Worker host

sudo systemctl --user -M ohpcdrunner@ restart ohpcd-runner   # or wait for Restart=always to do it
```

The worker token is valid for 24 hours and is renewed automatically (protocol §3.12). The renewal chain has an upper bound (`worker_token_max_lineage_days` on the control plane, 30 days by default; 0 means no upper bound), counted from the last registration with a ticket. When the chain has reached its end, a renewal gets 401, and the Runner clears the identity and looks for a ticket: if there is one in `ticket.txt`, it registers again with it (a new chain starts); if there is none, it exits with code 5. `Restart=always` then retries every 5 seconds, and the Runner recovers as soon as a ticket is put in place. **A ticket is consumed only when the Runner has no usable identity**. A ticket put in place while the identity is valid is left as it is (it expires after 60 minutes by default), and a restart does not register with it. To stay online when the chain ends: before the end, issue a ticket whose validity covers the moment the chain ends (give the validity when issuing it) and put it in the file. The Runner continues on its own when the time comes. A restart needs no ticket when the binary has not changed and the registration parameters (hostname / isolation level / task types / capabilities / concurrency) have not changed.

## Simulated HarmonyOS worker

When no HarmonyOS PC is available, a second Runner can be installed on a Linux machine that **registers with the identity of a HarmonyOS worker**: `os = harmonyos`, capabilities `harmonyos,shell`, isolation level `degraded`. These three are the same as those the Runner on a real HarmonyOS PC (built with `-tags ohos`) registers with. It is used to run jobs with `runs-on: [self-hosted, harmonyos]` and to develop and verify features of the Runner and of the control plane. It is not a HarmonyOS device: jobs run on the Linux host itself, `uname -s` in a step shows Linux, and HarmonyOS-specific toolchains and hdc are not present.

- Defaults: system user `ohpcdohossim`, state directory `/var/lib/ohpcd-runner-ohos-sim`, hostname `ohos-sim-01`, binary `/opt/ohpcd-runner/bin/ohpcd-runner` (they can be changed with the environment variables `SIM_RUNNER_USER` / `SIM_STATE_DIR` / `SIM_HOSTNAME` / `RUNNER_BIN` and others). It uses another user, another directory and another unit than the strong worker, and the two do not affect each other.
- The service unit is the system-level `ohpcd-runner-ohos-sim.service`. It runs at the lowest isolation level and creates no task scope, so it can carry the usual hardening options (unlike the user unit above).
- The ticket is issued on the control plane side, in the same way as for a strong worker. The owner of the ticket is given as `ohpcdohossim`, and it is valid for 60 minutes by default.
- One more step on the control plane is needed before it can claim tasks: the minimum isolation level of a repository is `strong` by default, and a HarmonyOS worker (simulated or real) measures `degraded` in its self-check, so it cannot claim. For integration testing, set `min_isolation_level` of that one repository to `degraded` temporarily through `PATCH /v1/repo-access/{repo_id}`, and set it back afterwards.

## Connecting to GitHub directly

With GitHub as the task source the Runner registers with one GitHub repository as a self-hosted runner, and the jobs of the workflows of that repository run on this machine. No control plane takes part. This part is experimental; what has been verified and what has not is in the [architecture](architecture.md) (section 10) and in [known limitations](known-limitations.md).

Anyone who can change a workflow of the repository can run code on this machine. Register with a repository you trust, and give the runner a label of its own so that the workflows of the repository select it only when they name that label.

| Condition | Description |
|---|---|
| Binary | The same binary as for a control plane. No other file is needed |
| Network | This machine reaches `github.com`, `api.github.com`, `codeload.github.com` and the GitHub Actions services over HTTPS. Check the first three with `ohpcd-runner netcheck --host github.com --host api.github.com --host codeload.github.com` |
| Registration token | An administrator of the repository generates it on the page *Settings → Actions → Runners → New self-hosted runner*. It is valid for one hour |
| State directory | A directory of its own for this runner, writable by the user that runs the Runner. Two Runners must not share one work directory: each of them cleans up the task directories left in the work directory at startup |

```bash
# 1. A directory for the registration token, readable by the user that runs the Runner only
install -d -m 0700 /var/lib/ohpcd-runner-github
# Write the token into /var/lib/ohpcd-runner-github/registration.token with an editor (one line only)
chmod 0600 /var/lib/ohpcd-runner-github/registration.token

# 2. Register. The token file is deleted once the registration has succeeded
ohpcd-runner github register --repo https://github.com/<owner>/<repository> --name <name> --labels <label> --token-file /var/lib/ohpcd-runner-github/registration.token --state-dir /var/lib/ohpcd-runner-github

# 3. Wait for jobs and run them, one at a time
ohpcd-runner github run --state-dir /var/lib/ohpcd-runner-github
```

The registration is saved as `github.json` in the state directory and is used until the runner is deleted on GitHub, so `github run` needs no token. After step 2 the runner is listed on the *Runners* page of the repository; after step 3 has started it shows as idle.

A workflow selects this runner with its labels. Without `--labels` a runner has `self-hosted`, the label of its platform (`HarmonyOS` for the build for HarmonyOS PCs, otherwise `Linux`, `macOS` or `Windows`; `--os-label` changes it) and its architecture label (`X64`, `ARM64` and so on). GitHub treats only `Linux`, `Windows` and `macOS` as system labels; `HarmonyOS` is registered as a custom label. With `--labels harmonyos` a step of the workflow selects it like this:

```yaml
jobs:
  build:
    runs-on: [self-hosted, harmonyos]
    permissions: contents: read      # A private repository: without this line check-out fails with 403
    steps:
      - uses: actions/checkout
      - run: |
          make test
        shell: sh                   # On a HarmonyOS PC there is no bash; write shell: sh on the steps
```

- **Supervision**: `github run` exits with `0` after `SIGINT` or `SIGTERM`, after the job that was running has ended and its result has been reported. Exit code `2` and `4` mean that an argument or the local environment is wrong; restarting does not help. Exit code `3` means that GitHub did not accept this runner any more, or that the Runner gave up after too many failed calls; the log says which. When the runner has been deleted from the repository, run `github forget` and register again.
- **Isolation**: `github run` uses the `workspace` backend by default, because job steps usually need the network. A job process then runs as the same system user as the Runner and can read `github.json`. Give `--isolation strong` where job processes must not read it; job steps then have no network. The `workspace` backend registers the level it reaches on this machine, which is `degraded` on a HarmonyOS PC. Do not give `--isolation workspace` there; it is a configuration error. A relative `--work-root` is made absolute against the current directory of the runner at startup.
- **State and log**: `--events` and `--log-file` mean the same for `github run` as for `run`: with `--events`, state changes are written to standard output as one JSON object per line (see the events in the command-line reference); with `--log-file`, the log is written to a file. Use the two when it is embedded in another program that shows its state.
- **Removal**: delete the runner on the *Runners* page of the repository, then run `ohpcd-runner github forget --state-dir <state directory>`. `github forget` deletes `github.json` only; the runner stays registered on GitHub until it is deleted there.

A service unit that runs it:

```ini
[Service]
ExecStart=/opt/ohpcd-runner/bin/ohpcd-runner github run --state-dir /var/lib/ohpcd-runner-github
Restart=on-failure
RestartSec=5
RestartPreventExitStatus=2 4
```

<!-- Source: cmd/ohpcd-runner/github.go, cmd/ohpcd-runner/github_run.go, internal/ghsource/register.go, internal/ghsource/store.go, internal/ghjob/ghjob.go -->

## Network check

When the worker cannot reach the control plane, first run it **on the worker host itself, as the same user that runs the Runner**, and hand the output to the operations team:

```bash
ohpcd-runner netcheck --url https://control.example.com           # Checks the control plane address: name resolution, TCP connection, TLS handshake (handshake only, no request is sent)
ohpcd-runner netcheck --host git.example.com --host mirrors.example.com:8443   # Hosts that a direct source fetch has to reach (default port 443)
ohpcd-runner netcheck --ca-bundle /path/to/ca.pem                 # The same root certificate file as the Runner; defaults to OHPCD_RUNNER_CA_BUNDLE
ohpcd-runner netcheck                                               # Without arguments: only the root certificate part
```

The output has one `key=value` per line. A check that did not pass ends with `_error` and carries the reason. Exit codes: `0` when all pass, `1` when a check did not pass, `2` on a usage error.

| Key | Meaning |
|---|---|
| `system_roots` | Number of system root certificates read by the standard library. `unknown` means that the root certificates are in the system key store and the number cannot be read (Windows, macOS); in that case there is one more line, `system_roots_note` |
| `ssl_cert_file` / `ssl_cert_dir` | Values of the environment variables `SSL_CERT_FILE` / `SSL_CERT_DIR`. `unset` means not set (when set, they move the source of the root certificates elsewhere) |
| `cert_sources` | How many locations provided certificates in total |
| `cert_source_N_path` / `_dir` / `_files` / `_certs` | The Nth source: the path; for a directory, the number of files listed; how many certificates it holds |
| `cert_source_N_error` | This location cannot be read, and the reason |
| `trust` | What the handshake that follows trusts: `system` (the system root certificates) or `ca-bundle` (the file given with `--ca-bundle`) |
| `ca_bundle` / `ca_bundle_certs` / `ca_bundle_error` | The path of the root certificate file and how many certificates it holds. When it cannot be read or holds no certificate, the key is `ca_bundle_error` |
| `roots_ok` | Whether the root certificates the handshake has to trust are available. `false` (a line `roots_ok=没有读到系统根证书...`) means that the `https` connection to the control plane will fail in the handshake; follow the notice and give a root certificate file with `--ca-bundle`. `skipped` means that the number cannot be read and no decision is possible |
| `checks` | How many addresses were checked in total |
| `check_N_kind` / `check_N_target` | The kind of the Nth address (`url` / `host`) and its normalised form (scheme, host and port only) |
| `check_N_error` | The address is not well formed, and the reason (it says only which part is wrong and does not echo the address itself) |
| `check_N_dns` / `check_N_addresses` | The result of name resolution and the number of resolved addresses. When the address itself is written as an IP address, `dns` is `skipped` |
| `check_N_connect` | Whether the TCP connection was established. `skipped` when the previous check did not pass |
| `check_N_tls` | The result of the TLS handshake (for example `ok TLS 1.3`, with the negotiated version). For an `http` address it is `skipped`, and there is one line `check_N_tls_note` |
| `check_N_*_error` | The reason this check did not pass (a timeout says "超时"). When a check did not pass, the checks after it are not run |
| `failed` / `ok` | The number of checks that did not pass and the overall result |

What the self-check does not do: it sends no HTTP request (it does not check paths, forwarding by a reverse proxy, or whether the control plane works), and it does not validate the registration ticket or the token. The handshake verifies with the host name in the address. So when the control plane address is written as an IP address and the certificate is issued for a domain name, both the self-check and the Runner fail in the handshake. The address should be written with the domain name of the certificate.

## Starting from a host process

Start the binary as a child process. It is the same for a Linux service, a container and a desktop application:

1. **Ticket**: issue a one-time ticket on the control plane side (see the documentation of the control plane for how to issue one) and put it into a file provided by the host (a regular file with mode 0600 and at most 4 KiB; the Runner refuses to read anything else and asks for a new ticket, exit code `5`).
2. **Start**: `ohpcd-runner run --url <control plane> --state-dir <dir> --work-root <dir>/work --ticket-file <dir>/ticket --log-file <dir>/logs/runner.log --events`. Give the environment from nothing (the Runner needs only `PATH`; pass none of the `OHPCD_RUNNER_*` variables through). The ticket and the token are not accepted as bare command-line arguments (`argv` is visible to everyone in `ps`). The scheme of `--url`: `http` is enough when the control plane is on the local host (`127.0.0.0/8`, `::1`, `localhost`); otherwise it must be `https`, and the Runner otherwise exits with a configuration error (exit code `4`) without connecting out. When a test environment in an isolated network really needs it, add `--allow-insecure-http` to allow it explicitly (a warning is logged at startup).
3. **Supervision**: exit code `5` means that a ticket is needed (do not restart; replace the ticket file and start again). Restart any other exit with a backoff that starts at 5 s. On `SIGTERM` the Runner drains the running tasks first (they go back to the queue as infrastructure errors and do not count as attempts) and exits after at most `--drain` (30 s by default).
4. **The token is renewed automatically; a ticket is needed only when the renewal chain ends**: the worker token is valid for 24 h. When less than `renew_before_sec` of the server (6 hours) remains, the Runner renews it itself (event `token_renewed`), and no ticket is needed. A person is needed in three cases only: the token has expired (the worker was down for more than 24 h), it was revoked, or the renewal chain has ended (the upper bound is configured on the control plane, 30 days by default). The Runner then clears the identity: it registers again with the ticket file if there is one; if there is none, it exits with code `5`, and a new ticket is put in place before it is started again. A ticket put in place while the identity is valid is not consumed.
5. **A changed registration parameter needs a new registration**: when any of hostname / OS / protocol version / isolation level / task types / capabilities / concurrency changes, `status` reports `needs_register` with the reason. The control plane still holds the old registration, so the worker has to register again with a ticket (`register`, or `run` directly).

What the host has to do: give the configuration through command-line flags or its own configuration (do not pass its own environment variables through to the Runner), watch the ticket file, restart with a backoff, and drain before exiting. The Runner deletes the ticket file once registration has succeeded.

## Packaging into a HarmonyOS application package

On a HarmonyOS PC the Runner is an embedded executable of the application, started as a child process by the host application. Build and sign it with `scripts/build.sh ohos --sign` (self-signed for debuggable development builds; signed with a certificate for release packages, see [development](development.md)). The platform defaults of this build are `os=harmonyos`, capabilities `harmonyos,shell` and isolation level `degraded`. The host hands the ticket to the Runner through a file, and the worker token can be kept by the host application through the identity channel (`--identity-fd`).

To put the binary into an application module (API 24 and later):

1. **Placement**: put the signed ELF at `libs/arm64-v8a/ohpcd-runner/ohpcd-runner` in the module.
2. **Declaration**: `module.json5`
   ```json5
   "compressNativeLibs": false,
   "executableBinaryPaths": [{ "path": "libs/arm64-v8a/ohpcd-runner/ohpcd-runner" }],
   "requestPermissions": [
     { "name": "ohos.permission.INTERNET" },                 // Must match the .permission section of bin
     { "name": "ohos.permission.ALLOW_EXTERNAL_NATIVE_CODE" } // Required for running the embedded executable
   ]
   ```
3. **Packaging**: in the module-level `build-profile.json5`, at the **top level**, `buildOption.nativeLib.collectAllLibs: true`. (When it is written into `buildOptionSet`, the default build silently skips it: the .so files still go into the package, all bin files are lost, and the build still succeeds.)
4. **Start**: after installation the binary is at `/data/storage/el1/bundle/libs/arm64/ohpcd-runner/ohpcd-runner` (the ABI is normalised, without `-v8a`; probing both candidate paths is the safest). It is started directly by the main process of the application. The bundle directory is read-only, so state, logs and task directories all go into the application sandbox.

In the build script this step must be **idempotent, stop on failure, and assert after packaging**: rebuild only when the source fingerprint has changed (signing produces different bytes every time, and a rebuild means clearing the cache and repackaging everything); abort when embedding fails; after packaging, assert that the HAP contains the Runner ELF and that `module.json` declares it, and do not install the package unless both hold.

## Day-to-day operation

```bash
ohpcd-runner self-check                       # Isolation self-check; the last line is the conclusion. --json prints JSON, --url adds a probe of the control plane
ohpcd-runner status                           # Identity and configuration (the token is not printed)
journalctl _UID=<uid> _SYSTEMD_USER_UNIT=ohpcd-runner.service -f   # As root: the log of the worker user's service (a user unit has no system unit name, so -u does not match it)
XDG_RUNTIME_DIR=/run/user/<uid> journalctl --user -u ohpcd-runner -f  # As ohpcdrunner
runuser -u ohpcdrunner -- env XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user restart ohpcd-runner
```

Log: one entry per line in the form `time level message {fields}`; sensitive values are all redacted as `***`.

## Related documents

[Command-line reference](cli.md) · [Configuration reference](configuration.md) · [Job runtime contract](job-runtime.md) · [Troubleshooting](troubleshooting.md) · [Protocol](../protocol/PROTOCOL.md) ([English](../protocol/PROTOCOL.en.md)) · [Architecture](architecture.md) · [Design records](adr/README.md) ([English](adr/README.en.md))
