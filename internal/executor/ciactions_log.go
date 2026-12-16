// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// ci.actions 作业的日志文件（PROTOCOL §3.14）：一个作业一个文件，每一步的完整输出都在里面，任务结束前上传给控制面。
//
//	NDJSON——一行一个 JSON 对象，UTF-8，\n 分隔：
//	  {"v":1,"kind":"header","task_id":"…","job":"…"}                        整个文件一条，在最前
//	  {"v":1,"kind":"step","step":N,"phase":"start","name":"…","shell":"…"}   每一步开始前
//	  {"v":1,"kind":"out","step":N,"stream":"out|err","data":"<base64>","elapsed_ms":N}   输出：data 是原始字节的 base64；
//	                                                                            elapsed_ms 是这段输出到达时距本步骤开始的毫秒数
//	  {"v":1,"kind":"step","step":N,"phase":"end","outcome":"…","conclusion":"…","duration_ms":N,"exit_code":N}
//	  {"v":1,"kind":"end","truncated":false}                                  整个文件一条，在最后
//
// stdout 与 stderr 合成一路：按到达的先后写，每条记录只属于一个流。同 actions/runner，另有两个虚拟步骤——
// 编号 0 的 Set up job（预检与初始化）和编号「步骤数 + 1」的 Complete job（outputs 求值与收尾）。
// 这两步的结论只看它们自己出没出错（同 GitHub）：预检或初始化求值失败时 Set up job 才是 failure，outputs 求值失败时
// Complete job 才是 failure；业务步骤失败、作业被取消或超时，它们照样是 success。
//
// 步骤的开始、输出、结束同时转给步骤观察者（Context.Steps，可为空），GitHub 任务来源的 Runner 用它向 GitHub 上报。
// 观察者收到的输出与这里记的是同一份（打过码的），而且不随这份日志的成败与上限走：日志建不出来、超限了，观察者照常收到。
//
// 步骤的开始、结束与输出还交给宿主通道（Context.Live，可为空）：宿主应用据此显示步骤进度与实时输出（README「宿主集成」）。
// 它与步骤观察者收到的内容相同，只是 stdout 与 stderr 分开交；同样不随这份日志的成败与上限走，也不等这里攒批——到了就交。
//
// 文件放在任务目录外的辅助目录里（TaskDir.AuxDir）：任务目录是以可写方式交给作业的，放在里面作业就能改；
// bwrap 沙箱根本看不到辅助目录。强隔离之外（工作目录后端）它只是不在任务工作目录里，挡不住同一个系统用户。
//
// 日志是尽力而为的：建不出文件、写到一半盘满了，作业照常跑完、照常有结论，只是没有日志（Outcome.JobLog 为空）。
//
// 大小有上限（OHPCD_RUNNER_JOB_LOG_MAX_BYTES，缺省 16 MiB），按**整份日志文件的字节数**计——含 JSON 包装与 base64，
// 也就是上传时的请求体大小。控制面限制的是请求体字节数，两边配成相同的值时，日志不会因为太大被拒。
// 为此输出不记到上限为止：文件写到距上限还差 jobLogTailRoom 的地方就不再记输出，留出的这一块给超限之后其余步骤的
// start / end 与末行。保留的是开头的部分，丢的是之后的（末行的 truncated 置为 true）。之后的步骤太多、连这一块也放不下时，
// 放不下的步骤整对 start / end 都不写——整份日志始终不超过上限。
//
// 结果文件里每一步的 stdout_tail / stderr_tail 照旧由隔离后端的 tailWriter 各留末尾 1 KiB，与这里互不相干：
// 日志缺失时页面拿它们兜底（PROTOCOL §3.14）。

package executor

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
)

const (
	// jobLogChunk 是一条 out 记录解码后的上限：小块的输出先攒着，攒满一条、换了流或者这一步结束了才落。
	jobLogChunk = 8 * 1024
	// jobLogTailRoom 是输出不记到上限为止、留给其余记录的余量：超限之后，后面每一步的 start / end 与末行照写，
	// 写的就是这一块（一步两条记录约三百字节，够二三十步）。
	jobLogTailRoom = 8 * 1024
	// jobLogFile 是日志正文在辅助目录里的文件名。
	jobLogFile = "job-log.ndjson"
	// 两个虚拟步骤的名字，同 GitHub。
	jobLogSetup    = "Set up job"
	jobLogComplete = "Complete job"

	jobLogKindHeader = "header"
	jobLogKindStep   = "step"
	jobLogKindOut    = "out"
	jobLogKindEnd    = "end"

	jobLogPhaseStart = "start"
	jobLogPhaseEnd   = "end"
)

