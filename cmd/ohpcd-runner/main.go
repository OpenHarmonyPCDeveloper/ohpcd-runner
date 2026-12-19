// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

// Command ohpcd-runner：OHPCD Runner 原生二进制——只用标准库，静态交叉编译，任何应用都能带在包里集成
// （鸿蒙 HAP 照 hap bin 方案放 libs/arm64-v8a/，主进程 child_process 拉起；协议正本 protocol/PROTOCOL.md）。
//
//	ohpcd-runner version                        版本 / 协议 / 平台
//	ohpcd-runner self-check [--json]            自评：一次性目录、子进程、控制面可达性
//	ohpcd-runner status [--json]                工位状态快照（不联网）
//	ohpcd-runner register                       用一次性票据注册后退出
//	ohpcd-runner run [--once] [--events]        主循环（注册 / 续租 / 认领 / 执行）
//	ohpcd-runner netcheck [--url 地址] [--host 主机]   网络自检：根证书、TLS 握手
//	ohpcd-runner seal [--status-fd 编号] -- <命令> [参数…]
//	                                           给作业步骤装系统调用过滤后执行它（Runner 自己用，见 internal/seal）
//	ohpcd-runner tasktool report|secret|approval|llm-key|ctx
//	                                           外部执行器用：经本任务的回环接口与控制面通话
//	ohpcd-runner tasktool delegate|ask|request-approval|return <body.json|->
//	                                           任务树请求（协议 1.1）：请求体原样转给控制面，应答的 data 打到标准输出
//	ohpcd-runner github register|forget       GitHub 任务来源：直接作为 GitHub Actions 的自托管 runner 接入某个仓库
//
// 配置：命令行参数 > 环境变量 OHPCD_RUNNER_* > 平台默认值。敏感值（票据）只走文件或环境变量，不收裸参数。
// 日志走 stderr（`时间 级别 消息 {字段}`）；stdout 只留结构化输出（--json / --events / tasktool 的结果）。
//
// 身份有两种保管方式：文件模式（缺省，令牌在状态目录的 worker.json 里）与身份通道模式（--identity-fd：令牌由工位应用
// 经一条套接字保管，Runner 只把它放在内存里，不读写 worker.json）。
//
// 退出码：0 成功 · 1 任务失败，或作业结论不是 success（--once）· 2 用法错误 · 3 基础设施错误 / 没能上报 · 4 配置错误 · 5 需要注册票据
//
//	· 6 身份通道断开（手上的任务跑完并上报之后才退出）。
//
// tasktool 的 delegate / ask / request-approval / return 另有一套：0 成功 · 3 控制面拒绝了这次请求（应答的 error 原样打到标准输出）·
// 4 传输或鉴权失败（回环接口连不上、租约已不在手里、令牌无效、控制面不可达）· 2 用法错误。
// ask 与 request-approval 不管应答的 state 是什么都算成功：脚本必须自己读标准输出里的 data.state。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/identchan"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/runner"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/seal"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

const (
	exitOK              = 0
	exitTaskFail        = 1
	exitUsage           = 2
	exitInfra           = 3
	exitConfig          = 4
	exitNeedTicket      = 5
	exitIdentityChannel = 6
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == seal.InnerArg {
		// `ohpcd-runner seal` 重新以自身为程序启动之后走这里：装上过滤再执行目标命令（见 internal/seal）。
		// 没有 `seal` 递过来的状态管道就什么都执行不了——写不出「已装好」便直接以非零退出
		return seal.Inner(args[1:])
	}
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "version", "-v", "--version":
		return cmdVersion(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stderr)
		return exitOK
	case "self-check":
		return cmdSelfCheck(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "register":
		return cmdRegister(args[1:], stdout, stderr)
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "tasktool":
		return cmdTaskTool(args[1:], stdout, stderr)
	case "seal":
		return seal.Command(args[1:], stderr)
	case "netcheck":
		return cmdNetcheck(args[1:], stdout, stderr)
	case "github":
		return cmdGithub(args[1:], stdout, stderr)
	}
	fmt.Fprintf(stderr, "未知子命令：%s\n\n", args[0])
	usage(stderr)
	return exitUsage
}

