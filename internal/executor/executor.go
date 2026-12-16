// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package executor：执行器接口——拿到任务上下文，在隔离后端里把活干完，交回「结果摘要 + 测试摘要 + 产物」。
//
// 执行器不自证：它交回的只是自报摘要，是否 completed 由控制面的独立验收器决定。
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// Failure 是任务级失败：执行器（或沙箱）判定这个任务跑不下去。
// IsInfra=true 表示基础设施问题（网络、磁盘、沙箱起不来、模型网关故障）——控制面不把它计入 attempts（ADR-001）。
type Failure struct {
	Msg     string
	IsInfra bool
	Detail  map[string]any
}

func (f *Failure) Error() string { return f.Msg }

// Fail 是任务自己的失败（计入 attempts）。
func Fail(msg string) *Failure { return &Failure{Msg: msg} }

// Infra 是基础设施失败（不计入 attempts）。
func Infra(msg string) *Failure { return &Failure{Msg: msg, IsInfra: true} }

// AsFailure 判断 err 是否任务级失败。
func AsFailure(err error) (*Failure, bool) {
	var f *Failure
	if errors.As(err, &f) {
		return f, true
	}
	return nil, false
}

// ClipDetail 把可进审计链的值截短（字符串 2000 字符）。
func ClipDetail(detail map[string]any) map[string]any {
	out := make(map[string]any, len(detail))
	for k, v := range detail {
		switch x := v.(type) {
		case string:
			out[k] = logx.Clip(x, 2000)
		case int, int64, float64, bool, nil:
			out[k] = v
		default:
			out[k] = logx.Clip(fmt.Sprint(x), 2000)
		}
	}
	return out
}

// FetchOptions 是 job.fetch 一步的可选项：下载内容必须符合的 sha256（空 = 不校验）与大小上限（字节，0 = 不另设上限）。
type FetchOptions struct {
	Sha256   string
	MaxBytes int64
}

// SourceSpec 是控制面取源码包的规格（PROTOCOL §3.15）：任务自己的仓库，以及要的 ref / 提交号。
type SourceSpec struct {
	Repository string // owner/name
	Ref        string // 分支 / 标签 / 提交号的原样
	Sha        string // 控制面认定的提交号（可空）
}

// SourceArchiveMaxBytes 是源码包压缩后的大小上限（PROTOCOL §3.15、§3.23：256 MiB），与解包器用的
// sourceArchiveLimits.compressed 是同一个数（有测试核对两者相等）。
// 直连取源码（协议次版本 1.2）在把归档交给解包器之前先按它拦一次：超了的不交给解包器，按直连取不到处理，
// 这样才来得及退回控制面转发。
const SourceArchiveMaxBytes int64 = 256 << 20

// SourceFetcher 取源码包：返回压缩字节流（调用方负责关闭）与长度（-1 = 未知）。
// 控制面拒绝（4xx）→ executor.Fail（内置 checkout 那一步失败）；控制面不可达 / 5xx → executor.Infra；
// 租约丢失 / 令牌失效 → 任务上下文会被取消，原样返回它的错误。
type SourceFetcher interface {
	Open(ctx context.Context, taskID string, spec SourceSpec) (io.ReadCloser, int64, error)
}

// SourceArchiveNested 由「给出的源码压缩包外面还带一层包装目录」的取源码通道实现（GitHub 的仓库压缩包都这样；
// 官方客户端解包之后把最外面那一层去掉）：内置 actions/checkout 解包时据它剥掉这一层，仓库的根目录仍落在工作目录里。
// 不实现它的通道给出的压缩包原样解（协议规定仓库根目录就在压缩包顶层，这里不猜）。
type SourceArchiveNested interface {
	NestedArchive() bool
}

// ArchiveDownloader 下载一个动作包（地址由 Runner 按 PROTOCOL §3.13 的规则拼好，只可能是 https）。
// 返回值同 SourceFetcher.Open：地址不可达 / 应答不对 → executor.Infra；404 这类「没有这个动作」→ executor.Fail。
type ArchiveDownloader func(ctx context.Context, rawURL string) (io.ReadCloser, int64, error)

