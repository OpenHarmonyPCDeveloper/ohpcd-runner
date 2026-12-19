# OHPCD Runner 架构

[English](architecture.md) | [简体中文](architecture.zh-CN.md)

本文描述 OHPCD 的工位执行端（Runner）。文中的路径相对于仓库根目录，`protocol/PROTOCOL.md` 按章节号引用。

## 1. 概览

Runner 是一个静态链接的二进制程序，用 Go 写成，只用标准库。它连接控制面（control plane），认领任务，在工位（worker）声明的隔离级别（isolation level）内执行，再把结果、日志和产物交回。同一份代码既可以作为 Linux 服务运行，也可以作为宿主应用（host application）的子进程运行，或者打进鸿蒙应用包。

它有两个任务来源（task source）。以控制面为来源时，Runner 讲 runner-protocol。以 GitHub 为来源（实验性）时，Runner 向一个 GitHub 仓库登记成自托管 runner，作业直接从 GitHub 领取（第 10 节）。

| 组成部分 | 所在位置 | 职责 |
|---|---|---|
| 控制面 | 独立的服务，不在本仓库里 | 给任务排队，决定哪个工位可以认领，签发凭据，保存结果。控制面一侧的验收服务（verifier）根据上报的结果写入 `completed` 或 `failed`（ADR-002）。 |
| Runner | 本仓库 | 登记工位，认领任务，启动作业进程（job process），上报 |
| 作业进程 | Runner 经隔离后端（isolation backend）启动的子进程 | 执行一个任务的步骤 |
| 代码托管平台（code hosting platform） | 外部服务 | 提供源码包与动作包，由 Runner 在宿主侧下载 |
| GitHub | 外部服务 | 以 GitHub 为任务来源时：登记、分发作业的消息队列、作业详情、步骤状态、日志与结果 |

| 设计目标 | 代码如何保证 |
|---|---|
| 只主动出站 | 发往控制面的每一个请求都由 Runner 经 `pkg/protocol.Client` 发出。Runner 唯一的监听是 `127.0.0.1` 上的回环任务接口（`internal/task/taskapi.go`）。 |
| 不自证 | Runner 上报结果摘要与产物，`completed` 由验收服务写入（ADR-002）。 |
| 隔离级别来自实测 | 级别取自启动时后端的自评。配置的级别高于实测时按配置错误处理（`internal/isolation/select_linux.go`）。 |
| 凭据都是短期的 | 一次性票据（one-time ticket），24 小时有效并在有上限的链上续期的工位令牌（token），以及每个任务各有一枚的凭据（credential）（`internal/runner/runner.go`、`internal/task/credential.go`）。 |
| 被拒的写操作不重试 | `pkg/protocol.Client` 不自动重试。HTTP 409 会结束任务，本地的状态随之丢弃（`internal/task/task.go`）。 |

代码里写明的非目标：

- 在容器里运行作业，Docker 动作，本地的 JavaScript 动作，以及 `shell: cmd`。声明了容器的作业在「Set up job」这一步失败（`internal/executor/ciactions.go`、`ciactions_container.go`）。
- 决定工位属于哪个组，或者哪个工位拿到哪个任务（ADR-006，`protocol/PROTOCOL.md` §3.2）。
- 验收结果。Runner 只核对自己在本地能观察到的条件（见第 3 节）。

```mermaid
flowchart TD
  A["凭票据登记"] --> B["认领：任务、租约、凭据授权"]
  B --> C["开始执行，随后带任务编号心跳"]
  C --> D["经隔离后端运行步骤"]
  D -->|"执行器交回了结果"| E["上传产物，再上传作业日志"]
  E --> F["上报结果：任务进入 verifying"]
  F --> G["验收服务写入 completed 或 failed"]
  D -->|"执行器失败"| H["上报失败"]
  H --> I["控制面重新排队或丢弃任务"]
  D -.->|"cancel_requested，ci.actions"| J["运行 if: always() 步骤，上报结论 cancelled"]
  J --> K["任务进入 dead_letter"]
  D -.->|"cancel_requested，其他任务类型"| H
  D -.->|"HTTP 409：租约丢失"| L["停止，清理，不回写"]
```

## 2. 组件

下表列出每个包及其非测试代码的导入关系，依赖方向可以从中读出。`pkg/protocol`、`internal/seal`、`internal/secrets`、`internal/miniyaml`、`internal/version`、`pkg/expr` 和 `pkg/logx` 只导入标准库。没有任何包导入第三方模块。测试用的假控制面 `internal/testutil/fakecontrol` 只导入 `pkg/protocol`，没有列入表中。

