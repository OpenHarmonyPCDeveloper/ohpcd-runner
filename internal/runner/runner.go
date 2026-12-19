// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

// Package runner：工位主循环——注册 / 续租 / 认领 / 并发槽位 / 退避 / 关停。
//
// 节拍（真机调出来的）：
//   - 启动先报到一次（available=true），否则控制面要等一个心跳周期才知道工位活着；
//   - 空闲心跳独立节拍：不管有没有空槽都按节拍发（满载时 available=false），工位活着这件事不只靠任务心跳；
//   - 认领前先看令牌：进了续期窗口就先续，再拿新令牌去认领（PROTOCOL §3.12，不需要票据）；
//   - 槽位空出来立刻报到并认领，不等轮询；
//   - 工位令牌剩余有效期不足 renew_before_sec 时在心跳节拍上续期；
//   - 退避 1s → 60s 带抖动；401 清身份后用票据重新注册，没票据就退出（退出码 5）让宿主补票据；
//   - 工位级心跳带 runner_version 与 cleaning（PROTOCOL §3.25）；有任务目录没能清掉时工位处于
//     「清理未完成」，不认领新任务，隔一段时间再清（见 cleanup.go）。
//
// 认领：一轮认领在独立的协程里跑，主循环只管收「下一次等多久」。开着长轮询时
// 一次认领请求会在控制面挂到有任务为止（缺省最多 10 秒，PROTOCOL §3.2 的 wait_ms），这段时间里
// 心跳节拍、令牌续期、槽位空出都由主循环照常处理。控制面不支持长轮询时应答里没有 claim_wait_ms，
// 工位按 PollInterval 定时轮询，与不开长轮询时一样。
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/task"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

var (
	// ErrNeedTicket：没有可用身份、也没有一次性票据（退出码 5）——宿主放一张票据再重启。
	ErrNeedTicket = errors.New("需要注册票据")
	// ErrTaskFailed：--once 模式下任务以失败收场（退出码 1）。
	ErrTaskFailed = errors.New("任务失败")
	// ErrInfra：基础设施问题——没上报成功 / 排空超时 / 控制面不可达（退出码 3）。
	ErrInfra = errors.New("基础设施错误")
	// ErrIdentityChannel：身份通道断开（退出码 6）。手上的任务跑完并上报之后退出，由工位应用重新启动。
	ErrIdentityChannel = errors.New("身份通道断开")
)

const (
	defaultDrain     = 30 * time.Second
	minHB, maxHB     = time.Second, 5 * time.Minute
	defaultHB        = 45 * time.Second
	fetchHardCap     = 256 << 20
	identityFreshFor = 30 * time.Second
	// defaultRenewBefore：服务端没给 renew_before_sec 时的续期窗口（与控制面缺省值一致）。
	defaultRenewBefore = 6 * time.Hour
	// longPollPause：长轮询等满了仍然没有任务时，两次认领之间的最小间隔——给控制面留一点喘息，别贴着发。
	longPollPause = 100 * time.Millisecond
	// renewTaskEvery：任务结束后的续期至少隔这么久一次（同一个工位一分钟内最多一次）。
	renewTaskEvery = time.Minute
	// renewRequestTimeout：任务结束后的续期请求的时限。
	renewRequestTimeout = 15 * time.Second
	// HostHeartbeatInterval：主循环隔多久给宿主应用报一次心跳（heartbeat 事件；Options.HeartbeatEvery 没填时的值）。
	// GitHub 任务来源的取任务循环报心跳用同一个间隔。
	HostHeartbeatInterval = 30 * time.Second
)

// controlDownAfter：控制面调用连续失败满这么久，才发 control_unreachable 告诉宿主。偶发的一次失败下一次就成功了，
// 不必惊动宿主；写成变量只是为了让测试能调短。
var controlDownAfter = 30 * time.Second

