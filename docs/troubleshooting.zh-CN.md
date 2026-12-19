# 排障

[English](troubleshooting.md) | [简体中文](troubleshooting.zh-CN.md)

本文按症状组织，覆盖 Runner 启动、登记、联网、执行任务、GitHub 任务来源、隔离各环节的常见故障：每一条给出代码里的日志关键字、原因与处理办法。配置项的含义见[配置参考](configuration.zh-CN.md)。

## 日志在哪

| 运行方式 | 看哪里 |
|---|---|
| 直接运行 | 标准错误；给了 `--log-file` 时写文件 |
| Linux `strong` 工位 | `journalctl _UID=<uid> _SYSTEMD_USER_UNIT=ohpcd-runner.service -f` |
| 模拟鸿蒙工位 | `journalctl -u ohpcd-runner-ohos-sim.service -f` |
| 每一行的样子 | `时间 级别 消息 {JSON 字段}`。时间是 UTC，级别是 `DEBUG`、`INFO`、`WARN`、`ERROR`，敏感值写成 `***` |
| 状态与事件 | `ohpcd-runner status` 说明是否需要重新登记；`run --events`（`github run --events` 相同）把状态变化逐行写到标准输出 |

<!-- 依据 cmd/ohpcd-runner/main.go、pkg/logx/logx.go、deploy/strong_worker_host.sh、deploy/ohos_sim_worker_host.sh -->

## 启动就退出

启动阶段的失败写在标准错误，行首是 `ohpcd-runner: `；下表的关键字是其中的一段。

| 日志关键字（原文） | 原因 | 处理 |
|---|---|---|
| `配置错误：控制面地址必填：--url 或 OHPCD_RUNNER_URL` | `run`、`register` 没有给控制面地址 | 加 `--url` 或环境变量 `OHPCD_RUNNER_URL`；用安装脚本时给 `CONTROL_URL` |
| `配置错误：控制面地址不在本机，必须用 https` | 控制面不在本机，地址却是 `http` | 改用 `https`。只有隔离网络里的测试环境才用 `--allow-insecure-http` 放行 |
| `配置错误：控制面地址不合法：…` | 地址缺协议、缺主机名，或端口不对 | 写成 `http(s)://主机[:端口]` |
| `配置错误：控制面地址里不能带用户名与口令；…` | 控制面地址写成了 `http://用户:口令@主机` | 地址里去掉用户名与口令，只写 `http(s)://主机[:端口]` |
| `配置错误：本机自评隔离级别只到 …，不能登记 …——不得虚报` | `--isolation` 给的级别高于本机自评的结果 | 按实际能力下调级别；`github run` 可以不带 `--isolation`。要 `strong` 就按[部署指南](deployment.zh-CN.md)补齐条件 |
| `配置错误：主机名缺省值生成失败：…` | 没给 `--hostname`，而状态目录里生成不了主机 id | 检查状态目录是否存在、工位用户能否写 |
| `ohpcd-runner: <原因>`，退出码 `2` | 参数写法不对 | 对照[命令行参考](cli.zh-CN.md)；`ohpcd-runner help` 打印用法 |
| `多余的参数：…`，退出码 `2` | 多出了位置参数 | 去掉多余的参数 |
| `没有读到系统根证书：到控制面的 https 连接会失败` | 系统里没有可读的根证书 | 用 `--ca-bundle` 或 `OHPCD_RUNNER_CA_BUNDLE` 指定根证书 PEM 文件 |
| `控制面不在本机，却用着明文 http：…` | 用 `--allow-insecure-http` 放行了明文连接 | 这是放行时的警告。能配 `https` 就改回去 |

其余以 `配置错误：` 开头的消息都是参数取值越界，消息里写明允许的范围。

<!-- 依据 cmd/ohpcd-runner/main.go、cmd/ohpcd-runner/netcheck.go、internal/config/config.go、internal/isolation/select_linux.go -->

## 一直等票据（退出码 5，服务反复重启）

