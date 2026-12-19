# 作业运行约定

[English](job-runtime.md) | [简体中文](job-runtime.zh-CN.md)

本文面向编写工作流命令的人，覆盖作业在工位上得到的东西：工作目录、环境变量、能识别的输出命令、表达式，以及超时、取消、失败时 Runner 怎么处理。`ci.actions` 载荷与作业日志的线格式见[协议](../protocol/PROTOCOL.md)（[英文](../protocol/PROTOCOL.en.md)）§3.13、§3.14。以 GitHub 为任务来源时，作业的步骤遵守同样的约定，只有结果回传的办法不同（见最后一节）。

## 工作目录与文件布局

| 位置 | 内容 |
|---|---|
| 任务目录 | 工作目录后端是 `<work-root>/task-<任务ID>`；bwrap 后端的任务进程只看得到沙箱里的 `/work`。步骤的 `cwd`、`working-directory` 只能写任务目录内的相对路径 |
| 任务目录之外 | 任务进程看不到工位的状态目录与 Runner 自己的文件；`strong` 工位的沙箱里只有 `/work` 与 `/tmp`（tmpfs）可写，没有网络 |
| 描述符 3 | bwrap 后端下，任务进程多看到一个打开的描述符（3 号）：Runner 用它确认沙箱已经启动，作业不需要处理它 |
| 清理 | 任务结束时，不论成败，删除任务目录与辅助目录，并结束这个任务留下的进程。目录删不掉时，Runner 先把里面各层目录的权限补回来（作业可以把目录改成连属主自己也读不了的样子），再删一次，并快速重试几次（共等待 7 秒），不影响任务的结论；仍然删不掉时，这个工位暂停接新任务，每隔 30 秒再删一次；再清 3 轮仍然删不掉的目录被改名（`leftover-…`）挪到一边，工位恢复接任务，改过名字的目录留在磁盘上，等人工删除。这些规则只对控制面的任务生效；以 GitHub 为任务来源时只删一次，删不掉只记一条告警 |
| `.home/`、`tmp/` | 工作目录后端下任务的 `HOME` 与 `TMPDIR`。给了 `--task-home` 时改用它下面的目录 |
| `.ohpcd-ci/steps/` | `ci.actions` 写出的步骤脚本 |
| `.ohpcd-ci/file-commands/` | `ci.actions` 的四个文件命令文件，每步一套：`set_env_<序号>`、`set_output_<序号>`、`add_path_<序号>`、`step_summary_<序号>` |
| `.ohpcd-ci/event.json` | `ci.actions` 的事件内容，`GITHUB_EVENT_PATH` 指向它 |
| `.ohpcd-ci/tmp/` | `ci.actions` 的 `RUNNER_TEMP` |
| `.ohpcd-ci/_actions/` | `ci.actions` 下载的远端动作 |
| `.ohpcd-ci/job-result.json` | `ci.actions` 的结果文件，作为产物上传；作业可用 `job.artifact.path` 改路径 |
| `.ohpcd-resume/` | 续做的任务才有：上一次的进度 `resume.json` |
| `<任务目录>.etc/` | 与任务目录并列的辅助目录，Runner 自用：`ci.actions` 的作业日志 `job-log.ndjson`、bwrap 后端合成的 `/etc` 与 cgroup 证据 |

`ci.job` 的步骤依次执行，前一步失败后面的不再执行；外部文件只能经 `job.fetch` 由 Runner 下载进任务目录（地址必须是 `https`，可带 `sha256` 与 `max_bytes`）。`ci.job` 的步骤数上限是 200，单步 `run` 最长 16384 个字符，单步默认时限取 `--step-timeout`。

任务目录对作业可写，作业可以在里面放符号链接。Runner 在自己进程里读写任务目录里的文件（步骤脚本、文件命令文件、`GITHUB_*` 文件、动作清单、问题匹配器文件、产物与结果文件、下载落位、解包）时一律以任务目录为根打开：指向任务目录之外的链接跟不出去，遇到这样的位置按作业失败处理，说明里只写任务目录里的相对路径。指向任务目录内部、目标写成相对路径的链接照常跟随；目标写成绝对路径的链接一律按指向任务目录之外处理。问题匹配器文件与本地动作目录的路径上有任何符号链接都不用。

