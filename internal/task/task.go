// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

// Package task：单个任务的生命周期（PROTOCOL §3.3–3.9、§5）。
//
//	认领 → 立刻心跳 → start → [执行器：进度 / 换明文 / 审批 / 模型 key] → 产物 → 作业日志 → 清理 → 最后一次进度 → result
//	任何一步任务级失败：清理 → 最后一次进度 → fail；租约丢失（409）：立刻停、清理、不回写。
//	（作业日志只有 ci.actions 有，尽力而为：传不上去不算失败。）
//
// 心跳：认领后立即发一次，之后按节拍续租；心跳得到 409 即视为租约丢失——中止执行器（后端杀进程）、
// 清本地状态，绝不再对控制面写这个任务。心跳带回 task_status=cancel_requested 是另一回事（PROTOCOL §3.4）：
// 控制面请求取消、租约仍然有效——ci.actions 的作业终止在跑的步骤，把收尾步骤跑完再照常上报结果。
//
// 交还工位（协议 1.1，PROTOCOL §3.17–3.19）：作业经回环任务接口向人提问、申请审批、交还工位之后，租约是工位自己
// 交回去的——当前这一步跑完就停，不发 /result、/fail，只做本地清理；之后这个任务的心跳得到 409 属于正常情况，
// 不按租约丢失处理。心跳带回 waiting_children / waiting_answer / ready_to_resume（PROTOCOL §3.22）同样处理。
//
// 清理（PROTOCOL §3.25）：任务目录没删掉时先快速重试几次；仍然删不掉的不拖住结果上报——任务的结论由
// 作业结果决定，最后一次进度里如实写 cleaned=false 与原因（clean_error），目录交给 Runner（Deps.OnCleanupStuck）：
// 工位从此处于「清理未完成」，隔一段时间再清，清干净之前不接新任务。
package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// Outcome 是一个任务的最终去向。
type Outcome string

const (
	Reported   Outcome = "reported"   // Reported：已上报结果，进入 verifying
	Failed     Outcome = "failed"     // Failed：已上报失败（退避重排或死信）
	LeaseLost  Outcome = "lease_lost" // LeaseLost：租约丢失，本地已清理，不回写
	Unreported Outcome = "unreported" // Unreported：没能上报——租约到期后由控制面回收（不计次）
	// HandedBack：任务已交还控制面（协议 1.1：向人提问 / 申请审批 / 交还工位之后，或控制面经心跳告知）。
	// 租约是工位自己交回去的，不是丢失：当前这一步跑完就停，不发 /result、/fail，本地已清理；
	// 之后由控制面在合适的时候重新派发（续做）。
	HandedBack Outcome = "handed_back"
)

// Result 是任务的结论。
type Result struct {
	TaskID  string
	Outcome Outcome
	Err     string
	IsInfra bool
	// Conclusion 是作业结论（只有带作业结论的任务才有，PROTOCOL §3.13）：任务完成了，作业本身可能是 failure
	Conclusion string
	// Unauthorized：途中遇到过 401——工位令牌已失效，主循环要立刻重新注册
	Unauthorized bool
	// HandBack 是交还控制面的原因（只有 Outcome 为 HandedBack 时有值）
	HandBack string
	// WaitingChildren：/result 的应答是 waiting_children（协议 1.1，PROTOCOL §3.19）——任务还有未结束的委派，
	// 控制面没有把它送进验收，而是转去等子任务；属于正常情况，之后会续做
	WaitingChildren bool
	// RanSteps：这个任务启动过作业步骤（协议 1.3）。这样的任务结束之后，主循环把工位令牌续期一次
	// （POST /v1/runners/renew）——作业进程与工位应用是同一个系统身份，读得到密钥库里保存的令牌
	RanSteps bool
	// CredentialRejected：任务级凭据被控制面拒绝（401 或 409，协议 1.3）。任务已停止、本地状态已丢弃、没有上报，
	// 也不再重试。这不是工位令牌失效：主循环不清除工位身份，也不重新登记
	CredentialRejected bool
	// Cleaned：工位上没有留下这个任务的目录——任务目录与辅助目录都已删掉（没有建过目录的任务也算）。
	// false 时工位处于「清理未完成」：Runner 隔一段时间再清，清干净之前不接新任务，CleanError 是没能清掉的原因。
	// 它不影响 Outcome：任务的结论由作业结果决定。
	Cleaned    bool
	CleanError string
}

// Deps 是跑任务需要的全部外部依赖。
type Deps struct {
	Client *protocol.Client
	// Token 返回**此刻**的工位令牌，每次调控制面前现取——主循环会在任务执行途中续期令牌
	// （PROTOCOL §3.12），把令牌在任务开始时固化下来，长任务的后半程就会拿旧令牌吃 401。
	Token     func() string
	Backend   isolation.Backend
	Executors map[string]executor.Executor
	Log       *logx.Logger
	// HeartbeatInterval 心跳节拍（已按租约 TTL 取小）
	HeartbeatInterval time.Duration
	// CancelGrace 是 ci.actions 的作业被请求取消之后，收尾步骤（if: always() 等）最长还能跑多久（PROTOCOL §3.4）：
	// 到期任务还没结束就强制停止，按失败上报。<= 0 取缺省 5 分钟
	CancelGrace time.Duration
	// FetchMaxBytes 单个外部下载的上限
	FetchMaxBytes int64
	// ArtifactMaxBytes 产物大小上限（最后一道闸；执行器按配置先校验）
	ArtifactMaxBytes int64
	// Signal 工位级关停信号
	Signal context.Context
	// RunnerName 工位名（注册时的 hostname），交给执行器当 RUNNER_NAME
	RunnerName string
	// SlotsFree 返回工位此刻还空着的并发槽位数：任务级心跳据此上报工位还能不能接活。
	// 报不出空槽数时，并发上限大于 1 的工位只要有一个任务在跑，其余空槽就领不到任务。
	// nil = 不知道（只跑这一个任务的调用方），按不可用报
	SlotsFree func() int
	// ResumeRetryWait 是续做的准备里（取子任务的产物，协议 1.1）两次尝试之间的等待；<= 0 取缺省 1 秒，
	// 之后逐次加倍。尝试的次数写死在 resumeAttempts。
	ResumeRetryWait time.Duration
	// HandBackGrace 是任务交还控制面之后（协议 1.1），正在跑的这一步最长还能跑多久：到期任务还没结束就强制停止
	// （同取消的宽限期）。<= 0 取 CancelGrace，再没有就取缺省 5 分钟。
	HandBackGrace time.Duration
	// SourceHosts 是直连取源码时、在缺省的允许名单（见 defaultSourceHosts）之外另外允许访问的主机（PROTOCOL §3.23）：
	// 每项是主机名，可以带端口。取源码地址里的主机名与端口合起来必须与某一项相同（不分大小写）才去取；
	// nil = 只有缺省名单
	SourceHosts []string
	// OnStepUnsealed（可为空）：某个作业步骤没能装上系统调用过滤、照原方式运行了（后端交回 Unsealed）。
	// 参数是步骤名与原因。作业日志里的提醒由执行器自己写；runner.log 的告警与标准输出的事件由 Runner 在这里记。
	OnStepUnsealed func(step, reason string)
	// Live（可为空）：宿主通道（见 internal/transcript）。给出时任务开始时在 Live.Dir 下建这个任务的实时记录，
	// 执行器交来的每一步开始、结束与输出写进记录，开始与结束另外经 Live.OnStep 交出去（Runner 写标准输出的事件）。
	Live *LiveDeps
	// 清理失败之后的快速重试（PROTOCOL §3.25）：CleanupRetryWait 是第一次重试之前等多久，之后逐次加倍；
	// CleanupRetryBudget 是等待的总上限。<= 0 取缺省的 1 秒 / 8 秒（等 1、2、4 秒，再等就超了）。测试可以改小。
	CleanupRetryWait   time.Duration
	CleanupRetryBudget time.Duration
	// OnCleanupStuck（可为空）：任务结束时快速重试之后仍然没把任务目录清干净。dir 是没清掉的任务目录（之后还可以对它调用
	// isolation.Clean），problem 是原因。Runner 在这里记下它：工位进入「清理未完成」，隔一段时间再清，清干净之前不接新任务。
	OnCleanupStuck func(dir *isolation.TaskDir, problem string)
	// Accepting 返回工位此刻接不接新任务（处于「清理未完成」时不接）。任务级心跳上报的 available
	// 除了要有空槽，还要看它——否则控制面会以为这个工位还能接活。nil = 接。
	Accepting func() bool
}

