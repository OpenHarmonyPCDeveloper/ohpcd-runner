# Troubleshooting

[English](troubleshooting.md) | [简体中文](troubleshooting.zh-CN.md)

This document is organised by symptom and covers the common failures in each stage of the Runner: startup, registration, network access, task execution, the GitHub task source and isolation. Each entry gives the log keyword as it appears in the code, the cause and what to do. For the meaning of a setting, see the [configuration reference](configuration.md).

## Where the logs are

| How the Runner runs | Where to look |
|---|---|
| Run directly | Standard error; a file when `--log-file` is given |
| Linux `strong` worker | `journalctl _UID=<uid> _SYSTEMD_USER_UNIT=ohpcd-runner.service -f` |
| Simulated HarmonyOS worker | `journalctl -u ohpcd-runner-ohos-sim.service -f` |
| Format of each line | `time level message {JSON fields}`. The time is UTC, the levels are `DEBUG`, `INFO`, `WARN` and `ERROR`, and sensitive values are written as `***` |
| Status and events | `ohpcd-runner status` says whether a new registration is needed; `run --events` (the same for `github run --events`) writes state changes to standard output, one per line |

<!-- Source: cmd/ohpcd-runner/main.go, pkg/logx/logx.go, deploy/strong_worker_host.sh, deploy/ohos_sim_worker_host.sh -->

## Exits at startup

A failure during startup is written to standard error with the line prefix `ohpcd-runner: `. The keywords in the table below are parts of these lines.

| Log keyword (as written) | Cause | What to do |
|---|---|---|
| `配置错误：控制面地址必填：--url 或 OHPCD_RUNNER_URL` | No control plane address was given to `run` or `register` | Add `--url` or the environment variable `OHPCD_RUNNER_URL`. With the install scripts, set `CONTROL_URL` |
| `配置错误：控制面地址不在本机，必须用 https` | The control plane is not on the local host, but the address uses `http` | Use `https` instead. Use `--allow-insecure-http` to allow it only in a test environment in an isolated network |
| `配置错误：控制面地址不合法：...` | The address lacks the scheme or the host name, or the port is wrong | Write it as `http(s)://host[:port]` |
| `配置错误：控制面地址里不能带用户名与口令；...` | The control plane address is written as `http://user:password@host` | Remove the user name and the password from the address and write only `http(s)://host[:port]` |
| `配置错误：本机自评隔离级别只到 ...，不能登记 ...——不得虚报` | The level given with `--isolation` is above the result of the self-check on this host | Lower the level to what the host provides, or leave `--isolation` out for `github run`. For `strong`, complete the conditions as described in [Deployment and integration](deployment.md) |
| `配置错误：主机名缺省值生成失败：...` | `--hostname` was not given, and the host id cannot be generated in the state directory | Check that the state directory exists and that the worker user can write to it |
| `ohpcd-runner: <reason>`, exit code `2` | A flag is written wrongly | Compare with the [command-line reference](cli.md); `ohpcd-runner help` prints the usage |
| `多余的参数：...`, exit code `2` | There are extra positional arguments | Remove the extra arguments |
| `没有读到系统根证书：到控制面的 https 连接会失败` | There is no readable root certificate on the system | Give a PEM file of root certificates with `--ca-bundle` or `OHPCD_RUNNER_CA_BUNDLE` |
| `控制面不在本机，却用着明文 http：...` | A plain connection was allowed with `--allow-insecure-http` | This is the warning that comes with allowing it. Change back to `https` when it can be configured |

Every other message that starts with `配置错误：` comes from a value that is out of range. The message states the allowed range.

<!-- Source: cmd/ohpcd-runner/main.go, cmd/ohpcd-runner/netcheck.go, internal/config/config.go, internal/isolation/select_linux.go -->

## Waiting for a ticket (exit code 5, the service restarts again and again)

