// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 执行器把一步的开始、输出、结束交给宿主通道：Runner 写成标准输出的 step_started / step_finished，task_started 带上任务信息，
// 状态目录的 jobs/ 下有这个任务的实时记录。
func TestStepEventsAndTranscript(t *testing.T) {
	f := newFixture(t)
	f.cfg.Executors["stub.steps"] = "x"
	f.execs["stub.steps"] = &stubExec{typ: "stub.steps", fn: func(c *executor.Context) (*executor.Outcome, error) {
		if c.Live == nil {
			t.Error("执行器没有拿到宿主通道")
			return &executor.Outcome{Result: map[string]any{"ok": true}}, nil
		}
		c.Live.StepStarted(1, "only step")
		c.Live.Output(1, transcript.StreamStdout, []byte("hello\n"))
		c.Live.StepFinished(1, "only step", "success")
		return &executor.Outcome{Result: map[string]any{"ok": true}}, nil
	}}
	f.rebuild(f.fc.Ticket())
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-steps", Type: "stub.steps", Payload: map[string]any{"type": "stub.steps"}})
	// 跑主循环，把直到 task_finished 为止的事件都记下来
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	var all []Event
	deadline := time.After(5 * time.Second)
	for len(all) == 0 || all[len(all)-1].Event != "task_finished" {
		select {
		case e := <-f.events:
			all = append(all, e)
		case <-deadline:
			t.Fatalf("等不到 task_finished，收到的事件：%v", all)
		}
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Run：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有在关停后返回")
	}
	var started, stepStarted, stepFinished Event
	order := map[string]int{}
	for i, e := range all {
		order[e.Event] = i
		switch e.Event {
		case "task_started":
			started = e
		case "step_started":
			stepStarted = e
		case "step_finished":
			stepFinished = e
		}
	}
	if last := all[len(all)-1]; last.TaskID != "t-steps" || last.Outcome != "reported" {
		t.Errorf("task_finished 不对：%+v", last)
	}
	if started.TaskID != "t-steps" || started.Source != transcript.SourceControlPlane || started.TaskType != "stub.steps" || started.StepsTotal != 0 {
		t.Errorf("task_started 不对：%+v", started)
	}
	if stepStarted.TaskID != "t-steps" || stepStarted.Step != "only step" || stepStarted.StepIndex == nil || *stepStarted.StepIndex != 1 ||
		stepStarted.Conclusion != "" || stepStarted.DurationMS != 0 {
		t.Errorf("step_started 不对：%+v", stepStarted)
	}
	if stepFinished.Step != "only step" || stepFinished.StepIndex == nil || *stepFinished.StepIndex != 1 || stepFinished.Conclusion != "success" {
		t.Errorf("step_finished 不对：%+v", stepFinished)
	}
	if order["task_started"] >= order["step_started"] || order["step_started"] >= order["step_finished"] || order["step_finished"] >= order["task_finished"] {
		t.Errorf("事件的先后不对：%v", order)
	}
	// 事件的 JSON：序号为 0 时也要写出来（Set up job 的序号是 0），没有的字段不带
	b, _ := json.Marshal(Event{Event: "step_started", Step: "Set up job", StepIndex: intp(0)})
	if string(b) != `{"event":"step_started","at":"0001-01-01T00:00:00Z","step":"Set up job","step_index":0}` {
		t.Errorf("step_started 的 JSON 不对：%s", b)
	}
	if b, _ := json.Marshal(Event{Event: "task_started"}); strings.Contains(string(b), "step_index") || strings.Contains(string(b), "source") {
		t.Errorf("没有的字段不该写出来：%s", b)
	}
	// 实时记录：任务信息、步骤、输出、结束结果
	recs := readTranscript(t, filepath.Join(transcript.Dir(f.cfg.StateDir), "t-steps.ndjson"))
	want := []string{"job_started", "step_started", "output", "step_finished", "job_finished"}
	if len(recs) != len(want) {
		t.Fatalf("记录的条数不对：得到 %v", recs)
	}
	for i, r := range recs {
		if r["event"] != want[i] {
			t.Fatalf("记录的先后不对：得到 %v，要 %v", recs, want)
		}
	}
	if recs[0]["source"] != transcript.SourceControlPlane || recs[0]["task_type"] != "stub.steps" || recs[0]["task_id"] != "t-steps" {
		t.Errorf("任务信息的记录不对：%v", recs[0])
	}
	if recs[1]["step"] != "only step" || recs[1]["step_index"] != float64(1) {
		t.Errorf("步骤开始的记录不对：%v", recs[1])
	}
	if recs[2]["text"] != "hello\n" || recs[2]["stream"] != "stdout" || recs[2]["step_index"] != float64(1) {
		t.Errorf("输出的记录不对：%v", recs[2])
	}
	if recs[3]["conclusion"] != "success" {
		t.Errorf("步骤结束的记录不对：%v", recs[3])
	}
	if recs[4]["outcome"] != "reported" || recs[4]["is_infra"] != nil {
		t.Errorf("结束记录不对：%v", recs[4])
	}
}

// 事件里的说明文字、任务信息与步骤名都过一遍脱敏（标准输出上的事件宿主应用读得到）。
func TestScrubEvent(t *testing.T) {
	red := logx.NewRedactor()
	red.Add("hidden-value")
	e := Event{Error: "x=hidden-value", Reason: "hidden-value", Repository: "o/hidden-value", Workflow: "hidden-value", Ref: "hidden-value",
		SHA: "hidden-value", RunID: "hidden-value", EventName: "hidden-value", Step: "hidden-value", JobName: "hidden-value",
		RunURL: "https://example.test/hidden-value", Source: transcript.SourceControlPlane}
	ScrubEvent(red, &e)
	if e.Error != "x=***" || e.Reason != "***" || e.Repository != "o/***" || e.Workflow != "***" || e.Ref != "***" || e.SHA != "***" ||
		e.RunID != "***" || e.EventName != "***" || e.Step != "***" || e.JobName != "***" || e.RunURL != "https://example.test/***" ||
		e.Source != transcript.SourceControlPlane {
		t.Fatalf("没有全部脱敏：%+v", e)
	}
}

func intp(n int) *int { return &n }

func readTranscript(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读实时记录：%v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("记录不是 JSON（%q）：%v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// 任务结束后清理过期的记录：只留最近若干个任务（见 transcript.Sweep）。
func TestTranscriptSweptAfterTask(t *testing.T) {
	f := newFixture(t)
	dir := transcript.Dir(f.cfg.StateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	for i := 0; i < 2; i++ {
		p := filepath.Join(dir, "old"+string(rune('a'+i))+transcript.FileExt)
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatalf("Run：%v", err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 0 {
		t.Fatalf("启动时要清理过期的记录，还剩 %d 个", len(left))
	}
}