// LiveDeps 是宿主通道需要的依赖（Deps.Live）。
type LiveDeps struct {
	// Dir 是实时记录的目录（transcript.Dir(状态目录)）；空 = 不写记录，只转交步骤事件
	Dir string
	// Source 是任务来源（transcript.SourceControlPlane / SourceGitHub）
	Source string
	// RunURL 是能打开这次运行的地址；空 = 没有
	RunURL string
	// OnStep 收每一步的开始与结束（可为空）
	OnStep func(transcript.StepEvent)
}

var (
	errLeaseLost    = errors.New("lease lost")
	errUnauthorized = errors.New("worker token invalid")
	// errHandedBack：任务已经交还控制面（协议 1.1），或者一次任务树请求正在途中、租约可能已经交还。
	// 它不是租约丢失：让作业停下的正路是交给执行器的通道（Context.HandedBack），这个错误只是让不经执行器的调用
	// （进度、换明文、心跳）立刻返回，不再去碰控制面。
	errHandedBack = executor.ErrHandedBack
)

// defaultCancelGrace 是取消之后宽限期的缺省值（Deps.CancelGrace <= 0 时用），与环境变量 OHPCD_RUNNER_CANCEL_GRACE_SECONDS
// 的缺省值（internal/config）是同一个数。
const defaultCancelGrace = 5 * time.Minute

// ErrLeaseLost 供调用方识别「租约已失」。
var ErrLeaseLost = errLeaseLost

// ErrUnauthorized 供调用方识别「工位令牌失效」。
var ErrUnauthorized = errUnauthorized

// sleepCtx 可中止的 sleep。
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func errMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// run 是一个任务的执行状态。
type run struct {
	deps        *Deps
	claim       *protocol.ClaimResponse
	task        *protocol.ClaimedTask
	lease       *protocol.Lease
	log         *logx.Logger
	abort       context.Context
	cancel      context.CancelFunc
	leaseLost   atomic.Bool
	running     atomic.Bool
	dir         *isolation.TaskDir
	api         *taskAPI
	mu          sync.Mutex
	secrets     map[string]string // 换过的明文，按凭证标签
	repoSecrets map[string]string // ci.actions 的仓库密钥，按密钥名（见 loadRepoSecrets）
	hbStop      chan struct{}
	hbOnce      sync.Once
	// cancelled 关上 = 控制面请求取消这个任务（见 requestCancel）：交给 ci.actions 的执行器（Context.Cancelled）
	cancelled    chan struct{}
	cancelAsked  atomic.Bool // requestCancel 生效过
	cancelForced atomic.Bool // 宽限期到了任务还没结束，强制停止过
	// graceMu 给「宽限期到点」与「执行器已经返回」排出先后：执行器返回之后任务就在收尾上报了，这时再取消任务上下文
	// 会让上报半途而废——所以执行器一返回就记下 graceOver，宽限期的计时器到点时看到它就什么都不做
	graceMu   sync.Mutex
	graceOver bool // 执行器已经返回（graceMu 保护）

	// 交还工位（协议 1.1）。handed 关上 = 租约已经交还控制面，交给执行器（Context.HandedBack）：ci.job 跑完
	// 当前这一步就不再往下走。只关一次（handedFlag 的 CAS 保证）。
	handed     chan struct{}
	handedFlag atomic.Bool
	handWhy    atomic.Value // string：交还的原因，进日志与结论
	// handPending 是正在途中的任务树请求数。请求发出到应答回来之间，控制面可能已经因为这次请求收走了租约：
	// 这期间别的调用（进度、换明文、心跳）吃到 409 不算租约丢失，先记在 conflictPending 里，等应答回来再定
	//（见 guard 与 handleTree）。
	handPending     atomic.Int32
	conflictPending atomic.Bool
	// resumeFile / resumeKind：续做的准备（协议 1.1）做好之后，给每一步的环境变量 OHPCD_RESUME_FILE / OHPCD_RESUME_KIND
	// 的取值。空 = 不是续做的任务
	resumeFile string
	resumeKind string

	// 直连取源码（PROTOCOL §3.23，见 sourcedirect.go）。src 记录这个任务的源码实际上是怎么取的，结果上报时带上；
	// srcTimeout / srcMaxBytes 是直连一次的用时上限与归档大小上限（缺省值见 sourcedirect.go，测试可以改小）；
	// gitRun / gitBin 是取源码用的 git（找不到 git = 本机没有可用的取源码工具），测试可以换成假的。
	src         sourceRecord
	srcTimeout  time.Duration
	srcMaxBytes int64
	gitRun      gitRunner
	gitBin      func() (string, error)

	// 任务级凭据（协议 1.3，见 credential.go）。cred 是当前在用的凭据（credMu 保护）；credSeen 是这个任务用过的
	// 全部任务级令牌，任务结束时从日志脱敏表里移除；keys 是取到的模型 key，同样在任务结束时移除。
	credMu   sync.Mutex
	cred     *protocol.TaskCredential
	credSeen []string
	keys     []string
	// credRejected：任务级凭据被控制面拒绝过——任务已停止，之后不再向控制面发任何东西
	credRejected atomic.Bool
	// ranStep：这个任务启动过作业步骤（Result.RanSteps）
	ranStep atomic.Bool
	// finalizing：收尾上报（最后一次进度、/result、/fail）已经开始。之后租约本来就要离开工位，这时还没有返回的
	// 心跳得到 409 是正常收尾，不再记成租约丢失
	finalizing atomic.Bool
	// live 是这个任务的实时记录（宿主通道，见 internal/transcript）；没有建成或是没有这个通道时为空
	live *transcript.Recorder

	// 清理：快速重试之后任务目录仍然没删掉时 leftover 为真，cleanErr 是原因（都在任务协程里读写，
	// 见 cleanup）。任务结束时 Run 据此填 Result.Cleaned / CleanError。
	leftover atomic.Bool
	cleanErr string
}

// Run 跑一个已认领的任务，直到它有结论。
func Run(deps *Deps, claim *protocol.ClaimResponse) (res *Result) {
	r, cleanup := newRun(deps, claim)
	if r == nil {
		return &Result{Outcome: Unreported, Err: "Run 需要一个已认领的任务"}
	}
	defer func() {
		if p := recover(); p != nil {
			// 执行器崩了也算基础设施错误：按约定上报，不让任务白白等租约过期
			deps.Log.Error("task 执行器崩溃", append(r.kv("panic", logx.Clip(fmt.Sprint(p), 300)), "stack", logx.Clip(string(debug.Stack()), 2000))...)
			res = r.finishFailure("执行器崩溃："+logx.Clip(fmt.Sprint(p), 300), true, nil)
		}
		if res != nil {
			res.RanSteps = r.ranStep.Load()
		}
		r.closeTranscript(res)
		cleanup()
		if res != nil {
			// 收尾的清理都做完了：工位上没有留下这个任务的目录就是清干净了（没有建过目录的任务也算）。
			// 有的路径（租约丢失、令牌失效）的清理是由上面这一句 cleanup 做的，所以要放在它之后
			res.Cleaned, res.CleanError = !r.leftover.Load(), r.cleanErr
		}
	}()
	return r.execute()
}

// startTranscript 建这个任务的实时记录（宿主通道）：第一条记录是任务开始时就知道的信息（仓库、工作流、步骤清单）。
// 尽力而为——建不成（磁盘满之类）只记一条日志，不影响任务。
func (r *run) startTranscript() {
	l := r.deps.Live
	if l == nil || l.Dir == "" {
		return
	}
	rec, err := transcript.Start(l.Dir, r.task.TaskID, executor.DescribeTask(l.Source, r.task.Type, r.task.Payload, l.RunURL))
	if err != nil {
		r.log.Warn("task 的实时记录没有建成（不影响任务）", r.kv("error", logx.Clip(errMessage(err), 300))...)
		return
	}
	r.live = rec
}