| 日志关键字（原文） | 原因 | 处理 |
|---|---|---|
| `需要注册票据：没有一次性票据（--ticket-file / OHPCD_RUNNER_TICKET）` | 没有可用的身份，也没有票据 | 把票据写进 `--ticket-file` 指向的文件。安装脚本装的服务读状态目录下的 `ticket.txt`，属主是工位用户，权限 `0600` |
| `需要注册票据：读取注册票据失败：…` | 票据文件读不了，或者不符合条件：不是普通文件（`登记票据文件不是普通文件`）、超过 4 KiB（`登记票据文件太大`）、类 Unix 系统上同组或其他用户能读写（`登记票据文件的权限太宽`） | 把票据写进一个不超过 4 KiB、权限 `0600` 的普通文件，属主是工位用户；再检查路径 |
| `需要注册票据：票据被控制面拒绝（…）` | 票据无效、已过期，或不是为这个主机名签发的 | 重新签发。主机名在控制面已有登记时，票据要为这个主机名签发 |
| `需要注册票据：工位应用没有经身份通道给出一次性票据` | 身份通道模式下，工位应用没有给出票据 | 检查工位应用 |
| `需要重新登记工位：登记参数已变化（主机名 / OS / 协议版本 / 隔离级别 / 任务类型 / 能力 / 并发）` | 这些登记参数里有一项变了 | 改回原参数，或带票据重新登记 |
| `需要重新登记工位：本工位讲的协议版本变了` | 换上的二进制讲的协议版本与保存的身份不同 | 带票据重新登记 |
| `需要重新登记工位：控制面地址与登记时不一致` | 控制面地址改了 | 改回原地址，或带票据重新登记 |
| `需要重新登记工位：工位令牌已过期` | 停机时间超过了令牌的有效期 | 带票据重新登记 |
| `工位身份文件不可用：权限过宽` | `worker.json` 的权限比 `0600` 宽 | 把权限改成 `0600` |
| `工位身份文件不可用：不是合法 JSON`、`缺少` | 身份文件损坏 | 带票据重新登记 |
| `续期链到了上限` | 续期链到了控制面设定的上限 | 带新票据重新登记 |
| `票据文件删除失败` | 登记成功，但票据文件删不掉。`ohpcd-runner status` 会提示 `文件未能删除，请手动清除`，状态目录里留下 `ticket-not-removed.json` | 手工删除票据文件 |

<!-- 依据 internal/runner/runner.go、internal/secrets/store.go、cmd/ohpcd-runner/main.go -->

## 连不上控制面

| 日志关键字（原文） | 原因 | 处理 |
|---|---|---|
| `控制面不可达：` | 域名解析、连接或握手失败，冒号后是方法、路径与原因 | 在工位主机上以工位用户运行 `ohpcd-runner netcheck --url https://ci.example.com`，按输出里以 `_error` 结尾的行排查 |
| `控制面调用失败`（带 `what`、`error` 字段） | 对控制面的一次调用失败 | 看 `error` 字段 |
| `认领失败，退避`（带 `wait` 字段） | 认领请求失败，等待后重试 | 偶发的会自行恢复。持续出现时按第一行排查 |
| `控制面响应不是信封：` | 收到的应答不是控制面的 JSON 信封，多半是反向代理返回的错误页 | 检查反向代理是否把 `/v1/...` 原样转给控制面 |
| `控制面响应读取失败：` | 应答读到一半断了 | 网络不稳定。持续出现时排查链路 |
| `控制面拒绝了工位令牌（401，` | 工位令牌失效 | Runner 清掉身份去找票据。放入票据后自动恢复 |
| 事件 `control_unreachable` | 对控制面的调用连续失败满 30 秒 | 按上面几行排查。恢复后发出事件 `control_reachable` |
| `task 心跳未送达` | 任务运行期间有一次心跳没送到 | 偶发的无碍。连续失联超过租约时长，任务会被控制面回收 |
| `task 遇到 401：工位令牌失效` | 任务执行途中工位令牌失效 | 任务不再上报，由控制面按租约到期回收。原因按上面 `控制面拒绝了工位令牌` 一行排查 |
| `task 租约丢失，停止执行并清理本地状态` | 心跳得到 `409`，控制面已把这个任务交给别的工位 | 不需要处理 |

<!-- 依据 pkg/protocol/client.go、internal/runner/runner.go、internal/task/task.go、cmd/ohpcd-runner/netcheck.go -->

## 注册或认领被拒