var (
	// jobLogEndLineLen 是末行（end 记录）至多的字节数。
	jobLogEndLineLen = len(mustLine(logEnd{V: 1, Kind: jobLogKindEnd, Truncated: false}))
	// jobLogEndRoom 是无论日志多长都一定要写的两条记录至多的字节数：末行，与开头留在内存里的 Set up job 的 end
	// （它留在内存里、作业结束才写，所以先按最大的留位置）。算输出能记到哪儿之前先把它扣掉。
	jobLogEndRoom = jobLogEndLineLen + stepEndRoom(0)
)

// stepEndRoom 是第 step 步 end 记录至多的字节数：结论取最长的写法（timed_out / cancelled 都是 9 个字符），耗时与退出码取
// 整数的极值。start 记录写出之前要先给它的 end 留位置，所以按最大的算。
func stepEndRoom(step int) int {
	took, code := int64(math.MaxInt64), math.MinInt
	return len(mustLine(logStepEnd{V: 1, Kind: jobLogKindStep, Step: step, Phase: jobLogPhaseEnd,
		Outcome: "timed_out", Conclusion: "cancelled", DurationMs: &took, ExitCode: &code}))
}

// outRecordLen 是一条 out 记录写出来的字节数：prefixLen 是记录开头（到 stream 的值之前）的长度，data 是 n 个字节的 base64，
// tailLen 是 data 之后 elapsed_ms 字段的长度（不带这个字段时为 0）。
func outRecordLen(prefixLen, n, tailLen int) int {
	return prefixLen + len(isolation.StreamErr) + len(`","data":"`) + base64.StdEncoding.EncodedLen(n) + len(`"}`) + 1 + tailLen
}

// outDataRoom：还能写 room 个字节时，一条 out 记录至多装得下几个字节的输出（base64 每 3 个字节编成 4 个字符）。
// 负数或零都表示连一个字节都装不下。
func outDataRoom(room, prefixLen, tailLen int) int {
	return 3 * ((room - outRecordLen(prefixLen, 0, tailLen)) / 4)
}

/* ───────── 记录 ───────── */

// 日志里的记录。字段顺序就是文件里的键顺序（out 记录手工拼，见 writeOutLocked），与 PROTOCOL §3.14 的示例一致。
type logHeader struct {
	V      int    `json:"v"`
	Kind   string `json:"kind"`
	TaskID string `json:"task_id"`
	Job    string `json:"job"`
}

type logStepStart struct {
	V     int    `json:"v"`
	Kind  string `json:"kind"`
	Step  int    `json:"step"`
	Phase string `json:"phase"`
	Name  string `json:"name"`
	Shell string `json:"shell,omitempty"` // 这一步用的 shell 写法；没定下来（跳过、shell 求值失败）就不带
}

type logStepEnd struct {
	V          int    `json:"v"`
	Kind       string `json:"kind"`
	Step       int    `json:"step"`
	Phase      string `json:"phase"`
	Outcome    string `json:"outcome"`
	Conclusion string `json:"conclusion"`
	// DurationMs 与结果文件里同一步的 duration_ms 一致：没起进程的步骤没有（虚拟步骤除外，它们量的是自己那一段）
	DurationMs *int64 `json:"duration_ms,omitempty"`
	// ExitCode 同理：没起进程、被信号杀死为 null；虚拟步骤恒为 null
	ExitCode *int `json:"exit_code"`
}

type logEnd struct {
	V         int    `json:"v"`
	Kind      string `json:"kind"`
	Truncated bool   `json:"truncated"`
}

