// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
)

// 取任务的主循环。做法对照官方客户端 2.339.0 的 BrokerMessageListener、Runner 与 JobDispatcher：
// 建会话之后长轮询；收到任务引用先确认，再在循环里向运行服务取任务详情（这期间不取消息）；
// 取到之后把作业记下、换一条线去跑（第一次续租成功才开始），循环接着取消息——从这时起到作业结束状态是 Busy
// （服务端不再派新的任务，取消消息照常送来），收到取消消息时取消作业；退出前等作业结束并结束会话。

// sessionCloseTimeout：退出前结束会话这一次请求的上限（官方客户端是 30 秒）。
const sessionCloseTimeout = 30 * time.Second

// firstRenewTries：第一次续租失败后最多再试几次（与官方客户端相同）。
const firstRenewTries = 5

// ListenTimings 是取任务循环里用到的等待时间。缺省值与官方客户端相同；包内测试把它们缩短。
type ListenTimings struct {
	SessionRetry   time.Duration // 建会话失败之后隔多久再试
	ConflictLimit  time.Duration // 会话一直冲突时最多试多久
	OAuthLimit     time.Duration // 换令牌一直出错时最多试多久
	PollErrorMin   time.Duration // 取消息连续出错时等待区间的下限
	PollErrorMax   time.Duration // 上限；连续 5 次之后下限换成它、上限换成它的两倍
	MaxPollErrors  int           // 取消息连续出错多少次之后放弃
	RenewInterval  time.Duration // 两次续租之间的间隔
	FirstRenewWait time.Duration // 第一次续租失败后，等它的十分之一到它之间的一个随机时长再重试
	RenewWait      time.Duration // 之后续租失败后重试之前等多久
	LockGrace      time.Duration // 续租一直失败时，租期过后还继续试多久
	ShutdownWait   time.Duration // 退出时等正在跑的作业结束的时间
	// Heartbeat：给宿主应用报心跳的间隔（ListenOptions.OnHeartbeat 为空时不报）。
	Heartbeat time.Duration
	// LongPollLimit：一次长轮询最多等多久。到了按「这次没有取到消息」处理，重新取——请求挂在半路没有应答时，
	// 取任务的循环不至于一直等下去。
	LongPollLimit time.Duration
}

// fill 把没有填的时间换成缺省值。
func (t *ListenTimings) fill() {
	d := ListenTimings{
		SessionRetry:   30 * time.Second,
		ConflictLimit:  4 * time.Minute,
		OAuthLimit:     30 * time.Minute,
		PollErrorMin:   15 * time.Second,
		PollErrorMax:   30 * time.Second,
		MaxPollErrors:  10,
		RenewInterval:  time.Minute,
		FirstRenewWait: 10 * time.Second,
		RenewWait:      5 * time.Second,
		LockGrace:      5 * time.Minute,
		ShutdownWait:   15 * time.Second,
		Heartbeat:      30 * time.Second,
		LongPollLimit:  2 * time.Minute,
	}
	for _, p := range []struct {
		p *time.Duration
		d time.Duration
	}{
		{&t.SessionRetry, d.SessionRetry}, {&t.ConflictLimit, d.ConflictLimit}, {&t.OAuthLimit, d.OAuthLimit},
		{&t.PollErrorMin, d.PollErrorMin}, {&t.PollErrorMax, d.PollErrorMax},
		{&t.RenewInterval, d.RenewInterval}, {&t.FirstRenewWait, d.FirstRenewWait}, {&t.RenewWait, d.RenewWait},
		{&t.LockGrace, d.LockGrace}, {&t.ShutdownWait, d.ShutdownWait},
		{&t.Heartbeat, d.Heartbeat}, {&t.LongPollLimit, d.LongPollLimit},
	} {
		if *p.p <= 0 {
			*p.p = p.d
		}
	}
	if t.MaxPollErrors <= 0 {
		t.MaxPollErrors = d.MaxPollErrors
	}
}

// JobResult 是一个作业的结果。
type JobResult struct {
	Conclusion JobConclusion
	// Outputs 是作业的输出（作业结束后还能读到的输出变量）。
	Outputs map[string]Variable
	// StepResults 是每一步的结果；GitHub 页面上的步骤状态与日志由结果服务上报，这里只是随结论留个记录。
	StepResults []StepResult
	// Annotations 是作业这一级的说明（出错、告警）。
	Annotations                   []Annotation
	EnvironmentURL                string
	InfrastructureFailureCategory string
}

