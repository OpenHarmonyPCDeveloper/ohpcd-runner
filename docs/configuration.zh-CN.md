# 配置参考

[English](configuration.md) | [简体中文](configuration.zh-CN.md)

本文覆盖 `ohpcd-runner` 的全部配置项：命令行参数与环境变量的对应关系、缺省值、取值范围，状态目录里的文件，运行所需的系统条件，以及同一项在多处出现时的优先级。

## 配置来源与优先级

| 情形 | 规则 |
|---|---|
| 命令行与环境变量 | 命令行优先。解析参数之前先读环境变量 `OHPCD_RUNNER_<大写名>` 作为参数的缺省值 |
| 环境变量与缺省值 | 取值去掉首尾空白，空白视同没有设置。开关类环境变量只认 `1`。整数写得不合法时取缺省值。时长可写成 Go 的时长写法（`900s`、`15m`）或纯数字的秒数 |
| 校验 | 参数解析之后再统一校验；不合法是配置错误，退出码 `4`，错误信息以 `配置错误：` 开头 |
| 隔离级别 | `--isolation` 给的级别只能比启动时自评的结果往低报；高于自评结果是配置错误 |
| 任务心跳间隔 | 实际间隔取「控制面给的间隔、租约时长的三分之一、`--task-heartbeat-seconds`」中最小的一个，下限 `1` 秒 |
| 安装脚本 | 脚本把控制面地址、任务上限等写成服务单元里的 `Environment=OHPCD_RUNNER_…`；重跑脚本会按当时的环境变量重写单元文件 |
| 登记参数 | 主机名、OS、协议版本、隔离级别、任务类型、能力、并发任一项变化，都要带票据重新登记 |

## 参数与环境变量

「越界」一栏为空的项不做范围校验。标注「只认 `1`」的环境变量，写成 `true`、`yes` 都不算打开。