| 包 | 职责 | 导入（不含测试） |
|---|---|---|
| `cmd/ohpcd-runner` | 入口与子命令：`version`、`self-check`、`status`、`register`、`run`、`github register`、`github run`、`github forget`、`netcheck`、`seal`、`tasktool`。解析配置，选择隔离后端，装配执行器与身份存储。 | `internal/config`、`internal/executor`、`internal/ghjob`、`internal/ghsource`、`internal/identchan`、`internal/isolation`、`internal/netcheck`、`internal/runner`、`internal/seal`、`internal/secrets`、`internal/version`、`pkg/logx`、`pkg/protocol` |
| `internal/config` | 缺省值、校验与优先级：先是命令行参数，再是 `OHPCD_RUNNER_*` 环境变量，最后是平台默认值。 | `internal/secrets`、`pkg/logx`、`pkg/protocol` |
| `internal/runner` | 工位主循环：登记、令牌续期、工位心跳、认领、并发槽位、退避、关停。 | `internal/config`、`internal/executor`、`internal/isolation`、`internal/secrets`、`internal/task`、`internal/version`、`pkg/logx`、`pkg/protocol` |
| `internal/task` | 单个任务的生命周期：任务心跳、开始、调用执行器、产物、作业日志、清理、结果或失败。另有回环任务接口、取源码与任务凭据。 | `internal/executor`、`internal/isolation`、`pkg/logx`、`pkg/protocol` |
| `internal/executor` | `ci.job`、`ci.actions` 与外部执行器的执行器，以及对失败的分类。 | `internal/config`、`internal/isolation`、`internal/miniyaml`、`pkg/expr`、`pkg/logx`、`pkg/protocol` |
| `internal/ghsource` | GitHub 任务来源：登记与换访问令牌，把 GitHub 下发的作业消息改写成 `ci.actions` 执行器的输入，经 GitHub 接口取源码包与动作包，取任务的主循环，续租，上报步骤状态、日志与结果。 | `internal/executor`、`pkg/logx` |
| `internal/ghjob` | 把 GitHub 任务来源的一个作业放进隔离后端执行，并上报它的结论。 | `internal/config`、`internal/executor`、`internal/ghsource`、`internal/isolation`、`pkg/logx`、`pkg/protocol` |
| `internal/isolation` | 隔离后端的选择与级别的实测，`bwrap` 与 `workspace` 两个后端，残留进程的清理。 | `internal/config`、`internal/seal` |
| `internal/seal` | 作业进程的系统调用过滤。 | 仅标准库 |
| `internal/secrets` | 工位身份记录与主机标识。 | 仅标准库 |
| `internal/identchan` | 身份通道（identity channel）：令牌由宿主应用保管，Runner 经 3 号文件描述符上的一条套接字访问它。 | `internal/secrets` |
| `internal/netcheck` | 网络自检：根证书、域名解析、TCP 连接、TLS 握手。 | `pkg/protocol` |
| `internal/miniyaml` | 解析 `action.yml` 用的 YAML 子集解析器。 | 仅标准库 |
| `internal/version` | 版本号、提交号与构建时间。 | 仅标准库 |
| `pkg/protocol` | runner-protocol 1.0 到 1.4 的类型与错误，以及 HTTP 客户端。 | 仅标准库 |
| `pkg/expr` | Actions 表达式子集与 `${{ }}` 模板的解析和求值。 | 仅标准库 |
| `pkg/logx` | 结构化日志、密钥遮蔽、日志轮转与事件写出。 | 仅标准库 |

调用链是 `cmd/ohpcd-runner` → `internal/runner` → `internal/task` → `internal/executor` → `internal/isolation`。以 GitHub 为任务来源时是 `cmd/ohpcd-runner` → `internal/ghjob` → `internal/executor`、`internal/ghsource` 与 `internal/isolation`。

## 3. 生命周期

| 阶段 | Runner 做什么 |
|---|---|
| 登记 | 从 `--ticket-file` 指定的文件、环境变量或身份通道读取一次性票据。调用 `POST /v1/runners/register`，带上主机名、操作系统、能力、`max_concurrent_tasks`、协议版本、隔离级别和任务类型。保存返回的 `worker_id`、`tenant_id` 和 24 小时有效的 `worker_token`，然后删除票据文件。保存的登记信息在主机名、协议版本、隔离级别、任务类型、能力或并发上限上与现在不一致时，重新登记（`internal/runner/runner.go`）。 |
| 轮询、认领与执行 | 调用 `POST /v1/runners/claim`。长轮询（long polling）让控制面最多等待 `--claim-wait-ms`（缺省 10 秒）；不用长轮询时，Runner 每隔 `--poll-ms` 轮询一次。认领应答里有任务、租约（lease，含 `fencing_token`、`lease_ttl_sec`）和凭据授权（grant）。Runner 立刻发送一次任务心跳，调用 `start`，运行由 `task.type` 选定的执行器（见第 4 节），并上报步骤进度。 |
| 心跳与租约 | 不带任务编号的工位心跳按 `heartbeat_interval_sec` 发送（限制在 1 秒到 5 分钟之间）。任务心跳的间隔取三者中最短的一个：上述间隔、租约 TTL 的三分之一、配置的上限（缺省 10 秒）。任务心跳续租，并带回 `task_status`。工位心跳还带上 Runner 的版本号与 `cleaning` 状态（协议 1.4，§3.25）。 |
| 取消 | `task_status: cancel_requested` 会关闭这个任务的取消通道。`ci.actions` 作业停止正在运行的步骤，继续运行 `if` 仍为真的步骤，并上报结论 `cancelled`。宽限期（缺省 300 秒）先到期时，任务被停止并发送 `/fail`。其他任务类型立刻停止，并发送带 `is_infra_error: false` 的 `/fail`。 |
| 上报结果 | 成功时：上传产物（`PUT .../artifact`），上传作业日志（`PUT .../logs`，尽力而为），然后 `POST .../result`。失败时：清理，发送最后一次进度上报，然后 `POST .../fail`。HTTP 409 会停止任务：本地状态被丢弃，不回写任何内容。 |
| 任务范围的凭据 | 每一份凭据授权都经 `POST /v1/credentials/resolve` 换成明文，明文只进入步骤的环境变量。协议 1.3 下，认领应答可以带一枚用于任务级请求的 `task_credential`。它只存在于内存里，由任务心跳换新，任务结束时丢弃。结果被接受时，`scoped token` 被撤销（`protocol/PROTOCOL.md` §3.7）。 |