func usage(w io.Writer) {
	fmt.Fprint(w, `ohpcd-runner — OHPCD Runner 原生二进制（`+protocol.Version13+`；只增加不修改，只讲 1.0 的 Runner 照常工作）

用法：ohpcd-runner <子命令> [参数]

  version                              版本 / 协议 / 平台
  self-check [--json]                  自评：一次性目录、子进程、控制面可达性
  status [--json]                      工位状态快照（不联网）
  register                             用一次性票据注册后退出
  run [--once] [--events]              主循环：注册 / 续租 / 认领 / 执行
  netcheck [--url 地址] [--host 主机]   网络自检：根证书数量与来源、TLS 握手（只握手，不发请求）
  seal [--status-fd 编号] -- <命令> [参数…]
                                       装上作业进程的系统调用过滤再执行命令；Runner 启动作业步骤时自己用，
                                       平时不需要手工调用
  tasktool report|secret|approval|llm-key|ctx
                                       外部执行器用：经本任务的回环接口与控制面通话
  tasktool delegate|ask|request-approval|return <body.json|->
                                       任务树请求（协议 1.1）：请求体原样转给控制面，应答的 data 以 JSON 打到标准输出

通用参数（环境变量 OHPCD_RUNNER_<大写名> 等价；命令行优先）：
  --url http(s)://host[:port]          控制面根地址（run/register 必填）        OHPCD_RUNNER_URL
                                       控制面不在本机（主机不是 127.0.0.0/8、::1、localhost）时必须用 https；
                                       本机上的 http 照旧可以
  --allow-insecure-http                明确放行「不在本机的控制面用明文 http」   OHPCD_RUNNER_ALLOW_INSECURE_HTTP=1
                                       （只写 1 才算放行；启动时打一条警告）
  --ticket-file 路径                   一次性票据文件（注册成功即删）             OHPCD_RUNNER_TICKET_FILE
  --state-dir 路径                     身份文件 / 主机 id（0600）               OHPCD_RUNNER_STATE_DIR
  --work-root 路径                     每个任务一个一次性目录                   OHPCD_RUNNER_WORK_ROOT
  --hostname 名字                      登记用主机名（缺省 <前缀>-<稳定 id>）     OHPCD_RUNNER_HOSTNAME
  --os 名字                            登记时报给控制面的操作系统（run / register / status；缺省按平台：linux 或
                                       harmonyos；只在命令行上给，没有对应的环境变量）
  --isolation auto|strong|workspace|degraded  如实登记的隔离级别（只能往低报）          OHPCD_RUNNER_ISOLATION
                                       Linux 上装了 bubblewrap 且命名空间探针通过就是 strong 工位：
                                       每任务一个用户级 scope + 无网络（工位用户要 loginctl enable-linger）
  --memory-max 2G / --cpu-quota 200% / --tasks-max 512
                                       每个任务的资源上限（systemd 属性写法）        OHPCD_RUNNER_MEMORY_MAX / CPU_QUOTA / TASKS_MAX
  --task-types a,b                     登记的任务类型（缺省 = 全部可用类型）     OHPCD_RUNNER_TASK_TYPES
  --capabilities a,b                   能力标签                                 OHPCD_RUNNER_CAPABILITIES
  --source-hosts a,b                   直连取源码时另外允许访问的主机（主机名[:端口]，给自建的托管平台用）
                                       （缺省名单 github.com、codeload.github.com、atomgit.com、gitcode.com 只能追加，去不掉）
                                                                               OHPCD_RUNNER_SOURCE_HOSTS
  --identity-fd [编号]                 身份通道模式：工位令牌由工位应用经这条套接字保管（缺省编号 3）
                                       （不带它 = 文件模式，令牌在状态目录的 worker.json 里）OHPCD_RUNNER_IDENTITY_FD
  --max-concurrent N                   并发槽位（1..64）                        OHPCD_RUNNER_MAX_CONCURRENT
  --executor 类型=命令行               外部执行器（可重复；见下）               OHPCD_RUNNER_EXECUTOR
  --base-path 路径                     任务子进程的 PATH（宿主把自己的工具链带上）OHPCD_RUNNER_PATH
  --task-home 路径                    任务子进程的 HOME（缺省：一次性目录里的 .home） OHPCD_RUNNER_TASK_HOME
  --poll-ms 毫秒 / --step-timeout 时长 / --external-timeout 时长 / --artifact-max-bytes 字节 / --job-log-max-bytes 字节
                                       （第一个：控制面不支持认领长轮询时两次认领的间隔，缺省 2000）
                                       （最后一个：ci.actions 作业日志文件的大小上限，64KiB..64MiB）OHPCD_RUNNER_JOB_LOG_MAX_BYTES
  --claim-wait-ms 毫秒                 认领长轮询：没有任务时让控制面最多等这么久再回，缺省 10000；0 = 关闭
                                                                               OHPCD_RUNNER_CLAIM_WAIT_MS
  --task-heartbeat-seconds 秒          任务运行期间带任务的心跳间隔上限（协议 1.1）：取消请求靠它带回，缺省 10，最短 1
                                                                               OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS
  --ca-bundle 路径                     根证书 PEM（宿主没有可读系统根证书时）    OHPCD_RUNNER_CA_BUNDLE
  --log-level debug|info|warn|error    日志级别                                 OHPCD_RUNNER_LOG_LEVEL

run 专用：--once（领一个任务跑完就退出）--events（状态变化逐行 JSON 打到 stdout）
          --log-file 路径（日志改写文件，0600；按大小轮转：单个文件缺省 5 MiB，保留 3 个旧文件）
          --log-max-bytes 字节 / --log-keep 个数（轮转的上限与保留个数）  OHPCD_RUNNER_LOG_MAX_BYTES / LOG_KEEP
          --drain 时长（关停时等在跑任务，缺省 30s）

作业进程的系统调用过滤（OHPCD_RUNNER_NO_SEAL=1 关闭；只认 1）：
          工作目录后端启动的每个作业步骤都先经 ohpcd-runner seal 装上过滤（禁止 ptrace、process_vm_readv、
          process_vm_writev、pidfd_getfd，读到别的进程的内存或拿走它的描述符一律 EPERM）。只在 Linux 的 arm64 与
          x86_64 上有效；装不上时这一步照原方式（不过滤）重新启动，并在 runner.log、这一步的作业日志、
          标准输出（seal_unavailable 事件）各留一条提醒。外部执行器的处理程序不经过它。
          代价：每一步多启动一次 ohpcd-runner 自己（多几毫秒），调试器一类的工具（要用 ptrace）在作业步骤里用不了。

Runner 自身的保护（OHPCD_RUNNER_DUMPABLE=1 关闭；只认 1）：
          run 子命令启动时把 Runner 进程设成不可转储：同一个用户的其他进程（包括作业进程）打不开它的 /proc/<进程号>/mem，
          也经 /proc 再次打开不了它的文件描述符。代价：Runner 自己不再产生核心转储文件，调试器附加不到它上面。
          作业步骤不受影响（它们照常是可转储的）。

外部执行器约定（--executor 类型=命令行）：
  启动  /bin/sh -c <命令行>，cwd = 一次性任务目录，环境 OHPCD_TASK_ID / OHPCD_TASK_TYPE / OHPCD_TASK_DIR /
        OHPCD_TASK_API / OHPCD_TASK_TOKEN，标准输入是任务描述 JSON（不含任何令牌）；
        任务是续做的时候（协议 1.1）另有 OHPCD_RESUME_FILE（resume.json 在任务目录里的路径）与 OHPCD_RESUME_KIND
  回调  ohpcd-runner tasktool report <progress.json>｜secret <标签>｜approval <动作> [目标] --reason 理由｜llm-key｜ctx
        任务树请求（协议 1.1）｜delegate <body.json|->｜ask <body.json|->｜request-approval <body.json|->｜return <body.json|->
  交卷  标准输出最后一段 JSON：{"result": {...}, "tests": {...}|null, "artifact_path": "相对路径", "cost": {...}}
  退出  0 成功 · 3 基础设施失败（不计次）· 其它 = 任务失败（信息取 stderr 尾部）

ci.job 的步骤（协议 1.1）：认领应答带 task.protocol.task_api 的任务，每一步的环境里有 OHPCD_TASK_API / OHPCD_TASK_TOKEN
        （受限令牌：只能 ctx / report 与 task_api 里列出的种类，换不到明文）；其它任务没有这两个变量。
        续做的任务每一步另有 OHPCD_RESUME_FILE / OHPCD_RESUME_KIND。
        步骤经回环任务接口调任务树请求：POST $OHPCD_TASK_API/<种类>，头 Authorization: Bearer $OHPCD_TASK_TOKEN，
        请求体原样发出、应答的 data 原样带回；task_api 没有列出的种类回 403 forbidden。
        向人提问、交还工位成功之后工位已经交还：当前这一步跑完后面的步骤不再执行，结果不再上报。

tasktool delegate / ask / request-approval / return 的退出码：0 成功（应答的 data 在标准输出）· 3 控制面拒绝了这次请求
        （应答的 error 对象原样在标准输出，脚本可以据此分支）· 4 传输或鉴权失败（与被拒绝区分开）· 2 用法错误
        ask 与 request-approval 不管应答的 state 是什么都算成功（退出 0）：脚本必须自己读标准输出里的 data.state——
        ask 只要成功，任务就已经交还控制面，后面的步骤不会再执行，脚本应当立即结束（不论 data.state 是什么）；
        request-approval 只有 data.state 为 not_required 表示不需要批准、可以继续，其余取值（包括不认识或缺失的 state）
        都表示任务已经交还控制面，脚本应当立即结束。
        注意：外部执行器的处理程序若把 tasktool 的退出码原样当作自己的退出码，3 会被当成「基础设施失败」——
        被拒绝是任务自己的事，处理程序应当读标准输出里的 error 再决定怎么退出。

GitHub 任务来源（不经过控制面：Runner 直接作为 GitHub Actions 的自托管 runner 接入某个仓库；--state-dir、
--ca-bundle、--log-level 的缺省值与上面的通用参数相同）：
  github register --repo 地址 --name 名字 --token-file 令牌文件 [--labels a,b] [--os-label 标签] [--arch-label 标签]
                                       登记令牌由仓库管理员在仓库的 Actions 设置里生成，一小时后失效，登记成功即删；
                                       登记结果与长期私钥保存在状态目录的 github.json（0600）
  github run [--state-dir 目录] [--work-root 目录] [--isolation 级别] [--cancel-grace 时长] [--events] [--log-file 路径] [其它参数]
                                       按状态目录里的登记从 GitHub 取任务并执行，直到收到 SIGINT / SIGTERM：作业在隔离后端里
                                       运行（没有指定 --isolation 时用工作目录后端：作业步骤要联网），步骤状态、日志与结果
                                       报给 GitHub；--base-path、--task-home、三项资源上限、--job-log-max-bytes、--ca-bundle、
                                       --log-level 与上面的通用参数含义相同；--events、--log-file（及轮转的两个参数）同 run；
                                       --cancel-grace 是 GitHub 取消作业之后收尾步骤最长还能跑的时间，缺省 1 分钟
  github forget [--json]               删除本机保存的 GitHub 登记（不通知 GitHub；要彻底移除，还要在仓库的 Actions
                                       设置里删除这个 runner）
        github register 的退出码：0 成功 · 2 用法错误 · 3 GitHub 那边没有登记成功 · 4 输入或本地环境不对
        github run 的退出码：0 已停止 · 3 GitHub 那边不能再取任务（登记被删除、版本被拒），或本地出错
                                 · 4 输入或本地环境不对（没有登记、参数不对）

退出码：0 成功 · 1 任务失败，或作业结论不是 success（--once）· 2 用法错误 · 3 基础设施错误 / 没能上报 · 4 配置错误 · 5 需要注册票据
        · 6 身份通道断开（--identity-fd 模式；不再认领新任务，手上的任务跑完并上报之后才退出）
netcheck 的退出码：0 全部通过 · 非 0 有没通过的项目（每项一行「键=值」，见 README）
`)
}

