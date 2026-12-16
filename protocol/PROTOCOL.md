# Runner 协议（runner-protocol/1.3 · RFC 草案）

> 英文版：[PROTOCOL.en.md](PROTOCOL.en.md)。中文为正本；两份不一致时以中文为准。

> 状态：**草案**。本文件是控制面的对外契约与 Runner 实现的依据。
> 12-01 晚：两处向后兼容扩展（§3.1 `task_types`、§3.4 `task_status`），起因是 Runner 实现时发现「只会跑 ci.job 的工位会领走别的类型的任务」「申请审批后 Runner 无从得知裁决」。
> 12-02 晚：向后兼容扩展（§3.1 `renew_before_sec`、新增 §3.12 续期），起因是工位令牌 24h 到期后只能凭票据重新注册——鸿蒙设备要人工投票据，工位无法长期在线。
> 12-03：新增 §3.13 Actions 作业（`payload.type = ci.actions`）——控制面补上 Actions 服务端（run 编排，ADR-005），每个作业是一条任务，结论写在结果文件里。
> 12-06：向后兼容扩展（新增 §3.14 作业日志）——构建记录页要能看到每个作业的完整步骤输出，而结果文件只留得下每步末尾各 1 KiB；产物接口一条任务只有一个槽位，所以单开一个端点。同日晚些时候 `out` 记录加了 `elapsed_ms`（这段输出到达时距本步骤开始的毫秒数），页面在每行输出前显示耗时用；没有这个键的旧日志照常能读。
> 12-07：向后兼容扩展（§3.13 新增「uses 步骤」一节，新增 §3.15 取源码接口）——Actions 作业里的 `uses:` 步骤改由 Runner 执行（内置 `actions/checkout`、本地 / 远端动作）；载荷新增可选的 `job.source`（源码说明）与 `job.actions_base_url`（动作站点）。两者都不给时，只有 `actions/checkout` 步骤会失败并说明原因，别的步骤照常。
> 12-07 晚：向后兼容扩展（§3.10 仓库密钥的标签、§3.13 `secrets` 上下文）——Actions 作业能用到仓库密钥了：控制面把作业引用到的密钥以 `repo:<仓库 id>:<密钥名>` 标签列进 `credentials_scope`，Runner 在作业开始前换齐；密钥只进表达式求值，日志与结果里一律写成 `***`。
> 12-07 深夜：向后兼容扩展（§3.4 `task_status` 新增取值 `cancel_requested`，§3.13 执行规则第 9 条）——run 被取消后，Actions 作业原来只能一走了之：租约被收回、Runner 得到 409，`if: always()` 这类收尾步骤从来没机会跑。现在控制面先留着租约、在心跳里回 `cancel_requested`，Runner 终止正在跑的步骤，把收尾步骤跑完再照常交回作业结果（结论 `cancelled`）；收尾步骤有一个宽限期（缺省 5 分钟），到期没结束就强制停止、按失败上报。§4 记下了控制面一侧的整套取消规则（没被认领的立即终结；在工位手上的请求取消之后，任务随 Runner 的上报终结，工位失联不重派，宽限期 600 秒兜底）。
> 12-07 午后：向后兼容扩展（§3.13 新增「工作流命令」一节）——步骤输出里的 `::add-mask::` / `::set-output::` / `::group::` / `::warning::` / `::stop-commands::` 这类命令原先只是普通文本，原样进日志、不起作用。现在由 Runner 按 actions/runner 的规则处理：打码、传输出、日志分组，写进日志的行与 GitHub 原始日志同格式（页面据此折叠分组、标出警告与错误）。载荘认领流程没有变化，旧工位照常能跑（只是不处理这些命令）。
> 12-07 傍晚：向后兼容扩展（§3.13 结果文件新增 `annotations` / `annotations_dropped`，新增「注解」一段）——`::warning::` / `::error::` / `::notice::` 命令、问题匹配器的命中、Runner 自己写的错误与提醒，原先只在作业日志里留一行；现在另外各记一条注解，随作业结果文件交回（挂在出现它的那一步上，带文件、行、列）。没有注解的作业，结果文件与从前逐字节一致。
> 12-07 夜：向后兼容扩展（§3.13「表达式」一节重写，新增 `hashFiles()`）——表达式按 GitHub 的语义补齐：上下文名、函数名、属性名不分大小写（`env` 的第一层除外）、动态下标与对象筛选、`case`、函数参数个数在解析时检查、`toJSON` 带 2 空格缩进、字符串的写法（连续两个单引号表示一个引号，反斜杠不转义）。Runner 上新增 `hashFiles()`（在任务的工作目录里按模式找文件算摘要，读文件限定在任务目录之内）。表达式里没有算术（`1 + 2` 是语法错误）。载荘认领流程与结果文件的形状没有变化；原先被判成「不支持」的动态下标、对象筛选写法现在能跑了。
> 12-07 夜（稍后）：向后兼容扩展（§3.13 的 `job` 多一个可选键 `position`）——工位名额不够时，同一次建出来的几条任务此前谁先被认领取决于任务行在库里的物理位置，不确定；现在控制面按作业在 run 里的序号认领（矩阵作业按顺序开跑，与 GitHub 相同）。这个键只给控制面排序用，Runner 不读它；没有这个键的旧控制面照常。
> 12-07 夜（第三批）：向后兼容扩展（§3.13 的 `job` 多五个可选键）——`container` / `services`（作业容器与服务容器）与 `environment`（作业环境）：Runner 认得出并校验写法，结果文件多了 `environment` / `environment_url`；这一版 Runner 还不能在容器里执行作业，用得上容器运行时的作业在 Set up job 这一步失败并说明原因（见「作业容器与服务容器」）。`secret_aliases` 与 `called_job_id`（见「密钥别名与被调用的工作流里的作业 id」）：控制面把作业级 `uses`（调用另一个工作流）展开成普通作业下发，这两个键让被调用的工作流里的密钥名与 `github.job` 照原样对上 GitHub。都是可选键，没有它们的任务与从前一样。
> 12-08：向后兼容扩展（§3.10 环境密钥的标签）——控制面有了环境与部署保护规则（必需的审查者、等待计时器、部署的分支与标签）：作业声明了环境（`jobs.<id>.environment`）时要先过这些规则才开始；规则通过之后，环境里的密钥以 `env:<环境 id>:<密钥名>` 标签列进 `credentials_scope`，与仓库密钥同名时以环境密钥为准（Runner 先换仓库密钥、再换环境密钥）。环境里的变量经 `vars` 上下文给作业。拿不到这种标签的任务（不是保护规则已通过的环境作业）照常运行，只是 `secrets` 里没有环境的那几项。
> 12-08（稍后）：向后兼容扩展（§3.13 `context.vars` 带仓库变量）——控制面有了仓库变量（Actions 的 `vars` 上下文的仓库一级，对照 GitHub 的配置变量）：这个仓库的全部变量明文写进任务载荷的 `context.vars`（键一律大写），与作业引用的环境变量同名的以环境变量为准，作业里引用到却没有设置的名字补成空串（同 GitHub：没设置的变量取到空串）。需要人工放行的运行（fork 来源）也照给——GitHub 只对密钥限制 fork 上的构建。载荷的形状没有变化，旧 Runner 照常；只是 `vars` 里从此有值。
> 12-09：向后兼容扩展，文档版本升到 1.1——**只增加不修改，只讲 1.0 的 Runner 照常工作**；讲 1.1 的 Runner 对上还没有这些的控制面也照常工作（应答里没有新字段就按 1.0 行事）。这一版带来任务树：一条任务可以把事情委派成子任务、向人提问、申请审批、交还工位，等有了结果再续做。为此注册请求多一个可选的 `protocol_version`（§3.1），认领应答多 `task.tree`、`task.protocol` 与顶层的 `resume`（§3.2），新增五个端点（§3.16 委派、§3.17 向人提问、§3.18 申请审批、§3.19 交还工位、§3.21 取子任务的产物）与三个不占工位的任务状态（§3.22）；心跳应答的 `task_status` 因此多了三个取值（§3.4）。Runner 一侧另有：任务运行期间带任务的心跳间隔有了上限（缺省 10 秒，§3.4），`ci.job` 的步骤可以用一枚受限令牌调四种任务树请求（委派、向人提问、申请审批、交还工位，§3.16–§3.19）。1.0 已有的内容一字未改（只有文档标题里的版本号升到 1.1）。
> 12-09（安全修复）：向后兼容的收紧（§3.1「票据限定主机名」）——签发注册票据时可以限定主机名；同一主机名重新注册只认为它签发的票据，并且作废这台工位之前的令牌。讲 1.0 / 1.1 的 Runner 都不用改：重新注册时照常出示票据，只是这张票据要为该主机名签发。
> 12-09（稍后）：向后兼容扩展，协议次版本 1.2——**只增加不修改，只讲 1.1 的 Runner 照常工作**。新增「源码直连」（§3.23）：认领应答多一个可选的顶层 `source`（§3.2），新增一个端点 `POST …/source-ticket`（§3.23），`/result` 的请求体多一个可选的 `source` 对象（§3.7）。应答里没有 `source` 的任务一切照旧——源码仍由控制面取出、经 §3.15 交给工位。这一版没有单独发布：Runner 的协议版本号直接升到 1.3（见下一条与 §3.23 末尾）。
> 12-10：文档版本升到 1.3——**只增加不修改，讲 1.0 / 1.1 的 Runner 照常工作**。这一版带来按任务的短期凭据：讲 1.3 的 Runner 认领时，应答里多一件 `task_credential`，只对这一个任务、这一次持有有效，此后这个任务的任务级请求都改用它；长期的工位令牌只在认领、心跳、续期三处出现。栅栏请求头与「收到 409 就停手」的约定不变，旧版工位不受影响（工位登记成 1.3 之日起对它收紧，另有一个总开关可以退回）。同一节另写明工位一侧的身份通道：工位令牌存进系统密钥库，经 3 号描述符交给 Runner，不再落盘。源码直连（§3.23）随这一版一起发布；按任务的短期凭据与身份通道的全部内容集中在 §3.24。1.1 已有的内容只更正了三处（续期链最长天数的说法、两处「落盘」），其余一字未改（只有文档标题里的版本号升到 1.3）。
> 正本在本仓，以本文件为准。
> 与最初设计稿的差异见文末「与技术方案的差异」。文中的「技术方案」「M1」「SEC-9.5」是开发时对设计稿、里程碑与评审轮次的叫法。

## 1. 总则

- **工位只主动出站**：Runner 永远用 HTTPS/JSON 调控制面，控制面从不连入工位。工位不需要入站端口，也不持有控制面的任何入站凭证。
- **凭证各管一段**：
  1. `ticket_secret`——一次性注册票据，只用于 `POST /v1/runners/register`，用完即废。
  2. `worker_token`——工位身份，注册时下发，有效期 24 小时，放在 `Authorization: Bearer`。到期前可用它换新令牌（§3.12，不需要票据）；续期链有上限（缺省 30 天，控制面可配，§3.12），之后必须凭票据重新注册。
  3. `scoped_token`——任务级短期凭证，认领时随任务下发，有效期对齐租约；只能用来换它被授权的那一个标签的明文（`POST /v1/credentials/resolve`）。
  4. `task_credential`（12-10 增，协议 1.3）——按任务的短期凭据，讲 1.3 的工位认领时下发，只对这一个任务、这一次持有有效；此后这个任务的任务级请求都用它，工位令牌不再出现在任务执行的路径上（§3.24）。
- **平台密钥不下发**：认领响应里只有凭证标签与 scoped token，明文密钥只在 harness 用 scoped token 换取时出现一次，任务结束即撤销。
- **旧主必须让位**：每个任务级写操作都带当前 `fencing_token`（请求头 `X-Ohpcd-Fencing-Token`）。收到 `409 fencing_conflict` 表示租约已被回收或换代——Runner 必须**立刻停止该任务、丢弃本地状态、重新认领**，绝不能重试原写操作。
- **执行者不自证**：Runner 上报的只是结果摘要与产物；`completed` 只能由独立验收器写入。

## 2. 传输与信封

- 基址：控制面根路径；所有端点在 `/v1` 下。
- 请求与响应体均为 JSON（产物与作业日志的上传除外：原始字节体）。UTF-8。时间一律 ISO8601 UTC、`Z` 结尾。
- 响应信封：

```json
{"ok": true,  "data": {...}, "error": null}
{"ok": false, "data": null,  "error": {"code": "fencing_conflict", "message": "...", "fencing_token": 0}}
```

- HTTP 状态：200 成功；401 令牌无效 / 过期 / 未带；403 名单外用户 / 票据与登记的主机名不符；404 不存在；409 租约冲突 / 重复申请 / 状态不符；413 请求体过大；422 入参不合法；429 工位满载；502 模型网关错误；503 未配置网关 / 存储故障。

## 3. 端点

### 3.1 注册 `POST /v1/runners/register`（鉴权：票据）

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

`os` ∈ `linux | windows | macos | harmonyos | arm | container | browser`。
`isolation_level` ∈ `strong | workspace | degraded`（ADR-004：`strong` 只给有内核级边界的环境；鸿蒙 PC / macOS 一律 `degraded`，不得虚报）。

响应 `data`：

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

`renew_before_sec`（可选字段，缺省按 21600 理解）：令牌剩余有效期不足这么多秒时，Runner 应续期（§3.12）。

`task_types`（可选，缺省 `[]` = 不限）：工位**带执行器**的任务类型（`payload.type`）。认领只从这些类型里挑——只会跑 `ci.job` 的 Linux 工位不会把别的类型的任务领走白烧一次重试。非法项（非字符串 / 空）422。登记之后只能靠重新注册更新：Runner 升级带来新执行器（或改了配置）时，启动要发现「登记的 `task_types` 与现在不一致」并重新注册，否则领不到新类型的任务。

同一 `(tenant_id, hostname)` 重复注册 = 重新注册：工位 id 不变，负载计数归零，下发新令牌。错误：`ticket_invalid` / `ticket_expired` / `ticket_revoked` / `ticket_exhausted`（401）；字段不合法 422。

**票据限定主机名**（12-09 增；安全修复，迁移 024。控制面登记时检查）：签发票据（`POST /v1/runners/join-tickets`）时可以带可选的 `hostname`（1–253 个字符，与登记时的主机名同一条校验：非空、无首尾空白、无控制字符；不合法 422），这张票据就只能用来登记这个主机名；不带就是不限定。登记时的规矩：

- 票据限定了主机名：只能登记这个主机名；拿来登记别的主机名 → 403 `ticket_hostname_mismatch`。
- 票据没限定主机名：只能登记「这个租户里还没有工位记录」的主机名。主机名已经有工位记录（上面的重新注册：重装、令牌丢了、协议版本变化后的重新登记）时，必须用为这个主机名签发的票据，否则同样 403 `ticket_hostname_mismatch`。
- 重新注册成功后，这台工位此前签发的 `worker_token` 全部作废（旧令牌立刻 401 `auth_token_revoked`），应答里的新令牌照常使用；续期（§3.12）不受影响。常驻的 Runner 重新注册后改用新令牌即可，不需要别的配合。
- 主机名是 Runner 登记时自己报的：这条规矩不是设备认证，拿到为某主机名签发的票据的人可以在任何机器上用这个主机名登记。

错误码 `ticket_hostname_mismatch` 的文案：`这台主机名已经有工位记录，需要用为这个主机名签发的票据`。被拒的登记不留痕迹（票据用量不扣，工位记录不变）。

**工位组**（12-08 增；控制面 ADR-006，对应 GitHub Actions 的 runner 组）：工位属于哪个组由控制面决定——用票据登记时，进签发票据时指定的组（票据没指定就是租户的默认组）。登记请求与应答都不带组，Runner 不需要、也不能自己声明属于哪个组；重新登记不改变工位所在的组。

**协议版本**（12-09 增，协议 1.1；可选字段，只增加不修改）：请求体可以带 `"protocol_version": "1.1"`，说明这个工位讲 1.1。`version` 照旧发二进制版本，含义不变。控制面把 `protocol_version` 记在工位上，不带按 1.0 理解；要求 1.1 的任务只派给 `protocol_version` 不低于 1.1 的工位（§3.2）。

Runner 一侧：讲 1.1 的 Runner 每次注册都带 `protocol_version: "1.1"`，并把协议版本记进保存的登记信息。启动时发现保存的登记信息是旧版本的 Runner 留下的（没有记协议版本，或记的不是现在讲的版本），按「登记要与事实一致」处理（§5 第 10 条）：重新注册一次，控制面这才知道这个工位现在讲 1.1，之后不再重复；工位编号不变（同一 `(tenant_id, hostname)` 重复注册即更新）。重新注册需要票据，所以升级后的第一次启动要喂一次票据（主机名已经有工位记录，这张票据要为该主机名签发——见上面的「票据限定主机名」）。

### 3.2 认领 `POST /v1/runners/claim`（鉴权：工位令牌）

```json
{"capabilities": ["linux", "shell"], "isolation_level": "strong", "available_slots": 1}
```

响应 `data`（无任务时 `task` 与 `lease` 为 `null`、`grants` 为空数组）：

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

匹配规则：任务类型在工位登记的 `task_types` 里（未登记则不限）+ 能力子集 + 隔离级别够用（`strong` 工位可领一切；`workspace` 可领 `workspace`/`degraded`；`degraded` 只领 `degraded`）+ 退避到期 + 未过截止 + **工位所在的组用得上任务的仓库**（12-08 增：组对全部仓库开放，或任务的仓库授权给了这个组；工作流用 `runs-on` 的 `group:` 指定了组的任务，只有那个组的工位能领）+ 优先级。工位组由控制面按库里的记录判断，认领请求不带组。满载返回 429 `worker_at_capacity`（Runner 应视为忙，不重试直到有空槽）。

**长轮询**（12-08 增，可选字段，只增加不修改）：

- 请求体可以带 `"wait_ms": <0..控制面上限>`：没有可领的任务时，控制面最多把这次请求挂这么久，期间有任务入队就立刻认领并应答；到了期限仍然没有任务，回现在这样的空应答，并在 `data` 里带上 `"claim_wait_ms": <这次实际等的上限，毫秒>`。
- 不带 `wait_ms`（或为 0）时行为与从前完全一样：立刻回空应答，不带 `claim_wait_ms`。控制面自己的等待上限（缺省 20 秒）小于请求的 `wait_ms` 时按控制面的来，`claim_wait_ms` 回的是实际采用的上限。
- 工位一侧的约定：`claim_wait_ms` 大于 0 说明控制面确实替工位等过了，工位紧接着再发下一次认领（中间留一点间隔）；应答里没有这个字段说明控制面不支持长轮询（旧版本），工位退回按自己的轮询间隔（缺省 2 秒）认领。
- 等待期间工位要照常发心跳、续令牌——认领请求不能挡住工位的主循环。工位关停时中断在途的认领；工位有槽位空出时不要中断在途的认领（它可能刚好领到了任务，掐断会让那个任务白白等到租约过期），等它返回后立刻补一次认领。
- 客户端断开、控制面关停都会提前结束等待。每次重试认领都是独立的短事务，等待期间不占数据库连接、不锁工位这一行。

**任务树与协议要求**（12-09 增，协议 1.1；可选字段，只增加不修改）：`task` 对象里新增两个可选字段，应答顶层新增一个可选字段，都是有才带。

```json
"tree": {"tree_id": "...", "depth": 0, "parent_task_id": null},
"protocol": {"min_version": "1.1", "task_api": ["delegate", "ask", "return", "request-approval"]}
```

- `tree`：任务在任务树里时才有。根任务的 `depth` 是 0，`parent_task_id` 是 `null`；子任务的 `depth` 是父任务的 `depth` 加一。
- `protocol`：任务要求 1.1 时才有。`task_api` 列出这个任务允许作业经 Runner 的回环任务接口调用的任务树请求种类，本版固定为这四项（`delegate` / `ask` / `return` / `request-approval`，§3.16、§3.17、§3.19、§3.18）；回环任务接口与命令行外壳 `tasktool` 用同名的种类调用它们。
- `resume`（应答顶层，与 `task`、`lease` 并列）：任务是续做时才有，形状见 §3.20。

控制面的匹配规则因此增加一条：任务要求 1.1 时，只派给 `protocol_version` 不低于 1.1 的工位（§3.1）——只讲 1.0 的工位领不到带 `protocol` 的任务。

Runner 一侧：三个字段都没有，或者控制面本来就不支持 1.1，行为与 1.0 完全一样。`tree`、`protocol` 写坏了（不是对象、`depth` 不是整数之类）不影响认领：`tree` 按没有处理，`protocol` 按没有处理——作业拿不到回环任务接口（§3.16）。**`resume` 写坏了不能按「没有」处理**：续做的任务从头再跑一遍会把子任务再委派一次，所以 Runner 一步都不执行，按基础设施错误上报（`/fail`，`is_infra_error: true`，§3.20）。

**源码直连**（12-09 增，协议次版本 1.2；可选字段，只增加不修改）：应答 `data` 的顶层还可以带一个可选的 `source`，与 `grants` 并列，有才带——控制面用它告诉工位，这个任务的源码由工位自己向代码托管平台取（形状与规则见 §3.23）。**应答里没有 `source`，或者它写坏了（不是对象、`mode` 不是字符串之类），都按没有处理**：认领照常成功，源码照旧经 §3.15 由控制面转发，工位的行为与 1.1 完全一样。

### 3.3 开始执行 `POST /v1/runners/tasks/{task_id}/start`（工位令牌 + fencing 头）