// mustLine 是一条记录写出来的字节（含结尾的换行）；只有字符串与整数，序列化失败只会是代码写错了。
func mustLine(v any) []byte {
	b, err := marshalJSON(v, "")
	if err != nil {
		panic("作业日志的记录序列化失败：" + err.Error())
	}
	return b
}

/* ───────── 写入器 ───────── */

// jobLog 一边跑一边写：其余记录顺序落盘，开头三条留在内存里（见 head）。
type jobLog struct {
	mu   sync.Mutex
	head bytes.Buffer // header + Set up job 的 start / end。Set up job 何时结束、有没有出错，作业跑起来之后才知道——这一段最后才定稿
	f    *os.File     // Set up job 之后的所有记录
	path string

	max int64 // 上限：整份日志文件的字节数
	// size 是已经落定的字节数：开头留在内存里的那几条，加上写进正文文件的每一条（含换行）。
	// 还没写的记录（攒着的输出、给 end 留的位置）不在这里，用到时另行扣除。
	size int64
	// omit：之后的步骤记录不写了。超限之后步骤的 start / end 照写，写的是 jobLogTailRoom 那一块；之后的步骤太多、
	// 连它也放不下时，从放不下的那一步起整对不写——只写 start 不写 end，读的人会对不上。
	omit      bool
	truncated bool // 有内容因为超限被丢：输出，或放不下的步骤记录

	err           error  // 第一次写失败；之后什么都不写，finish 报错
	closed        bool   // 文件已关（收尾或丢弃之后）
	pending       []byte // 攒着的输出，属于 pendingStream、归 step 这一步
	pendingStream string
	pendingTail   []byte           // 攒着的这条记录 data 之后的 elapsed_ms 字段（","elapsed_ms":N；不带就是空）
	step          int              // 当前步骤号：out 记录挂在它下面
	stepAt        time.Time        // 当前步骤何时开始：out 记录的 elapsed_ms 从它算起（零值 = 还没开始，就不带 elapsed_ms）
	prefix        []byte           // 当前步骤 out 记录的开头（到 stream 的值之前），拼记录、量长度都用它
	line, enc     []byte           // 拼记录用的两块缓冲，重复用
	now           func() time.Time // 现在几点；nil = time.Now（测试换成受控的时钟）
	obs           StepObserver     // 步骤观察者（Context.Steps）；nil = 没有，只写日志
	live          transcript.Sink  // 宿主通道（Context.Live）；nil = 没有
	names         map[int]string   // 每一步的显示名，按步骤号（交给宿主通道的结束事件要带上它；有宿主通道时才记）

	steps      int           // 步骤总数：Complete job 的编号是 steps + 1
	setupAt    time.Time     // Set up job 从何时开始
	setupFor   time.Duration // 预检 + 初始化用了多久
	completeAt time.Time     // Complete job 从何时开始（零值 = 还没开始）

	setupFail    bool // 预检或初始化求值失败，作业败在 Set up job 这一步上：它的结论才是 failure
	completeFail bool // outputs 求值失败，败在 Complete job 这一步上：它的结论才是 failure

	mask *masker           // 这个作业的密钥打码；nil = 没有密钥，输出到了就记
	held map[string][]byte // 打码层压着的尾巴，每一路输出各一份（有了 mask 才建）
}

// newJobLog 建一个作业的日志：文件建在辅助目录里，开头写好 header 与 Set up job 的 start。
// max <= 0 取缺省上限。obs 是步骤观察者（可为空）：作业日志建不出来时仍然返回一个只把步骤事件转给 obs 的写入器
// 和那个错误，这样 GitHub 任务来源的作业照样有步骤状态与日志。
func newJobLog(dir *isolation.TaskDir, taskID, job string, steps int, max int64, obs StepObserver) (*jobLog, error) {
	if max <= 0 {
		max = config.DefaultJobLogMaxBytes
	}
	aux := dir.AuxDir()
	if err := os.MkdirAll(aux, 0o755); err != nil {
		return newBareJobLog(steps, obs), err
	}
	path := filepath.Join(aux, jobLogFile)
	// 只由 Runner 进程建、Runner 进程写：已经有一个同名文件（不该发生）就算建不出来，不去覆盖别人的
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return newBareJobLog(steps, obs), err
	}
	l := &jobLog{f: f, path: path, max: max, steps: steps, obs: obs}
	now := l.clock()
	l.setupAt, l.stepAt = now, now // Set up job 从此刻开始
	l.head.Write(mustLine(logHeader{V: 1, Kind: jobLogKindHeader, TaskID: taskID, Job: job}))
	l.head.Write(mustLine(logStepStart{V: 1, Kind: jobLogKindStep, Step: 0, Phase: jobLogPhaseStart, Name: jobLogSetup}))
	l.size = int64(l.head.Len())
	l.setStepLocked(0)
	l.observeStart(0, jobLogSetup, now)
	return l, nil
}

