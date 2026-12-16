// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghjob

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghsource"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// 宿主通道：作业开始的通知带上任务信息，每一步的开始与结束交给 OnStep，记录目录里有这个作业的实时记录（输出打过码）。
func TestJobTranscriptAndStepEvents(t *testing.T) {
	fx := newFixture(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var events []Event
	var steps []transcript.StepEvent
	runner, err := New(Options{
		Backend: fx.probe, Log: logx.New(fx.logs, logx.Debug, nil), RunnerName: testJobName,
		TranscriptDir: dir, RepoURL: "https://github.com/octo/hello/",
		OnStep: func(taskID string, e transcript.StepEvent) {
			mu.Lock()
			steps = append(steps, e)
			mu.Unlock()
		},
		OnEvent: func(e Event) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := fx.message(t, messageOptions{results: true}, scriptStep("say", "", `echo one; echo "key=${{ secrets.DEPLOY_KEY }}" >&2`))
	if err := fx.rs.UseJobCredentials(msg); err != nil {
		t.Fatal(err)
	}
	runner.RunJob(context.Background(), &ghsource.JobRun{Service: fx.rs, Message: msg})
	id := taskID(msg.JobID)
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0].Finished || !events[1].Finished {
		t.Fatalf("通知不对：%+v", events)
	}
	info := events[0].Info
	if info.Source != transcript.SourceGitHub || info.Repository != "octo/hello" || info.Ref != "refs/heads/main" || info.SHA != "abc123" ||
		info.JobName != "build" || info.RunURL != "" || len(info.Steps) != 3 || info.Steps[0].Name != "Set up job" || info.Steps[1].Name != "say" ||
		info.Steps[2].Name != "Complete job" {
		t.Errorf("作业开始的通知里的任务信息不对：%+v", info)
	}
	shape := make([]string, 0, len(steps))
	for _, e := range steps {
		if e.Finished {
			shape = append(shape, "end "+e.Name+" "+e.Conclusion)
		} else {
			shape = append(shape, "start "+e.Name)
		}
	}
	if want := "start Set up job, end Set up job success, start say, end say success, start Complete job, end Complete job success"; strings.Join(shape, ", ") != want {
		t.Errorf("步骤事件不对：得到 %s", strings.Join(shape, ", "))
	}
	recs := readRecords(t, filepath.Join(dir, id+transcript.FileExt))
	var kinds []string
	for _, r := range recs {
		kinds = append(kinds, r["event"].(string))
	}
	if strings.Join(kinds, ",") != "job_started,step_started,step_finished,step_started,output,output,step_finished,step_started,step_finished,job_finished" {
		t.Fatalf("记录的先后不对：%v", kinds)
	}
	if recs[0]["source"] != transcript.SourceGitHub || recs[0]["repository"] != "octo/hello" || recs[0]["job_name"] != "build" {
		t.Errorf("任务信息的记录不对：%v", recs[0])
	}
	var stdout, stderr string
	for _, r := range recs {
		if r["event"] == transcript.EventOutput {
			if r["stream"] == transcript.StreamStderr {
				stderr += r["text"].(string)
			} else {
				stdout += r["text"].(string)
			}
		}
	}
	if !strings.Contains(stdout, "one\n") || !strings.Contains(stderr, "key=***") || strings.Contains(stderr, testJobSecret) {
		t.Errorf("输出不对（密钥值要换成 ***）：stdout=%q stderr=%q", stdout, stderr)
	}
	last := recs[len(recs)-1]
	if last["outcome"] != "reported" || last["conclusion"] != "success" {
		t.Errorf("结束记录不对：%v", last)
	}
}

// 运行地址按仓库地址与运行编号拼；缺仓库地址或运行编号时不给。
func TestDescribeRunURL(t *testing.T) {
	r := &Runner{opt: Options{RepoURL: "https://github.com/octo/hello"}}
	payload := map[string]any{"type": "ci.actions", "job": map[string]any{
		"id": "1", "steps": []any{map[string]any{"run": "make"}},
		"context": map[string]any{"github": map[string]any{"run_number": 12.0, "repository": "octo/hello"}},
	}}
	if got := r.describe(&ghsource.JobPlan{Payload: payload}); got.RunURL != "https://github.com/octo/hello/actions/runs/12" {
		t.Errorf("运行地址不对：%q", got.RunURL)
	}
	if got := r.describe(nil); got.RunURL != "" || got.Source != transcript.SourceGitHub {
		t.Errorf("没有作业内容时的任务信息不对：%+v", got)
	}
	r.opt.RepoURL = ""
	if got := r.describe(&ghsource.JobPlan{Payload: payload}); got.RunURL != "" {
		t.Errorf("没有仓库地址时不该给运行地址：%q", got.RunURL)
	}
	if got := transcriptConclusion(ghsource.ConclusionSucceeded) + "," + transcriptConclusion(ghsource.ConclusionFailed) + "," +
		transcriptConclusion(ghsource.ConclusionCanceled) + "," + transcriptConclusion(ghsource.ConclusionAbandoned); got != "success,failure,cancelled,abandoned" {
		t.Errorf("作业结论的换算不对：%s", got)
	}
}

func readRecords(t *testing.T, path string) []map[string]any {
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