无请求体。`claimed → running`：这是任务离开「已认领」的唯一入口——结果 / 失败 / 申请审批都只接受 `running` 状态的任务，跳过这一步它们必然返回 409。控制面在此落 `started_at` 并记 `task.started`。响应 `data`：`{"status": "running"}`。

### 3.4 心跳 `POST /v1/runners/heartbeat`（工位令牌）

```json
{"task_id": "uuid 或 null", "fencing_token": 7, "running_tasks": 1, "available": true, "progress": {"step": 3}}
```

响应 `data`：`{"lease_expires_at": "...", "renewed": true, "task_status": "running"}`。空闲工位也要心跳（`task_id` 为空），否则会被判离线。带 `task_id` 时同时续租；租约已失返回 409 `fencing_conflict`。

`available`（12-08 更正）：工位此刻还有没有空着的并发槽位，控制面把它写进工位的 `available` 标志，认领时先看这个标志。**任务级心跳也要如实填**——并发上限大于 1 的工位，只要还有空槽就是 `true`。（以前 Runner 的任务级心跳一律填 `false`，工位上有任务在跑时其余空槽因此领不到任务，要等下一次工位级心跳才恢复。）

`task_status`（带任务时才有，否则 `null`）：任务此刻的状态——`claimed` / `running` / `waiting_human` / `verifying`，另有 `cancel_requested`（见下）。Runner 申请审批后任务在 `waiting_human` 等人裁决，**这一段只有心跳是通的**（任务级回写都 409），靠它区分「还在等」和「已批准（回 `running`）」；被拒绝则租约已释放，心跳得到 409。

`cancel_requested`（12-07 增）：控制面已请求取消这个任务（run 被取消），但**租约仍然有效**，在等 Runner 把这个任务交回来。它和 409 不是一回事：Runner 不丢弃任务，而是按任务类型收场。

- `ci.actions` 作业：终止正在运行的那一步，后面的步骤照常求值——没写 `if` 的跳过，`if: always()` / `cancelled()` 的照常执行（所以收尾步骤能跑），然后写结果文件、上传作业日志、`/result`，作业结论是 `cancelled`（§3.13 执行规则第 9 条）。收尾步骤不一定有尽头：从收到 `cancel_requested` 起算一个宽限期（缺省 5 分钟，工位环境变量 `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` 可改，最长 1 小时），到期任务还没结束就强制停止，改走 `/fail`。
- 其它任务类型：立刻停止，`/fail`。
- 等待人工审批时收到：不再等裁决，同样立刻停止，`/fail`。

这些 `/fail` 都是 `is_infra_error: false`（取消不是基础设施故障），`error` 说明任务是被取消的（「操作已被取消」等）；收尾的那次进度上报（§3.5，`phase: "failed"`）里带 `cancelled: true`，宽限期到了才停下的（收尾步骤没有跑完）另带 `cancel_grace_exceeded: true`。控制面不回这个取值时，Runner 的行为与从前一样：取消的任务只有 409 可见，立刻停手（见总则）。

**任务树相关的状态**（12-09 增，协议 1.1）：`task_status` 另有三个取值——`waiting_children` / `waiting_answer` / `ready_to_resume`（§3.22）。任务进入这三个状态时租约已经交还控制面，不再占着工位。Runner 在心跳里收到它们，就知道这次租约已经交还：停止这个任务的作业，不再对它回写（没有 `/result`、`/fail` 可发），清理工作目录（§3.22）。它之后对这个任务的心跳与回写得到 409 也是这个缘故，属于正常情况，不是失联。

**带任务的心跳要密**（12-09 增，协议 1.1）：任务运行期间带 `task_id` 的心跳，间隔不超过 10 秒（Runner 的环境变量 `OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS` 可改，1–300 秒）。取消请求（上面的 `cancel_requested`）与交还状态都是靠心跳带回工位的，45 秒一拍太久。讲 1.1 的 Runner 实际按三者里最短的走：控制面给的 `heartbeat_interval_sec`、租约 TTL 的三分之一、这个上限；空闲工位的心跳（`task_id` 为空）仍按 `heartbeat_interval_sec`，不受影响。

### 3.5 进度 / 检查点 `POST /v1/runners/tasks/{task_id}/report`（工位令牌 + fencing 头）

```json
{"progress": {"step": 3, "note": "running tests"}, "checkpoint_ref": "cp/9a7b/0004"}
```

### 3.6 产物 `PUT /v1/runners/tasks/{task_id}/artifact`（工位令牌 + fencing 头）

请求体为原始字节；可带 `X-Ohpcd-Sha256` 声明摘要（不符则 422 拒收）。响应 `data`：`{"result_ref": "...", "sha256": "...", "bytes": 12345}`。
控制面存储故障（磁盘满 / 目录只读 / 权限）→ 503 `storage_error`：Runner 按**基础设施错误**上报 `fail`（任务不计次，退避后重排）。
一条任务只有这一个产物槽位。Actions 作业的结果文件（§3.13）占着它，作业的完整步骤日志另走 §3.14。

### 3.7 结果 `POST /v1/runners/tasks/{task_id}/result`（工位令牌 + fencing 头）

```json
{"result_summary": {"success": true, "result": {...}, "tests": {"passed": true, "failed": 0}},
 "result_ref": "<3.5 返回的 result_ref>",
 "cost": {"token_in": 3200, "token_out": 610, "money": 0.012}}
```

任务进入 `verifying`，该任务的 scoped token 全部撤销。**这是自报摘要**：是否 `completed` 由验收器决定。
进入 `verifying` 之后租约不再属于工位，任务级写操作一律 409——要在结果之外补交的东西（作业日志，§3.14）必须在这之前传完。

任务树里的任务（12-09 增，协议 1.1）多一个去向：它还有未结束的委派时，经 `/result` 交回不进入验收，而是转入 `waiting_children` 等子任务，应答 `data` 的 `status` 是 `waiting_children`——属于正常情况，不是错误。详见 §3.19、§3.22。

请求体另有一个可选的 `source` 对象（12-09 增，协议次版本 1.2）：这个任务的源码**实际上**是怎么取的——直连成功，还是直连失败后退回了控制面转发，退回的原因是什么。形状见 §3.23。没有取过源码的任务（作业里没有 `actions/checkout`）不带。

### 3.8 失败 `POST /v1/runners/tasks/{task_id}/fail`（工位令牌 + fencing 头）

```json
{"error": "构建失败：…", "is_infra_error": false}
```

`is_infra_error=true`（网络、磁盘、模型网关故障）不计入 attempts（ADR-001）。响应 `data`：`{"status": "queued" | "dead_letter"}`。

### 3.9 申请审批 `POST /v1/runners/tasks/{task_id}/ask-approval`（工位令牌 + fencing 头）

```json
{"action": "publish", "target": "registry/ohpcd", "reason": "发布适配包"}
```

任务进入 `waiting_human`。响应 `data` 为审批请求（`status` 为 `pending` 或 `auto_rejected`——后者表示请求文本疑似提示词注入，已被自动拒绝，任务终结，**Runner 不得继续执行**）。批准后任务回 `running`，用**同一个** fencing_token 继续上报。

协议 1.1（12-09）另有 `request-approval`（§3.18），与本节是两件事，两者并存：本节的 `ask-approval` 让任务停在 `waiting_human`，**工位不释放**，批准后同一进程继续；`request-approval` 让人来批准的同时**释放工位**，批准后任务重新排队、被认领后续做。本节的行为没有变化。

### 3.10 换明文 `POST /v1/credentials/resolve`（鉴权：scoped token）

无请求体。响应 `data`：`{"label": "git:read", "value": "<明文>"}`。每次换取都入审计。任务离开工位后 401。

标签有三种。普通标签（如 `git:read`）指租户凭证库里的一个条目；**仓库密钥**用保留写法 `repo:<仓库 id>:<密钥名>`，**环境密钥**用保留写法 `env:<环境 id>:<密钥名>`，都由控制面按仓库管理——仓库接入页上只能看到名字和更新时间，值写入后读不回。调度 `ci.actions` 作业时，控制面把作业的表达式里引用到的密钥（`secrets.<密钥名>`）逐个列进任务的 `credentials_scope`：仓库里有的，列仓库密钥的标签；作业声明了环境（`jobs.<id>.environment`）、环境的保护规则（必需的审查者、等待计时器、部署的分支与标签）都已通过、并且这次运行不需要人工放行时，环境里有的同名密钥再列一条环境密钥的标签。认领时照常发授权；换明文、撤销、审计与普通标签是同一套。

两种密钥同名时以环境密钥为准：Runner 在作业开始前先换仓库密钥、再换环境密钥，不管授权范围里谁排在前面。环境密钥的标签只发给这样的作业（控制面在签发时核对：任务必须是构建编排为「写了这个环境、保护规则已通过」的作业排出的，否则不给授权）。等审查的作业、fork 的合并请求触发的运行（放行之后）都拿不到环境密钥。密钥只进表达式求值，日志与结果里一律写成 `***`。

### 3.11 取模型 key `POST /v1/runners/tasks/{task_id}/llm-key`（工位令牌 + fencing 头）

仅当任务的 `payload.llm.required` 为真时才有意义。响应 `data`：`{"key": "<LiteLLM 虚拟 key>", "key_id": "<sha256>"}`——key 明文只在这里出现一次，不进任务 payload、不进审计。任务已超预算 → 403 `budget_exceeded`（之后永远拿不到 key）；控制面未配置模型网关 → 503 `llm_not_configured`。

### 3.12 续期 `POST /v1/runners/renew`（鉴权：工位令牌，且必须仍有效）

无请求体。持一枚**尚未过期、未吊销**的 `worker_token` 换一把新的（又是 24 小时），不需要票据。响应 `data` 与 `register` 同形（少 `heartbeat_interval_sec`）：

```json
{"worker_id": "uuid", "tenant_id": "uuid", "worker_token": "<新令牌，只在此处出现一次>", "expires_at": "…", "renew_before_sec": 21600}
```

规则：

- 什么时候续：剩余有效期 < `renew_before_sec`（注册与续期响应都带）。Runner 在心跳节拍上检查即可。
- 续期之后：出示的那枚旧令牌只再活 10 分钟（响应在途中丢了，Runner 还能拿它再续一次），该工位其余仍有效的令牌立即作废。Runner 拿到新令牌必须**立刻保存替换**旧令牌——写进密钥库（§5 第 4 条；在工位应用里运行的 Runner 经身份通道交给工位应用保存，§3.24），不写文件。
- 续期链上限由控制面配置（`worker_token_max_lineage_days`，缺省 30 天，0 = 不封顶）：从最近一次凭票据注册算起。超限返回 401 `auth_token_lineage_expired`——只能带票据重新注册（重新注册即开启新的链）。上限越短越安全、运维越重（票据要人来签），由部署方取舍。
- 令牌已过期（`auth_token_expired`）、已吊销（`auth_token_revoked`）不能续：没有「过期了还能续」的宽限。
- 审计：工位链记 `worker.token_renewed`（只有 jti 与到期时间，不含令牌）。

### 3.13 Actions 作业 `payload.type = "ci.actions"`（12-03 增；同日接上表达式引擎）

控制面是 Actions 服务端的那一半（ADR-005）：它把 workflow 编译成作业 DAG，**每个作业是一条任务**，由工位执行步骤。工位要领这类任务，注册时 `task_types` 必须含 `ci.actions`（Runner 缺省已登记）。任务一律 `isolation_requirement = strong`、`max_attempts = 1`；`credentials_scope` 只列这个作业用到的仓库密钥（标签写法见 §3.10），用不到密钥的作业是 `[]`。

Runner 的步骤循环照 actions/runner 的 `StepsRunner.cs`：每一步先求步骤 `env`，再求 `if`，运行，处理这一步写的文件命令（`GITHUB_ENV` / `GITHUB_OUTPUT` / `GITHUB_PATH` / `GITHUB_STEP_SUMMARY`），**失败了才**求 `continue-on-error`。步骤失败后循环不中断：后面每一步的 `if` 照常求值，没写状态函数的（包括没写 `if` 的）记 `skipped`。作业被请求取消后也是这样（见下面「执行规则」第 9 条）。

认领响应里的 `task.payload`：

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

| 字段 | 含义 |
|---|---|
| `id` / `name` | 作业 id（workflow `jobs` 下的键）/ 展示名（矩阵展开后带组合后缀） |
| `needs` | 依赖的作业 id |
| `runs_on` | 能力要求（= 任务的 `capabilities_required`；`ubuntu-*` → `linux`，`macos-*` → `macos`，`windows-*` → `windows`） |
| `env` | 作业级 env（workflow 级已合并进来），值一律是字符串，可以含 `${{ … }}` |
| `defaults` | `defaults.run`（workflow 级与作业级按键合并）：`shell` / `working-directory`，可以含 `${{ … }}` |
| `timeout_sec` | 作业超时，单位**秒**（`jobs.<id>.timeout-minutes` × 60；缺省 21600；控制面只收常量） |
| `continue_on_error` | 作业级开关（布尔） |
| `outputs` | 作业声明的 outputs：键 → 原文（值常是 `${{ steps.<id>.outputs.<键> }}`）；全部步骤跑完后由 Runner 求值 |
| `steps[]` | 步骤，键名同 Actions，见下表 |
| `matrix` | 本行（矩阵展开后）的取值；Runner 侧的 `matrix` 上下文就是它。控制面的编译期校验用的是把 `${{ matrix.轴 }}` 换成常量之后的值 |
| `context` | GitHub 同形的上下文快照，控制面在**调度那一刻定格**：`github`（run 与仓库身份、`event`）、`needs`（只含它依赖的作业：`result` + `outputs`）、`vars` / `inputs`、`strategy`（见下） |
| `source` | 源码说明，内置 `actions/checkout` 用它（见下面「uses 步骤」）：`available`（布尔）、`repository`（`owner/name`）、`ref`（要检出的版本）、`sha`（提交号）。整个键没有、或 `available` 不是 `true` = 控制面没有提供源码：`actions/checkout` 步骤失败并说明原因，别的步骤不受影响 |
| `actions_base_url` | 远端动作（`uses: <owner>/<repo>@<版本>`）从哪个站点下载：`https://主机[/前缀]`，不带查询串、片段、用户名。可选项，缺省 `https://github.com`；写了但不合法算写错了（预检不过） |
| `container` | 作业容器（`jobs.<id>.container`）：镜像名字符串，或带 `image` 的对象（对象里的其余键 `credentials` `env` `ports` `volumes` `options` 这一版 Runner 不读）。可选项，不写 = 作业直接跑在工位上。执行方式见下面「作业容器与服务容器」 |
| `services` | 服务容器（`jobs.<id>.services`）：服务名 → 带 `image` 的对象；`image` 是空字符串 = 这个服务不启动（条件服务的写法）。可选项 |
| `environment` | 作业声明的环境（`jobs.<id>.environment`）：环境名字符串，或带 `name`（必填）与 `url`（可选）的对象。可选项，不写 = 这个作业不关联环境。见下面「作业环境」 |
| `secret_aliases` | 密钥别名（由作业级 `uses` 展开出来的作业才有）：密钥名 → `{"secret": 仓库密钥名}` 或 `{"value": 定值}`，二选一。可选项，见下面「密钥别名与被调用的工作流里的作业 id」 |
| `called_job_id` | 上面的作业在它被调用的工作流里的作业 id，`github.job` 取它。可选项（同样只有展开出来的作业才有），不写 = `github.job` 就是 `id` |
| `position` | 作业在 run 里的序号（按工作流文件里的顺序，被依赖的作业在前）。可选项，只给控制面认领任务时排序用——同一次建出来的几条任务按它被认领；Runner 不读它 |
| `artifact.path` | 结果文件在工作目录里的相对路径（缺省 `.ohpcd-ci/job-result.json`） |

`context.github` 的键：`event_name` `event` `sha` `ref` `ref_name` `ref_type` `repository` `repository_owner` `workflow` `workflow_ref` `workflow_sha` `run_id` `run_number` `run_attempt` `actor` `triggering_actor` `head_ref` `base_ref` `job`（= 作业 id，不是展示名；Runner 不读这里的 `job`，自己定，见下面「密钥别名与被调用的工作流里的作业 id」）。`actor` / `triggering_actor` 是用户名字符串。Runner 运行时再补 `action` `event_path` `workspace` `env` `path`，`token` 固定为 null；复合动作的子步骤另有 `action_path` `action_status` `action_repository` `action_ref`（见下面「uses 步骤」）。托管方相关的键（`api_url` / `server_url` / `graphql_url` / `ref_protected` / `repository_id` / `repository_owner_id` / `actor_id`）接入层在事件里带了才有，没有不编造。

`context.strategy`：矩阵作业是 `fail-fast`（没写就是 `true`）、`job-index`（从 0 起）、`job-total`，写了 `max-parallel` 才有 `max-parallel`；非矩阵作业是 `{}`。

`context.vars`（12-08 起带仓库变量）：这个仓库的全部变量（键一律大写；对照 GitHub 的配置变量，明文、不保密）+ 作业引用的环境的变量（同名的以环境变量为准）+ 作业里引用到却没有设置的名字（值是空串——同 GitHub，没设置的变量取到空串而不是 null）。一个都没有时是 `{}`。它是调度那一刻的快照：之后改了变量，已经派出去的任务不受影响。`vars` 之外没有别的变化：引用它的表达式（`${{ vars.APP_NAME }}`、`${{ vars['APP_NAME'] }}`）照 §3.13「表达式」的规则求值，名字不分大小写。

**作业容器与服务容器**。GitHub 的规则：用到作业容器或服务容器的作业必须是 Linux Runner，自托管 Runner 必须是装有 Docker 的 Linux 机器。Runner 认得出 `job.container` / `job.services`，但**这一版还不能在容器里执行作业**；作业用得上容器运行时时（作业容器有镜像，或至少一个服务容器有镜像），Runner 在宿主上依次找 `docker`、`podman`，两种结果都在 Set up job 这一步失败——一步不跑，结果文件 `conclusion: failure`、`steps: []`，上报 `preflight_failed`：

- 找不到：`error` 是 `unsupported: job.container、job.services（redis）（作业容器与服务容器需要 Docker，这台工位上没有找到 docker 或 podman；GitHub Actions 的规则相同：自托管 Runner 必须是装有 Docker 的 Linux 机器）`；
- 找得到：`error` 说明这台工位上有容器运行时，但这一版 Runner 还不能在容器里执行作业。

也就是说这样的作业不会被当作「没写容器」直接派到工位上跑。位置里只列用得上的那些（只有服务容器时没有 `job.container`），服务按名字排序；文案里只有键名与服务名，不带镜像名（镜像可以是由密钥求出来的）。`job.container` 写成了对象却没有 `image`（或 `image` 是空串）是写错了，同样预检不过；服务容器的 `image` 为空不算。

**作业环境**。GitHub 里作业可以声明一个环境（`jobs.<作业>.environment`）。环境的保护规则（必需的审查者、等待计时器、部署分支与标签）与环境密钥、环境变量由控制面处理，规则都通过之后作业才会派到工位。Runner 这边只有两件事：环境名写进结果文件的 `environment`；`url` 在全部步骤结束之后求值（上下文同作业的 `outputs`，见上面「表达式」；求值失败算作业失败，败在 Complete job；作业超时的时候不求），结果写进 `environment_url`。环境名里可以写表达式，能用的上下文是 `github` `needs` `strategy` `matrix` `vars` `inputs`（控制面一般在派任务之前已经求好）；环境名为空是写错，预检不过。

**密钥别名与被调用的工作流里的作业 id**。控制面把作业级 `uses`（一个作业调用另一个工作流）展开成普通作业下发，`id` 写成「调用方 / 被调用的工作流里的作业」（例 `deploy/build`）。被调用的工作流里写的密钥名与作业 id 要照原样对上 GitHub，所以这两个键只在展开出来的作业上有：

- `secret_aliases`：被调用的工作流里的 `secrets.<名字>` 取什么。`{"secret": 名字}` 取这个作业拿到的仓库密钥里叫这个名字的那个（名字不分大小写）；`{"value": 值}` 是不保密的定值（调用方传的是字面量，或不含密钥的表达式）。Runner 在作业开始前按它改写 `secrets` 上下文：别名指到的仓库密钥这个作业没有拿到时是空串（同 GitHub：没传的密钥是空的），哪怕仓库里正好有一个同名的密钥；定值不登记打码。别名指到的名字只在任务拿到的仓库密钥里找，不会撞上另一个别名刚换上的值。每个作业至多 100 个别名，密钥名至多 64 个字符、只能由字母、数字、下划线组成且不以数字开头，定值至多 4096 个字符。
- `called_job_id`：`github.job` 是这个值，不是 `id`（至多 200 个字符）。载荷里的 `context.github.job` 不算数——Runner 一律自己定：没有 `called_job_id` 就是 `id`。

这两个键写得不对（`secret_aliases` 不是对象、名字不合法、每项不是 `{"secret"}` 与 `{"value"}` 二选一；`called_job_id` 不是字符串或太长）与 `job.id`、`job.steps` 这些写错一样，是任务级失败（§3.8 的 `/fail`，不写结果文件），错误指到位置（例 `job.secret_aliases.a 必须是 {secret: 名字} 或 {value: 值}`）。

`steps[]` 的键：

