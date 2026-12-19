# Security model

[English](security.md) | [简体中文](security.zh-CN.md)

The two ways of keeping the worker identity, the credentials of the GitHub task source, log redaction, the syscall filter for job processes, and the protection of the Runner process itself.

## Identity-channel mode

The default is file mode: the worker token is in `worker.json` in the state directory. With `--identity-fd` (or the environment variable `OHPCD_RUNNER_IDENTITY_FD`) the Runner is in identity-channel mode: the host application keeps the token in the system keystore, the Runner holds it in memory only, and no file that contains the token is written to disk.

- **Start**: the host application creates a socket pair (a byte stream), passes one end to the Runner as descriptor 3 (or as the number given with `--identity-fd`, which must not be less than 3), and keeps the other end. When the Runner finds that this descriptor is not a socket (a pipe or a regular file, for example), it refuses to start, exits with code 4 and states the reason in the error.
- **Messages**: one JSON object per line, one request and one reply, and the reply carries back the `id` of the request. Four operations: `load` (fetch the saved identity), `save` (hand it to the host application to save), `clear` (delete it) and `ticket` (ask for a one-time registration ticket; the reply is `null` when there is none). A request that gets no reply within 10 seconds has failed. A line longer than 64 KiB has failed.
- **Channel closed**: end of file on read, a failed write, a reply that times out, a reply that is not valid JSON or an `id` that does not match all count as closed. After the channel is closed the Runner claims no new task, and it exits with code 6 after the tasks it holds have finished and reported (event `identity_channel_closed`; the reason is in runner.log).
- **Channel mode does not read `worker.json`**: an identity file of file mode (`worker.json`) that is present in the state directory is left untouched and is not used. When an identity is needed, the Runner asks the host application for a ticket through the channel and registers.
- **The descriptor is not passed to job processes**: in the Runner process the channel is close-on-exec, so no job step and no external executor started by the Runner can see it (there is a test on Linux: in a child process started by the Runner, descriptor 3 is not this channel). A job process cannot open it through `/proc/<Runner pid>/fd` either.
- **In channel mode the ticket is also requested through the channel** (`ticket`): the Runner does not use the ticket file and does not touch any ticket file on disk after registering. `--ticket-file` is not needed and should not be configured.

## Control plane address in the identity record

When the identity is saved (as `worker.json` in file mode, or handed to the host application through `save` on the channel), the control plane it was registered from is recorded as well: `control_endpoint`, written as `scheme://host[:port]` (the scheme and the host are not case-sensitive, and port 443 of `https` and port 80 of `http` are left out).

The control plane address (`--url` / `OHPCD_RUNNER_URL`) must not carry a login name and a password. A form like `http://name:password@host` is a configuration error with exit code 4, because the address goes into logs, events and the identity record.

At startup it is compared with the current `--url`. When only the notation differs (case, a trailing `/`, a port written out or left to its default, an IPv6 address in compressed or expanded form), the two count as the same address, and the saved identity is used directly. When the host, the port or the scheme is actually different, or the record has no such entry, the saved identity is no longer used. The Runner registers again with a ticket, and the reason goes into runner.log and standard error:

- File mode: the saved identity is not loaded, and `worker.json` is renamed and kept as `worker.json.prev` (only the latest copy is kept; it is overwritten at the next rename).
- Channel mode: the identity saved by the host application is not used, and `clear` is not called (it belongs to the host application). The Runner asks the host application for a ticket directly.
- When there is no ticket, the Runner exits with code 5 and waits for the host application to put one in place.

A new registration for any reason (including a worker token that is no longer valid) writes one entry of "需要重新登记工位" with the reason to runner.log and to standard error each.

When the ticket file could not be deleted after a successful registration, `ticket_file_not_removed` in `ohpcd-runner status --json` is `true` (`ticket_file` is the path of that file), and the text output has a notice line. A ticket is for one use, and there is no danger that one left on disk is used again, but the host application should ask the user to delete it by hand. After the ticket file has been deleted, the field returns to `false`.

## Credentials of the GitHub task source

With GitHub as the task source (`github register`, `github run`) the Runner does not use a control plane. The credentials it needs have nothing to do with the worker identity and are kept as follows.