| Log keyword (as written) | Cause | What to do |
|---|---|---|
| `需要注册票据：没有一次性票据（--ticket-file / OHPCD_RUNNER_TICKET）` | There is no usable identity and no ticket | Write the ticket to the file that `--ticket-file` points to. The service installed by the install scripts reads `ticket.txt` under the state directory, with the worker user as owner and mode `0600` |
| `需要注册票据：读取注册票据失败：...` | The ticket file cannot be read, or it does not meet the conditions: it is not a regular file (`登记票据文件不是普通文件`), it is larger than 4 KiB (`登记票据文件太大`), or on a Unix-like system group or others may read or write it (`登记票据文件的权限太宽`) | Put the ticket into a regular file of at most 4 KiB with mode `0600`, owned by the account that runs the Runner. Check the path as well |
| `需要注册票据：票据被控制面拒绝（...）` | The ticket is not valid, has expired, or was not issued for this hostname | Issue a new one. When the hostname is already registered with the control plane, the ticket must be issued for this hostname |
| `需要注册票据：工位应用没有经身份通道给出一次性票据` | In identity-channel mode, the host application did not provide a ticket | Check the host application |
| `需要重新登记工位：登记参数已变化（主机名 / OS / 协议版本 / 隔离级别 / 任务类型 / 能力 / 并发）` | One of these registration parameters has changed | Change it back, or register again with a ticket |
| `需要重新登记工位：本工位讲的协议版本变了` | The protocol version of the binary that was installed differs from the one in the saved identity | Register again with a ticket |
| `需要重新登记工位：控制面地址与登记时不一致` | The control plane address has changed | Change it back, or register again with a ticket |
| `需要重新登记工位：工位令牌已过期` | The downtime was longer than the validity of the token | Register again with a ticket |
| `工位身份文件不可用：权限过宽` | The permissions of `worker.json` are wider than `0600` | Change the permissions to `0600` |
| `工位身份文件不可用：不是合法 JSON`, `缺少` | The identity file is damaged | Register again with a ticket |
| `续期链到了上限` | The renewal chain has reached the upper bound set by the control plane | Register again with a new ticket |
| `票据文件删除失败` | Registration succeeded, but the ticket file could not be deleted. `ohpcd-runner status` reports `文件未能删除，请手动清除`, and `ticket-not-removed.json` is left in the state directory | Delete the ticket file by hand |

<!-- Source: internal/runner/runner.go, internal/secrets/store.go, cmd/ohpcd-runner/main.go -->

## Cannot reach the control plane

| Log keyword (as written) | Cause | What to do |
|---|---|---|
| `控制面不可达：` | Name resolution, connection or handshake failed. After the colon come the method, the path and the reason | Run `ohpcd-runner netcheck --url https://ci.example.com` on the worker host as the worker user, and follow the lines of the output that end with `_error` |
| `控制面调用失败` (with the fields `what` and `error`) | A call to the control plane failed | Look at the `error` field |
| `认领失败，退避` (with the field `wait`) | A claim request failed; the Runner waits and tries again | An occasional one recovers by itself. When it keeps occurring, follow the first row |
| `控制面响应不是信封：` | The reply received is not the JSON envelope of the control plane; most likely it is an error page returned by a reverse proxy | Check whether the reverse proxy forwards `/v1/...` to the control plane unchanged |
| `控制面响应读取失败：` | The reply was cut off while being read | The network is unstable. When it keeps occurring, examine the network path |
| `控制面拒绝了工位令牌（401，` | The worker token is no longer valid | The Runner clears the identity and looks for a ticket. It recovers by itself once a ticket is put in place |
| Event `control_unreachable` | Calls to the control plane have failed for 30 seconds in a row | Follow the rows above. The event `control_reachable` is emitted after recovery |
| `task 心跳未送达` | One heartbeat was not delivered while the task was running | An occasional one does no harm. When the loss of contact lasts longer than the lease, the task is reclaimed by the control plane |
| `task 遇到 401：工位令牌失效` | The worker token stopped being valid while the task was running | The task is no longer reported, and the control plane reclaims it when the lease expires. For the cause, follow the row `控制面拒绝了工位令牌` above |
| `task 租约丢失，停止执行并清理本地状态` | A heartbeat got `409`; the control plane has given this task to another worker | Nothing to do |