// newBareJobLog 造一个不写文件的作业日志（文件建不出来时用）：步骤事件照常转给观察者，日志记录一条也不写。
func newBareJobLog(steps int, obs StepObserver) *jobLog {
	l := &jobLog{steps: steps, obs: obs, err: errors.New("作业日志的文件建不出来")}
	now := l.clock()
	l.setupAt, l.stepAt = now, now
	l.setStepLocked(0)
	l.observeStart(0, jobLogSetup, now)
	return l
}

// 下面三个把步骤的开始、输出、结束转给步骤观察者；没有观察者时什么都不做。调用方持锁。
// 开始与结束同时交给宿主通道；输出在知道是哪一路的地方交（WriteOutput、releaseHeldLocked），见 liveOutput。

func (l *jobLog) observeStart(step int, name string, at time.Time) {
	if l.obs != nil {
		l.obs.StepStart(step, name, at)
	}
	if l.live != nil {
		if l.names == nil {
			l.names = map[int]string{}
		}
		l.names[step] = name
		l.live.StepStarted(step, name)
	}
}

func (l *jobLog) observeEnd(step int, conclusion string, at time.Time) {
	if l.obs != nil {
		l.obs.StepEnd(step, conclusion, at)
	}
	if l.live != nil {
		l.live.StepFinished(step, l.names[step], conclusion)
	}
}

func (l *jobLog) observeOutput(step int, data []byte) {
	if l.obs != nil && len(data) > 0 {
		l.obs.StepOutput(step, data)
	}
}

// liveOutput 把一段（已经打过码的）输出交给宿主通道：到了就交，不攒批。调用方持锁。
func (l *jobLog) liveOutput(step int, stream string, p []byte) {
	if l.live == nil || len(p) == 0 {
		return
	}
	name := transcript.StreamStdout
	if stream == isolation.StreamErr {
		name = transcript.StreamStderr
	}
	l.live.Output(step, name, p)
}

// setLive 给这份日志配上宿主通道（Context.Live）。要在第一步的输出到达之前调——日志建好时 Set up job 已经开始，
// 它的开始事件在这里补交。
func (l *jobLog) setLive(live transcript.Sink) {
	if l == nil || live == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.live = live
	l.names = map[int]string{0: jobLogSetup}
	live.StepStarted(0, jobLogSetup)
}

// 下面每个方法都可以对着 nil 调用（这个作业没有日志），写失败之后也都成了空操作。

// sink 把作业日志变成交给隔离后端的合并输出入口（RunSpec.Output）。没有日志就返回 nil——
// 不要把 nil 指针直接装进接口，那不是接口的 nil，后端会白接一路。
func (l *jobLog) sink() isolation.OutputSink {
	if l == nil {
		return nil
	}
	return l
}

// setupEnd：预检与初始化做完（Set up job 这一段结束）。它的 end 记录等作业结束再写，见 finish。
func (l *jobLog) setupEnd() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setupFor = l.clock().Sub(l.setupAt)
	l.observeEnd(0, virtualConclusion(l.setupFail), l.clock())
}

// setupFailed：预检不过或初始化求值失败，整个作业败在 Set up job 这一步上（步骤一个不跑）。
// 只有这时 Set up job 的结论才是 failure；业务步骤失败不算（同 GitHub）。
func (l *jobLog) setupFailed() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setupFail = true
}

// completeFailed：outputs 求值失败，败在 Complete job 这一步上：只有这时它的结论才是 failure。
func (l *jobLog) completeFailed() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.completeStartLocked() // 这一段还没开始时（不应该出现）先开始，end 才对得上 start
	l.completeFail = true
}

