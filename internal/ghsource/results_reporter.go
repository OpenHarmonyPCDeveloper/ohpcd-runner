// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"
)

// 步骤上报：把执行器的步骤事件（executor.StepObserver 的三个方法）报给结果服务——每一步开始、结束时更新步骤状态，
// 每一步的日志与整个作业的日志按块上传。

var (
	// logBlockSize 是日志一块的大小：攒够这么多就传一次（官方客户端的块大小也是 2 MiB）。
	logBlockSize = 2 << 20
	// logLineLimit：输出一直不见换行时，攒到这么多就当一行写出去，占的内存不至于没有上限。
	logLineLimit = 1 << 20
	// logPendingLimit 是一份日志（某一步的，或者整个作业的）在内存里最多攒多少（块大小的两倍）。上传跟不上输出时再来的行
	// 不留在内存里，只记下丢了多少；下一次传走的块末尾写一行说明。Runner 的内存占用因此不随作业的输出量增长。
	logPendingLimit = 4 << 20
	// statusRetryWait 是步骤状态上报失败之后隔多久再试。
	statusRetryWait = 5 * time.Second
)

// finalRounds 是作业结束后步骤状态还没有报上去时，至多再试几轮。
const finalRounds = 3

// StepReporter 把执行器的步骤事件报给结果服务。它实现 executor.StepObserver 的三个方法。
//
// 三个事件方法在执行器写作业日志的那把锁里被调用，所以只把数据收下、唤醒一个协程；网络请求都由那个协程发。
// 上报是尽力而为的（同官方客户端）：哪一样没有报上去只记一行运行记录，不影响作业和它的结论。
type StepReporter struct {
	res  *Results
	logf func(msg string)

	mu     sync.Mutex
	steps  []*reportStep // 按步骤编号
	jobLog logBlock
	// jobUploaded 说明整个作业的日志已经传上去过，jobDone 说明最后一块已经传完，jobBroken 说明上传失败过、不再传
	jobUploaded bool
	jobDone     bool
	jobBroken   bool
	jobLines    int64 // 已经传上去的行数
	order       int   // 步骤状态上报的序号，每次上报成功之后加一
	dirty       bool  // 步骤状态变了，还没报上去
	closed      bool  // 作业已经结束

	wake chan struct{} // 有事要做时放入一个记号；关上 = 作业结束，剩下的做完就收工
	done chan struct{} // 上传的协程收工时关上
}

type reportStep struct {
	id          string
	number      int
	name        string
	startedAt   time.Time
	completedAt time.Time
	status      int
	conclusion  int
	log         logBlock
	ended       bool
	uploaded    bool  // 这一步的日志已经传上去过
	done        bool  // 最后一块已经传完
	broken      bool  // 上传失败过，不再传
	lines       int64 // 已经传上去的行数
}

// NewStepReporter 造一个作业的步骤上报器，并开始它的上传协程。log 收一行运行记录，空 = 不输出。
// 作业结束后要调 Finish。
func NewStepReporter(res *Results, log func(msg string)) *StepReporter {
	s := &StepReporter{res: res, logf: log, order: 1, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go s.loop()
	return s
}

func (s *StepReporter) log(format string, args ...any) {
	if s.logf != nil {
		s.logf(fmt.Sprintf(format, args...))
	}
}

func (s *StepReporter) stepLocked(step int) *reportStep {
	if step < 0 || step >= len(s.steps) {
		return nil
	}
	return s.steps[step]
}

func (s *StepReporter) kickLocked() {
	if s.closed {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *StepReporter) kick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kickLocked()
}

// StepStart 是一步开始。step 是步骤编号：0 是 Set up job，之后是工作流里的步骤，最后一个是 Complete job。
// 空指针上的调用什么也不做（没有结果服务的作业把空的 *StepReporter 当观察者交给执行器也不会出错）。
func (s *StepReporter) StepStart(step int, name string, at time.Time) {
	if s == nil || step < 0 {
		return
	}
	id, err := newStepID()
	if err != nil {
		// 随机数取不到（不应该出现）：编号里放上步骤序号，各步仍然分得开。
		id = fmt.Sprintf("00000000-0000-4000-8000-%012d", step)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.steps) <= step {
		s.steps = append(s.steps, nil)
	}
	if s.steps[step] == nil {
		s.steps[step] = &reportStep{id: id, number: step + 1, name: clipText(name, 300),
			startedAt: at, status: resultStatusInProgress}
	}
	s.dirty = true
	s.kickLocked()
}

// StepOutput 是一步到达一段输出（已经打过码）。这一步的日志或者作业的日志已经传完、已经放弃，或者作业已经结束时，
// 这段输出不再收（留着只会占内存）。
func (s *StepReporter) StepOutput(step int, data []byte) {
	if s == nil || len(data) == 0 {
		return
	}
	at := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	kept := false
	if st := s.stepLocked(step); st != nil && !st.broken && !st.done {
		st.log.write(data, at)
		kept = true
	}
	if !s.jobBroken && !s.jobDone {
		s.jobLog.write(data, at)
		kept = true
	}
	if kept {
		s.kickLocked()
	}
}

// StepEnd 是一步结束。conclusion 是执行器的步骤结论（success、failure、cancelled、timed_out、skipped）。
func (s *StepReporter) StepEnd(step int, conclusion string, at time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.stepLocked(step); st != nil {
		st.ended, st.completedAt = true, at
		st.status, st.conclusion = resultStatusCompleted, resultConclusion(conclusion)
		st.log.finish(at)
	}
	// 这一步最后一行没有换行：先写出去，不和下一步的输出连成一行。
	s.jobLog.finish(at)
	s.dirty = true
	s.kickLocked()
}

// Finish 在作业结束后调用：没有等到结束的那一步按已取消记下，把剩下的步骤状态与日志传完，等上传的协程收工。
// ctx 限定等待的时间；等不及了就不再等（剩下的上传在后台继续，直到进程退出），这时带回 ctx 的错误。
// 上报作业结果之前要先调它——StepResults 给出的每一步结果以它记下的为准。
func (s *StepReporter) Finish(ctx context.Context) error {
	if s == nil {
		return nil
	}
	now := time.Now()
	s.mu.Lock()
	for _, st := range s.steps {
		if st != nil && !st.ended {
			st.ended, st.completedAt = true, now
			st.status, st.conclusion = resultStatusCompleted, resultConclusionCancelled
			st.log.finish(now) // 这一步没写完的最后一行也传上去
		}
	}
	s.jobLog.finish(now)
	s.dirty, s.closed = true, true
	close(s.wake)
	s.mu.Unlock()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("等不到剩下的日志传完—— %w", ctx.Err())
	}
}