### 任务状态

状态机属于控制面（`protocol/PROTOCOL.md` §4）。下表列出 Runner 参与的迁移。

| 状态 | 何时进入 | 何时离开 |
|---|---|---|
| `queued` | 控制面创建任务；失败的任务在退避（30 秒、2 分钟或 10 分钟）之后重新排队；控制面发现租约过期而尝试次数未用完 | 有工位认领它 |
| `claimed` | 控制面接受一次认领 | Runner 调用 `start` |
| `running` | Runner 调用 `start` | Runner 发送 `result`、`fail` 或 `ask-approval`，租约过期，或者租约被交还 |
| `waiting_human` | Runner 调用 `ask-approval` | 控制面记下批准（回到 `running`）或拒绝（进入 `dead_letter`） |
| `verifying` | Runner 发送 `result` | 验收服务通过（`completed`）或不通过（`failed`） |
| `completed`、`failed` | 验收服务 | 最终状态 |
| `lease_expired` | 控制面发现租约过期 | 控制面把任务重新排队，或者送入 `dead_letter` |
| `dead_letter` | 尝试次数用完，审批被拒绝，未被认领的任务被取消，或者被取消的任务被交回 | 最终状态 |
| `cancel_requested` | 控制面为已被认领的任务记下取消请求，并在 `task_status` 里返回 | Runner 交回任务，或者控制面在 600 秒之后收回租约 |
| `waiting_children`、`waiting_answer`、`ready_to_resume` | Runner 经任务树（task tree）请求交还租约（协议 1.1，§3.16 到 §3.22） | 控制面让任务重新可以被认领，并带上 `resume` 载荷 |

### 决定与核对

由控制面决定、Runner 不推翻的事项：

- 哪个工位可以认领哪个任务，以及工位的隔离级别是否满足 `isolation_requirement`。Runner 不计算这个字段（`protocol/PROTOCOL.md` §5 第 7 条）；
- 是否批准一次登记、一次凭据签发或一次审批；
- 任务重试多少次，以及一次错误是否计入尝试次数（ADR-001）；
- 任务的最终状态（ADR-002）。

Runner 核对自己在本地能观察到的条件，并上报结果：主机实际提供的隔离能力（`Backend.SelfCheck`）、声明的产物是否存在且与声明的 `sha256` 一致、要求的测试报告是否存在（`internal/executor/cijob.go`）。报告缺失时任务失败，Runner 不会给出「通过」。

## 4. 作业执行流水线