| 日志关键字（原文） | 原因 | 处理 |
|---|---|---|
| `控制面拒绝：HTTP <状态码> <代码>：<说明>` | 控制面拒绝了这次请求 | 状态码、代码与说明都由控制面给出，按它处理 |
| `基础设施错误：注册请求失败：` | 登记请求被拒绝，或没有发出去 | 看后面带的原因，常见的是票据问题 |
| `重新注册失败，退出` | 收到 `401` 之后重新登记没有成功 | 按上一行处理 |
| `基础设施错误：工位身份保存失败：` | 身份写不进状态目录 | 检查状态目录的属主、权限与磁盘空间 |
| `配置错误：--task-types 里的`、`--task-types 把所有任务类型都滤掉了，工位无事可做` | `--task-types` 写错了 | 只列可用的任务类型，至少留一个 |
| `配置错误：--source-hosts 里的` | `--source-hosts` 里写了 IP 地址或通配符 | 改写成 `主机名[:端口]` |

工位已经登记、也一直在线，却总没有 `领到任务` 这一行：Runner 这边没有报错。任务的隔离要求与工位级别是否匹配由控制面决定，到控制面一侧核对该仓库的最低隔离级别。

<!-- 依据 pkg/protocol/client.go、internal/runner/runner.go、internal/config/config.go -->

## 任务执行失败

| 日志关键字或说明（原文） | 原因 | 处理 |
|---|---|---|
| `步骤 <名> 失败（exit N）` | `ci.job` 的某一步退出码不是 `0` | 失败上报里带 `stdout_tail`、`stderr_tail`，从输出的尾部查起 |
| `步骤 <名> 超时（上限 …）` | `ci.job` 的某一步超过了时限 | 缩短这一步，或调大该步的 `timeout_sec`、`--step-timeout` |
| `作业超时（上限 …）` | `ci.actions` 作业超过了 `timeout_sec`，结论是 `timed_out` | 在作业日志里找到被终止的那一步 |
| `步骤 <序号>（<名>）以退出码 N 失败` | `ci.actions` 的某一步失败，作业结论是 `failure` | 结果文件里该步的 `stdout_tail`、`stderr_tail` 与作业日志里有输出 |
| `找不到 shell 可执行文件：` | `ci.actions` 的某一步要用的 shell 不在任务的 `PATH` 上，这一步没有启动 | 把它所在目录加进 `--base-path` |
| `找不到 node：JS 动作` | JS 动作需要 `node`，任务的 `PATH` 上没有 | 在工位 PATH 上装 `node`，或把它的目录加进 `--base-path` |
| `没有 /bin/sh：` | 平台上没有 `/bin/sh`，起不了命令 | 属于基础设施错误。装上 `/bin/sh` |
| `外部执行器失败（exit N）：` | 外部执行器的处理程序以 `0`、`3` 之外的退出码结束 | 说明取自处理程序标准错误输出的尾部，改处理程序 |
| `外部执行器报告基础设施失败：` | 处理程序以退出码 `3` 结束 | 按基础设施错误上报，任务重新排队。排查处理程序依赖的环境 |
| `外部执行器没有在标准输出末尾给出结果 JSON` | 处理程序的输出不合约定 | 在标准输出的最后输出一段结果 JSON |
| `凭证标签不在本任务的授权范围：` | 作业引用了任务没有被授权的凭证标签 | 改作业里引用的标签 |
| `作业没有产出声明的文件：` | 声明的产物文件不存在 | 检查作业里写产物的路径 |
| `任务要求测试（acceptance.tests.required），但作业没有声明 job.tests.report` | 任务要求测试报告，作业没有声明 | 在作业里声明 `job.tests.report` |
| `操作已被取消：收尾步骤没有在宽限期内结束，已强制停止` | 取消之后，收尾步骤超过了宽限期 | 让收尾步骤在宽限期内结束，或调大 `OHPCD_RUNNER_CANCEL_GRACE_SECONDS` |
| `… 指向了任务目录之外`（前面是任务目录里的相对路径） | 作业在任务目录里放了指向外部的符号链接，Runner 不跟随这样的链接 | 是作业的失败，不是基础设施错误。把链接的目标改成相对路径；目标写成绝对路径的链接也按指向外部处理 |
| `… 不是普通文件` | Runner 要读写的位置上是个目录，或者作业把文件换成了命名管道 | 是作业的失败。检查作业里改动任务目录的步骤 |
| `… 的上级不是目录`、`… 没有访问权限（通常是作业改了任务目录里的权限）` | 作业把任务目录里的某一级换成了文件，或者改了目录的权限 | 是作业的失败。检查作业里改动任务目录的步骤 |
| `GITHUB_PATH 超过 1000 条目录（整个作业累计，文件命令的上限）：这一份不生效`、`PATH 上累计的目录超过 1000 条（上限）` | 作业往 `PATH` 上加的目录累计到了上限 | 减少加进 `PATH` 的目录。重复写同一个目录不多占 |
| `hashFiles() 读不了目录（…）：…` | `hashFiles()` 要列的目录读不了，例如作业改了它的权限 | 说明里只有工作目录里的相对路径和原因。检查作业里改动任务目录的步骤 |