| 键 | 取值 | 缺省 |
|---|---|---|
| `run` | 脚本原文，可以含 `${{ … }}`（与 `uses` 二选一） | — |
| `name` | 步骤名，可以含 `${{ … }}` | `Run <脚本第一行>`（同 Actions）；`uses` 步骤是 `Run <uses 的写法>`（例：`Run actions/checkout@v4`） |
| `id` | 步骤 id | — |
| `uses` | 动作：`actions/checkout@<版本>`、`./<路径>`、`$/<路径>` 或 `<owner>/<repo>[/路径]@<版本>`，见下面「uses 步骤」。可以含 `${{ … }}`（运行到这一步时求值） | — |
| `with` | 动作的输入：键 → 字符串，值可以含 `${{ … }}`。只能写在有 `uses` 的步骤上 | 无 |
| `shell` | shell 的写法（见下文），可以含 `${{ … }}`；没给用 `defaults.run.shell` | 平台缺省：Linux / macOS 是 `bash`，Windows 是 `pwsh` |
| `env` | 步骤级 env，叠在作业级之上；值可以含 `${{ … }}` | `{}` |
| `working-directory` | 工作目录内的相对路径（不越界、不用反斜杠；`.` 就是任务工作目录），可以含 `${{ … }}`。目录不存在就先建出来 | `defaults.run.working-directory`；再没有就是任务工作目录 |
| `if` | `true` / `false`，或字符串：表达式（`github.event_name == 'push'`， `${{ }}` 可省）或整段 `${{ … }}` | `true` |
| `continue-on-error` | `true` / `false`，或表达式字符串 | `false` |
| `timeout-minutes` | 数字，单位**分钟**（可以是小数：`0.5` = 30 秒），或表达式字符串（求值结果要是正数） | 只受作业超时约束 |

**位置里的序号从 1 起**：控制面的编译错误（`jobs.build.steps[1].timeout-minutes 必须是正数`）、Runner 报错里的位置（`unsupported: steps[1].uses`）、结果文件的 `steps[].number` 是同一个数——`steps[1]` 是第一个步骤，和 GitHub 页面上的步骤号一致。

**表达式**。能写表达式的地方，和那里能看到的上下文（同 GitHub 文档「上下文可用性」）：

| 位置 | 可用的上下文 |
|---|---|
| `job.env.<键>` | `github` `needs` `strategy` `matrix` `vars` `inputs` `secrets` |
| `job.defaults.run.shell` / `.working-directory` | 上一行的全部 + `env`（此时只有作业级 env） |
| `job.outputs.<键>`；步骤的 `continue-on-error` `name` `run` `shell` `working-directory` `env` `timeout-minutes` `with.<键>` | 上一行的全部 + `job` `runner` `steps` |
| 步骤 `if`、步骤 `uses` | 上一行的全部去掉 `secrets`（密钥不能直接进条件判断，也不能拼进动作的引用）；`if` 里另有状态函数 `success()` `failure()` `cancelled()` `always()` |
| 复合动作的 `runs.env.<键>` | 调用它的那一步的上下文（同步骤的 `env`：此时这一步的 `env` 已求出） |
| 复合动作子步骤的各处（`if` `run` `uses` `with` `env` ……） | 同作业里的步骤，但有三处不同：`inputs` 是**这个动作**的输入；`steps` 只含这个动作自己的子步骤；`github` 多出 `action_path` `action_status` `action_repository` `action_ref`。子步骤 `if` 里的状态函数看的是这个动作自己的结果 |
| 复合动作的 `outputs.<键>.value` | 全部子步骤结束后求值，上下文同子步骤，没有状态函数 |
| `job.environment`（环境名） | `github` `needs` `strategy` `matrix` `vars` `inputs` |
| `job.environment.url` | 同作业 `outputs` 的全部（`github` `needs` `strategy` `matrix` `vars` `inputs` `env` `job` `runner` `steps`），没有状态函数、不能引用 `secrets`、不能用 `hashFiles()` |

- 语法与函数就是控制面编译期校验的那一套（语料 `protocol/expr-cases.json`，控制面与 Runner 用同一份对拍）：字面量；上下文取值（点取值、下标取值、动态下标 `a[b.c]`、对象筛选 `a.*` 与 `a[*]`）；比较与逻辑运算（`==` `!=` `<` `<=` `>` `>=` `&&` `||` `!`）；函数 `contains` `startsWith` `endsWith` `format` `join` `toJSON` `fromJSON` `case`；`if` 里的状态函数；Runner 上的 `hashFiles()`（见下）。表达式里没有算术：`1 + 2` 是语法错误。函数的参数个数在解析时检查，少了、多了都是写错。`format`、`join`、`toJSON` 的结果，以及一段文本里 `${{ … }}` 求值出的字符串，至多 1 MiB（1048576 个字节；自定的上限，防的是嵌套放大——外层函数的结果成倍长于内层），超过是求值出错。此外每一次求值另有两项总限额：函数调用至多 1000 次；函数调用返回的字符串（`join`、`case` 这样原样返回参数的也算）与混排文本渲染出的整段文本合计至多 4 MiB（4194304 个字节；自定的上限，防的是把许多各自不超限的运算串起来）。一次求值指一处 `${{ … }}` 的最外层求值，里面嵌套的调用、混排文本里的各个表达式共用这一份；没有求值到的不计（`&&` / `||` 短路掉的一边、`case` 没选中的值）；引用上下文里的值与字面量不计。超过同样是求值出错。控制面与 Runner 的取值、计法相同。
- 写法：字符串用单引号包住，字符串里连续两个单引号表示一个引号（`'it''s'` 是 `it's`）；反斜杠是普通字符，没有转义（`'a\nb'` 是 4 个字符）；双引号字符串与单引号等价（我方扩展）。上下文名、函数名、属性名都不区分大小写（`GitHub.event_name`、`tojson()` 都可以）；例外是 `env` 的第一层键，在 Linux / macOS 工位上区分大小写（Windows 工位不区分）。取不到的属性、不合法或越界的下标是 null，不报错（字符串化是空串）：`a.x.y`、`arr[5]`、`arr[-1]` 都得 null。`toJSON` 输出带 2 空格缩进的多行 JSON。一段文本恰好只有一个 `${{ … }}` 时保留表达式的类型：结果是数组或对象而这里要的是字符串（`env`、`run`、`with`……的值），求值出错，这一步失败；与别的文字混排时数组输出 `Array`、对象输出 `Object`。
- 没写 `if` 等于 `success()`：有步骤失败之后，后面的步骤默认全部 `skipped`；`if: failure()` / `always()` 为真的才跑。作业被请求取消后同理：没写 `if` 的与 `if: failure()`（没有步骤失败时）的跳过，`if: always()` / `cancelled()` 的照常执行（见下面「执行规则」第 9 条）。
- `job` 上下文只有 `status`（`success`；有步骤硬失败之后是 `failure`；作业被请求取消之后是 `cancelled`，之后的收尾步骤失败也不改回 `failure`）。`runner` 上下文：`name` `os` `arch` `temp` `environment`。`steps` 上下文只有写了 `id` 且已执行过的步骤：`steps.<id>.outputs.<键>` / `.outcome` / `.conclusion`（同结果文件里的两个字段）。`matrix` 上下文 = `job.matrix`。
- `env` 上下文是 workflow / 作业 / 步骤设的变量加上 `GITHUB_ENV` 写入的变量，每一步不同；不含后端基础环境和下面「缺省环境变量」那一层。步骤自己的 `env` 对本步的 `if` / `run` 可见，但求步骤 `env` 本身时还看不到它。复合动作的子步骤与 JS 动作另加上这个动作的 `runs.env`。
- `secrets` 上下文是这个作业拿到的仓库密钥。`secrets.<密钥名>` 取到密钥值（字符串），作业没拿到的密钥取到空串，不报错。引用不分大小写，同 GitHub：`secrets.token` 与 `secrets.TOKEN` 是同一个密钥（仓库里的密钥名一律按大写存，控制面列进授权范围的标签里也是大写的名字）；下标取值（`secrets['token']`）同样不分大小写；`contains(secrets, 'token')` 是假——`contains` 的第一个参数是对象时结果恒为假（同 GitHub），判断有没有某个密钥用 `secrets.<密钥名> != ''`。密钥只进表达式求值，不进环境变量、不写任何文件——要用它，就把值赋给某个变量（`env: { TOKEN: ${{ secrets.TOKEN }} }`）。能写 `secrets` 的位置见上表（步骤 `if` 里引用 `secrets`，预检就判出来，一步不跑）；复合动作内部同样看不到它，要传进去得由调用它的那一步经 `with` 传入。作业日志、结果文件里的输出尾段、作业摘要，以及步骤的展示名（`name` 里引用了密钥时，求值之后先打码），密钥值一律写成 `***`（打码在工位上做，明文只在工位进程的内存里有过）。
- `hashFiles(模式, …)` 在 Runner 上计算：在任务的工作目录里按模式找文件，对每个文件算内容的 SHA-256，再把这些 32 字节的摘要依次算进一个外层的 SHA-256，结果是外层摘要的 64 位十六进制文本；没有匹配的文件是空串。
  - 能用的位置：步骤的 `if` `env` `with` `run` `name` `working-directory` `continue-on-error` `timeout-minutes` `shell`，以及复合动作里的这些位置、复合动作的 `runs.env` 与 `outputs`。不能用的位置：作业 `env`、`defaults.run`、作业 `outputs`、步骤 `uses`——写了预检就判出来，一步不跑（是写错，不是「不支持」）。
  - 模式相对于工作目录：`*` 匹配一段里任意一串字符（不含 `/`），`?` 是一个字符，`[abc]` `[a-z]` `[!abc]` 是一个字符，`{a,b}` 是几种写法任选其一，开头的 `./` 可以省略。`**` 单独占一段时（`src/**`、`**/*.json`）匹配零到多层目录；和别的字符写在同一段里时（`a**.txt`）只是普通的 `*`。只算普通文件。越出工作目录的写法（`../`、绝对路径）匹配不到任何文件。
  - 缺省不跟随符号链接；第一个参数写 `--follow-symbolic-links`（不分大小写）时跟随，但目标要在任务目录之内才算。读文件一律从任务目录出发打开，读不到任务目录之外的文件（工作目录必须位于任务目录之内）。不进入任何名叫 `.git` 的目录，也不进入任务目录下 Runner 自己的 `.ohpcd-ci`。
  - 匹配到的文件按相对路径的字节顺序排序，结果确定。整个计算限时 120 秒；超时、读不了都算求值出错（按所在字段的处理，同上面「求值顺序与出错处理」：`name` 用原文、`timeout-minutes` 不生效，其余算这一步失败）。

求值顺序与出错处理：

1. 作业开始：`job.env`（按键名排序逐个求）→ `defaults.run.shell` / `working-directory` → 写 `GITHUB_EVENT_PATH` 文件。出错（求值失败、求出来的 `working-directory` 越界、`shell` 是 `cmd` 或自定义 shell 里没有 `{0}`）：一步不跑，`conclusion: failure`、`steps: []`，`error` 指到位置，上报 `preflight_failed`。
2. 每一步：步骤 `env` → `if`（假 → `skipped`）→ `name`（求值失败不致命，用原文）→ `timeout-minutes`（求值失败只记 `notes`，不设步骤超时）→ `shell` / `working-directory` / `run`（求值失败，或求出来的 `working-directory` / `shell` 不合规 = 这一步失败）→ 进程 → 文件命令 → 失败了才求 `continue-on-error`。`uses` 步骤把中间的「`shell` / `working-directory` / `run`」换成求 `uses` 与 `with`，没有 `shell`。
3. 全部步骤之后：`job.outputs`。某个键求值失败：作业结论改成 `failure`（原本就是失败的不变），`error` 写明键。

`if` 和步骤 `env` 求值失败也算这一步失败，但**不受 `continue-on-error` 影响**（同 actions/runner：这两个求值在 `continue-on-error` 之前，而且它根本不会被求）。

**结果文件**（Runner 写到 `job.artifact.path`，再经 §3.6 上传）：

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

- `conclusion`：作业结论 `success | failure | cancelled | timed_out`。控制面只认这个字段；它不在集合里时按 `result_summary.success` 兜底。
- `steps[]`：按执行顺序。`outcome` 是这一步本身的结果（`continue-on-error` 之前），`conclusion` 是之后的结论；取值都是 `success | failure | skipped | cancelled`。步骤失败而 `continue-on-error` 为真：`outcome: failure`、`conclusion: success`。`number` 从 1 起；`started_at` / `completed_at` 是 ISO8601 UTC；`exit_code` 是进程退出码（没起进程、或被杀时为 `null`；`uses` 步骤：JS 动作是 node 进程的退出码，复合动作是失败的子步骤里起了进程的那个的退出码，内置 `actions/checkout` 恒为 `null`）；`duration_ms` 进程跑了多久（`uses` 步骤是这一步从开始到结束的用时）；`stdout_tail` / `stderr_tail` 是输出的末尾，各至多 1 KiB（每一步的完整输出在作业日志里，见 §3.14）；`error` 只在这一步有话要说时出现（`timed_out`、`cancelled`、`被信号 SIGTERM 终止`、`找不到 shell 可执行文件：…`、`工作目录建不出（…）`、求值失败的原因、文件命令的格式错）；`notes` 是不影响结论的提醒（没生效的 `timeout-minutes`、被忽略的 `GITHUB_ENV` 赋值……），至多 4 条。`if` 为假的步骤记 `skipped`（没有起止时间）；作业超时之后没轮到的步骤不写（被请求取消的作业会把后面的步骤都走完，见「执行规则」第 9 条）。
- `outputs`：作业声明的 outputs 的值（字符串）；控制面只保留声明过的键，传给下游的 `context.needs`。
- `summary`：各步 `GITHUB_STEP_SUMMARY` 按步骤顺序拼起来的作业摘要（Markdown）；一步都没写就没有这个键。
- `annotations`：这个作业的注解，按出现的先后（见下文「注解」）；一条都没有就没有这个键。`annotations_dropped`：因为上限（每个作业 50 条）或者结果文件的预算没记下的条数，为 0 时没有这个键。
- `error`：作业级说明（字符串或 `null`）：哪一步为什么失败、超时的上限、不支持的写法。
- `environment` / `environment_url`：作业声明了环境（`job.environment`）时才有。`environment` 是环境名（至多 255 个字符）；`environment_url` 是作业结束时求出来的部署地址（写了 `url` 且求出来不是空串才有，至多 2048 个字符），里面出现密钥值时写成 `***`。
- 大小：整个文件不超过 56 KiB（控制面只保留 64 KiB 以内的结果，超了只剩结论）。超了先丢所有 `stdout_tail`，再丢所有 `stderr_tail`，再丢 `summary` 和 `notes`，再把注解的文字截到 512 个字符、从最后一条往前丢（丢了几条记在 `annotations_dropped` 里）；再不够才把 `outputs` 的值截到 512 个字符；步骤结论与退出码永远保留。

**上报**：`POST …/result`（§3.7）的 `result_summary` 固定为

```json
{"success": false, "conclusion": "failure", "result": <结果文件的内容原样>}
```

验收断言的 root 是 `result_summary.result`，所以结果文件的内容必须**原样**放进 `result`。执行期间经 §3.5 上报进度：每步进入 `running`，结束时报 `done` / `failure` / `cancelled` / `skipped`（带 `step`、`steps_total`、`step_name`、`duration_ms`；失败之后、取消之后被跳过的步骤也报 `skipped`）；预检不过、或作业初始化（上面求值顺序第 1 条）出错，报一次 `preflight_failed`（带 `job`、`error`）。

作业每一步的完整输出不在这里：另写成作业日志，经 §3.14 上传。复合动作的子步骤不单独占步骤号，它们的结果只体现在调用它的那一步上。

**预检**（一步都不跑）：Runner 解析载荷后先整体检查，有问题就不执行任何步骤，`conclusion: failure`，`error` 写明原因并指到具体位置（多个问题用 `；` 连起来），照常写结果文件并上报。

- `unsupported: ` 开头——GitHub 上合法、本阶段不执行的写法：`uses: docker://<镜像>`；`uses: actions/checkout@…` 带了不支持的输入（值是字面量时，如 `fetch-depth: 0`）；`shell: cmd`。
- 其余是写错了：表达式语法错（`${{` 没有配对的 `}}`、`if` 里 `${{ }}` 和别的文字混排、算术 `1 + 2`……）；不认识的函数（含拼错的函数名）；函数的参数个数不对；引用了这个位置看不到的上下文（作业 `env` 里用 `env` 或 `steps`、在 `if` 或 `uses` 里用 `secrets`、拼错的根）；状态函数（`success()` 等）写在 `if` 外面；`hashFiles()` 写在不能用的位置（作业 `env`、`defaults.run`、作业 `outputs`、步骤 `uses`）；自定义 shell 里没有 `{0}`；`working-directory` 越界或用了反斜杠；环境变量名不合法，或者占了 `OHPCD_` 前缀（Runner 保留）；`uses` 的写法不合法（远端动作没有 `@版本`、路径里有 `..`……）；`actions/checkout` 的 `with` 里有它没有的输入；`job.actions_base_url` 不是 `https://主机[/前缀]`。
- 表达式求值之后才知道的问题不在这里拦：算那一步的失败，或者（`defaults.run` 求出来不合规）算作业初始化失败。动作自己的问题同理——动作目录不存在、`action.yml` 有错、Docker 动作、本地的 JS 动作、检出不支持的输入（值带表达式时）——都是**那一步**失败，作业照常执行。

**缺省环境变量**。每个步骤的进程都带着下面这些变量，名字与 GitHub 相同；值来自 `context` 和 Runner 自身，**上下文里没有的键不设**，不编造：

| 变量 | 值 |
|---|---|
| `CI` | `true`（盖掉后端基础环境的 `CI=1`） |
| `GITHUB_ACTIONS` | `true` |
| `GITHUB_ACTION` | 这一步的 `id`；没写 `id` 的脚本步骤是 `__run`，同一个作业里再出现是 `__run_2`、`__run_3`… |
| `GITHUB_ENV` / `GITHUB_OUTPUT` / `GITHUB_PATH` / `GITHUB_STEP_SUMMARY` | 这一步的四个文件命令文件（见下），任务工作目录里的 `.ohpcd-ci/file-commands/<set_env / set_output / add_path / step_summary>_<两位步骤序号>` |
| `GITHUB_EVENT_PATH` | `.ohpcd-ci/event.json`，内容是 `context.github.event` 的 JSON；上下文里没有 `event` 就不设 |
| `GITHUB_EVENT_NAME` / `GITHUB_JOB` / `GITHUB_REF` / `GITHUB_REF_NAME` / `GITHUB_REF_TYPE` / `GITHUB_SHA` / `GITHUB_REPOSITORY` / `GITHUB_REPOSITORY_OWNER` / `GITHUB_RUN_ID` / `GITHUB_RUN_NUMBER` / `GITHUB_RUN_ATTEMPT` / `GITHUB_WORKFLOW` / `GITHUB_WORKFLOW_REF` / `GITHUB_WORKFLOW_SHA` / `GITHUB_ACTOR` / `GITHUB_TRIGGERING_ACTOR` / `GITHUB_HEAD_REF` / `GITHUB_BASE_REF` | 同名的 `github.*` 上下文（`GITHUB_JOB` 是作业 id） |
| `GITHUB_API_URL` / `GITHUB_SERVER_URL` / `GITHUB_GRAPHQL_URL` / `GITHUB_REF_PROTECTED` / `GITHUB_REPOSITORY_ID` / `GITHUB_REPOSITORY_OWNER_ID` / `GITHUB_ACTOR_ID` | `github.api_url` / `server_url` / `graphql_url` / `ref_protected` / `repository_id` / `repository_owner_id` / `actor_id`——接入了才有 |
| `GITHUB_WORKSPACE` | 任务工作目录（沙箱里的路径）；内置 `actions/checkout` 写了 `path` 之后是检出的那个子目录 |
| `RUNNER_OS` | `Linux` / `Windows` / `macOS`（鸿蒙工位上报 `Linux`） |
| `RUNNER_ARCH` | `X64` / `ARM64` / `ARM` / `X86` |
| `RUNNER_NAME` | 工位名（注册时的 hostname） |
| `RUNNER_ENVIRONMENT` | `self-hosted` |
| `RUNNER_TEMP` | `.ohpcd-ci/tmp`（任务工作目录本来是一次性的空目录，不另清） |

GitHub 有、这里不设的：`RUNNER_DEBUG`（没有调试模式）、`RUNNER_TOOL_CACHE`（没有工具缓存；`runner.tool_cache` / `runner.debug` 上下文同理）。这些变量不进 `env` 上下文。`GITHUB_ACTION_PATH` 只在动作里设——复合动作的子步骤与 JS 动作的进程带着它，值是动作目录（沙箱里的路径），同 `github.action_path`；别处不设。`GITHUB_*` / `RUNNER_*` 不能覆盖：workflow 任何一级 `env`、或 `GITHUB_ENV` 里对它们的赋值都被忽略（在该步 `notes` 里记一行）；`CI` 可以覆盖。

**文件命令**。每一步开始前 Runner 新建四个空文件（UTF-8），路径给到上面四个变量；步骤结束后处理：

| 文件 | 格式 | 效果 |
|---|---|---|
| `GITHUB_ENV` | 每行 `名字=值`；或多行 `名字<<分隔符`，下一行起是值，直到一行恰好是 `分隔符`；空行跳过 | 从**下一步**起进环境和 `env` 上下文（写它的那一步自己看不到）。`GITHUB_*` / `RUNNER_*` 与 `NODE_OPTIONS` 的赋值忽略 |
| `GITHUB_OUTPUT` | 同上 | `steps.<id>.outputs.<名字>`（所以这一步要有 `id`）；同名后写的盖先写的 |
| `GITHUB_PATH` | 每行一个目录，空行跳过 | 从下一步起加到 `PATH` 最前面；后加的更靠前；同一个目录重复加只算一次、以最后一次为准 |
| `GITHUB_STEP_SUMMARY` | Markdown | 追加到作业摘要（结果文件 `summary`）；空文件跳过；超过 1 MiB 的那一份不收（`notes` 记一行），作业不因此失败 |