| 阶段 | 行为 | 源码 |
|---|---|---|
| 准备 | 隔离后端创建一次性目录（one-off directory）作为任务目录，并在它旁边建一个辅助目录（auxiliary directory），放 Runner 自己的文件。 | `internal/isolation/types.go` |
| 解析 | `ci.job`：1 到 200 个步骤，每步的 `run` 不超过 16 KiB，`env` 的变量名不能带 `OHPCD_` 前缀。`ci.actions`：最多 100 个步骤，`run` 不超过 256 KiB。预检（preflight）在任何步骤运行之前拒绝不支持的写法和无效的写法。 | `internal/executor/cijob.go`、`ciactions.go` |
| 获取输入 | 下载由 Runner 在宿主侧完成，不在沙箱里：`ci.job` 的 `fetch` 文件、`actions/checkout` 用的源码（来自控制面；协议 1.2 下也可以直接向代码托管平台的允许主机获取），以及 `uses` 步骤用的动作包。只接受 `https`。 | `internal/task/fetch.go`、`source.go`、`sourcedirect.go` |
| 解析密钥 | 每个密钥标签（label）经 `scoped token` 换成明文。明文只进入该步骤的环境变量，并登记进日志的密钥遮蔽表。 | `internal/task/task.go`、`internal/executor/cijob.go` |
| 运行步骤 | `run` 的内容写进脚本文件再交给 shell：`ci.job` 用 `sh -c`，`ci.actions` 缺省用 `bash -e {0}`。隔离后端为每一步单独建进程组，并捕获它的输出。对 `ci.job`，某一步以非零退出或超时，任务即失败。 | `internal/executor/cijob.go`、`ciactions.go`、`internal/isolation/workspace.go` |
| 表达式求值 | `ci.actions` 先求步骤的 `env`，再求 `if`。两者之一求值失败就是这一步失败，`continue-on-error` 不覆盖这种失败。某一步失败之后或收到取消请求之后，没写 `if` 的步骤被跳过，`if: always()` 的步骤照常运行。 | `internal/executor/ciactions.go`、`pkg/expr` |
| 环境变量与输出文件 | 步骤的环境变量包括隔离后端的基础环境、任务标识、作业的 `env` 和密钥。`HOME` 与 `TMPDIR` 排在最后，作业替换不了它们。每一步结束后，Runner 处理 `GITHUB_ENV`、`GITHUB_OUTPUT`、`GITHUB_PATH` 和 `GITHUB_STEP_SUMMARY`。 | `internal/isolation/workspace.go`、`internal/executor/ciactions_commands.go` |
| 收集结果 | `ci.job`：`json` 或 `junit` 格式的测试报告、声明的产物、可选的结果 JSON。`ci.actions`：写有作业结论的结果文件（result file），缺省在 `.ohpcd-ci/job-result.json`。对 `ci.actions`，步骤失败不是任务失败：结果文件照常上传并上报，只有 Runner 自己跑不起这个作业时才发送 `/fail`（ADR-005）。 | `internal/executor/cijob.go`、`ciactions.go` |
| 回传日志 | 步骤输出经过遮蔽后才进入 Runner 的日志。`ci.actions` 另写一份作业日志（job log），格式是 NDJSON，记录种类为 `header`、`step`、`out` 和 `end`。 | `pkg/logx`、`internal/executor/ciactions_log.go` |
| 清理 | 隔离后端结束任务留下的进程，删除任务目录与辅助目录。清理的结果写进最后一次进度上报。目录删不掉时，Runner 先补回里面的权限再删；删掉之前，或者再清 3 轮仍然删不掉而改名（新名字以 `leftover-` 开头）挪到一边之前，工位不接新任务。这一条以控制面为任务来源时成立；以 GitHub 为任务来源时目录只删一次。 | `internal/isolation/reaper.go`、`internal/task/task.go`、`internal/runner/cleanup.go` |

`pkg/expr` 求值的是 `protocol/PROTOCOL.md` §3.13 定义的表达式子集：每个位置允许引用的上下文（`EvalOptions.AllowedRoots`）、状态函数 `always`、`cancelled`、`failure` 和 `success`，以及 `hashFiles()`。表达式引擎自己不读文件，`hashFiles()` 由执行器经 `EvalOptions.HashFiles` 提供。控制面实现同一份子集，`protocol/expr-cases.json` 是两边必须得出相同结果的表达式语料。

## 5. 信任边界与安全模型

### 隔离级别（ADR-004）

| 级别 | 内核边界 | 作业进程得到什么 | 得不到什么 |
|---|---|---|---|
| `strong` | 有。bubblewrap 把每一步放进新建的 user、PID、网络、IPC 和 UTS 命名空间里运行，并丢弃全部能力（capabilities）（`internal/isolation/bwrap.go`）。 | 只读的系统目录、合成的 `/etc`、挂在 `/work` 的任务目录、tmpfs 的 `/tmp`，以及经 systemd scope 施加的每步 cgroup 上限。 | 网络访问、其他进程、状态目录。 |
| `workspace` | 无。 | 一次性目录作为任务目录，内含自己的 `.home` 和 `tmp`；环境变量只有 Runner 传入的那些。 | 内核边界。作业以 Runner 的系统用户身份运行，这个用户能访问到的它都能访问（`internal/isolation/reaper.go`）。 |
| `degraded` | 无。 | 按 `workspace` 后端运行，登记为更低的级别。这是鸿蒙构建的缺省值（`internal/config/defaults_ohos.go`）。 | 与 `workspace` 相同。 |

只有自评确认命名空间、cgroup 上限和出站网络限制三件齐备时才登记为 `strong`（`internal/isolation/types.go`、`select_linux.go`）。在各隔离级别都成立的规则：

- 工位令牌、`scoped token` 和任务凭据从不进入任务目录或步骤的环境变量，日志里也不出现任何密钥的明文。每一行日志写出之前都按已登记的密钥整体遮蔽，包括它们在 JSON 里转义之后的写法（`pkg/logx/logx.go`）。作业请求的密钥只放进该步骤的环境变量。
- 下载由 Runner 在宿主侧完成。沙箱没有网络，也不会为了让作业联网而放宽（`protocol/PROTOCOL.md` §5 第 12 条）。
- `ci.job` 的步骤拿到的是回环任务接口的受限令牌（restricted token）。这个接口监听在 `127.0.0.1` 的随机端口上。凭受限令牌，步骤能调用 `ctx`、`report` 和任务列出的任务树请求，换不到凭据（`internal/task/taskapi.go`）。

### 凭据的存储与轮换

