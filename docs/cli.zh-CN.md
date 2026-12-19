# 命令行参考

[English](cli.md) | [简体中文](cli.zh-CN.md)

本文覆盖 `ohpcd-runner` 二进制的全部子命令、参数、标准输出与退出码。各参数的取值范围、校验规则与平台默认值见[配置参考](configuration.zh-CN.md)。

## 调用规则

| 项 | 约定 |
|---|---|
| 形式 | `ohpcd-runner <子命令> [参数]`。不带子命令：用法写到标准错误，退出码 `2`；子命令不认识：标准错误写 `未知子命令：<名字>` 和用法，退出码 `2` |
| 参数写法 | 由 Go 标准库 `flag` 解析：`-url` 与 `--url` 等价。非布尔参数写 `--url 值` 或 `--url=值`；布尔参数不带值即取真，要取消写 `--json=false` |
| 参数出错 | 写法不对：标准错误写 `ohpcd-runner: <原因>`，退出码 `2`。多出位置参数：写 `多余的参数：…`，退出码 `2` |
| 环境变量 | 多数参数有同义环境变量 `OHPCD_RUNNER_<大写名>`（例外见下表），命令行优先于环境变量，环境变量优先于平台默认值 |
| 敏感值 | 票据与令牌没有命令行参数：票据经 `--ticket-file`、环境变量或身份通道给出；GitHub 的登记令牌经 `github register` 的 `--token-file` 给出 |
| 标准流 | 日志写标准错误（`--log-file` 时改写文件）。标准输出只出结构化结果：`--json`、`--events`、`netcheck` 与 `tasktool` 的应答 |

## 子命令

| 子命令 | 作用 | 联网 | 退出码 |
|---|---|---|---|
| `version`（`-v`、`--version`） | 打印版本、协议、平台默认的隔离级别与能力；`--json` 输出 JSON | 否 | `0` |
| `help`（`-h`、`--help`） | 用法写到标准错误 | 否 | `0` |
| `self-check` | 自评：子进程、状态目录、控制面可达性（给了 `--url` 才探） | 探活时 | `0` 全部通过，`3` 有问题 |
| `status` | 工位状态：控制面地址、主机名、隔离级别、任务类型、工位 id 与令牌到期时间；没有登记时写 `未注册——<原因>`。`--json` 输出同内容的 JSON，其中 `needs_register`、`reason` 说明为什么要重新登记 | 否 | `0` |
| `register` | 用一次性票据登记后退出 | 是 | `0` 成功，其余见下表 |
| `run` | 主循环：登记、续租、认领、执行 | 是 | 见下表 |
| `github register` | 以 GitHub 为任务来源（实验性）：向一个 GitHub 仓库登记 runner，登记结果存进状态目录后退出 | 是 | `0` 成功，其余见下表 |
| `github run` | 以 GitHub 为任务来源：读保存的登记，等待这个仓库的作业并逐个执行，一次一个 | 是 | 见下表 |
| `github forget` | 删除本机保存的 GitHub 登记；GitHub 上的登记还在 | 否 | 没有登记或已删除时为 `0` |
| `tasktool` | 任务进程经本任务的回环接口与控制面通话 | 仅回环 | 见「tasktool」 |
| `netcheck` | 网络自检：根证书、域名解析、TCP 连接、TLS 握手（只握手，不发请求） | 是 | `0` 全通过，`1` 有未通过项，`2` 用法错误 |
| `seal` | 装上系统调用过滤再执行命令：`ohpcd-runner seal [--status-fd 编号] -- <命令> [参数…]` | 否 | `2` 用法错误，`1` 装不上过滤，其余同目标命令 |
| `seal-inner` | 内部子命令，由 `seal` 启动，不对外使用 | 否 | — |

`github` 不带子命令时，标准错误写 `ohpcd-runner github: 缺少子命令（register / run / forget）`；子命令不认识时写 `未知的 github 子命令：<名字>`。两者的退出码都是 `2`。

<!-- 依据 cmd/ohpcd-runner/main.go、cmd/ohpcd-runner/netcheck.go、cmd/ohpcd-runner/github.go、cmd/ohpcd-runner/github_run.go、internal/seal/command.go -->