// stepStart 在一步开始前写 start 记录。name 是展示名；shell 是这一步用的 shell 写法，空 = 不带。
// 之后到达的输出都记在这一步名下。
func (l *jobLog) stepStart(step int, name, shell string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock()
	l.observeStart(step, name, now)
	// 日志写不了、或者这一步的记录放不下了，开始记录都不写；但之后的输出仍算这一步的（步骤观察者要用）
	if l.err == nil {
		l.flushLocked() // 上一步的输出都归上一步
		if line, ok := l.marshalLine(logStepStart{V: 1, Kind: jobLogKindStep, Step: step, Phase: jobLogPhaseStart, Name: name, Shell: shell}); ok && l.stepFitsLocked(line, step) {
			l.writeLocked(line)
		}
	}
	l.setStepLocked(step)
	l.stepAt = now // 这一步从此刻开始：它的 out 记录的 elapsed_ms 从这里算起
}

// setMasker 给这份日志配上密钥打码：之后记下的输出里，登记过的密钥值都换成 ***。要在第一步的输出到达之前调。
func (l *jobLog) setMasker(m *masker) {
	if l == nil || m == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mask = m
	l.held = map[string][]byte{}
}

// releaseHeldLocked 把打码层压着的尾巴放出来：一步结束了（这一路不会再有输出），或者整份日志收尾。调用方持锁。
// 日志写不了、或者这一步的记录已经不写了，尾巴只交给步骤观察者。
func (l *jobLog) releaseHeldLocked() {
	if l.mask == nil {
		return
	}
	for _, stream := range []string{isolation.StreamOut, isolation.StreamErr} {
		held := l.held[stream]
		l.held[stream] = nil
		if out := l.mask.release(held); len(out) > 0 {
			l.observeOutput(l.step, out)
			l.liveOutput(l.step, stream, out)
			if l.err == nil && !l.omit {
				l.writeOutputLocked(stream, out)
			}
		}
	}
}

// stepEnd 在一步结束后写 end 记录，值取自结果文件里同一步（rec 就是随后放进结果文件的那一份）。
func (l *jobLog) stepEnd(rec *stepResult) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseHeldLocked() // 压着的尾巴先放出来，归这一步（步骤观察者也要在结束之前收到它）
	l.observeEnd(rec.Number, rec.Conclusion, l.clock())
	if l.err != nil || l.omit {
		return
	}
	l.flushLocked() // 这一步的输出都归它
	l.bodyLine(logStepEnd{V: 1, Kind: jobLogKindStep, Step: rec.Number, Phase: jobLogPhaseEnd,
		Outcome: rec.Outcome, Conclusion: rec.Conclusion, DurationMs: rec.DurationMs, ExitCode: rec.ExitCode})
}

// completeStart：步骤都跑完了，Complete job（outputs 求值与收尾）从现在开始。
func (l *jobLog) completeStart() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.completeStartLocked()
}

// finish 收尾：写 Complete job 的 end 与文件末行，关文件，给开头的 Set up job 补上 end。
// 两个虚拟步骤的结论只看它们自己出没出错（setupFailed / completeFailed），不取作业结论。
// 返回交给任务层上传的日志；没写成返回错误（调用方当作没有日志）。
func (l *jobLog) finish() (*JobLog, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseHeldLocked() // 最后一步的尾巴（没走到 stepEnd 的除外）
	l.completeStartLocked()
	l.flushLocked()
	completeTook := l.clock().Sub(l.completeAt).Milliseconds()
	complete := virtualConclusion(l.completeFail)
	l.observeEnd(l.steps+1, complete, l.clock())
	if !l.omit { // Complete job 的 start 没写下时（放不下），end 也不写
		l.bodyLine(logStepEnd{V: 1, Kind: jobLogKindStep, Step: l.steps + 1, Phase: jobLogPhaseEnd,
			Outcome: complete, Conclusion: complete, DurationMs: &completeTook})
	}
	l.bodyLine(logEnd{V: 1, Kind: jobLogKindEnd, Truncated: l.truncated})
	l.closeLocked()
	if l.err != nil {
		return nil, l.err
	}
	setupTook := l.setupFor.Milliseconds()
	setup := virtualConclusion(l.setupFail)
	l.head.Write(mustLine(logStepEnd{V: 1, Kind: jobLogKindStep, Step: 0, Phase: jobLogPhaseEnd,
		Outcome: setup, Conclusion: setup, DurationMs: &setupTook}))
	return &JobLog{Head: bytes.Clone(l.head.Bytes()), Path: l.path}, nil
}