<!-- 依据 internal/isolation/types.go、internal/isolation/workspace.go、internal/isolation/bwrap.go、internal/executor/cijob.go、internal/executor/ciactions.go -->

## 环境变量

任务进程的环境从零开始，不继承 Runner 自己的变量。

| 变量 | 谁能看到 | 值 |
|---|---|---|
| `PATH` | 全部 | `--base-path` |
| `LANG`、`LC_ALL`、`TERM` | 全部 | `C.UTF-8`、`C.UTF-8`、`dumb` |
| `CI` | 全部 | 后端给 `1`；`ci.actions` 的缺省变量再设为 `true` |
| `OHPCD_SANDBOX` | 全部 | `workspace` 或 `bwrap` |
| `HOME`、`TMPDIR` | 全部 | 由后端放在最后，作业的 `env` 改不了 |
| `OHPCD_TASK_ID`、`OHPCD_TASK_TYPE` | 全部 | 任务 id、任务类型 |
| `OHPCD_TASK_API`、`OHPCD_TASK_TOKEN` | 外部执行器总有；`ci.job` 的步骤在认领应答带 `task.protocol.task_api` 时才有，且是受限令牌 | 本任务回环接口的地址与一次性令牌，任务结束即失效 |
| `OHPCD_TASK_DIR` | 外部执行器 | 任务目录在任务进程眼里的路径 |
| `OHPCD_RESUME_FILE`、`OHPCD_RESUME_KIND` | 续做的任务 | `resume.json` 的路径；`children` 或 `answer` |
| `job.env`、`job.secrets` | `ci.job` | `job.env` 原样给出；`job.secrets` 换成明文，只进环境变量，不写文件、不进日志 |

`ci.actions` 另有一组缺省变量，并按「后端基础变量、缺省变量、作业 `env`、`GITHUB_ENV`、Runner 自己的变量、复合动作的 `env`、步骤 `env`」的顺序叠加，右边的优先。`GITHUB_PATH` 累积的目录接在 `PATH` 最前面。

| 变量 | 值 |
|---|---|
| `CI`、`GITHUB_ACTIONS` | 都是 `true` |
| `GITHUB_ACTION` | 这一步的 `id`；没写 `id` 的 `run` 步骤依次是 `__run`、`__run_2`…… |
| `GITHUB_ENV`、`GITHUB_OUTPUT`、`GITHUB_PATH`、`GITHUB_STEP_SUMMARY` | 这一步四个文件命令文件的绝对路径 |
| `GITHUB_EVENT_PATH` | `.ohpcd-ci/event.json` 的绝对路径；作业没有事件时不设 |
| `GITHUB_WORKSPACE` | 工作目录的绝对路径 |
| `RUNNER_OS`、`RUNNER_ARCH`、`RUNNER_NAME` | `Linux`、`Windows`、`macOS` 或 `HarmonyOS`（鸿蒙电脑的构建报 `HarmonyOS`）；`X64`、`ARM64`、`ARM` 或 `X86`；工位登记的主机名 |
| `RUNNER_ENVIRONMENT`、`RUNNER_TEMP` | `self-hosted`；`.ohpcd-ci/tmp` |
| `GITHUB_EVENT_NAME`、`GITHUB_JOB`、`GITHUB_REF`、`GITHUB_REF_NAME`、`GITHUB_REF_TYPE`、`GITHUB_REF_PROTECTED`、`GITHUB_SHA` | 取自 `github` 上下文的同名字段，上下文里没有的不设 |
| `GITHUB_REPOSITORY`、`GITHUB_REPOSITORY_ID`、`GITHUB_REPOSITORY_OWNER`、`GITHUB_REPOSITORY_OWNER_ID`、`GITHUB_RUN_ID`、`GITHUB_RUN_NUMBER`、`GITHUB_RUN_ATTEMPT` | 同上 |
| `GITHUB_WORKFLOW`、`GITHUB_WORKFLOW_REF`、`GITHUB_WORKFLOW_SHA`、`GITHUB_ACTOR`、`GITHUB_ACTOR_ID`、`GITHUB_TRIGGERING_ACTOR` | 同上 |
| `GITHUB_HEAD_REF`、`GITHUB_BASE_REF`、`GITHUB_API_URL`、`GITHUB_SERVER_URL`、`GITHUB_GRAPHQL_URL` | 同上 |