| 凭据 | 有效期 | 保存在哪里 | 轮换 |
|---|---|---|---|
| 登记票据 | 一次使用 | 票据文件、环境变量，或者身份通道 | 无。登记之后票据文件被删除。 |
| `worker_token` | 24 小时 | 文件模式下在 `worker.json` 里；身份通道模式下由宿主应用的密钥库保管。 | 剩余有效期不足 `renew_before_sec`（缺省 21600 秒）时，经 `POST /v1/runners/renew` 续期。续期链有上限，由控制面配置（缺省 30 天）。到了上限就只能凭票据重新登记。 |
| `scoped token` | 一个任务 | 进程内存 | 结果被接受时撤销 |
| 任务凭据 | 一个任务 | 只在进程内存里 | 剩余有效期不足三分之一时，由带任务的心跳换新。任务结束时丢弃。 |
| GitHub 登记令牌 | 一次使用，一小时后失效。只在以 GitHub 为任务来源时用到 | `--token-file` 指定的文件 | 没有。登记之后文件即删除 |
| GitHub runner 的登记凭据 | 直到这个 runner 从仓库里删除为止。只在以 GitHub 为任务来源时用到 | 状态目录下的 `github.json`，文件权限 `0600` | 本版没有轮换 |
| GitHub 作业令牌 | 一个作业 | 进程内存。只有工作流里用到 `${{ github.token }}` 的地方，那一步才拿到它 | 由 GitHub 为每个作业签发 |

### 系统调用过滤与身份通道

`internal/seal` 在每个作业步骤里先设置 `PR_SET_NO_NEW_PRIVS`，再安装 seccomp 过滤器。四个调用返回 `EPERM`：`ptrace`、`process_vm_readv`、`process_vm_writev` 和 `pidfd_getfd`。其他调用都放行。过滤器随 `exec` 继承，只在 Linux arm64 和 x86_64 上存在。它不是沙箱。装不上时，这一步不过滤、照原方式重新启动，并在步骤输出里加一条提醒，任务不会因此失败（`internal/isolation/seal.go`、`workspace.go`）。`OHPCD_RUNNER_NO_SEAL=1` 关闭过滤器。`run` 子命令在 Linux 上启动时，除非设置了 `OHPCD_RUNNER_DUMPABLE=1`，Runner 把自己设为不可转储（`PR_SET_DUMPABLE 0`），同一用户下的其他进程（包括作业进程）就不能经 `ptrace` 或 `/proc/<进程号>/mem` 读取它的内存，也重新打开不了它的文件描述符（`internal/seal/hide_linux.go`）。设置失败只记一条告警（`cmd/ohpcd-runner/main.go`）。

使用 `--identity-fd` 时，宿主应用把一条 `AF_UNIX` 套接字对（socketpair）的一端作为 3 号文件描述符交给 Runner，工位令牌由宿主应用保管。Runner 每行发送一个 JSON 对象（`load`、`save`、`clear`、`ticket`）。一行最多 64 KiB，每个请求的期限是 10 秒。遇到文件结束、写入失败、超时或未经请求的数据，通道被标记为断开。此后 Runner 不再认领新任务，让运行中的任务做完并上报，然后以退出码 6 退出（`internal/identchan/identchan.go`、`cmd/ohpcd-runner/main.go`）。

## 6. 并发模型

| 协程 | 由谁创建 | 工作 |
|---|---|---|
| 主循环 | `runner.Run` | 等待工位上下文、心跳计时器、`kick`、轮询计时器，以及各轮认领的结果。 |
| 认领轮次 | 主循环，每轮一个 | 发送一次认领请求，请求可能在长轮询里等待。它单独运行，挂起的认领不会挡住心跳和令牌续期。 |
| 任务 | 认领轮次，每个认领到的任务一个 | 运行一个任务的完整生命周期，并经隔离后端启动每一个作业进程。 |
| 任务心跳 | 任务协程 | 发送任务心跳，处理 `renewed`、`task_status` 和换新的任务凭据。 |
| 通道监视 | 身份通道的存储实现 | 在没有请求挂着时，发现宿主应用关闭了通道。 |

| 同步原语 | 用途 |
|---|---|
| `slots` | 缓冲通道，容量为 `MaxConcurrent`（缺省 1，范围 1 到 64）。认领到的任务占一个槽位，任务结束后释放。 |
| `kick` | 大小为 1 的缓冲通道。有槽位空出时唤醒主循环去认领，不必等轮询计时器。 |
| `cancel`、`cancelled`、`handed` | 每个任务的上下文与通道。租约丢失或工位关停时 `cancel` 被取消。`cancelled` 和 `handed` 各只关闭一次：前者在取消请求到来时，后者在租约被交还时。另有一个脱离任务上下文、期限 20 秒的上下文，用来发送最后一次上报。 |
| `leaseLost` | 原子标志，由第一个 HTTP 409 置位，因此只有一个协程处理租约丢失。 |
| `mu`、`reregMu` | Runner 的两把互斥锁。`mu` 保护身份和各类计数。`reregMu` 让重新登记与令牌续期串行执行。 |