// virtualConclusion 是一个虚拟步骤的结论：它那一段出了错才是 failure，否则 success（同 GitHub）。
func virtualConclusion(failed bool) string {
	if failed {
		return "failure"
	}
	return "success"
}

// discard 放掉日志文件：作业没走到收尾就返回了（执行器出错、被中止），这份日志不会上传。
// 收过尾（finish）之后它是空操作。
func (l *jobLog) discard() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closeLocked()
}

// closeLocked 关文件，只关一次；调用方持锁。
func (l *jobLog) closeLocked() {
	if l.closed {
		return
	}
	l.closed = true
	if err := l.f.Close(); l.err == nil {
		l.err = err
	}
}

// WriteOutput 实现 isolation.OutputSink：子进程的 stdout / stderr 每到达一段就调一次，两个流各在一个协程里调。
// 不返回错误——收不下来（盘满、超限）就丢，不能让子进程因此出错。
func (l *jobLog) WriteOutput(stream string, p []byte) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(p) == 0 {
		return
	}
	// 登记了密钥：先打码。结尾可能是某个密钥开头的那一截压着不放，等这一路的下一段到了再定
	if l.mask != nil {
		p, l.held[stream] = l.mask.filter(l.held[stream], p)
		if len(p) == 0 {
			return
		}
	}
	// 步骤观察者收到的与日志记下的是同一份（打过码的）输出；日志写不了、超限了都不影响它
	l.observeOutput(l.step, p)
	l.liveOutput(l.step, stream, p)
	if l.err != nil || l.truncated {
		return
	}
	l.writeOutputLocked(stream, p)
}

// writeOutputLocked 把一段（已经打过码的）输出记到当前步骤名下；调用方持锁。
func (l *jobLog) writeOutputLocked(stream string, p []byte) {
	arrived := l.clock() // 这次到达的时刻：这次写入拆成的每一条记录，最早的一段输出都是现在到的这段
	// room：攒着的这条记录还能再装几个字节。新记录从手头这段开始，先按到达时刻备好它的 elapsed_ms
	room := func() int {
		if len(l.pending) == 0 {
			l.stampLocked(arrived)
		}
		return l.pendingRoomLocked()
	}
	for len(p) > 0 {
		// 换了流，或者再放就超过一条的上限：先把攒着的写成记录——一条记录里只有一个流
		if len(l.pending) > 0 && (l.pendingStream != stream || len(l.pending)+len(p) > jobLogChunk) {
			l.flushLocked()
		}
		// 这一条还能装几个字节：一条记录解码后至多 jobLogChunk，同时写下去之后文件不能超过输出能记到的地方
		n := min(len(p), jobLogChunk-len(l.pending), room())
		if n > 0 {
			if len(l.pending) == 0 {
				l.pendingStream = stream
			}
			l.pending = append(l.pending, p[:n]...)
			p = p[n:]
		}
		if len(l.pending) == jobLogChunk {
			l.flushLocked()
		}
		if len(p) > 0 && room() == 0 {
			// 没地方了：把装得下的写下，这次写入剩下的与之后的输出都不再记。
			// 额度没用完时会继续收（上面的 n 按它封顶），所以走到这里一定是真的放不下了
			l.flushLocked()
			l.truncated = true
			return
		}
	}
}

// clock 是现在几点：作业日志里所有时刻都从这里取（测试换成受控的时钟，elapsed_ms 之类的就可以断言确切的值）。
func (l *jobLog) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// stampLocked 为一条新记录备好 data 之后的 elapsed_ms 字段：at 是这条记录里最早一段输出的到达时刻，elapsed_ms 是它距
// 本步骤开始的毫秒数。步骤还没开始（不应该出现）时拿不到起点，就不带这个字段。调用方持锁。
func (l *jobLog) stampLocked(at time.Time) {
	l.pendingTail = l.pendingTail[:0]
	if l.stepAt.IsZero() {
		return
	}
	ms := max(0, at.Sub(l.stepAt).Milliseconds())
	l.pendingTail = append(l.pendingTail, `,"elapsed_ms":`...)
	l.pendingTail = strconv.AppendInt(l.pendingTail, ms, 10)
}