// Event 是工位的状态变化（宿主集成用：`ohpcd-runner run --events` 把它逐行打到 stdout）。
type Event struct {
	Event     string    `json:"event"` // registered | ready | heartbeat | token_renewed | task_started | step_started | step_finished | task_finished | cleanup_pending | cleanup_set_aside | cleanup_finished | auth_lost | seal_unavailable | identity_channel_closed | control_unreachable | control_reachable | github_unreachable | github_reachable | duplicate_task | stopped
	At        time.Time `json:"at"`
	WorkerID  string    `json:"worker_id,omitempty"`
	Hostname  string    `json:"hostname,omitempty"`
	Isolation string    `json:"isolation,omitempty"`
	TaskID    string    `json:"task_id,omitempty"`
	TaskType  string    `json:"task_type,omitempty"`
	Outcome   string    `json:"outcome,omitempty"`
	IsInfra   bool      `json:"is_infra,omitempty"`
	Error     string    `json:"error,omitempty"`
	// Conclusion：task_finished 事件里的作业结论（只有带作业结论的任务才有，PROTOCOL §3.13：success / failure / timed_out /
	// cancelled）。结果已交给控制面的任务，不论作业成败，outcome 都是 reported；作业本身成没成功，宿主要看这一项。
	Conclusion string `json:"conclusion,omitempty"`
	// ExpiresAt：token_renewed 事件里的新到期时间。
	ExpiresAt string `json:"expires_at,omitempty"`
	// Attempts / FailedFor：control_unreachable 事件里 Attempts 是到那一刻连续失败的次数；control_reachable 事件里两项分别是
	// 恢复之前连续失败了多少次、持续了多久。宿主拿它们告诉值班的工位用户「连不上控制面」是从什么时候开始的。
	// GitHub 任务来源的 github_unreachable / github_reachable 事件（github run --events）用的也是这两项。
	Attempts  int    `json:"attempts,omitempty"`
	FailedFor string `json:"failed_for,omitempty"`
	// Step / Reason：seal_unavailable 事件（某个作业步骤没能装上系统调用过滤）里的步骤名与原因。
	Step   string `json:"step,omitempty"`
	Reason string `json:"reason,omitempty"`
	// JobName：GitHub 任务来源（github run --events）的 task_started / task_finished 事件里，GitHub 上显示的作业名。
	JobName string `json:"job_name,omitempty"`
	// Cleaned / CleanError：task_finished 事件里的 cleaned（PROTOCOL §3.25）：工位上有没有留下这个任务的目录。
	// false 时工位随之进入「清理未完成」（紧接着有 cleanup_pending 事件），CleanError 是没能清掉的原因；清干净了不带原因。
	// 交还控制面、没有上报结果的任务同样有 cleaned。
	Cleaned *bool `json:"cleaned,omitempty"`
	// CleanError 也是 cleanup_pending、cleanup_set_aside 事件里的字段：这一项没能清掉的原因。
	CleanError string `json:"clean_error,omitempty"`
	// Path：cleanup_pending、cleanup_set_aside 事件里没清掉的目录（宿主侧的路径）。
	Path string `json:"path,omitempty"`
	// MovedTo：cleanup_set_aside 事件里那个目录被改名挪到一边之后的新路径（isolation.SetAside）。
	MovedTo string `json:"moved_to,omitempty"`
	// 下面是任务的信息（task_started 事件；来源没有给出的项不带）。Source 是任务来源（control_plane / github）；
	// Repository、Workflow、RunID、RunNumber、RunAttempt、EventName、Ref、SHA 是这次运行的仓库、工作流、运行编号与次数、
	// 触发事件、分支与提交；RunURL 是能打开这次运行的地址（目前只有 GitHub 任务来源给出）；StepsTotal 是步骤总数。
	Source     string `json:"source,omitempty"`
	Repository string `json:"repository,omitempty"`
	Workflow   string `json:"workflow,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	RunNumber  int    `json:"run_number,omitempty"`
	RunAttempt int    `json:"run_attempt,omitempty"`
	EventName  string `json:"event_name,omitempty"`
	Ref        string `json:"ref,omitempty"`
	SHA        string `json:"sha,omitempty"`
	RunURL     string `json:"run_url,omitempty"`
	StepsTotal int    `json:"steps_total,omitempty"`
	// StepIndex / DurationMS：step_started / step_finished 事件里的步骤序号与这一步用了多久（毫秒，step_finished 才有）；
	// Step 是步骤的显示名，Conclusion（step_finished 才有）是这一步的结论（success / failure / cancelled / timed_out）。
	StepIndex  *int  `json:"step_index,omitempty"`
	DurationMS int64 `json:"duration_ms,omitempty"`
	// Always：这一类事件不带 --events 也打到标准输出（见 cmd/ohpcd-runner 的 assemble）：宿主要据此在界面上提示的那些——
	// 某个作业步骤没能装上系统调用过滤、身份通道关了、清理未完成（进入、挪到一边、退出）。
	Always bool `json:"-"`
	// IntervalMS：heartbeat 事件里的发送间隔（毫秒）。宿主应用按它计算多久收不到下一条算 Runner 卡住。
	IntervalMS int64 `json:"interval_ms,omitempty"`
}

// Options 是组装一个 Runner 要的全部组件；New 检查其中必填的几项。
type Options struct {
	Cfg       *config.Config
	Store     secrets.Store
	Backend   isolation.Backend
	Client    *protocol.Client
	Executors map[string]executor.Executor
	Log       *logx.Logger
	// Ticket 返回一次性票据；没有返回 ("", nil)。
	Ticket func() (string, error)
	// AfterRegister 注册成功、身份落盘之后调用（可为空）：宿主用它收尾，比如删掉用过的票据文件。
	AfterRegister func()
	// OnEvent 可为空。
	OnEvent func(Event)
	// Drain 关停时等在跑任务的上限；0 = 30s。
	Drain time.Duration
	// Stderr：需要重新登记工位的原因除了写日志，也写一行到这里（可为空：不写）。
	Stderr io.Writer
	// Stale：启动清扫（isolation.WorkspaceBackend.SweepStale）删了却仍然在的项（PROTOCOL §3.25）。
	// Runner 就绪之后把它们记进「清理未完成」的名单：清掉之前不认领新任务，隔一段时间再清。可为空。
	Stale []isolation.SweepLeft
	// CleanupRetryEvery：处于「清理未完成」时，隔多久把没清掉的目录再清一次；<= 0 取缺省的 30 秒。测试可以改小。
	CleanupRetryEvery time.Duration
	// HeartbeatEvery：主循环隔多久给宿主应用报一次心跳（heartbeat 事件）；<= 0 取 HostHeartbeatInterval。测试可以改小。
	HeartbeatEvery time.Duration
}

// Status 是工位当前状态的快照（`ohpcd-runner status`）。
type Status struct {
	Version        string   `json:"version"`
	Protocol       string   `json:"protocol"`
	ControlURL     string   `json:"control_url"`
	Registered     bool     `json:"registered"`
	NeedsRegister  bool     `json:"needs_register"`
	Reason         string   `json:"reason,omitempty"` // 需要重新注册的原因
	WorkerID       string   `json:"worker_id,omitempty"`
	TenantID       string   `json:"tenant_id,omitempty"`
	Hostname       string   `json:"hostname"`
	OS             string   `json:"os,omitempty"`
	IsolationLevel string   `json:"isolation_level,omitempty"`
	Backend        string   `json:"backend,omitempty"`
	TaskTypes      []string `json:"task_types"`
	Capabilities   []string `json:"capabilities"`
	MaxConcurrent  int      `json:"max_concurrent"`
	Running        []string `json:"running"`
	ExpiresAt      string   `json:"expires_at,omitempty"`
	TokenTTL       string   `json:"token_ttl,omitempty"`
	StateDir       string   `json:"state_dir"`
}

// Runner 是工位的主循环：登记与续期、认领任务、执行并上报。一个进程里只运行一个。
type Runner struct {
	opt  Options
	cfg  *config.Config
	log  *logx.Logger
	bo   backoff
	kick chan struct{}

	mu       sync.Mutex
	identity *secrets.Identity
	fatal    error
	running  map[string]bool
	onceRes  *task.Result

	slots   chan struct{}
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc
	drained bool

	// lastRenew 上一次续期成功的时刻（mu 保护）：刚续成就先不动，免得每轮认领都换一把令牌
	lastRenew time.Time
	// lastTaskRenew 上一次「任务结束后的续期」的时刻（mu 保护）：同一个工位 renewTaskEvery 内最多一次。
	lastTaskRenew time.Time
	// ctrlFailSince / ctrlFailures / ctrlDown：控制面调用这一轮连续失败的起点与次数，以及「连不上控制面」是否已经告诉过宿主
	// （mu 保护）。成功一次就清零；见 controlOK 与 controlFailed。
	ctrlFailSince time.Time
	ctrlFailures  int
	ctrlDown      bool
	// reregMu 把「清除身份、重新登记」与两种续期串行化：authLost、续期检查、任务结束后的续期都受它保护，
	// 续期不会和「清除身份、重新登记」同时进行；并发的 401 也只会有一个调用去重新登记。
	reregMu sync.Mutex

	// 清理未完成（见 cleanup.go）：leftovers 是没清掉的任务目录（mu 保护），名单不空时工位不认领新任务；
	// cleaningSince 是进入这个状态的时刻，退出时事件里报它持续了多久。
	leftovers     []*leftover
	cleaningSince time.Time
}

// New 按 Options 组装 Runner。缺必要组件时返回配置错误，这时还没有登记，也没有开始认领；登记与主循环由 Run 启动。
func New(opt Options) (*Runner, error) {
	switch {
	case opt.Cfg == nil, opt.Store == nil, opt.Backend == nil, opt.Client == nil, opt.Log == nil:
		return nil, fmt.Errorf("%w：Runner 缺少必要组件", config.ErrConfig)
	}
	if opt.Executors == nil {
		opt.Executors = map[string]executor.Executor{}
	}
	if opt.Drain <= 0 {
		opt.Drain = defaultDrain
	}
	return &Runner{
		opt: opt, cfg: opt.Cfg, log: opt.Log,
		kick:    make(chan struct{}, 1),
		running: map[string]bool{},
		slots:   make(chan struct{}, opt.Cfg.MaxConcurrent),
	}, nil
}

// Register 显式注册一次（`register` 子命令 / 身份失效后内部调用）。
func (r *Runner) Register(ctx context.Context) error { return r.register(ctx) }

// Run 跑主循环直到 ctx 取消；关停时排空在跑的任务。
func (r *Runner) Run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	r.ctx, r.cancel = ctx, cancel
	defer cancel()

	if err := r.ensureIdentity(ctx); err != nil {
		return err
	}
	r.maybeRenew(ctx) // 令牌已在续期窗口里（设备关了一夜再开）：不等第一个心跳节拍
	if fatal := r.fatalErr(); fatal != nil {
		return fatal
	}
	r.emit(Event{Event: "ready"})
	// 宿主心跳：主循环一转起来先报一次，之后每转到这个节拍报一次。宿主应用超过几拍收不到就按卡死处理，所以心跳只由
	// 主循环自己报——主循环卡住时这一拍也报不出去；另起协程按时报的话，卡住了宿主应用也发现不了。
	beatEvery := r.heartbeatEvery()
	beat := time.NewTicker(beatEvery)
	defer beat.Stop()
	r.emit(Event{Event: "heartbeat", IntervalMS: beatEvery.Milliseconds()})
	// 启动清扫没删掉的项：工位从现在起处于「清理未完成」，清掉之前不认领新任务
	r.adoptStale(r.opt.Stale)
	// 启动先报到（上一步留下的项在这一拍里就是 cleaning=true、available=false）
	r.idleHeartbeat(ctx)
	r.sweepTranscripts()

	poll := time.NewTimer(0) // 立即先领一次
	defer poll.Stop()
	hb := time.NewTicker(r.hbInterval())
	defer hb.Stop()
	// 处于「清理未完成」时，按这个节拍把没清掉的目录再清一次（名单是空的时这个节拍什么都不做）
	recheck := time.NewTicker(r.cleanupEvery())
	defer recheck.Stop()
	// 一轮认领在独立协程里跑（长轮询时一次请求会挂到有任务为止）：round 非空 = 正在进行，
	// 协程把「下一次等多久」送进这个通道；kicked = 认领进行中又有槽位空出，这一轮一结束就立刻再领。
	var (
		round     chan time.Duration
		roundStop context.CancelFunc
		kicked    bool
	)
	for {
		select {
		case <-ctx.Done():
			if fatal := r.fatalErr(); fatal != nil {
				return fatal // 自己取消的：致命错误，任务已在中止
			}
			return r.drain()
		case <-beat.C:
			r.emit(Event{Event: "heartbeat", IntervalMS: beatEvery.Milliseconds()})
		case <-hb.C:
			// 满载时也要发（available=false）、也要续：工位活着、在跑的任务能回写，都靠这一拍
			r.maybeRenew(ctx)
			r.idleHeartbeat(ctx)
		case <-recheck.C:
			if r.retryLeftovers() {
				// 没清掉的目录都清掉了：先报一次到（控制面认领前先看 available 标志，清理期间它一直是 false），
				// 再立刻试着认领。在途的认领不打断，它回来马上补一轮
				r.idleHeartbeat(ctx)
				if round != nil {
					kicked = true
				} else {
					resetTimer(poll, 0)
				}
			}
		case <-r.kick:
			if r.free() > 0 {
				r.idleHeartbeat(ctx)
			}
			if round != nil {
				// 不打断在途的认领：它可能刚好领到了任务，掐断会让那个任务白白等到租约过期。
				// 它本来就在替空槽等任务，等它回来马上补一轮
				kicked = true
			} else {
				resetTimer(poll, 0)
			}
		case <-poll.C:
			if r.channelBroken() {
				// 身份通道断了：不再认领新任务，等手上的任务跑完并上报之后退出
				return r.exitChannelClosed()
			}
			// 处于「清理未完成」时不认领：等没清掉的目录清掉（recheck 节拍），那时会立刻补一轮
			if round == nil && r.free() > 0 && !r.cleaning() {
				round, roundStop = r.startRound(ctx)
			} else {
				resetTimer(poll, r.cfg.PollInterval)
			}
		case d := <-round:
			roundStop()
			round, roundStop = nil, nil
			if kicked {
				kicked, d = false, 0
			}
			resetTimer(poll, d)
		}
	}
}

// startRound 起一轮认领：认领跑在独立协程里，ctx 取消（关停）时请求跟着中断。
func (r *Runner) startRound(ctx context.Context) (chan time.Duration, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	ch := make(chan time.Duration, 1) // 带缓冲：关停后没人收结果，协程也不会卡住
	go func() { ch <- r.claimRound(cctx) }()
	return ch, cancel
}

// exitChannelClosed：身份通道断开之后收尾——等在跑的任务结束并上报，然后返回退出码 6 对应的错误。
func (r *Runner) exitChannelClosed() error {
	r.log.Warn("身份通道已断开：不再认领新任务，等手上的任务结束并上报后退出")
	// 身份通道断开是宿主必须知道的事：不带 --events 也写到标准输出（与 README、PROTOCOL 的说明一致）
	r.emit(Event{Event: "identity_channel_closed", Always: true})
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
		return fmt.Errorf("%w：手上的任务已结束", ErrIdentityChannel)
	case <-time.After(r.opt.Drain):
		return fmt.Errorf("%w：等手上的任务结束超过 %s，仍有任务在跑", ErrIdentityChannel, r.opt.Drain)
	case <-r.ctx.Done():
		// 关停信号也到了：按关停处理（同样是等任务结束）
		return r.drain()
	}
}

// channelBroken：身份通道模式下的通道是否已经断开（文件模式的存储没有通道，恒为 false）。
func (r *Runner) channelBroken() bool {
	b, ok := r.opt.Store.(interface{ Broken() bool })
	return ok && b.Broken()
}

// channelMode：身份是不是经身份通道保管的（而不是状态目录里的文件）。
func (r *Runner) channelMode() bool {
	_, ok := r.opt.Store.(interface{ Broken() bool })
	return ok
}

// drain：等在跑的任务把失败报出去（它们看到 Signal 已取消会按基础设施错误退回），最多等 Drain。
func (r *Runner) drain() error {
	r.mu.Lock()
	once := r.onceRes
	r.mu.Unlock()
	if fatal := r.fatalErr(); fatal != nil {
		return fatal
	}
	if r.cfg.Once {
		if once == nil {
			return fmt.Errorf("%w：--once 没有领到任务", ErrInfra)
		}
		switch once.Outcome {
		case task.Reported:
			if once.Conclusion != "" && once.Conclusion != "success" {
				// 任务跑完了但作业没成功（Actions 作业的结论不是 success）也算失败：手工 --once 跑的人看的是退出码
				return fmt.Errorf("%w：作业结论 %s（任务已完成，作业没成功）", ErrTaskFailed, once.Conclusion)
			}
			return nil
		case task.Failed:
			if once.IsInfra {
				return fmt.Errorf("%w：%s", ErrInfra, once.Err)
			}
			return fmt.Errorf("%w：%s", ErrTaskFailed, once.Err)
		case task.HandedBack:
			// 任务已交还控制面（协议 1.1：向人提问 / 申请审批 / 交还工位）：这一趟到此为止，不算失败。
			// 之后的续做是另一次认领
			return nil
		default:
			return fmt.Errorf("%w：%s（%s）", ErrInfra, once.Outcome, once.Err)
		}
	}
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
		r.emit(Event{Event: "stopped"})
		return nil
	case <-time.After(r.opt.Drain):
		r.emit(Event{Event: "stopped", Error: "排空超时"})
		return fmt.Errorf("%w：关停排空超过 %s，仍有任务在跑", ErrInfra, r.opt.Drain)
	}
}

/* ───────── 身份 ───────── */

// fingerprint 是登记参数的指纹：任一项变了，控制面那边的登记就过时了。
//
// 参与计算的是：主机名、OS、本工位讲的协议版本（protocol.Version13）、隔离级别、登记的任务类型（排序）、
// 能力（排序）、并发上限；用 "|" 拼起来做 sha256，取前 8 字节的十六进制。
// 协议版本一升级，所有工位的指纹都会变——于是升级后的第一次启动会重新注册，把 protocol_version 报给控制面。
// 指纹只在本机用（判断「登记是不是过时了」），不参与控制面对工位的识别：那边按租户加主机名认工位，
// 同一主机名重新注册还是原来那个工位编号。
func (r *Runner) fingerprint() string {
	parts := []string{r.cfg.Hostname, r.cfg.OS, protocol.Version13, r.opt.Backend.Level(),
		strings.Join(sorted(r.cfg.RegisteredTaskTypes()), ","), strings.Join(sorted(r.cfg.Capabilities), ","),
		fmt.Sprint(r.cfg.MaxConcurrent)}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:8])
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// endpoint 是现在配置的控制面地址（协议、主机、端口），用来与身份记录里的比较。
func (r *Runner) endpoint() string { return protocol.EndpointOf(r.cfg.BaseURL) }

// shownEndpoint 是写进日志与报错里的控制面地址写法：路径、查询串、片段照配置写，地址里如果有用户信息（旧的身份记录里存着
// 带用户名或口令的地址）去掉（见 protocol.Redacted）；没有记录时说明没有记录，地址解析不了时只说无法识别，不照抄。
func shownEndpoint(e string) string {
	if e == "" {
		return "（没有记录）"
	}
	if shown := protocol.Redacted(e); shown != "" {
		return shown
	}
	return "（无法识别的地址）"
}

// NeedsRegister 判断保存的身份现在还能不能用；不能就给出原因。
func (r *Runner) NeedsRegister() (bool, string) {
	id, err := r.opt.Store.Load()
	switch {
	case err != nil:
		return true, "身份文件不可用：" + err.Error()
	case id == nil:
		return true, "尚未注册"
	case !protocol.SameEndpoint(id.ControlEndpoint, r.endpoint()):
		// 改了控制面地址之后，不能把原来那个控制面签发的工位令牌发给新的地址。旧记录没有这一项，同样按不一致处理。
		// 比较不分大小写、不看末尾斜杠与缺省端口（见 protocol.EndpointOf）：只是写法不同的同一个地址不算变了
		return true, "控制面地址与登记时不一致（身份记录里是 " + shownEndpoint(id.ControlEndpoint) + "，现在是 " + r.endpoint() +
			"）：保存的工位身份不再使用，重新登记"
	case id.Version != protocol.Version13:
		// 协议 1.1 的规则：这份登记信息是旧版本的 Runner 登记的，控制面还不知道本工位讲的新版本。重新注册（同一主机名
		// 重复注册即更新，工位编号不变）。旧版本没有记下协议版本时按「未记录」说明
		old := id.Version
		if old == "" {
			old = "（未记录）"
		}
		return true, "本工位讲的协议版本变了（登记时为 " + old + "，现在是 " + protocol.Version13 + "）：重新注册，让控制面知道"
	case id.RegFingerprint != r.fingerprint():
		return true, "登记参数已变化（主机名 / OS / 协议版本 / 隔离级别 / 任务类型 / 能力 / 并发）"
	case id.TTL() <= identityFreshFor:
		if id.TTL() > 0 {
			// 没过期就还能续期（§3.12）：启动时先续，续不上才需要票据
			return true, "工位令牌即将过期（" + id.ExpiresAt + "）：启动时先续期，续不上才需要票据"
		}
		return true, "工位令牌已过期（" + id.ExpiresAt + "）"
	}
	return false, ""
}

func (r *Runner) ensureIdentity(ctx context.Context) error {
	ok, reason := r.NeedsRegister()
	if !ok {
		id, _ := r.opt.Store.Load()
		r.setIdentity(id)
		r.log.Info("工位身份有效", "worker_id", id.WorkerID, "expires_at", id.ExpiresAt)
		return nil
	}
	id, _ := r.opt.Store.Load()
	if id != nil && !protocol.SameEndpoint(id.ControlEndpoint, r.endpoint()) {
		// 控制面地址变了，原来那个控制面签发的身份不再使用。
		// 文件模式：把身份文件改名留底（只留最近一份），不加载它的令牌。
		// 通道模式：不使用取出的身份，也不调用 clear（那是原来那个控制面的身份，留在工位应用里不动）；
		// 下面的重新登记会向工位应用要票据。
		reason = "控制面地址变了（身份记录里是 " + shownEndpoint(id.ControlEndpoint) + "，现在是 " + r.endpoint() +
			"），保存的工位身份不加载，重新登记"
		if as, ok := r.opt.Store.(secrets.AsideStore); ok {
			if err := as.Aside(); err != nil {
				r.log.Warn("旧的身份文件改名留底失败", "error", err.Error())
			}
		}
	}
	r.needRegister(reason)
	// 令牌只剩最后 30 秒（设备恰好在续期窗口里重启）：续期不需要票据，先试它；续不上再走注册。
	// 只对现在这个控制面签发、登记参数没变的身份这么做
	if id, err := r.opt.Store.Load(); err == nil && id != nil && id.TTL() > 0 && id.RegFingerprint == r.fingerprint() && protocol.SameEndpoint(id.ControlEndpoint, r.endpoint()) {
		r.setIdentity(id)
		r.maybeRenew(ctx)
		if fatal := r.fatalErr(); fatal != nil {
			return fatal
		}
		if ok, _ := r.NeedsRegister(); !ok {
			return nil
		}
	}
	return r.register(ctx)
}

// needRegister：决定重新登记工位时，把原因写进日志和标准错误（任何时候决定重新登记都经过这里）。
func (r *Runner) needRegister(reason string) {
	reason = r.log.Redactor().Scrub(reason)
	r.log.Warn("需要重新登记工位：" + reason)
	if r.opt.Stderr != nil {
		fmt.Fprintln(r.opt.Stderr, "需要重新登记工位："+reason)
	}
}

func (r *Runner) setIdentity(id *secrets.Identity) {
	r.mu.Lock()
	r.identity = id
	r.mu.Unlock()
	if id != nil {
		r.log.Redactor().Add(id.WorkerToken)
	}
}

func (r *Runner) token() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.identity == nil {
		return ""
	}
	return r.identity.WorkerToken
}

func (r *Runner) hbInterval() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.identity == nil || r.identity.HeartbeatIntervalSec <= 0 {
		return defaultHB
	}
	d := time.Duration(r.identity.HeartbeatIntervalSec * float64(time.Second))
	if d < minHB {
		return minHB
	}
	if d > maxHB {
		return maxHB
	}
	return d
}

// heartbeatEvery 是主循环给宿主应用报心跳（heartbeat 事件）的间隔：Options.HeartbeatEvery，没填取 HostHeartbeatInterval。
func (r *Runner) heartbeatEvery() time.Duration {
	if r.opt.HeartbeatEvery > 0 {
		return r.opt.HeartbeatEvery
	}
	return HostHeartbeatInterval
}

// taskHeartbeat 是任务级心跳的节拍：工位级节拍、租约 TTL 的三分之一、配置的任务心跳上限（协议 1.1，缺省 10 秒，
// OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS）三者取小——租约比三个心跳还短时按租约走，否则丢一次心跳就该被控制面回收；
// 控制面给了更短的工位级节拍就按控制面的来。下限 1 秒。max <= 0（没有经过 Validate 的配置）按缺省的 10 秒走：
// 这个上限是协议 1.1 对控制面的承诺（取消请求靠任务心跳带回），不能因为漏了配置就失效。
func taskHeartbeat(workerHB time.Duration, leaseTTLSec float64, max time.Duration) time.Duration {
	if max <= 0 {
		max = time.Duration(config.DefaultTaskHeartbeatSeconds) * time.Second
	}
	if leaseTTLSec > 0 {
		if d := time.Duration(leaseTTLSec * float64(time.Second) / 3); d < workerHB {
			workerHB = d
		}
	}
	if max < workerHB {
		workerHB = max
	}
	if workerHB < minHB {
		return minHB
	}
	return workerHB
}

func (r *Runner) register(ctx context.Context) error {
	ticket := ""
	var err error
	if r.opt.Ticket != nil {
		ticket, err = r.opt.Ticket()
		if err != nil {
			return fmt.Errorf("%w：读取注册票据失败：%v", ErrNeedTicket, err)
		}
	}
	if ticket == "" {
		if r.channelBroken() || r.channelMode() {
			return fmt.Errorf("%w：工位应用没有经身份通道给出一次性票据", ErrNeedTicket)
		}
		return fmt.Errorf("%w：没有一次性票据（--ticket-file / OHPCD_RUNNER_TICKET）", ErrNeedTicket)
	}
	// 票据与工位令牌一样登记进日志脱敏表：登记过程中它可能出现在错误信息里（控制面拒绝时的说明、读取失败的报错）。
	// 用过之后不注销——每次登记只多一条，留着没有坏处
	r.log.Redactor().Add(ticket)
	r.log.Info("注册工位", "hostname", r.cfg.Hostname, "os", r.cfg.OS, "isolation_level", r.opt.Backend.Level(),
		"task_types", strings.Join(r.cfg.RegisteredTaskTypes(), ","))
	reg, err := r.opt.Client.Register(ctx, protocol.RegisterBody{
		TicketSecret:      ticket,
		Hostname:          r.cfg.Hostname,
		OS:                r.cfg.OS,
		Capabilities:      r.cfg.Capabilities,
		MaxConcurrentTask: r.cfg.MaxConcurrent,
		Version:           version.Version,
		// protocol_version（PROTOCOL §3.1）：本二进制发 "1.3"（协议 1.3：按任务的短期凭据）；
		// 不带按 1.0 理解。version 是二进制版本
		ProtocolVersion: protocol.ProtocolVersion13,
		IsolationLevel:  r.opt.Backend.Level(),
		TaskTypes:       r.cfg.RegisteredTaskTypes(),
	})
	if err != nil {
		if protocol.IsUnauthorized(err) {
			return fmt.Errorf("%w：票据被控制面拒绝（%s）", ErrNeedTicket, protocol.ErrMessage(err))
		}
		return fmt.Errorf("%w：注册请求失败：%s", ErrInfra, protocol.ErrMessage(err))
	}
	r.controlOK()
	id := &secrets.Identity{
		WorkerID: reg.WorkerID, TenantID: reg.TenantID, WorkerToken: reg.WorkerToken, ExpiresAt: reg.ExpiresAt,
		HeartbeatIntervalSec: reg.HeartbeatIntervalSec, RenewBeforeSec: reg.RenewBeforeSec,
		Hostname: r.cfg.Hostname, IsolationLevel: r.opt.Backend.Level(),
		Version: protocol.Version13, RegisteredAt: time.Now().UTC().Format(time.RFC3339), RegFingerprint: r.fingerprint(),
		// 身份里记下登记时的控制面地址：启动时与现在的比较，不一致就不加载这份身份
		ControlEndpoint: r.endpoint(),
	}
	if err := r.opt.Store.Save(id); err != nil {
		// 两个错误都包进去：通道断开时退出码是 6（不是基础设施错误的 3），所以要把原始错误也留着
		return fmt.Errorf("%w：工位身份保存失败：%w", ErrInfra, err)
	}
	r.setIdentity(id)
	r.log.Info("工位已注册", "worker_id", id.WorkerID, "expires_at", id.ExpiresAt, "heartbeat_sec", id.HeartbeatIntervalSec)
	r.emit(Event{Event: "registered", WorkerID: id.WorkerID, Hostname: id.Hostname, Isolation: id.IsolationLevel})
	if r.opt.AfterRegister != nil {
		r.opt.AfterRegister()
	}
	return nil
}

// authLost：控制面对一枚工位令牌回了 401——清身份、用票据重新登记；没票据就退出让宿主补。
//
// 心跳、认领、续期都会走到这里。用 reregMu 串行化；拿到锁之后先确认身份确实已经丢失：rejected 是收到 401 的那枚
// 令牌，如果现在手里的已经不是它，说明前一个调用已经重新登记过（或者已经清除、正在退出），这一次不用再来一遍，
// 更不能把新保存的身份删掉。返回 true 表示这次 401 已经处理过。
//
// rejected 为空也要这样判断：重新登记进行到一半时身份是空的，这时发出去的请求不带令牌，收到的 401 不带任何
// 「被拒的是哪一枚」的信息。等前一个调用登记完、这一次拿到锁，手里的身份是新的——不能把它当成丢失再登记一次
// （一次性票据已经被前一个调用用掉，再登记只会因为没有票据而退出）。
func (r *Runner) authLost(ctx context.Context, what, why, rejected string) bool {
	r.reregMu.Lock()
	defer r.reregMu.Unlock()
	if cur := r.token(); cur != rejected {
		r.log.Info("收到 401 时工位身份已经换过，不再重新登记", "what", what)
		return true
	}
	r.needRegister(why + "：清掉工位身份，用票据重新登记")
	r.emit(Event{Event: "auth_lost", Error: what})
	r.setIdentity(nil)
	_ = r.opt.Store.Clear()
	if err := r.register(ctx); err != nil {
		r.log.Error("重新注册失败，退出", "error", err.Error())
		r.mu.Lock()
		r.fatal = err
		r.mu.Unlock()
		r.cancel()
		return true
	}
	r.emit(Event{Event: "ready"})
	return true
}

/* ───────── 续期 ───────── */

// renewThreshold：剩余有效期低于它就续期。服务端给了 renew_before_sec 就听服务端的，没给按 6 小时。
func renewThreshold(id *secrets.Identity) time.Duration {
	if id.RenewBeforeSec > 0 {
		return time.Duration(id.RenewBeforeSec) * time.Second
	}
	return defaultRenewBefore
}

// maybeRenew 在心跳节拍与每次认领前检查工位令牌（PROTOCOL §3.12）：剩余有效期不足 renew_before_sec 就续期。
// 续期不需要票据，设备长期在线不靠人喂票据。
// 「清除身份、重新登记」正在别的协程里进行时（authLost 持有 reregMu）这一次不续期，下个节拍再看。
func (r *Runner) maybeRenew(ctx context.Context) {
	if !r.reregMu.TryLock() {
		return
	}
	id := r.identitySnapshot()
	if id == nil || ctx.Err() != nil || id.TTL() > renewThreshold(id) || time.Since(r.lastRenewAt()) < r.hbInterval() {
		// 令牌有效期比续期窗口还短时（服务端这么配的话）续完仍在窗口里：一个节拍内不重复续
		r.reregMu.Unlock()
		return
	}
	err := r.renewLocked(ctx, id)
	r.reregMu.Unlock() // 先放开：下面处理 401 时 authLost 自己要拿这把锁
	if err != nil && ctx.Err() == nil {
		// 续期的 401 与其它 401 同样处理（清身份、票据重注册）；传输错误下个节拍再试
		r.handleErr(ctx, err, "renew", id.WorkerToken)
	}
}

// renewAfterTask：一个执行过作业步骤的任务结束（上报了结果或失败、被取消、交还）之后，把工位令牌换一枚新的。
//
// 目的是缩小令牌被拿走之后可利用的时间窗口：作业进程与工位应用是同一个系统身份，能读到密钥库里保存的令牌；
// 按协议 3.12，续期之后出示过的那枚旧令牌只再活 10 分钟。它不影响这个任务已经上报的结果；续期失败按现有的
// 「续期失败」处理；同一个工位 renewTaskEvery 内最多续一次，不会因为连续失败而反复请求。
// 它同样受 reregMu 保护，不会和「清除身份、重新登记」同时进行：锁被别的协程拿着（心跳节拍上的续期、authLost）时
// 等它放出来再续，而不是放弃——持有它的那几个都不等任务协程，这里等下去不会死锁。
func (r *Runner) renewAfterTask(taskID string) {
	r.reregMu.Lock()
	if !r.markTaskRenew() {
		r.reregMu.Unlock()
		return
	}
	id := r.identitySnapshot()
	if id == nil || r.ctx.Err() != nil {
		r.reregMu.Unlock()
		return
	}
	r.log.Info("任务执行过作业步骤，结束后续期一次工位令牌", "task_id", shortID(taskID))
	ctx, cancel := context.WithTimeout(r.ctx, renewRequestTimeout)
	defer cancel()
	err := r.renewLocked(ctx, id)
	r.reregMu.Unlock() // 先放开：下面处理 401 时 authLost 自己要拿这把锁
	if err != nil && r.ctx.Err() == nil {
		r.handleErr(ctx, err, "任务结束后的续期", id.WorkerToken)
	}
}

// markTaskRenew 记下这一次任务结束后的续期；距离上一次不足 renewTaskEvery 时返回 false。
func (r *Runner) markTaskRenew() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.lastTaskRenew) < renewTaskEvery {
		return false
	}
	r.lastTaskRenew = time.Now()
	return true
}

// renewLocked 用 id 的令牌换一枚新令牌并保存。拿到新令牌**先保存再切换**（文件模式写文件，通道模式经通道保存）：
// 进程死在两步之间，重启读到的要么是旧身份（旧令牌还有 10 分钟宽限，能再续一次），要么是完整的新身份。
// 调用方持有 reregMu。返回的 err 只会是控制面拒绝或请求没有完成；保存失败这类本地问题在这里记日志，返回 nil。
func (r *Runner) renewLocked(ctx context.Context, id *secrets.Identity) error {
	reg, err := r.opt.Client.Renew(ctx, id.WorkerToken)
	if err != nil {
		return err
	}
	r.controlOK()
	next := *id
	next.WorkerToken, next.ExpiresAt = reg.WorkerToken, reg.ExpiresAt
	if reg.RenewBeforeSec > 0 {
		next.RenewBeforeSec = reg.RenewBeforeSec
	}
	// 身份里记下的控制面地址改成现在的规范写法（协议、主机、端口）：能走到续期，说明记录里的地址与现在的同一个，
	// 只是写法上可能带着用户信息——旧的身份文件里如果存着带口令的地址，续期一次之后盘上就不再有它
	if cur := r.endpoint(); cur != "" {
		next.ControlEndpoint = cur
	}
	if (reg.WorkerID != "" && reg.WorkerID != id.WorkerID) || (reg.TenantID != "" && reg.TenantID != id.TenantID) {
		r.log.Error("续期响应的工位身份与当前不一致，不切换令牌", "have", id.WorkerID, "got", reg.WorkerID)
		return nil
	}
	if _, err := time.Parse(time.RFC3339, next.ExpiresAt); err != nil {
		r.log.Error("续期响应的到期时间无法解析，不切换令牌", "expires_at", next.ExpiresAt)
		return nil
	}
	if err := r.opt.Store.Save(&next); err != nil {
		// 新令牌没保存就不切换：旧令牌还在有效期内（服务端留了宽限），下个节拍再续一次
		r.log.Error("续期后的身份保存失败，下个节拍重试", "error", err.Error())
		return nil
	}
	r.setIdentity(&next)
	r.mu.Lock()
	r.lastRenew = time.Now()
	r.mu.Unlock()
	r.log.Info("工位令牌已续期", "worker_id", next.WorkerID, "expires_at", next.ExpiresAt,
		"ttl", next.TTL().Truncate(time.Second).String())
	r.emit(Event{Event: "token_renewed", ExpiresAt: next.ExpiresAt})
	return nil
}

func (r *Runner) lastRenewAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastRenew
}

func (r *Runner) fatalErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fatal
}

/* ───────── 心跳 / 认领 ───────── */

func (r *Runner) free() int { return cap(r.slots) - len(r.slots) }

func (r *Runner) idleHeartbeat(ctx context.Context) {
	used := len(r.slots)
	tok := r.token()
	cleaning := r.cleaning()
	// runner_version 与 cleaning 是两个可选字段（PROTOCOL §3.25）：控制面据前者更新工位的版本号；
	// 后者如实说明工位是否处于「清理未完成」。处于这个状态时即使有空槽也报 available=false——工位暂不接新任务，
	// 控制面认领前先看这个标志。两个字段只在工位级心跳（不带任务号）里发，见 protocol.HeartbeatBody
	_, err := r.opt.Client.Heartbeat(ctx, tok, protocol.HeartbeatBody{
		RunningTasks: used, Available: used < cap(r.slots) && !cleaning, RunnerVersion: version.Version, Cleaning: cleaning,
	})
	if err != nil {
		r.handleErr(ctx, err, "heartbeat", tok)
		return
	}
	r.controlOK()
}

// handleErr 处理一次控制面调用错误；返回 true 表示已处理（本轮不用再退避）。token 是这次请求用的工位令牌。
func (r *Runner) handleErr(ctx context.Context, err error, what, token string) bool {
	if err == nil {
		return false
	}
	if protocol.IsUnauthorized(err) {
		why := "控制面拒绝了工位令牌（401，" + what + "）"
		var pe *protocol.ProtocolError
		if errors.As(err, &pe) && pe.IsLineageExpired() {
			// 续期链到了上限（PROTOCOL §3.12）：只能凭票据重新登记，开一条新的链
			why = "续期链到了上限（控制面回 401 auth_token_lineage_expired，" + what + "）"
		}
		return r.authLost(ctx, what, why, token)
	}
	if protocol.IsAtCapacity(err) {
		r.controlOK() // 控制面应答了，只是现在满载：连得上
		return true
	}
	if ctx.Err() == nil {
		r.log.Warn("控制面调用失败", "what", what, "error", protocol.ErrMessage(err))
		r.controlFailed(what, err)
	}
	return false
}

// controlOK 记一次成功的控制面调用。之前处在「连不上控制面」（已经发过 control_unreachable），就发 control_reachable，
// 带上这一轮连续失败持续了多久、失败了多少次：宿主据此把面板上的提示收回去，值班的工位用户也知道刚才断了多久。
func (r *Runner) controlOK() {
	r.mu.Lock()
	since, n, down := r.ctrlFailSince, r.ctrlFailures, r.ctrlDown
	r.ctrlFailSince, r.ctrlFailures, r.ctrlDown = time.Time{}, 0, false
	r.mu.Unlock()
	if down {
		r.emit(Event{Event: "control_reachable", FailedFor: time.Since(since).Truncate(time.Second).String(), Attempts: n})
	}
}

// controlFailed 记一次没完成的控制面调用（不是 401，也不是关停打断的）。连续失败满 controlDownAfter 才发一次
// control_unreachable：之后一直失败也不重复发，恢复时再发 control_reachable。
func (r *Runner) controlFailed(what string, err error) {
	now := time.Now()
	r.mu.Lock()
	if r.ctrlFailSince.IsZero() {
		r.ctrlFailSince = now
	}
	r.ctrlFailures++
	announce := !r.ctrlDown && now.Sub(r.ctrlFailSince) >= controlDownAfter
	r.ctrlDown = r.ctrlDown || announce
	n := r.ctrlFailures
	r.mu.Unlock()
	if announce {
		r.emit(Event{Event: "control_unreachable", Error: what + "：" + protocol.ErrMessage(err), Attempts: n})
	}
}

// claimRound 把空槽一次填满；返回下一次轮询要等多久。
func (r *Runner) claimRound(ctx context.Context) time.Duration {
	// 令牌进了续期窗口就先续，再拿新令牌去认领：领到手的任务要靠这枚令牌跑完
	r.maybeRenew(ctx)
	for {
		if ctx.Err() != nil {
			return r.cfg.PollInterval
		}
		free := r.free()
		if free == 0 || r.cleaning() {
			// 没有空槽，或者工位处于「清理未完成」：不认领。认领请求发出之后工位才进入这个状态的，
			// 领到的任务照常执行（它已经占着租约，不跑要等租约到期才回队列）
			return r.cfg.PollInterval
		}
		tok := r.token()
		claim, err := r.opt.Client.Claim(ctx, tok, r.opt.Backend.Level(), r.cfg.Capabilities, free, r.cfg.ClaimWait)
		if err != nil {
			if ctx.Err() != nil {
				return r.cfg.PollInterval // 关停打断了请求：不算故障
			}
			if r.handleErr(ctx, err, "claim", tok) {
				return r.cfg.PollInterval
			}
			d := r.bo.next()
			r.log.Warn("认领失败，退避", "wait", d.String())
			return d
		}
		r.bo.reset()
		r.controlOK()
		if claim == nil || claim.Task == nil || claim.Lease == nil {
			if claim != nil && claim.ClaimWaitMS > 0 {
				// 控制面支持长轮询，这次空应答是它等满了才回的：紧接着再发，别再空等一个轮询间隔
				return longPollPause
			}
			return r.cfg.PollInterval
		}
		// 认领应答里带了任务级凭据（协议 1.3）：一收到就登记进日志脱敏表，不等任务开始——之后这个任务的任何日志、
		// 事件、错误信息里出现它都会被遮掉。任务开始后 task 包还会登记它自己那一份，任务结束时两边各注销自己那一份
		if tc := claim.TaskCredential; tc.Usable() {
			r.log.Redactor().Add(tc.Token)
		}
		if r.channelBroken() {
			// 请求发出之后身份通道断了：这个任务不开始（它会在租约到期后由控制面收回），主循环接着收尾
			r.log.Warn("身份通道已断开，不开始新认领的任务", "task_id", shortID(claim.Task.TaskID))
			r.forgetClaimCredential(claim)
			return r.cfg.PollInterval
		}
		if !r.startTask(claim) {
			// 同一个任务号已经在跑，没有开始第二个：隔一个轮询间隔再认领，控制面反复发同一个任务时这里不至于空转
			return r.cfg.PollInterval
		}
		if r.cfg.Once {
			return r.cfg.PollInterval
		}
	}
}

// setRunning 记下（on）或去掉一个在跑的任务号。记的时候同一个任务号已经在跑，就什么都不改、返回 false。
func (r *Runner) setRunning(id string, on bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !on {
		delete(r.running, id)
		return true
	}
	if r.running[id] {
		return false
	}
	r.running[id] = true
	return true
}

func (r *Runner) kickOnce() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// startTask 占一个槽位开始执行认领到的任务。同一个任务号已经在跑时不开始第二个，让出租位并返回 false：控制面把
// 在跑的任务又发了一遍（它那边的记录落后了，或者上一次认领的应答没能送达），两个执行体会写同一个任务目录、抢同一份
// 结果。这一次不发心跳，等租约到期由控制面收回。
func (r *Runner) startTask(claim *protocol.ClaimResponse) bool {
	r.slots <- struct{}{} // free() 已确认有空槽
	id, typ := claim.Task.TaskID, claim.Task.Type
	if !r.setRunning(id, true) {
		<-r.slots
		r.log.Warn("任务已在运行，不重复执行（等租约到期后由控制面收回）", "task_id", shortID(id), "type", typ, "fencing", claim.Lease.FencingToken)
		r.emit(Event{Event: "duplicate_task", TaskID: id, TaskType: typ, Error: "任务已在运行，不重复执行"})
		r.forgetClaimCredential(claim)
		return false
	}
	r.wg.Add(1)
	r.log.Info("领到任务", "task_id", shortID(id), "type", typ, "fencing", claim.Lease.FencingToken)
	// task_started 带上任务开始时就知道的信息（仓库、工作流、步骤总数……）：宿主据此显示「在跑的是哪个工作流的哪一步」
	info := executor.DescribeTask(transcript.SourceControlPlane, typ, claim.Task.Payload, "")
	r.emit(Event{Event: "task_started", TaskID: id, TaskType: typ, JobName: info.JobName, Source: info.Source, Repository: info.Repository,
		Workflow: info.Workflow, RunID: info.RunID, RunNumber: info.RunNumber, RunAttempt: info.RunAttempt, EventName: info.EventName,
		Ref: info.Ref, SHA: info.SHA, RunURL: info.RunURL, StepsTotal: len(info.Steps)})
	go func() {
		defer func() {
			<-r.slots
			r.setRunning(id, false)
			r.wg.Done()
			r.kickOnce() // 槽位空出：立刻报到 + 认领
		}()
		// 任务结束时快速重试之后仍然没清掉的任务目录：task 包在 Run 返回之前把它交到这里，
		// 等 task_finished 发出去之后再记进「清理未完成」的名单——事件流里先看到任务结束，再看到工位进入这个状态
		var stuck *leftover
		res := task.Run(&task.Deps{
			Client: r.opt.Client, Token: r.token, Backend: r.opt.Backend, Executors: r.opt.Executors, Log: r.log,
			HeartbeatInterval: taskHeartbeat(r.hbInterval(), claim.Lease.LeaseTTLSec, r.cfg.TaskHeartbeat), FetchMaxBytes: fetchHardCap, ArtifactMaxBytes: r.cfg.ArtifactMaxBytes,
			Signal: r.ctx, RunnerName: r.cfg.Hostname, CancelGrace: r.cfg.CancelGrace, SlotsFree: r.free,
			SourceHosts:    r.cfg.SourceHosts,
			OnStepUnsealed: func(step, reason string) { r.stepUnsealed(id, step, reason) },
			// 宿主通道：这个任务的实时记录（状态目录的 jobs/ 下）与步骤事件（标准输出的 step_started / step_finished）
			Live: &task.LiveDeps{Dir: transcript.Dir(r.cfg.StateDir), Source: transcript.SourceControlPlane,
				OnStep: func(e transcript.StepEvent) { r.stepEvent(id, typ, e) }},
			// 清理未完成：工位处于这个状态时任务级心跳也报 available=false；没清掉的目录交给 Runner
			Accepting: func() bool { return !r.cleaning() },
			OnCleanupStuck: func(dir *isolation.TaskDir, problem string) {
				stuck = &leftover{taskID: id, path: dir.Host, problem: problem, dir: dir}
			},
		}, claim)
		// 任务结束了：发出 task_finished 之前先注销 Runner 登记的那一份任务级凭据（宿主看到这个事件时，它已经不在脱敏表里）
		r.forgetClaimCredential(claim)
		finished := Event{Event: "task_finished", TaskID: res.TaskID, TaskType: typ, Outcome: string(res.Outcome), IsInfra: res.IsInfra, Error: res.Err, Conclusion: res.Conclusion}
		if res.TaskID != "" {
			// 认领应答不是一份可跑的任务时 Run 什么都没做，也就谈不上清没清干净：这时不带 cleaned。原因进事件前截短
			// （路径名是作业可以起的），脱敏由 emit 做
			finished.Cleaned, finished.CleanError = &res.Cleaned, logx.Clip(res.CleanError, 300)
		}
		r.emit(finished)
		if stuck != nil {
			r.noteLeftover(*stuck)
		}
		r.sweepTranscripts()
		if res.RanSteps && !r.cfg.Once {
			// 执行过作业步骤的任务结束了：把工位令牌换一枚新的（在另一个协程里做，不占着这个槽位）
			go r.renewAfterTask(id)
		}
		if r.cfg.Once {
			r.mu.Lock()
			r.onceRes = res
			r.mu.Unlock()
			r.cancel()
		}
	}()
	return true
}

// forgetClaimCredential 注销 Runner 在认领应答一回来时登记的那一份任务级凭据（见 claimRound）：任务没有开始
// （认领之后身份通道断了、任务号与在跑的重复）或任务结束之后调用。task 包登记的那一份由它在任务结束时自己注销。
func (r *Runner) forgetClaimCredential(claim *protocol.ClaimResponse) {
	if tc := claim.TaskCredential; tc.Usable() {
		r.log.Redactor().Forget(tc.Token)
	}
}

// stepUnsealed：某个作业步骤没能带着系统调用过滤运行（原因见 reason）。「没带过滤运行时必须让人看得见」的三种标记里
// 有两种在这里：runner.log 的一条告警，和标准输出的一条 seal_unavailable 事件（Always：不带 --events 时也写，
// 工位应用的状态接口读得到）。第三种是这一步作业日志里的提醒，由执行器写（它在调用这里之前已经写完）。
// 事件字段：task_id、step、reason、at。
func (r *Runner) stepUnsealed(taskID, step, reason string) {
	if step == "" {
		step = "(未知步骤)"
	}
	if reason == "" {
		reason = "没有给出原因"
	}
	r.log.Warn("作业步骤没有在系统调用过滤下运行", "task_id", taskID, "step", step, "reason", reason)
	r.emit(Event{Event: "seal_unavailable", TaskID: taskID, Step: step, Reason: reason, Always: true})
}

// stepEvent：执行器交来一步的开始或结束（任务层经 task.Deps.Live.OnStep 转来），写成标准输出的 step_started / step_finished。
// 事件字段：task_id、task_type、step（显示名）、step_index（序号，与作业日志里的相同；ci.job 从 1 起）；结束时另有 conclusion 与 duration_ms。
func (r *Runner) stepEvent(taskID, taskType string, e transcript.StepEvent) {
	index := e.Index
	if !e.Finished {
		r.emit(Event{Event: "step_started", TaskID: taskID, TaskType: taskType, Step: e.Name, StepIndex: &index})
		return
	}
	r.emit(Event{Event: "step_finished", TaskID: taskID, TaskType: taskType, Step: e.Name, StepIndex: &index, Conclusion: e.Conclusion,
		DurationMS: e.Duration.Milliseconds()})
}

// sweepTranscripts 清理过期的任务实时记录（只留最近若干个任务、若干天，见 internal/transcript）。启动时与每个任务结束后各做一次。
func (r *Runner) sweepTranscripts() {
	if n := transcript.Sweep(transcript.Dir(r.cfg.StateDir), 0, 0); n > 0 {
		r.log.Info("清理了过期的任务实时记录", "removed", n)
	}
}

func (r *Runner) emit(e Event) {
	if r.opt.OnEvent == nil {
		return
	}
	e.At = time.Now().UTC()
	if e.WorkerID == "" {
		if id := r.identitySnapshot(); id != nil {
			e.WorkerID = id.WorkerID
		}
	}
	ScrubEvent(r.log.Redactor(), &e)
	r.opt.OnEvent(e)
}

// ScrubEvent 把事件里的说明文字、任务信息与步骤名过一遍脱敏。标准输出上的事件宿主应用读得到，而这些文字多半来自错误信息
// 与任务载荷（作业作者写的内容）：登记过的值不能经事件流出去。github run 子命令写事件之前也调用它。
func ScrubEvent(red *logx.Redactor, e *Event) {
	e.Error, e.Reason = red.Scrub(e.Error), red.Scrub(e.Reason)
	e.CleanError, e.Path = red.Scrub(e.CleanError), red.Scrub(e.Path)
	e.MovedTo = red.Scrub(e.MovedTo)
	e.Step, e.JobName = red.Scrub(e.Step), red.Scrub(e.JobName)
	e.Repository, e.Workflow = red.Scrub(e.Repository), red.Scrub(e.Workflow)
	e.Ref, e.SHA = red.Scrub(e.Ref), red.Scrub(e.SHA)
	e.Source, e.RunID = red.Scrub(e.Source), red.Scrub(e.RunID)
	e.EventName, e.RunURL = red.Scrub(e.EventName), red.Scrub(e.RunURL)
}

func (r *Runner) identitySnapshot() *secrets.Identity {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.identity
}

// Status 返回当前状态快照（不联网）。
func (r *Runner) Status() Status {
	s := Status{
		Version: version.Version, Protocol: protocol.Version13, Hostname: r.cfg.Hostname, OS: r.cfg.OS,
		IsolationLevel: r.opt.Backend.Level(), Backend: r.opt.Backend.Kind(),
		TaskTypes: r.cfg.RegisteredTaskTypes(), Capabilities: r.cfg.Capabilities, MaxConcurrent: r.cfg.MaxConcurrent,
		// 控制面地址按脱敏后的写法给出（status 的输出、register --json 都用这一份）：配置里的地址不许带口令，
		// 这里是兜底
		ControlURL: protocol.Redacted(r.cfg.BaseURL),
		Running:    []string{}, StateDir: r.cfg.StateDir,
	}
	if ok, reason := r.NeedsRegister(); ok {
		s.NeedsRegister, s.Reason = true, reason
	} else {
		s.Registered = true
	}
	if id, _ := r.opt.Store.Load(); id != nil {
		s.WorkerID, s.TenantID, s.ExpiresAt = id.WorkerID, id.TenantID, id.ExpiresAt
		if ttl := id.TTL(); ttl > 0 {
			s.TokenTTL = ttl.Truncate(time.Second).String()
		}
	}
	r.mu.Lock()
	for id := range r.running {
		s.Running = append(s.Running, id)
	}
	r.mu.Unlock()
	sort.Strings(s.Running)
	return s
}

/* ───────── 退避 ───────── */

// backoff：1s 起步、翻倍、封顶 60s，带 ±20% 抖动（一堆工位同时失联时别同时重连）。
type backoff struct{ n int }

func (b *backoff) next() time.Duration {
	b.n++
	d := time.Second
	for i := 1; i < b.n && d < time.Minute; i++ {
		d *= 2
	}
	jittered := time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
	if jittered > time.Minute {
		jittered = time.Minute
	}
	if jittered < 800*time.Millisecond {
		jittered = 800 * time.Millisecond
	}
	return jittered
}

func (b *backoff) reset() { b.n = 0 }

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
