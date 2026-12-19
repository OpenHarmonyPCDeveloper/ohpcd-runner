# ohpcd-runner

[English](README.md) | [简体中文](README.zh-CN.md)

[![CI](https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner/actions/workflows/ci.yml/badge.svg)](https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner/actions/workflows/ci.yml) [![Release](https://img.shields.io/github/v/release/OpenHarmonyPCDeveloper/ohpcd-runner)](https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner/releases) [![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

OHPCD 持续集成服务的工位执行端。它经 HTTPS 连接控制面，认领任务，在工位声明的隔离级别内执行，再把结果、日志和产物交回。鸿蒙电脑是工位之一。它也可以向一个 GitHub 仓库登记成自托管 runner，不经过控制面，直接运行这个仓库的作业（实验性）。

Runner 是一个静态链接的二进制程序，用 Go 写成，只用标准库。同一份代码既可以作为 Linux 服务运行，也可以打进鸿蒙应用包，或者用在边缘设备上。

## 工作方式

- **只主动出站。** Runner 调用控制面，控制面从不连入工位，工位不需要入站端口。
- **不自证。** Runner 上报结果摘要与产物，`completed` 由控制面一侧独立的验收服务写入。
- **隔离级别来自实测。** 启动时 Runner 检查主机实际提供了什么：命名空间、cgroup 上限、出站网络限制三件齐备才登记为 `strong`，否则只登记为 `workspace`（一次性目录）或 `degraded`。配置的级别高于实测时拒绝启动。
- **凭据都是短期的。** 工位凭一次性票据登记，令牌在一条有上限的链上续期，每个任务另有一枚只对该任务有效的凭据。
- **两种任务来源。** 任务可以来自控制面，也可以来自 GitHub：向一个 GitHub 仓库登记成自托管 runner 之后，Runner 直接领取这个仓库的工作流的作业（实验性）。

整体设计见 [架构](docs/architecture.zh-CN.md)，主要决定的来龙去脉见[设计记录](docs/adr/README.md)。

## 能执行什么

| 任务类型 | 内容 |
|---|---|
| `ci.job` | 带命令、文件下载与产物的步骤 |
| `ci.actions` | GitHub Actions 作业：`uses` 步骤（内置 `actions/checkout`、复合动作、JavaScript 动作）、表达式、工作流命令、作业日志，以及取消之后仍然执行的 `always()` 步骤 |
| 外部执行器 | 宿主应用挂进来的任务处理程序 |

协议是 runner-protocol/1.3；次版本 1.4 给工位级心跳加了两个可选字段。[`protocol/PROTOCOL.md`](protocol/PROTOCOL.md) 是协议的参考文本，目前仍标为草案。[`protocol/expr-cases.json`](protocol/expr-cases.json) 是控制面与 Runner 必须得出相同结果的表达式语料。作业可以依赖什么，见[作业运行约定](docs/job-runtime.zh-CN.md)；目前还不支持的写法，见[已知限制](docs/known-limitations.zh-CN.md)。以 GitHub 为任务来源时，由同一个执行器运行这个仓库的工作流的作业。

## 构建

需要 Go 1.27 或更高，没有别的依赖。

```bash
scripts/build.sh linux-amd64     # 产物在 dist/linux-amd64/ohpcd-runner
scripts/build.sh linux-arm64
scripts/build.sh ohos --sign     # 打进鸿蒙应用包用；产物目录里多一份签名后的二进制
```

每个产物目录里有二进制、`VERSION` 文件和 `SHA256SUMS`。带 `--sign` 构建 `ohos` 目标时，目录里还有 `ohpcd-runner.signed`，即打进应用包的那份签名后的二进制。`scripts/sign-ohos.sh` 缺省自签；在环境变量里给出证书、密钥库与密钥别名时改用证书签名（见[开发指南](docs/development.zh-CN.md)）。版本号用 `VERSION=x.y.z` 设置。提交号与构建时间记在二进制里，`ohpcd-runner version` 会列出。`make build` 就是上面的第一条命令。

## 运行

控制面是独立的服务，不在本仓库里。Runner 有两种用法：接入控制面，或者向一个 GitHub 仓库登记成自托管 runner，后者不需要控制面。

**作为 Linux 上的 `strong` 工位。** 工位主机上要先备好：

- 二进制放在 `/opt/ohpcd-runner/bin/ohpcd-runner`（用 `scripts/build.sh linux-amd64` 构建），或者用 `RUNNER_BIN` 指定路径；
- `CONTROL_URL` 设为控制面的根地址。缺省值 `http://127.0.0.1:8091` 只连得上同一台主机上的控制面。

```bash
sudo CONTROL_URL=https://<控制面地址> bash deploy/strong_worker_host.sh
```

脚本会建一个专用系统用户、安装 bubblewrap、配置一个用户级 systemd 服务。把控制面签发的登记票据写到 `/var/lib/ohpcd-runner/ticket.txt`（属主是工位用户，权限 `0600`）之前，服务会不断重启；写好之后 Runner 完成登记，并删掉票据文件。

**在 Linux 上模拟鸿蒙工位。** `deploy/ohos_sim_worker_host.sh` 另外装一个 Runner，以鸿蒙电脑的身份登记（`os = harmonyos`，隔离级别 `degraded`）。作业实际运行在这台 Linux 主机上。前置条件相同。

**打进鸿蒙应用包，或由别的宿主进程拉起。** 宿主把二进制作为子进程启动，经文件交出票据。打进鸿蒙应用包时，二进制还要签名并在 `module.json5` 里声明。两种做法都写在[部署与集成](docs/deployment.zh-CN.md)里。

**作为 GitHub 仓库的自托管 runner（实验性）。** 不需要控制面。在仓库的 *Runners* 页面生成登记令牌，写进一个权限 `0600` 的文件，然后登记：

```bash
ohpcd-runner github register --repo https://github.com/<所有者>/<仓库> --name <名字> --labels <标签> --token-file /path/to/registration.token --state-dir /path/to/state
ohpcd-runner github run --state-dir /path/to/state
```

之后，`runs-on` 里写了这个标签的工作流，作业就在这台机器上运行。步骤见[部署与集成](docs/deployment.zh-CN.md)的「直接接入 GitHub」一节；与官方 runner 不一样的地方见[已知限制](docs/known-limitations.zh-CN.md)。

## 文档

| 文档 | 内容 | 语言 |
|---|---|---|
| [架构](docs/architecture.zh-CN.md) | 组成、生命周期、信任边界、并发模型 | 简体中文，[English](docs/architecture.md) |
| [路标](docs/roadmap.zh-CN.md) | 已完成的部分与接下来的计划 | 简体中文，[English](docs/roadmap.md) |
| [命令行参考](docs/cli.zh-CN.md) | 子命令、参数、环境变量、退出码、事件 | 简体中文，[English](docs/cli.md) |
| [配置参考](docs/configuration.zh-CN.md) | 全部配置项：从哪里读、缺省值、优先级 | 简体中文，[English](docs/configuration.md) |
| [作业运行约定](docs/job-runtime.zh-CN.md) | 作业得到的东西：工作目录、环境变量、工作流命令、表达式、退出处理 | 简体中文，[English](docs/job-runtime.md) |
| [部署与集成](docs/deployment.zh-CN.md) | 网络自检、宿主集成、鸿蒙应用包、Linux 工位、日常运维 | 简体中文，[English](docs/deployment.md) |
| [安全模型](docs/security.zh-CN.md) | 工位身份、日志遮蔽、系统调用过滤、Runner 进程的保护 | 简体中文，[English](docs/security.md) |
| [排障](docs/troubleshooting.zh-CN.md) | 按症状查：看哪些日志、怎么处理 | 简体中文，[English](docs/troubleshooting.md) |
| [已知限制](docs/known-limitations.zh-CN.md) | 目前做不到的，以及与 GitHub Actions 不同的地方 | 简体中文，[English](docs/known-limitations.md) |
| [开发指南](docs/development.zh-CN.md) | 代码结构、构建与测试 | 简体中文，[English](docs/development.md) |
| [协议](protocol/PROTOCOL.md) | Runner 与控制面之间的协议 | 简体中文，[English](protocol/PROTOCOL.en.md) |
| [设计记录](docs/adr/README.md) | 主要决定的来龙去脉 | 简体中文，[English](docs/adr/README.en.md) |

## 目录

| 路径 | 内容 |
|---|---|
| [`cmd/ohpcd-runner/`](cmd/ohpcd-runner/) | 入口与子命令 |
| [`internal/`](internal/) | Runner 的各个包：配置、任务生命周期、执行、隔离、凭据、身份通道、GitHub 任务来源 |
| [`pkg/`](pkg/) | 别的模块可以导入的包：表达式引擎、协议客户端、日志 |
| [`scripts/`](scripts/) | 构建与签名脚本 |
| [`protocol/`](protocol/) | 协议文本与表达式语料 |
| [`deploy/`](deploy/) | Linux 工位的主机准备与服务安装 |
| [`docs/`](docs/) | 文档与设计记录 |

## 开发

```bash
make check     # gofmt、go vet、go build、go test
```

也可以在仓库根目录直接运行 `gofmt -l .`、`go vet ./...`、`go build ./...`、`go test ./...`。

需要 bubblewrap、系统调用过滤或 `/bin/sh` 的测试只在 Linux 上运行，在 Windows 上跳过。见[开发指南](docs/development.zh-CN.md)与[贡献指南](CONTRIBUTING.zh-CN.md)。

## 仓库地址

项目在两个托管平台上发布，两边的内容相同：

- GitHub：<https://github.com/OpenHarmonyPCDeveloper/ohpcd-runner>。这是主仓库，每个版本先在这里发布。
- GitCode：<https://gitcode.com/OpenHarmonyPCDeveloper/ohpcd-runner>。这是镜像，每个版本发布之后同步。

## 安全

漏洞请私下报告，见 [SECURITY.zh-CN.md](SECURITY.zh-CN.md)。

## 许可证

Apache-2.0，见 [LICENSE](LICENSE) 与 [NOTICE](NOTICE)。商标见 [TRADEMARKS.md](TRADEMARKS.md)。