// closeTranscript 写这个任务的结束记录并关掉实时记录（任务有了结论之后调用，res 可为空）。尽力而为：写不进去只记一条日志。
// 结束记录里的说明文字与日志一样先脱敏。
func (r *run) closeTranscript(res *Result) {
	if r.live == nil {
		return
	}
	outcome, conclusion, why := "", "", ""
	if res != nil {
		outcome, conclusion = string(res.Outcome), res.Conclusion
		why = res.Err
		if res.Outcome == HandedBack && res.HandBack != "" {
			why = strings.TrimSpace(why + " " + res.HandBack)
		}
	}
	red := r.log.Redactor()
	r.live.Finish(outcome, red.Scrub(conclusion), res != nil && res.IsInfra, logx.Clip(red.Scrub(why), 500))
	if err := r.live.Close(); err != nil {
		r.log.Warn("task 的实时记录没有写完（不影响任务）", r.kv("error", logx.Clip(errMessage(err), 300))...)
	}
	r.live = nil
}

// newRun 建立一个任务的执行状态；返回的 cleanup 做本地收尾（停心跳、取消、清目录、忘掉明文与令牌）。
func newRun(deps *Deps, claim *protocol.ClaimResponse) (*run, func()) {
	task, lease := claim.Task, claim.Lease
	if task == nil || lease == nil {
		return nil, func() {}
	}
	abort, cancel := context.WithCancel(deps.Signal)
	r := &run{
		deps: deps, claim: claim, task: task, lease: lease, log: deps.Log,
		abort: abort, cancel: cancel, secrets: map[string]string{}, hbStop: make(chan struct{}), cancelled: make(chan struct{}),
		handed: make(chan struct{}),
	}
	for _, g := range claim.Grants {
		deps.Log.Redactor().Add(g.Token)
	}
	// 任务级凭据（协议 1.3）：认领应答带了就记下，令牌进日志脱敏表。它只留在内存里，任务结束时移除
	r.useCredential(claim.TaskCredential)
	// 直连取源码：认领应答里的取源码地址可能带着只对本任务有效的限时凭据——进日志脱敏表，
	// 任务结束时注销（做法同授权令牌）
	if claim.Source != nil {
		r.src.keepSecret(deps.Log.Redactor(), claim.Source.URL)
	}
	return r, func() {
		r.stopHeartbeats()
		cancel()
		r.cleanup()
		r.mu.Lock()
		for _, v := range r.secrets {
			deps.Log.Redactor().Forget(v)
		}
		r.secrets = map[string]string{}
		r.mu.Unlock()
		for _, g := range claim.Grants {
			deps.Log.Redactor().Forget(g.Token)
		}
		// 任务结束了（上报了结果或失败、被取消、交还、丢弃本地状态）：任务级凭据与模型 key 从内存与脱敏表里清掉
		r.forgetCredentials()
		r.forgetKeys()
		r.src.forgetSecrets(deps.Log.Redactor())
	}
}

func (r *run) kv(extra ...any) []any {
	return append([]any{"task_id", shortID(r.task.TaskID), "type", r.task.Type}, extra...)
}

// lose：控制面说租约不在我们手里了——立刻停手。
func (r *run) lose(err error) {
	if r.leaseLost.CompareAndSwap(false, true) {
		r.log.Warn("task 租约丢失，停止执行并清理本地状态", r.kv("error", errMessage(err))...)
		r.cancel()
	}
}

// guard 把控制面的拒绝翻成本地动作：租约丢失 / 令牌失效都会取消任务上下文。
// 例外是交还工位（协议 1.1）：租约是我们自己交回去的，之后的 409 不是租约丢失，只返回 errHandedBack。
func (r *run) guard(err error) error {
	if err == nil {
		return nil
	}
	if r.credRejected.Load() {
		// 任务级凭据已经被拒绝过：这个任务不再向控制面发任何东西
		return errCredentialRejected
	}
	if protocol.IsFencingConflict(err) {
		if r.handedFlag.Load() {
			return errHandedBack
		}
		if r.handPending.Load() > 0 {
			// 有一次任务树请求正在途中：控制面可能已经因为它收走了租约，而应答还没回来。先不下结论，
			// 记下来，由那次请求的应答来定（见 handleTree）
			r.conflictPending.Store(true)
			return errHandedBack
		}
		if r.usedCredential(err) {
			// 这次请求用的是任务级凭据，控制面以 409 拒了它（协议 1.3）：与 401 同样处理
			return r.rejectCredential(err)
		}
		r.lose(err)
		return errLeaseLost
	}
	if protocol.IsUnauthorized(err) {
		if r.usedCredential(err) {
			// 这次请求用的是任务级凭据，控制面拒了它（401，协议 1.3）：停下这个任务、丢弃本地状态、不再重试。
			// 不是工位令牌失效——不清除工位身份，不重新登记
			return r.rejectCredential(err)
		}
		r.log.Error("task 遇到 401：工位令牌失效", r.kv("code", errMessage(err))...)
		r.cancel()
		return errUnauthorized
	}
	return err
}

// guardTree 与 guard 相同，只是不看「有没有任务树请求在途中」：它用来看任务树请求自己的应答——
// 这次请求自己吃到 409 fencing_conflict，说明租约在请求之前就已经不在手里了，是真的租约丢失。
func (r *run) guardTree(err error) error {
	if err == nil {
		return nil
	}
	if r.credRejected.Load() {
		return errCredentialRejected
	}
	if protocol.IsUnauthorized(err) && r.usedCredential(err) {
		// guard 把 409 交给下面按租约丢失判断；任务级凭据被拒的两种情况（401、409）都先在这里处理
		return r.rejectCredential(err)
	}
	if protocol.IsFencingConflict(err) {
		if r.handedFlag.Load() {
			return errHandedBack
		}
		if r.usedCredential(err) {
			return r.rejectCredential(err)
		}
		r.lose(err)
		return errLeaseLost
	}
	return r.guard(err)
}

// usedCredential：err 是不是「用任务级凭据发出的请求」得到的错误（见 credential.go 的 scoped）。
func (r *run) usedCredential(err error) bool {
	var ce credentialErr
	return errors.As(err, &ce)
}

func (r *run) report(progress map[string]any) error {
	if r.handedFlag.Load() {
		// 已交还控制面（协议 1.1）：租约不在手里，不再回写
		return nil
	}
	if r.credRejected.Load() {
		return errCredentialRejected
	}
	return r.guard(r.scoped(r.deps.Client.Report(r.abort, r.taskToken(), r.task.TaskID, r.lease.FencingToken, progress)))
}

func (r *run) heartbeatOnce() {
	if r.leaseLost.Load() || r.handedFlag.Load() {
		return
	}
	running := 0
	if r.running.Load() {
		running = 1
	}
	// 带/不带任务编号的心跳始终用工位令牌（协议 1.3）：它证明的是「工位还活着、还占着这个任务」
	hb, err := r.deps.Client.Heartbeat(r.abort, r.deps.Token(), protocol.HeartbeatBody{
		TaskID: &r.task.TaskID, FencingToken: &r.lease.FencingToken, RunningTasks: running, Available: r.workerAvailable(),
	})
	if err == nil && hb != nil {
		// 应答里带了新的任务级凭据（可缺省）：换用新的
		r.rotateCredential(hb.TaskCredential)
	}
	if err != nil && r.finalizing.Load() && protocol.IsFencingConflict(err) {
		// 收尾上报已经开始：租约随后就不在工位手里了，这一拍心跳的 409 是正常收尾，不是租约丢失
		r.log.Info("task 收尾期间的心跳得到 409，按正常收尾处理", r.kv("code", protocolCode(err))...)
		return
	}
	err = r.guard(err)
	if err == nil && hb != nil && hb.TaskStatus != nil {
		switch {
		case *hb.TaskStatus == "cancel_requested":
			// 租约还有效：这不是租约丢失，不取消任务上下文，交给执行器按取消处理
			r.requestCancel()
		case protocol.IsHandedBackStatus(*hb.TaskStatus):
			// 协议 1.1（PROTOCOL §3.22）：控制面说这个任务已经不占着工位了（等子任务 / 等回答 / 等着续做）。
			// 这次租约其实已经交还——作业不必也不能再做下去，按已交还收场（不发 /result、/fail）
			r.handBack("heartbeat:" + *hb.TaskStatus)
		}
	}
	if err != nil && !errors.Is(err, errLeaseLost) && !errors.Is(err, errUnauthorized) && !errors.Is(err, errHandedBack) {
		// 传输错误：下一拍再试；连续失联超过租约 TTL 会被控制面回收，恢复后心跳自会得到 409
		r.log.Warn("task 心跳未送达", r.kv("error", errMessage(err))...)
	}
}