// pendingRoomLocked 是攒着的这条记录还能再装几个字节：写下去之后，文件不能超过输出能记到的地方。调用方持锁。
func (l *jobLog) pendingRoomLocked() int {
	return max(0, outDataRoom(int(l.outLimitLocked()-l.size), len(l.prefix), len(l.pendingTail))-len(l.pending))
}

// outLimitLocked 是输出能记到哪儿（文件的字节数）。上限里先扣掉两块无论日志多长都要写的东西：
// 末行与 Set up job 的 end 记录（jobLogEndRoom），以及超限之后其余步骤的 start / end 要用的 jobLogTailRoom。
func (l *jobLog) outLimitLocked() int64 {
	return l.max - jobLogTailRoom - int64(jobLogEndRoom)
}

// stepFitsLocked：第 step 步的 start（line）与 end 两条记录写下去之后，文件是否仍不超过上限。无论日志多长都要写的
// 两条——末行与开头的 Set up job 的 end（它留在内存里，最后才进文件）——先按 jobLogEndRoom 扣掉。调用方持锁。
func (l *jobLog) stepFitsLocked(line []byte, step int) bool {
	if l.size+int64(len(line)+stepEndRoom(step)) > l.max-int64(jobLogEndRoom) {
		// 放不下：从这一步起步骤记录都不写了。只在超限之后步骤特别多时才会走到这里（写的就是 jobLogTailRoom 那一块）
		l.omit, l.truncated = true, true
		return false
	}
	return true
}

// flushLocked 把攒着的输出写成一条记录；调用方持锁。
func (l *jobLog) flushLocked() {
	if len(l.pending) == 0 {
		return
	}
	l.writeOutLocked(l.pendingStream, l.pending)
	l.pending, l.pendingStream, l.pendingTail = l.pending[:0], "", l.pendingTail[:0]
}

var logOutPrefix = []byte(`{"v":1,"kind":"out","step":`)

// setStepLocked 把之后的 out 记录挂到第 step 步名下，并备好记录的开头（到 stream 的值之前）；调用方持锁。
func (l *jobLog) setStepLocked(step int) {
	l.step = step
	l.prefix = append(l.prefix[:0], logOutPrefix...)
	l.prefix = strconv.AppendInt(l.prefix, int64(step), 10)
	l.prefix = append(l.prefix, `,"stream":"`...)
}

// writeOutLocked 拼一条 out 记录：data 是标准 base64（不是 URL 安全变体），解码后不超过 jobLogChunk；
// data 之后是攒着的这条记录的 elapsed_ms 字段（pendingTail，可能没有）。写出来的字节数由 outRecordLen 算
// （pendingRoomLocked 靠它保证文件不超限）。调用方持锁。
func (l *jobLog) writeOutLocked(stream string, data []byte) {
	l.line = append(l.line[:0], l.prefix...)
	l.line = append(l.line, stream...)
	l.line = append(l.line, `","data":"`...)
	l.enc = base64.StdEncoding.AppendEncode(l.enc[:0], data)
	l.line = append(l.line, l.enc...)
	l.line = append(l.line, '"')
	l.line = append(l.line, l.pendingTail...)
	l.line = append(l.line, '}')
	l.line = append(l.line, '\n')
	l.writeLocked(l.line)
}

// marshalLine 把一条记录变成要写进正文的字节（含换行）；序列化不了记下错误。调用方持锁。
func (l *jobLog) marshalLine(v any) ([]byte, bool) {
	b, err := marshalJSON(v, "")
	if err != nil {
		l.err = err
		return nil, false
	}
	return b, true
}

// bodyLine 把一条记录写进正文文件；调用方持锁。
func (l *jobLog) bodyLine(v any) {
	if l.err != nil {
		return
	}
	if b, ok := l.marshalLine(v); ok {
		l.writeLocked(b)
	}
}