<!-- 依据 internal/executor/cijob.go、internal/executor/external.go、internal/executor/ciactions.go、internal/executor/ciactions_action.go、internal/executor/ciactions_hashfiles.go、internal/isolation/types.go、internal/task/task.go -->

## GitHub 任务来源

`github register` 与 `github forget` 的提示写到标准错误，行首是 `ohpcd-runner github register：` 或 `ohpcd-runner github forget：`；`github run` 的提示写进它的运行记录，同样输出到标准错误。下表的关键字是这些行里的一部分。

| 日志关键字或提示（原文） | 原因 | 处理办法 |
|---|---|---|
| `ohpcd-runner github: 缺少子命令（register / run / forget）`、`未知的 github 子命令：…`，退出码 `2` | 运行 `github` 时没有带子命令，或子命令不认识 | 子命令是 `github register`、`github run` 与 `github forget`，见[命令行参考](cli.zh-CN.md) |
| `--repo、--name、--token-file 都要给`，退出码 `2` | `github register` 必填的三个参数缺了一个 | 三个都给上 |
| `仓库地址要以 https:// 开头`、`仓库地址要指到某个仓库，…`、`暂只支持 github.com 上的仓库` | `--repo` 不是 GitHub 上一个仓库的地址 | 写成 `https://github.com/<所有者>/<仓库>` |
| `状态目录里已经有一份 GitHub 登记（…）`，退出码 `4` | 状态目录里已经保存着一份登记 | 用这个状态目录运行 `github run`。要重新登记，先执行 `github forget`，并在仓库的 *Runners* 页面删除不再用的那个 runner |
| `读不到登记令牌文件—— …`、`登记令牌文件不是普通文件`、`登记令牌文件权限过宽（…），应为 0600`、`登记令牌文件里应当只有一行登记令牌` | `--token-file` 指向的文件不存在、不是普通文件、别人也读得到，或者不止一行 | 把令牌写进一个权限 `0600` 的普通文件，只写一行。登记令牌一小时后失效，过期了重新生成 |
| `GitHub 上已有同名的 runner` | 仓库里已经有同名的 runner | 用 `--name` 换一个名字，或在仓库的 *Runners* 页面删除原来的 runner |
| `连不上 GitHub（…）—— …` | 连不上 GitHub | 用 `ohpcd-runner netcheck --host …` 检查[部署指南](deployment.zh-CN.md)里列出的主机。系统没有可读的根证书时，用 `--ca-bundle` 给一份 |
| `看不懂 GitHub 的应答（…）—— …` | GitHub 的应答不是这一版认得的形状，GitHub 调整了接口 | 提示里写着请求方法与路径，把它们报告给 Runner 的维护者 |
| `状态目录里的 GitHub 登记文件不能用：权限过宽（…），应为 0600` | `github.json` 组或其他用户读得到 | 把权限改成 `0600` |
| `状态目录里的 GitHub 登记文件不能用：不是合法 JSON`、`…：不是普通文件`、`…：文件过大` | `github.json` 损坏了 | 执行 `github forget` 后重新登记 |
| `这个登记不是新流程的，不能从取消息服务取任务` | `github.json` 不是这一版 Runner 写的 | 重新登记 |
| `GitHub 上已经没有这个 runner 的登记，需要重新登记`、`GitHub 上的登记已被删除，需要重新登记`、`GitHub 认为这个 runner 的版本太旧，不再派任务给它` | GitHub 不再接受这份登记：这个 runner 在仓库里被删除了，或者它的版本被拒绝 | 执行 `github forget` 后重新登记。最后一种先更新 Runner |
| `GitHub 上已经有这个 runner 的会话——可能有另一个 runner 正用着同一份登记在运行` | 另一个进程正在用同一份登记运行 | 一份登记只给一个 runner 用。停掉另一个进程 |
| `会话一直冲突，不再重试—— …`、`换令牌一直出错，不再重试—— …`、`取消息连续出错 N 次，不再重试—— …` | `github run` 放弃了，以退出码 `3` 退出 | 破折号后面是原因。原因排除之后再启动，保存的登记仍可使用 |
| `无法把 Runner 进程设成不可转储（…），不启动` | 登记里的长期私钥可能被从 Runner 进程的内存里读走 | 看提示里的原因。确认这台机器上可以接受时，设置 `OHPCD_RUNNER_DUMPABLE=1` |
| `工作目录后端：作业进程与 Runner 是同一个系统用户，作业进程读得到本机的 GitHub 登记` | 启动时的一条警告：`github run` 用的是工作目录后端 | 这里只运行自己信任的工作流时不必处理；否则加 `--isolation strong` |
| `Resource not accessible by integration`（出现在 GitHub 上检出那一步） | 作业令牌读不了仓库内容 | 在工作流里加上 `permissions: contents: read` |
| `作业用了执行器还不支持的写法：作业要求在容器里运行（作业容器或服务容器），这台工位不支持容器` | 作业要求作业容器或服务容器；作业在 GitHub 上的「Set up job」一步失败 | 不支持容器，修改工作流 |
| `作业用了执行器还不支持的写法：第 N 步是后台步骤，执行器还不支持` | 作业里有在后台运行的步骤；作业在 GitHub 上的「Set up job」一步失败 | 从工作流里去掉后台步骤 |
| `等待正在跑的作业结束没有等到：它的结果可能没有报上去` | 有作业在运行时 `github run` 被停止，作业没有按时结束 | 这个作业在 GitHub 上没有结果。重新运行工作流 |
| `已清理上一次运行留下的作业` | 上一次 `github run` 在作业运行中被结束 | 这是一条提示，不必处理 |