// workerAvailable：工位还有没有空槽、接不接新任务。控制面会把它写进工位的 available 标志，认领时先看这个标志。
// 工位处于「清理未完成」（Deps.Accepting）时不接新任务，即使有空槽也报不可用。
func (r *run) workerAvailable() bool {
	if r.deps.Accepting != nil && !r.deps.Accepting() {
		return false
	}
	return r.deps.SlotsFree != nil && r.deps.SlotsFree() > 0
}

// requestCancel：控制面请求取消这个任务（心跳带回 task_status=cancel_requested，PROTOCOL §3.4）。只生效一次。
// ci.actions 的作业关上取消通道：执行器终止正在跑的步骤，把 if: always() 这类收尾步骤跑完就结束，结果照常上报。
// 收尾步骤不一定有终点——从这一刻起给一个宽限期（Deps.CancelGrace），到期任务还没结束就强制停止
// （取消任务上下文，同租约丢失那样杀掉在跑的进程），之后按失败上报并带上 cancel_grace_exceeded。
// 其它任务类型的执行器不认取消通道：立刻停。
func (r *run) requestCancel() {
	if !r.cancelAsked.CompareAndSwap(false, true) {
		return
	}
	if r.task.Type != typeCIActions {
		r.log.Info("task 收到取消请求：立即停止", r.kv()...)
		r.cancel()
		return
	}
	grace := r.deps.CancelGrace
	if grace <= 0 {
		grace = defaultCancelGrace
	}
	r.log.Info("task 收到取消请求：终止正在运行的步骤，收尾步骤（if: always() 等）执行完即结束",
		r.kv("cancel_grace", grace.String())...)
	close(r.cancelled)
	r.graceMu.Lock()
	defer r.graceMu.Unlock()
	if r.graceOver {
		return // 执行器已经返回，任务在收尾上报：不必再计时
	}
	time.AfterFunc(grace, r.forceStop)
}

// forceStop 是宽限期到点的那一下：执行器还没返回，强制停止——取消任务上下文，后端杀掉在跑的进程。
func (r *run) forceStop() {
	r.graceMu.Lock()
	defer r.graceMu.Unlock()
	if r.graceOver {
		return
	}
	r.cancelForced.Store(true)
	r.log.Warn("task 收尾的宽限期已到（取消 / 交还工位之后），任务还没有结束：强制停止", r.kv()...)
	r.cancel()
}

// endCancelGrace 在执行器返回之后调用：宽限期到此为止。
func (r *run) endCancelGrace() {
	r.graceMu.Lock()
	r.graceOver = true
	r.graceMu.Unlock()
}

func (r *run) startHeartbeats() {
	go func() {
		t := time.NewTicker(r.deps.HeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-r.hbStop:
				return
			case <-r.abort.Done():
				return
			case <-t.C:
				r.heartbeatOnce()
			}
		}
	}()
}

// stopHeartbeats 必须在收尾上报之前调用：fail 之后租约已释放，再发心跳会得到 409，把一次成功的
// 失败上报误判成「租约丢失」。
func (r *run) stopHeartbeats() { r.hbOnce.Do(func() { close(r.hbStop) }) }

// finalCtx 是收尾上报用的上下文：与任务上下文脱钩——工位关停 / 401 时任务上下文已被取消，
// 但失败本身必须报得出去（否则任务要等租约过期才回队列）。
func (r *run) finalCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

// 清理失败之后的快速重试（PROTOCOL §3.25）：第一次没删掉时等一小会儿再删，等待从 cleanupRetryWait 起逐次
// 加倍，累计不超过 cleanupRetryBudget。缺省 1 秒起、总共 8 秒——等 1、2、4 秒各再删一次，再等 8 秒就超了。结果上报因此
// 最多晚几秒；第一次就删掉的任务（绝大多数）不多等。
const (
	defaultCleanupRetryWait   = time.Second
	defaultCleanupRetryBudget = 8 * time.Second
)

// cleanupRetryWait / cleanupRetryBudget 是这一次任务用的重试参数（Deps 里没有给时取缺省值）。
func (r *run) cleanupRetryWait() time.Duration {
	if r.deps.CleanupRetryWait > 0 {
		return r.deps.CleanupRetryWait
	}
	return defaultCleanupRetryWait
}

func (r *run) cleanupRetryBudget() time.Duration {
	if r.deps.CleanupRetryBudget > 0 {
		return r.deps.CleanupRetryBudget
	}
	return defaultCleanupRetryBudget
}

// cleanup 清理任务目录，返回是否清干净了。先关掉任务目录的根句柄：Windows 上握着目录的句柄时任务目录删不掉。
// 之后 r.dir 置空，这个任务不再经它读写。
//
// 没删掉时先快速重试（见上面的常量）。等待可被任务上下文打断：租约丢失、工位关停时上下文已经取消，这时不等、不重试。
//
// 重试之后仍然删不掉：leftover 记为真，cleanErr 记下原因（哪些路径还在、系统报的错），结论与最后一次进度据此如实说明；
// 再调用 Deps.OnCleanupStuck 把目录交给 Runner——工位从此处于「清理未完成」，隔一段时间再清，清干净之前不接新任务。
// 任务的结论不因此改变。
func (r *run) cleanup() bool {
	if r.dir == nil {
		return false
	}
	dir := r.dir
	dir.CloseRoot()
	out := isolation.Clean(r.deps.Backend, dir)
	wait, budget, spent, tries := r.cleanupRetryWait(), r.cleanupRetryBudget(), time.Duration(0), 1
	for !out.Cleaned && spent+wait <= budget {
		if tries == 1 {
			r.log.Warn("task 清理任务目录失败，稍后重试", r.kv("error", out.Problem)...)
		}
		if sleepCtx(r.abort, wait) != nil {
			break // 任务上下文已取消（租约丢失、工位关停）：不在这里等，交给 Runner 之后再清
		}
		spent, tries = spent+wait, tries+1
		out = isolation.Clean(r.deps.Backend, dir)
		wait *= 2
	}
	r.dir = nil
	if out.Cleaned {
		if tries > 1 {
			r.log.Info("task 重试后任务目录已清理", r.kv("tries", tries)...)
		}
		return true
	}
	r.leftover.Store(true)
	r.cleanErr = out.Problem
	r.log.Warn("task 任务目录没能清干净：结果照常上报，目录留着稍后再清，清干净之前工位不接新任务",
		r.kv("error", out.Problem, "tries", tries)...)
	if r.deps.OnCleanupStuck != nil {
		r.deps.OnCleanupStuck(dir, out.Problem)
	}
	return false
}

// cleanError 是写进收尾进度的 clean_error：没能清掉任务目录的原因。原因来自文件系统（路径与系统的
// 错误文字），而任务目录里的名字是作业可以起的——先过一遍日志的脱敏，再截短。
func (r *run) cleanError() string {
	if r.cleanErr == "" {
		return ""
	}
	return logx.Clip(r.log.Redactor().Scrub(r.cleanErr), 300)
}

// finishFailure：清理一次性目录 → 最后一次进度（带 cleaned）→ 上报失败。
// 租约已失则什么都不发：控制面已经把这个任务交给别人了。
func (r *run) finishFailure(message string, isInfra bool, detail map[string]any) *Result {
	r.stopHeartbeats()
	// 从这里起是收尾上报：之后还没有返回的心跳得到 409 属于正常收尾（见 heartbeatOnce）
	r.finalizing.Store(true)
	cleaned := r.cleanup()
	if r.credRejected.Load() {
		// 任务级凭据被控制面拒绝（协议 1.3）：本地状态已丢弃，不再向控制面发任何东西
		return r.credentialRejectedResult()
	}
	if r.leaseLost.Load() {
		return &Result{TaskID: r.task.TaskID, Outcome: LeaseLost, Err: message}
	}
	ctx, cancel := r.finalCtx()
	defer cancel()
	final := map[string]any{"phase": "failed", "cleaned": cleaned}
	if why := r.cleanError(); why != "" {
		final["clean_error"] = why // 没能清掉任务目录的原因；清干净了、没有原因时不带
	}
	err := r.guard(r.scoped(r.deps.Client.Report(ctx, r.taskToken(), r.task.TaskID, r.lease.FencingToken, mergeMaps(final, detail))))
	if err == nil {
		err = r.guard(r.scoped(r.deps.Client.Fail(ctx, r.taskToken(), r.task.TaskID, r.lease.FencingToken,
			protocol.FailBody{Error: logx.Clip(message, 500), IsInfraError: isInfra})))
	}
	switch {
	case r.credRejected.Load():
		return r.credentialRejectedResult()
	case r.leaseLost.Load() || errors.Is(err, errLeaseLost):
		return &Result{TaskID: r.task.TaskID, Outcome: LeaseLost, Err: message}
	case err == nil:
		r.log.Info("task 失败已上报", r.kv("infra", isInfra, "cleaned", cleaned, "error", logx.Clip(message, 200))...)
		return &Result{TaskID: r.task.TaskID, Outcome: Failed, Err: message, IsInfra: isInfra}
	case protocol.IsTransport(err) || errors.Is(err, errUnauthorized):
		r.log.Error("task 失败未能上报（控制面不可达 / 令牌失效）——租约到期后由控制面回收", r.kv("error", errMessage(err))...)
		return &Result{TaskID: r.task.TaskID, Outcome: Unreported, Err: message, IsInfra: isInfra}
	default:
		r.log.Error("task 失败上报被拒", r.kv("error", errMessage(err))...)
		return &Result{TaskID: r.task.TaskID, Outcome: Unreported, Err: message, IsInfra: isInfra}
	}
}

