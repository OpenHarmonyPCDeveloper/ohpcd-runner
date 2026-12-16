// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Recorder 给一个任务写实时记录。方法都可以对着 nil 调用（这个任务不写记录）。
//
// 方法只把要做的事排进队列，由一个协程按顺序写文件：同一步、同一路的几段输出在很短的时间里合并成一条记录，
// 步骤事件与结束记录之前先把攒着的输出写出去，记录的先后就是发生的先后。
type Recorder struct {
	taskID   string
	ch       chan func(*state)
	done     chan struct{}
	now      func() time.Time
	mu       sync.Mutex
	sentLast bool  // 结束记录已经排进去：之后不再收
	err      error // 写文件的错误（Close 交给调用方记进日志）
}

// Start 给一个任务开始写记录，第一条就是任务的信息。
//
// dir 是记录目录（空 = 不写记录，返回 nil 与 nil）。写不了（建不了目录、建不了文件）也返回 nil，原因在错误里：
// 记录只用于显示，写不了不影响任务。
func Start(dir, taskID string, info Info) (*Recorder, error) {
	return start(dir, taskID, info, time.Now)
}

func start(dir, taskID string, info Info, now func() time.Time) (*Recorder, error) {
	if dir == "" {
		return nil, nil
	}
	if !validID(taskID) {
		return nil, errors.New("任务号里有不适合做文件名的字符")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, taskID+FileExt)
	// 记录只由 Runner 进程建、Runner 进程写。这个位置上已经是一个链接时不去写它：写了就是写到别处去了。
	// 同一个任务再次执行（重试、续做）时接着上一次的写：文件里就有先后两组记录，每组各有一条 job_started。
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("记录文件的位置上是一个链接")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	r := &Recorder{taskID: taskID, ch: make(chan func(*state), queue), done: make(chan struct{}), now: now}
	go r.write(f, info)
	return r, nil
}

// StepStarted 记一步的开始。
func (r *Recorder) StepStarted(index int, name string) {
	if r == nil {
		return
	}
	r.send(func(st *state) {
		st.flush()
		st.line(stepRecord{record: st.head(EventStepStarted), StepIndex: index, Step: name})
	}, false)
}

// StepFinished 记一步的结束。
func (r *Recorder) StepFinished(index int, name, conclusion string, took time.Duration) {
	if r == nil {
		return
	}
	if took < 0 {
		took = 0
	}
	r.send(func(st *state) {
		st.flush()
		st.line(stepRecord{record: st.head(EventStepFinished), StepIndex: index, Step: name, Conclusion: conclusion, DurationMS: took.Milliseconds()})
	}, false)
}

// Output 记某一步到达的一段输出。text 用完即止，调用方可以接着用那块缓冲。
func (r *Recorder) Output(step int, stream string, text []byte) {
	if r == nil || len(text) == 0 {
		return
	}
	text = bytes.Clone(text)
	r.send(func(st *state) { st.output(step, stream, text) }, false)
}

// Finish 记任务的结束结果，此后这份记录不再收任何东西。
func (r *Recorder) Finish(outcome, conclusion string, isInfra bool, errMsg string) {
	if r == nil {
		return
	}
	r.send(func(st *state) {
		st.flush()
		st.line(jobFinished{record: st.head(EventJobFinished), Outcome: outcome, Conclusion: conclusion, IsInfra: isInfra, Error: errMsg})
	}, true)
}