/* ───────── 参数 ───────── */

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, "; ") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type cli struct {
	fs      *flag.FlagSet
	cfg     *config.Config
	exec    multiFlag
	logFile string
	events  bool
	once    bool
	drain   time.Duration
	json    bool
	// taskHeartbeatSec 是 --task-heartbeat-seconds 的原样取值（秒），解析完换算进 cfg.TaskHeartbeat
	taskHeartbeatSec int
}

// newCLI：flag 的缺省值直接取环境变量解析后的配置，所以解析完 cfg 就是最终配置。
func newCLI(name string, args []string) (*cli, error) {
	c := &cli{fs: flag.NewFlagSet(name, flag.ContinueOnError), cfg: config.FromEnv()}
	c.fs.SetOutput(io.Discard)
	f, k := c.fs, c.cfg
	f.StringVar(&k.BaseURL, "url", k.BaseURL, "控制面根地址")
	f.BoolVar(&k.AllowInsecureHTTP, "allow-insecure-http", k.AllowInsecureHTTP, "控制面不在本机时也允许明文 http（缺省必须 https）")
	f.StringVar(&k.TicketFile, "ticket-file", k.TicketFile, "一次性票据文件")
	f.StringVar(&k.StateDir, "state-dir", k.StateDir, "状态目录")
	f.StringVar(&k.WorkRoot, "work-root", k.WorkRoot, "任务目录根")
	f.StringVar(&k.Hostname, "hostname", k.Hostname, "主机名")
	f.StringVar(&k.Isolation, "isolation", k.Isolation, "隔离级别")
	f.Var(&c.exec, "executor", "外部执行器 类型=命令行（可重复）")
	f.StringVar(&k.CABundlePath, "ca-bundle", k.CABundlePath, "根证书 PEM")
	f.StringVar(&k.LogLevel, "log-level", k.LogLevel, "日志级别")
	f.StringVar(&k.BasePath, "base-path", k.BasePath, "任务子进程 PATH")
	f.StringVar(&k.TaskHome, "task-home", k.TaskHome, "任务子进程 HOME（缺省：一次性目录）")
	f.StringVar(&k.Limits.MemoryMax, "memory-max", k.Limits.MemoryMax, "每个任务的内存上限（如 2G）")
	f.StringVar(&k.Limits.CPUQuota, "cpu-quota", k.Limits.CPUQuota, "每个任务的 CPU 上限（如 200%）")
	f.IntVar(&k.Limits.TasksMax, "tasks-max", k.Limits.TasksMax, "每个任务的进程数上限")
	f.StringVar(&c.logFile, "log-file", "", "日志文件（缺省 stderr；按大小轮转）")
	f.Int64Var(&k.LogMaxBytes, "log-max-bytes", k.LogMaxBytes, "日志文件单个的上限（到了就轮转）")
	f.IntVar(&k.LogKeep, "log-keep", k.LogKeep, "日志轮转保留的旧文件个数")
	f.BoolVar(&c.json, "json", false, "结构化输出")
	f.DurationVar(&k.StepTimeout, "step-timeout", k.StepTimeout, "ci.job 单步上限")
	f.DurationVar(&k.ExternalTimeout, "external-timeout", k.ExternalTimeout, "外部执行器整体上限")
	switch name {
	case "run", "register", "status":
		f.StringVar(&k.OS, "os", k.OS, "操作系统标签")
		// --identity-fd 可以不带取值（编号缺省 3）：先把这种写法补成 --identity-fd=3
		args = expandIdentityFD(args)
		f.StringVar(&k.IdentityFD, "identity-fd", k.IdentityFD, "身份通道的描述符编号（不带取值 = 3；不带这个参数 = 文件模式）")
		f.Func("task-types", "登记的任务类型（逗号分隔）", func(v string) error {
			k.TaskTypes = config.ParseList(v, nil)
			return nil
		})
		f.Func("capabilities", "能力标签（逗号分隔）", func(v string) error {
			k.Capabilities = config.ParseList(v, config.DefaultCapabilities)
			return nil
		})
		// 并发槽位是登记参数（进登记指纹）：三个子命令都认，注册时写多少、跑的时候就用多少
		f.IntVar(&k.MaxConcurrent, "max-concurrent", k.MaxConcurrent, "并发槽位")
	}
	if name == "run" {
		// 直连取源码的允许名单只能追加（PROTOCOL §3.23）：缺省的那几项在任务层里，这里写的是另外允许的主机
		f.Func("source-hosts", "直连取源码时另外允许访问的主机（逗号分隔；主机名，可以带端口，不收 IP 地址）", func(v string) error {
			k.SourceHosts = config.ParseList(v, nil)
			return nil
		})
		f.BoolVar(&c.once, "once", false, "领一个任务跑完就退出")
		f.BoolVar(&c.events, "events", false, "状态变化逐行 JSON 打到 stdout")
		f.DurationVar(&c.drain, "drain", 0, "关停时等在跑任务的上限")
		f.Var(pollMS{k}, "poll-ms", "认领轮询间隔（毫秒；控制面不支持认领长轮询时起作用）")
		f.Var(claimWaitMS{k}, "claim-wait-ms", "认领长轮询的等待时长（毫秒）；0 = 关闭")
		// 缺省 0：没有给 --task-heartbeat-seconds 时保留环境变量或缺省值换算出来的节拍
		f.IntVar(&c.taskHeartbeatSec, "task-heartbeat-seconds", 0, "任务运行期间带任务的心跳间隔上限（秒），缺省 10")
		f.Int64Var(&k.ArtifactMaxBytes, "artifact-max-bytes", k.ArtifactMaxBytes, "产物大小上限")
		f.Int64Var(&k.JobLogMaxBytes, "job-log-max-bytes", k.JobLogMaxBytes, "ci.actions 作业日志文件的大小上限（含 JSON 包装与 base64，与控制面 OHPCD_CONTROL_JOB_LOG_MAX_BYTES 保持相等）")
	}
	if err := c.fs.Parse(args); err != nil {
		return nil, err
	}
	if c.taskHeartbeatSec != 0 {
		c.cfg.TaskHeartbeat = time.Duration(c.taskHeartbeatSec) * time.Second
	}
	if c.fs.NArg() > 0 {
		return nil, fmt.Errorf("多余的参数：%s", strings.Join(c.fs.Args(), " "))
	}
	return c, nil
}