规则：环境变量名只能由字母、数字、下划线组成且不以数字开头；`OHPCD_` 前缀保留，作业 `env` 里写了就一步都不跑；`GITHUB_*`、`RUNNER_*` 不能被作业覆盖，赋值被忽略并留下提醒；`NODE_OPTIONS` 不能经 `GITHUB_ENV` 设置。不设置的变量有 `RUNNER_DEBUG`、`RUNNER_TOOL_CACHE`；`GITHUB_ACTION_PATH` 只在动作内部才有。

<!-- 依据 internal/isolation/workspace.go、internal/isolation/bwrap.go、internal/executor/cijob.go、internal/executor/external.go、internal/executor/ciactions_expr.go、internal/executor/ciactions.go -->

## 步骤怎么执行（`ci.actions`）

| 项 | 约定 |
|---|---|
| 脚本 | `run` 先写成脚本文件再交给 shell。不写 `shell` 时是 `bash -e {0}`，没有 `bash` 退到 `sh -e {0}` |
| 可写的 `shell` | `bash`（另加 `--noprofile --norc -o pipefail`）、`sh`、`pwsh`、`powershell`、`python`；自定义写法必须含 `{0}`。`cmd` 不支持，作业一步都不跑 |
| `pwsh` 或 `powershell` 步骤的退出码 | 脚本经命令行以点加载（dot-source）的方式执行，与官方 runner 的做法相同。脚本里的 `exit` 语句让进程以 `1` 退出，不管它写的是几。在 GitHub 托管的 Windows 机器上，官方 runner 对这样的步骤同样报告 `Process completed with exit code 1.` |
| 上限 | 一个作业最多 100 步；单个脚本最长 256 KiB；环境变量合计超过 1024 KiB 时进程起不来 |
| `action.yml` | 只认常见的 YAML 写法（块映射、块序列、引号标量、块标量、流式集合、注释）；锚点与别名、标签、多文档、制表符缩进报错；文件上限 1 MiB，嵌套上限 64 层 |
| 服务变量（GitHub 任务来源） | 用 GitHub 任务来源时，每一步的进程还拿到官方客户端从作业消息里取出的服务变量：`ACTIONS_ID_TOKEN_REQUEST_URL`、`ACTIONS_ID_TOKEN_REQUEST_TOKEN` 每一步都有；`ACTIONS_RUNTIME_URL`、`ACTIONS_RUNTIME_TOKEN`、`ACTIONS_RESULTS_URL`、`ACTIONS_CACHE_URL`、`ACTIONS_CACHE_SERVICE_V2`、`ACTIONS_CACHE_MODE` 只在运行 JavaScript 动作的步骤里有；`ACTIONS_ORCHESTRATION_ID` 在 GitHub 一侧的开关打开时才有，每一步都有。它们排在步骤 `env` 之后，步骤自己写的同名变量盖不过；只进进程环境，不进 `env` 上下文。官方的 `actions/upload-artifact`、`actions/cache` 靠它们工作，还没有用这个 runner 对着 GitHub 实际运行过；JavaScript 动作要求 runner 上有 `node` |

<!-- 依据 internal/executor/ciactions.go、internal/miniyaml/miniyaml.go、internal/ghsource/jobconvert.go -->

## 输出命令

步骤输出里独占一行、形如 `::命令 [属性=值,…]::数据` 的行是工作流命令，命令名不分大小写；旧的 `##[命令 属性=值;…]数据` 写法同样识别。命令行不进日志。超过 64 KiB 的行不再当成命令。命令处理出错（例如 `set-output` 没写 `name`、它写的输出合计超过 1 MiB、用了被禁用的命令）时这一步失败，退出码是 `0` 也一样。

