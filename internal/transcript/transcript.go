// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package transcript 给宿主应用留每个任务的实时记录（README「实时记录」）。
//
// 任务开始时 Runner 在状态目录的 jobs/ 下为它建一个文件（<任务编号>.ndjson），一行一条 JSON：第一条是任务的信息
// （来源、仓库、工作流、作业名、运行编号、分支、提交、步骤清单），之后按发生的先后记步骤的开始与结束、作业的输出，
// 最后一条是任务的结束结果。输出是明文（写入之前已经打过码），带本地时区的墙上时钟时间，到达之后很快写出。
//
// 这份记录只用于界面显示：单个任务的输出有上限，也只保留最近若干个任务；完整的内容以控制面或 GitHub 上的作业日志为准。
package transcript

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Version 是记录格式的版本号，写在每条记录的 v 里。
const Version = 1

// 来源（Info.Source 的取值）。
const (
	SourceControlPlane = "control_plane"
	SourceGitHub       = "github"
)

// 输出的两路（Output 记录的 stream）。
const (
	StreamStdout = "stdout"
	StreamStderr = "stderr"
)

// 记录种类（每条记录的 event）。
const (
	EventJobStarted      = "job_started"
	EventStepStarted     = "step_started"
	EventStepFinished    = "step_finished"
	EventOutput          = "output"
	EventOutputTruncated = "output_truncated"
	EventJobFinished     = "job_finished"
)

const (
	// FileExt 是记录文件的后缀。
	FileExt = ".ndjson"
	// DirName 是记录目录在状态目录下的名字。
	DirName = "jobs"

	// MaxOutputBytes 是单个任务的输出上限（只算 text）。到了之后不再记输出，写一条 output_truncated 说明。
	MaxOutputBytes = 2 << 20
	// KeepTasks / KeepAge 是保留范围：最多留这么多个任务的记录，超过这个天数的一律删除。
	KeepTasks = 20
	KeepAge   = 7 * 24 * time.Hour

	// chunkBytes 是一条输出记录里 text 的上限：同一步、同一路的几段输出合并到这个大小就写出一条。
	chunkBytes = 16 << 10
	// flushDelay 是输出到达之后最多攒多久：到了就写，不等到下一步。
	flushDelay = 100 * time.Millisecond
	// queue 是写入协程的队列长度；满了之后调用方等着（写入只受磁盘速度的限制，不丢输出）。
	queue = 512
	// closeWait 是收尾时等写入协程把记录写完的上限。
	closeWait = 2 * time.Second
)

// Step 是步骤清单里的一项。
type Step struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
}