// Close 等写入的协程把排进去的记录都写完（Finish 之后调用），返回写文件时遇到的第一个错误。
// 这个任务不写记录时返回 nil。
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	select {
	case <-r.done:
	case <-time.After(closeWait):
		return errors.New("记录没有写完：等待超时")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// send 把一件事排进队列。last 为 true 的是结束记录：排进去之后关上队列。队列满了就等着——写入只受磁盘速度的限制，不丢输出。
func (r *Recorder) send(fn func(*state), last bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sentLast {
		return
	}
	r.ch <- fn
	if last {
		r.sentLast = true
		close(r.ch)
	}
}

/* ───────── 记录 ───────── */

// record 是每条记录开头的三项。
type record struct {
	V     int    `json:"v"`
	T     string `json:"t"` // 本地时区的墙上时钟时间，毫秒
	Event string `json:"event"`
}

type jobStarted struct {
	record
	TaskID string `json:"task_id"`
	Info
}

type stepRecord struct {
	record
	StepIndex  int    `json:"step_index"`
	Step       string `json:"step"`
	Conclusion string `json:"conclusion,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

type outputRecord struct {
	record
	StepIndex int    `json:"step_index"`
	Stream    string `json:"stream"`
	Text      string `json:"text"`
}

type truncatedRecord struct {
	record
	LimitBytes int64 `json:"limit_bytes"`
}

type jobFinished struct {
	record
	Outcome    string `json:"outcome"`
	Conclusion string `json:"conclusion,omitempty"`
	IsInfra    bool   `json:"is_infra,omitempty"`
	Error      string `json:"error,omitempty"`
}

func stamp(t time.Time) string {
	return t.Format("2006-01-02T15:04:05.000Z07:00")
}

/* ───────── 写入 ───────── */

type state struct {
	f   *os.File
	err error // 第一次写失败：之后什么都不写，只把队列收干

	buf     []byte // 攒着的输出：同一步、同一路的几段合并成一条记录
	oStep   int
	oStream string
	oAt     time.Time // 攒着的这一条里最早一段到达的时刻
	written int64     // 已经写出的输出字节数（只算 text）
	full    bool      // 输出到了上限：之后的输出不再记

	now func() time.Time
	out bytes.Buffer
}

func (st *state) head(event string) record {
	return record{V: Version, T: stamp(st.now()), Event: event}
}

// line 写出一条记录（自带结尾的换行）。字符串里的 <、>、& 照原样写，不转义；无效的 UTF-8 换成替换字符。
func (st *state) line(v any) {
	if st.err != nil {
		return
	}
	st.out.Reset()
	enc := json.NewEncoder(&st.out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		st.err = err
		return
	}
	if _, err := st.f.Write(st.out.Bytes()); err != nil {
		st.err = err
	}
}

// output 收一段输出：同一步、同一路的接着攒，攒到一条记录的上限或者换了步骤、换了流再写。
func (st *state) output(step int, stream string, text []byte) {
	if st.full || st.err != nil {
		return
	}
	for len(text) > 0 {
		if len(st.buf) > 0 && (st.oStep != step || st.oStream != stream || len(st.buf)+len(text) > chunkBytes) {
			st.flush()
		}
		if len(st.buf) == 0 {
			st.oStep, st.oStream, st.oAt = step, stream, st.now()
		}
		n := min(len(text), chunkBytes-len(st.buf))
		st.buf = append(st.buf, text[:n]...)
		text = text[n:]
	}
}

// flush 把攒着的输出写成一条记录。到了单个任务的上限就只写到上限，再写一条 output_truncated。
func (st *state) flush() {
	if len(st.buf) == 0 {
		return
	}
	text := st.buf
	st.buf = nil
	if room := int64(MaxOutputBytes) - st.written; int64(len(text)) > room {
		text = text[:max(room, 0)]
	}
	if len(text) > 0 {
		st.line(outputRecord{record: record{V: Version, T: stamp(st.oAt), Event: EventOutput}, StepIndex: st.oStep, Stream: st.oStream, Text: string(text)})
		st.written += int64(len(text))
	}
	if st.written >= MaxOutputBytes {
		st.line(truncatedRecord{record: st.head(EventOutputTruncated), LimitBytes: MaxOutputBytes})
		st.full = true
	}
}

// write 是写入协程：先写任务信息，然后按排进来的先后写，最后一条是结束记录。
func (r *Recorder) write(f *os.File, info Info) {
	defer close(r.done)
	defer f.Close()
	st := &state{f: f, now: r.now}
	st.line(jobStarted{record: st.head(EventJobStarted), TaskID: r.taskID, Info: info})
	var timer *time.Timer
	var tick <-chan time.Time
	for {
		select {
		case fn, ok := <-r.ch:
			if !ok {
				r.mu.Lock()
				r.err = st.err
				r.mu.Unlock()
				return
			}
			fn(st)
			// 攒着的输出到了一条记录的上限就写；没有的话至多再等 flushDelay，不等到下一步
			if len(st.buf) == 0 || len(st.buf) >= chunkBytes {
				st.flush()
				tick = nil
				continue
			}
			if timer == nil {
				timer = time.NewTimer(flushDelay)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(flushDelay)
			}
			tick = timer.C
		case <-tick:
			tick = nil
			st.flush()
		}
	}
}