作业一直在排队、不开始，Runner 的运行记录里也没有任何提示：GitHub 在等一个标签与 `runs-on` 相符的 runner。在仓库的 *Runners* 页面确认这个 runner 显示为空闲（只有 `github run` 在运行时它才是空闲的），并确认 `runs-on` 里的每个标签都在这个 runner 的标签里。标签写在运行记录里 `开始从 GitHub 取任务` 那一行。

<!-- 依据 cmd/ohpcd-runner/github.go、cmd/ohpcd-runner/github_run.go、internal/ghsource/register.go、internal/ghsource/listener.go、internal/ghsource/store.go、internal/ghsource/jobconvert.go、internal/ghjob/ghjob.go -->

## 隔离与安全

| 日志关键字（原文） | 原因 | 处理 |
|---|---|---|
| `本机没有 /usr/bin/bwrap：按工作目录后端登记` | 没有安装 bubblewrap | 安装 bubblewrap。不装就只能登记为 `workspace` |
| `bwrap 后端初始化失败，按工作目录后端登记：`、`bwrap 自评失败，按工作目录后端登记：` | bwrap 起不来 | 看冒号后的原因，重跑部署脚本 |
| `bwrap 命名空间探针未通过，按工作目录后端登记` | 系统不允许非特权用户使用命名空间 | 系统有这项限制时，要给 bwrap 单独放行（部署脚本会写 AppArmor 配置） |
| `bwrap 自评只到 …：namespaces=… cgroup_limits=… network_isolated=…` | 登记为 `strong` 的三项条件没有全满足 | `cgroup_limits=false` 时，多半是工位用户没有自己的 user manager：执行 `loginctl enable-linger <用户>` |
| `沙箱启动失败：` | 某个任务启动时，bwrap 或 `systemd-run` 没能把沙箱搭起来 | 按基础设施错误上报，任务重新排队。持续出现时检查上面三项，并确认服务单元没有加沙箱选项。这台机器上收不到沙箱里的启动信号时，作业以 1 退出并且自己打印了以 `bwrap: ` 开头的行，也会被这样判断 |
| `作业步骤没有在系统调用过滤下运行` | 某个作业步骤没能带着系统调用过滤运行 | 看 `reason` 字段。步骤照原方式运行，任务结论不受影响 |
| `这一步没有装上系统调用过滤，照原方式运行` | 同上一行，这一句写在作业日志里 | 同上 |
| `身份通道已断开：不再认领新任务` | 工位应用关闭或弄断了身份通道 | Runner 等手上的任务结束并上报之后，以退出码 `6` 退出。检查工位应用后重新拉起 Runner |
| `--identity-fd 指向的不是套接字`、`--identity-fd 指向的描述符不存在` | 交给 Runner 的描述符不对 | 交进来的必须是一对套接字的一端，编号不小于 `3` |
| `已清理上一次运行留下的任务` | 上一次运行在任务进行中被结束。启动时的这一遍清理只在 Linux 构建上做；其它系统上 Runner 启动时不清上一次运行留下的东西 | 这是提示，不需要处理。Linux 以外的系统上，上一次运行留下的东西要手动清理 |
| `任务已在运行，不重复执行（等租约到期后由控制面收回）` | 控制面把正在运行的任务又发来一次 | 不需要处理：Runner 没有重复执行，任务等租约到期由控制面收回。反复出现时查控制面上这个任务的状态 |