| 命令 | 作用 |
|---|---|
| `::add-mask::值` | 打码：从这一行之后起，作业所有输出与作业日志里出现的这个值都写成 `***`。一个作业经这条命令登记的值至多 100 条、合计至多 64 KiB，超出的不登记，留一条提醒并记一条注解 |
| `::set-output name=名字::值` | 写这一步的输出，与 `GITHUB_OUTPUT` 合并，同名以 `GITHUB_OUTPUT` 为准。这一步经它写的输出合计上限 1 MiB，超过时这一步失败 |
| `::save-state name=名字::值` | 收下这一行，没有作用 |
| `::set-env name=名字::值` | 缺省禁用。进程环境里 `ACTIONS_ALLOW_UNSECURE_COMMANDS=true` 时，从下一步起进环境 |
| `::add-path::路径` | 缺省禁用，放行条件同上。从下一步起接在 `PATH` 最前面；与 `GITHUB_PATH` 共用目录条数的上限 |
| `::add-matcher::文件` | 登记问题匹配器；命中的输出行换成一行 `##[级别]…` 提示，并记一条注解 |
| `::remove-matcher owner=名字::` 或 `::remove-matcher::文件` | 按 owner 或按文件移除匹配器 |
| `::debug::文字` | 不显示 |
| `::warning::文字`、`::error::文字`、`::notice::文字` | 日志里写一行 `##[warning]`、`##[error]` 或 `##[notice]`，并记一条注解；说明最长 4096 个字符 |
| `::group::名字`、`::endgroup::` | 分组：日志里写 `##[group]名字` 与 `##[endgroup]` |
| `::echo::on` 或 `::echo::off` | 打开后，处理过的命令行也回显进日志；缺省是关 |
| `::stop-commands::记号` | 到再次出现记号的那一行为止，输出里的命令都不处理。一个作业登记的记号至多 1000 条、合计 64 KiB，到了上限的那条命令不生效，留一条提醒 |

属性与数据里的 `%0D`、`%0A`、`%25` 还原为回车、换行、百分号，属性里另有 `%3A`、`%2C`。一个作业最多记 50 条注解。

| 文件 | 写法 | 生效 |
|---|---|---|
| `GITHUB_ENV` | 每行 `名字=值`，或多行 `名字<<分隔符`，到一行恰好是分隔符为止 | 从下一步起进环境与 `env` 上下文。格式错时这一步失败，整份不生效；文件本身超过 1 MiB 时这一步同样失败 |
| `GITHUB_OUTPUT` | 写法同上 | 成为 `steps.<id>.outputs.<名字>`；键与值合计上限 1 MiB，超过时这一步失败 |
| `GITHUB_PATH` | 每行一个目录 | 从下一步起接在 `PATH` 最前面，后加的更靠前。整个作业经它累计收下的目录至多 1000 条（`::add-path::` 共用这个上限，重复写的目录不多占）：再加新目录的那一份不生效，这一步失败。文件本身超过 1 MiB 时这一步同样失败 |
| `GITHUB_STEP_SUMMARY` | Markdown 文本 | 追加到作业摘要；单份上限 1 MiB，摘要合计上限 32 KiB，超出的那份不收录并留提醒 |

文件被作业删掉时按没有内容对待，并留一条提醒。文件的位置上不是普通文件时（被换成了目录或命名管道）这一步失败：Runner 打开这些文件时不会等下去。

<!-- 依据 internal/executor/ciactions_commands.go、internal/executor/ciactions_expr.go、internal/executor/ciactions_matcher.go、internal/executor/ciactions_annotation.go -->

## 表达式

写法是 `${{ 表达式 }}`。运算符有 `!`、`==`、`!=`、`<`、`<=`、`>`、`>=`、`&&`、`||`，没有算术运算。字面量有 `true`、`false`、`null`、`NaN`、`Infinity`。`null`、`false`、`0`、`NaN`、空字符串按假处理。表达式最长 21000 个字符，嵌套不超过 50 层。`format`、`join`、`toJSON` 的结果与模板求值出的字符串最长 1 MiB，超过时求值出错。一次求值另有两项总限额：函数调用至多 1000 次；函数调用返回的字符串与混排文本渲染出的整段文本合计至多 4 MiB。一次求值指一处 `${{ … }}` 的最外层求值，其中嵌套的调用、同一模板里的各个表达式共用这一份；没有求值到的不计（`&&`、`||` 短路掉的一边，`case` 没选中的值），引用上下文得到的值与字面量也不计。超过任一项时求值出错。