// transportOrDenied 把「上报前的控制面错误」翻成结论：传输错误 / 401 上报不了，交给控制面按租约到期回收。
func (r *run) transportOrDenied(err error, what string) *Result {
	if r.credRejected.Load() {
		// 任务级凭据被控制面拒绝（协议 1.3）：不再上报，交给控制面按租约到期回收
		return r.credentialRejectedResult()
	}
	if errors.Is(err, errLeaseLost) || r.leaseLost.Load() {
		return &Result{TaskID: r.task.TaskID, Outcome: LeaseLost}
	}
	if errors.Is(err, errUnauthorized) {
		return &Result{TaskID: r.task.TaskID, Outcome: Unreported, Err: "worker token invalid", IsInfra: true, Unauthorized: true}
	}
	if r.deps.Signal.Err() != nil {
		return r.finishFailure("工位关停，任务中断", true, nil)
	}
	if protocol.IsTransport(err) {
		r.log.Error("控制面不可达，本次操作没能完成——租约到期后由控制面回收", r.kv("what", what, "error", errMessage(err))...)
		return &Result{TaskID: r.task.TaskID, Outcome: Unreported, Err: what + "：" + errMessage(err), IsInfra: true}
	}
	return r.finishFailure(what+"："+errMessage(err), true, map[string]any{"code": protocolCode(err)})
}