- **Registration token** (one use, valid for one hour): it is accepted from a file only (`--token-file`), never as a command-line argument. The file must be a regular file of at most 4096 bytes without a permission bit for group or others (a file that group or others can read is not read), and it holds the token on one line. It is deleted once the registration has succeeded. When it could not be deleted, the log asks for it to be deleted by hand.
- **Registration and long-lived private key**: at registration only the public key is sent to GitHub. The private key stays on the machine and is stored together with the registration in `github.json` (mode `0600`) in the state directory. The file is written to a temporary file first (a random suffix in the name, mode `0600`, flushed to disk) and is then renamed, so that an interruption does not leave a half-written registration behind. On reading, the file must be a regular file (a symbolic link or a directory is refused) of at most 64 KiB without a permission bit for group or others. Otherwise the registration counts as unusable, and the Runner asks for a new one. The three service addresses in the registration must be `https` (`http` is accepted on the loopback address only, for tests) and must not carry a user name and a password.
- **Registration goes through no third party**: `github register` reads neither the proxy settings of the environment nor HTTP redirects, because the registration token is in the request.
- **The process is made non-dumpable before the registration is read**: on Linux, `github run` first makes itself non-dumpable and then reads the registration (the long-lived private key) into memory. When the setting fails, it does not start (exit code 4). Set `OHPCD_RUNNER_DUMPABLE=1` only when that is explicitly acceptable.
- **Job token**: the token of each job lives in the memory of the Runner only. It is made available to the job through the expression `github.token` and through the built-in `actions/checkout`, and it is registered with the log redactor. The job token, the whole values and the single lines of the variables marked as secret, and the access tokens of the service endpoints in the job message are masked in the job log and in the result file.
- **Step scripts**: a step script, after the expressions have been evaluated, has mode `0600` and is deleted when the step has ended. `--work-root` is created with mode `0700`, so only this user can enter the job directories. A directory that already exists with wider permissions is tightened to `0700` when the Runner starts on Linux; when that fails, the Runner does not start.
- **A job process can read the GitHub registration of this machine**: with the `workspace` backend the job and the Runner are the same system user, so `github.json` (`0600`) does not stop it. This is the same limitation as that of the worker identity file in file mode. Everyone with write access to the repository should therefore be treated as able to use this machine: run the Runner under a dedicated account, and only on repositories you trust. To keep the job processes apart, give `--isolation strong`.
- **Step logs waiting for upload are bounded**: one log is kept in memory up to 4 MiB. Output beyond that is counted and not kept, so the memory of the Runner does not grow with the output of a job.

## Which values are redacted in the log

Before each line of runner.log is written, it passes through the redaction table, and every value in the table is replaced with `***`. In the events on standard output (which the host application can read), the explanatory text (`error`, `reason`, `clean_error`), the paths of directories that could not be removed (`path`, `moved_to`) and the names that come from the task (`step`, `job_name`, `repository`, `workflow`, `ref`, `sha`, `source`, `run_id`, `event_name`, `run_url`) pass through the same table. The other fields are left as they are. The table holds:

- **The worker token** (long-lived). It enters the table when registration succeeds. When a renewal replaces it with a new one, the new one enters the table as well (the old one stays in it).
- **The task credential** (issued per task, short-lived). It enters the table as soon as the claim reply arrives, without waiting for the task to start. A credential obtained through a heartbeat that carries the task ID enters the table in the same way. It is removed from the table when the task ends (result or failure reported, or cancelled), or when the task could not start after being claimed (the identity channel closed).
- **The registration ticket** (one use). It enters the table when the Runner takes it to register and is not removed afterwards (each registration adds one entry).
- **The scoped tokens, the model key and the addresses exchanged for a direct source fetch**. They enter the table when the task starts and are removed when the task ends.
- **The values of the GitHub task source**. The registration token enters the table when the Runner takes it to register. The job token (`github.token`), the whole values and the single lines of the variables marked as secret, and the access tokens of the service endpoints in the job message enter the table when the job starts and are removed when it ends.

These values are not written to the task directory or to artifacts, and they are not handed to job steps. The one exception is the job token of the GitHub task source: the step in which the workflow uses `${{ github.token }}` receives it. Three kinds of file reach disk: the identity file in the state directory in file mode (`worker.json`, and `worker.json.prev`, the copy renamed and kept before a new registration; both have mode 0600. In identity-channel mode the Runner writes neither of the two files), the ticket file given by the host application (read only when it is a regular file of at most 4 KiB whose permissions give nothing to group or others; deleted after a successful registration), and `github.json`, the registration of the GitHub task source (see the previous section). `worker.json` and `github.json` are written to a temporary file with a random name first and then renamed into place, and they are read only when they are regular files with mode `0600`; a symbolic link in their place is not followed.

## Syscall filter for job processes

