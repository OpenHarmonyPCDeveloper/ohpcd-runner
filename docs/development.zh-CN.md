# 开发指南

[English](development.md) | [简体中文](development.zh-CN.md)

代码结构、构建与测试。

## 结构

```
cmd/ohpcd-runner/        子命令：version / self-check / status / register / run / tasktool / netcheck / seal / github
internal/
  config/                配置：命令行 > 环境变量 OHPCD_RUNNER_* > 平台默认值；敏感值只走文件 / 环境变量
  ghsource/              GitHub 任务来源：直接作为 GitHub Actions 的自托管 runner 接入某个仓库（登记、换访问令牌、取任务、上报；见文档「架构」第 10 节）
  ghjob/                 GitHub 任务来源的作业执行：把一个作业放进隔离后端执行、取消时的收尾宽限、结果上报
  secrets/               工位身份 worker.json（目录 0700、文件 0600，权限过宽拒用）
  identchan/             身份通道：工位应用经 3 号描述符交给 Runner 的一条套接字，令牌由工位应用保管（见[安全模型](security.zh-CN.md)）
  isolation/             后端选择与自评；工作目录后端；Linux bwrap 后端；Runner 在宿主侧读写任务目录用的根句柄（TaskDir）
  seal/                  作业进程的系统调用过滤：seal 子命令、握手、Linux arm64 / x86_64 的过滤规则
  netcheck/              网络自检：系统根证书的来源、到控制面的域名解析 / 连接 / TLS 握手
  miniyaml/              action.yml 用的 YAML 子集解析器（零依赖，1 MiB 上限）
  executor/              ci.job / ci.actions / 外部执行器；ci.actions 的 uses 步骤（内置 actions/checkout、复合动作、JS 动作）与 tar.gz 安全解包
  task/                  单任务生命周期：心跳、start、执行、fetch、产物、作业日志、清理、result / fail；租约丢失立刻停
  transcript/            实时记录：状态目录 `jobs/<任务编号>.ndjson`，给宿主应用显示每个任务的步骤进度与作业输出
  runner/                主循环：并发槽位、节拍、续期、退避重连、401 重注册、关停
  version/               版本 / commit / 构建时间
  testutil/fakecontrol/  测试用假控制面
pkg/                     给别的模块复用的包（internal/ 下的包只有本模块能用）
  expr/                  Actions 表达式子集的解析 + 求值 + `${{ }}` 模板（纯函数）
  protocol/              runner-protocol 1.0 到 1.4 的类型 + 客户端（登记时的版本号仍是 1.3；信封解包，错误类型化：401 / 409 / 429 可判别；不跟随重定向，不自动重试）；
                         控制面 Go 版按同一份类型实现服务端
  logx/                  日志 + 密钥遮蔽；写入永不阻塞
```

`pkg/expr` 与控制面（Go 实现）是同一份子集的两份实现，对不对得上由
[`protocol/expr-cases.json`](../protocol/expr-cases.json) 钉住——改任何一边的行为，先改语料，再让两边同时过（PROTOCOL §3.13）。

改 `executor/`、`task/` 里读写文件的代码时有一条约定：Runner 进程在宿主侧读写**任务目录里**的文件，一律经 `isolation.TaskDir` 上的方法（`OpenFile` / `ReadFile` / `WriteFile` / `Create` / `MkdirAll` 等，内部是以任务目录真实路径为根的 `os.Root`），不要用 `os` 包按 `dir.Host` 拼出来的路径直接打开。任务目录对作业可写，作业可以在里面放符号链接；经根句柄打开时，指向任务目录之外的链接跟不出去。读作业写出来的文件（`GITHUB_*` 文件、动作清单、问题匹配器文件）要先看大小再读。

## 构建

```bash
scripts/build.sh                 # = ohos：GOOS=linux GOARCH=arm64 -tags ohos → dist/ohos/ohpcd-runner
scripts/build.sh ohos --sign     # 再用 DevEco 的 binary-sign-tool 做代码签名 + 写 .permission 节 → ohpcd-runner.signed（打进 HAP 必需）
scripts/build.sh linux-amd64     # 通用 Linux：平台默认 = workspace；装了 bubblewrap 且自评通过就是 strong 工位
scripts/build.sh all             # ohos + linux-arm64 + linux-amd64
```