## 参数

「通用」指 `version`、`self-check`、`status`、`register`、`run` 五个子命令都接受。

| 参数 | 适用 | 环境变量 | 缺省值 | 说明 |
|---|---|---|---|---|
| `--url 地址` | 通用 | `OHPCD_RUNNER_URL` | 空 | 控制面根地址，`run`、`register` 必填，写成 `http(s)://主机[:端口]`。不能带用户名与口令，带了是配置错误 |
| `--allow-insecure-http` | 通用 | `OHPCD_RUNNER_ALLOW_INSECURE_HTTP=1` | 关 | 放行「不在本机的控制面用明文 http」，启动时打一条警告 |
| `--ticket-file 路径` | 通用 | `OHPCD_RUNNER_TICKET_FILE` | 空 | 一次性票据文件，注册成功即删。文件必须是普通文件，不超过 4 KiB；类 Unix 系统上不能让同组与其他用户读写（例如权限 `0600`）。不符合时按没有票据处理：Runner 要求换一张新票据，退出码 `5` |
| `--state-dir 路径` | 通用 | `OHPCD_RUNNER_STATE_DIR` | `/var/lib/ohpcd-runner` | 状态目录：身份文件、主机 id |
| `--work-root 路径` | 通用 | `OHPCD_RUNNER_WORK_ROOT` | 空（即 `<状态目录>/work`） | 每个任务一个一次性目录的根。相对路径按启动 Runner 时的当前目录换成绝对路径 |
| `--hostname 名字` | 通用 | `OHPCD_RUNNER_HOSTNAME` | 空（即 `<前缀>-<稳定 id>`） | 登记用主机名 |
| `--isolation 级别` | 通用 | `OHPCD_RUNNER_ISOLATION` | `auto` | `auto`、`strong`、`workspace`、`degraded`，只能比自评结果往低报 |
| `--executor 类型=命令行` | 通用 | `OHPCD_RUNNER_EXECUTOR` | 无 | 外部执行器，可重复；环境变量用逗号分隔 |
| `--ca-bundle 路径` | 通用 | `OHPCD_RUNNER_CA_BUNDLE` | 空（用系统根证书） | 根证书 PEM 文件 |
| `--log-level 级别` | 通用 | `OHPCD_RUNNER_LOG_LEVEL` | `info` | `debug`、`info`、`warn`、`error` |
| `--base-path 路径` | 通用 | `OHPCD_RUNNER_PATH` | 平台默认值（见配置参考） | 任务子进程的 `PATH` |
| `--task-home 路径` | 通用 | `OHPCD_RUNNER_TASK_HOME` | 空（一次性目录里的 `.home`） | 任务子进程的 `HOME`；只对工作目录后端有效。相对路径按启动 Runner 时的当前目录换成绝对路径 |
| `--memory-max 值` | 通用 | `OHPCD_RUNNER_MEMORY_MAX` | `2G` | 每个任务的内存上限，bwrap 后端使用 |
| `--cpu-quota 值` | 通用 | `OHPCD_RUNNER_CPU_QUOTA` | `200%` | 每个任务的 CPU 上限，bwrap 后端使用 |
| `--tasks-max 数` | 通用 | `OHPCD_RUNNER_TASKS_MAX` | `512` | 每个任务的进程数上限，bwrap 后端使用 |
| `--log-file 路径` | 通用 | 无 | 空（写标准错误） | 日志改写文件，权限 `0600`，按大小轮转 |
| `--log-max-bytes 字节` | 通用 | `OHPCD_RUNNER_LOG_MAX_BYTES` | `5242880`（5 MiB） | 单个日志文件写到这个大小就轮转 |
| `--log-keep 个数` | 通用 | `OHPCD_RUNNER_LOG_KEEP` | `3` | 轮转后保留的旧文件个数 |
| `--json` | 通用 | 无 | 关 | `version`、`self-check`、`status`、`register` 输出 JSON |
| `--step-timeout 时长` | 通用 | `OHPCD_RUNNER_STEP_TIMEOUT` | `900s` | `ci.job` 单步的默认上限 |
| `--external-timeout 时长` | 通用 | `OHPCD_RUNNER_EXTERNAL_TIMEOUT` | `24h` | 外部执行器的整体上限 |
| `--os 标签` | `run`、`register`、`status` | 无 | 平台默认值（见配置参考） | 登记的操作系统标签 |
| `--identity-fd [编号]` | `run`、`register`、`status` | `OHPCD_RUNNER_IDENTITY_FD` | 空（文件模式） | 身份通道模式；不带取值时编号为 `3`，须不小于 `3` |
| `--task-types a,b` | `run`、`register`、`status` | `OHPCD_RUNNER_TASK_TYPES` | 全部可用类型 | 登记的任务类型 |
| `--capabilities a,b` | `run`、`register`、`status` | `OHPCD_RUNNER_CAPABILITIES` | 平台默认值（见配置参考） | 能力标签 |
| `--max-concurrent 数` | `run`、`register`、`status` | `OHPCD_RUNNER_MAX_CONCURRENT` | `1` | 并发槽位，范围 `1` 到 `64` |
| `--source-hosts a,b` | `run` | `OHPCD_RUNNER_SOURCE_HOSTS` | 空（只有内置名单） | 直连取源码时另外允许的主机，写 `主机名[:端口]` |
| `--once` | `run` | 无 | 关 | 领一个任务，跑完就退出 |
| `--events` | `run`、`github run` | 无 | 关 | 状态变化逐行 JSON 写到标准输出 |
| `--drain 时长` | `run` | 无 | `0`（即 `30s`） | 收到 `SIGINT`、`SIGTERM` 后等在跑任务的上限 |
| `--poll-ms 毫秒` | `run` | `OHPCD_RUNNER_POLL_MS` | `2000` | 控制面不支持认领长轮询时两次认领的间隔 |
| `--claim-wait-ms 毫秒` | `run` | `OHPCD_RUNNER_CLAIM_WAIT_MS` | `10000` | 认领长轮询的等待时长，`0` 为关闭 |
| `--task-heartbeat-seconds 秒` | `run` | `OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS` | `0`（即保留环境变量或 `10`） | 任务运行期间心跳间隔的上限 |
| `--artifact-max-bytes 字节` | `run` | `OHPCD_RUNNER_ARTIFACT_MAX_BYTES` | `67108864`（64 MiB） | 产物大小上限 |
| `--job-log-max-bytes 字节` | `run` | `OHPCD_RUNNER_JOB_LOG_MAX_BYTES` | `16777216`（16 MiB） | `ci.actions` 作业日志文件的大小上限 |