| 参数 | 环境变量 | 缺省值 | 越界与备注 |
|---|---|---|---|
| `--url` | `OHPCD_RUNNER_URL` | 无 | `run`、`register` 必填。写成 `http(s)://主机[:端口]`，末尾的 `/` 被去掉。不能带用户名与口令，带了是配置错误 |
| `--allow-insecure-http` | `OHPCD_RUNNER_ALLOW_INSECURE_HTTP` | 关 | 只认 `1`。控制面主机不是 `localhost` 或回环地址而用 `http` 时，没有它就是配置错误；有它则照常启动并打一条警告 |
| `--ticket-file` | `OHPCD_RUNNER_TICKET_FILE` | 无 | 一次性票据文件的路径。Runner 只在它是普通文件（不跟随符号链接）、不超过 4 KiB、不给组与其他用户权限时才读，否则按需要新票据处理（退出码 5）；注册成功即删 |
| 无 | `OHPCD_RUNNER_TICKET` | 无 | 票据原文，与票据文件二选一 |
| `--state-dir` | `OHPCD_RUNNER_STATE_DIR` | `/var/lib/ohpcd-runner` | 不能为空。Runner 创建它时权限为 `0700` |
| `--work-root` | `OHPCD_RUNNER_WORK_ROOT` | `<状态目录>/work` | Runner 创建它时权限为 `0700`。已存在的目录权限过宽时，Linux 上启动时收紧到 `0700`，收紧不了就不启动 |
| `--hostname` | `OHPCD_RUNNER_HOSTNAME` | `<前缀>-<主机 id>` | 最长 253 个字符。写 `localhost` 等同没写 |
| `--os` | 无 | 平台默认值 | `linux`、`windows`、`macos`、`harmonyos`、`arm`、`container`、`browser` 之一 |
| `--isolation` | `OHPCD_RUNNER_ISOLATION` | `auto` | `auto`、`strong`、`workspace`、`degraded` |
| `--capabilities` | `OHPCD_RUNNER_CAPABILITIES` | 平台默认值 | 不能为空，每项最长 64 个字符 |
| `--task-types` | `OHPCD_RUNNER_TASK_TYPES` | 全部可用类型 | 只能从可用类型里选，至少留一个。可用类型是 `ci.job`、`ci.actions` 与外部执行器的类型 |
| `--max-concurrent` | `OHPCD_RUNNER_MAX_CONCURRENT` | `1` | `1` 到 `64` |
| `--executor` | `OHPCD_RUNNER_EXECUTOR` | 无 | 写成 `类型=命令行`，可重复；环境变量用逗号分隔，写得不合法的一项被忽略。类型最长 64 个字符，命令行最长 4096 字节 |
| `--identity-fd` | `OHPCD_RUNNER_IDENTITY_FD` | 无（文件模式） | 须是 `3` 或更大的整数 |
| `--memory-max` | `OHPCD_RUNNER_MEMORY_MAX` | `2G` | 数字加可选单位 `K`、`M`、`G`、`T`。只有 bwrap 后端使用 |
| `--cpu-quota` | `OHPCD_RUNNER_CPU_QUOTA` | `200%` | 数字加 `%`。只有 bwrap 后端使用 |
| `--tasks-max` | `OHPCD_RUNNER_TASKS_MAX` | `512` | `8` 到 `100000`。只有 bwrap 后端使用 |
| `--base-path` | `OHPCD_RUNNER_PATH` | 平台默认值 | 任务子进程的 `PATH` |
| `--task-home` | `OHPCD_RUNNER_TASK_HOME` | 无 | 设了之后任务的 `HOME` 是这个目录，`TMPDIR` 是它下面的 `tmp`。只对工作目录后端有效 |
| `--ca-bundle` | `OHPCD_RUNNER_CA_BUNDLE` | 无（系统根证书） | 根证书 PEM 文件 |
| `--source-hosts` | `OHPCD_RUNNER_SOURCE_HOSTS` | 无 | 最多 64 项，每项是 `主机名` 或 `主机名:端口`，端口 `1` 到 `65535`。不收 IP 地址与通配符 |
| `--log-level` | `OHPCD_RUNNER_LOG_LEVEL` | `info` | `debug`、`info`、`warn`、`error`，另接受 `warning` |
| `--log-file` | 无 | 无（写标准错误） | 文件权限 `0600`，所在目录权限 `0755` |
| `--log-max-bytes` | `OHPCD_RUNNER_LOG_MAX_BYTES` | `5242880` | `65536` 到 `1073741824`。不大于 `0` 时取缺省值 |
| `--log-keep` | `OHPCD_RUNNER_LOG_KEEP` | `3` | `1` 到 `100` |
| `--step-timeout` | `OHPCD_RUNNER_STEP_TIMEOUT` | `900s` | `1s` 到 `24h`。只影响 `ci.job` |
| `--external-timeout` | `OHPCD_RUNNER_EXTERNAL_TIMEOUT` | `24h` | 不小于 `1s`。只影响外部执行器 |
| `--artifact-max-bytes` | `OHPCD_RUNNER_ARTIFACT_MAX_BYTES` | `67108864` | `1024` 到 `1073741824` |
| `--job-log-max-bytes` | `OHPCD_RUNNER_JOB_LOG_MAX_BYTES` | `16777216` | `65536` 到 `67108864`。不大于 `0` 时取缺省值。只影响 `ci.actions` |
| `--poll-ms` | `OHPCD_RUNNER_POLL_MS` | `2000` | `200` 到 `3600000` |
| `--claim-wait-ms` | `OHPCD_RUNNER_CLAIM_WAIT_MS` | `10000` | `0` 到 `60000`，`0` 表示关闭长轮询 |
| `--drain` | 无 | `0`（即 `30s`） | 只用于 `run`：收到 `SIGINT`、`SIGTERM` 之后等在跑的任务结束的上限，超过以退出码 `3` 退出 |
| `--once` | 无 | 关 | 只用于 `run`：领一个任务，跑完就退出。退出码 `0` 表示任务已上报且作业结论为 `success`，`1` 表示任务失败，`3` 表示没领到任务或任务以基础设施错误结束 |
| `--events` | 无 | 关 | 用于 `run` 与 `github run`：状态变化逐行 JSON 写到标准输出 |
| `--json` | 无 | 关 | `version`、`self-check`、`status`、`register` 改为输出 JSON |
| `--task-heartbeat-seconds` | `OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS` | `10` | `1` 到 `300`。越界时取缺省值，不报错 |
| 无 | `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` | `300` | 超过 `3600`、不大于 `0` 或写得不合法时取缺省值。只影响 `ci.actions` 被请求取消之后的收尾步骤 |
| 无 | `OHPCD_RUNNER_NO_SEAL` | 关 | 只认 `1`。关闭作业步骤的系统调用过滤 |
| 无 | `OHPCD_RUNNER_DUMPABLE` | 关 | 只认 `1`。让 Runner 进程保持可转储，只用于排查 Runner 自身的问题 |