// StepResults 给出每一步的结果（上报作业结果时随结论一起交上去的那一份）。要在 Finish 之后调。
func (s *StepReporter) StepResults() []StepResult {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StepResult, 0, len(s.steps))
	for _, st := range s.steps {
		if st == nil {
			continue
		}
		n := st.number
		res := StepResult{ExternalID: st.id, Number: &n, Name: st.name, Status: StepCompleted,
			Conclusion: jobConclusion(st.conclusion), StartedAt: serviceTime(st.startedAt)}
		if st.ended {
			res.CompletedAt = serviceTime(st.completedAt)
		}
		out = append(out, res)
	}
	return out
}

// loop 是上传的协程：有事就被唤醒，把能做的做完；作业结束、事情做完了就收工。
// 作业结束后步骤状态还没有报上去时，隔一会儿再试，至多再试 finalRounds 轮。
func (s *StepReporter) loop() {
	defer close(s.done)
	retries := 0
	for {
		<-s.wake
		for s.pass() {
		}
		s.mu.Lock()
		closed, pending := s.closed, s.dirty
		s.mu.Unlock()
		if !closed {
			continue
		}
		if !pending || retries >= finalRounds {
			return
		}
		retries++
		time.Sleep(resultsRetryWait)
	}
}

type stepUpload struct {
	st    *reportStep
	data  []byte
	lines int64
	first bool // 这一步日志的第一块
	final bool // 最后一块
}

// pass 做一轮上报：先报步骤状态，再把攒够的日志块传上去。返回真说明这一轮传走过东西，要再看一轮。
func (s *StepReporter) pass() bool {
	ctx := context.Background()
	s.mu.Lock()
	var snapshot []ResultStep
	order := s.order
	if s.dirty {
		snapshot, order = s.snapshotLocked(), s.order
		s.dirty = false
	}
	var uploads []stepUpload
	for _, st := range s.steps {
		if st == nil || st.broken || st.done || !st.log.started {
			continue
		}
		size := st.log.buf.Len()
		if st.ended || size >= logBlockSize {
			data, lines := st.log.take(time.Now())
			uploads = append(uploads, stepUpload{st: st, data: data, lines: lines, first: !st.uploaded, final: st.ended})
		}
	}
	var job []byte
	jobLines, jobReady := int64(0), false
	jobFirst, jobFinal := !s.jobUploaded, s.closed
	if !s.jobBroken && !s.jobDone && s.jobLog.started && (s.closed || s.jobLog.buf.Len() >= logBlockSize) {
		job, jobLines = s.jobLog.take(time.Now())
		jobReady = true
	}
	s.mu.Unlock()

	more := false
	if snapshot != nil {
		if err := s.res.UpdateSteps(ctx, snapshot, order); err != nil {
			s.log("向 GitHub 上报步骤状态没有成功—— %v", err)
			s.mu.Lock()
			s.dirty = true
			s.mu.Unlock()
			time.AfterFunc(statusRetryWait, s.kick)
		} else {
			s.mu.Lock()
			s.order = order + 1
			s.mu.Unlock()
		}
	}
	for _, up := range uploads {
		more = true
		if err := s.uploadStep(ctx, up); err != nil {
			s.log("向 GitHub 上传第 %d 步的日志没有成功，这一步的日志不再上传—— %v", up.st.number, err)
			s.mu.Lock()
			up.st.broken = true
			s.mu.Unlock()
		}
	}
	if jobReady {
		more = true
		if err := s.uploadJob(ctx, job, jobLines, jobFirst, jobFinal); err != nil {
			s.log("向 GitHub 上传作业的日志没有成功，不再上传—— %v", err)
			s.mu.Lock()
			s.jobBroken = true
			s.mu.Unlock()
		}
	}
	return more
}

