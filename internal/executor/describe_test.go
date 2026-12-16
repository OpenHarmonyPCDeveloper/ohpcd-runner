// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
)

func decode(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDescribeTaskActionsJob(t *testing.T) {
	payload := decode(t, map[string]any{"type": config.CIActions, "job": map[string]any{
		"id": "7", "name": "Compile and run",
		"steps": []any{
			map[string]any{"name": "checkout", "uses": "actions/checkout@v4"},
			map[string]any{"run": "make test"},
		},
		"source": map[string]any{"repository": "o/r", "ref": "refs/heads/main", "sha": "abc123"},
		"context": map[string]any{"github": map[string]any{
			"run_id": "99", "run_number": 5, "run_attempt": 2, "event_name": "push", "workflow": "Hello",
			"repository": "o/r", "ref": "refs/heads/main", "sha": "abc123",
		}},
	}})
	info := DescribeTask(transcript.SourceGitHub, config.CIActions, payload, "https://example.test/runs/5")
	want := transcript.Info{
		Source: transcript.SourceGitHub, TaskType: config.CIActions, Repository: "o/r", Workflow: "Hello", JobName: "Compile and run",
		RunID: "99", RunNumber: 5, RunAttempt: 2, EventName: "push", Ref: "refs/heads/main", SHA: "abc123", RunURL: "https://example.test/runs/5",
		Steps: []transcript.Step{
			{Index: 0, Name: jobLogSetup}, {Index: 1, Name: "checkout"}, {Index: 2, Name: "Run make test"}, {Index: 3, Name: jobLogComplete},
		},
	}
	if !reflect.DeepEqual(info, want) {
		t.Fatalf("任务信息不对：\n得到 %+v\n要   %+v", info, want)
	}
}

func TestDescribeTaskCIJob(t *testing.T) {
	payload := decode(t, map[string]any{"type": config.CIJob, "job": map[string]any{"steps": []any{
		map[string]any{"name": " build ", "run": "make"},
		map[string]any{"run": "make test"},
	}}, "env": map[string]any{"A": "b"}})
	info := DescribeTask(transcript.SourceControlPlane, config.CIJob, payload, "")
	want := transcript.Info{Source: transcript.SourceControlPlane, TaskType: config.CIJob, Steps: []transcript.Step{
		{Index: 1, Name: "build"}, {Index: 2, Name: "step-2"},
	}}
	if !reflect.DeepEqual(info, want) {
		t.Fatalf("任务信息不对：\n得到 %+v\n要   %+v", info, want)
	}
}

func TestDescribeTaskWithoutJobStructure(t *testing.T) {
	// 别的任务类型，或者解不开的作业载荷：只有来源与任务类型，不出错
	for _, c := range []struct {
		typ     string
		payload map[string]any
	}{
		{"other.type", map[string]any{"anything": 1}},
		{config.CIActions, map[string]any{"type": config.CIActions}},
		{config.CIActions, map[string]any{"type": config.CIActions, "job": map[string]any{"id": "a"}}},
		{config.CIJob, nil},
	} {
		info := DescribeTask(transcript.SourceControlPlane, c.typ, c.payload, "")
		if want := (transcript.Info{Source: transcript.SourceControlPlane, TaskType: c.typ}); !reflect.DeepEqual(info, want) {
			t.Errorf("%s：得到 %+v，要 %+v", c.typ, info, want)
		}
	}
}

func TestLiveTapMasksAndSplitsStreams(t *testing.T) {
	var out, errOut string
	live := recordingSink{append: func(s string) {
		stream, text, _ := strings.Cut(s, ":")
		if stream == transcript.StreamStderr {
			errOut += text
		} else {
			out += text
		}
	}}
	// 一个要打码的值被切在两段的接缝上：结尾先压着，拼起来之后整个换掉——放出去的部分里不留半截
	tap := newLiveTap(live, 2, newMasker("hidden-value"))
	tap.WriteOutput("out", []byte("x=hidden-"))
	if strings.Contains(out, "hidden") {
		t.Fatalf("可能是一个密钥开头的尾巴不该先放出去：%q", out)
	}
	tap.WriteOutput("err", []byte("warning\n"))
	tap.WriteOutput("out", []byte("value\n"))
	tap.release()
	if out != "x=***\n" || errOut != "warning\n" {
		t.Fatalf("输出不对：stdout=%q stderr=%q", out, errOut)
	}
	// 没有通道时入口是空的（隔离后端按没有入口处理）
	if tap := newLiveTap(nil, 1, nil); tap != nil {
		t.Fatalf("没有通道时不该有入口")
	}
	var none *liveTap
	none.release()
}

// recordingSink 把交来的输出记成「流:文本」。
type recordingSink struct {
	append func(string)
}

func (s recordingSink) StepStarted(int, string)          {}
func (s recordingSink) StepFinished(int, string, string) {}
func (s recordingSink) Output(_ int, stream string, text []byte) {
	s.append(stream + ":" + string(text))
}