<!-- Source: pkg/protocol/client.go, internal/runner/runner.go, internal/task/task.go, cmd/ohpcd-runner/netcheck.go -->

## Registration or claim is rejected

| Log keyword (as written) | Cause | What to do |
|---|---|---|
| `控制面拒绝：HTTP <status code> <code>：<description>` | The control plane rejected this request | The status code, the code and the description are given by the control plane; act on them |
| `基础设施错误：注册请求失败：` | The registration request was rejected, or was not sent | Look at the reason that follows; a ticket problem is the common case |
| `重新注册失败，退出` | The new registration after a `401` did not succeed | Act as in the row above |
| `基础设施错误：工位身份保存失败：` | The identity cannot be written to the state directory | Check the owner, the permissions and the free disk space of the state directory |
| `配置错误：--task-types 里的`, `--task-types 把所有任务类型都滤掉了，工位无事可做` | `--task-types` is written wrongly | List only available task types, and leave at least one |
| `配置错误：--source-hosts 里的` | `--source-hosts` contains an IP address or a wildcard | Rewrite it as `hostname[:port]` |

The worker is registered and has been online all along, but the line `领到任务` never appears: there is no error on the Runner side. Whether the isolation requirement of a task matches the level of the worker is decided by the control plane. Check the minimum isolation level of the repository on the control plane side.

<!-- Source: pkg/protocol/client.go, internal/runner/runner.go, internal/config/config.go -->

## Task execution fails

| Log keyword or message (as written) | Cause | What to do |
|---|---|---|
| `步骤 <name> 失败（exit N）` | A step of `ci.job` exited with a code other than `0` | The failure report carries `stdout_tail` and `stderr_tail`. Start with the tail of the output |
| `步骤 <name> 超时（上限 ...）` | A step of `ci.job` exceeded its time limit | Make the step shorter, or raise `timeout_sec` of the step or `--step-timeout` |
| `作业超时（上限 ...）` | The `ci.actions` job exceeded `timeout_sec`, and the conclusion is `timed_out` | Find the step that was stopped in the job log |
| `步骤 <number>（<name>）以退出码 N 失败` | A step of `ci.actions` failed, and the job conclusion is `failure` | The output is in the `stdout_tail` and `stderr_tail` of the step in the result file, and in the job log |
| `找不到 shell 可执行文件：` | The shell that a step of `ci.actions` needs is not on the `PATH` of the task, and the step did not start | Add its directory to `--base-path` |
| `找不到 node：JS 动作` | A JavaScript action needs `node`, and it is not on the `PATH` of the task | Install `node` on the PATH of the worker, or add its directory to `--base-path` |
| `没有 /bin/sh：` | There is no `/bin/sh` on the platform, so no command can be started | This is an infrastructure error. Install `/bin/sh` |
| `外部执行器失败（exit N）：` | The handler of the external executor ended with an exit code other than `0` or `3` | The message is taken from the tail of the standard error of the handler. Fix the handler |
| `外部执行器报告基础设施失败：` | The handler ended with exit code `3` | It is reported as an infrastructure error, and the task is re-queued. Examine the environment the handler depends on |
| `外部执行器没有在标准输出末尾给出结果 JSON` | The output of the handler does not follow the contract | Write a result JSON as the last output on standard output |
| `凭证标签不在本任务的授权范围：` | The job refers to a credential label that the task was not granted | Change the label referred to in the job |
| `作业没有产出声明的文件：` | A declared artifact file does not exist | Check the path where the job writes the artifact |
| `任务要求测试（acceptance.tests.required），但作业没有声明 job.tests.report` | The task requires a test report, and the job does not declare one | Declare `job.tests.report` in the job |
| `操作已被取消：收尾步骤没有在宽限期内结束，已强制停止` | After the cancellation, the wrap-up steps exceeded the grace period | Make the wrap-up steps finish within the grace period, or raise `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` |
| `… 指向了任务目录之外` (preceded by the path relative to the task directory) | The job placed a symbolic link that points outside the task directory. The Runner does not follow such a link | A job failure, not an infrastructure error. Make the target of the link a relative path. A link whose target is an absolute path is treated as pointing outside as well |
| `… 不是普通文件` | The place the Runner wants to read or write is a directory, or the job replaced the file with a named pipe | A job failure. Check the steps of the job that change the task directory |
| `… 的上级不是目录`, `… 没有访问权限（通常是作业改了任务目录里的权限）` | The job replaced a directory level of the task directory with a file, or changed the permissions of a directory | A job failure. Check the steps of the job that change the task directory |
| `GITHUB_PATH 超过 1000 条目录（整个作业累计，文件命令的上限）：这一份不生效`, `PATH 上累计的目录超过 1000 条（上限）` | The directories the job adds to `PATH` have reached the limit | Add fewer directories to `PATH`. Writing the same directory again does not count twice |
| `hashFiles() 读不了目录（…）：…` | A directory that `hashFiles()` has to list cannot be read, for example because the job changed its permissions | The message names only the path relative to the working directory and the cause. Check the steps of the job that change the task directory |