// writeLocked 把 b 写进正文文件，并记下字节数；调用方持锁。
func (l *jobLog) writeLocked(b []byte) {
	if l.err != nil {
		return
	}
	if _, err := l.f.Write(b); err != nil {
		l.err = err
		return
	}
	l.size += int64(len(b))
}

// completeStartLocked 是 completeStart 的持锁版本；调用方持锁。
func (l *jobLog) completeStartLocked() {
	if !l.completeAt.IsZero() {
		return
	}
	if l.err == nil && !l.omit {
		l.flushLocked()
	}
	l.completeAt = l.clock()
	l.observeStart(l.steps+1, jobLogComplete, l.completeAt)
	if l.err != nil || l.omit {
		return
	}
	line, ok := l.marshalLine(logStepStart{V: 1, Kind: jobLogKindStep, Step: l.steps + 1, Phase: jobLogPhaseStart, Name: jobLogComplete})
	if !ok || !l.stepFitsLocked(line, l.steps+1) {
		return
	}
	l.setStepLocked(l.steps + 1)
	l.stepAt = l.completeAt
	l.writeLocked(line)
}

/* ───────── 读回 ───────── */

// JobLog 是写成的作业日志，交给任务层上传（PROTOCOL §3.14）。它分两段，按先后拼起来才是完整的日志文件：
//   - Head：开头的几条记录（header、Set up job 的 start / end）。Set up job 何时结束、有没有出错，作业跑起来之后才知道，
//     所以这几条不落盘，最后才给出；
//   - Path：其余记录所在的文件（宿主路径，在任务目录外的辅助目录里；任务结束时随辅助目录一起清掉）。
//
// 日志没写成时 WriteError 说明原因、其余字段为空：任务层不上传，但把原因如实写进收尾进度（job_log）。
type JobLog struct {
	Head       []byte
	Path       string
	WriteError string
}

// Open 返回一份从头读的流（Head 在前、文件在后），用完要关。
// 正文文件经 os.Root 打开（以它所在的目录为根），打开之后确认是普通文件：正文是 Runner 自己放在辅助目录里的文件，
// 这个位置上如果是一个指向别处的符号链接或者别的不是普通文件的东西，不去读它。打开的方式与任务目录里的读取相同
// （非阻塞：工作目录后端里作业以同一个系统用户运行，碰得到辅助目录，可能把这个位置换成命名管道）。
func (l *JobLog) Open() (io.ReadCloser, error) {
	root, err := os.OpenRoot(filepath.Dir(l.Path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := isolation.OpenRegularFile(root, filepath.Base(l.Path))
	var pe *isolation.TaskPathError
	if errors.As(err, &pe) {
		return nil, errors.New("作业日志的正文不是普通文件")
	}
	if err != nil {
		return nil, err
	}
	return &jobLogReader{head: bytes.NewReader(l.Head), file: f}, nil
}

// Digest 读一遍算出整份日志的字节数与 sha256（十六进制）。流式读，不把文件整份读进内存。
func (l *JobLog) Digest() (size int64, sha256Hex string, err error) {
	rc, err := l.Open()
	if err != nil {
		return 0, "", err
	}
	defer rc.Close()
	h := sha256.New()
	size, err = io.Copy(h, rc)
	if err != nil {
		return 0, "", err
	}
	return size, hex.EncodeToString(h.Sum(nil)), nil
}

type jobLogReader struct {
	head *bytes.Reader
	file *os.File
}

func (r *jobLogReader) Read(p []byte) (int, error) {
	if r.head.Len() > 0 {
		return r.head.Read(p)
	}
	return r.file.Read(p)
}

func (r *jobLogReader) Close() error { return r.file.Close() }

// logShell 是写进日志的 shell：这一步实际用的 shell 写法；哪一级都没写就是平台缺省
// （Linux / macOS 是 bash，Windows 是 pwsh——与 shellTemplateFor 的缺省一致）。
func logShell(shell string, windows bool) string {
	if shell != "" {
		return shell
	}
	if windows {
		return "pwsh"
	}
	return "bash"
}