func protocolCode(err error) string {
	var pe *protocol.ProtocolError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// executorError 把执行器交回来的错误归类。
func (r *run) executorError(err error) *Result {
	if r.credRejected.Load() {
		// 任务级凭据被控制面拒绝（协议 1.3）：执行器是因为它停下的。任务不再上报，本地状态在收尾时丢弃
		return r.credentialRejectedResult()
	}
	if r.leaseLost.Load() || errors.Is(err, errLeaseLost) {
		return &Result{TaskID: r.task.TaskID, Outcome: LeaseLost}
	}
	if f, ok := executor.AsFailure(err); ok {
		return r.finishFailure(f.Msg, f.IsInfra, executor.ClipDetail(f.Detail))
	}
	if errors.Is(err, errUnauthorized) {
		return &Result{TaskID: r.task.TaskID, Outcome: Unreported, Err: "worker token invalid", IsInfra: true, Unauthorized: true}
	}
	if r.deps.Signal.Err() != nil {
		// 工位关停：按基础设施错误上报，任务立即回队列（不计次），不用等租约过期
		return r.finishFailure("工位关停，任务中断", true, nil)
	}
	if r.cancelAsked.Load() {
		// 控制面请求了取消（PROTOCOL §3.4 的 cancel_requested）之后执行器才停下：这是取消，不是基础设施问题——
		// 走 /fail 但 is_infra_error=false，进度里带 cancelled，由控制面按「这个任务已被取消」收场。
		// 宽限期到了才停下的（收尾步骤没有跑完）在说明里写明
		detail := map[string]any{"cancelled": true}
		msg := "操作已被取消"
		if r.cancelForced.Load() {
			detail["cancel_grace_exceeded"] = true
			msg = "操作已被取消：收尾步骤没有在宽限期内结束，已强制停止"
		}
		return r.finishFailure(msg, false, detail)
	}
	if protocol.IsTransport(err) {
		return r.finishFailure("控制面不可达："+errMessage(err), true, nil)
	}
	// 执行器的 bug：算基础设施错误，不烧任务的 attempts
	return r.finishFailure("执行器内部错误："+errMessage(err), true, nil)
}

func (r *run) execute() *Result {
	id := r.task.TaskID
	fencing := r.lease.FencingToken

	// 任务号来自认领应答，后端拿它拼任务目录的路径：写法不对的不开始任务（不建目录、不发心跳），按基础设施错误上报，
	// 说明里不回显任务号原文（见 isolation.ValidTaskID）
	if !isolation.ValidTaskID(id) {
		return r.finishFailure("认领应答里的任务号不合规（只允许字母、数字、下划线和连字符），任务没有开始", true, nil)
	}
	r.startTranscript()

	// 协议 §5.1：认领到任务后立刻发一次带 task_id 的心跳
	r.heartbeatOnce()
	if r.leaseLost.Load() {
		return &Result{TaskID: id, Outcome: LeaseLost}
	}
	if r.handedFlag.Load() {
		// 第一拍心跳就说这个任务已经不占着工位了（协议 1.1）：还没开始跑，本地也没有东西要清
		return r.finishHandedBack()
	}
	if r.abort.Err() != nil {
		if errors.Is(r.abort.Err(), context.Canceled) && r.deps.Signal.Err() != nil {
			return &Result{TaskID: id, Outcome: Unreported, Err: "工位关停，任务未开始", IsInfra: true}
		}
		if r.cancelAsked.Load() {
			// 认领后的第一拍心跳就带回了取消请求：其它任务类型的执行器还没起就停了。按取消上报，不是令牌失效
			return r.executorError(r.abort.Err())
		}
		return &Result{TaskID: id, Outcome: Unreported, Err: "工位令牌失效", IsInfra: true}
	}

	var err error
	if r.dir, err = r.deps.Backend.Prepare(id); err != nil {
		return r.finishFailure("一次性目录创建失败："+errMessage(err), true, nil)
	}
	// 任务目录的根句柄在作业开始之前打开（见 isolation.TaskDir.Root）：Runner 之后在宿主侧读写任务目录里的文件
	// 用的都是这一个句柄，作业把任务目录换成符号链接也跟不出去
	if _, err = r.dir.Root(); err != nil {
		why := "任务目录在宿主侧打不开：" + errMessage(err)
		if errors.Is(err, isolation.ErrTaskDirMoved) {
			why = "任务目录不是真实目录（被移走，或者被换成了符号链接）"
		}
		return r.finishFailure(why, true, nil)
	}
	if err := r.guard(r.scoped(r.deps.Client.Start(r.abort, r.taskToken(), id, fencing))); err != nil {
		if r.leaseLost.Load() || protocol.IsTransport(err) || errors.Is(err, errUnauthorized) || r.deps.Signal.Err() != nil {
			return r.transportOrDenied(err, "start 未完成")
		}
		return r.finishFailure("控制面拒绝 start："+errMessage(err), true, nil)
	}
	r.running.Store(true)
	r.startHeartbeats()
	r.log.Info("task 开始执行", r.kv("backend", r.deps.Backend.Kind(), "level", r.deps.Backend.Level())...)

	ex, ok := r.deps.Executors[r.task.Type]
	if !ok {
		return r.finishFailure(fmt.Sprintf("没有 %s 的执行器——工位登记的 task_types 与执行器表不一致，不应领到这类任务", r.task.Type), true, nil)
	}

	// 回环任务接口：外部执行器经它上报进度 / 换明文 / 申请审批（ci.job 用不到，但开着无害）。
	// 认领应答带 task.protocol.task_api 的任务还可以经它委派 / 向人提问 / 申请审批 / 交还工位（协议 1.1）；
	// ci.job 的步骤为此拿到一枚受限令牌（见 taskAPIKinds）。
	api, err := startTaskAPI()
	if err != nil {
		return r.finishFailure("任务回环接口启动失败："+errMessage(err), true, nil)
	}
	r.api = api
	defer api.Close()
	api.setHandler(r.handleAPI)
	if kinds := r.taskAPIKinds(); len(kinds) > 0 {
		api.allowRestricted(kinds)
	}

	// 仓库密钥（PROTOCOL §3.13「secrets 上下文」）：ci.actions 的作业开始前把这个任务拿到的密钥一次换齐。
	// 换不回来（控制面不可达之类）是基础设施错误，任务退避重排——不能带着一份残缺的密钥把作业跑完。
	if err := r.loadRepoSecrets(); err != nil {
		return r.executorError(err)
	}

	// 续做的准备（协议 1.1，PROTOCOL §3.20–3.21）：任务是续做的时候，先把上一次的进度（子任务的结果与产物、
	// 提问的回答）取回来放进任务目录，再开始跑第一步。取不回来是基础设施错误，不带着残缺的进度从头再跑一遍
	if r.claim.Resume != nil {
		if err := r.prepareResume(r.claim.Resume); err != nil {
			return r.executorError(err)
		}
	}

	outcome, err := ex.Run(r.contextFor(ex))
	// 执行器已经返回：宽限期到此为止（之后它是收尾上报，不能被强制停止打断）
	r.endCancelGrace()
	if r.credRejected.Load() {
		// 任务级凭据被控制面拒绝（协议 1.3）：任务是因为它停下的，不上报
		return r.credentialRejectedResult()
	}
	if r.handedFlag.Load() {
		// 作业把工位交还了控制面（协议 1.1）：执行器交回的结果不作数，也不回写——只做本地清理
		return r.finishHandedBack()
	}
	if err != nil {
		return r.executorError(err)
	}
	if outcome == nil {
		// 执行器既没有报错也没有交回结果：是它的 bug。不能让它把整个工位进程带崩，按基础设施错误上报
		return r.executorError(errors.New("执行器没有交回结果"))
	}
	if r.cancelForced.Load() {
		// 强制停止与执行器返回撞在了同一刻：任务上下文已被取消，结果报不出去——按强制停止上报
		return r.executorError(context.Canceled)
	}

	var resultRef *string
	var artifactSize int64
	if outcome.ArtifactPath != "" {
		// 产物边读文件边发送，不整份读进内存
		art, err := openArtifact(r.dir, outcome.ArtifactPath, r.deps.ArtifactMaxBytes)
		if err != nil {
			return r.executorError(err)
		}
		up, err := r.deps.Client.UploadArtifact(r.abort, r.taskToken(), id, fencing, art, art.size, art.sum, art.reopen)
		_ = art.Close()
		err = r.guard(r.scoped(err))
		if err != nil {
			var fault *executor.Failure
			if errors.As(err, &fault) {
				// 重发时重新打开产物被拒（作业把它换成了指向任务目录之外的链接之类）：作业的失败，不按上传出错处理
				return r.executorError(err)
			}
			return r.transportOrDenied(err, "产物上传失败")
		}
		resultRef = &up.ResultRef
		artifactSize = art.size
	}

	// 作业日志（PROTOCOL §3.14，只有 ci.actions 有）：产物传完之后、/result 之前——过了 /result 租约就不在工位手里，
	// 再往控制面写什么都是 409。日志文件在辅助目录里，得赶在下面 Cleanup 清掉它之前传。
	jobLog, early := r.uploadJobLog(outcome.JobLog)
	if early != nil {
		return early
	}

	// 隔离证据先取（cleanup 会把目录清掉），再随最后一次进度进审计链
	evidence := r.deps.Backend.Evidence(r.dir)
	cleaned := r.cleanup()
	final := map[string]any{
		"phase": "done", "cleaned": cleaned, "artifact_bytes": artifactSize,
		"isolation": mergeMaps(map[string]any{"backend": r.deps.Backend.Kind(), "level": r.deps.Backend.Level()}, toAny(evidence)),
	}
	if why := r.cleanError(); why != "" {
		final["clean_error"] = why // 没能清掉任务目录的原因；清干净了、没有原因时不带
	}
	if jobLog != nil {
		final["job_log"] = jobLog // 追加的字段：没有作业日志的任务不带
	}
	// 从最后一次进度起是收尾上报：租约随后就不在工位手里了，还没有返回的心跳得到 409 属于正常收尾
	r.finalizing.Store(true)
	if err := r.report(final); err != nil {
		if errors.Is(err, errLeaseLost) || r.leaseLost.Load() {
			return &Result{TaskID: id, Outcome: LeaseLost}
		}
		if errors.Is(err, errCredentialRejected) {
			return r.credentialRejectedResult()
		}
		r.log.Warn("task 最后一次进度未送达", r.kv("error", errMessage(err))...)
	}
	rs, err := r.deps.Client.ResultWithStatus(r.abort, r.taskToken(), id, fencing, protocol.ResultBody{
		ResultSummary: summaryOf(outcome),
		ResultRef:     resultRef,
		Cost:          outcome.Cost,
		// 源码实际上是怎么取的（PROTOCOL §3.23）：没有取过源码的任务不带
		Source: r.src.report(),
	})
	err = r.guard(r.scoped(err))
	if err != nil {
		return r.transportOrDenied(err, "结果上报失败")
	}
	r.running.Store(false)
	extra := []any{}
	if outcome.Conclusion != "" {
		// Actions 作业：任务完成了，作业本身的结论另记（failure / timed_out / cancelled 不走 /fail）
		extra = append(extra, "job_conclusion", outcome.Conclusion)
	}
	if rs != nil && rs.Status == protocol.StatusWaitingChildren {
		// 协议 1.1（PROTOCOL §3.19）：任务还有未结束的委派，控制面不把它送进验收，而是转去等子任务。
		// 属于正常情况，不是错误；租约就此结束，之后这个任务的心跳得到 409 也是正常的
		r.markHanded("result:waiting_children")
		r.stopHeartbeats()
		r.log.Info("task 结果已交回，等子任务结束后续做", append(r.kv("result_ref", deref(resultRef), "cleaned", cleaned), extra...)...)
		return &Result{TaskID: id, Outcome: Reported, Conclusion: outcome.Conclusion, WaitingChildren: true}
	}
	r.log.Info("task 结果已上报，等待验收", append(r.kv("result_ref", deref(resultRef), "cleaned", cleaned), extra...)...)
	return &Result{TaskID: id, Outcome: Reported, Conclusion: outcome.Conclusion}
}

// jobLogReport 是收尾进度里 job_log 字段的内容（PROTOCOL §3.14）：这个任务的作业日志有多大、摘要是什么、传上去没有。
type jobLogReport struct {
	Bytes    int64  `json:"bytes"`
	Sha256   string `json:"sha256"`
	Uploaded bool   `json:"uploaded"`
	Error    string `json:"error"` // 没传上去的原因；传上去了是空串
}

// uploadJobLog 上传作业日志（只有 ci.actions 带得出来）。**尽力而为**：传不上去只记一条日志、如实写进收尾进度，
// 不改变任务的走向——作业结论照旧上报，不算基础设施错误，也不重试。
// 只有两个例外，与别的回写一致：租约丢失（409）立刻停手、不再回写；工位令牌失效（401）任务报不出去。
// 第一个返回值是写进收尾进度的 job_log（nil = 这个任务没有作业日志）；第二个非 nil 表示任务到此为止的结论。
func (r *run) uploadJobLog(lg *executor.JobLog) (*jobLogReport, *Result) {
	if lg == nil {
		return nil, nil
	}
	rep := &jobLogReport{}
	giveUp := func(err error) (*jobLogReport, *Result) {
		rep.Error = logx.Clip(errMessage(err), 300)
		r.log.Warn("task 作业日志没有上传（不影响任务结论）",
			r.kv("bytes", rep.Bytes, "sha256", rep.Sha256, "error", rep.Error)...)
		return rep, nil
	}
	// 日志没写成（磁盘满之类）：没有东西可传，原因照写进收尾进度
	if lg.WriteError != "" {
		return giveUp(errors.New(lg.WriteError))
	}
	// 日志必须是 Runner 自己放在任务目录之外的文件（作业写不到的地方）：位置不对就不传
	if lg.Path == "" || insideDir(r.dir.Host, lg.Path) {
		return giveUp(errors.New("作业日志不在任务目录之外，不上传"))
	}
	// 再按真实路径看一遍：辅助目录被换成指向任务目录的链接时，字面上在任务目录之外、实际在里面
	if real, err := filepath.EvalSymlinks(lg.Path); err == nil {
		if taskReal, terr := filepath.EvalSymlinks(r.dir.Host); terr == nil && insideDir(taskReal, real) {
			return giveUp(errors.New("作业日志在任务目录里，不上传"))
		}
	}
	size, sum, err := lg.Digest()
	if err != nil {
		return giveUp(err)
	}
	rep.Bytes, rep.Sha256 = size, sum
	body, err := lg.Open()
	if err != nil {
		return giveUp(err)
	}
	up, err := r.deps.Client.UploadJobLog(r.abort, r.taskToken(), r.task.TaskID, r.lease.FencingToken, body, size, sum)
	_ = body.Close()
	err = r.guard(r.scoped(err))
	switch {
	case errors.Is(err, errCredentialRejected):
		return nil, r.credentialRejectedResult()
	case err == nil:
		rep.Uploaded = true
		r.log.Info("task 作业日志已上传", r.kv("bytes", up.Bytes, "sha256", up.Sha256)...)
	case errors.Is(err, errLeaseLost):
		return nil, &Result{TaskID: r.task.TaskID, Outcome: LeaseLost}
	case errors.Is(err, errUnauthorized):
		return nil, &Result{TaskID: r.task.TaskID, Outcome: Unreported, Err: "worker token invalid", IsInfra: true, Unauthorized: true}
	default:
		return giveUp(err)
	}
	return rep, nil
}

// insideDir：path 是否落在目录 root 里面（只按路径字面判断）。判断不了按「在里面」算——调用方用它来拦，宁可拦错。
func insideDir(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// summaryOf 是自报摘要（PROTOCOL §3.7 / §3.13）：带作业结论的任务用 {success, conclusion, result}；
// 其余用 {success, result, tests}。
func summaryOf(outcome *executor.Outcome) map[string]any {
	if outcome.Conclusion != "" {
		return map[string]any{"success": outcome.Conclusion == "success", "conclusion": outcome.Conclusion, "result": outcome.Result}
	}
	return map[string]any{"success": true, "result": outcome.Result, "tests": outcome.Tests}
}

// contextFor 组装执行器拿到的全部通道。
func (r *run) contextFor(ex executor.Executor) *executor.Context {
	// 回环任务接口的令牌（协议 1.1）：外部执行器（实现 FullTokenAccess）拿到完整令牌，权限不受限；
	// 其它执行器只有在认领应答带 task.protocol.task_api 时才拿到接口地址，而且是一枚受限令牌
	apiURL, apiToken, restricted := "", "", false
	if _, full := ex.(executor.FullTokenAccess); full {
		apiURL, apiToken = r.api.URL, r.api.Token
	} else if kinds := r.taskAPIKinds(); len(kinds) > 0 {
		// 受限令牌已经发出（认领应答带 task.protocol.task_api，且至少列了一项认得下的种类）才给接口地址。
		// 令牌对列出的每一种都有效：只列了 ask / return、没列 delegate 的任务同样拿得到
		for _, k := range kinds {
			if tok, ok := r.api.restrictedToken(k); ok {
				apiURL, apiToken, restricted = r.api.URL, tok, true
				break
			}
		}
	}
	c := &executor.Context{
		Task: r.task, Lease: r.lease, Dir: r.dir,
		// 后端包一层：执行器每启动一步，就记下「这个任务启动过作业步骤」（协议 1.3，任务结束后续期一次工位令牌）
		Backend: stepCountingBackend{Backend: r.deps.Backend, ran: &r.ranStep}, Log: r.log, Ctx: r.abort, Cancelled: r.cancelled,
		Report: func(_ context.Context, progress map[string]any) error { return r.report(progress) },
		Fetch:  r.fetch,
		// 内置 actions/checkout 取源码包、远端 uses 动作下载动作包（PROTOCOL §3.15 / §3.13）：都在 host 侧做。
		// 取源码先看认领应答有没有要求直连（PROTOCOL §3.23）：没有要求直连就经控制面转发
		Source:          executor.SourceFetcherFunc(r.fetchSource),
		DownloadArchive: r.downloadArchive,
		Secret:          func(_ context.Context, label string) (string, error) { return r.secret(label) },
		Secrets:         r.repoSecrets,
		AskApproval:     func(_ context.Context, req protocol.AskApprovalBody) error { return r.askApproval(req) },
		LLMKey:          func(_ context.Context) (protocol.LLMKey, error) { return r.llmKey() },
		TaskAPIURL:      apiURL, TaskAPIToken: apiToken, RestrictedToken: restricted, RunnerName: r.deps.RunnerName,
		// 协议 1.1：交还工位的通道、续做的准备、申请审批
		HandedBack: r.handed,
		ResumeFile: r.resumeFile,
		ResumeKind: r.resumeKind,
		RequestApproval: func(_ context.Context, req protocol.RequestApprovalBody) (*protocol.RequestApprovalReply, error) {
			return r.requestApproval(req)
		},
		Unsealed: r.deps.OnStepUnsealed,
	}
	// 宿主通道：执行器交来的步骤与输出写进这个任务的实时记录，开始与结束另外交给 Runner；输出再过一遍日志的脱敏——
	// 执行器已经打过码（ci.actions 与上传的作业日志同一套，ci.job 打码密钥值与接口令牌），这里把任务途中登记过的
	// 令牌（授权、任务级凭据、取源码的限时凭据）也换掉。没有这个通道时不设，执行器的行为不受影响
	if r.deps.Live != nil {
		var onStep func(transcript.StepEvent)
		if r.deps.Live.OnStep != nil {
			onStep = r.deps.Live.OnStep
		}
		c.Live = transcript.NewSink(r.live, onStep, r.log.Redactor().Scrub)
	}
	return c
}

// typeCIActions 是 Actions 作业的任务类型（协议 §3.13）。
const typeCIActions = "ci.actions"

// loadRepoSecrets 把认领响应里属于仓库密钥（标签写成 repo:<仓库 id>:<密钥名>）与环境密钥
// （env:<环境 id>:<密钥名>）的凭证都换成明文，按密钥名收进 r.repoSecrets。只对 ci.actions 的任务做；
// 别的任务类型不会有这样的标签，这里也就什么也不换。
//
// 仓库密钥先换、环境密钥后换：同名的以环境密钥为准（同 GitHub：环境密钥覆盖仓库密钥），与授权范围里的
// 先后无关。
//
// 一次换齐的理由：打码要赶在第一步的输出之前——哪一步会把它打印出来事先说不准。每一次换取控制面都记审计
// （credential.used），授权范围是控制面定的（只有工作流里引用到、而且这个仓库或环境确实有的密钥）。
func (r *run) loadRepoSecrets() error {
	if r.task.Type != typeCIActions {
		return nil
	}
	for _, kind := range []string{"repo", "env"} {
		for _, g := range r.claim.Grants {
			found, _, name, ok := protocol.ParseSecretLabel(g.Label)
			if !ok || found != kind {
				continue
			}
			value, err := r.secret(g.Label)
			if err != nil {
				return err
			}
			r.mu.Lock()
			if r.repoSecrets == nil {
				r.repoSecrets = map[string]string{}
			}
			r.repoSecrets[name] = value
			r.mu.Unlock()
		}
	}
	return nil
}

// secret 用任务的 scoped token 换一个标签的明文（只留在进程内存）；同一个标签只换一次。
func (r *run) secret(label string) (string, error) {
	if r.handedFlag.Load() {
		// 已交还控制面（协议 1.1）：凭证的授权随租约一起撤了，不去碰控制面
		return "", errHandedBack
	}
	r.mu.Lock()
	v, cached := r.secrets[label]
	r.mu.Unlock()
	if cached {
		return v, nil
	}
	var grant *protocol.Grant
	for i := range r.claim.Grants {
		if r.claim.Grants[i].Label == label {
			grant = &r.claim.Grants[i]
			break
		}
	}
	if grant == nil {
		return "", executor.Fail(fmt.Sprintf("凭证标签不在本任务的授权范围：%s（scope=%s）", label, strings.Join(r.task.CredentialsScope, ",")))
	}
	res, err := r.deps.Client.ResolveSecret(r.abort, grant.Token)
	err = r.guard(err)
	if err != nil {
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) {
			return "", err
		}
		return "", executor.Infra("换凭证明文失败：" + errMessage(err))
	}
	if res.Label != label {
		return "", executor.Infra("控制面换回了别的标签的明文")
	}
	r.log.Redactor().Add(res.Value)
	r.mu.Lock()
	r.secrets[label] = res.Value
	r.mu.Unlock()
	return res.Value, nil
}

// askApproval 申请人工审批并等待裁决：这一段只有心跳是通的（任务级回写都 409），
// 靠心跳带回的 task_status 区分「还在等」和「已批准（回 running）」；被拒绝则租约已释放，心跳得到 409。
// 等待期间控制面请求取消（cancel_requested）：不再等审批，按「等待人工审批时任务被取消」收场。
func (r *run) askApproval(req protocol.AskApprovalBody) error {
	if r.handedFlag.Load() {
		return errHandedBack
	}
	asked, err := r.deps.Client.AskApproval(r.abort, r.taskToken(), r.task.TaskID, r.lease.FencingToken, req)
	err = r.guard(r.scoped(err))
	if err != nil {
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) || errors.Is(err, errCredentialRejected) {
			return err
		}
		var pe *protocol.ProtocolError
		if errors.As(err, &pe) {
			return executor.Fail(fmt.Sprintf("申请审批被拒：%s %s", pe.Code, pe.Message))
		}
		return executor.Infra("申请审批失败：" + errMessage(err))
	}
	if asked.Status == "auto_rejected" {
		return executor.Fail(fmt.Sprintf("审批请求被自动拒绝（疑似提示词注入），任务不得继续：%v", asked.InjectionSignals))
	}
	if asked.Status != "pending" {
		return nil
	}
	r.log.Info("task 等待人工审批", r.kv("action", req.Action, "request_id", asked.RequestID)...)
	for {
		if err := sleepCtx(r.abort, r.deps.HeartbeatInterval); err != nil {
			return err
		}
		hb, err := r.deps.Client.Heartbeat(r.abort, r.deps.Token(), protocol.HeartbeatBody{
			TaskID: &r.task.TaskID, FencingToken: &r.lease.FencingToken, RunningTasks: 1, Available: r.workerAvailable(),
		})
		if err == nil {
			// 等审批期间的心跳同样可能带一张新的任务级凭据
			r.rotateCredential(hb.TaskCredential)
		}
		err = r.guard(err)
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) {
			return err
		}
		if err != nil {
			r.log.Warn("task 等待审批期间心跳未送达", r.kv("error", errMessage(err))...)
			continue
		}
		if hb.TaskStatus != nil && *hb.TaskStatus == "cancel_requested" {
			r.requestCancel()
			return &executor.Failure{Msg: "等待人工审批时任务被取消", Detail: map[string]any{"cancelled": true}}
		}
		if hb.TaskStatus != nil && *hb.TaskStatus == "running" {
			r.log.Info("task 审批通过，继续执行", r.kv("request_id", asked.RequestID)...)
			return nil
		}
		if hb.TaskStatus != nil && protocol.IsHandedBackStatus(*hb.TaskStatus) {
			// 协议 1.1：等审批期间任务被交还控制面（等子任务 / 等回答 / 等着续做），不再等了
			r.handBack("approval-wait:" + *hb.TaskStatus)
			return errHandedBack
		}
	}
}