`netcheck` 另有一组参数：`--url 地址`（可重复，按控制面地址的规则检查）、`--host 主机名[:端口]`（可重复，缺省端口 `443`）、`--ca-bundle 路径`（缺省取 `OHPCD_RUNNER_CA_BUNDLE`）。

`github` 子命令另有一组参数：

| 参数 | 适用 | 环境变量 | 缺省值 | 说明 |
|---|---|---|---|---|
| `--repo 地址` | `github register` | 无 | 无（必填） | 仓库地址，写成 `https://github.com/<所有者>/<仓库>`；只支持 `github.com` |
| `--name 名字` | `github register` | 无 | 无（必填） | runner 的名字：字母、数字、`_` 与 `-`，在这个仓库里不能重名 |
| `--labels 标签,标签` | `github register` | 无 | 无 | 在 `self-hosted`、系统标签与架构标签之外另外登记的标签；工作流用 `runs-on` 按它们选 runner |
| `--os-label 标签` | `github register` | 无 | 按平台为 `Linux`、`macOS` 或 `Windows`；鸿蒙电脑的构建为 `HarmonyOS` | 系统标签 |
| `--arch-label 标签` | `github register` | 无 | 按平台为 `X64`、`X86`、`ARM64` 或 `ARM` | 架构标签 |
| `--token-file 路径` | `github register` | 无 | 无（必填） | 存放登记令牌的文件：普通文件，不超过 4096 字节，权限 `0600`，只有一行登记令牌；登记成功即删 |
| `--state-dir 路径` | `github register`、`github run`、`github forget` | `OHPCD_RUNNER_STATE_DIR` | `/var/lib/ohpcd-runner` | 状态目录，`github.json` 写进它或从它读出 |
| `--work-root 路径` | `github run` | `OHPCD_RUNNER_WORK_ROOT` | 空（即 `<状态目录>/work`） | 每个作业一个一次性目录的根 |
| `--isolation 级别` | `github run` | `OHPCD_RUNNER_ISOLATION` | 空（即只用工作目录后端） | `auto`、`strong`、`workspace`、`degraded`。没有指定时只用工作目录后端（环境变量设了但是空白也算没有指定），因为作业步骤通常要联网；登记的级别是它在本地如实达到的级别。显式指定的级别高于本地如实达到的级别时是配置错误 |
| `--cancel-grace 时长` | `github run` | 无 | `1m` | GitHub 取消作业之后，收尾步骤还可以运行多久 |
| `--ca-bundle 路径`、`--log-level 级别` | `github register`、`github run` | `OHPCD_RUNNER_CA_BUNDLE`、`OHPCD_RUNNER_LOG_LEVEL` | 同 `run` | 含义同 `run` |
| `--base-path 路径`、`--task-home 路径`、`--memory-max 值`、`--cpu-quota 值`、`--tasks-max 数`、`--job-log-max-bytes 字节` | `github run` | 同 `run` | 同 `run` | 含义同 `run`；`--memory-max`、`--cpu-quota`、`--tasks-max` 在工作目录后端上不生效 |
| `--events`、`--log-file 路径`、`--log-max-bytes 字节`、`--log-keep 个数` | `github run` | 同 `run` | 同 `run` | 含义同 `run`：状态变化逐行写到标准输出（见「事件」），运行记录改写文件 |
| `--json` | `github register`、`github forget` | 无 | 关 | 结果以 JSON 输出 |