Runner 还读取三个不带前缀的环境变量：`SSL_CERT_FILE`、`SSL_CERT_DIR`（标准库据此改变系统根证书的位置，`netcheck` 会把它们打印出来）与 `XDG_RUNTIME_DIR`（bwrap 后端用它找工位用户的 user manager，缺省是 `/run/user/<uid>`）。`netcheck` 的 `--host` 与 `seal` 的 `--status-fd` 没有环境变量，见[命令行参考](cli.zh-CN.md)。

`github` 子命令同样按这个办法读取各自参数对应的环境变量。`github run` 读取 `OHPCD_RUNNER_STATE_DIR`、`OHPCD_RUNNER_WORK_ROOT`、`OHPCD_RUNNER_ISOLATION`、`OHPCD_RUNNER_PATH`、`OHPCD_RUNNER_MEMORY_MAX`、`OHPCD_RUNNER_CPU_QUOTA`、`OHPCD_RUNNER_TASKS_MAX`、`OHPCD_RUNNER_TASK_HOME`、`OHPCD_RUNNER_JOB_LOG_MAX_BYTES`、`OHPCD_RUNNER_CA_BUNDLE`、`OHPCD_RUNNER_LOG_LEVEL`、`OHPCD_RUNNER_LOG_MAX_BYTES`、`OHPCD_RUNNER_LOG_KEEP`、`OHPCD_RUNNER_NO_SEAL` 与 `OHPCD_RUNNER_DUMPABLE`；`github register` 读取 `OHPCD_RUNNER_STATE_DIR`、`OHPCD_RUNNER_CA_BUNDLE` 与 `OHPCD_RUNNER_LOG_LEVEL`。缺省值有两处不同：`--isolation` 留空，表示没有指定，这时 `github run` 只用工作目录后端，登记它在本地如实达到的级别（`run` 的缺省值是 `auto`）；作业被取消之后收尾步骤的时间由 `github run` 的 `--cancel-grace` 决定（缺省 `1m`），`github run` 不读取 `OHPCD_RUNNER_CANCEL_GRACE_SECONDS`。

<!-- 依据 internal/config/config.go、internal/isolation/bwrap.go、internal/netcheck/netcheck.go、cmd/ohpcd-runner/main.go、cmd/ohpcd-runner/github.go、cmd/ohpcd-runner/github_run.go -->

## 状态目录里的文件

属主都是运行 Runner 的用户。路径相对 `--state-dir`。

| 路径 | 用途 | 权限 |
|---|---|---|
| `worker.json` | 工位身份记录：工位与租户 id、工位令牌、到期时间、心跳与续期参数、主机名与登记参数、控制面地址 | 必须是 `0600`；组或其他用户可读时拒绝使用 |
| `worker.json.<随机串>.tmp` | 写身份记录时先写这个临时文件，再改名覆盖 `worker.json` | `0600` |
| `worker.json.prev` | 控制面地址变化后，旧的身份记录改名留底 | `0600` |
| `host-id` | 稳定的主机 id，12 位十六进制；没有给出 `--hostname` 时用它拼缺省主机名 | `0600` |
| `ticket.txt` | 一次性票据。文件名由 `--ticket-file` 决定，安装脚本用这个名字 | 注册成功即删，属主工位用户，权限 `0600` |
| `ticket-not-removed.json` | 票据文件没能删除时写下的记号：票据路径、出错原因、时间 | `0600` |
| `github.json` | GitHub 任务来源的登记：runner 的编号与名字、仓库、GitHub 各服务的地址，以及这个 runner 的长期私钥；执行过 `github register` 之后才有 | 必须是 `0600`；组或其他用户可读时拒绝使用 |
| `github.json.<随机串>.tmp` | 写登记时先写这个临时文件，再改名覆盖 `github.json` | `0600` |
| `work/` | 任务目录的根。每个任务占 `task-<任务ID>/`（GitHub 任务来源的作业是 `task-gh-<作业编号>/`），旁边另有 `task-<任务ID>.etc/`，任务结束时删除 | `0700` |
| 日志文件及其 `.1`、`.2` 等轮转文件 | 用了 `--log-file` 才有；数字越小越新 | `0600` |
| `.config/systemd/user/ohpcd-runner.service` | 只有安装脚本会创建：用户级服务单元，上一版留作 `.prev` | `0600` |