func (r *run) llmKey() (protocol.LLMKey, error) {
	if r.handedFlag.Load() {
		return protocol.LLMKey{}, errHandedBack
	}
	k, err := r.deps.Client.LLMKey(r.abort, r.taskToken(), r.task.TaskID, r.lease.FencingToken)
	err = r.guard(r.scoped(err))
	if err != nil {
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) || errors.Is(err, errCredentialRejected) {
			return protocol.LLMKey{}, err
		}
		var pe *protocol.ProtocolError
		if errors.As(err, &pe) && pe.Status == 403 {
			return protocol.LLMKey{}, executor.Fail("模型预算已超限，拿不到 key：" + pe.Code)
		}
		return protocol.LLMKey{}, executor.Infra("取模型 key 失败：" + errMessage(err))
	}
	r.log.Redactor().Add(k.Key)
	// 记下取到的模型 key：任务结束时从脱敏表里移除（见 forgetKeys）
	r.mu.Lock()
	r.keys = append(r.keys, k.Key)
	r.mu.Unlock()
	return *k, nil
}

// forgetKeys 在任务结束时把这个任务取到的模型 key 从日志脱敏表里移除：它们随任务作废，留着只会让脱敏表
// 随着任务数不断变大。同一个值还有别的任务在用的时候（同一个租户的 key）脱敏表按登记次数留着它。
func (r *run) forgetKeys() {
	r.mu.Lock()
	keys := r.keys
	r.keys = nil
	r.mu.Unlock()
	r.deps.Log.Redactor().Forget(keys...)
}