// SourceFetcherFunc 让一个函数满足 SourceFetcher（任务层用它把自己的方法注入执行器）。
type SourceFetcherFunc func(ctx context.Context, taskID string, spec SourceSpec) (io.ReadCloser, int64, error)

// Open 实现 SourceFetcher。
func (f SourceFetcherFunc) Open(ctx context.Context, taskID string, spec SourceSpec) (io.ReadCloser, int64, error) {
	return f(ctx, taskID, spec)
}

// TestSummary 是测试报告的摘要。Passed 当且仅当没有失败、没有错误、且至少跑了一个测试。
type TestSummary struct {
	Passed  bool   `json:"passed"`
	Failed  int    `json:"failed"`
	Total   int    `json:"total"`
	Skipped int    `json:"skipped"`
	Errors  int    `json:"errors"`
	Format  string `json:"format"`
}

// Outcome 是一次任务执行的结果：上报给控制面的结果摘要、测试统计、产物、作业结论与作业日志。
type Outcome struct {
	// Result 进 result_summary.result（验收器的断言作用在这里）
	Result map[string]any
	// Tests 为 nil 表示作业没有测试报告；验收器按 acceptance.tests.required 判
	Tests *TestSummary
	// ArtifactPath 是产物相对任务目录的路径；空 = 无产物
	ArtifactPath string
	Cost         map[string]any
	// Conclusion 是作业结论（success / failure / cancelled / timed_out）——只有 ci.actions 这类
	// 「任务跑完 ≠ 作业成功」的执行器才填（PROTOCOL §3.13）；空 = 任务成功即作业成功
	Conclusion string
	// JobLog 是作业的日志文件（PROTOCOL §3.14），任务层在产物上传之后、/result 之前上传；
	// 只有 ci.actions 填，而且尽力而为——没写成也不影响上面的结论，由 JobLog.WriteError 说明原因
	JobLog *JobLog
}