// JobRun 是交给执行方的一个作业。
type JobRun struct {
	Service *RunService
	Message *JobMessage

	mu        sync.Mutex
	completed bool
	leaseLost bool
}

// Completed 说明这个作业的结果有没有报上去。
func (r *JobRun) Completed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.completed
}

// abandon 记下「这个作业的租期失效了，取任务的一方因此停止了它」。
func (r *JobRun) abandon() {
	r.mu.Lock()
	r.leaseLost = true
	r.mu.Unlock()
}

// LeaseLost 说明取任务的一方是不是因为这个作业的租期失效才停止了它（作业已经不在了，或者续租一直不成功、租期过了）。
// 执行作业的一方据此决定结果：这样的作业按「放弃」上报，GitHub 取消的才按「取消」上报（同官方客户端）。
func (r *JobRun) LeaseLost() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.leaseLost
}

// Complete 上报作业结果，一个作业只报一次（之后的调用什么也不做）。服务端出错或网络不通时再试，
// 一共至多 5 次；上报不用作业的上下文，作业被取消之后也还能报。
func (r *JobRun) Complete(res JobResult) error {
	r.mu.Lock()
	if r.completed {
		r.mu.Unlock()
		return nil
	}
	r.completed = true
	r.mu.Unlock()
	return r.Service.CompleteJobRetry(CompleteJobRequest{
		PlanID: r.Message.Plan.PlanID, JobID: r.Message.JobID, BillingOwnerID: r.Message.BillingOwnerID,
		Conclusion: res.Conclusion, Outputs: res.Outputs, StepResults: res.StepResults, Annotations: res.Annotations,
		EnvironmentURL: res.EnvironmentURL, InfrastructureFailureCategory: res.InfrastructureFailureCategory,
	})
}

// ListenOptions 是取任务循环的输入。
type ListenOptions struct {
	// Timings 是各个等待时间；没有填的用缺省值。
	Timings ListenTimings
	// Log 收下一行运行记录；空 = 不输出。
	Log func(msg string)
	// RunJob 跑一个作业，并用 run.Complete 上报结果。jobCtx 在 GitHub 取消这个作业、这个作业的租期失效、或者整个循环
	// 结束时被取消，此时要尽快结束；租期失效的作业按「放弃」上报（见 JobRun.LeaseLost）。没有上报结果就返回时，
	// 这个作业按失败上报。
	RunJob func(jobCtx context.Context, run *JobRun)
	// OnReady：第一次连上 GitHub、开始等任务时调用一次。空 = 不通知。
	OnReady func()
	// OnUnreachable：建会话没有成功、或者取消息出错时调用，每出一次错调一次；what 说明是哪一步，attempts 是到那一刻连续出错的次数。
	// OnReachable：连不上之后恢复时调用一次，attempts 是恢复之前连续出错了多少次，failedFor 是连不上持续了多久。
	// 宿主应用据此在界面上提示。空 = 不通知。
	OnUnreachable func(what string, err error, attempts int)
	OnReachable   func(attempts int, failedFor time.Duration)
	// OnHeartbeat：取任务的循环按 Timings.Heartbeat 的节拍调用一次，间隔随参数给出。宿主应用靠它判断 Runner 的主循环
	// 还在运转：循环自己卡住时不会再调用，所以它只在循环那一条协程里调用。空 = 不报。
	OnHeartbeat func(interval time.Duration)
}

// hostHeartbeat 是取任务循环给宿主应用报心跳用的节拍。只在循环那一条协程里用，不加锁。
type hostHeartbeat struct {
	every time.Duration
	t     *time.Ticker
	emit  func(interval time.Duration)
}

func newHostHeartbeat(every time.Duration, emit func(time.Duration)) *hostHeartbeat {
	if emit == nil {
		return &hostHeartbeat{every: every}
	}
	return &hostHeartbeat{every: every, t: time.NewTicker(every), emit: emit}
}

func (h *hostHeartbeat) stop() {
	if h.t != nil {
		h.t.Stop()
	}
}

// tick 是节拍的通道。不报心跳时是 nil，放在 select 里一直等着。
func (h *hostHeartbeat) tick() <-chan time.Time {
	if h.t == nil {
		return nil
	}
	return h.t.C
}