| 能写表达式的位置 | 可用的上下文 |
|---|---|
| `job.env` | `github`、`needs`、`strategy`、`matrix`、`vars`、`inputs`、`secrets` |
| `defaults.run` | 上行各项，另加 `env` |
| `job.outputs`、步骤的 `name`、`run`、`with`、`shell`、`working-directory`、`env`、`timeout-minutes` | 上行各项，另加 `job`、`runner`、`steps` |
| 步骤的 `if`、`uses` | 同上一行，但没有 `secrets` |

`steps.<id>` 有 `outputs`、`outcome`、`conclusion`；`job.status` 取 `success`、`failure`、`cancelled`；`runner` 有 `name`、`os`、`arch`、`temp`、`environment`；`github.token` 是 `null`；作业没拿到的密钥，`secrets.<名字>` 是空字符串。

| 函数 | 参数 |
|---|---|
| `contains`、`startsWith`、`endsWith` | 2 个 |
| `format` | 1 到 255 个 |
| `join` | 1 到 2 个 |
| `toJSON`、`fromJSON` | 1 个 |
| `case` | 3 到 255 个，可以是奇数个 |
| `hashFiles` | 1 到 255 个；`job.outputs` 里不能用 |
| `success`、`failure`、`cancelled`、`always` | 状态函数，不带参数 |

<!-- 依据 pkg/expr/expr.go、pkg/expr/parse.go、internal/executor/ciactions_expr.go -->

## 超时、取消与失败

| 情形 | 步骤（`ci.actions`） | 作业结论 | 上报 |
|---|---|---|---|
| 步骤退出码不是 `0` | `outcome`、`conclusion` 都是 `failure` | `failure`；后面的步骤逐个判 `if`，没写 `if` 的记 `skipped` | 结果文件照常上传，经 `/result` 上报，不走 `/fail` |
| `continue-on-error: true` 的步骤失败 | `outcome` 是 `failure`，`conclusion` 是 `success` | 不受影响 | — |
| 步骤超过 `timeout-minutes` | `failure`，`error` 为 `timed_out` | `failure` | 同第一行 |
| 作业超过 `timeout_sec`（缺省 21600 秒） | 被终止的那一步记 `cancelled` | `timed_out` | 同第一行 |
| 控制面请求取消 | 在跑的那一步记 `cancelled`；后面的步骤里 `if: always()`、`if: cancelled()` 为真的照跑，其余跳过 | `cancelled` | 结果文件、作业日志、`/result` 照常。收尾步骤超过宽限期（缺省 300 秒）仍未结束时强制停止，走 `/fail` |
| `ci.job` 的步骤失败或超时 | 后面的步骤不再执行 | — | `/fail`，`is_infra_error=false` |
| `ci.job`、外部执行器收到取消 | 立即停止 | — | `/fail`，`is_infra_error=false`，说明是 `操作已被取消` |
| 租约丢失（心跳得到 `409`） | 立即停止，进程被结束 | — | 不再向控制面回写这个任务 |
| Runner 收到 `SIGTERM`、`SIGINT` | 进程被结束 | — | `/fail`，`is_infra_error=true`，说明是 `工位关停，任务中断` |
| 作业向人提问、申请审批或交还工位成功 | 当前这一步跑完即停，后面的步骤不再执行 | — | 不发 `/result`、`/fail`，只做本地清理 |

作业内容在 GitHub 上合法、这里还不支持的写法（`uses: docker://…`、`shell: cmd`、在容器里执行）在预检时拦下：一步都不跑，结论 `failure`，结果文件的 `error` 以 `unsupported: ` 开头。

<!-- 依据 internal/task/task.go、internal/executor/ciactions.go、internal/executor/cijob.go -->

## 退出码与错误归类