解析规则照 actions/runner 的 `FileCommandManager`：`GITHUB_ENV` / `GITHUB_OUTPUT` 里既没有 `=` 也不是 `名字<<分隔符` 的行、或者名字是空的，是格式错，**这一步失败**；多行值的分隔符找不到也是。同一步的 outputs 合计超过 1 MiB、下一步的环境合计超过 1 MiB，也是失败（自定的上限，避免把结果文件或进程环境撑爆）。四个文件本身超过 1 MiB 的，Runner 不读它的内容：写 `GITHUB_ENV`、`GITHUB_PATH` 的那一步失败（这一份不生效）；`GITHUB_OUTPUT` 按合计超限处理；`GITHUB_STEP_SUMMARY` 的那一份不收录、留提醒。整个作业经 `GITHUB_PATH` 累计收下的目录至多 1000 条（已经在册的目录重复写不多占）：再加新目录的那一份不生效，写它的那一步失败。

**工作流命令**（12-07 增）。步骤进程的输出（stdout 与 stderr 都算）里独占一行的 `::命令 属性=值,…::数据`，由 Runner 按 actions/runner 的 `ActionCommandManager` 处理——命令行本身不进日志，下表「日志里留下」一栏写的是什么，日志（§3.14）里就是什么；不是命令的行原样进日志。写法规则：

- 行首的空白不算；命令名不分大小写；命令要在下表里才是命令（`::不认识的名字::` 整行照普通输出走）。
- 旧的写法 `##[命令 属性=值;…]数据` 同样认（同 actions/runner 的 `ActionCommand.TryParse`）：一行里**任何位置**出现都算，右括号之后的文字是数据，属性用分号隔开；数据与属性值里的 `%3B` `%5D` 也还原成 `;` `]`。按新写法解析不出来的行才按旧写法试。
- 属性用逗号隔开，每个是 `键=值`；键不分大小写，键或值缺了的项不算。值里的 `%0D` `%0A` `%3A` `%2C` `%25` 还原成回车、换行、冒号、逗号、百分号（只认大写；数据里只还原 `%0D` `%0A` `%25`）。
- 缺省不回显命令行（同 GitHub）；`::echo::on` 之后回显，`add-mask` 与 `debug` / `warning` / `error` / `notice` 永不回显。

| 命令 | 效果 | 日志里留下 |
|---|---|---|
| `add-mask::<值>` | 把值登记进这个作业的打码器：之后这个作业的所有输出、结果文件里的输出尾段、作业级输出里，这个值一律写成 `***`（作用范围是整个作业，同 GitHub）。值带换行时，整个值与去掉首尾空白的各行各登记一次。一个作业经这条命令登记的值至多 100 条、合计至多 64 KiB（自定的上限）；到了上限，这一条不登记，日志里留一行 `##[warning]` 提醒并记一条注解，这一步不因此失败。仓库密钥不受这个上限约束 | 无（回显打开时是 `::add-mask::***`）。值是空的：`##[warning]Can't add secret mask for empty string in ##[add-mask] command.`。到了上限：`##[warning]` 加一句说明（值没有登记、之后的输出里它不会被挡住） |
| `set-output name=<名字>::<值>` | 这一步的输出 `<名字>`，后面的步骤经 `steps.<id>.outputs.<名字>` 取到；与用 `GITHUB_OUTPUT` 写的合并，同名以 `GITHUB_OUTPUT` 为准。这一步经它写的输出，按「名字 + 值」合计至多 1 MiB（与 `GITHUB_OUTPUT` 相同）、至多 10000 条，超过是命令处理出错（见下文） | 回显打开时是命令行。没写 `name`：这一步失败 |
| `save-state name=<名字>::<值>` | 收下不存——`pre` / `post` 钩子不执行，存下的状态没有用处 | 同上 |
| `set-env name=<名字>::<值>`、`add-path::<目录>` | 缺省禁用（同 GitHub 2020 年 10 月起），这一步失败。这一步的进程环境里有 `ACTIONS_ALLOW_UNSECURE_COMMANDS=true`（比如在作业的 `env` 里写）时生效：`set-env` 从下一步起进环境（`NODE_OPTIONS` 仍不许改，日志里留一行 `##[error]`，这一步不因此失败），`add-path` 从下一步起加到 `PATH` 最前面 | 回显打开时是命令行 |
| `group::<标题>`、`endgroup::` | 日志分组，页面把中间的行折叠成一组（同 GitHub） | `##[group]<标题>`、`##[endgroup]` |
| `debug::<信息>` | 调试信息。没有调试模式，一律不显示（同 GitHub 没打开 `ACTIONS_STEP_DEBUG` 时） | 无 |
| `warning::`、`error::`、`notice::<说明>`（可以带 `file` `line` `col` `endLine` `endColumn` `title` 属性） | 一条注解，记进结果文件的 `annotations`（见下文「注解」）。说明至多 4096 个字符 | `##[warning]<说明>`、`##[error]<说明>`、`##[notice]<说明>` |
| `echo::on`、`echo::off` | 之后是否回显命令行。作用范围是当前这一个进程的输出 | 回显打开时回显命令行 |
| `stop-commands::<记号>` … `::<记号>::` | 之间的行不再当命令处理，全部照普通输出进日志（看着像命令的也是）。记号不能是空的、`pause-logging`、或一个命令名（都不分大小写）——否则这一步失败；进程环境里有 `ACTIONS_ALLOW_UNSECURE_STOPCOMMAND_TOKENS=true` 时不检查。超过 6 个字符的记号登记打码（不占 `add-mask` 的名额；一个作业登记的记号至多 1000 条、合计 64 KiB，自定的上限——到了上限，这条命令不生效，日志里留一行 `##[warning]` 提醒并记一条注解，这一步不因此失败） | 这两行都照原样进日志（记号在日志里是 `***`）；没有登记的那条命令行不进日志 |
| `add-matcher::<文件>`、`remove-matcher owner=<名字>::`（或 `remove-matcher::<文件>`） | 问题匹配器（同 actions/runner）。`add-matcher` 读工作目录里的一个 JSON 文件（`{"problemMatcher": [ … ]}`，可带 BOM），把里面的匹配器登记到**这个作业**上——后面的步骤继续生效；新登记的排在前面（先比对），同名（不分大小写）的旧匹配器被顶掉。之后这个作业的每一行输出（没当成命令处理的行）先去掉终端颜色码，再逐个匹配器比对：命中了，这一行在日志里换成一行提示，原来的行不再另写。定义的规则：`owner` 必填；`severity` 只能是 `error` / `warning` / `notice`（不写按 `error`）；`pattern` 至少一个，每个是 `{"regexp": …, "file": n, "line": n, "column": n, "severity": n, "code": n, "message": n, "fromPath": n, "loop": true}`——数字是从第几个捕获组取（0 是整个匹配），同一个属性在一个匹配器里只能设一次，至少有一个 pattern 设 `message`。`pattern` 有多个时是多行匹配：后面的要等前面的依次命中才接着比，最后一个 pattern 不命中，进行中的匹配就中断；`loop: true` 只能写在最后一个 pattern 上，表示命中之后留着进行中的匹配，后面的行可以继续命中（每命中一次出一条）。`remove-matcher` 按 owner 移除，或者读一个文件、按文件里列出的 owner 移除（只认 owner，不校验定义） | 命中的行：`##[error]` / `##[warning]` / `##[notice]` + 去掉颜色码的原行（与 `warning` / `error` 命令写的行同形，页面同样显示成提示行）。说明是空白的、或者级别不是这三种：这一行照普通输出。没给文件路径、`remove-matcher` 的 owner 与文件同时给或都没给：只留一行 `##[warning]` 提醒，这一步不算失败 |

命令处理出错（`set-output` 写的输出合计超过 1 MiB 或超过 10000 条、`set-output` / `save-state` / `set-env` 没写名字、用了禁用的 `set-env` / `add-path`、`echo` 的值不是 `on` / `off`、`stop-commands` 的记号不合规、`add-matcher` 的文件读不了——不在工作目录里、不存在、是符号链接、太大——或者内容不是合法的 JSON、定义校验不过、正则编译不了，`remove-matcher` 按文件移除时文件读不了）：日志里留两行 `##[error]Unable to process command '<命令行>' successfully.` 与 `##[error]<原因>`，**这一步失败**——进程的退出码是 0 也一样，步骤的 `error` 是那条原因，`exit_code` 照记。进程本身也失败时，`error` 还是进程的失败原因，命令的错误记在这一步的 `notes` 里。出错之后其余的命令照常处理。复合动作的子步骤、JS 动作的进程同样处理：作用范围以进程计——`echo` 开关与 `stop-commands` 只管当前这一个进程，`add-mask` 登记的值整个作业共用。

**注解**（结果文件的 `annotations`，同 actions/runner 把这些都记成 Issue）。三种来源，都挂在**出现它的那一步**上（`step` 是步骤序号；复合动作的子步骤记在调用它的那一步上）：

- `source: "command"`：步骤输出里的 `::warning::` / `::error::` / `::notice::`（新写法、旧写法 `##[warning]…` 都算；`stop-commands` 生效期间的行不算）。`annotation_level` 是 `warning` / `failure` / `notice`（`error` 记成 `failure`，同 GitHub 检查结果里注解的取值）；`message` 是说明（至多 4096 个字符）；`title`、`path`（`file` 属性）有才带。行与列照 actions/runner 的 `ValidateLinesAndColumns` 整理：只给了 `endLine` 的，`line` 按 `endLine` 算；只给了 `endColumn` 的，`col` 按 `endColumn` 算；没有 `line` 却给了列，或者 `line` 与 `endLine` 不同（比属性的原文）却给了列——列与结束列都去掉；`endLine` 比 `line` 小，两个行都去掉；`endColumn` 比 `col` 小，两个列都去掉。行号、列号可以是负数、首尾可以带空白（同 `int.TryParse`），不是数字的不算。
- `source: "matcher"`：问题匹配器的一次命中（日志里换成提示行的那一次；说明是空白或级别不支持的命中不记）。`start_line` / `start_column` 只认不带符号、不带空白的非负整数，别的丢弃；`code` 去掉首尾空白；`path` 是匹配到的文件——相对路径先按 `fromPath` 所在的目录补，补完在工作目录里的写成相对工作目录的路径（分隔符用 `/`），其余的原样保留（不带上工位这边的绝对路径）。
- `source: "runner"`：Runner 自己写进日志的错误与提醒——命令处理出错的两行（`Unable to process command '…' successfully.` 与原因）、`add-mask` 值为空、`add-mask` 的值到了上限没有登记、`stop-commands` 的记号到了上限没有登记、`add-matcher` 没给文件、`remove-matcher` 的参数不对、`set-env` 改 `NODE_OPTIONS`、被取消终止的那一步的 `The operation was canceled.`。

`message`、`path`、`title`、`code` 与日志走同一套打码（仓库密钥、`::add-mask::` 登记过的值一律是 `***`；后面步骤才登记的值也挡得住前面步骤的注解）。每个作业最多记 50 条，超出的丢弃、只把条数记在 `annotations_dropped` 里（自定的上限）。与 GitHub 不同：那边另有一类挂在作业整体上的注解（作业级注解，要服务端打开才上报），这里没有——记下的都在某一步上。

与 GitHub 不同的地方（都有意）：没有调试模式（`debug` 一律不显示）；匹配器文件只能在工作目录里（GitHub 也接受任意绝对路径），一个文件至多 256 KiB、一个作业同时至多 64 个匹配器，正则是 Go 的 RE2（不支持前瞻、后顾、反向引用；没有回溯，所以也没有「正则超时后移除匹配器」那一段）；`save-state` 不存；一个作业经 `::add-mask::` 登记的值至多 100 条、合计 64 KiB（到了上限的不再登记，留一行提醒），经 `::stop-commands::` 登记的记号至多 1000 条、合计 64 KiB（到了上限的那条命令不生效，留一行提醒），`format`、`join`、`toJSON` 与字符串模板的结果至多 1 MiB，一次求值里函数调用至多 1000 次、产生的字符串合计至多 4 MiB；一行超过 64 KiB 就不再当命令看（原样输出，自定的上限，只为不把输出攒在内存里；分段到达、超了上限的那一行也不做匹配器比对）。另有两点写工作流时要知道：作业日志不打印脚本正文（GitHub 会把脚本逐行印在这一步的折叠组里，这里不重复——这一步的日志头只有步骤名与 shell 的写法），所以直接写在脚本里的 `::add-mask::` 的值不会经日志头进日志；求值后的脚本在工位的步骤文件里（见下文「shell 的写法」），要打码的值仍应从 `secrets` 或环境变量来；步骤的输出值不做打码，它们只留在工位内存里供后面的步骤取用，只有作业级 `outputs` 在写进结果文件之前打码（密钥的明文不进任何上传物）。

**shell 的写法**：`run` 的内容写进脚本文件（`.ohpcd-ci/steps/NN.<扩展名>`，NN 是两位的步骤序号；文件内容是 `run` 求值后的原文，末尾补一个换行；文件权限 0600，这一步结束就删除），再把脚本**路径**交给 shell——不是把脚本内联进命令行，多行脚本、`$0`、报错行号的行为才和 Actions 一致。命令行逐条对齐 actions/runner 的 `ScriptHandlerHelpers.cs`，`{0}` 是脚本在沙箱里的路径：

| `shell:` 写的 | 实际命令行 |
|---|---|
| 不写（Linux / macOS 工位） | `bash -e {0}`；PATH 上没有 bash → `sh -e {0}` |
| 不写（Windows 工位） | 同 `pwsh`；PATH 上没有 pwsh → 同 `powershell` |
| `bash` | `bash --noprofile --norc -e -o pipefail {0}` |
| `sh` | `sh -e {0}` |
| `pwsh` / `powershell` | `pwsh -ExecutionPolicy Unrestricted -command "[Console]::OutputEncoding=[Text.Encoding]::UTF8; . '{0}'"`（`powershell` 同） |
| `python` | `python {0}` |
| 自定义（如 `bash -x {0}`） | 按空白拆开，`{0}` 换成脚本路径 |
| `cmd` | 本阶段不支持（要 Windows 原生命令行的拼接规则） |

不写 `shell` 与显式写 `bash` 的差别只有一个 `pipefail`——和 Actions 一样。PowerShell 脚本前后各加一行（同 actions/runner 的 `FixUpScriptContents`）：开头 `$ErrorActionPreference = 'stop'`（cmdlet 报错即停），结尾把 `$LASTEXITCODE` 作为进程退出码（原生命令的失败才算失败）。

与 actions/runner 不同的三处，都是为自建机器加的（GitHub 托管镜像的系统设置本来就避开了）：`-ExecutionPolicy Unrestricted` 是进程级的（机器的缺省执行策略会拦住点载入的脚本）；控制台输出编码设成 UTF-8（缺省是 OEM 代码页，中文系统上 PowerShell 自己的报错文本按 UTF-8 解码是乱码）；脚本文件带 BOM（Windows PowerShell 对没有 BOM 的文件按 ANSI 读，UTF-8 的中文字面量会被读坏）。

已知差异：Windows PowerShell 5.1 里点载入的脚本以 `exit N` 结束时，进程退出码一律是 1（`$LASTEXITCODE` 本身是对的）；PowerShell 7 是 N。GitHub 的 runner 对 `powershell` 用的是同一引擎、同样的点载入调用方式，行为相同——要准确的退出码用 `pwsh`。

**uses 步骤**（12-07 增）。`uses` 步骤由 Runner 执行，不依赖 Node 版的 actions/checkout。工位不持有仓库访问令牌，沙箱里也没有网络，所以**源码包和动作包都由 Runner 进程在宿主侧下载**（任何隔离级别都一样），经任务目录交给作业；沙箱本身不放宽。

| 写法 | 含义 |
|---|---|
| `actions/checkout@<版本>` | 内置的检出步骤：经 §3.15 向控制面取本任务的源码包。`@` 后面写什么版本都一样（不下载） |
| `./<路径>` | 本地动作：`<路径>/action.yml`，相对**任务工作目录**（嵌在远端复合动作里时也是，同 actions/runner 的 `ActionManager.cs`） |
| `$/<路径>` | 所在仓库里的动作：工作流里相对检出后的工作目录；复合动作里相对它自己那个仓库的根 |
| `<owner>/<repo>[/路径]@<版本>` | 远端动作：从 `job.actions_base_url` 下载，见下 |
| `docker://<镜像>` | 不支持（预检 `unsupported`） |

`uses` 与 `with` 的值可以含 `${{ … }}`，运行到这一步时求值。GitHub 的「上下文可用性」表里没有 `steps.uses` 这一行（文档写明 `uses` 里不能用 `env` 上下文）；这里允许在 `uses` 里写表达式，属于扩展。`with` 的值与 `uses` 里的表达式都在预检时静态校验（语法、函数、这个位置能看到的上下文——`uses` 里不能引用 `secrets`，也不能用 `hashFiles()`）；`uses` 里的表达式求出来的写法是否合法，运行到这一步才判。两者求值失败、或求出来的 `uses` 写法不合法：这一步失败。

**日志头**。动作步骤开始时 Runner 先往作业日志里写一段折叠组，格式照 actions/runner 的 `Handler.cs`（`PrintActionDetails`）：

```
##[group]Run actions/checkout@v4
with:
  ref: main
env:
  FLAGS: ***
##[endgroup]
```

`with:` 下列用户在这一步写的输入（空值不列），名字像密钥的输入（含 token / password / secret / key / credential）值写成 `***`；`env:` 下列这一步自己的 `env`，值一律 `***`（这里没有 Actions 那样的密钥遮蔽，所以不把值写进日志）。复合动作里的脚本子步骤另有日志头：`##[group]Run <名字>`、`shell: <shell 与参数写法>`、`env:`、`##[endgroup]`（同 `ScriptHandler.cs`；不重复打印脚本内容）。

**内置 `actions/checkout`**。

- 源码只来自控制面。这一步用 `job.source` 经 §3.15 取 `tar.gz`，在任务目录里解开。`job.source` 没有、或 `available` 不是 `true`：这一步失败，`error` 是「控制面没有提供源码（payload.job.source 没有给出 available: true）：内置 actions/checkout 取不到仓库」。
- `with` 的输入（清单取自 actions/checkout@v4 的 `action.yml`，共 21 个）：
  - `repository`：只能等于 `job.source.repository`（不分大小写；通常写 `${{ github.repository }}`）。写别的仓库：`unsupported: steps[N].with.repository（…）`，这一步失败。
  - `ref`：要检出的版本，缺省 `job.source.ref`。
  - `path`：检出到任务目录里的哪个子目录。必须是任务目录内的相对路径（不越界、不用反斜杠、不落在 `.ohpcd-ci` 里）；缺省是任务目录本身。写了之后 `GITHUB_WORKSPACE` / `github.workspace` 指向这个子目录，本地动作的 `./` 也从这里找；后面步骤的缺省工作目录不变（仍是任务工作目录，同 GitHub 上 `path` 不改变工作目录）。
  - `clean`：缺省 `true`，检出前清空落点里原有的东西（`.ohpcd-ci` 不动）；`false` 时保留。
  - 只接受一个值、别的值都是这一步失败（`unsupported: steps[N].with.<键>`）：`fetch-depth` 只接受 `1`；`fetch-tags` `lfs` `submodules` `allow-unsafe-pr-checkout` 只接受 `false`；`sparse-checkout-cone-mode` 只接受 `true`；`ssh-user` 只接受 `git`；`persist-credentials` 只接受 `false`。以上不写都行。
  - 不支持，写了就是这一步失败（`unsupported: steps[N].with.<键>`）：`filter` `sparse-checkout` `ssh-key` `ssh-known-hosts` `token` `set-safe-directory` `github-server-url`。
  - `show-progress` / `ssh-strict`：接受，但没有效果。
  - 不在这个清单里的键是写错了：`steps[N].with.<键>：actions/checkout 没有这个输入`。

  值是字面量时预检就判（整个作业不跑）；值带表达式时运行到这一步才判。
- 输出：`steps.<id>.outputs.ref`（检出的版本）与 `steps.<id>.outputs.commit`（= `job.source.sha`），名字同它的 `action.yml`；另有同值的 `steps.<id>.outputs.sha`。
- 日志：`Syncing repository: <仓库>`、`  PATH: ./`、`  REF: <版本>`、`  REF SHA: <提交号>`、`Checking out the ref`，成功后再写 `Working directory is now '<路径>'`。
- 解包（`ciactions_archive.go`）一律按不可信数据处理：路径越界（绝对路径、`..`、反斜杠）、指向解包目录之外的符号链接、硬链接 / 设备 / 管道、覆盖已有的文件、碰到 `.ohpcd-ci`，都拒收，这一步失败；文件一律新建，权限整理成 0644，带执行位的是 0755（setuid / setgid / sticky 去掉）。上限：压缩后 256 MiB、解压后 2 GiB、20 万个条目、取包加解包合计 15 分钟（同时受这一步与作业的时间上限约束）。压缩包原样解（仓库根目录就在顶层，见 §3.15）：不剥所谓的包装目录——顶层只有一个目录的仓库（例如只有 `.github/`）是有的。失败时把这次解出来的东西删掉。

**复合动作**（`action.yml` 或 `action.yaml` 里 `runs.using: composite`；本地与远端动作都适用）。