type pollMS struct{ k *config.Config }

// expandIdentityFD 把不带取值的 `--identity-fd` 补成 `--identity-fd=3`（编号缺省 3）。后面紧跟一个非负整数时，
// 那个数就是它的取值，原样保留；其它写法（后面是别的参数，或者它已经是最后一项）都按缺省编号 3 算。
func expandIdentityFD(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--identity-fd" {
			if i+1 < len(args) {
				if _, err := strconv.Atoi(args[i+1]); err == nil {
					out = append(out, args[i], args[i+1])
					i++
					continue
				}
			}
			out = append(out, args[i]+"=3")
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func (p pollMS) String() string { return fmt.Sprint(p.k.PollInterval / time.Millisecond) }
func (p pollMS) Set(v string) error {
	ms, err := time.ParseDuration(v + "ms")
	if err != nil {
		return err
	}
	p.k.PollInterval = ms
	return nil
}

type claimWaitMS struct{ k *config.Config }

func (p claimWaitMS) String() string { return fmt.Sprint(p.k.ClaimWait / time.Millisecond) }
func (p claimWaitMS) Set(v string) error {
	ms, err := time.ParseDuration(v + "ms")
	if err != nil {
		return err
	}
	p.k.ClaimWait = ms
	return nil
}

/* ───────── 组装 ───────── */

// stack 是配置落地后的一整套组件。
type stack struct {
	r       *runner.Runner
	cfg     *config.Config
	backend isolation.Backend
	client  *protocol.Client
	// channel 非空 = 身份通道模式
	channel *identchan.Store
	// cleanup 在进程退出前调用：把排队中的日志 / 事件写完
	cleanup func()
}

// assemble 把配置变成可运行的 Runner。needsURL=false 时控制面地址可空（status / self-check）。
func (c *cli) assemble(needsURL bool) (*stack, error) {
	k := c.cfg
	if err := k.Validate(needsURL); err != nil {
		return nil, err
	}
	for _, item := range c.exec {
		ex, err := config.ParseExecutor(item)
		if err != nil {
			return nil, err
		}
		k.Executors[ex.Type] = ex.Command
	}
	var w io.Writer = os.Stderr
	var rot *logx.RotatingWriter
	if c.logFile != "" {
		// 日志文件按大小轮转：单个文件写到上限就换新的，只保留最近几个旧文件（写入由轮转写入器串行化）
		rw, err := logx.NewRotatingWriter(c.logFile, k.LogMaxBytes, k.LogKeep)
		if err != nil {
			return nil, fmt.Errorf("%w：日志文件打不开：%v", config.ErrConfig, err)
		}
		rot, w = rw, rw
	}
	dw := logx.NewDropWriter(w, 1024)
	closers := []*logx.DropWriter{dw}
	level, _ := logx.ParseLevel(k.LogLevel)
	log := logx.New(dw, level, nil)
	warnInsecureHTTP(log, k)
	logRootCerts(log, k.CABundlePath)

	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("%w：找不到自己的可执行文件：%v", config.ErrConfig, err)
	}
	// 工作目录后端启动的每个作业步骤经 ohpcd-runner seal 装系统调用过滤（OHPCD_RUNNER_NO_SEAL=1 关闭）
	backend, assessment, err := isolation.Select(isolation.SelectOptions{
		WorkRoot: k.WorkRoot, BasePath: k.BasePath, Isolation: k.Isolation, PlatformLevel: config.DefaultIsolation, Limits: k.Limits,
		SealProgram: self, NoSeal: k.NoSeal,
	})
	if err != nil {
		return nil, err
	}
	for _, note := range assessment.Notes {
		log.Warn("隔离后端自评", "note", note)
	}
	log.Info("隔离后端已选定", "backend", backend.Kind(), "level", backend.Level(), "max_level", backend.MaxLevel())
	backend.SetTaskHome(k.TaskHome)
	// 只有工作目录后端在任务结束时清理残留进程（两层，见 isolation 的说明），也只有它需要 Runner 当子收割者，
	// 只有主循环用得着。bwrap 后端有自己的内核边界、不做这一步：那边留下的孤儿照旧由 init 收养，与 Runner 不是子收割者时一样
	// （Runner 一旦成了子收割者，收养到名下的进程退出了就得有人收尸，而 bwrap 后端没有这一步）。
	// stale：启动清扫删了却仍然在的项（PROTOCOL §3.25），下面 run 子命令清扫时记下，交给 Runner。
	var stale []isolation.SweepLeft
	if c.fs.Name() == "run" {
		if _, ok := backend.(*isolation.WorkspaceBackend); ok && runtime.GOOS == "linux" {
			if err := isolation.BecomeSubreaper(); err != nil {
				log.Warn("无法把 Runner 设成子收割者：任务结束时只能按工作目录清理残留进程", "error", err.Error())
			}
		}
		// 上一次运行没有做完的任务（Runner 在任务进行中被结束时留下的任务目录、辅助目录和作业进程）启动时清一遍
		// （见 isolation 的 reaper.go）。两个后端都清：重试的任务不会带着上一次留下的旧内容开始。
		// 删了却仍然在的项交给 Runner：清掉之前工位处于「清理未完成」，不接新任务。
		if sw, ok := backend.(interface{ SweepStale() isolation.SweepResult }); ok && runtime.GOOS == "linux" {
			sr := sw.SweepStale()
			stale = sr.Failed
			if sr.Directories > 0 || sr.Processes > 0 {
				log.Info("已清理上一次运行留下的任务", "directories", sr.Directories, "processes", sr.Processes)
			}
			if len(sr.Failed) > 0 {
				log.Warn("上一次运行留下的任务目录有没能删掉的：清掉之前工位不接新任务，之后会隔一段时间再清一次", "entries", len(sr.Failed))
			}
			if sr.Skipped > 0 {
				log.Warn("工作目录里有以 task- 开头、看不出是本 Runner 建的项，没有清理：确认不是本 Runner 的东西之后可以手动删除",
					"work_root", k.WorkRoot, "entries", sr.Skipped)
			}
		}
		// Runner 自己的进程设成不可转储（OHPCD_RUNNER_DUMPABLE=1 保持可转储）：同一个用户的其他进程——包括作业进程——
		// 因此打不开 Runner 的 /proc/<进程号>/mem、经 /proc 再次打开不了它的文件描述符，ptrace 一类的调用也被拒。
		// 作业进程上的系统调用过滤（上面）管不到「不经过这些调用、直接打开 /proc/<进程号>/mem」这一条路，由这一道补上。
		// bwrap 后端一并设置：它不碍事，而且那边 Runner 与工位应用、别的工具也是同一个用户。
		if runtime.GOOS == "linux" && !k.Dumpable {
			if err := seal.Hide(); err != nil {
				log.Warn("无法把 Runner 设成不可转储：同一个用户的其他进程（包括作业进程）可能读到 Runner 的内存", "error", err.Error())
			}
		}
	}
	ca, err := readCA(k.CABundlePath)
	if err != nil {
		return nil, err
	}
	// status / self-check 允许不给控制面地址（不联网）：客户端用占位地址，免得被地址校验拦下
	base := k.BaseURL
	if base == "" {
		base = "http://127.0.0.1:9"
	}
	client, err := protocol.New(base, protocol.Options{CABundle: ca})
	if err != nil {
		return nil, fmt.Errorf("%w：%v", config.ErrConfig, err)
	}
	actions := executor.NewCIActions()
	actions.SetJobLogMaxBytes(k.JobLogMaxBytes)
	execs := map[string]executor.Executor{
		config.CIJob:     &executor.CIJob{StepTimeout: k.StepTimeout, ArtifactMaxBytes: k.ArtifactMaxBytes},
		config.CIActions: actions,
	}
	for typ, cmd := range k.Executors {
		execs[typ] = executor.NewExternal(typ, cmd, k.ExternalTimeout)
	}
	// 身份：文件模式（缺省，令牌在状态目录的 worker.json 里）或身份通道模式（--identity-fd：令牌由工位应用保管）。
	// 通道模式下不构造文件存储，状态目录里的 worker.json 从头到尾不读不写；主机 id 照旧可以落在状态目录里
	var store secrets.Store = &secrets.FileStore{Path: filepath.Join(k.StateDir, "worker.json")}
	ticket := func() (string, error) {
		if k.TicketFile != "" {
			b, err := readTicketFile(k.TicketFile)
			if err != nil {
				if os.IsNotExist(err) {
					return "", nil // 配了文件但还没放票据 = 没有票据
				}
				return "", err
			}
			return strings.TrimSpace(string(b)), nil
		}
		return strings.TrimSpace(k.TicketEnv), nil
	}
	var channel *identchan.Store
	if k.IdentityFD != "" {
		// 编号在 Validate 里已经核对过是不小于 3 的整数
		fd, _ := strconv.Atoi(k.IdentityFD)
		ch, err := identchan.FromFD(fd)
		if err != nil {
			return nil, fmt.Errorf("%w：%v", config.ErrConfig, err)
		}
		channel, store, ticket = ch, ch, ch.Ticket
		log.Info("身份通道模式：工位令牌由工位应用经通道保管，不读写状态目录里的身份文件", "fd", fd)
	}
	opt := runner.Options{
		Cfg: k, Store: store, Backend: backend,
		Client: client, Executors: execs, Log: log, Drain: c.drain, Ticket: ticket,
		AfterRegister: removeTicketAfterRegister(k, log),
		Stale:         stale, // 启动清扫没删掉的项（只有 run 子命令清扫，见上）
	}
	// 状态输出（--events）走 stdout 的排队写入器。个别事件不带 --events 也要让宿主看到（Event.Always），
	// 例如某个作业步骤没能装上系统调用过滤、清理未完成（进入、挪到一边、退出）——宿主要能据此在界面上提示。
	edw := logx.NewDropWriter(os.Stdout, 256)
	closers = append(closers, edw)
	opt.OnEvent = func(e runner.Event) {
		if !c.events && !e.Always {
			return
		}
		b, _ := json.Marshal(e)
		_, _ = edw.Write(append(b, '\n'))
	}
	r, err := runner.New(opt)
	if err != nil {
		return nil, err
	}
	return &stack{r: r, cfg: k, backend: backend, client: client, channel: channel, cleanup: func() {
		for _, x := range closers {
			x.Close()
		}
		if rot != nil {
			_ = rot.Close()
		}
	}}, nil
}