// snapshotLocked 给出到此刻为止每一步的状态；调用方持锁。
func (s *StepReporter) snapshotLocked() []ResultStep {
	out := make([]ResultStep, 0, len(s.steps))
	for _, st := range s.steps {
		if st == nil {
			continue
		}
		res := ResultStep{ExternalID: st.id, Number: st.number, Name: st.name, Status: st.status,
			StartedAt: resultsTime(st.startedAt), Conclusion: st.conclusion}
		if st.ended {
			res.CompletedAt = resultsTime(st.completedAt)
		}
		out = append(out, res)
	}
	return out
}

func (s *StepReporter) uploadStep(ctx context.Context, up stepUpload) error {
	target, err := s.res.logTarget(ctx, up.st.id)
	if err != nil {
		return err
	}
	if err := s.res.uploadBlock(ctx, target, up.data, up.first, up.final); err != nil {
		return err
	}
	s.mu.Lock()
	up.st.uploaded, up.st.lines = true, up.st.lines+up.lines
	up.st.done = up.final
	s.mu.Unlock()
	if up.final {
		return s.res.stepLogDone(ctx, up.st.id, up.st.lines)
	}
	return nil
}

func (s *StepReporter) uploadJob(ctx context.Context, data []byte, lines int64, first, final bool) error {
	target, err := s.res.logTarget(ctx, "")
	if err != nil {
		return err
	}
	if err := s.res.uploadBlock(ctx, target, data, first, final); err != nil {
		return err
	}
	s.mu.Lock()
	s.jobUploaded, s.jobLines, s.jobDone = true, s.jobLines+lines, final
	s.mu.Unlock()
	if final {
		return s.res.jobLogDone(ctx, s.jobLines)
	}
	return nil
}

// logBlock 是一份日志在上传之前攒的地方：按行写，每行前面带上这一行到达的时刻
// （写法同官方客户端的 PagingLogger，GitHub 页面按它显示每一行的时间）。
// 攒到 logPendingLimit 之后来的行不留在内存里，只记下丢了多少字节（dropped），取走这一块时在末尾写一行说明。
type logBlock struct {
	buf     bytes.Buffer
	part    []byte // 最后一段还没有见到换行的输出
	started bool   // 写过东西（之后结束时要传最后一块，哪怕是空的）
	dropped int64  // 因为攒满了没有留下的字节数（还没有在日志里说明过）
}

func (b *logBlock) write(data []byte, at time.Time) {
	b.started = true
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			b.part = append(b.part, data...)
			break
		}
		b.part = append(b.part, data[:i]...)
		b.emit(at, b.part)
		b.part = b.part[:0]
		data = data[i+1:]
	}
	for len(b.part) >= logLineLimit {
		b.emit(at, b.part[:logLineLimit])
		b.part = append(b.part[:0], b.part[logLineLimit:]...)
	}
}

// finish 把最后一段没有换行的输出当一行写出去。
func (b *logBlock) finish(at time.Time) {
	if len(b.part) > 0 {
		b.emit(at, b.part)
		b.part = b.part[:0]
	}
}

// emit 写出一行。这一块已经攒到上限时这一行不留下，只计数。
func (b *logBlock) emit(at time.Time, text []byte) {
	if b.buf.Len() >= logPendingLimit {
		b.dropped += int64(len(text)) + 1 // 连同行尾的换行
		return
	}
	b.writeLine(at, text)
}

func (b *logBlock) writeLine(at time.Time, text []byte) {
	b.buf.WriteString(resultsTime(at))
	b.buf.WriteByte(' ')
	b.buf.Write(text)
	b.buf.WriteByte('\n')
}

// take 取走攒下的内容，连同它有几行；调用方持锁。之前有丢掉的输出时，这一块的末尾有一行说明（算一行）。
func (b *logBlock) take(at time.Time) ([]byte, int64) {
	if b.dropped > 0 {
		b.writeLine(at, []byte(fmt.Sprintf(
			"The runner dropped %d bytes of log output because it could not be uploaded to GitHub fast enough.", b.dropped)))
		b.dropped = 0
	}
	out := append([]byte(nil), b.buf.Bytes()...)
	b.buf.Reset()
	return out, int64(bytes.Count(out, []byte{'\n'}))
}