- `runs.steps` 按顺序执行，每个子步骤的语义同作业里的步骤（`env` → `if` → 运行 → 文件命令；`continue-on-error` 只在失败时求）。子步骤的 `if` / `env` 求值出错：那个子步骤失败，后面的子步骤不再执行（同 actions/runner 的 `CompositeActionHandler.cs`）。子步骤失败之后，后面的子步骤按各自的 `if` 处理，`github.action_status` 从此是 `failure`。
- 子步骤的上下文：`inputs` 是这个动作的输入（`with` 给的值盖在 `inputs.<名>.default` 上；没给也没有默认值的输入不在 `inputs` 里）；`steps` 只含这个动作自己的子步骤；`github.action_path` 是动作目录，`github.action_status` 是这个动作到目前为止的结果（`success` / `failure` / `timed_out`）；`github.action_repository` / `action_ref` 是远端动作的仓库与版本，本地的 `./` 动作是 null。给了动作没声明的输入不影响运行，这一步的 `notes` 里有一条 `Unexpected input(s) …`。
- `runs.env`：加到每个子步骤的环境与 `env` 上下文上（同 actions/runner 的 `CompositeActionHandler.cs`：子步骤的 `env` 上下文 = 全局 env + 动作这一层的 env + 子步骤自己的 `env`，右边的优先）。它在进入动作之前求值，所以里面写 `${{ inputs.<名> }}` 取到的是**工作流级**的 `inputs`，不是这个动作的输入；要引用动作的输入，写在子步骤的 `env` 里。求值失败：这一步失败。
- `outputs.<名>.value`：全部子步骤结束后求值（不管中途有没有失败），成为 `steps.<id>.outputs.<名>`。求值失败：这一步失败。
- 失败的说明指明是哪个子步骤：`动作 ./.github/actions/build 的子步骤 2（Run make）：以退出码 2 失败`。
- 嵌套：复合动作的子步骤可以再 `uses` 复合动作，至多 10 层；超过按 `unsupported` 报这一步失败（动作互相引用成环时靠它停下）。
- 不支持：`runs.using: docker`；本地动作（`./`、`$/`）是 JS 动作（本地的 JS 动作一般不带构建产物）。两者都是这一步失败（`unsupported: steps[N].uses（…）`）。

**远端动作**（`<owner>/<repo>[/路径]@<版本>`）。

- 地址：站点是 `job.actions_base_url`（缺省 `https://github.com`）。`github.com`：`https://codeload.github.com/<owner>/<repo>/tar.gz/<版本>`；其它站点：`<站点>/api/v3/repos/<owner>/<repo>/tarball/<版本>`（GitHub REST 的「Download a repository archive」的写法；非 GitHub 的站点是否兼容**未核实**）。
- 版本：提交号（40 位十六进制，不分大小写）直接用。分支 / 标签先在宿主上用 `git ls-remote` 解析成提交号（不带任何凭据）；宿主上没有 git、或解析不出来时按写的版本下载，并在日志里写明 `Commit:unknown`。
- 下载与落点：Runner 进程在宿主侧下载（不带令牌；只收 https；跳转至多 3 次，且只能留在同一个站点），解到任务目录的 `.ohpcd-ci/_actions/<owner>/<repo>/<版本>[/路径]`（同 actions/runner 的 `_actions` 布局）。同一个作业里同一个动作只下载一次。日志：`Download action repository '<owner>/<repo>@<版本>' (SHA:<提交号>)`。
- 写法的限制：`owner` / `repo` / 路径各段只能用字母、数字和 `. _ -`（`owner` 另按 GitHub 的用户名规则），不能有 `.`、`..`；版本里还可以有 `/`。
- 上限：压缩后 32 MiB、解压后 128 MiB、2 万个条目、3 分钟；`action.yml` / `action.yaml` 至多 1 MiB。压缩包顶层那一层目录（`<repo>-<版本>/`）会剥掉；顶层不是单一目录时拒收。解包规则同上。
- 404：这一步失败（`动作 <owner>/<repo>@<版本>：找不到这个动作（HTTP 404）：…`）；其它 HTTP 错误、连不上、超时：基础设施错误，走 `/fail`。
- 类型：`composite` 同上。`node` / `node12` / `node16` / `node20` / `node24` 是 JS 动作：用**沙箱里 PATH 上的 `node`** 运行 `runs.main`（GitHub 的 runner 自带 node20 / node24；这里不内置 node，用工位上装的）。输入经 `INPUT_<名字>` 传入（空格换成 `_`、转大写），`GITHUB_ACTION_PATH` 指向动作目录，输出照旧走 `GITHUB_OUTPUT` 等文件命令。找不到 `node`：这一步失败，`error` 是「找不到 node：JS 动作（using: node20）要用 node 运行，这台工位的 PATH 上没有」。`pre` / `post` 钩子不执行（这一步的 `notes` 里有提醒）。`docker`：不支持。

**与 GitHub 的已知差别**（自建环境的取舍）：

1. 源码包里没有 `.git`：依赖提交历史的命令（`git log`、`git describe`、`git diff`）在作业里不可用。`hashFiles()` 可用（见「表达式」），只是不进入任务目录下 Runner 自己的 `.ohpcd-ci`（上游 Runner 的这些文件都在工作目录之外）。
2. `actions/checkout` 只能检出本任务的仓库；不取子模块、LFS 对象、标签，不做稀疏检出与部分检出。
3. `actions/checkout` 写了 `path` 时 `GITHUB_WORKSPACE` / `github.workspace` 变成检出的子目录。GitHub 上 `path` 只是放在工作目录的子目录里，`GITHUB_WORKSPACE` 不变（按文档理解，未在 actions/runner 源码里核实）。
4. JS 动作用工位上的 `node`，不区分 node20 / node24；`pre` / `post` 钩子不执行。
5. 本地的 JS 动作、Docker 动作不支持。
6. 远端动作按 `actions_base_url` 的上述两种写法下载；`uses` 里允许写表达式（扩展）。
7. 没有密钥遮蔽：日志头里的 env 值与像密钥的输入一律 `***`，作业自己输出的内容不遮。
8. 取消之后收尾步骤能跑多久是这里自定的：宽限期缺省 5 分钟，工位环境变量 `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` 可改（§3.4）。GitHub 没有公布它的时限。

**未核实**（照 actions/runner 源码实现，没有对照 GitHub 上的实际输出）：本地动作在日志里的折叠组名是否带 `./` 前缀（这里照写，如 `Run ./.github/actions/x`）；`PATH:` / `REF:` / `REF SHA:` / `Checking out the ref` 这几行与真实 actions/checkout 的输出是否逐字一致；复合动作 `runs.env` 里的 `inputs` 在 GitHub 上指什么（这里指工作流级的 `inputs`）；`$/` 在工作流顶层的解析规则（这里等同于工作目录）。

**执行规则**：

1. **步骤失败不是任务失败。** 任一步骤失败（退出码非 0、`if` / `env` / `run` / `uses` / `with` 求值失败、文件命令格式错、动作自己判定的失败——动作目录不存在、`action.yml` 有错、不支持的输入……）且 `continue-on-error` 不为真：记下该步 `outcome: failure` / `conclusion: failure`，`job.status` 变 `failure`，后面的步骤按各自的 `if` 处理（见「表达式」），写结果文件（`conclusion: failure`）、上传、`/result`——任务照常 `completed`，由 run 层把作业记成 `failure`。不要调 `/fail`。
2. 只有 **Runner 自身跑不起来**（沙箱建不出、磁盘满、结果文件写不出）才 `POST …/fail`，且 `is_infra_error: true`（任务回队列、不计次）。声明的 shell 在 PATH 上找不到、工作目录建不出，是**那一步的失败**，不是任务失败。取源码、下载动作时控制面出故障（5xx）或网络不通（§3.15），同样走 `/fail`。
3. 作业超时（`job.timeout_sec`）：终止进程树，`conclusion: timed_out`，被杀的那步记 `cancelled`，后面的步骤不写，照常写结果文件并上报（被请求取消之后才撞上作业超时的，结论仍是 `cancelled`）。控制面另有硬截止兜底（`deadline_at` = 排队 24h + 作业超时 + 15 分钟），届时任务被取消、作业记 `timed_out`。
4. 步骤超时（`timeout-minutes`）：该步 `outcome: failure`（`error: "timed_out"`），`continue-on-error` 照常适用；后面的步骤同第 1 条。作业超时是硬上限，步骤自己的 `timeout-minutes` 再长也越不过它。
5. `if` 求值为假：该步记 `skipped`，不算失败，作业继续。
6. `continue-on-error` 为真的步骤失败：`outcome: failure`、`conclusion: success`，作业结论不受它影响（同 Actions）。
7. `env`：Runner 给沙箱的基础环境 ← 缺省环境变量（见上） ← 作业级 `env` ← `GITHUB_ENV` 累积 ← 复合动作的 `runs.env` ← 步骤级 `env`（右边优先——`GITHUB_ENV` 写的盖作业级的，`runs.env` 盖前面几层，步骤级的盖一切，同 actions/runner）；`PATH` 另外把 `GITHUB_PATH` 累积的目录接在最前面。`OHPCD_` 前缀是 Runner 保留的（`OHPCD_TASK_ID` / `OHPCD_TASK_TYPE`）。
8. 工作目录：步骤的 `working-directory` → `defaults.run.working-directory` → 任务工作目录；都是任务工作目录里的相对路径，不存在就先建出来。内置 `actions/checkout` 写了 `path` 不改变这里的缺省值。
9. **取消**：run 被取消时，控制面先不收回租约，而是在心跳里回 `task_status: cancel_requested`（§3.4）。Runner 终止正在运行的那一步——记 `outcome` / `conclusion: cancelled`、`error: "cancelled"`，没有退出码，不处理它写的文件命令，日志里这一步的末尾是 `##[error]The operation was canceled.`——然后循环照常走完：后面每一步照常求 `env` 与 `if`，没写 `if` 的与 `if: failure()`（没有步骤失败时）的记 `skipped`，`if: always()` / `cancelled()` 的执行（步骤自己的 `timeout-minutes` 仍生效）。`job.status` 是 `cancelled`，作业结论也是 `cancelled`（之后的收尾步骤失败、或这时撞上作业超时，都不改），作业级 `error` 是「操作已被取消」（已有别的作业级说明时不覆盖）；照常写结果文件、上传作业日志、`/result`，由 run 层把作业记成 `cancelled`。收尾步骤最多再跑一个宽限期（§3.4），到期没结束就强制停止，按失败上报。控制面仍按老办法直接收回租约时（不回 `cancel_requested`），Runner 的下一次心跳 / 回写得到 409 `fencing_conflict`——按总则立刻停掉该作业、清理工作目录，不交作业结果。执行期间照常心跳，才能及时发现。
10. 工作目录是空的一次性目录（§5 第 5 条）；源码由内置的 `actions/checkout` 经 §3.15 向控制面取（见上面「uses 步骤」），工位自己不访问仓库。协议次版本 1.2 起（12-09，§3.23）有一个例外：认领应答带 `source.mode = direct` 时，源码改由工位自己直接向代码托管平台取。

### 3.14 作业日志 `PUT /v1/runners/tasks/{task_id}/logs`（12-06 增；工位令牌 + fencing 头）

`ci.actions` 作业（§3.13）每一步的完整输出写成**作业日志**，任务结束前上传。结果文件只留得下每步输出末尾各 1 KiB，完整输出只能另传；产物接口（§3.6）一条任务只有一个文件槽位、已被结果文件占用，所以单开这个端点。

```
PUT /v1/runners/tasks/{task_id}/logs
Authorization: Bearer <worker_token>
X-Ohpcd-Fencing-Token: <fencing_token>
Content-Type: application/x-ndjson
X-Ohpcd-Sha256: <请求体的 sha256，十六进制>

<日志文件的原始字节>
```

响应 `data`：`{"bytes": 12345, "sha256": "…"}`（控制面收下的字节数与它自己算的摘要）。

| 拒绝 | 含义 |
|---|---|
| 413 `log_too_large` | 超过控制面为作业日志定的上限 |
| 422 | `X-Ohpcd-Sha256` 与请求体不符 |
| 503 `storage_error` | 控制面存储故障（磁盘满 / 目录只读 / 权限） |

401、409 与其它端点相同。

**前置条件与时机**

- 任务处于 `running`（租约仍在工位手里），结果文件已经经 §3.6 上传成功。
- Runner 在**产物上传成功之后、`POST …/result`（§3.7）之前**上传。`/result` 之后任务进入 `verifying`，租约不再属于工位，再传什么都是 409；§3.5 的进度上报同样只接受 `claimed` / `running` 的任务。
- 上传耗时会原样推迟 `/result`（任务在控制面那里多停留这么久才进入 `verifying`）。

**大小**：Runner 侧的上限是 `OHPCD_RUNNER_JOB_LOG_MAX_BYTES`（缺省 16 MiB，合法范围 64 KiB–64 MiB；等价的命令行参数是 `--job-log-max-bytes`），按**整份日志文件的字节数**计——含 JSON 包装与 base64，也就是上传时的请求体大小。它不是「输出有多少字节」：输出在文件里是 base64，同样多的输出占的文件比原始输出大约 4/3。**整份日志不会超过这个上限**：文件写到距上限还差 8 KiB 的地方就不再记输出，这 8 KiB 留给超限之后其余步骤的 start / end 与末行（见下面「上限」）。控制面的 `OHPCD_CONTROL_JOB_LOG_MAX_BYTES` 限制的是请求体字节数，**两边的值应保持相等**（缺省都是 16 MiB）。

**上传与失败处理**：上传是**尽力而为**的，这一点与产物上传（§3.6）不同。

- 传不上去（被拒、网络错误、超时）不影响作业结论：Runner 照常 `POST …/result`，不调 `/fail`，不算基础设施错误，也不重试。
- Runner 在自己的日志里记一条，并把情况写进收尾的那次进度上报（§3.5，`phase: "done"`）的 `job_log` 字段：

  ```json
  "job_log": {"bytes": 12345, "sha256": "…", "uploaded": true, "error": ""}
  ```

  `bytes` / `sha256` 是 Runner 算出的整份日志的大小与摘要，没传上去也照写，便于对照；`uploaded` 说明传上去没有；`error` 是没传上去的原因，传上去了是空串。`job_log` 是追加的字段，只在没有作业日志的任务上缺省：`ci.job`、外部执行器的任务不带它；`ci.actions` 的日志没写成（磁盘满之类）时带 `uploaded: false` 与原因。
- 两个例外与别的回写一致：409 `fencing_conflict` 表示租约已失，Runner 立刻停手、不再回写，这份日志也就不会上传；401 之后任务报不出去，按令牌失效的惯例处理。
- 日志写不成（建不出文件、写到一半失败）同样不影响作业：Runner 不上传它，照常上报结果。
- 没有日志的作业：取消时被强制停止的（收尾步骤没在宽限期内结束，§3.4；照常收场的取消作业会走到这一步，日志照常上传）、租约丢失、工位关停、Runner 自身跑不起来（走 `/fail` 的那几种）。这些任务没有走到上传这一步。

**文件格式**：NDJSON——UTF-8、`\n` 分隔、一行一个 JSON 对象，没有空行；每个对象都带 `"v": 1`。示例（一个两步的作业，第 2 步失败）：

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

| `kind` | 何时有 | 其余字段 |
|---|---|---|
| `header` | 整个文件的第一行，只有一条 | `task_id` 任务号；`job` 作业展示名（`job.name`） |
| `step`，`phase: "start"` | 每一步开始前 | `step` 步骤号；`name` 展示名，与结果文件 `steps[].name` 一致；`shell` 这一步实际使用的 shell 写法（表达式求值之后的原文；workflow 里哪一级都没写就是平台缺省：Linux / macOS 是 `bash`，Windows 是 `pwsh`） |
| `step`，`phase: "end"` | 每一步结束后 | `step`；`outcome` / `conclusion` / `duration_ms` / `exit_code` 与结果文件里同一步的值一致 |
| `out` | 每一段输出 | `step` 这段输出所属的步骤；`stream` 是 `out`（stdout）或 `err`（stderr）；`data` 是这段**原始字节的标准 base64**（不是 URL 安全变体）；`elapsed_ms` 这段输出到达时距本步骤开始过了多少毫秒（整数、不为负；拿不到起点时没有这个键） |
| `end` | 整个文件的最后一行，只有一条 | `truncated`：有没有内容因为超过上限被丢弃（输出，或超限之后放不下的步骤记录） |

读日志的规则：

- **步骤号**：真实步骤从 1 起，与结果文件 `steps[].number`、页面上的步骤号是同一个数。另有两个虚拟步骤，同 GitHub：编号 0 的 `Set up job`（预检与初始化）在所有真实步骤之前；编号「步骤数 + 1」的 `Complete job`（outputs 求值与收尾）在所有真实步骤之后。虚拟步骤的 `outcome` / `conclusion` 只在它们自己出错时才是 `failure`，否则是 `success`（同 GitHub，不取作业结论）：预检不过或初始化求值失败时 `Set up job` 是 `failure`，outputs 求值失败时 `Complete job` 是 `failure`；业务步骤失败、作业被取消或超时，两个都是 `success`。它们的 `exit_code` 为 `null`，`duration_ms` 是它自己那一段的时长。
- **每一步都有 start 与 end 各一条**，成对、按序出现，跳过的步骤也有。不在日志里的只有两种：作业超时之后没轮到的步骤（同结果文件），以及超限之后放不下的步骤（见下面「上限」，不会只有其中一条）。预检不过、一步都不跑的作业只有两个虚拟步骤：`Set up job` 是 `failure`，`Complete job` 是 `success`。
- **end 记录的值取自结果文件**：`exit_code` 在没有退出码时（没起进程、被信号杀死）为 `null`；`duration_ms` 只在起了进程时才有，没起进程的步骤没有这个键（虚拟步骤除外）；`uses` 步骤里的复合动作、JS 动作与内置 `actions/checkout` 也有这个键。
- **`shell` 键**：跳过的步骤、在求出 shell 之前就失败的步骤、`uses` 步骤（没有 shell）没有这个键。
- **输出按到达顺序记录**，stdout 与 stderr 合成一路：一条 `out` 记录只属于一个流，不在同一条记录里混两个流。小块的输出会合并，每条记录解码后不超过 8 KiB；所以记录的条数不等于写操作的次数，也不等于行数。
- **输出里出现与记录相同的文字不影响解析**：每行都是独立的 JSON 对象，输出只出现在 `data` 里，解码之后才是一行行文本。
- **`elapsed_ms`**：这段输出到达时距**本步骤开始**（这一步的 `start` 记录写下的时刻）过了多少毫秒，整数、不为负，每一步从 0 重新起算。页面在每行输出前显示的「相对步骤开始的耗时」就是它。一条记录合并了几次到达的输出时，取其中最早一段到达的时刻；同一步里它单调不减。拿不到起点时（步骤还没开始，不应该出现）没有这个键，读的一方要容得下它缺席。
- **上限**：日志文件写到距 `OHPCD_RUNNER_JOB_LOG_MAX_BYTES` 还差 8 KiB 时不再记输出——保留开头，丢弃之后的部分。这 8 KiB 留给之后其余步骤的 start / end 与末行，所以它们照写，整份文件仍不超过上限；末行的 `truncated` 为 `true`。没有丢弃过内容时是 `false`。超限之后的步骤特别多（几十步以上）、连这 8 KiB 也放不下时，放不下的步骤整对 start / end 都不在日志里，末行一定有，`truncated` 同样是 `true`。
- **它是一份快照**：协议是请求 / 响应加心跳，进度上报（§3.5）不带输出，所以作业运行期间只能看到步骤状态，作业结束后才看得到完整输出。实时日志要另做增量通道。

**文件放在哪里**：日志写在任务目录**之外**的辅助目录（`<任务目录>.etc`，与任务目录同级）里，由 Runner 进程创建与写入。任务目录是以可写方式交给作业的，放在里面作业就能改；bwrap 沙箱只挂了任务目录，看不到辅助目录。工作目录后端没有内核边界，日志只是不放在任务工作目录里，挡不住同一个系统用户。任务结束时辅助目录随任务目录一起清理（§5 第 5 条），所以日志必须在清理之前上传。

**与结果文件里 `stdout_tail` / `stderr_tail` 的关系**：两者各自独立产生，互不相干。结果文件里每一步的 `stdout_tail` / `stderr_tail` 照旧是那一步两路输出各自的末尾（各至多 1 KiB，两个流分开，不带先后），不受日志上限的影响，也不因为有了日志而省掉。页面以作业日志为准；日志拿不到时（没有上传、被拒、已被清理）退回这两段尾巴，至少能看出每一步结尾出了什么。

### 3.15 取源码 `GET /v1/runners/tasks/{task_id}/source/archive`（12-07 增；工位令牌 + fencing 头）

`ci.actions` 作业里的内置 `actions/checkout` 步骤（§3.13「uses 步骤」）用它取**这个任务的仓库**的源码。工位不持有仓库访问令牌、沙箱里没有网络，所以源码由控制面取出、打成包，经任务级接口交给工位。

```
GET /v1/runners/tasks/{task_id}/source/archive?ref=<ref>&sha=<提交号>
Authorization: Bearer <worker_token>
X-Ohpcd-Fencing-Token: <fencing_token>
Accept: application/gzip
```

| 查询参数 | 含义 |
|---|---|
| `ref` | 要检出的版本：`with.ref`，没写就是 `job.source.ref`。原样回传，为空时不带这个参数 |
| `sha` | `job.source.sha`，原样回传，为空时不带这个参数 |

两个参数以哪个为准由控制面决定；Runner 不解释它们。