| 类别 | 判定 | 控制面的处理 |
|---|---|---|
| 任务失败（`is_infra_error=false`） | 步骤退出码不是 `0`；任务载荷不合法；要求的测试报告或声明的产物缺失；文件命令格式错；作业把自己的任务目录移走或替换；把任务目录里的文件或目录换成指向任务目录之外的符号链接，而 Runner 正要经它读写 | 计入重试次数 |
| 基础设施错误（`is_infra_error=true`） | 沙箱或 scope 起不来；没有 `/bin/sh`；启动子进程失败；一次性目录建不出；取源码或下载动作时控制面不可达或应答 `5xx`；换凭证明文失败；磁盘满、只读文件系统这类运行环境故障；工位关停；执行器内部错误 | 不计入重试次数，一律重新排队，直到 `deadline_at` 为止（ADR-001） |
| 外部执行器的退出码 | `0` 成功；`3` 是基础设施失败；其余是任务失败，说明取标准错误输出的尾部 | 按以上两类分别处理 |

按 ADR-001，基础设施错误不消耗任务的 `attempts`，只受 `deadline_at` 约束；`infra_failures` 计数只用于告警。

<!-- 依据 internal/task/task.go、internal/executor/executor.go、internal/executor/cijob.go、internal/executor/external.go、adr/README.md -->

## 结果与日志怎么回传

| 内容 | 去向 |
|---|---|
| `ci.job` 的结果 | `job.result.from` 指向的 JSON 进入 `result_summary.result`；`job.artifact.path` 指向的文件作为产物上传；`job.tests.report` 按声明解析成测试摘要 |
| `ci.actions` 的结果文件 | 含 `conclusion`、`steps[]`、`annotations`、`outputs`、`summary`、`error`；每一步有 `number`、`name`、`outcome`、`conclusion`、`exit_code`、`duration_ms`、`stdout_tail`、`stderr_tail`、`notes`。两段输出尾部各 1024 字节，写入前打码 |
| `ci.actions` 的作业日志 | NDJSON 文件 `job-log.ndjson`：`header` 一条，每步 `step` 的开始与结束各一条，输出按到达先后合并成 `out` 记录（`data` 是 base64，带 `elapsed_ms`），末尾 `end` 一条。大小上限取 `--job-log-max-bytes`，超限只留开头并标 `truncated` |
| 作业日志的上传 | 产物上传之后、`/result` 之前经 `PUT /v1/runners/tasks/<任务ID>/logs` 上传。尽力而为：写不成或传不上不影响作业结论，原因写进最后一次进度上报的 `job_log` 字段 |
| `ci.job`、外部执行器的输出尾部 | 步骤失败或超时时，说明里带 `stdout_tail`、`stderr_tail`，随失败上报进审计 |
| 打码 | 仓库密钥与 `::add-mask::` 登记过的值，在作业日志、结果文件、输出尾部里一律写成 `***` |

以 GitHub 为任务来源时，Runner 把每一步的状态、日志与结果经 GitHub Actions 的接口直接报给 GitHub。与官方 runner 不一样的地方见[已知限制](known-limitations.zh-CN.md)。

<!-- 依据 internal/executor/ciactions.go、internal/executor/ciactions_log.go、internal/executor/cijob.go、internal/task/task.go、pkg/protocol/client.go -->

## 示例

```bash
# 写一步的输出与环境变量，供后面的步骤使用
echo "version=1.2.3" >> "$GITHUB_OUTPUT"
echo "BUILD_MODE=release" >> "$GITHUB_ENV"
# 多行值
cat >> "$GITHUB_OUTPUT" <<'EOF'
notes<<EON
第一行
第二行
EON
EOF
# 分组、提示、打码
echo "::group::安装依赖"
echo "::warning::这项检查已被跳过"
echo "::add-mask::$(cat signing-key.txt)"
echo "::endgroup"
```

## 相关文档

[命令行参考](cli.zh-CN.md) · [配置参考](configuration.zh-CN.md) · [部署指南](deployment.zh-CN.md) · [排障](troubleshooting.zh-CN.md) · [协议](../protocol/PROTOCOL.md)（[英文](../protocol/PROTOCOL.en.md)） · [架构](architecture.zh-CN.md) · [设计记录](adr/README.md)（[英文](adr/README.en.md)）