// removeTicketAfterRegister 返回登记成功之后要做的事：票据是一次性的，注册成功就把它从盘上拿掉。
// 删不掉只记一条，不影响工位运行；另外在状态目录里留一个记号，`status` 据此报「票据文件未能删除」（见 ticketNotRemoved）。
// 身份通道模式下票据经通道向工位应用要，Runner 没有使用任何票据文件：这时不去动盘上的票据文件（哪怕同时配了 --ticket-file）。
func removeTicketAfterRegister(k *config.Config, log *logx.Logger) func() {
	return func() {
		if k.TicketFile == "" || k.IdentityFD != "" {
			return
		}
		err := os.Remove(k.TicketFile)
		if err == nil || os.IsNotExist(err) {
			// 票据不在盘上了：之前留下的「未能删除」记号一并去掉
			_ = os.Remove(filepath.Join(k.StateDir, ticketNotRemovedFile))
			return
		}
		log.Warn("票据文件删除失败", "path", k.TicketFile, "error", err.Error())
		if werr := noteTicketNotRemoved(k.StateDir, k.TicketFile, err.Error()); werr != nil {
			log.Warn("「票据文件未能删除」的记号写不进状态目录", "error", werr.Error())
		}
	}
}

// ticketFileMax 是登记票据文件的上限。票据只有几十个字节，更大的文件不是控制面签发的票据。
const ticketFileMax = 4 << 10