身份通道模式（`--identity-fd`）下，Runner 不读写 `worker.json`，工位令牌由工位应用保管。

<!-- 依据 internal/secrets/store.go、internal/ghsource/store.go、internal/ghjob/ghjob.go、internal/isolation/workspace.go、internal/isolation/types.go、pkg/logx/rotate.go、deploy/strong_worker_host.sh -->

## 平台默认值

| 项 | 通用构建 | 带 `ohos` 标签的构建 |
|---|---|---|
| `--os` | `linux` | `harmonyos` |
| `--capabilities` | `linux,shell` | `harmonyos,shell` |
| 缺省主机名的前缀 | `runner` | `ohos` |
| `--isolation` 取 `auto` 时的起点 | `workspace` | `degraded` |
| `--base-path` | `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin` | `/usr/local/bin:/bin:/usr/bin:/system/bin:/vendor/bin` |

<!-- 依据 internal/config/defaults_generic.go、internal/config/defaults_ohos.go -->

## 运行所需的系统条件

| 条件 | 要求 | 不满足时 |
|---|---|---|
| 运行身份 | 一个专用的系统用户；作业进程与 Runner 是同一个系统用户 | — |
| 状态目录 | 该用户可写 | `self-check` 的 `state_dir` 一项不通过；保存工位身份时报告基础设施错误 |
| `/bin/sh` | `ci.job`、`ci.actions` 与外部执行器都靠它执行命令 | 自评失败，`self-check` 的结论是「有问题，不能当工位」 |
| 登记为 `strong` | `/usr/bin/bwrap` 与 `/usr/bin/systemd-run` 存在；工位用户有自己的 user manager（`/run/user/<uid>/bus`，需要 `loginctl enable-linger`）；bwrap 的命名空间探针通过 | 只登记为 `workspace`；显式写 `--isolation strong` 时拒绝启动 |
| AppArmor | 系统开了 `kernel.apparmor_restrict_unprivileged_userns=1` 时，要给 bwrap 单独放行 | bwrap 起不了命名空间，自评只到 `workspace` |
| 系统调用过滤 | Linux 的 arm64 或 x86_64 | 作业步骤照原方式运行，并留一条提醒 |
| JS 动作 | 任务的 `PATH` 上有 `node` | JS 动作那一步失败 |
| 网络 | 能主动连到控制面；Runner 不读取 `HTTP_PROXY`、`HTTPS_PROXY`、`NO_PROXY` | 认领与心跳失败 |
| GitHub 任务来源的网络 | 能经 HTTPS 主动连到 `github.com`、`api.github.com`、`codeload.github.com`，以及 GitHub 在登记时给出的 Actions 各服务地址 | `github register` 以退出码 `3` 退出；`github run` 反复重试，连续出错到上限后以退出码 `3` 退出 |

<!-- 依据 internal/isolation/select_linux.go、internal/isolation/bwrap.go、internal/isolation/seal.go、internal/seal/seal.go、pkg/protocol/client.go、internal/ghsource/ghsource.go、internal/ghsource/archive.go、deploy/strong_worker_host.sh -->

## 相关文档

[命令行参考](cli.zh-CN.md) · [作业运行约定](job-runtime.zh-CN.md) · [部署指南](deployment.zh-CN.md) · [排障](troubleshooting.zh-CN.md) · [协议](../protocol/PROTOCOL.md)（[英文](../protocol/PROTOCOL.en.md)） · [架构](architecture.zh-CN.md) · [设计记录](adr/README.md)（[英文](adr/README.en.md)）