- 成功：`200`，`Content-Type: application/gzip`，正文是**流式的 tar.gz**——这一条应答不走 §2 的 JSON 信封。压缩包里是**仓库根目录的内容在顶层**，**不带 `.git`**。Runner 原样解，不剥 `<repo>-<ref>/` 这样的包装目录（控制面一侧拿到带包装目录的压缩包时，要自己剥掉再给）：顶层只有一个目录的仓库是有的，照「只有一个顶层目录就是包装」去猜会把仓库解错。子模块、LFS 对象、标签都不在包里。
- 拒绝：与其它端点相同的信封。401 令牌无效；409 `fencing_conflict`（任务已不属于这个工位，Runner 立刻停手）；这个任务没有源码可给时（仓库取不到、ref 不存在……）返回 4xx，`code` / `message` 由控制面定；5xx 是控制面自己出错。
- 时机：作业运行到 `actions/checkout` 步骤时才请求（认领时不请求），作业里有几个 `actions/checkout` 步骤就请求几次。控制面一侧取仓库、打包应当流式进行。
- 前缀与鉴权同其它任务级接口：控制面校验这个任务确实由该工位持有（fencing 头），校验不过按 409 / 401 拒绝。

Runner 一侧的处理（`internal/task/source.go`、`internal/executor/ciactions_uses.go`）：

- 4xx：**这一步失败**，`error` 是「控制面没有给出源码包（HTTP <状态码> <code>）：<message>」；作业结论 `failure`，照常写结果文件并 `/result`。
- 5xx、连不上控制面、应答的 `Content-Type` 不是 gzip（也接受 `application/x-gzip` / `application/octet-stream`）、取包超过了下面说的时限：**基础设施错误**，`POST …/fail`（`is_infra_error: true`，任务回队列、不计次）。
- 409 / 401：按总则处理（停手 / 令牌失效）。
- 包本身有问题（不是 gzip、数据不完整、路径越界、超限……）：这一步失败，原因写在这一步的 `error` 里。
- 用时与大小：取包加解包合计至多 15 分钟，且不超过这一步与作业剩余的时间；压缩后 256 MiB、解压后 2 GiB、20 万个条目。下载与解包是流式进行的：Runner 进程在宿主侧边收边解到这一步的检出目录，不落中间文件；作业的步骤是逐个执行的，取包解包期间没有别的步骤在运行，所以不存在被作业改写的问题。

协议次版本 1.2 起（12-09，§3.23），这个接口是「经控制面转发」的取法。控制面要求某个任务直连时，工位先自己直接向托管平台取；取不到、而且控制面允许退回时，才回到这里按本节的做法取——退回之后的应答与错误归类和上面写的完全一样。

### 3.16 委派 `POST /v1/runners/tasks/{task_id}/delegate`（12-09 增，协议 1.1；工位令牌 + fencing 头）

执行中的任务（下称父任务）把一件事委派成子任务。鉴权与前提同 1.0 的任务级写接口：工位令牌 + fencing 头，任务处于 `running`，租约属于本工位本代，否则 409 `fencing_conflict`。本节到 §3.21 的接口都只对**任务树里的任务**有意义（认领应答带 `task.tree`，§3.2）；不在任务树里的任务调用它们得到 409 `not_in_tree`。新字段一律有才带。

请求体是一个对象，只有 `requirement` 一项——子任务的要求，与新建 AI 任务的要求同形：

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

| 字段 | 必填 | 上限 | 缺省 |
|---|---|---|---|
| `title` | 是 | 200 字符 | — |
| `body` | 是 | 16000 字符 | — |
| `payload` | 执行方式为 `shell` 的任务类型必填 | 序列化后 256 KiB | 与新建 AI 任务的 `payload` 相同（`ci.job` 的作业内容） |
| `task_type` | 否 | — | 沿用父任务的类型；必须是已登记且未停用的类型 |
| `deliverables` | 否 | 20 项，每项 200 字符 | 空数组 |
| `acceptance` | 否 | 序列化后 16 KiB | 任务类型的验收缺省 |
| `capabilities` | 否 | 20 项 | 任务类型要求的能力 |
| `risk_level` | 否 | `low` / `medium` / `high` | 任务类型的缺省值；给了但不能低于它 |
| `data_sensitivity` | 否 | `normal` / `sensitive` | 任务类型的缺省值；给了但不能低于它 |
| `team_id` | 否 | — | 父任务所在的团队 |
| `deadline_at` | 否 | — | 父任务的截止时间 |

规则层的校验——任何一项不过就拒绝；全部校验都记下来，应答里逐项列出：

| `check` | 含义 |
|---|---|
| `tree_open` | 任务树在进行中（没有被预算停止、取消或结束） |
| `max_depth` | 子任务的深度不超过 `delegation.max_depth` |
| `max_children` | 父任务未结束的委派数加一不超过 `delegation.max_children` |
| `max_tree_nodes` | 任务树的节点数加一不超过 `delegation.max_tree_nodes` |
| `budget` | 任务树的各项花费都没有达到上限 |
| `cross_team` | 指定了别的团队且 `delegation.cross_team` 为禁止时不通过 |
| `injection` | 要求的文本经注入筛查没有疑似（沿用 §3.9 的筛查） |
| `requirement` | 字段合法（长度、取值、任务类型存在、风险等级与敏感度不低于类型缺省值；执行方式为 `shell` 的类型必须给出 `payload`） |

成功（200）`data`：

```json
{"delegation_id": "...", "state": "open", "child_task_id": "...", "child_status": "queued",
 "routing": {"min_isolation": "workspace", "worker_group_id": null, "team_id": "..."}}
```

被拒绝（422，`error.code` 为 `delegation_rejected`）：

```json
{"ok": false, "data": null, "error": {
  "code": "delegation_rejected",
  "message": "委派被拒绝：已达到最大深度 4",
  "delegation_id": "...",
  "rule_check": [{"check": "max_depth", "ok": false, "limit": 4, "actual": 5},
                 {"check": "max_children", "ok": true, "limit": 8, "actual": 3}]
}}
```

每个校验项都带 `check` 与 `ok`；数值型的另带 `limit` 与 `actual`。被拒绝的委派也留档（`state` 为 `rejected`，没有 `child_task_id`），并记审计。

父任务发出委派之后继续执行，可以连续委派多个，最后按 §3.17、§3.18 或 §3.19 交还工位。**委派本身不交还工位**：被拒绝时租约也仍在工位手里。

**Runner 一侧**。这些请求不由 Runner 自己发起，而是父任务的作业经 Runner 的回环任务接口（只听 127.0.0.1，每个任务一枚一次性令牌）转来的：`ci.job` 的步骤或外部执行器的处理程序调 `POST $OHPCD_TASK_API/delegate`（头 `Authorization: Bearer $OHPCD_TASK_TOKEN`，请求体原样），或用命令行外壳 `ohpcd-runner tasktool delegate <body.json|->`（请求体取自文件，`-` 取自标准输入）。Runner 不解释请求体，也不改写应答：

- 成功：回环接口回 200，控制面应答的 `data` 原样在里面；`tasktool` 把 `data` 以 JSON 写到标准输出，退出码 0。
- 控制面拒绝（422 `delegation_rejected`、409 `not_in_tree` 等）：回环接口按控制面**原样的状态码**应答，`error` 对象原样带回（`delegation_id` 与 `rule_check` 都在里面），另带 `X-Ohpcd-Relayed: control-plane` 头，说明这是控制面的拒绝。`tasktool` 把 `error` 对象原样写到标准输出，退出码 3——被拒绝是任务自己的事（深度到了上限、预算用完……），作业可以据此分支，然后继续执行。
- 请求没有完成：回环接口连不上、令牌无效或无权调这个种类、租约已不在手里、控制面不可达，`tasktool` 退出码 4，原因写在标准错误里。
- 请求体不是合法的 JSON：Runner 不转给控制面，回环接口回 400 `task_failed`；请求体上限 1 MiB（`requirement.payload` 序列化后可以有 256 KiB）。这两种情况 `tasktool` 退出码 2。

`tasktool` 的退出码 3 与 Runner 主命令的「3 = 基础设施错误」不是一回事：外部执行器的处理程序不要把 `tasktool` 的退出码原样当作自己的退出码，被拒绝时应当读标准输出里的 `error` 再决定怎么退出。

**谁能调**。只有认领应答带 `task.protocol` 的任务，`ci.job` 的每一步才拿得到 `OHPCD_TASK_API` 与 `OHPCD_TASK_TOKEN`（§3.2）；其余任务不注入这两个变量，与 1.0 的行为一样。给步骤用的是一枚**受限的任务令牌**：只认 `GET /ctx`、`POST /report` 与 `task.protocol.task_api` 里列出的任务树请求（本版即 `delegate` / `ask` / `return` / `request-approval`）；换明文（`secret`）、1.0 的申请审批（`approval`）、取模型 key（`llm-key`）永远拒绝——步骤里的脚本因此换不到凭证明文。外部执行器的处理程序拿到的仍是完整令牌，权限与 1.0 相同，另加上述四个任务树请求。

### 3.17 向人提问 `POST /v1/runners/tasks/{task_id}/ask`（12-09 增，协议 1.1；工位令牌 + fencing 头）

鉴权与前提同 §3.16。执行中的任务向人提一个问题，然后**交还工位**等回答。请求体：

```json
{"question": {"title": "用哪个版本号？", "body": "上游已经发了 1.0.1", "options": ["1.0.0", "1.0.1"], "deadline_at": null}}
```

| 字段 | 必填 | 上限 |
|---|---|---|
| `title` | 是 | 200 字符 |
| `body` | 否 | 16000 字符 |
| `options` | 否 | 字符串数组，最多 12 项，每项 1–200 字符；给了选项时回答必须选其中一项 |
| `deadline_at` | 否 | 缺省为当前时间加规则 `approval.timeout_minutes` |

应答（200）`data`：

```json
{"question_id": "...", "state": "open", "task_status": "waiting_answer", "deadline_at": "..."}
```

**从这一刻起租约不再属于工位**：任务进入 `waiting_answer`（§3.22），工位的并发占用被释放。Runner 必须停止这个任务的作业，之后不要再对它发 `/result`、`/fail`。得到回答之后任务转入 `ready_to_resume`，被认领时认领应答带 `resume`（§3.20，`answer.status` 为 `answered`；到了截止时间没有人回答是 `timeout`）。

提问文本疑似提示词注入时，沿用 §3.9 的做法：应答为

```json
{"question_id": "...", "state": "auto_rejected", "task_status": "dead_letter"}
```

任务已终结，Runner 不得继续执行，同样不再回写。

Runner 一侧：作业经回环任务接口发起（`POST $OHPCD_TASK_API/ask` 或 `ohpcd-runner tasktool ask`），请求体与应答原样透传，拒绝与失败的区分同 §3.16。`state` 为 `open` 或 `auto_rejected` 时任务已交还：应答照常先交给作业（`tasktool` 退出码 0，`data` 在标准输出），**当前这一步跑完之后**后面的步骤不再执行，结果不再上报，工位的并发占用释放、任务目录清理（§3.22）。**不认识的 `state`（以及应答里没有 `state`）一律按已交还处理**——向人提问一经成功，没有一种「作业可以继续」的情况。被控制面拒绝（422 入参不合法、409 `not_in_tree`）时租约仍在工位手里，作业可以改了再问，或者继续往下做。

### 3.18 申请审批 `POST /v1/runners/tasks/{task_id}/request-approval`（12-09 增，协议 1.1；工位令牌 + fencing 头）

与 §3.9 的 `ask-approval` 是两件事，两者并存：`ask-approval`（1.0）让任务停在 `waiting_human`，**工位不释放**，批准后同一进程继续；`request-approval`（1.1）让人来批准的同时**释放工位**，批准后任务重新排队、被认领后续做。鉴权与前提同 §3.16。请求体：

```json
{"action": {"category": "publish_external", "action": "npm publish", "target": "registry/ohpcd", "reason": "发布适配包", "deadline_at": null}}
```

| 字段 | 必填 | 取值与上限 |
|---|---|---|
| `category` | 是 | `publish_external`（对外发布）、`change_production_or_public_repo`（改动生产或公开仓库）、`install_system_software`（安装系统级软件）、`other` |
| `action` | 是 | 200 字符 |
| `target` | 否 | 1024 字符 |
| `reason` | 否 | 4000 字符 |
| `deadline_at` | 否 | 缺省为当前时间加规则 `approval.timeout_minutes` |

四类需要批准的动作里，「单棵任务树花费超过阈值」由控制面自己判断，不由工位申报，所以这里没有对应的类别。

应答（200）`data` 有三种：

| `state` | 含义 | Runner 怎么做 |
|---|---|---|
| `open` | 需要人批准，任务进入 `waiting_answer` | 与 §3.17 的 `open` 相同：交还工位，停止作业，不再回写 |
| `not_required` | 类别不在生效的 `approval.required_actions` 里，不需要批准 | 什么都不做，作业继续 |
| `auto_rejected` | 文本疑似提示词注入，任务已终结（`dead_letter`） | 停止作业 |

```json
{"question_id": "...", "state": "open", "task_status": "waiting_answer", "deadline_at": "..."}
{"question_id": null, "state": "not_required", "task_status": "running"}
```

批准之后任务续做（§3.20，`answer.status` 为 `approved`）；被拒绝或到期未决时任务按失败终结，不续做。

Runner 一侧：作业经回环任务接口发起（`POST $OHPCD_TASK_API/request-approval`，或 `ohpcd-runner tasktool request-approval <body.json|->`），请求体与应答原样透传。这个种类只有认领应答的 `task.protocol.task_api` 列出它时才对受限令牌开放；没有列出时回环接口直接回 403 `forbidden`（与换明文、1.0 的申请审批、取模型 key 的拒绝方式一样，请求不转给控制面），`tasktool` 退出码 4。

**三种应答都是 200，`tasktool` 都按成功退出 0**，由调用方读应答 `data` 里的 `state`：

- `not_required`：不需要批准，什么都不用做，作业继续执行。
- `open`、`auto_rejected`：任务已经交还控制面，调用方应当立即结束。应答照常先交给作业（`tasktool` 的 `data` 在标准输出），**当前这一步跑完之后**后面的步骤不再执行，结果不再上报，工位的并发占用释放、任务目录清理（§3.22）。脚本不要只看 `tasktool` 的退出码：退出 0 不代表可以继续。
- 应答的 `state` 是不认识的取值，或者应答里没有 `state`：**一律按已交还处理**，做法与 `open` 相同——只有 `not_required` 这一种应答能让作业继续。

被控制面拒绝（422 入参不合法、409 `not_in_tree`）时按 §3.16 的规则原样带回（`tasktool` 退出码 3，`error` 对象在标准输出），租约仍在工位手里，作业可以据此分支、继续往下做。

Runner 另外把这个接口经执行器接口提供给执行器（Go 接口 `executor.Context.RequestApproval`）：`open`、`auto_rejected` 以及不认识或缺失的 `state` 都按已交还收场（与回环任务接口是同一份判定），`not_required` 时执行器照常继续；控制面拒绝这次申请算任务自己的失败，连不上控制面算基础设施错误。

### 3.19 交还工位 `POST /v1/runners/tasks/{task_id}/return`（12-09 增，协议 1.1；工位令牌 + fencing 头）

鉴权与前提同 §3.16。执行中的任务把工位交还，等子任务的结果。请求体：

```json
{"intent": "wait_children", "summary": {"note": "已委派两件事"}, "notes": "续做时先看两个子任务的结果"}
```

- `intent` 本版只有 `wait_children`。
- `summary` 可选，JSON 对象，序列化后不超过 32 KiB；`notes` 可选，不超过 4000 字符。两者在续做时原样带回（§3.20 的 `own_summary`、`own_notes`；上限以这里为准：`summary` 不超过 32 KiB、`notes` 不超过 4000 字符）。
- 任务没有未结束的委派时返回 409 `no_open_delegation`（这种任务应当走 1.0 的 `/result`）。

应答（200）`data`：`{"task_status": "waiting_children", "open_children": 2}`。租约就此结束：任务进入 `waiting_children`（§3.22），Runner 停止作业、不再回写、释放工位。委派全部结束后任务转入 `ready_to_resume`，被认领时认领应答带 `resume`（§3.20）。

**不经 `return` 也可以**：任务经 1.0 的 `/result` 正常交回时，如果它还有未结束的委派，控制面不把它送进验收，而是转入 `waiting_children`，把 `result_summary` 当作给续做的摘要；没有未结束的委派时照 1.0 处理（进入 `verifying`）。因此 `/result` 的应答里 `status` 可能是 `waiting_children`，属于正常情况（§3.7）。

子任务自己一律经 `/result` 交回：`result_summary` 就是给父任务的结果，经 §3.6 上传的产物就是给父任务的产物引用。

Runner 一侧：作业经回环任务接口发起（`POST $OHPCD_TASK_API/return` 或 `ohpcd-runner tasktool return`），请求体与应答原样透传。

- 成功即交还：应答先交给作业（`tasktool` 退出码 0），当前这一步跑完后不再执行后面的步骤，不发 `/result`、`/fail`，释放并发占用，清理任务目录；之后对这个任务的心跳得到 409 属于正常情况（§3.22）。
- 被控制面拒绝（409 `no_open_delegation`、409 `not_in_tree`、422）：`tasktool` 退出码 3，`error` 对象在标准输出，**租约仍在工位手里，作业继续执行**——作业可以再委派，或者照常做完，由 Runner 走 1.0 的 `/result` 交回。

### 3.20 续做（认领应答的 `resume`，12-09 增，协议 1.1）

子任务进入终态（`completed`、`failed`、`dead_letter`）即算结束。父任务的委派全部结束后，父任务转入 `ready_to_resume`，可以被认领；认领应答带 `resume`（§3.2）。等回答的任务得到回答之后同理。

认领到续做的任务，其余流程与第一次一样（`start`、执行、回写）。Runner 不区分是不是续做，只做一件事：**在第一步开始之前把上一次的进度取回来，放进任务目录**。

```
<任务目录>/.ohpcd-resume/resume.json                    认领应答里 resume 的原文
<任务目录>/.ohpcd-resume/children/<子任务编号>/artifact   子任务上传的产物（带产物引用的才下载，§3.21）
```

`<子任务编号>` 是 `children[].task_id`（其中的路径分隔符等字符换成下划线）。每一步的环境里另有 `OHPCD_RESUME_FILE`（`resume.json` 在任务进程眼里的路径）与 `OHPCD_RESUME_KIND`（`children` 或 `answer`）。不是续做的任务没有这个目录，也不注入这两个变量。

等子任务：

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

- `children[].state` 取 `completed`、`failed`、`cancelled`（被取消而结束）。
- `summary` 是子任务经 `/result` 交回的 `result_summary`，原样带回，超过 64 KiB 时截断并加 `truncated: true`。
- `error` 是子任务经 `/fail` 交回的错误说明或取消原因，仅失败与被取消的子任务有。
- `artifact` 是子任务经 §3.6 上传的产物引用；子任务没有上传产物时没有这个字段。

等回答：

```json
"resume": {
  "kind": "answer",
  "question": {"question_id": "...", "kind": "ask", "title": "…", "body": "…", "options": ["1.0.0", "1.0.1"]},
  "answer": {"status": "answered", "value": "1.0.1", "note": "上游昨天发的", "by": "...", "at": "..."}
}
```

`answer.status` 的取值：

| 取值 | 含义 |
|---|---|
| `answered` | 提问得到了回答。`value` 是所选的选项或自由文本（不超过 4000 字符），`note` 可选 |
| `approved` | 申请审批获得了批准 |
| `timeout` | 提问到截止时间没有人回答。`value` 为 `null`，由任务自己决定接下来怎么做 |

申请审批被拒绝或到期未决不会续做，任务直接按失败终结。`question.kind` 取 `ask` 或 `approval`。

父任务自己的中间产物不跨租约保存：需要延续的状态写进 `return` 的 `summary` 与 `notes`（`summary` 不超过 32 KiB、`notes` 不超过 4000 字符，§3.19），续做时原样带回。

Runner 一侧（`internal/task/resume.go`）：

- `resume` 不合法（不是对象、`kind` 不是 `children` / `answer`、`children` 里有解不开的项）：一步都不执行，按**基础设施错误**上报——`/fail`，`is_infra_error: true`。不能按「没有」处理：续做的任务从头再跑一遍，会把子任务再委派一次。
- 子任务的产物取不回来：同样按基础设施错误上报，见 §3.21。
- `resume.json` 用认领应答里 `resume` 的原文写，控制面以后加了字段也原样带给作业。

### 3.21 取子任务的产物 `GET /v1/runners/tasks/{task_id}/resume-artifacts/{child_task_id}`（12-09 增，协议 1.1；工位令牌 + fencing 头）

前提：工位持有 `task_id` 的租约，且 `child_task_id` 在同一棵任务树里、列在这次认领的 `resume.children` 里。

- 成功：`200`，正文是产物的**原始字节**（这一条应答不走 §2 的 JSON 信封），带 `X-Ohpcd-Sha256`（正文的 sha256）与 `Content-Length`。
- 没有产物：404 `artifact_not_found`。
- 控制面存储故障：503 `storage_error`。

Runner 一侧：第一步开始之前，对 `resume.children` 里带 `artifact` 的子任务各取一次，写进任务目录（§3.20）。下载之后核对，任何一项不符都算这一次失败：`X-Ohpcd-Sha256` 等于正文的 sha256；认领应答里带 `artifact.sha256` 时两者相等；带 `artifact.bytes` 时长度相等。失败就重试，总共至多 4 次（首次一次，重试三次，间隔 1 秒、2 秒、4 秒）；租约丢失、令牌失效、工位关停不重试。重试之后仍失败，按**基础设施错误**上报：`/fail`，`is_infra_error: true`，任务回队列、不计次——不能带着残缺的进度续做。单个产物的大小上限与工位上传产物时的上限相同（缺省 64 MiB）。