`github run` 指定了 `--log-file` 时，运行记录写进文件。退出码不是 `0` 时原因仍写一行到标准错误；正常停止时不写，但没有等到正在运行的作业结束时也写一行。

<!-- 依据 cmd/ohpcd-runner/main.go（newCLI）、cmd/ohpcd-runner/netcheck.go、cmd/ohpcd-runner/github.go、cmd/ohpcd-runner/github_run.go、internal/config/config.go -->

## 事件（`--events`）

每行一个 JSON 对象。公共字段：`event`、`at`。

| `event` | 含义 | 另带的字段 |
|---|---|---|
| `registered` | 工位已登记 | `worker_id`、`hostname`、`isolation` |
| `ready` | 可以认领任务 | `worker_id` |
| `heartbeat` | Runner 的主循环在运转。主循环一转起来写一条，之后每隔 `interval_ms` 毫秒写一条 | `worker_id`、`interval_ms` |
| `token_renewed` | 工位令牌已续期 | `expires_at` |
| `task_started` | 开始执行任务 | `task_id`、`task_type` |
| `task_finished` | 任务已收场 | `task_id`、`task_type`、`outcome`、`is_infra`、`error`、`conclusion`、`cleaned`、`clean_error` |
| `cleanup_pending` | 有任务目录删不掉，删掉或挪到一边之前工位不接新任务 | `task_id`、`path`、`clean_error` |
| `cleanup_set_aside` | 再清 3 轮仍然删不掉的目录已被改名挪到一边，工位恢复接任务；改过名字的目录留在磁盘上，等人工删除 | `task_id`、`path`、`moved_to`、`clean_error` |
| `cleanup_finished` | Runner 的名单上不再有删不掉的目录，工位恢复接任务 | `duration_ms` |
| `auth_lost` | 工位令牌被控制面拒绝 | `error` |
| `stopped` | 主循环已停止 | `error`（排空超时时带，值为 `排空超时`） |
| `seal_unavailable` | 某个作业步骤没能带系统调用过滤运行 | `task_id`、`step`、`reason` |
| `control_unreachable` | 对控制面的调用连续失败满 30 秒 | `error`、`attempts` |
| `control_reachable` | 控制面恢复可达 | `attempts`、`failed_for` |
| `duplicate_task` | 控制面把正在运行的任务又发来一次，Runner 没有重复执行 | `task_id`、`task_type`、`error` |
| `identity_channel_closed` | 身份通道断开 | — |