| 事件 | 发生什么 |
|---|---|
| `SIGINT` 或 `SIGTERM` | 工位上下文被取消（`cmd/ohpcd-runner/main.go` 里的 `signal.NotifyContext`）。不再发起新的认领。每个任务的上下文被取消，正在运行的步骤被结束，任务发送最后一次上报。Runner 在最长 30 秒的排空之后退出。 |
| 控制面的取消请求 | 任务心跳返回 `cancel_requested`，`cancelled` 被关闭。正在运行的步骤被结束。`ci.actions` 作业在 `CancelGrace`（缺省 300 秒）的计时之内运行剩下的 `if: always()` 步骤，然后上报结论 `cancelled`。 |
| 租约丢失 | HTTP 409 置位 `leaseLost`。任务的上下文被取消，步骤被结束，本地状态被清理，不回写任何内容。 |
| 超时 | `RunSpec.Timeout` 到期。`cmd.Cancel` 结束整个进程组，这一步记为超时。 |
| 残留进程，`bwrap` 后端 | 每一步有自己的进程组，在可用时还有自己的 systemd scope。取消时进程组和 scope 一起被结束（`internal/isolation/bwrap.go`）。 |
| 残留进程，`workspace` 后端 | 在 Linux 上，Runner 启动时把自己设为子收割者（sub-reaper）。任务结束时，它结束被过继到自己名下、又不是自己启动的孤儿进程，以及同一个系统用户里工作目录位于任务目录之下的进程。两遍清理都会重复进行，最多 12 遍。既离开了进程组、又把工作目录换到任务目录之外的后台进程找不到。在其他平台上不做清理（`internal/isolation/reaper.go`、`reaper_other.go`）。启动时，这个后端还会删除上一次运行没有做完的 `task-*` 目录（`SweepStale`）；工作目录里有它自己的标记文件时，顺带删除之前被挪到一边的目录（`leftover-*`）。 |

## 7. 状态与文件

| 状态目录下的路径（缺省 `/var/lib/ohpcd-runner`） | 用途 | 权限 |
|---|---|---|
| `worker.json` | 工位身份：`worker_id`、`tenant_id`、`worker_token`、到期时间、心跳与续期的提示值、登记指纹、控制面地址 | 文件 `0600`，所在目录以 `0700` 创建。文件带有组或其他用户的权限位时拒绝读取（`internal/secrets/store.go`）。 |
| `worker.json.prev` | 身份记录被替换时留下的上一份。只保留最近一份。 | 由旧文件改名而来。 |
| `host-id` | 稳定的主机标识 | `0600` |
| `ticket.txt` | 登记票据，由运维人员或部署脚本写入 | 属主是工位用户，`0600`。登记之后被删除。 |
| `ticket-not-removed.json` | 登记之后票据文件没能删除时留下的记号。`ohpcd-runner status` 会报告它。 | `0600` |
| `work/task-<任务编号>/` | 一次性任务目录：作业的工作目录、`.home`、`tmp`，以及 `.ohpcd-ci/`（步骤脚本、文件命令、结果文件、下载的动作）。续做的任务另有 `.ohpcd-resume/`。 | 由隔离后端创建，任务结束时删除。 |
| `work/task-<任务编号>.etc/` | 任务目录旁边的辅助目录：沙箱用的合成 `/etc` 文件、`cgroup.txt`、作业日志 | 由隔离后端创建，任务结束时删除。 |
| `github.json` | 以 GitHub 为任务来源时：登记结果（仓库、runner 的编号与名字、标签、各服务地址、换访问令牌用的客户端编号）与长期私钥 | 文件权限 `0600`，先写临时文件再改名。读取时它必须是普通文件、不超过 64 KiB、组与其他用户没有任何权限位（`internal/ghsource/store.go`） |
| `work/task-gh-<作业编号>/` | 以 GitHub 为任务来源时：一个作业的一次性目录 | 以 `0700` 创建，作业结束时删除 |
| `--log-file` 指定的文件 | Runner 的日志。缺省输出到标准错误。 | 单个文件 5 MiB 时轮换，保留 3 个旧文件。 |

## 8. 跨平台

| 带 `//go:build linux` 的文件 | 提供什么 | 其他平台 |
|---|---|---|
| `internal/isolation/bwrap.go`、`select_linux.go` | `bwrap` 后端与后端的选择 | 只有 `workspace` 后端，级别取平台默认值（`select_other.go`）。 |
| `internal/isolation/reaper_linux.go` | 子收割者与按工作目录查找残留进程 | 不可用。`BecomeSubreaper` 返回错误（`reaper_other.go`）。 |
| `internal/seal/install_linux.go`、`hide_linux.go` | 系统调用过滤，以及 Runner 自身的不可转储设置 | 不支持（`install_other.go`、`hide_other.go`）。 |
| `internal/identchan/cloexec_linux.go` | 身份通道在 Linux 上的设置 | `cloexec_other.go` |

### 鸿蒙