// now 立刻报一次。
func (h *hostHeartbeat) now() {
	if h.emit != nil {
		h.emit(h.every)
	}
}

// due：从上一次报之后到现在过了至少一个节拍才报。循环里同步等过一段（建会话的重试、出错之后的等待）之后调用。
func (h *hostHeartbeat) due() {
	if h.t == nil {
		return
	}
	select {
	case <-h.t.C:
		h.emit(h.every)
	default:
	}
}

// listenState 记着与 GitHub 连不连得上，变化时通知宿主应用（ListenOptions 的 OnUnreachable / OnReachable）。
// 建会话没有成功与取消息出错都算连不上：连续出错的次数跨这两步累计，会话建成或者取消息成功一次之后算恢复。
// 只在取任务的循环那一个协程里用，不加锁。
type listenState struct {
	down          bool
	since         time.Time
	attempts      int
	onUnreachable func(what string, err error, attempts int)
	onReachable   func(attempts int, failedFor time.Duration)
}

// fail 记一次出错：每次都通知，attempts 是连续出错的次数（从 1 起）。
func (s *listenState) fail(what string, err error) {
	s.attempts++
	if !s.down {
		s.down, s.since = true, time.Now()
	}
	if s.onUnreachable != nil {
		s.onUnreachable(what, err, s.attempts)
	}
}

// reachable 记一次成功：之前连不上过才通知一次，并说明连不上期间出错了多少次、持续了多久。
func (s *listenState) reachable() {
	n := s.attempts
	s.attempts = 0
	if !s.down {
		return
	}
	s.down = false
	if s.onReachable != nil {
		s.onReachable(n, time.Since(s.since))
	}
}

type logFunc func(format string, args ...any)

// Listen 建会话并循环取任务，直到 ctx 结束，或者出现不该再重试的错误（GitHub 上已经没有这个 runner、
// 登记被删除、版本被拒、取消息连续出错到上限）。返回 ctx.Err() 或者那个错误。
func (b *Broker) Listen(ctx context.Context, opt ListenOptions) error {
	if opt.RunJob == nil {
		return ErrInvalidInput
	}
	opt.Timings.fill()
	t := opt.Timings
	logf := func(format string, args ...any) {
		if opt.Log != nil {
			opt.Log(fmt.Sprintf(format, args...))
		}
	}
	defer func() {
		// 正在跑的作业随 ctx 一起被取消；等它们结束并报完结果，再结束会话。
		b.waitJobs(t.ShutdownWait)
		dctx, cancel := context.WithTimeout(context.Background(), sessionCloseTimeout)
		defer cancel()
		if err := b.DeleteSession(dctx); err != nil {
			logf("结束会话没有成功—— %v", err)
		}
	}()

	var errorsInRow int
	st := &listenState{onUnreachable: opt.OnUnreachable, onReachable: opt.OnReachable}
	ready := false
	// 宿主心跳由这条循环报（取消息的长轮询在另一条协程里等，见 pollInBackground）：循环自己卡住时就报不出去，
	// 宿主应用据此判断 Runner 卡死；另起协程按时报的话，卡住了宿主应用也发现不了。
	beat := newHostHeartbeat(t.Heartbeat, opt.OnHeartbeat)
	defer beat.stop()
	beat.now()
	for {
		if err := b.ensureSession(ctx, t, logf, st, beat); err != nil {
			return err
		}
		st.reachable()
		logf("已连上 GitHub，等待任务")
		if !ready {
			ready = true
			if opt.OnReady != nil {
				opt.OnReady()
			}
		}
		beat.due()
		for {
			interrupted, err := b.pollInBackground(ctx, opt, logf, beat)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil {
				if !interrupted {
					errorsInRow = 0
					st.reachable()
				}
				continue
			}
			// 会话失效时回到外层重新建会话；其余错误在这里决定是重试还是停下。
			if !errors.Is(err, ErrSessionExpired) {
				if stop := b.recoverFromPollError(ctx, err, t, logf, &errorsInRow, st); stop != nil {
					return stop
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				beat.due()
				continue
			}
			logf("会话已经失效，重新建会话")
			b.session = ""
			errorsInRow = 0
			break
		}
	}
}

// pollInBackground 在另一条协程里取一次消息，这条协程在这期间按节拍给宿主应用报心跳，直到那一次取消息返回。
// ctx 结束时不等它：取消息的请求随 ctx 一起取消，很快自己返回。
func (b *Broker) pollInBackground(ctx context.Context, opt ListenOptions, logf logFunc, beat *hostHeartbeat) (bool, error) {
	type outcome struct {
		interrupted bool
		err         error
	}
	out := make(chan outcome, 1)
	go func() {
		interrupted, err := b.pollOnce(ctx, opt, logf)
		out <- outcome{interrupted, err}
	}()
	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-beat.tick():
			beat.now()
		case o := <-out:
			return o.interrupted, o.err
		}
	}
}