### 3.22 任务树相关的状态（12-09 增，协议 1.1）

新增三个状态，都**不持有租约、不占用工位**：

| 状态 | 含义 | 去向 |
|---|---|---|
| `waiting_children` | 父任务已交还工位，等子任务 | 委派全部结束 → `ready_to_resume` |
| `waiting_answer` | 任务向人提问或申请审批后交还工位 | 得到回答或批准 → `ready_to_resume`；申请被拒绝或到期 → `dead_letter` |
| `ready_to_resume` | 可以续做，等待被认领 | 被认领 → `claimed` → `running` |

处于这三个状态的任务被取消时直接终结（没有工位要等）。花费怎么记：任务树的令牌用量是各任务经 `/result` 交回的 `cost.token_in` 与 `cost.token_out`，每个任务按字段取最大值，再按树相加，工位自报的 `cost.money` 不计入任务树；用时由控制面按租约的起止时间计算，每个任务各记一份，按树相加，等人、等子任务的时间不计。

心跳应答的 `task_status` 可能出现这三个取值（§3.4）；工位收到它们说明这次租约已经交还，应当停止手头的作业。

**Runner 一侧怎么收场**（交还工位）。租约交还控制面的路径有四条，收场都一样：

| 路径 | 什么时候 |
|---|---|
| 向人提问成功 | §3.17，不论应答的 `state` 是什么（包括不认识或缺失的 `state`） |
| 申请审批需要人批准 | §3.18，`state` 为 `open`、`auto_rejected`，或是不认识 / 缺失的取值 |
| 交还工位成功 | §3.19 |
| 心跳带回交还状态 | §3.4，`task_status` 为 `waiting_children` / `waiting_answer` / `ready_to_resume` |

Runner 把任务标记为已交还之后：

1. **当前这一步跑完就停**。不再执行后面的步骤。这一步迟迟不结束时有一个宽限期（与取消的宽限期相同，§3.4），到期强制停止。
2. **不回写结果**。不发 `/result`、`/fail`，也不发进度上报——租约已经不在工位手里，发了也是 409。
3. **释放与清理**。停掉这个任务的心跳，释放工位的并发占用，清理任务目录（§5 第 5 条）。
4. **之后的 409 是正常情况**。已交还的任务再收到 `409 fencing_conflict` 不按「租约丢失」处理。作业在交还之后再调任务树接口，回环接口回 409 `handed_back`（`tasktool` 退出码 4）。

这一版不做的：父任务自己的中间产物不跨租约保存（§3.20）；不支持单独取消一次委派（取消子任务走现有的 `POST /v1/tasks/{task_id}/cancel`）；不支持「发出后不等结果」的委派——父任务要按完成交回（进入验收），必须先等它的委派全部结束，或者先取消它们。

### 3.23 源码直连（12-09 增，协议次版本 1.2；只增加不修改）

§3.15 的取法是：源码一律由控制面取出、打包，经任务级接口转发给工位。工位多了，控制面的出站带宽就成了瓶颈——每个作业的源码都要经它传一遍。这一版让控制面多一个选择：**让工位自己向代码托管平台取源码**，控制面只告诉它去哪里取。一切都是可选的：控制面不在认领应答里带 `source`，工位的行为与 1.1 完全一样。

#### 认领应答里的 `source`

`POST /v1/runners/claim`（§3.2）应答 `data` 的顶层多一个可选字段，与 `grants` 并列：

```json
"source": {"mode": "direct", "provider": "github", "method": "archive", "url": "https://<托管平台>/…", "fallback": "relay"}
```

| 字段 | 必填 | 含义 |
|---|---|---|
| `mode` | 是 | `direct`：工位直接向托管平台取；`relay`：经控制面转发（即 §3.15）。**应答里没有 `source`，等同 `relay`** |
| `provider` | 否 | 托管平台的标识（`github` / `gitee` / `gitlab` / …），只用于日志与排错 |
| `method` | `mode = direct` 时必填 | `archive`：按提交号取归档；`git`：用 git 按提交号浅取（只用于公开仓库）。见下面「两种取法」 |
| `url` | 否 | 取源码的地址。**不需要凭据时才给**（公开仓库的归档地址、git 方式的仓库地址）；需要凭据时不给，工位在取的时候用下面的端点换一个限时地址 |
| `fallback` | 否 | 直连取不到时怎么办：`relay`（退回控制面转发）或 `none`（不退回，按基础设施错误处理）。**没有这个字段 = `relay`** |

- `source` 写坏了不影响认领：按没有处理，照旧经控制面转发（§3.2）。
- `mode = direct` 而 `method` 缺失、或工位不认识它的取值：按「直连取不到」处理，走下面「直连取不到时」的规则。
- `url` 里带着只对本任务有效的限时凭据时，它是机密（见下面「凭据与地址的保密」）。
- 控制面目前给出的 `source` 里 `provider`、`fallback` 两个键都有，`fallback` 一律是 `relay`；工位仍按上表处理键缺失的情况（没有 `fallback` 就是 `relay`）。
- 工位只向允许名单里的主机名取源码（缺省 github.com、codeload.github.com、atomgit.com、gitcode.com——后两个是同一个平台的两个域名；工位可以追加）。名单按主机名比对，不分大小写、连端口一起比：地址里的主机名要照平台平常的写法写（`github.com:443` 与名单里的 `github.com` 不是同一项）。不在名单里的地址（回环地址、局域网地址、IP 字面量都在此列）按「直连取不到」处理，原因写「取源码地址的主机名不在允许名单里」；名单只收主机名，工位的设置里也不能把 IP 地址加进去。认领应答里的 `url` 与换来的地址都受这一条约束，归档与 git 两种取法都一样。

#### 换取限时下载地址 `POST /v1/runners/tasks/{task_id}/source-ticket`（任务级凭据 + fencing 头）

私有仓库的归档地址带着只对这一次有效的凭据，不宜放在认领应答里（认领到真正取源码之间可能隔很久，地址早就过期了）。所以认领应答不带 `url` 时，工位在取源码的时候向控制面换一个（每取一次源码换一次）：

```
POST /v1/runners/tasks/{task_id}/source-ticket
Authorization: Bearer <task_credential>
X-Ohpcd-Fencing-Token: <fencing_token>
Accept: application/json
```

这是任务级接口：登记为 1.3 的工位带 `task_credential`（§3.24），登记为 1.2 的工位带 `worker_token`。无请求体。成功时 `data`：

```json
{"method": "archive", "url": "https://<托管平台>/…?<限时凭据>", "expires_at": "2026-12-09T13:00:00Z", "fallback": "relay"}
```

| 字段 | 含义 |
|---|---|
| `method` | 取法，`archive` / `git`。给了就以它为准（认领应答的 `source` 里没写 `method` 时必须有） |
| `url` | 限时下载地址。**它是机密**：只对这一个任务的这一个仓库、在 `expires_at` 之前有效 |
| `expires_at` | 地址何时失效（RFC 3339） |
| `fallback` | 这一次直连取不到时怎么办，含义同认领应答的 `source.fallback`。给了就以它为准；不给就沿用认领应答的 |

拒绝时与其它端点用同一个信封（§2）：

| 状态 | `code` | 含义 | 工位怎么办 |
|---|---|---|---|
| 401 | `auth_required` | 没有带凭据 | 按总则处理 |
| 401 | `auth_invalid_token` / `auth_token_expired` / `auth_token_revoked` | 带的凭据无效、已过期、已吊销 | 按总则处理；带的是任务级凭据时按 §3.24 Runner 规则第 5 条（停任务，不清除工位身份） |
| 401 | `task_credential_mismatch` | 把别的任务的凭据用到了这个任务的路径上 | 同上 |
| 401 | `worker_token_not_allowed` | 登记为 1.3 的工位用了 `worker_token`（§3.24） | 同上，并且立刻发一次带任务编号的心跳换凭据（§3.24） |
| 409 | `fencing_conflict` | 任务已不属于这个工位 | 按总则停手 |
| 409 | `source_mode_conflict` | **不是错误性的拒绝**，有两种含义：一是控制面判定这个任务现在不在直连条件内（认领之后直连开关被关掉、仓库的登记有变化）；二是不需要换地址（仓库是公开的，或者取法本来就是 git） | 不停任务。同「直连取不到」，按 `fallback` 规则处理：退回控制面转发时结果里的 `source.error` 写 `source_mode_conflict` |
| 422 | `validation_error` | 路径里的任务编号不是合法的编号；或者没有带栅栏请求头、带的不是整数 | 同「直连取不到」，按 `fallback` 规则处理 |
| 429 | `source_ticket_limit` | 这条任务换地址的次数用完了（每条任务至多 20 次） | 同上，不重试 |
| 502 | `upstream_error` | 托管平台那边暂时换不出地址（限流、故障） | 同上 |
| 503 | `ingress_not_configured` | 控制面没有配置接入层，换不出地址 | 同上 |

工位每取一次源码换一次地址，不把地址留到下一个步骤；换地址与随后的下载合计有工位自己的用时上限（缺省 10 分钟），到了还没取完按「直连取不到」处理。

#### 两种取法

**归档方式**（`method = archive`）。工位向地址发 `GET`（`Accept: application/gzip`），取回按提交号打好的 tar.gz。包的形状、解包规则、大小与用时上限都与 §3.15 完全一样（仓库根目录的内容在顶层、不带 `.git`，走同一个安全解包器；压缩后 256 MiB、解压后 2 GiB、20 万个条目）。另外有几条只针对直连的约束：

- 只用 `https`；地址里不得带用户名口令（`https://user:pass@host/…` 被拒）。
- 请求不带任何凭据头（没有 `Authorization`、`Cookie`）——工位不持有托管平台的令牌。私有仓库的凭据在地址的查询串里，所以地址是机密。
- 跳转至多 3 次，而且只能落在**同一个主机名**上；跳到别的主机名、或跳到非 https 的地址，都算直连取不到。这一条比动作包下载的「同一站点」（§3.13）严：平台的归档地址如果会跳到别的主机名（例如 `github.com/…/archive/…` 跳到 `codeload.github.com`），控制面要直接给最终的那个地址。
- 归档先落在**任务目录之外**的辅助目录（§5 第 5 条）。工位核对过大小、确认传完、确认是 gzip 之后才交给解包器；解完就删掉。压缩后超过 256 MiB 的归档算「直连取不到」（不是 §3.15 说的「包有问题」）：这时任务目录里还没有写入任何东西，所以还来得及退回控制面转发。

**git 方式**（`method = git`，只用于公开仓库）。没有归档接口的托管平台，工位用本机的 git 取：

1. 在任务目录之外的临时目录里 `git fetch --depth=1 --no-tags <仓库地址> <提交号>`——只取任务给的那一个提交（`job.source.sha`，必须是完整的 40 位提交号）。
2. `git rev-parse --verify <提交号>^{commit}` 核对取回来的确实是要的提交。**核对不上算取失败**：这一步失败，不退回（见下表）。
3. `git archive --format=tar <提交号>` 导出（不带 `.git`），压成 gzip，交给同一个解包器。

约束：仓库地址只收 `https`，不带用户名口令、不带查询串，主机名同样要在允许名单里——**git 的地址里不放凭据**，凭据也就不会进命令行参数；git 不读宿主的系统级与用户级配置（用不上宿主用户的凭据助手、代理），而且只允许 https 这一种传输、不跟随平台的跳转（git 没有「只跟同一主机名的跳转」的设置，所以一概不跟；平台要跳转的仓库，由控制面直接给最终地址，否则按「直连取不到」处理）；本机找不到 git 时算「没有可用的取源码工具」。

Runner 一侧的实现：`internal/task/sourcedirect.go`（直连）；经控制面转发的 `internal/task/source.go` 与解包的 `internal/executor/ciactions_uses.go` 没有改动——对执行器来说取源码仍是同一个接口。

#### 直连取不到时

| 情形 | 处理 |
|---|---|
| 托管平台回 404 / 410（没有这个提交，或已无权访问）；git 方式取回的提交核对不上 | **这一步失败，不退回**——与 §3.15 里控制面回 4xx 的现状一致：作业结论 `failure`，照常写结果文件并 `/result`。`source.fallback` 是 `false`，`source.error` 写明原因 |
| 托管平台回 429（限流）或 5xx；连不上托管平台、超时；跳转不被允许；地址不合法；地址的主机名不在允许名单里；归档超过大小上限或没有传完；本机没有可用的取源码工具（找不到 git）；换地址时控制面回 422 `validation_error`、429 `source_ticket_limit`、502 `upstream_error`、503 `ingress_not_configured`、409 `source_mode_conflict` 或不可达 | `fallback = relay`：**退回控制面转发**——改走 §3.15，作业照常进行；`source` 记 `mode: relay`、`method: control`、`fallback: true`，`error` 写明退回的原因。`fallback = none`：**基础设施错误**，`POST …/fail`（`is_infra_error: true`，§3.8），不去碰 §3.15 |
| 换地址时控制面回 401 / 409 `fencing_conflict` | 按总则处理（凭据失效 / 停手），不退回；带的是任务级凭据时按 §3.24 Runner 规则第 5 条，不清除工位身份 |

退回之后控制面仍按 §3.15 的规则应答：控制面回 4xx（源码确实没有）时这一步照旧失败，回 5xx 或不可达时照旧是基础设施错误。所以 `fallback = relay` 的任务最坏退化成 1.1 的行为，不会比它更差——控制面对这类任务仍要能按 §3.15 给出源码包。

#### `/result` 里的 `source`

`POST …/result`（§3.7）的请求体多一个可选对象，记录这个任务的源码**实际上**是怎么取的。控制面据此统计直连与转发的比例、核对带宽账，并在工位退回了转发时知道原因：

```json
"source": {"mode": "direct", "method": "archive", "archive_sha256": "<64 位十六进制>", "archive_bytes": 123456, "fallback": false}
```

| 字段 | 含义 |
|---|---|
| `mode` | 实际的取法：`direct`（直连取到了），或 `relay`（经控制面转发——包括直连失败后退回的） |
| `method` | `archive`（直连取归档）、`git`（直连用 git 浅取）、`control`（经控制面转发，即 §3.15） |
| `archive_sha256` | 可选。取到的归档的 sha256；工位读完整份归档才算得出来，git 方式没有归档，不带 |
| `archive_bytes` | 可选。归档压缩后的字节数；git 方式不带 |
| `fallback` | `true` = 这个任务至少有一次是「直连失败、退回控制面转发」 |
| `error` | 可选。最近一次直连失败的原因（退回了的，或者因此失败的）：至多 200 个字符，**不含任何地址、主机名、凭据、查询串**，只说结论（「托管平台返回 HTTP 429」「连不上托管平台」） |

- 一个作业里有几个 `actions/checkout` 就取几次：`mode` / `method` / `archive_sha256` / `archive_bytes` 记的是**最后一次**怎么取的，`fallback` 只要发生过一次就是 `true`，`error` 是最近一次失败的原因。
- 没有取过源码的任务不带 `source`。
- `/fail` 的请求体（§3.8）这一版没有加 `source`：直连失败且不允许退回时，原因写在 `/fail` 的 `error` 里。

#### 凭据与地址的保密

换来的下载地址（以及认领应答里的 `source.url`，如果它带着凭据）**是机密**，与 §5 第 4 条的 `scoped_token` 同等对待：

- 只留在 Runner 进程的内存里。不写任务目录、日志、产物；换来的地址不放进任何命令行参数；作业（步骤、环境变量）见不到它。
- 进日志脱敏表：日志里出现这个地址时，主机名与路径、查询串里每个参数的值都会被遮掉（换成 `***`；参数名不是机密，可能留下）；任务结束时从脱敏表注销。
- `/result` 的 `source.error` 与日志里的原因只说结论，不带地址、主机名、凭据、查询串。
- 地址到期之后不再使用：工位每取一次源码都重新换一个地址。

#### 版本号

这一版**没有单独发布**：Runner 的协议版本号连同按任务的短期凭据（§3.24）一起升到 `1.3`。讲 1.3 的 Runner 登记时带 `protocol_version: "1.3"`（§3.1），同时带有这一节的全部可选字段与可选端点；控制面只在工位登记的协议版本不低于 1.2 时才给出直连的指示。讲 1.1 的旧工位对上带 `source` 的控制面照常工作（不认识这个字段，照旧经控制面转发）。

### 3.24 按任务的短期凭据与身份通道（12-10 增，协议 1.3）

文档版本升到 1.3，**只增加不修改**：讲 1.0 / 1.1 的 Runner 不用改，登记、认领应答、任务级接口都与从前一样。讲 1.3 的 Runner 登记时带 `protocol_version: "1.3"`（§3.1），认领应答里多一件**任务级凭据**（`task_credential`）：它只对「这一个任务、这一次持有」有效，此后这个任务的任务级请求都改用它；长期的 `worker_token` 只在认领、心跳、续期三处出现。这样做是为了让长期令牌不再出现在任务执行的代码路径上：万一被拿走的是任务级凭据，能影响的也只有这一个任务，任务一结束它就作废。

栅栏请求头（`X-Ohpcd-Fencing-Token`）和总则里「收到 `409 fencing_conflict` 就停下任务、丢弃本地状态」的约定**原样保留**。任务级凭据回答的是「来的人有没有资格替这个任务说话」，栅栏请求头回答的是「这次写入会不会覆盖新一代持有者的数据」，两个问题都要问。

**认领应答新增的字段**（可选；与 `grants` 并列，不在 `task` 里面）：

```json
"task_credential": {"token": "<任务级凭据>", "expires_at": "2026-12-11T08:00:00Z"}
```

- `token`：与 `worker_token`、`scoped_token` 同一种签名方式的紧凑令牌，签名用的也是控制面的同一把密钥；三种令牌的类型不同，不能互相顶替。凭据里写着（有签名保护，改不了）：类型 `task`、工位编号、租户编号、任务编号、栅栏代数（与同一次应答里 `lease.fencing_token` 相同）、签发编号、签发时间、到期时间。明文只在认领应答与换新的心跳应答里出现，控制面只保存它的摘要。
- `expires_at`：到期时间，只是兜底（见下面「有效期与换新」）。
- 什么时候有：工位登记的协议版本是 1.3，并且控制面的总开关打开（见下面「过渡期约定与总开关」）。其余情况下没有这个键，应答与从前逐字相同。

**哪些请求带哪种令牌**：

- 只认 `worker_token`：认领（§3.2）、心跳（§3.4）、续期（§3.12）。任务级凭据不能当工位令牌用：拿它调这三条接口是 401 `auth_invalid_token`。
- 任务级接口，讲 1.3 的 Runner 带 `task_credential`，并且照旧带栅栏请求头：开始执行（§3.3）、进度（§3.5）、产物（§3.6）、结果（§3.7）、失败（§3.8）、申请审批（§3.9）、取模型 key（§3.11）、作业日志（§3.14）、取源码包（§3.15）、委派（§3.16）、向人提问（§3.17）、申请审批并释放工位（§3.18）、交还工位（§3.19）、取子任务的产物（§3.21）。协议次版本 1.2 的源码直连（§3.23，另行并入）新增的任务级接口（换取限时下载地址）同样按这一条办理。
- 不变的：注册用票据；`POST /v1/credentials/resolve` 只认 `scoped_token`；任务级凭据换不到任何凭证明文。

**控制面怎么校验**。每个带 `task_credential` 的请求按下面的顺序判断，任何一步不过就拒绝：

1. 签名正确，类型是 `task`，没有到期；
2. 这张凭据的记录存在，并且没有被吊销；
3. 任务此刻仍在凭据里写的那台工位手上，并且是凭据里写的那一代；
4. 请求路径里的任务编号、请求头里的栅栏代数，都与凭据里写的相同。

**应答**：

| 情形 | 应答 |
|---|---|
| 签名不对、类型不对、未登记、已吊销、已过期 | 401，与工位令牌相同的错误码（`auth_invalid_token` / `auth_token_revoked` / `auth_token_expired`） |
| 把一个任务的凭据用到另一个任务的接口路径上 | 401 `task_credential_mismatch` |
| 凭据本身有效，但任务已经不在工位手上、已经换代，或者请求头里的栅栏代数与凭据里的不一致 | 409 `fencing_conflict`（与租约冲突是同一种应答，Runner 沿用总则的处理） |
| 工位已登记为 1.3，仍然用 `worker_token` 调任务级接口 | 401 `worker_token_not_allowed` |

不带栅栏请求头照旧是 422。控制面不在应答里区分「签名不对」与「未登记」这类可以用来探测的细节，也不回显凭据。

**任务一离开工位，凭据立刻失效**，与到期时间无关。任务以任何方式离开工位——上报结果或失败、被取消、租约过期被收回、交还工位、向人提问、申请审批并释放工位、被重新认领、管理员吊销了这台工位——之后再用原来的凭据，得到的是 401 `auth_token_revoked` 或 409 `fencing_conflict`。

审计：控制面记三类事件，都只有标识、时间与原因，不含凭据——`task_credential.issued`（记在任务链上）、`task_credential.revoked`（任务链）、`task_credential.rejected`（工位链；同一张凭据、同一个原因只记第一次）。

**有效期与换新**。凭据能不能用，看的是上面校验的第 3 步，到期时间只是兜底：