<!-- Source: internal/executor/cijob.go, internal/executor/external.go, internal/executor/ciactions.go, internal/executor/ciactions_action.go, internal/executor/ciactions_hashfiles.go, internal/isolation/types.go, internal/task/task.go -->

## GitHub task source

The messages of `github register` and `github forget` are written to standard error with the line prefix `ohpcd-runner github register：` or `ohpcd-runner github forget：`. `github run` writes its messages to its log, which also goes to standard error. The keywords in the table are parts of these lines.

| Log keyword or message (as written) | Cause | What to do |
|---|---|---|
| `ohpcd-runner github: 缺少子命令（register / run / forget）`, `未知的 github 子命令：...`, exit code `2` | `github` was started without a subcommand or with an unknown one | The subcommands are `github register`, `github run` and `github forget`. See the [command-line reference](cli.md) |
| `--repo、--name、--token-file 都要给`, exit code `2` | One of the three flags that `github register` requires is missing | Give all three |
| `仓库地址要以 https:// 开头`, `仓库地址要指到某个仓库，...`, `暂只支持 github.com 上的仓库` | `--repo` is not the address of a repository on GitHub | Write it as `https://github.com/<owner>/<repository>` |
| `状态目录里已经有一份 GitHub 登记（...）`, exit code `4` | The state directory holds a registration already | Run `github run` with this state directory. To register again, run `github forget` first, and delete the runner that is no longer used on the *Runners* page of the repository |
| `读不到登记令牌文件—— ...`, `登记令牌文件不是普通文件`, `登记令牌文件权限过宽（...），应为 0600`, `登记令牌文件里应当只有一行登记令牌` | The file of `--token-file` is missing, is not a regular file, can be read by others, or holds more than one line | Write the token into a regular file with mode `0600`, on one line. The token is valid for one hour; generate a new one when it has expired |
| `GitHub 上已有同名的 runner` | A runner with this name exists in the repository already | Give another name with `--name`, or delete the old runner on the *Runners* page of the repository |
| `连不上 GitHub（...）—— ...` | GitHub cannot be reached | Check the hosts named in [Deployment and integration](deployment.md) with `ohpcd-runner netcheck --host ...`. When the system has no readable root certificate, give one with `--ca-bundle` |
| `看不懂 GitHub 的应答（...）—— ...` | The reply of GitHub is not in the shape this version expects. GitHub has changed an interface | The message names the method and the path. Report them to the maintainers of the Runner |
| `状态目录里的 GitHub 登记文件不能用：权限过宽（...），应为 0600` | `github.json` can be read by group or others | Change the permissions to `0600` |
| `状态目录里的 GitHub 登记文件不能用：不是合法 JSON`, `...：不是普通文件`, `...：文件过大` | `github.json` is damaged | Run `github forget` and register again |
| `这个登记不是新流程的，不能从取消息服务取任务` | `github.json` was not written by this version of the Runner | Register again |
| `GitHub 上已经没有这个 runner 的登记，需要重新登记`, `GitHub 上的登记已被删除，需要重新登记`, `GitHub 认为这个 runner 的版本太旧，不再派任务给它` | GitHub no longer accepts this registration: the runner has been deleted from the repository, or its version is rejected | Run `github forget` and register again. For the last one, update the Runner first |
| `GitHub 上已经有这个 runner 的会话——可能有另一个 runner 正用着同一份登记在运行` | Another process is running with the same registration | One registration is for one runner. Stop the other process |
| `会话一直冲突，不再重试—— ...`, `换令牌一直出错，不再重试—— ...`, `取消息连续出错 N 次，不再重试—— ...` | `github run` has given up and exits with code `3` | The reason follows the dash. Start it again once the cause is gone; the saved registration is still used |
| `无法把 Runner 进程设成不可转储（...），不启动` | The long-lived private key of the registration could be read from the memory of the Runner process | Look at the reason in the message. Only when this is acceptable for this machine, set `OHPCD_RUNNER_DUMPABLE=1` |
| `工作目录后端：作业进程与 Runner 是同一个系统用户，作业进程读得到本机的 GitHub 登记` | A warning printed at startup: `github run` uses the `workspace` backend | Nothing to do when only workflows you trust run here. Otherwise give `--isolation strong` |
| `Resource not accessible by integration` (in the check-out step on GitHub) | The job token may not read the repository | Add `permissions: contents: read` to the workflow |
| `作业用了执行器还不支持的写法：作业要求在容器里运行（作业容器或服务容器），这台工位不支持容器` | The job asks for a job container or service containers. The job fails in the "Set up job" step on GitHub | Containers are not supported. Change the workflow |
| `作业用了执行器还不支持的写法：第 N 步是后台步骤，执行器还不支持` | The job has a step that runs in the background. The job fails in the "Set up job" step on GitHub | Remove the background step from the workflow |
| `等待正在跑的作业结束没有等到：它的结果可能没有报上去` | `github run` was stopped while a job was running, and the job did not end in time | The job stays without a result on GitHub. Run the workflow again |
| `已清理上一次运行留下的作业` | The previous `github run` was ended while a job was running | This is a notice. Nothing to do |