// ensureSession 建会话，失败时按官方客户端的规矩重试：其余错误一直试到 ctx 结束；
// 会话冲突试满一段时间、换令牌出错试满一段时间之后放弃；GitHub 拒绝、登记被删除、runner 不在了时不重试。
// 重试的间隙循环是活着的：每等完一次，过了一个节拍就报一次心跳（beat.due）。
func (b *Broker) ensureSession(ctx context.Context, t ListenTimings, logf logFunc, st *listenState, beat *hostHeartbeat) error {
	start := time.Now()
	for {
		err := b.CreateSession(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var oe *OAuthError
		switch {
		case errors.Is(err, ErrSessionConflict):
			if time.Since(start) >= t.ConflictLimit {
				return fmt.Errorf("会话一直冲突，不再重试—— %w", err)
			}
		case errors.Is(err, ErrRunnerNotFound), errors.Is(err, ErrVersionTooOld),
			errors.Is(err, ErrSessionDenied), errors.Is(err, ErrRevoked):
			return err
		case errors.As(err, &oe):
			if time.Since(start) >= t.OAuthLimit {
				return fmt.Errorf("换令牌一直出错，不再重试—— %w", err)
			}
		}
		logf("建会话没有成功，%s 后再试—— %v", t.SessionRetry, err)
		st.fail("建会话", err)
		if pause(ctx, t.SessionRetry) != nil {
			return ctx.Err()
		}
		beat.due()
	}
}

// pollOnce 取一条消息并处理。第一个返回值说明这次长轮询是不是被作业的开始或结束打断的（不算出错）。
func (b *Broker) pollOnce(ctx context.Context, opt ListenOptions, logf logFunc) (bool, error) {
	// 长轮询有上限（Timings.LongPollLimit）：到了就算这次没有取到，回循环里重新取
	var pctx context.Context
	var cancel context.CancelFunc
	if limit := opt.Timings.LongPollLimit; limit > 0 {
		pctx, cancel = context.WithTimeout(ctx, limit)
	} else {
		pctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	b.setWake(cancel)
	msg, err := b.GetMessage(pctx, b.status())
	if err != nil {
		if pctx.Err() != nil && ctx.Err() == nil {
			return true, nil
		}
		return false, err
	}
	if msg == nil {
		return false, nil
	}
	switch msg.MessageType {
	case MessageJobRequest:
		ref, err := msg.JobRequest()
		if err != nil {
			logf("任务引用读不出来，忽略这条消息—— %v", err)
			return false, nil
		}
		if ref.ShouldAcknowledge {
			if err := b.Acknowledge(ctx, ref.RunnerRequestID); err != nil {
				logf("确认收到任务没有成功（不影响继续）—— %v", err)
			}
		}
		// 同一条任务引用对应的作业还没有结束时又被送来：不再处理（再取一次任务详情也只会被告知已经领走）。
		if !b.beginDispatch(ref.RunnerRequestID) {
			return false, nil
		}
		// 取任务详情与官方客户端一样在取消息的循环里做：这期间不取消息，GitHub 送来的取消消息会留到下一次取消息，
		// 那时这个作业已经记下，取消得了。取到之后换一条线去跑，循环接着取消息（状态是 Busy）。
		if run := b.acquire(ctx, ref, logf); run != nil {
			b.startJob(ctx, ref, run, opt, logf)
		} else {
			b.endDispatch(ref.RunnerRequestID)
		}
	case MessageJobCancel:
		notice, err := msg.Cancel()
		if err != nil {
			logf("取消消息读不出来，忽略这条消息—— %v", err)
		} else if b.cancelJob(notice.JobID) {
			logf("GitHub 取消了作业 %s", notice.JobID)
		} else {
			logf("取消消息对应的作业 %s 没有在运行，忽略", notice.JobID)
		}
	case MessageForceTokenRefresh:
		b.tok.Invalidate()
	default:
		logf("收到不认识的消息类型 %q，忽略", msg.MessageType)
	}
	return false, nil
}

// recoverFromPollError 决定一次取消息失败之后怎么办：不该重试的带回那个错误，其余等一会儿再试。
func (b *Broker) recoverFromPollError(ctx context.Context, err error, t ListenTimings, logf logFunc, errorsInRow *int, st *listenState) error {
	if errors.Is(err, ErrRunnerNotFound) || errors.Is(err, ErrVersionTooOld) ||
		errors.Is(err, ErrSessionDenied) || errors.Is(err, ErrRevoked) {
		return err
	}
	var be *BrokerError
	if errors.As(err, &be) && be.Kind == brokerErrHostedDeprovisioned {
		return err
	}
	*errorsInRow++
	if *errorsInRow >= t.MaxPollErrors {
		return fmt.Errorf("取消息连续出错 %d 次，不再重试—— %w", *errorsInRow, err)
	}
	low, high := t.PollErrorMin, t.PollErrorMax
	if *errorsInRow > 5 {
		low, high = t.PollErrorMax, 2*t.PollErrorMax
	}
	wait := low
	if high > low {
		wait += time.Duration(rand.N(int64(high - low)))
	}
	// 重试之前换一枚新的访问令牌（与官方客户端相同：先刷新凭据再重试）。
	b.tok.Invalidate()
	logf("取消息出错（连续第 %d 次），%s 后再试—— %v", *errorsInRow, wait.Round(time.Millisecond), err)
	st.fail("取消息", err)
	if pause(ctx, wait) != nil {
		return ctx.Err()
	}
	return nil
}

// acquire 向运行服务取任务详情。取到时给出可以交给执行方的作业；取不到时带回 nil——404、409、422 说明这个任务已经不在了、
// 被别的 runner 领走或者现在处理不了，跳过这条任务引用（连续跳过时等一会儿，见 skipBackoff）；其余错误只记一行
// （作业留在服务端等超时，同官方客户端）。
func (b *Broker) acquire(ctx context.Context, ref *JobRequestRef, logf logFunc) *JobRun {
	rs, err := NewRunService(b, ref.RunServiceURL)
	if err != nil {
		logf("任务引用里的运行服务地址不合法，忽略这条消息—— %v", err)
		return nil
	}
	msg, err := rs.AcquireJob(ctx, AcquireJobRequest{
		JobMessageID: ref.RunnerRequestID, RunnerOS: b.osName, BillingOwnerID: ref.BillingOwnerID})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrJobNotFound) || errors.Is(err, ErrJobAlreadyTaken) || errors.Is(err, ErrJobUnprocessable) {
			logf("跳过这条任务引用—— %v", err)
			pause(ctx, b.skips.next())
		} else {
			logf("取任务详情没有成功—— %v", err)
		}
		return nil
	}
	b.skips.reset()
	// 续租与上报结果要用作业自己的凭据（见 RunService.UseJobCredentials）；消息里没有时不跑这个作业。
	if err := rs.UseJobCredentials(msg); err != nil {
		logf("任务消息里没有续租与上报结果要用的地址或凭据，不跑这个作业—— %v", err)
		return nil
	}
	return &JobRun{Service: rs, Message: msg}
}