- 构建标签（build tag）`ohos` 选中 `internal/config/defaults_ohos.go`：缺省的操作系统是 `harmonyos`，能力是 `harmonyos` 和 `shell`，缺省隔离级别是 `degraded`，`PATH` 由鸿蒙的系统目录组成。
- `scripts/build.sh ohos` 以 `GOOS=linux GOARCH=arm64 -tags ohos` 和 `CGO_ENABLED=0` 构建。带 `--sign` 时，它调用 `scripts/sign-ohos.sh`：用 DevEco Studio 的 `binary-sign-tool` 给二进制签名，并按 `scripts/ohos-perm.json`（其中列出 `ohos.permission.INTERNET`）写入权限节。脚本的注释说明：鸿蒙应用包里的可执行文件在 API 24 及以上要求带代码签名，开发期自签、正式包用证书签名，权限列表不能超出宿主应用包已申请的权限。
- `scripts/build.sh` 还能构建 `linux-amd64`、`linux-arm64` 和 `all`。它把二进制、`VERSION` 和 `SHA256SUMS` 写到 `dist/<目标>/`。

### Windows

- 需要 `/bin/sh` 的测试只在类 Unix 平台上运行（`internal/isolation/workspace_test.go`、`internal/executor/cijob_test.go`、`internal/task/task_test.go`）。`ci.job` 和外部执行器需要 `/bin/sh`（`internal/executor/cijob.go`、`external.go`）。`scripts/build.sh` 没有 Windows 目标。
- 在 Windows 上，下列测试被跳过：创建符号链接需要特权的情况、目录的权限位不起作用的情况，以及任务目录挪不动的情况（`internal/executor/ciactions_archive_test.go`、`ciactions_expr_test.go`）。
- 有一些需要 Windows PowerShell 的测试，针对 `ci.actions`（`internal/executor/ciactions_log_run_test.go`）。在 Windows 上，这个执行器缺省依次选用 `pwsh`、`powershell` 作为 shell（`internal/executor/ciactions.go`）。Windows 专有的源文件是 `internal/isolation` 里的 `proc_windows.go` 和 `internal/secrets` 里的 `perms_windows.go`。
- Windows 没有进程组。步骤的进程启动之后立刻被放进一个作业对象（job object），它之后启动的进程都属于同一个作业对象（`internal/isolation/proc_windows.go`）。步骤超时或作业被取消时，整个作业对象被结束，所以经启动器启动的步骤会随启动器一起停下。步骤有意留在后台的进程在步骤结束之后继续运行，与类 Unix 平台上一样。

## 9. 协议版本

| 版本 | 增加了什么 | 源码 |
|---|---|---|
| 1.0 | 注册、认领、开始、心跳、进度、产物、结果、失败、申请审批、换明文、取模型 key、续期（§3.1 到 §3.12）。同一个源文件里还有并非每个工位都用到的部分：注册时的 `task_types`、心跳里的 `task_status`、`ci.actions` 的载荷（§3.13）、作业日志（§3.14）和源码包（§3.15）。 | `pkg/protocol/protocol.go` |
| 1.1 | 注册请求里的 `protocol_version`。带 `resume` 的任务树（§3.16 到 §3.22）。`waiting_children`、`waiting_answer` 和 `ready_to_resume` 三个状态。带任务的心跳间隔不超过 10 秒。步骤用的受限令牌。 | `pkg/protocol/protocol11.go` |
| 1.2 | 工位直接向代码托管平台取源码（§3.23）：认领应答里的 `source`、换源码下载地址的端点、结果里的 `source`。它没有单独公布版本号。 | `pkg/protocol/protocol12.go` |
| 1.3 | 任务凭据与身份通道（§3.24）。本二进制以 `protocol_version: "1.3"` 登记。 | `pkg/protocol/protocol13.go` |
| 1.4 | 工位级心跳里的两个可选字段：Runner 的版本号与 `cleaning` 状态（§3.4、§3.25）。本二进制登记时仍报 `protocol_version: "1.3"`。 | `pkg/protocol/protocol14.go` |

版本之间的规则：

- 每个版本都只增加不修改。已有的类型、字段和取值都不变，新字段都是可选的。解不开的新字段按不存在处理：写坏的 `source` 或 `task_credential` 不会让认领失败，Runner 保持上一个版本的行为（`pkg/protocol/protocol11.go`、`protocol12.go`、`protocol13.go`）。
- 保存的登记信息出自另一个协议版本的 Runner 时，启动时重新登记（`internal/runner/runner.go`）。要求更高版本的任务只派给登记的 `protocol_version` 不低于它的工位（`protocol/PROTOCOL.md` §3.1）。

## 10. GitHub 任务来源（实验性，ADR-007）

以 GitHub 为任务来源时，Runner 不经过控制面：它向一个 GitHub 仓库登记成自托管 runner（self-hosted runner），这个仓库的工作流的作业直接从 GitHub 领取。仓库地址只支持 `github.com`。用到的 GitHub 接口没有公开文档，也没有兼容性承诺；做法对照官方客户端 actions/runner 的 2.339.0 版写成，登记时报给 GitHub 的也是这个版本号。GitHub 调整这些接口之后，这一部分要跟着改。

现状：已在 x86_64 的 Linux 上对着 GitHub 的真实服务核对过登记、领取作业、续租、经 GitHub 接口检出、步骤状态、日志与结果、作业在运行中被取消、步骤以非零的退出码结束这几种情形；在鸿蒙电脑上核对过登记、领取作业、经 GitHub 接口检出、编译并运行 C++ 程序与它的测试用例、步骤状态、日志与结果、步骤以非零的退出码结束。还没有核对：作业超时之后的结果上报、`if`、`with` 与 `env` 里带表达式的值、远端动作。