<!-- 依据 internal/isolation/select_linux.go、internal/isolation/bwrap.go、internal/isolation/seal.go、internal/identchan/fd.go、internal/runner/runner.go、cmd/ohpcd-runner/main.go -->

## 其它

| 日志关键字（原文） | 原因 | 处理 |
|---|---|---|
| 日志里出现 `***` | 密钥与敏感值被遮蔽 | 正常现象 |
| `task 作业日志没有上传（不影响任务结论）` | 作业日志没有写成，或者没有传上去 | 作业结论不受影响，结果文件里每一步的输出尾部仍然在。按 `error` 字段排查磁盘与网络 |
| `续期后的身份保存失败，下个节拍重试` | 续期成功，但新的身份写不进状态目录 | 检查磁盘空间与目录权限 |
| `task 失败未能上报（控制面不可达 / 令牌失效）——租约到期后由控制面回收` | 任务失败了，但报告没有送达 | 不用重试。租约到期后控制面回收这个任务 |
| `有目录没能清掉：清掉之前工位不接新任务，之后会隔一段时间再清一次`、`目录仍然没能清掉，稍后再清` | 任务结束后，它的任务目录或辅助目录没能删掉。删掉之前工位不接新任务；Runner 每 30 秒再清一次 | 这一行与 `cleanup_pending` 事件带有路径与原因。多半是作业在目录里留下了不手动处理就删不掉的东西，例如 Runner 补不回来的权限。再清 3 轮仍然删不掉时，目录被改名挪到一边（见下一行）。以 GitHub 为任务来源时目录只删一次，只记一条告警（`GitHub 作业的任务目录没有清干净`） |
| `目录再清了几轮仍然删不掉：已改名挪到一边，工位恢复接任务…` | 再清 3 轮仍然删不掉，目录已改名，新名字以 `leftover-` 开头，它还留在磁盘上 | 确认里面没有要留的东西之后手动删除。改名也没有做成时，这一行以 `改名挪到一边也没有做成：清掉之前工位不接新任务` 结尾，要等目录被手动删掉之后工位才接任务 |
| `旧的身份文件改名留底失败` | 控制面地址变化后，旧身份文件没能改名 | 不影响运行。状态目录写不进时按上面第二行排查 |

<!-- 依据 internal/task/task.go、internal/runner/runner.go、internal/runner/cleanup.go、internal/ghjob/ghjob.go、pkg/logx/logx.go -->

## 相关文档

[命令行参考](cli.zh-CN.md) · [配置参考](configuration.zh-CN.md) · [作业运行约定](job-runtime.zh-CN.md) · [部署指南](deployment.zh-CN.md) · [协议](../protocol/PROTOCOL.md)（[英文](../protocol/PROTOCOL.en.md)） · [架构](architecture.zh-CN.md) · [设计记录](adr/README.md)（[英文](adr/README.en.md)）
