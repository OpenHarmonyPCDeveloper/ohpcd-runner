// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

// 步骤观察者（Context.Steps）：每一步的开始、输出、结束都要通知到它，输出是打过码的；
// 作业日志建不出来、超限了，都不影响它收到。

type fakeObserver struct {
	events []string       // 按先后：start / out / end
	outs   map[int]string // 每一步收到的输出拼起来
	ats    []time.Time    // 开始与结束事件带的时间
}

func (o *fakeObserver) StepStart(step int, name string, at time.Time) {
	o.events = append(o.events, fmt.Sprintf("start %d %s", step, name))
	o.ats = append(o.ats, at)
}

func (o *fakeObserver) StepOutput(step int, data []byte) {
	if o.outs == nil {
		o.outs = map[int]string{}
	}
	o.outs[step] += string(data)
	o.events = append(o.events, fmt.Sprintf("out %d %s", step, data))
}

func (o *fakeObserver) StepEnd(step int, conclusion string, at time.Time) {
	o.events = append(o.events, fmt.Sprintf("end %d %s", step, conclusion))
	o.ats = append(o.ats, at)
}

// shape 是事件的次序，不看输出内容与分段：同一步的几段输出算一条（打码层会压着一截尾巴，稍后才放出来）。
func (o *fakeObserver) shape() []string {
	var out []string
	for _, ev := range o.events {
		if strings.HasPrefix(ev, "out ") {
			i := strings.IndexByte(ev[4:], ' ')
			if i >= 0 {
				ev = ev[:4+i]
			}
			if len(out) > 0 && out[len(out)-1] == ev {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}

func newObservedJobLog(t *testing.T, max int64, obs StepObserver) *jobLog {
	t.Helper()
	dir := &isolation.TaskDir{TaskID: "1113", Host: filepath.Join(t.TempDir(), "task-1113")}
	lg, err := newJobLog(dir, logTestTaskID, "build (linux)", 2, max, obs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lg.discard)
	return lg
}

func TestJobLogObserverEvents(t *testing.T) {
	obs := &fakeObserver{}
	lg := newObservedJobLog(t, 0, obs)
	mask := &masker{}
	mask.Add("hunter2-value")
	lg.setMasker(mask)
	clock := time.Now()
	lg.now = func() time.Time { return clock }

	lg.setupEnd()
	lg.stepStart(1, `Run echo`, "sh -e {0}")
	lg.WriteOutput(streamOut, []byte("hello hunter2-value world\n"))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "failure", Conclusion: "failure"})
	lg.stepStart(2, `Run next`, "")
	lg.stepEnd(&stepResult{Number: 2, Outcome: "skipped", Conclusion: "skipped"})
	lg.completeStart()
	lg.completeFailed()
	if _, err := lg.finish(); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"start 0 Set up job",
		"end 0 success",
		"start 1 Run echo",
		"out 1",
		"end 1 failure",
		"start 2 Run next",
		"end 2 skipped",
		"start 3 Complete job",
		"end 3 failure",
	}
	if got := obs.shape(); !reflect.DeepEqual(got, want) {
		t.Errorf("events:\n got %v\nwant %v", got, want)
	}
	if got := obs.outs[1]; got != "hello *** world\n" {
		t.Errorf("output of step 1 = %q", got)
	}
	// 开始、结束事件带的时间取自日志的时钟（第一条在建日志时就发出了，那时还是真实时钟）
	for _, at := range obs.ats[1:] {
		if !at.Equal(clock) {
			t.Errorf("event time = %v, want %v", at, clock)
		}
	}
}

// 整个作业跑下来观察者收到的事件：Set up job 在初始化做完时就结束（作业正常执行时也是），每一步有始有终，
// 最后是 Complete job。
func TestRunNotifiesEveryStepStartAndEnd(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash", "sh"))
	obs := &fakeObserver{}
	h.observer = obs
	h.mustRun(actionsPayload([]any{
		map[string]any{"run": "echo one", "shell": "sh"},
		map[string]any{"run": "exit 1", "shell": "sh"},
		map[string]any{"run": "echo never", "shell": "sh"},
	}, nil))

	want := []string{
		"start 0 Set up job",
		"end 0 success",
		"start 1 Run echo one",
		"out 1",
		"end 1 success",
		"start 2 Run exit 1",
		"out 2", // 进程以非零的退出码结束：Runner 自己的说明一行，在结束之前送到
		"end 2 failure",
		"start 3 Run echo never",
		"end 3 skipped",
		"start 4 Complete job",
		"end 4 success",
	}
	if got := obs.shape(); !reflect.DeepEqual(got, want) {
		t.Errorf("events:\n got %v\nwant %v", got, want)
	}
}

func TestJobLogObserverSeesOutputPastLimit(t *testing.T) {
	obs := &fakeObserver{}
	lg := newObservedJobLog(t, int64(jobLogEndRoom+jobLogTailRoom+4096), obs)
	lg.setupEnd()
	lg.stepStart(1, "Run", "")
	big := make([]byte, 64*1024)
	for i := range big {
		big[i] = 'x'
	}
	lg.WriteOutput(streamOut, big)
	if !lg.truncated {
		t.Fatal("the job log should have hit its limit")
	}
	lg.WriteOutput(streamOut, []byte("after the limit\n"))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	if got := obs.outs[1]; got != string(big)+"after the limit\n" {
		t.Errorf("observer got %d bytes, want %d", len(got), len(big)+len("after the limit\n"))
	}
}

func TestJobLogObserverWithoutLogFile(t *testing.T) {
	// 日志文件建不出来（同名文件已经在了）：步骤事件照样发给观察者，日志本身报错。
	obs := &fakeObserver{}
	dir := &isolation.TaskDir{TaskID: "1114", Host: filepath.Join(t.TempDir(), "task-1114")}
	if err := os.MkdirAll(dir.AuxDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir.AuxDir(), jobLogFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	lg, err := newJobLog(dir, logTestTaskID, "j", 1, 0, obs)
	if err == nil || lg == nil {
		t.Fatalf("newJobLog = (%v, %v), want an error and a bare writer", lg, err)
	}
	lg.stepStart(1, "Run", "")
	lg.WriteOutput(streamOut, []byte("still observed\n"))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	lg.setupFailed()
	lg.setupEnd()
	_, err = lg.finish()
	if err == nil || !strings.Contains(err.Error(), "建不出来") {
		t.Errorf("finish error = %v, want the log's own error", err)
	}
	want := []string{
		"start 0 Set up job",
		"start 1 Run",
		"out 1",
		"end 1 success",
		"end 0 failure",
		"start 2 Complete job",
		"end 2 success",
	}
	if got := obs.shape(); !reflect.DeepEqual(got, want) {
		t.Errorf("events:\n got %v\nwant %v", got, want)
	}
}