The `workspace` backend (workers at level `workspace` / `degraded`) has no kernel-level isolation: other processes of the same user can read the memory of a job process and take its file descriptors. On Linux arm64 and x86_64 the Runner installs a syscall filter on **every job step** it starts with the `workspace` backend. The start chain is `Runner → ohpcd-runner seal -- <step command line> → job process`:

- **Blocked calls**: `ptrace`, `process_vm_readv`, `process_vm_writev` and `pidfd_getfd`. When a job process reads the memory of another process or takes the descriptors of another process, the kernel returns `EPERM` in every case. Reading and writing its own files, starting its own child processes and normal network access are not affected. Job processes pass the filter on to their child processes.
- **Handshake**: `seal` installs the filter first, then runs the target command, and writes `+` (installed) through `--status-fd` (3 by default). Only when the Runner has received this byte does it consider that the step runs with the filter. When `seal` itself cannot be started, or when the handshake byte is not written within 10 seconds, the filter counts as not installed.
- **When it cannot be installed**: the step is started again in the original way (without the filter), and a notice is left in three places, so that the steps which ran without the filter can be found afterwards:
  1. a warning in runner.log;
  2. the job log of this step: `ci.actions` writes a `##[warning]` line under this step and records an annotation; `ci.job` appends the notice to the tail of the output of this step when the step fails;
  3. the `seal_unavailable` event on standard output (written even when `--events` is off).
- **Turning it off**: `OHPCD_RUNNER_NO_SEAL=1`. When it is off, and on platforms that are not supported, every step runs in the original way and leaves the three notices above.
- **Not covered**: Linux strong workers (the bwrap backend brings its own namespaces and drops capabilities; nothing is changed) and the handlers of external executors (the host application is responsible for their security itself).

The cost:

- Each job step starts `ohpcd-runner` itself once more (one `exec`, usually a few milliseconds). It is negligible in long jobs and noticeable in jobs with many short steps.
- Tools that need `ptrace` cannot be used in a job step: debuggers (gdb, lldb, the Node inspector / `--inspect`, attaching a debugger to Python other than through pdb), some profilers, and tools that rely on process injection. These tasks should be dispatched to strong workers.
- The filter constrains the job process itself: it cannot use these four calls on other processes, so it cannot read the memory of the Runner and of the host application or take their descriptors. It does **not** limit what other processes do to the job process, and it is not a complete sandbox. The file system, the network and the other system calls are unrestricted, and the isolation levels `workspace` / `degraded` are unchanged. A real kernel boundary still exists only on Linux strong workers (bwrap).
- On x86_64, a program that runs with the i386 (32-bit) or the x32 interface is terminated by the kernel when it makes its first system call (the filter rules recognise only the x86_64 system call numbers; the same call made with other numbers would get past the filter). Such programs cannot run on `workspace` / `degraded` workers.
- **One path the filter does not block**: a job process can open `/proc/<pid>/mem` directly to read the memory of another process without going through these four calls (the kernel checks only whether it is the same user and whether the target process is dumpable; on systems that also enable restrictions such as Yama, it also checks whether the reader is a descendant of the target). The Runner's own process is therefore made non-dumpable in addition (see the next section). The host application and other processes of the same user (a terminal session the user has open, for example) remain readable by a job process as long as they stay dumpable. Only making each of these processes non-dumpable blocks this path.
- **In file mode the worker identity file is readable by the job**: with the `workspace` backend the job and the Runner are the same system user, so `worker.json` (0600) in the state directory does not stop it, and the syscall filter does not cover opening files. To keep the worker token from the job, use identity-channel mode (the token is kept by the host application and the Runner writes nothing to disk) or dispatch such jobs to Linux strong workers. The task credential is only in the memory of the Runner and is not affected by this point. When a task that has run a job step ends, the Runner replaces the worker token with a new one.

## Protection of the Runner process

When the `run` subcommand starts (on Linux), the Runner first makes its own process **non-dumpable** (`prctl(PR_SET_DUMPABLE, 0)`). From then on other processes of the same user, including job processes, cannot open `/proc/<pid>/mem` of the Runner, cannot open its file descriptors again through `/proc/<pid>/fd`, and are denied `ptrace` and `process_vm_readv` as well. The system does not need to enable restrictions such as Yama for this. The worker token and the task credential in the memory of the Runner therefore do not leak through the path described in the previous section.

- Job steps are not affected: they are new process images started by `exec` and are dumpable as usual.
- Cost: the Runner itself no longer produces core dump files, and a debugger cannot attach to the Runner. To debug the Runner itself, use `OHPCD_RUNNER_DUMPABLE=1` (only `1` is accepted) to keep it dumpable.
- When the setting fails, a warning is written and the Runner runs as usual.