// Info 是任务开始时就知道的信息。来源没有给出的项是空的，写出来时不带。
type Info struct {
	Source     string `json:"source"`
	TaskType   string `json:"task_type,omitempty"`
	Repository string `json:"repository,omitempty"`
	Workflow   string `json:"workflow,omitempty"`
	JobName    string `json:"job_name,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	RunNumber  int    `json:"run_number,omitempty"`
	RunAttempt int    `json:"run_attempt,omitempty"`
	EventName  string `json:"event_name,omitempty"`
	Ref        string `json:"ref,omitempty"`
	SHA        string `json:"sha,omitempty"`
	RunURL     string `json:"run_url,omitempty"`
	Steps      []Step `json:"steps,omitempty"`
}

// StepEvent 是一步的开始或结束。
type StepEvent struct {
	// Finished 为 false 是开始。为 true 是结束：Conclusion 是这一步的结论，Duration 是它用了多久。
	Finished   bool
	Index      int
	Name       string
	Conclusion string
	Duration   time.Duration
}

// Sink 收执行器交来的步骤事件与输出（executor.Context.Live）。
//
// 三个方法都可能在写作业日志的那个锁里被调用：实现里只把数据收下，不做费时间的事，也不回头调用执行器。
type Sink interface {
	// StepStarted：一步开始。index 是步骤序号，与作业日志里的相同。
	StepStarted(index int, name string)
	// StepFinished：一步结束。conclusion 取 success、failure、cancelled、timed_out、skipped 之一。
	StepFinished(index int, name, conclusion string)
	// Output：某一步到达了一段输出。text 是打过码的原始字节；stream 取 StreamStdout 或 StreamStderr。
	Output(step int, stream string, text []byte)
}

// Dir 是记录目录：状态目录下的 jobs。
func Dir(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, DirName)
}

// NewSink 把一份记录与步骤事件的接收方合成一个 Sink。
//
// rec 可为空（这个任务不写记录，只转交步骤事件）；onStep 可为空（每个步骤事件调用一次，Runner 在这里写标准输出的事件）。
// scrub 可为空：给出时输出文本先经它处理一遍——任务层把日志的脱敏交进来，登记过的令牌与密钥值在这里再换一次。
func NewSink(rec *Recorder, onStep func(StepEvent), scrub func(string) string) Sink {
	return &sink{rec: rec, onStep: onStep, scrub: scrub, now: time.Now}
}

type sink struct {
	mu      sync.Mutex
	started map[int]time.Time    // 步骤序号 → 开始的时刻（算每一步用了多久）
	tails   map[streamKey][]byte // 每一步、每一路压着的没到齐的字符（见 splitTail）

	rec    *Recorder
	onStep func(StepEvent)
	scrub  func(string) string
	now    func() time.Time
}

type streamKey struct {
	step   int
	stream string
}

func (s *sink) StepStarted(index int, name string) {
	s.mu.Lock()
	if s.started == nil {
		s.started = map[int]time.Time{}
	}
	s.started[index] = s.now()
	s.mu.Unlock()
	s.rec.StepStarted(index, name)
	if s.onStep != nil {
		s.onStep(StepEvent{Index: index, Name: name})
	}
}

func (s *sink) StepFinished(index int, name, conclusion string) {
	var took time.Duration
	s.mu.Lock()
	if at, ok := s.started[index]; ok {
		took = s.now().Sub(at)
		delete(s.started, index)
	}
	// 这一步的两路都不会再有输出了：压着的没到齐的字符（进程在字符中间结束，或者输出本来就不是文本）照原样放出
	var rest []streamKey
	var restText [][]byte
	for _, stream := range [...]string{StreamStdout, StreamStderr} {
		if held := s.tails[streamKey{index, stream}]; len(held) > 0 {
			rest = append(rest, streamKey{index, stream})
			restText = append(restText, held)
			delete(s.tails, streamKey{index, stream})
		}
	}
	s.mu.Unlock()
	for i, key := range rest {
		s.rec.Output(key.step, key.stream, restText[i])
	}
	if took < 0 {
		took = 0
	}
	s.rec.StepFinished(index, name, conclusion, took)
	if s.onStep != nil {
		s.onStep(StepEvent{Finished: true, Index: index, Name: name, Conclusion: conclusion, Duration: took})
	}
}

func (s *sink) Output(step int, stream string, text []byte) {
	if len(text) == 0 {
		return
	}
	s.mu.Lock()
	key := streamKey{step, stream}
	if held := s.tails[key]; len(held) > 0 {
		text = concat(held, text)
	}
	s.mu.Unlock()
	if s.scrub != nil {
		if t := s.scrub(string(text)); t != "" {
			text = []byte(t)
		} else {
			return
		}
	}
	head, tail := splitTail(text)
	s.mu.Lock()
	if len(tail) > 0 {
		if s.tails == nil {
			s.tails = map[streamKey][]byte{}
		}
		s.tails[key] = bytes.Clone(tail)
	} else {
		delete(s.tails, key)
	}
	s.mu.Unlock()
	s.rec.Output(step, stream, head)
}

// splitTail 把 b 的结尾那段还没到齐的 UTF-8 字符留下来（至多 3 个字节）。
// 输出是一段一段到达的，一个汉字可能正好被切在两段的接缝上：分成两条记录写，读出来就是两个残字。
// 留到下一段到了拼起来再放；到一步结束时还没到齐的照原样放出（见 StepFinished）。
// 结尾不是 UTF-8 的开头字节与它的续字节时（ASCII，或者根本不是文本）什么都不留。
func splitTail(b []byte) (head, tail []byte) {
	for n := 1; n <= 4 && n <= len(b); n++ {
		c := b[len(b)-n]
		switch {
		case c < 0x80 || c >= 0xF8:
			return b, nil
		case c < 0xC0:
			continue // 续字节：再看前一个
		}
		// c 是一个字符的开头：它要求的字节数比现有的多，这一截就没有到齐
		size := 3
		if c < 0xE0 {
			size = 2
		} else if c >= 0xF0 {
			size = 4
		}
		if n < size {
			return b[:len(b)-n], b[len(b)-n:]
		}
		return b, nil
	}
	return b, nil
}

func concat(a, b []byte) []byte {
	out := make([]byte, 0, len(a)+len(b))
	out = append(out, a...)
	return append(out, b...)
}

// Sweep 清理过期的记录：只留最近 keep 个任务的记录（keep <= 0 取 KeepTasks），比 age 早的一律删除（age <= 0 取 KeepAge）。
// 只看后缀是 FileExt 的普通文件，别的不碰。返回删掉的文件数。
func Sweep(dir string, keep int, age time.Duration) int {
	if dir == "" {
		return 0
	}
	if keep <= 0 {
		keep = KeepTasks
	}
	if age <= 0 {
		age = KeepAge
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	type rec struct {
		name string
		at   time.Time
	}
	var recs []rec
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), FileExt) {
			continue
		}
		if fi, err := e.Info(); err == nil {
			recs = append(recs, rec{name: e.Name(), at: fi.ModTime()})
		}
	}
	// 新的在前：留下的都是靠前的 keep 个，而且没有到年龄
	for i := 1; i < len(recs); i++ {
		for j := i; j > 0 && recs[j].at.After(recs[j-1].at); j-- {
			recs[j], recs[j-1] = recs[j-1], recs[j]
		}
	}
	now := time.Now()
	removed := 0
	for i, r := range recs {
		if i < keep && now.Sub(r.at) <= age {
			continue
		}
		if err := os.Remove(filepath.Join(dir, r.name)); err == nil {
			removed++
		}
	}
	return removed
}

// validID：任务号能不能当文件名——只允许字母、数字、下划线和连字符（与隔离后端给任务目录起名时的规矩相同）。
func validID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