// readTicketFile 读登记票据文件（--ticket-file）。文件不存在时返回读状态时的错误（调用方按「还没有票据」处理）。
// 只接受普通文件——不跟随符号链接，别的东西（目录、设备、管道、指向别处的链接）一律不读；不超过 ticketFileMax 字节；
// 类 Unix 上权限里不能有组与其他用户的位（票据用一次就作废，但别的用户先读到它，就能抢在前面登记成这个工位）。
// 不合规时返回的错误里只有路径与原因，不含文件内容。
func readTicketFile(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	switch {
	case !st.Mode().IsRegular():
		return nil, fmt.Errorf("登记票据文件不是普通文件：%s", path)
	case st.Size() > ticketFileMax:
		return nil, fmt.Errorf("登记票据文件太大（%d 字节，上限 %d 字节）：%s", st.Size(), ticketFileMax, path)
	case runtime.GOOS != "windows" && st.Mode().Perm()&0o177 != 0:
		return nil, fmt.Errorf("登记票据文件的权限太宽（%04o；只让本用户读写，例如 chmod 600）：%s", st.Mode().Perm(), path)
	}
	return os.ReadFile(path)
}

/* ───────── 票据文件未能删除的记号 ───────── */

// ticketNotRemovedFile 是「登记成功之后票据文件没能删掉」的记号文件（状态目录里）。`ohpcd-runner status` 是另一个进程，
// 运行中的 Runner 删票据失败这件事只能落在盘上让它看到。里面只有票据文件的路径、出错的原因与时间，不含票据本身。
const ticketNotRemovedFile = "ticket-not-removed.json"

type ticketNote struct {
	Path  string `json:"path"`
	Error string `json:"error"`
	At    string `json:"at"`
}

func noteTicketNotRemoved(stateDir, ticketPath, errMsg string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(ticketNote{Path: ticketPath, Error: logx.Clip(errMsg, 300), At: time.Now().UTC().Format(time.RFC3339)})
	return os.WriteFile(filepath.Join(stateDir, ticketNotRemovedFile), b, 0o600)
}

// ticketNotRemoved：登记时用过的票据文件是否还留在盘上。记号在、票据文件也还在 = 没能删除（返回它的路径）；
// 票据文件已经不在了（宿主或用户手工清掉了）就不算，顺手把记号也去掉。
func ticketNotRemoved(stateDir string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(stateDir, ticketNotRemovedFile))
	if err != nil {
		return "", false
	}
	var n ticketNote
	if err := json.Unmarshal(b, &n); err != nil || n.Path == "" {
		return "", false
	}
	if _, err := os.Stat(n.Path); os.IsNotExist(err) {
		_ = os.Remove(filepath.Join(stateDir, ticketNotRemovedFile))
		return "", false
	}
	return n.Path, true
}

// warnInsecureHTTP：控制面不在本机、用的却是明文 http（配置里由 --allow-insecure-http 或环境变量放行了）——
// 每次启动提醒一次：这条连接上的注册票据、工位令牌与任务内容都没有加密。
func warnInsecureHTTP(log *logx.Logger, k *config.Config) {
	if k.InsecureHTTP {
		log.Warn("控制面不在本机，却用着明文 http：注册票据、工位令牌与任务内容在网络上不加密",
			"reason", "由 --allow-insecure-http 或 "+config.EnvPrefix+"ALLOW_INSECURE_HTTP=1 放行")
	}
}

func readCA(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w：根证书读取失败：%v", config.ErrConfig, err)
	}
	return b, nil
}

func exitFor(err error) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, runner.ErrTaskFailed):
		return exitTaskFail
	case errors.Is(err, runner.ErrNeedTicket):
		return exitNeedTicket
	case errors.Is(err, config.ErrConfig):
		return exitConfig
	case errors.Is(err, runner.ErrIdentityChannel), errors.Is(err, identchan.ErrClosed):
		// 身份通道断开：手上的任务已跑完并上报，工位应用重新启动 Runner 即可
		return exitIdentityChannel
	}
	return exitInfra
}

/* ───────── 子命令 ───────── */

func cmdVersion(args []string, stdout, stderr io.Writer) int {
	c, err := newCLI("version", args)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitUsage
	}
	if c.json {
		_ = json.NewEncoder(stdout).Encode(map[string]any{
			"version": version.Version, "commit": version.Commit, "date": version.Date,
			"protocol": protocol.Version13, "os": runtime.GOOS, "arch": runtime.GOARCH,
			"default_isolation": config.DefaultIsolation, "default_capabilities": config.DefaultCapabilities,
		})
		return exitOK
	}
	fmt.Fprintln(stdout, version.String())
	fmt.Fprintln(stdout, "协议", protocol.Version13, "· 平台默认隔离", config.DefaultIsolation, "· 能力", strings.Join(config.DefaultCapabilities, ","))
	return exitOK
}

// statusOut 是 `status --json` 的输出：runner.Status 的全部字段，另加「票据文件未能删除」的标记。
// ticket_file_not_removed 为 true 表示：登记成功之后票据文件没能从盘上删掉，它还留在那里——宿主应提示用户手工清除。
type statusOut struct {
	runner.Status
	TicketFileNotRemoved bool   `json:"ticket_file_not_removed"`
	TicketFile           string `json:"ticket_file,omitempty"` // 没能删除的票据文件的路径（只在上面为 true 时有）
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	c, err := newCLI("status", args)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitUsage
	}
	st, err := c.assemble(false)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitFor(err)
	}
	defer st.cleanup()
	s := st.r.Status()
	out := statusOut{Status: s}
	out.TicketFile, out.TicketFileNotRemoved = ticketNotRemoved(c.cfg.StateDir)
	if c.json {
		_ = json.NewEncoder(stdout).Encode(out)
		return exitOK
	}
	fmt.Fprintf(stdout, "ohpcd-runner %s（协议 %s）\n", version.Version, protocol.Version13)
	fmt.Fprintf(stdout, "控制面   %s\n", orDash(s.ControlURL))
	fmt.Fprintf(stdout, "主机名   %s（%s）\n", s.Hostname, orDash(s.OS))
	fmt.Fprintf(stdout, "隔离     %s 后端，登记 %s\n", s.Backend, s.IsolationLevel)
	fmt.Fprintf(stdout, "任务类型 %s\n", strings.Join(s.TaskTypes, ","))
	fmt.Fprintf(stdout, "并发     %d\n", s.MaxConcurrent)
	if s.Registered {
		fmt.Fprintf(stdout, "工位     %s（租户 %s），令牌到期 %s（剩余 %s）\n", s.WorkerID, s.TenantID, s.ExpiresAt, orDash(s.TokenTTL))
	} else {
		fmt.Fprintf(stdout, "工位     未注册——%s\n", s.Reason)
	}
	fmt.Fprintf(stdout, "在跑     %d 个\n", len(s.Running))
	fmt.Fprintf(stdout, "状态目录 %s\n", s.StateDir)
	if out.TicketFileNotRemoved {
		fmt.Fprintf(stdout, "票据     文件未能删除，请手动清除：%s\n", out.TicketFile)
	}
	return exitOK
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func cmdRegister(args []string, stdout, stderr io.Writer) int {
	c, err := newCLI("register", args)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitUsage
	}
	st, err := c.assemble(true)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitFor(err)
	}
	defer st.cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := st.r.Register(ctx); err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitFor(err)
	}
	s := st.r.Status()
	if c.json {
		_ = json.NewEncoder(stdout).Encode(s)
	} else {
		fmt.Fprintf(stdout, "已注册：工位 %s（租户 %s），令牌到期 %s\n", s.WorkerID, s.TenantID, s.ExpiresAt)
	}
	return exitOK
}