- 任务有截止时间（`task.deadline_at`）时，到期时间取「截止时间 + 1 小时」与「签发时间 + 上限」里较早的一个；没有截止时间时是「签发时间 + 上限」。上限由控制面配置（`task_credential_ttl_seconds`，环境变量 `OHPCD_CONTROL_TASK_CREDENTIAL_TTL_SECONDS`，缺省 24 小时）。
- 带任务编号的心跳（照旧用 `worker_token`）发现凭据的剩余有效期不足它自己有效期的三分之一时，在应答里附一张新的：

  ```json
  {"lease_expires_at": "...", "renewed": true, "task_status": "running",
   "task_credential": {"token": "<新的任务级凭据>", "expires_at": "..."}}
  ```

  不需要换时没有 `task_credential` 这个键。Runner 收到后就换用新的；旧的到它自己的到期时间为止仍然可用，在途的请求不用重来。

**过渡期约定与总开关**：

- 升级顺序是控制面先、工位后。没有升级的工位（登记为 1.0 / 1.1）不受影响，照常可以用 `worker_token` 调任务级接口。
- 工位上的 Runner 一升级、重新登记成 1.3，对它就开始要求任务级凭据：它的 `worker_token` 再调任务级接口是 401 `worker_token_not_allowed`。重新登记需要一张为这台主机名签发的票据（§3.1），工位编号不变。
- 总开关 `task_credential_enforce`（控制面环境变量 `OHPCD_CONTROL_TASK_CREDENTIAL_ENFORCE`，缺省打开）是出问题时退回用的：关闭之后，认领应答里不再带 `task_credential`，任务级接口也不再拒收 `worker_token`，所有工位退回 1.1 及以前的行为；关闭之前已经下发的任务级凭据在有效期内仍然可用。Runner 因此只需要一条规则：**认领应答里有 `task_credential` 就用它，没有就用 `worker_token`**。
- 任务执行途中开关被打开（认领时没有拿到凭据）：这台工位带 `worker_token` 的任务级请求开始被拒（401 `worker_token_not_allowed`），下一次带任务编号的心跳会补发一张 `task_credential`（见下面 Runner 规则第 5 条）。

**Runner 一侧的规则**（协议 1.3）：

1. 讲 1.3 的 Runner 每次注册都带 `protocol_version: "1.3"`；保存的登记信息里记的不是 1.3 时，按「登记要与事实一致」（§5 第 10 条）重新注册一次。
2. `task_credential` 只放在 Runner 进程的内存里：不写任务目录、日志、产物，加进日志脱敏表，任务结束时清除。**不交给作业步骤**——作业步骤照旧只用回环地址上的受限令牌（§3.16），看不到任务级凭据。
3. 每个任务记住自己的凭据和栅栏代数；这个任务的任务级请求都带它，栅栏请求头照旧带。认领、心跳（带不带任务编号都是）、续期仍然用 `worker_token`。
4. 心跳应答里有 `task_credential` 时换用新的（包括上面「执行途中打开开关」时补发的那一张）。
5. **401 按这次用的是哪种令牌分开处理**：
   - 用 `task_credential` 发出的请求得到 401 或 409：停下这个任务、丢弃本地状态，不再重试（与总则相同）。**不能因此清除工位身份、重新注册**——任务级凭据失效不等于工位身份失效。
   - 用 `worker_token` 调任务级接口得到 401 `worker_token_not_allowed`：同样不清除工位身份；立刻发一次带任务编号的心跳，拿到 `task_credential` 后用它重发。心跳本身得到 409 时按租约已失去处理。
   - 认领、心跳、续期得到 401（`worker_token` 失效）：照旧处理（§5 第 8 条）。
6. 一个任务执行过作业步骤并且结束之后，立刻续期一次 `worker_token` 并保存新的（§3.12）：任务期间被拿走的旧令牌因此最多还能用 10 分钟。续期失败不影响任务已经上报的结果；续期链到达上限时按 §3.12 重新注册。续期要限速，接连结束的任务不必每个都续一次（间隔由 Runner 的实现定）。

**工位一侧的身份通道**（协议 1.3；由工位应用与 Runner 两端实现）。工位令牌存进系统密钥库，不再写成文件：Runner 启动时经一条专用通道向工位应用要令牌，只放在内存里。

- **通道**：工位应用启动 Runner 时创建一对 AF_UNIX 套接字（`socketpair`，字节流），把其中一端作为 **3 号文件描述符**传给 Runner；工位应用握着另一端，Runner 运行期间不关闭。不用管道：同一身份下的其他进程（包括作业进程）可以经 `/proc/<进程号>/fd/<编号>` 再次打开管道，套接字不能。Runner 启动作业进程时只绑定 0、1、2 三个描述符，这条通道不会传给作业进程。
- **报文**：一行一个 JSON 对象，一问一答，应答带回相同的 `id`。

  | Runner 发出 | 工位应用应答 |
  |---|---|
  | `{"id":1,"op":"load"}` | `{"id":1,"ok":true,"identity":{…}}`；或 `{"id":1,"ok":true,"identity":null}`（还没有身份）；或 `{"id":1,"ok":false,"error":"…"}` |
  | `{"id":2,"op":"save","identity":{…}}` | `{"id":2,"ok":true}` |
  | `{"id":3,"op":"clear"}` | `{"id":3,"ok":true}` |
  | `{"id":4,"op":"ticket"}`（第二步） | `{"id":4,"ok":true,"ticket":"…"}`；或 `{"id":4,"ok":true,"ticket":null}` |

  `identity` 的字段与现在 `worker.json` 里的相同。整份身份由工位应用存成系统密钥库里的一个条目。

- **规则**：
  1. Runner 启动时先发出 `load`。有身份，并且登记参数没有变化，就照常上岗，不需要重新登记。
  2. 登记或续期成功之后，Runner 通过 `save` 把新身份交给工位应用；工位应用先写进密钥库，再应答。
  3. 控制面对 `worker_token` 回 401 时，Runner 通过 `clear` 让工位应用删掉身份，然后进入「等待票据」。
  4. 票据（第二步）：Runner 需要登记时通过 `ticket` 向工位应用要，票据不再经过磁盘文件。第一步不变：票据文件在登记成功之后立刻删除。

- **配套的几项约定**（12-10 增，按 Runner 的实现写出）：
  - **控制面地址变了**：身份记录（文件模式下的 `worker.json`，或通道模式交给工位应用保存的那份）多一个可选字段 `control_endpoint`——规范化之后的协议、主机、有效端口。Runner 启动时拿它与现在的控制面地址比较，只比较这三项（大小写、末尾的斜杠、省略的缺省端口不算不同）：一致就直接使用保存的身份；不一致，或者旧记录里没有这一项时，文件模式不加载旧身份，把 `worker.json` 改名为 `worker.json.prev` 留底（只留最近一份），通道模式既不使用也不清除保存的身份——两种模式都要票据重新登记。这样换控制面之后，旧控制面签发的工位令牌不会被带到新的地址去。
  - **票据文件没能删掉**：登记成功之后票据文件删不掉时，`ohpcd-runner status --json` 的 `ticket_file_not_removed` 为 `true`（`ticket_file` 是那个文件的路径）。票据是一次性的，留在盘上应当提示用户手工删除。
  - **续期的限速**：执行过作业步骤的任务结束后的那一次续期（上面第 6 条），同一个工位一分钟内最多一次。
  - **连接复用**：Runner 到控制面的连接在空闲时复用（连接池上限 4 条，空闲连接 30 秒后由工位一侧关闭）。Runner 仍然不读环境里的代理设置，带凭据的请求不跟随跳转。
  - **通道断开的时机**：主循环每次认领之前先看通道断了没有，断了就不再认领；认领请求发出之后才断开的，那一次认领到的任务不开始。断开时 Runner 另外在标准输出上写一条 `identity_channel_closed` 事件（字段 `event`、`at`、`worker_id`；`--events` 没开也写），没有带过滤运行的作业步骤各写一条 `seal_unavailable` 事件（字段 `event`、`at`、`task_id`、`step`、`reason`、`worker_id`）。事件里的说明文字与日志一样经过脱敏。
  - **同一个任务发来两次**（12-12 增，按 Runner 的实现写出）：Runner 正在执行某个任务时又认领到同一个任务号，不开始第二个执行体，隔一个轮询间隔再认领；这一次不发心跳，任务等租约到期由控制面收回、重新排队。Runner 另外在标准输出上写一条 `duplicate_task` 事件（字段 `event`、`at`、`task_id`、`task_type`、`error`、`worker_id`）。

- **通道断开时 Runner 的处理**：不把令牌写到磁盘上的任何地方，也不退回到用文件保存。不再认领新任务；把手上的任务跑完并上报，然后以专用的退出码退出（**退出码 6**，1.3 新增，只用于这一种情况；退出码 5 仍是「等待票据」），由工位应用重新启动它，界面显示「身份通道已断开」。
- **Runner 重启之后**：工位令牌在密钥库里，不受影响，Runner 重新启动后发出 `load` 就能拿回来；续期链到期之后照旧需要票据。正在执行的任务不保留（现在也不保留）：Runner 只在内存里记着哪些任务在跑，重启后这些任务的租约到期（300 秒）被控制面收回、重新排队。`task_credential` 同样只在内存里，不保存。
- **磁盘上的其他状态**：

  | 状态 | 处理 |
  |---|---|
  | `worker.json`（含工位令牌） | 移进密钥库，经通道读写。升级后第一次启动时旧文件还在的话，由工位应用读出、写进密钥库，然后删除旧文件 |
  | `host-id`（主机的稳定标识） | 保留。它不是秘密；没有它，每次启动都会登记成一台新工位 |
  | 工作目录 | 不变：每个任务一个，任务结束后清理 |
  | Runner 日志文件 | 不变：权限 0600、内容脱敏；`task_credential` 也要进脱敏表 |
  | 票据文件 | 第一步不变（登记成功后删除）；第二步改为经通道提供 |
  | 续期链 | 记在控制面；Runner 保存的到期时间与续期阈值跟着身份一起进密钥库 |
  | 进行中的任务 | 不保存（不变） |
  | 配置（控制面地址、主机名等） | 不变 |

- **不在工位应用里运行的 Runner 继续用文件保存**：在 Linux 服务器上直接运行的 Runner 没有工位应用，也没有这条通道，身份仍写成文件 `worker.json`（不同用户之间文件权限是有效的）。Runner 启动时发现 3 号描述符是一条套接字就用通道，否则用文件；也可以由启动参数明确指定通道在哪个描述符上。这类 Runner 照样可以用协议 1.3 的任务级凭据（它不依赖身份通道）。
- **作业进程的系统调用过滤**（Runner 一侧，与身份通道配套）：在工位应用里，作业进程与 Runner 是同一个应用身份，作业进程能读取 Runner 进程的内存，只靠「令牌只放在内存里」挡不住它。所以 Runner 在启动每个作业步骤之前，先给作业进程装上系统调用过滤，禁止 `ptrace`、`process_vm_readv`、`process_vm_writev`、`pidfd_getfd`（最后一个可以取走别的进程的文件描述符）。系统不允许安装时写一条告警，任务照常执行，并在状态里标明这一步没有带过滤运行。副作用：作业里的调试工具（调试器、跟踪系统调用的工具）用不了。
- **Runner 进程不可转储**（Runner 一侧，与上面配套）：系统调用过滤拦不住「不经过这几个调用、直接打开 `/proc/<进程号>/mem`」这条路——同一个用户的其他进程读得了可转储进程的内存，除非系统另外启用了 Yama 一类的限制（鸿蒙上没有）。所以 `run` 子命令启动时 Runner 先把自己的进程设成不可转储（`prctl(PR_SET_DUMPABLE, 0)`）：之后同一个用户的进程打不开 Runner 的 `/proc/<进程号>/mem`，经 `/proc/<进程号>/fd` 也再次打开不了它的文件描述符。作业步骤不受影响（它们是新执行的进程映像，照常可转储）。代价是 Runner 自己不再产生核心转储文件、调试器附加不到它上面（排查 Runner 自身的问题时用环境变量 `OHPCD_RUNNER_DUMPABLE=1` 关掉这一道）。**这一道只保护 Runner 自己**：工位应用进程、同一用户的其他进程（例如用户自己开着的终端会话）如果保持可转储，作业进程仍然读得到它们的内存——工位应用里存着工位令牌，所以它也应当把自己设成不可转储（12-10 增；工位应用一侧的实现由工位应用负责）。

## 4. 任务状态机（控制面侧；Runner 需知道的部分）

```
queued ─claim→ claimed ─start→ running ─result→ verifying ─验收通过→ completed
                                          ├─fail→ queued（退避）或 dead_letter
                                          └─ask-approval→ waiting_human ─批准→ running
                                                                        └拒绝→ dead_letter
任何持有租约的状态 ─租约过期→ lease_expired → queued 或 dead_letter
```

固定参数：租约 TTL 300 秒；心跳 45 秒；reaper 45 秒；`max_attempts` 默认 3；退避 30 秒 / 2 分钟 / 10 分钟。

**取消（12-07）**。控制面取消一个任务，按任务有没有被认领分两种：

- 没被认领（`queued` / `lease_expired`）：立即进 `dead_letter`。
- 在工位手上（`claimed` / `running` / `verifying` / `waiting_human`）：只是**请求取消**——租约、fencing token 都不变，心跳回 `task_status: cancel_requested`（§3.4）。之后任务怎么终结，看 Runner：
  - 照常交回作业结果（结论 `cancelled`）：任务此前已被请求取消时，验收通过与不通过都按取消终结——任务进 `dead_letter`，`error` 是请求取消时给出的原因，不计失败次数、不重试；运行的结论是 `cancelled`；
  - 走 `/fail`（`is_infra_error: false`）：按取消进 `dead_letter`，不重试、不计失败次数；
  - Runner 失联、租约过期：不重派，直接按取消进 `dead_letter`；
  - 请求之后过了宽限期（控制面环境变量 `OHPCD_CONTROL_CANCEL_GRACE_SECONDS`，缺省 600 秒）任务仍在工位上：控制面收回租约（fencing token 加一），Runner 此后的心跳与回写得到 409，按总则处理。

请求取消时不撤销凭证授权、不作废审批请求——收尾步骤还要用它们；这些在任务终结时才做。预算熔断不在此列：它仍然立即收回租约。

**任务树里的任务**（12-09，协议 1.1）：`running` 另有三个去向，都不持有租约、不占用工位——交还工位（§3.19），或者带着未结束的委派经 `/result` 交回 → `waiting_children`；向人提问、申请审批（§3.17、§3.18）→ `waiting_answer`；两者有了结果 → `ready_to_resume`，被认领后回到 `claimed` → `running`，带着 `resume` 续做（§3.20）。详见 §3.22。

## 5. Runner 侧必须做到

1. **心跳**：每 `heartbeat_interval_sec` 发一次；认领到任务后立刻发一次带 `task_id` 的心跳。
2. **退避重连**：控制面不可达时按指数退避重试（1s → 2s → … 上限 60s，带抖动），永不放弃；连续失联超过 TTL 的任务由控制面回收，Runner 恢复后会收到 409，按总则处理。
3. **隔离如实上报**：`strong` 仅在有内核级边界时声明（Linux 用 bubblewrap / 容器）；否则报 `workspace`（一次性目录）或 `degraded`。
4. **凭据不落盘**：`worker_token` 存平台密钥库（在工位应用里运行的 Runner 经身份通道交给工位应用写入，§3.24）；`scoped_token` 与 `task_credential`（协议 1.3）只留在进程内存；任务结束后清除。不得写入任务目录、日志、产物。
5. **一次性目录**：每个任务一个独立工作目录，任务终态（任何路径）后清理，并把清理结果写进最后一次进度上报（`progress.cleaned = true`）。工作目录旁边的辅助目录（合成 `/etc`、隔离证据、作业日志）一并清理。
6. **不重试被拒的写操作**：收到 409 即放弃该任务本地状态。
7. **不可信代码只去 strong**：`isolation_requirement = strong` 的任务，Runner 自评低于 strong 时根本领不到——控制面保证；Runner 不得自行降级执行。
8. **到期前续期**：令牌剩余有效期 < `renew_before_sec` 时调 §3.12 续期，成功后立刻把新令牌保存替换旧令牌（写进密钥库，§5 第 4 条）；续期得到 401 与任何 401 同样处理（有票据就重新注册，没有就退出等人喂票据）。
9. **Actions 作业的结论写在结果文件里**（§3.13）：步骤失败 → 结果文件 `failure` + `/result`，不调 `/fail`；只有 Runner 自身跑不起来才 `/fail is_infra_error=true`（取源码、下载动作时控制面出故障或网络不通也算，见 §3.13 执行规则第 2 条）。结果文件内容原样放进 `result_summary.result`。
10. **登记要与事实一致**：启动时发现存档里登记的 `task_types` 或 `isolation_level` 与现在不一致（升级带来了新执行器、改了配置、主机装上或丢了沙箱条件）→ 重新注册；没有票据就退出等人喂票据。带着过期的登记上岗，要么领不到新类型的任务，要么领到跑不了的任务。
11. **Actions 作业的日志尽力而为**（§3.14）：每一步的完整输出写成作业日志，文件放在任务目录之外；在产物上传成功之后、`/result` 之前上传。日志写不成、传不上去都不算失败——照常上报作业结论，把情况写进收尾进度的 `job_log` 字段。
12. **下载只在宿主侧做**（§3.13「uses 步骤」、§3.15）：源码包与动作包都由 Runner 进程在沙箱之外下载、解包，再经任务目录交给作业。强隔离的沙箱没有网络，不得为了让作业联网而放宽沙箱。动作地址来自工作流，只能按 §3.13 写明的规则拼出来、校验过才能访问。
13. **登记带上协议版本**（§3.1，协议 1.1）：注册请求带 `protocol_version`；保存的登记信息是旧版本的 Runner 留下的就重新注册，让控制面知道这个工位现在讲 1.1。
14. **带任务的心跳要密**（§3.4，协议 1.1）：任务运行期间带 `task_id` 的心跳间隔不超过 10 秒（控制面给了更短的间隔就按控制面的来）；空闲时的工位心跳不受影响。
15. **交还工位后停手**（§3.22，协议 1.1）：向人提问、交还工位成功之后，当前这一步跑完就不再执行后面的步骤，不回写结果，释放并发占用、清理任务目录；之后的 409 不按租约丢失处理。
16. **续做的准备先于第一步**（§3.20、§3.21，协议 1.1）：把 `resume` 与子任务的产物取回任务目录；取不回来或 `resume` 不合法时一步都不执行，按基础设施错误上报。
17. **步骤用受限令牌**（§3.16，协议 1.1）：`ci.job` 的步骤拿到的任务令牌只能调 `ctx`、`report` 与 `task_api` 里列出的任务树请求，换不到凭证明文。
18. **直连取源码只在宿主侧做，取不到按规则退回**（§3.23，协议次版本 1.2）：认领应答要求直连（`source.mode = direct`）时，Runner 在沙箱之外直接向托管平台取——只用 https、请求不带凭据头、跳转不离开同一个主机名、归档先落在任务目录之外核对过再解包；取不到时按 §3.23 的规则决定是退回控制面转发（`fallback = relay`）还是按基础设施错误上报（`fallback = none`），平台回 404 / 410 则这一步失败、不退回。
19. **换来的下载地址是机密，结果里如实写明源码怎么取的**（§3.23，协议次版本 1.2）：`source-ticket` 换来的地址只留在进程内存，进日志脱敏表，不写任务目录、日志、产物，不进命令行参数；`/result` 带 `source`，原因文字里不带地址与凭据。
20. **协议 1.3 的任务级凭据与身份通道**（§3.24）：讲 1.3 的 Runner 任务级请求带 `task_credential`，认领、心跳、续期仍带 `worker_token`；用任务级凭据发出的请求被拒（401 / 409）时停下任务，不清除工位身份、不重新注册；在工位应用里运行时，工位令牌经 3 号描述符的身份通道存取，不写文件。
21. **读写任务目录以任务目录为根**（12-12）：任务目录对作业可写，作业可以在里面放符号链接。Runner 进程在宿主侧读写任务目录里的文件（步骤脚本、文件命令文件、`GITHUB_*` 文件、动作清单、问题匹配器文件、产物与结果文件、下载落位、解包）时，路径上指向任务目录之外的符号链接一律不跟随：遇到这样的位置按作业的失败处理（不计入基础设施错误），说明里只写任务目录里的相对路径。Runner 只跟随目标写成相对路径的链接：目标写成绝对路径的链接，按指向任务目录之外处理。任务号只允许字母、数字、下划线与连字符；写法不对的认领应答不开始任务，按基础设施错误上报，说明里不回显任务号。

## 6. 与技术方案的差异

| 技术方案 | 本协议 | 原因 |
|---|---|---|
| 认领请求只带能力与槽位 | 增加 `isolation_level` | ADR-004 三级隔离匹配 |
| 进度上报 `/report` 带 `stage`、`state_digest` | 简化为 `progress` + `checkpoint_ref` | 检查点跨工位迁移留到 M1 |
| 新增 `PUT .../artifact` | 原方案产物引用由工位自填 | 产物必须落在控制面可校验的存储里，验收器才读得到 |
| 新增 `POST .../fail` | 原方案失败混在 result 里 | 失败要走退避重排，与「待验收」是两条路 |
| 工位令牌长期驻留 | 24h 有效期、注册即换发；到期前可续期（§3.12），续期链有上限（缺省 30 天，可配） | 缩短泄露窗口；到期的一次票据是对工位的重新背书 |
| 审批只有人工审批 | 疑似注入自动拒绝 | SEC-9.5 的控制面侧兜底 |