// artifact 是准备上传的产物文件：文件已经打开、读位置在开头，字节数与摘要都算好了（见 openArtifact）。
type artifact struct {
	f    *os.File
	dir  *isolation.TaskDir // 产物所在的任务目录（重新打开时经它的根句柄）
	rel  string             // 产物相对任务目录的路径
	size int64
	sum  string
}

func (a *artifact) Read(p []byte) (int, error) { return a.f.Read(p) }
func (a *artifact) Close() error               { return a.f.Close() }

// reopen 再打开同一个文件，给出一份从头读的流：复用的连接在请求还没有写出去时断了，客户端要靠它换一条连接重发。
// 经任务目录的根句柄再打开：第一次打开之后作业把产物换成了指向任务目录之外的链接，重发时也不会去读别处的文件。
// 打不开时按 artifactOpenFailure 给出作业的失败（上传那头据此按作业失败收场，不按上传出错）。
func (a *artifact) reopen() (io.Reader, error) {
	f, err := a.dir.OpenFile(a.rel)
	if err != nil {
		return nil, artifactOpenFailure(a.dir, err, a.rel)
	}
	return f, nil
}

// openArtifact 打开任务目录下的产物，算出字节数与摘要，供边读边发送。
//
// 摘要要放在请求头里、先于正文发出，所以文件读两遍：一遍算摘要，一遍发送。两遍之间文件被改写的话，
// 控制面按摘要对不上拒绝这次上传。越界、不存在、不是文件、超过上限都拒绝；打开之后文件还在变大（作业还没写完）的，
// 读到上限之外就停，同样按超过上限处理，不跟着无限读。
func openArtifact(dir *isolation.TaskDir, rel string, max int64) (*artifact, error) {
	if _, err := resolveInside(dir, rel); err != nil {
		return nil, executor.Fail("产物路径非法：" + err.Error())
	}
	// 经任务目录的根句柄打开，确认是普通文件：作业把产物换成了指向任务目录之外的链接时，不读宿主机上的文件
	f, err := dir.OpenFile(rel)
	if err != nil {
		return nil, artifactOpenFailure(dir, err, rel)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, max+1))
	switch {
	case err != nil:
		_ = f.Close()
		return nil, err
	case n > max:
		_ = f.Close()
		return nil, executor.Fail(fmt.Sprintf("产物超过大小上限 %d 字节：%s", max, rel))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &artifact{f: f, dir: dir, rel: rel, size: n, sum: hex.EncodeToString(h.Sum(nil))}, nil
}

// artifactOpenFailure：经根句柄打开产物失败之后的原因（都是作业的失败，不是基础设施错误）。
// 文件不在了、路径不对：作业没有产出声明的文件；经符号链接指向了任务目录之外、不是普通文件：说明是哪个路径，
// 不带链接目标在宿主机上的路径；任务目录被移走或换成了符号链接：同样说明。
func artifactOpenFailure(dir *isolation.TaskDir, err error, rel string) error {
	switch {
	case errors.Is(err, isolation.ErrTaskDirMoved):
		return executor.Fail("任务目录在任务进行中被移走或替换成了符号链接，读不了产物：" + rel)
	case errors.Is(err, isolation.ErrTaskDirClosed):
		return executor.Fail("产物所在的任务目录已经收尾，读不了产物：" + rel)
	}
	var pe *isolation.TaskPathError
	if errors.As(err, &pe) {
		return executor.Fail("声明的产物路径读不了：" + pe.Error())
	}
	return executor.Fail("作业没有产出声明的文件：" + rel)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func mergeMaps(base map[string]any, extra map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func toAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