`task_finished` 的 `outcome` 取 `reported`、`failed`、`lease_lost`、`unreported`、`handed_back`，说的是任务的去向；作业成败另看 `conclusion`。`seal_unavailable`、`identity_channel_closed`、`cleanup_pending`、`cleanup_set_aside` 与 `cleanup_finished` 不带 `--events` 也会写到标准输出。

`task_started` 另带任务的信息：`job_name`、`source`（`control_plane` 或 `github`）、`repository`、`workflow`、`ref`、`sha`、`run_id`、`run_number`、`run_attempt`、`event_name`、`run_url`（这次运行的页面；GitHub 任务来源在知道仓库地址与运行编号时给出）与 `steps_total`。任务来源没有给出的项不带。

任务运行期间，每一步的开始与结束各写一条事件：

| `event` | 含义 | 另带的字段 |
|---|---|---|
| `step_started` | 一步开始 | `task_id`、`task_type`、`step`、`step_index` |
| `step_finished` | 一步结束 | `task_id`、`task_type`、`step`、`step_index`、`conclusion`、`duration_ms` |

`step` 是步骤的显示名，`step_index` 是它在步骤清单里的序号。`ci.actions` 任务的序号与作业日志里的相同：0 是 `Set up job`，工作流里的步骤从 1 起，最后一个是 `Complete job`。`ci.job` 任务的步骤从 1 起。外部执行器只有一步，名字是任务类型。`conclusion` 取 `success`、`failure`、`cancelled`、`timed_out`、`skipped` 之一，GitHub 任务来源也是这套写法。

`heartbeat` 说明 Runner 的主循环还在运转。主循环一转起来写一条，之后每隔 `interval_ms` 毫秒（现在是 30000）写一条，与控制面或 GitHub 连不连得上无关。它只由主循环自己写，主循环卡住时不会有这一条：宿主应用连续几个间隔收不到，就可以按卡死处理。这一条不写进任务的实时记录，也不写进 `runner.log`。

宿主读到不认识的事件与字段时忽略。

`duplicate_task`：同一个任务号已经在运行时，控制面又把它发来一次。Runner 不开始第二个执行体，发这一条事件并记一条告警；这一次不发心跳，隔一个轮询间隔再认领，任务等租约到期由控制面收回。

`task_finished` 的 `cleaned` 说明工位上有没有留下这个任务的目录。任务目录删不掉时，Runner 先把里面各层目录的权限补回来，再快速重试几次（共等待 7 秒），不影响任务的结论；仍然删不掉时 `cleaned` 为 `false`，`clean_error` 给出原因，接着写一条 `cleanup_pending`（`task_id` 只有任务结束留下的目录才带；上一次运行留下的目录不带它）。此后这个工位不认领新任务，心跳里 `cleaning` 为 `true`、`available` 为 `false`，每 30 秒再删一次；再清 3 轮仍然删不掉的目录被改名（新名字以 `leftover-` 开头）挪到一边，Runner 写一条 `cleanup_set_aside`，改过名字的目录留在磁盘上，等人工删除；名单上不再有这样的目录时写一条 `cleanup_finished`，恢复认领。路径与系统报的错也写在 `runner.log` 里，登记进脱敏表的值会遮掉。以 GitHub 为任务来源时只删一次，删不掉只记一条告警，不写这三个 `cleanup_*` 事件。

`github run --events` 写出的是同一种形状，`worker_id` 是登记里的 runner 名字。它用到上表里的 `ready`（第一次连上 GitHub）、`heartbeat`、`task_started`、`task_finished`、`seal_unavailable` 与 `stopped`，另有两种：