A job stays queued and does not start, and the log of the Runner says nothing: on GitHub the job is waiting for a runner whose labels match `runs-on`. Check on the *Runners* page of the repository that the runner is shown as idle (it is idle only while `github run` is running), and that every label in `runs-on` is among the labels of the runner. The labels are in the line `开始从 GitHub 取任务` of the log.

<!-- Source: cmd/ohpcd-runner/github.go, cmd/ohpcd-runner/github_run.go, internal/ghsource/register.go, internal/ghsource/listener.go, internal/ghsource/store.go, internal/ghsource/jobconvert.go, internal/ghjob/ghjob.go -->

## Isolation and security

| Log keyword (as written) | Cause | What to do |
|---|---|---|
| `本机没有 /usr/bin/bwrap：按工作目录后端登记` | bubblewrap is not installed | Install bubblewrap. Without it the worker can only register as `workspace` |
| `bwrap 后端初始化失败，按工作目录后端登记：`, `bwrap 自评失败，按工作目录后端登记：` | bwrap cannot be started | Look at the reason after the colon, then run the deploy script again |
| `bwrap 命名空间探针未通过，按工作目录后端登记` | The system does not allow unprivileged users to use namespaces | When the system has this restriction, bwrap needs an exemption of its own (the deploy script writes the AppArmor configuration) |
| `bwrap 自评只到 ...：namespaces=... cgroup_limits=... network_isolated=...` | Not all three conditions for registering as `strong` are met | When `cgroup_limits=false`, the worker user most likely has no user manager of its own. Run `loginctl enable-linger <user>` |
| `沙箱启动失败：` | When a task starts, bwrap or `systemd-run` could not set up the sandbox | It is reported as an infrastructure error, and the task is re-queued. When it keeps occurring, check the three conditions above, and make sure that the service unit has no sandbox option. It is also judged this way when the startup signal from the sandbox cannot be received on this machine, the job exits with 1 and it has itself printed a line that starts with `bwrap: ` |
| `作业步骤没有在系统调用过滤下运行` | A job step could not run under the syscall filter | Look at the `reason` field. The step runs as it would without the filter, and the conclusion of the task is not affected |
| `这一步没有装上系统调用过滤，照原方式运行` | Same as the row above; this sentence is written in the job log | Same as above |
| `身份通道已断开：不再认领新任务` | The host application closed or broke the identity channel | The Runner exits with code `6` after the tasks it holds have finished and reported. Check the host application, then start the Runner again |
| `--identity-fd 指向的不是套接字`, `--identity-fd 指向的描述符不存在` | The descriptor handed to the Runner is not the right one | What is handed in must be one end of a pair of sockets, with a number not less than `3` |
| `已清理上一次运行留下的任务` | The previous run was ended while a task was in progress. This sweep at startup runs on Linux builds only; on other systems the runner does not clean up what an earlier run left behind | This is a notice. Nothing to do. On a system other than Linux, remove what the earlier run left behind by hand |
| `任务已在运行，不重复执行（等租约到期后由控制面收回）` | The control plane has sent a task that is already running again | Nothing to do: the Runner did not run the task again, and the control plane reclaims the task when the lease expires. When it occurs again and again, check the state of this task on the control plane |