| 阶段 | Runner 做什么 | 出处 |
|---|---|---|
| 登记 | `github register` 从文件里读登记令牌，生成一对 RSA 密钥，以给定的名字与标签向仓库登记 runner，再把登记结果连同私钥存进 `github.json` | `internal/ghsource/register.go`、`store.go` |
| 等作业 | `github run` 在 GitHub 的取消息服务上建一个会话，长轮询等消息。作业到来时是一条作业请求，取消作业时是一条取消消息。会话失效时重新建会话 | `internal/ghsource/broker.go`、`listener.go` |
| 取作业 | Runner 先确认收到作业请求，再按请求里给出的地址取作业详情，并把这个作业记为运行中。每 60 秒续租一次，第一次续租成功之后才开始执行 | `internal/ghsource/runservice.go` |
| 改写 | GitHub 在服务端已经把工作流展开：作业消息里写明每一步引用什么。Runner 把作业消息改写成 `ci.actions` 执行器的输入。带 `${{ }}` 的值到这里是表达式记号，Runner 把它还原成 `${{ }}`，在工位上求值 | `internal/ghsource/jobmessage.go`、`jobconvert.go` |
| 执行 | `internal/ghjob` 把作业放进隔离后端执行，一次只跑一个作业，走的仍是第 4 节的流水线。源码包与远端动作的压缩包由 Runner 经 GitHub 接口下载，不用 `git` | `internal/ghjob/ghjob.go`、`internal/ghsource/archive.go` |
| 上报 | 每一步开始、结束时更新它在 GitHub 上的状态。日志按 2 MiB 一块上传。作业结束时上报结论与作业的输出 | `internal/ghsource/results.go`、`results_reporter.go` |

这个来源的几条规矩：

- 与控制面一样只主动连出，工位不需要监听端口。
- 一次只跑一个作业。有作业在跑时，后来的作业排队。
- GitHub 取消作业时，正在跑的步骤终止，收尾步骤（`if: always()` 等）照常跑完，结果按「取消」上报。收尾步骤超过 `--cancel-grace` 给的宽限期（缺省 60 秒）还没结束时，强制停止。
- 第一次续租成功之后，续租再也做不下去时，这个作业不再归这台机器：终止它，结果按「放弃」（`abandoned`）上报。
- 上报是尽力而为的。某一步的状态或日志没有报上去，不影响作业的结论。来不及上传的日志在内存里至多留 4 MiB，多出的部分丢掉，之后传走的那一块末尾有一行说明丢了多少。
- 作业消息里有这台 Runner 做不了的东西（作业容器、服务容器、后台步骤）时，作业执行不了，GitHub 页面上是「Set up job」这一步失败并带一行原因。

怎样把一个 runner 接到仓库上，见[部署与集成](deployment.zh-CN.md)。这个来源用到的凭据在第 5 节的表里，保管方式见[安全模型](security.zh-CN.md)。

## 11. 可以扩展的地方

| 扩展点 | 约定 | 内置实现 | 接入位置 |
|---|---|---|---|
| 隔离后端 | `isolation.Backend`：`Prepare`、`Run`、`Cleanup`、`SelfCheck`、`Caps`、`Level` 及相关方法 | `bwrap`、`workspace` | `isolation.Select`（`internal/isolation/select_linux.go`） |
| 编进二进制的执行器 | `executor.Executor`：`Type()` 和 `Run(*Context)` | `ci.job`、`ci.actions` | `cmd/ohpcd-runner/main.go` 里的执行器映射 |
| 外部执行器 | 以 `/bin/sh -c <命令>` 启动的一个命令。任务描述经标准输入传入，结果是标准输出上最后一个 JSON 对象。 | 无，由集成方提供。 | `--executor <类型>=<命令>`（`internal/executor/external.go`） |
| 取源码的方式 | `executor.SourceFetcher` 与函数类型 `executor.ArchiveDownloader` | 经控制面转发（§3.15）。按归档或用 `git` 直接获取（§3.23）。 | `executor.Context` 里的 `Source` 与 `DownloadArchive` 回调 |
| 表达式的宿主函数 | `expr.HashFilesFunc` | `ci.actions` 执行器里的 `hashFiles()` | `EvalOptions.HashFiles` |
| 身份存储 | `secrets.Store`：`Load`、`Save`、`Clear` | `FileStore`、`MemoryStore`、身份通道的存储实现 | `cmd/ohpcd-runner/main.go` |

新增隔离后端、内置执行器或新的任务来源需要改动本仓库。接入外部执行器不需要改动 Runner。

## 相关文档

- [协议参考](../protocol/PROTOCOL.md)：端点、载荷格式与任务状态机。
- [设计记录](adr/README.md)：ADR-001 到 ADR-007，上文引用的各项决定的来龙去脉。
- [路标](roadmap.zh-CN.md)：已完成的部分与接下来的计划。