| `event` | 含义 | 另带的字段 |
|---|---|---|
| `github_unreachable` | 建会话没有成功，或者取消息出错：每出一次错写一条 | `error`（是哪一步和原因）、`attempts`（到那一刻连续出错的次数） |
| `github_reachable` | 连不上之后恢复 | `attempts`（这一轮连续出错的次数）、`failed_for` |

GitHub 作业的 `task_started` 与 `task_finished` 另带 `job_name`（GitHub 上显示的作业名），`task_type` 是 `ci.actions`，`task_started` 也带上文列出的其余字段；`task_finished` 的 `outcome` 只有 `reported` 与 `unreported` 两种。`conclusion` 用 GitHub 的写法，作业级只会出现四种：`succeeded`、`failed`、`canceled` 与 `abandoned`（作业的租期失效，结果按放弃上报）；`succeededWithIssues` 与 `skipped` 只出现在步骤结果里。`registered`、`token_renewed`、`auth_lost`、`control_unreachable`、`control_reachable`、`duplicate_task` 与 `identity_channel_closed` 只在以控制面为任务来源时出现。`github run` 的 `task_finished` 不带 `cleaned`，也不写 `cleanup_pending` 与 `cleanup_finished`：作业结束时 Runner 只删一次任务目录，删不掉只记一条告警。

### 实时记录

事件只说明状态的变化。要在作业运行时显示它的进度与输出，读这个任务的实时记录：`<状态目录>/jobs/<任务编号>.ndjson`，一行一个 JSON 对象，按发生的先后写。

| `event` | 含义 | 另带的字段 |
|---|---|---|
| `job_started` | 任务开始 | `task_id` 与 `task_started` 事件的字段，另有 `steps`（步骤清单，每项带 `index` 与 `name`） |
| `step_started` | 一步开始 | `step_index`、`step` |
| `output` | 一步到达了一段输出 | `step_index`、`stream`（`stdout` 或 `stderr`）、`text` |
| `output_truncated` | 这个任务的输出到了上限，之后的输出不再记 | `limit_bytes` |
| `step_finished` | 一步结束 | `step_index`、`step`、`conclusion`、`duration_ms` |
| `job_finished` | 任务结束，这是最后一条 | `outcome`、`conclusion`、`is_infra`、`error` |

每条记录开头是 `v`（记录格式的版本，取值 `1`）、`t`（本地时间，毫秒）与 `event`。`text` 是同一步、同一路的上一条记录之后新到的输出；把一步一路的记录依次接起来就是这一路完整的输出。输出在写入之前打过码：Runner 为这个作业登记的密钥值都换成了 `***`。`conclusion` 与 `step_finished` 事件的写法相同，GitHub 任务来源也是。`job_finished` 的 `outcome` 与 `task_finished` 的取值相同。

单个任务的输出至多 2 MiB。记录只留最近 20 个任务、至多 7 天。实时记录只用于显示；完整的内容以控制面或 GitHub 上的作业日志为准。记录的种类与字段以后只会增加，读到不认识的忽略即可。

<!-- 依据 cmd/ohpcd-runner/main.go、cmd/ohpcd-runner/github_run.go、internal/runner/runner.go、internal/ghsource/listener.go、internal/ghjob/ghjob.go、internal/transcript/transcript.go -->

## 退出码

| 退出码 | 含义 | 典型情形 |
|---|---|---|
| `0` | 成功 | `version`、`status`、登记成功、`run` 正常关停、`--once` 的任务已上报且作业结论为 `success`，或任务已交还控制面 |
| `1` | 任务失败，或作业结论不是 `success` | `--once` 领到的任务以失败上报，或任务完成但作业结论不是 `success` |
| `2` | 用法错误 | 参数写法不对、多余的参数、未知子命令、`tasktool` 用法错误或请求体过大 |
| `3` | 基础设施错误，或结果没能上报 | 控制面不可达、认领或执行环节出错、`--once` 没领到任务或任务以基础设施错误结束、排空超时、`self-check` 有问题 |
| `4` | 配置错误 | 缺控制面地址、非本机的控制面用了 http、取值越界、`tasktool` 缺环境变量 |
| `5` | 需要注册票据 | 没有可用身份，也没有可用的一次性票据 |
| `6` | 身份通道断开 | 只在 `--identity-fd` 模式下出现：不再认领新任务，手上的任务跑完并上报之后才退出 |