func cmdRun(args []string, stdout, stderr io.Writer) int {
	c, err := newCLI("run", args)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitUsage
	}
	c.cfg.Once = c.once
	st, err := c.assemble(true)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitFor(err)
	}
	defer st.cleanup()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = st.r.Run(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
	}
	return exitFor(err)
}

type selfCheck struct {
	OK       bool              `json:"ok"`
	Version  string            `json:"version"`
	OS       string            `json:"os"`
	Arch     string            `json:"arch"`
	Shell    string            `json:"shell"`
	Backend  string            `json:"backend"`
	Level    string            `json:"isolation_level"`
	MaxLevel string            `json:"platform_max_isolation"`
	Caps     isolation.Caps    `json:"caps"`
	Checks   map[string]string `json:"checks"`
	Control  *controlProbe     `json:"control,omitempty"`
}

type controlProbe struct {
	URL    string `json:"url"`
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
}

// selfCheckOS 是自检输出里的操作系统名（JSON 的 os，文字输出的第一行也读它）：鸿蒙构建报 HarmonyOS——工位应用的界面
// 读这份输出，鸿蒙就是鸿蒙，不借用 Linux 的名字；其余构建照实报 GOOS。它与 github register 的缺省标签无关
// （那边只有 GitHub 认识的三种写法，见 defaultOSLabel）。
func selfCheckOS() string {
	if version.HarmonyOSBuild {
		return "HarmonyOS"
	}
	return runtime.GOOS
}

func cmdSelfCheck(args []string, stdout, stderr io.Writer) int {
	c, err := newCLI("self-check", args)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitUsage
	}
	st, err := c.assemble(false)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner:", err)
		return exitFor(err)
	}
	defer st.cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	out := selfCheck{
		OK: true, Version: version.Version, OS: selfCheckOS(), Arch: runtime.GOARCH, Shell: isolation.Shell(),
		Backend: st.backend.Kind(), Level: st.backend.Level(), MaxLevel: st.backend.MaxLevel(),
		Checks: map[string]string{},
	}
	fail := func(name, detail string) {
		out.OK = false
		out.Checks[name] = "FAIL：" + detail
	}
	caps, detail, err := st.backend.SelfCheck(ctx)
	out.Caps = caps
	for k, v := range detail {
		out.Checks[k] = v
	}
	if err != nil {
		fail("subprocess", err.Error())
	} else {
		out.Checks["subprocess"] = "ok"
	}
	if _, err := secrets.StableHostID(c.cfg.StateDir); err != nil {
		fail("state_dir", err.Error())
	} else {
		out.Checks["state_dir"] = "ok"
	}
	if c.cfg.BaseURL != "" {
		p := &controlProbe{URL: protocol.Redacted(c.cfg.BaseURL)} // 输出里的地址按脱敏后的写法给出
		out.Control = p
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.cfg.BaseURL, "/")+"/v1/healthz", nil)
		if resp, err := st.client.HTTPClient().Do(req); err != nil {
			fail("control", err.Error())
			p.Error = err.Error()
		} else {
			resp.Body.Close()
			p.Status = resp.StatusCode
			if resp.StatusCode != 200 {
				fail("control", fmt.Sprintf("HTTP %d", resp.StatusCode))
			} else {
				out.Checks["control"] = "ok"
			}
		}
	}
	if c.json {
		_ = json.NewEncoder(stdout).Encode(out)
	} else {
		fmt.Fprintf(stdout, "ohpcd-runner %s 自评（%s/%s）\n", version.Version, out.OS, out.Arch)
		fmt.Fprintf(stdout, "隔离后端 %s：登记 %s（本平台最高 %s）\n", out.Backend, out.Level, out.MaxLevel)
		names := make([]string, 0, len(out.Checks))
		for k := range out.Checks {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Fprintf(stdout, "  %-12s %s\n", k, out.Checks[k])
		}
		if out.OK {
			fmt.Fprintln(stdout, "结论：可以当工位")
		} else {
			fmt.Fprintln(stdout, "结论：有问题，不能当工位")
		}
	}
	if !out.OK {
		return exitInfra
	}
	return exitOK
}

/* ───────── tasktool：外部执行器的命令行外壳 ───────── */

type taskAPIError struct {
	code, msg string
	status    int
}

func (e *taskAPIError) Error() string {
	if e.msg != "" {
		return e.code + "：" + e.msg
	}
	return e.code
}

