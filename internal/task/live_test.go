// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 宿主通道（Deps.Live）：ci.job 的任务在记录目录里留下一份实时记录（任务信息、每一步的开始与结束、输出、结束结果），
// 步骤的开始与结束另外交给 OnStep。
func TestLiveTranscriptForCIJob(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var events []transcript.StepEvent
	f.deps.Live = &LiveDeps{Dir: dir, Source: transcript.SourceControlPlane, OnStep: func(e transcript.StepEvent) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}}
	payload := map[string]any{
		"type": "ci.job",
		"job": map[string]any{"steps": []any{
			map[string]any{"name": "build", "run": "echo hello; echo warn >&2"},
			map[string]any{"name": "boom", "run": "echo bye; exit 4"},
		}},
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}},
	}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-live", payload)))
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Outcome = %+v，want Failed 且非基础设施错误；日志：\n%s", res, f.logs.String())
	}
	mu.Lock()
	defer mu.Unlock()
	shape := func() string {
		out := make([]string, 0, len(events))
		for _, e := range events {
			s, conclusion := "start", ""
			if e.Finished {
				s, conclusion = "end", " "+e.Conclusion
			}
			out = append(out, s+" "+string(rune('0'+e.Index))+" "+e.Name+conclusion)
		}
		return strings.Join(out, ", ")
	}
	if want := "start 1 build, end 1 build success, start 2 boom, end 2 boom failure"; shape() != want {
		t.Fatalf("步骤事件不对：得到 %s，要 %s", shape(), want)
	}
	recs := readLiveRecords(t, filepath.Join(dir, "t-live.ndjson"))
	var kinds []string
	for _, r := range recs {
		kinds = append(kinds, r["event"].(string))
	}
	// 两路输出各一条记录，先后的次序看到达的先后
	if strings.Join(kinds, ",") != "job_started,step_started,output,output,step_finished,step_started,output,step_finished,job_finished" {
		t.Fatalf("记录的先后不对：%v", kinds)
	}
	first := recs[0]
	if first["source"] != transcript.SourceControlPlane || first["task_type"] != "ci.job" || first["task_id"] != "t-live" {
		t.Errorf("任务信息的记录不对：%v", first)
	}
	if steps, _ := first["steps"].([]any); len(steps) != 2 || steps[0].(map[string]any)["name"] != "build" || steps[1].(map[string]any)["name"] != "boom" {
		t.Errorf("步骤清单不对：%v", first["steps"])
	}
	// 记录的下标：0 任务信息，1 步骤开始，2、3 两路输出，4 步骤结束，5 步骤开始，6 输出，7 步骤结束，8 结束结果
	streams := map[string]string{}
	for _, r := range recs[2:4] {
		streams[r["stream"].(string)] += r["text"].(string)
	}
	if streams["stdout"] != "hello\n" || streams["stderr"] != "warn\n" {
		t.Errorf("第 1 步的输出不对：%q", streams)
	}
	if recs[4]["conclusion"] != "success" || recs[7]["conclusion"] != "failure" {
		t.Errorf("步骤结束的记录不对：%v %v", recs[4], recs[7])
	}
	last := recs[len(recs)-1]
	if errMsg, _ := last["error"].(string); last["outcome"] != "failed" || last["is_infra"] != nil || !strings.Contains(errMsg, "步骤 2/2 boom 失败") {
		t.Errorf("结束记录不对：%v", last)
	}
}

// 记录目录建不成（路径上有一个同名文件）不影响任务；没有记录目录时步骤事件照常交出去。
func TestLiveWithoutRecordDir(t *testing.T) {
	f := newFixture(t)
	var mu sync.Mutex
	var events []transcript.StepEvent
	onStep := func(e transcript.StepEvent) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	// 任务号不合规的任务在开始之前就失败：记录也建不成，任务照常收场
	r := &run{deps: f.deps, log: f.deps.Log, task: &protocol.ClaimedTask{TaskID: "bad/../id", Type: "ci.job"}, live: nil}
	f.deps.Live = &LiveDeps{Dir: filepath.Join(t.TempDir(), "jobs"), Source: transcript.SourceControlPlane, OnStep: onStep}
	r.startTranscript()
	if r.live != nil {
		t.Fatal("任务号不能当文件名时不该建记录")
	}
	// 没有目录：只有步骤事件
	f.deps.Live = &LiveDeps{OnStep: onStep}
	r.startTranscript()
	c := r.contextFor(f.execs["ci.job"])
	if c.Live == nil {
		t.Fatal("没有记录目录时执行器也要拿到宿主通道（只转交步骤事件）")
	}
	c.Live.StepStarted(1, "only")
	c.Live.Output(1, transcript.StreamStdout, []byte("text"))
	c.Live.StepFinished(1, "only", "success")
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0].Finished || events[1].Index != 1 || events[1].Conclusion != "success" {
		t.Fatalf("步骤事件不对：%+v", events)
	}
	r.closeTranscript(&Result{Outcome: Reported})
}

func readLiveRecords(t *testing.T, path string) []map[string]any {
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