// skipBackoff 给出连续跳过任务引用之后这一次要等多久（与官方客户端的 ErrorThrottler 相同）：第一次不等，之后是 1 秒加上
// (2^n − 1) 个 0.8 到 1.2 秒（n 是之前跳过的次数减一），最多 60 秒；取到任务详情就清零。
type skipBackoff struct{ skipped int }

func (s *skipBackoff) next() time.Duration {
	s.skipped++
	if s.skipped == 1 {
		return 0
	}
	unit := time.Duration(float64(time.Second) * (0.8 + 0.4*rand.Float64()))
	wait, extra := time.Second, unit
	for n := 1; n < s.skipped-1; n++ {
		wait += extra
		if wait >= time.Minute {
			return time.Minute
		}
		extra *= 2
	}
	return wait
}

func (s *skipBackoff) reset() { s.skipped = 0 }

// startedJob 是一个已经记下、交给 dispatch 去跑的作业。
type startedJob struct {
	ctx    context.Context // 交给执行方的上下文：GitHub 取消这个作业、租期失效或者整个循环结束时被取消
	cancel context.CancelFunc
	done   chan struct{} // 作业结束时关闭
}

// startJob 记下一个取到了任务详情的作业，并换一条线去跑它。
func (b *Broker) startJob(ctx context.Context, ref *JobRequestRef, run *JobRun, opt ListenOptions, logf logFunc) {
	// 先把这个作业记下（与官方客户端的 jobDispatcher.Run 相同）：之后送来的取消消息都找得到它，
	// 从这一刻起到作业结束以 Busy 的状态取消息。
	job := &startedJob{}
	job.ctx, job.cancel = context.WithCancel(ctx)
	job.done = b.addJob(run.Message.JobID, job.cancel)
	go func() {
		defer b.endDispatch(ref.RunnerRequestID)
		defer func() {
			job.cancel()
			b.removeJob(run.Message.JobID, job.done)
		}()
		b.dispatch(job, run, opt, logf)
	}()
}