// Context 是执行器与 Runner 之间的全部通道。实现见 task 包。
type Context struct {
	Task    *protocol.ClaimedTask
	Lease   *protocol.Lease // 当前租约（外部执行器要知道代次与剩余时间）
	Dir     *isolation.TaskDir
	Backend isolation.Backend
	Log     *logx.Logger
	// Ctx 在租约丢失 / 工位关停时取消：执行器必须尽快停下（后端会杀进程）
	Ctx context.Context
	// Cancelled 关上 = 控制面请求取消这个任务（心跳的 task_status = cancel_requested，PROTOCOL §3.4）。这时租约还有效，
	// 执行器不必一走了之：ci.actions 终止正在跑的步骤，把 if: always() 这类收尾步骤跑完，照常交回作业结果。
	// nil = 没有取消通道，执行器的行为与从前完全一样
	Cancelled <-chan struct{}

	// Report 进度上报；租约已失时返回 fencing 冲突错误
	Report func(ctx context.Context, progress map[string]any) error
	// Fetch host 侧下载到工作目录——沙箱里没有网络时，外部文件只能这样进来
	Fetch func(ctx context.Context, rawURL, to string, opts FetchOptions) error
	// Secret 用任务的 scoped token 换一个标签的明文（只留在进程内存）；标签不在授权范围 → 任务级失败
	Secret func(ctx context.Context, label string) (string, error)
	// AskApproval 申请人工审批；auto_rejected（疑似注入）会返回任务级失败，任务不得继续
	AskApproval func(ctx context.Context, req protocol.AskApprovalBody) error
	// LLMKey 换模型 key（只在该任务确实要用模型时才调）
	LLMKey func(ctx context.Context) (protocol.LLMKey, error)

	// RunnerName 是工位名（注册时的 hostname）：ci.actions 给 RUNNER_NAME / runner.name 用；空 = 取主机名
	RunnerName string

	// Source 取任务的源码包（ci.actions 的内置 actions/checkout 用，PROTOCOL §3.15）。由任务层注入，走控制面的任务级接口；
	// nil = 这台工位没有取源码的通道（内置 checkout 的那一步失败并说明原因）。
	Source SourceFetcher
	// DownloadArchive 按 Runner 拼好、校验过的地址下载动作包（远端 uses 动作）。nil = 不支持远端动作。
	DownloadArchive ArchiveDownloader

	// Secrets 是 ci.actions 的仓库密钥：密钥名 → 明文（任务层在作业开始前换齐，PROTOCOL §3.13「secrets 上下文」）。
	// 它只进表达式上下文与日志打码，不进环境变量、不写任何文件；nil / 空 = 这个作业没有密钥，secrets.<名字> 取到空串。
	Secrets map[string]string

	// GitHubToken / Masks 只有 GitHub 任务来源的作业才有值。GitHubToken 是作业令牌——github.token 取它，内置 actions/checkout
	// 的 token 输入也只认它；空 = 这个作业没有作业令牌（控制面的任务），github.token 取到空串，同从前。
	// Masks 是还要在作业日志与结果文件里打码的值（随作业消息下发的掩码提示）；nil / 空 = 没有。
	GitHubToken string
	Masks       []string
	// RegexMasks 是正则形式的掩码提示（随作业消息下发）：作业日志与结果文件里与它匹配的部分换成 ***，按行匹配。
	// 写法是 RE2 的（不支持反向引用、环视）；编不过、超过条数或长度上限的不生效，作业开始时写进运行记录。nil / 空 = 没有。
	RegexMasks []string
	// ActionServiceEnv / StepServiceEnv 也只有 GitHub 任务来源的作业才有值：官方客户端给步骤进程设置的服务环境变量
	// （ACTIONS_RUNTIME_URL、ACTIONS_RUNTIME_TOKEN、ACTIONS_RESULTS_URL、ACTIONS_ID_TOKEN_REQUEST_URL……），上传构建产物、
	// 使用缓存、申请身份令牌的官方动作靠它们找到服务。取值由任务层从作业消息里取（ghsource.ConvertJob），执行器原样使用。
	// ActionServiceEnv 只有 JS 动作步骤才有；StepServiceEnv 每一步都有（run 步骤与 JS 动作步骤）。两者只进进程的环境，
	// 不进 env 上下文，并且排在最后——步骤自己写的同名变量盖不过它们（同官方客户端：它们在步骤的 env 合并之后才设）。
	// nil / 空 = 没有。
	ActionServiceEnv map[string]string
	StepServiceEnv   map[string]string

	// TaskAPIURL / TaskAPIToken：本任务的回环接口。外部执行器经它上报进度 / 换明文 / 申请审批 / 取模型 key，
	// 拿到的是完整令牌（权限与从前一样）。协议 1.1 起，认领应答带 task.protocol.task_api 的任务，ci.job 的步骤
	// 也拿到接口地址与令牌，但那是一枚受限令牌（RestrictedToken 为 true）。其余情况两者为空——
	// ci.job 的步骤环境里不会出现 OHPCD_TASK_API / OHPCD_TASK_TOKEN，与 1.0 的行为一样。
	TaskAPIURL   string
	TaskAPIToken string
	// RestrictedToken：TaskAPIToken 是受限令牌（协议 1.1）——只能调用 ctx、report 与 task.protocol.task_api 里列出的
	// 种类（本版是 delegate / ask / return / request-approval），secret / approval / llm-key 一律被拒。
	RestrictedToken bool

	// HandedBack 关上 = 任务已经交还控制面（协议 1.1，PROTOCOL §3.19）：作业里发起了向人提问 / 申请审批 / 交还工位，
	// 或者控制面经心跳告知这次租约已经交还。正在跑的这一步可以跑完，但后面的步骤不能再执行，结果也不会被上报。
	// ci.job 在每一步结束后查看它；nil = 没有这个通道，执行器的行为与从前一样。
	HandedBack <-chan struct{}

	// ResumeFile / ResumeKind：任务是续做的时候才有值（协议 1.1，PROTOCOL §3.20）。ResumeFile 是 resume.json
	// 在任务进程眼里的路径——上一次的进度（子任务的结果与产物、提问的回答）原样放在任务目录的 .ohpcd-resume 下；
	// ResumeKind 取 children（等子任务）或 answer（等回答）。ci.job 把它们注入每一步的环境变量
	// OHPCD_RESUME_FILE / OHPCD_RESUME_KIND。不是续做的任务两个都是空，不注入。
	ResumeFile string
	ResumeKind string

	// RequestApproval 申请审批（协议 1.1，PROTOCOL §3.18）：让人批准一个动作，批准期间工位被释放，批准后任务重新排队、
	// 被认领后续做。与 AskApproval（1.0，工位不释放）是两件事，两者并存。
	// 返回 nil = 不需要批准，作业继续；返回 ErrHandedBack = 任务已交还控制面，作业必须停下——需要人批准、被自动拒绝，
	// 或者应答里的 state 不认识、缺失时都是这一种（宁可停，不可放行）；
	// 其它错误 = 申请没有发出去。nil = 这台工位没有这个通道。
	RequestApproval func(ctx context.Context, req protocol.RequestApprovalBody) (*protocol.RequestApprovalReply, error)

	// Unsealed（可为空）：某个作业步骤没能带着系统调用过滤运行（隔离后端交回的 RunResult 带 Unsealed 与原因）时，
	// 执行器在写完作业日志里的提醒之后调用一次，参数是步骤名与原因。Runner 在这里记 runner.log 的告警和标准输出的事件。
	// 外部执行器的处理程序不装过滤，不会调用。
	Unsealed func(step, reason string)

	// Steps（可为空）：ci.actions 把每一步的开始、输出、结束另外通知给它，给 GitHub 任务来源的 Runner 用来向 GitHub
	// 上报步骤状态与日志。nil = 没有这个通道，执行器的行为与从前完全一样。
	Steps StepObserver

	// Live（可为空）：ci.actions、ci.job 与外部执行器把每一步的开始、结束与输出交给它，宿主应用据此显示步骤进度与实时输出
	// （README「宿主集成」）。输出是打过码的，stdout 与 stderr 分开交。nil = 没有这个通道，执行器的行为与从前完全一样。
	Live transcript.Sink
}