<!-- Source: internal/isolation/select_linux.go, internal/isolation/bwrap.go, internal/isolation/seal.go, internal/identchan/fd.go, internal/runner/runner.go, cmd/ohpcd-runner/main.go -->

## Other

| Log keyword (as written) | Cause | What to do |
|---|---|---|
| `***` appears in the log | Secrets and sensitive values are redacted | This is normal |
| `task 作业日志没有上传（不影响任务结论）` | The job log was not written, or was not uploaded | The job conclusion is not affected, and the output tail of each step is still in the result file. Use the `error` field to examine disk and network |
| `续期后的身份保存失败，下个节拍重试` | The renewal succeeded, but the new identity cannot be written to the state directory | Check the free disk space and the directory permissions |
| `task 失败未能上报（控制面不可达 / 令牌失效）——租约到期后由控制面回收` | The task failed, but the report was not delivered | No retry is needed. The control plane reclaims the task when the lease expires |
| `有目录没能清掉：清掉之前工位不接新任务，之后会隔一段时间再清一次`, `目录仍然没能清掉，稍后再清` | After a task ended, its task directory or auxiliary directory could not be removed. Until it is gone the worker takes no new tasks; the Runner tries again every 30 seconds | The line and the event `cleanup_pending` carry the path and the reason. Usually the job has left something in the directory that stops the removal, for example permissions that the Runner cannot restore. After three more rounds without success the directory is set aside (next row). With GitHub as the task source the directory is removed once, and only a warning is logged (`GitHub 作业的任务目录没有清干净`) |
| `目录再清了几轮仍然删不掉：已改名挪到一边，工位恢复接任务...` | The directory could not be removed in three more rounds and was renamed; its new name starts with `leftover-`. It stays on the disk | Make sure nothing in it is needed, then delete it by hand. When even the renaming fails, the line ends with `改名挪到一边也没有做成：清掉之前工位不接新任务`, and the worker takes no tasks until the directory has been removed by hand |
| `旧的身份文件改名留底失败` | After the control plane address changed, the old identity file could not be renamed | Running is not affected. When the state directory cannot be written to, follow the second row above |

<!-- Source: internal/task/task.go, internal/runner/runner.go, internal/runner/cleanup.go, internal/ghjob/ghjob.go, pkg/logx/logx.go -->

## Related documents

[Command-line reference](cli.md) · [Configuration reference](configuration.md) · [Job runtime contract](job-runtime.md) · [Deployment and integration](deployment.md) · [Protocol](../protocol/PROTOCOL.md) ([English](../protocol/PROTOCOL.en.md)) · [Architecture](architecture.md) · [Design records](adr/README.md) ([English](adr/README.en.md))