// dispatch 跑一个已经记下的作业：第一次续租成功之后交给执行方去跑；等第一次续租的这段时间里 GitHub 取消这个作业，
// 它的上下文会被取消。执行方没有上报结果时，这个作业按失败上报。
func (b *Broker) dispatch(job *startedJob, run *JobRun, opt ListenOptions, logf logFunc) {
	rs, msg := run.Service, run.Message
	jobCtx := job.ctx

	renewCtx, stopRenew := context.WithCancel(jobCtx)
	defer stopRenew()
	firstRenewed, renewEnded := make(chan struct{}), make(chan struct{})
	go b.renewLoop(renewCtx, rs, msg, firstRenewed, renewEnded, opt.Timings, logf)
	// 第一次续租成功才开始跑：续不上说明这个作业已经不归这台机器了。
	select {
	case <-firstRenewed:
	case <-renewEnded:
		logf("第一次续租没有成功，作业 %s 不跑", msg.JobDisplayName)
		return
	case <-jobCtx.Done():
		// GitHub 取消了这个作业，或者整个循环正在结束：同官方客户端，按「取消」上报
		// （JobDispatcher 在第一次续租成功之前被取消时上报的结果就是 canceled）。
		logf("作业 %s 在第一次续租成功之前被取消", msg.JobDisplayName)
		stopRenew()
		if err := run.Complete(JobResult{Conclusion: ConclusionCanceled}); err != nil {
			logf("上报作业结果没有成功—— %v", err)
		}
		return
	}

	// 第一次续租成功之后续租又停了下来（作业已经不在了，或者租期过了）：这个作业不再归这台机器。官方客户端这时终止作业，
	// 按「放弃」上报（JobDispatcher.cs）；这里同样取消它——执行作业的一方看到 jobCtx 结束就按取消收场，结果按「放弃」交上去
	// （见 JobRun.LeaseLost）。作业自己先结束了就不再管。
	running := make(chan struct{})
	go func() {
		<-renewEnded
		// 作业自己先结束了（或者整个循环、这个作业被取消）时续租也会跟着停：这种情况不算租期失效。
		select {
		case <-running:
			return
		default:
		}
		if jobCtx.Err() == nil {
			run.abandon()
			logf("作业 %s 的租期已经失效，终止它", msg.JobDisplayName)
			job.cancel()
		}
	}()

	logf("开始跑作业 %s", msg.JobDisplayName)
	opt.RunJob(jobCtx, run)
	close(running)
	if !run.Completed() {
		logf("作业 %s 没有上报结果，按失败上报", msg.JobDisplayName)
		if err := run.Complete(JobResult{Conclusion: ConclusionFailed, Annotations: []Annotation{{
			Level: AnnotationFailure, Message: "The runner stopped without reporting a result for this job."}}}); err != nil {
			logf("上报作业结果没有成功—— %v", err)
		}
	}
	logf("作业 %s 结束", msg.JobDisplayName)
}