`github` 子命令用到其中四个退出码：

| 退出码 | `github register` | `github run` | `github forget` |
|---|---|---|---|
| `0` | runner 已登记 | 收到 `SIGINT` 或 `SIGTERM` 后停下，正在运行的作业结束、结果报完之后才退出；等到上限仍没有结束的，也退出，`stopped` 事件带着原因 | 没有登记，或已删除 |
| `2` | 用法错误 | 用法错误 | 用法错误 |
| `3` | GitHub 没有登记成功（例如已有同名的 runner），或登记结果没能保存 | GitHub 不再接受这个 runner：它在仓库里已被删除、登记已被吊销、版本被拒绝，或取消息连续出错到上限；本地出错也是 `3` | 登记文件没能删除 |
| `4` | 输入或本地环境不对：参数、登记令牌文件、状态目录（里面已有一份登记）、根证书包不能用 | 输入或本地环境不对：没有保存的登记、登记文件不能用、根证书包不能用、进程设不成不可转储 | 登记文件读不出来 |

GitHub 不再接受这个 runner 时（它在仓库里被删除、登记被吊销或版本被拒绝），`github run` 退出时会说明需要先执行 `github forget` 再重新登记。

<!-- 依据 cmd/ohpcd-runner/main.go -->

## `tasktool`

只能在任务进程里用：环境里要有 `OHPCD_TASK_API` 与 `OHPCD_TASK_TOKEN`，缺一个即以退出码 `4` 退出。

| 写法 | 作用 |
|---|---|
| `report <progress.json\|-> [--progress '{…}']` | 上报进度 |
| `secret <标签> [--json]` | 按标签换凭证明文，缺省只打印值 |
| `approval <动作> [目标] [--reason 理由]` | 申请人工审批并等待裁决，不设超时 |
| `llm-key [--raw]` | 取模型 key |
| `ctx` | 取任务上下文 |
| `delegate`、`ask`、`request-approval`、`return`，各带 `<body.json\|->` | 任务树请求：请求体原样转给控制面，应答的 `data` 以 JSON 写到标准输出 |

| `tasktool` 的退出码 | 含义 |
|---|---|
| `0` | 成功 |
| `1` | 前五种调用被回环接口以 `400` 拒绝 |
| `2` | 用法错误；任务树请求的请求体过大（应答 `413`） |
| `3` | 前五种调用的其它失败；任务树请求被控制面拒绝（应答带 `X-Ohpcd-Relayed`，错误对象在标准输出） |
| `4` | 缺环境变量；任务树请求遇到的其它非 `200` 应答 |

<!-- 依据 cmd/ohpcd-runner/main.go（cmdTaskTool） -->

## 示例

```bash
ohpcd-runner version
ohpcd-runner self-check --url https://ci.example.com
ohpcd-runner netcheck --url https://ci.example.com --host git.example.com:8443
ohpcd-runner register --url https://ci.example.com --ticket-file /path/to/ticket.txt
ohpcd-runner run --url https://ci.example.com --state-dir /path/to/state --work-root /path/to/state/work --ticket-file /path/to/ticket.txt --events
ohpcd-runner status --json
ohpcd-runner github register --repo https://github.com/<所有者>/<仓库> --name <名字> --labels <标签> --token-file /path/to/registration.token --state-dir /path/to/state
ohpcd-runner github run --state-dir /path/to/state --work-root /path/to/work
ohpcd-runner github forget --state-dir /path/to/state
```

## 相关文档

[配置参考](configuration.zh-CN.md) · [作业运行约定](job-runtime.zh-CN.md) · [部署指南](deployment.zh-CN.md) · [排障](troubleshooting.zh-CN.md) · [协议](../protocol/PROTOCOL.md)（[英文](../protocol/PROTOCOL.en.md)） · [架构](architecture.zh-CN.md) · [设计记录](adr/README.md)（[英文](adr/README.en.md)）