// StepObserver 收 ci.actions 的步骤事件（Context.Steps）。step 是步骤编号，与作业日志里的相同：0 是 Set up job，
// 1 起是工作流里的步骤，最后一个是 Complete job。
// 三个方法都在写作业日志的那个锁里被调用：实现里不要回头调用执行器，也不要在这里发网络请求（把数据收下，另找时间发）。
type StepObserver interface {
	// StepStart：一步开始。
	StepStart(step int, name string, at time.Time)
	// StepOutput：这一步到达一段输出，已经打过码，stdout 与 stderr 不分。
	StepOutput(step int, data []byte)
	// StepEnd：一步结束。conclusion 取 success、failure、cancelled、timed_out、skipped 之一。
	// 作业没走到收尾就停下时，已经开始的那一步不会有这一声。
	StepEnd(step int, conclusion string, at time.Time)
}

// ErrHandedBack：任务已经交还控制面（协议 1.1），租约不在工位手里——这不是租约丢失，也不是任务的失败。
// 执行器看到它就停下并把它原样交回；任务层据此收场（不发 /result、/fail）。
var ErrHandedBack = errors.New("task handed back to control plane")

// FullTokenAccess 是需要完整回环令牌的执行器实现的可选接口。外部执行器（External）实现它：处理程序是工位应用自带的，
// 令牌权限与从前一样。其它执行器在认领应答带 task.protocol.task_api 时拿到的是受限令牌（见 Context.RestrictedToken）。
type FullTokenAccess interface {
	// FullTokenAccess 返回 true 表示这个执行器要完整的回环令牌。
	FullTokenAccess() bool
}

// HandedBack 报告任务是不是已经交还控制面（协议 1.1）。通道为 nil 时恒为 false。
func HandedBack(c *Context) bool {
	select {
	case <-c.HandedBack:
		return true
	default:
		return false
	}
}

// Executor 是一种任务类型（payload.type）的执行器。Run 在任务目录里执行任务并返回结果；返回 *Failure 表示这个任务跑不下去，它是任务自己的失败还是基础设施问题由 Failure.IsInfra 区分。
type Executor interface {
	// Type 是能执行的任务类型（payload.type）
	Type() string
	Run(c *Context) (*Outcome, error)
}