// renewLoop 在作业运行期间给作业续租。第一次续租成功时关闭 firstRenewed；不再续租时关闭 ended。
func (b *Broker) renewLoop(ctx context.Context, rs *RunService, msg *JobMessage, firstRenewed, ended chan struct{}, t ListenTimings, logf logFunc) {
	defer close(ended)
	var (
		renewed     bool
		tries       int
		lockedUntil time.Time
	)
	for {
		until, err := rs.RenewJob(ctx, msg.Plan.PlanID, msg.JobID)
		if err == nil {
			lockedUntil, tries = until, 0
			if !renewed {
				renewed = true
				close(firstRenewed)
			}
			if pause(ctx, t.RenewInterval) != nil {
				return
			}
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrJobNotFound) {
			logf("作业 %s 已经不在了，不再续租", msg.JobDisplayName)
			return
		}
		var wait time.Duration
		if !renewed {
			if tries >= firstRenewTries {
				logf("第一次续租一直没有成功—— %v", err)
				return
			}
			tries++
			// 等 1 秒到 FirstRenewWait 之间的一个随机值（官方客户端是 1 到 10 秒）。
			floor := t.FirstRenewWait / 10
			wait = floor
			if span := t.FirstRenewWait - floor; span > 0 {
				wait += time.Duration(rand.N(int64(span)))
			}
		} else {
			if time.Now().After(lockedUntil.Add(t.LockGrace)) {
				logf("续租一直没有成功，租期已经过了，不再续租")
				return
			}
			tries++
			wait = t.RenewWait
			if tries > 5 {
				wait = 3 * t.RenewWait
			}
		}
		logf("续租没有成功，%s 后再试—— %v", wait.Round(time.Millisecond), err)
		if pause(ctx, wait) != nil {
			return
		}
	}
}

func (b *Broker) status() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.jobs) > 0 || len(b.dispatching) > 0 {
		return RunnerStatusBusy
	}
	return RunnerStatusOnline
}

// beginDispatch 记下开始处理一条任务引用；这一条已经在处理时返回 false。
func (b *Broker) beginDispatch(requestID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dispatching == nil {
		b.dispatching = map[string]struct{}{}
	}
	if _, busy := b.dispatching[requestID]; busy {
		return false
	}
	b.dispatching[requestID] = struct{}{}
	return true
}

// endDispatch 记下一条任务引用处理完了（取到了任务并交给执行方跑完，或者没有取到）；没有别的作业时下一次取消息换回 Online。
func (b *Broker) endDispatch(requestID string) {
	b.mu.Lock()
	delete(b.dispatching, requestID)
	b.mu.Unlock()
	b.wakeNow()
}

// setWake 记下打断当前这次长轮询的办法。
func (b *Broker) setWake(cancel context.CancelFunc) {
	b.mu.Lock()
	b.wake = cancel
	b.mu.Unlock()
}

// wakeNow 打断正在进行的长轮询，让它按新的状态再取（作业开始或者结束时调用）。
func (b *Broker) wakeNow() {
	b.mu.Lock()
	cancel := b.wake
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// addJob 记下一个开始运行的作业；返回的通道在作业结束时关闭。
func (b *Broker) addJob(id string, cancel context.CancelFunc) chan struct{} {
	done := make(chan struct{})
	b.mu.Lock()
	if b.jobs == nil {
		b.jobs = map[string]*runningJob{}
	}
	b.jobs[id] = &runningJob{cancel: cancel, done: done}
	b.mu.Unlock()
	b.wakeNow()
	return done
}

func (b *Broker) removeJob(id string, done chan struct{}) {
	close(done)
	b.mu.Lock()
	// 只删自己登记的那一条：同一个作业编号又被派发一次时，后一条的登记不能被先结束的那一条删掉。
	if cur := b.jobs[id]; cur != nil && cur.done == done {
		delete(b.jobs, id)
	}
	b.mu.Unlock()
	b.wakeNow()
}

// cancelJob 取消正在跑的那个作业；这个作业没有在跑时返回 false。
func (b *Broker) cancelJob(id string) bool {
	b.mu.Lock()
	job := b.jobs[id]
	b.mu.Unlock()
	if job == nil {
		return false
	}
	job.cancel()
	return true
}

// waitJobs 等正在跑的作业结束，至多等 wait 这么久。
func (b *Broker) waitJobs(wait time.Duration) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		b.mu.Lock()
		pending := make([]chan struct{}, 0, len(b.jobs))
		for _, job := range b.jobs {
			pending = append(pending, job.done)
		}
		b.mu.Unlock()
		if len(pending) == 0 {
			return
		}
		for _, done := range pending {
			select {
			case <-done:
			case <-deadline.C:
				return
			}
		}
	}
}

// pause 等 d 这么久；ctx 先结束时交回 ctx.Err()。
func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