- Go 1.27+；`GOROOT` / `GOPATH` / `GOCACHE` 走环境变量；版本号缺省为 `0.0.4`（`VERSION=x.y.z` 可覆盖），构建提交号与构建时间另行记在二进制里（`ohpcd-runner version` 分别列出）。
- `-trimpath -ldflags "-s -w"`；产物旁有 `SHA256SUMS`、`VERSION`。
- 签名有两种模式（`scripts/sign-ohos.sh`）：缺省是自签，给可调试的开发构建用；正式包用证书签名——同时给出
  `OHPCD_SIGN_CERTFILE`（证书链 `.cer`）、`OHPCD_SIGN_KEYSTORE`（密钥库 `.p12`）、`OHPCD_SIGN_KEYALIAS`（密钥别名）三个环境变量
  （口令另经 `OHPCD_SIGN_KEYPWD`、`OHPCD_SIGN_KEYSTOREPWD`），用的是与应用包同一份签名材料；三个变量缺任何一个都报错退出，不退回自签。
  签名后脚本会读回签名结果核对模式；`scripts/sign-ohos.sh --check <ELF>` 单独查看（输出 `self-sign`、`certificate` 或 `none`）。
  用正式签名材料签出的安装包里，内嵌的 Runner 能不能在鸿蒙电脑上运行，还没有在真机上验证过。
  `.permission` 节内容在 [`scripts/ohos-perm.json`](../scripts/ohos-perm.json)：
  **只能是宿主 HAP 已申请权限的子集，超出则整个 HAP 安装失败**。
- 模块路径是 `github.com/OpenHarmonyPCDeveloper/ohpcd-runner`，`go.mod` 在仓库根目录。产物在 `dist/<目标>/`。

## 测试

```bash
go test ./...                               # 本机；需要 bubblewrap、系统调用过滤或 /bin/sh 的用例在 Windows 上跳过
```

在 Linux 上跑全量；strong 工位的用户级 scope 路径只有以非 root 身份才走得到。覆盖的主要方面：

- **协议客户端**（`pkg/protocol`）：用假控制面走真 HTTP。
- **任务生命周期**（`internal/runner`、`internal/task`）：租约丢失、401 重注册、关停、退避、续期、满载心跳；
  取消（取消请求送到执行器、宽限期到期强制停止、开始前被取消、等待人工审批时被取消）。
- **作业执行**（`internal/executor`）：`ci.job` 与 `ci.actions` 的 shell 命令行（Windows PowerShell 语义另有一组用例）、
  步骤失败 / 超时 / 中止、被取消后执行收尾步骤、结果文件预算、`uses` 步骤（内置 `actions/checkout`、复合动作、
  远端 / JS 动作、安全解包）、仓库密钥（输出打码、能写 `secrets` 的位置、`secrets` 上下文）。
- **作业日志**：两个流按到达顺序合并、虚拟步骤、上限截断、日志文件在沙箱外、上传尽力而为。
- **GitHub 任务来源**（`internal/ghsource`、`internal/ghjob`）：登记与换访问令牌、作业消息的改写、经接口取源码包与动作包、取任务与续租、
  上报步骤状态与日志、取消与租期失效时的收场；另有一条对着模拟 GitHub 的服务器、从建会话到上报结果的端到端用例。
- **隔离**（`internal/isolation`）：命名空间、无网络、cgroup 证据、中止杀组、自评定级、任务目录清理。
- **其余包**：表达式语料（`pkg/expr`）、动作元数据解析（`internal/miniyaml`）、身份文件（`internal/secrets`）、
  身份通道（`internal/identchan`）、日志遮蔽（`pkg/logx`）、网络自检（`internal/netcheck`）、系统调用过滤（`internal/seal`）。

只在 Linux 上跑得到的路径：bwrap 沙箱里起 `node` 跑 JS 动作、带符号链接的源码包解包、宿主上有 git 时把分支 / 标签引用钉到提交号、
strong 工位的用户级 scope。