func cmdTaskTool(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "用法：ohpcd-runner tasktool report <progress.json|-> [--progress '{...}'] | secret <标签> [--json] | approval <动作> [目标] [--reason 理由] | llm-key [--raw] | ctx | delegate|ask|request-approval|return <body.json|->")
		return exitUsage
	}
	api, tok := os.Getenv("OHPCD_TASK_API"), os.Getenv("OHPCD_TASK_TOKEN")
	if api == "" || tok == "" {
		fmt.Fprintln(stderr, "ohpcd-runner tasktool 只能在任务进程里用：缺 OHPCD_TASK_API / OHPCD_TASK_TOKEN")
		return exitConfig
	}
	call := func(method, path string, body any, timeout time.Duration) (json.RawMessage, error) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, strings.TrimRight(api, "/")+path, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		hc := &http.Client{Timeout: timeout} // timeout=0 不限时：等人工审批可能很久
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var env struct {
			OK    bool            `json:"ok"`
			Data  json.RawMessage `json:"data"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
			return nil, fmt.Errorf("任务接口响应不是信封（HTTP %d）", resp.StatusCode)
		}
		if !env.OK || env.Error != nil {
			code := fmt.Sprintf("HTTP_%d", resp.StatusCode)
			msg := ""
			if env.Error != nil {
				code, msg = env.Error.Code, env.Error.Message
			}
			return nil, &taskAPIError{code: code, msg: msg, status: resp.StatusCode}
		}
		return env.Data, nil
	}
	fs := flag.NewFlagSet("tasktool "+args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "输出完整 JSON")
	raw := fs.Bool("raw", false, "只输出值本身")
	progress := fs.String("progress", "", "进度 JSON 对象（缺省从文件或标准输入读）")
	reason := fs.String("reason", "", "审批理由")
	if err := fs.Parse(args[1:]); err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner tasktool:", err)
		return exitUsage
	}
	rest := fs.Args()
	var (
		data json.RawMessage
		err  error
	)
	switch args[0] {
	case "report":
		var src []byte
		switch {
		case *progress != "":
			src = []byte(*progress)
		case len(rest) == 1 && rest[0] == "-":
			src, err = io.ReadAll(io.LimitReader(os.Stdin, 256<<10))
		case len(rest) == 1:
			src, err = os.ReadFile(rest[0])
		default:
			fmt.Fprintln(stderr, "用法：ohpcd-runner tasktool report <progress.json|-> 或 --progress '{...}'")
			return exitUsage
		}
		if err == nil && !json.Valid(src) {
			err = errors.New("进度不是合法 JSON")
		}
		if err == nil {
			_, err = call(http.MethodPost, "/report", map[string]any{"progress": json.RawMessage(src)}, 60*time.Second)
		}
	case "secret":
		if len(rest) != 1 || rest[0] == "" {
			fmt.Fprintln(stderr, "用法：ohpcd-runner tasktool secret <标签>")
			return exitUsage
		}
		data, err = call(http.MethodPost, "/secret", map[string]any{"label": rest[0]}, 60*time.Second)
		if err == nil && !*jsonOut {
			var s struct {
				Value string `json:"value"`
			}
			_ = json.Unmarshal(data, &s)
			fmt.Fprintln(stdout, s.Value) // 缺省只打值本身，方便处理程序直接捕获
			return exitOK
		}
	case "approval":
		if len(rest) < 1 || rest[0] == "" {
			fmt.Fprintln(stderr, "用法：ohpcd-runner tasktool approval <动作> [目标] [--reason 理由]")
			return exitUsage
		}
		body := protocol.AskApprovalBody{Action: rest[0], Reason: reason}
		if len(rest) > 1 {
			body.Target = &rest[1]
		}
		data, err = call(http.MethodPost, "/approval", body, 0)
	case "llm-key":
		data, err = call(http.MethodPost, "/llm-key", map[string]any{}, 60*time.Second)
		if err == nil && *raw {
			var k struct {
				Key string `json:"key"`
			}
			_ = json.Unmarshal(data, &k)
			fmt.Fprintln(stdout, k.Key)
			return exitOK
		}
	case "ctx":
		data, err = call(http.MethodGet, "/ctx", nil, 60*time.Second)
	case protocol.TreeAPIDelegate, protocol.TreeAPIAsk, protocol.TreeAPIRequestApproval, protocol.TreeAPIReturn:
		// 任务树请求（协议 1.1）：请求体与应答原样透传，退出码另有一套
		return taskToolTree(args[0], rest, api, tok, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知的 tasktool 子命令：%s\n", args[0])
		return exitUsage
	}
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner tasktool:", err)
		var te *taskAPIError
		if errors.As(err, &te) && te.status == http.StatusBadRequest {
			return exitTaskFail
		}
		return exitInfra
	}
	_, _ = stdout.Write(append(bytes.TrimSpace(data), '\n'))
	return exitOK
}

// treeBodyMax 是 tasktool 任务树子命令读进来的请求体上限，与回环接口的上限（task.apiMaxTreeBody）相同。
const treeBodyMax = 1 << 20

// treeReply 是回环任务接口对任务树请求的应答里，命令行外壳用得上的部分。
type treeReply struct {
	status int
	// relayed：应答带 X-Ohpcd-Relayed——这是控制面的拒绝，状态码与 error 对象都是控制面给的，Runner 原样带回
	relayed bool
	data    json.RawMessage // 信封的 data（成功时）
	rawErr  json.RawMessage // 信封 error 的原文（出错时）
	code    string
	msg     string
}

// postTree 把请求体原样发给回环任务接口的任务树请求。只有连不上、应答不是信封这两种情况返回 error。
func postTree(api, tok, path string, body []byte) (*treeReply, error) {
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(api, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(text, &env); err != nil {
		return nil, fmt.Errorf("任务接口响应不是信封（HTTP %d）", resp.StatusCode)
	}
	r := &treeReply{status: resp.StatusCode, data: env.Data, rawErr: env.Error, relayed: resp.Header.Get("X-Ohpcd-Relayed") != ""}
	if len(env.Error) > 0 {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(env.Error, &e) // 控制面的 error 里没有这两个字段时留空：原文照样带回
		r.code, r.msg = e.Code, e.Message
	}
	return r, nil
}

// taskToolTree 是 tasktool 的任务树子命令（协议 1.1 的 delegate / ask / request-approval / return）：请求体从文件或
// 标准输入读，原样转给回环任务接口，应答的 data 以 JSON 打到标准输出。
//
// 退出码：0 成功；3 控制面拒绝了这次请求——应答的 error 对象原样打到标准输出，脚本可以据此分支；
// 4 传输或鉴权失败（回环接口连不上、租约已不在手里、令牌无效、task_api 没有列出这个种类、控制面不可达），与被拒绝区分开；2 用法错误。
//
// ask 与 request-approval 的成功应答有多种 state，这里一视同仁都算成功：ask 一经成功，任务其实就已经交还控制面；
// request-approval 则是 data.state 不是 not_required 的时候（open、auto_rejected、不认识或缺失的 state）。要由脚本自己读出来并立即结束。
func taskToolTree(kind string, rest []string, api, tok string, stdout, stderr io.Writer) int {
	if len(rest) != 1 || rest[0] == "" {
		fmt.Fprintf(stderr, "用法：ohpcd-runner tasktool %s <body.json|->\n", kind)
		return exitUsage
	}
	var (
		src []byte
		err error
	)
	if rest[0] == "-" {
		src, err = io.ReadAll(io.LimitReader(os.Stdin, treeBodyMax+1))
	} else {
		src, err = os.ReadFile(rest[0])
	}
	if err == nil && len(src) > treeBodyMax {
		err = errors.New("请求体超过 1 MiB")
	}
	if err == nil && !json.Valid(src) {
		err = errors.New("请求体不是合法的 JSON")
	}
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner tasktool:", err)
		return exitUsage
	}
	reply, err := postTree(api, tok, "/"+kind, src)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner tasktool:", err)
		return exitConfig
	}
	switch {
	case reply.relayed:
		_, _ = stdout.Write(append(bytes.TrimSpace(reply.rawErr), '\n'))
		return exitInfra
	case reply.status != http.StatusOK:
		fmt.Fprintf(stderr, "ohpcd-runner tasktool: HTTP %d %s\n", reply.status, strings.TrimSpace(reply.code+" "+reply.msg))
		if reply.status == http.StatusRequestEntityTooLarge {
			return exitUsage
		}
		return exitConfig
	}
	_, _ = stdout.Write(append(bytes.TrimSpace(reply.data), '\n'))
	return exitOK
}
