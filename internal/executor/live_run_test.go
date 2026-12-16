// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// liveRecorder 把宿主通道（Context.Live）交来的步骤事件与输出记下来。
type liveRecorder struct {
	mu     sync.Mutex
	events []string          // 按先后：started <序号> <名字> / finished <序号> <名字> <结论>
	out    map[string]string // 「序号/流」→ 文本
}

func newLiveRecorder() *liveRecorder {
	return &liveRecorder{out: map[string]string{}}
}

func (l *liveRecorder) StepStarted(index int, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, "started "+itoa(index)+" "+name)
}

func (l *liveRecorder) StepFinished(index int, name, conclusion string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, "finished "+itoa(index)+" "+name+" "+conclusion)
}

func (l *liveRecorder) Output(step int, stream string, text []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.out[itoa(step)+"/"+stream] += string(text)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for ; n > 0; n /= 10 {
		digits = string(rune('0'+n%10)) + digits
	}
	return digits
}

func (l *liveRecorder) snapshot() ([]string, map[string]string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]string, len(l.out))
	for k, v := range l.out {
		out[k] = v
	}
	return append([]string(nil), l.events...), out
}

func skipWithoutSh(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || isolation.Shell() == "" {
		t.Skip("步骤要 /bin/sh：只在类 Unix 平台跑")
	}
}

// ci.actions：每一步的开始与结束、输出（两路分开、打过码）都交给宿主通道，序号与作业日志相同（0 是 Set up job）。
func TestActionsJobLiveChannel(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash", "sh"))
	h.windows = false // 按 Linux / macOS 的缺省 shell 行事（命令是 POSIX 写法）
	live := newLiveRecorder()
	h.live, h.secrets = live, map[string]string{"TOKEN": "hidden-value"}
	_, err := h.run(context.Background(), actionsPayload([]any{
		map[string]any{"name": "say", "run": `echo one; echo "token=${{ secrets.TOKEN }}" >&2`},
		map[string]any{"name": "boom", "run": "echo bye; exit 3"},
	}, nil))
	if err != nil {
		t.Fatalf("作业的失败不交给上层（结论在 Outcome 里）：%v", err)
	}
	events, out := live.snapshot()
	want := []string{"started 0 Set up job", "finished 0 Set up job success", "started 1 say", "finished 1 say success",
		"started 2 boom", "finished 2 boom failure"}
	if len(events) < len(want) {
		t.Fatalf("步骤事件太少：%v", events)
	}
	for i, w := range want {
		if events[i] != w {
			t.Fatalf("步骤事件的先后不对：\n得到 %v\n开头要是 %v", events, want)
		}
	}
	// 收尾那一步照常开始并结束
	if events[len(events)-2] != "started 3 "+jobLogComplete || !strings.HasPrefix(events[len(events)-1], "finished 3 "+jobLogComplete+" ") {
		t.Fatalf("最后两件事应是收尾那一步的开始与结束：%v", events)
	}
	if got := out["1/stdout"]; !strings.Contains(got, "one\n") || strings.Contains(got, "bye") {
		t.Fatalf("第 1 步的标准输出不对：%q", got)
	}
	if got := out["1/stderr"]; !strings.Contains(got, "token=***") || strings.Contains(got, "hidden-value") {
		t.Fatalf("第 1 步的标准错误要分开交、并且打过码：%q", got)
	}
	if got := out["2/stdout"]; !strings.Contains(got, "bye\n") {
		t.Fatalf("第 2 步的标准输出不对：%q", got)
	}
}

// ci.job：步骤从 1 起编号，输出交给宿主通道时取到的密钥值与任务接口令牌都换成 ***。
func TestCIJobLiveChannel(t *testing.T) {
	skipWithoutSh(t)
	h := newActionsHarness(t, "")
	live := newLiveRecorder()
	job := map[string]any{"type": "ci.job",
		"job": map[string]any{
			"steps": []any{
				map[string]any{"name": "build", "run": `echo hello; echo "key=$API_KEY api=$OHPCD_TASK_TOKEN" >&2`},
				map[string]any{"run": "echo bye; exit 4"},
			},
			"secrets": map[string]any{"API_KEY": "some-label"},
		},
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}
	c := &Context{
		Task: &protocol.ClaimedTask{TaskID: actionsTestTaskID, Type: "ci.job", Payload: actionsJSON(t, job)},
		Dir:  h.dir, Backend: h.backend, Log: logx.New(h.logs, logx.Debug, nil), Ctx: context.Background(),
		Report:     func(context.Context, map[string]any) error { return nil },
		Secret:     func(_ context.Context, label string) (string, error) { return "secret-" + label, nil },
		TaskAPIURL: "http://127.0.0.1:1/", TaskAPIToken: "task-api-token-value",
		Live: live,
	}
	_, err := (&CIJob{StepTimeout: time.Minute}).Run(c)
	var fault *Failure
	if !asFailure(err, &fault) {
		t.Fatalf("第 2 步失败应当是任务级失败：%v", err)
	}
	events, out := live.snapshot()
	want := []string{"started 1 build", "finished 1 build success", "started 2 step-2", "finished 2 step-2 failure"}
	if strings.Join(events, "|") != strings.Join(want, "|") {
		t.Fatalf("步骤事件不对：\n得到 %v\n要   %v", events, want)
	}
	if got := out["1/stdout"]; !strings.Contains(got, "hello\n") {
		t.Fatalf("第 1 步的标准输出不对：%q", got)
	}
	if got := out["1/stderr"]; !strings.Contains(got, "key=*** api=***") || strings.Contains(got, "secret-") || strings.Contains(got, "task-api-token") {
		t.Fatalf("第 1 步的标准错误里的密钥值与接口令牌要换成 ***：%q", got)
	}
}

// 外部执行器：只有一步（名称用任务类型），输出交给宿主通道，处理程序的环境里有任务接口令牌——输出里换成 ***。
func TestExternalLiveChannel(t *testing.T) {
	skipWithoutSh(t)
	h := newActionsHarness(t, "")
	live := newLiveRecorder()
	e := &External{taskType: "x.ext", command: `echo start; echo "token=$OHPCD_TASK_TOKEN"; printf '{"result":{"ok":true}}\n'`, timeout: time.Minute}
	c := &Context{
		Task: &protocol.ClaimedTask{TaskID: actionsTestTaskID, Type: "x.ext", Payload: map[string]any{"type": "x.ext"}},
		Dir:  h.dir, Backend: h.backend, Log: logx.New(h.logs, logx.Debug, nil), Ctx: context.Background(),
		TaskAPIURL: "http://127.0.0.1:1/", TaskAPIToken: "task-api-token-value", Live: live,
	}
	if _, err := e.Run(c); err != nil {
		t.Fatalf("外部执行器应当跑成功：%v", err)
	}
	events, out := live.snapshot()
	if strings.Join(events, "|") != "started 1 x.ext|finished 1 x.ext success" {
		t.Fatalf("步骤事件不对：%v", events)
	}
	if got := out["1/stdout"]; !strings.Contains(got, "start\n") || !strings.Contains(got, "token=***") || strings.Contains(got, "task-api-token") {
		t.Fatalf("输出里的接口令牌要换成 ***：%q", got)
	}

	// 处理程序以非零状态结束：这一步按失败记
	live = newLiveRecorder()
	c.Live = live
	e = &External{taskType: "x.ext", command: "echo oops >&2; exit 7", timeout: time.Minute}
	if _, err := e.Run(c); err == nil {
		t.Fatal("处理程序失败时外部执行器应当报错")
	}
	if events, out := live.snapshot(); strings.Join(events, "|") != "started 1 x.ext|finished 1 x.ext failure" || !strings.Contains(out["1/stderr"], "oops\n") {
		t.Fatalf("失败的处理程序：步骤事件 %v，输出 %v", events, out)
	}
}

// 没有宿主通道时执行器的行为与从前一样（上面三种执行器都不设 Live 的现有测试都在核对这一点）；这里再核对
// DescribeTask 的输出能原样写进一份记录。
func TestDescribeFeedsTranscript(t *testing.T) {
	dir := t.TempDir()
	rec, err := transcript.Start(dir, "t1", DescribeTask(transcript.SourceControlPlane, "ci.job", map[string]any{"type": "ci.job"}, ""))
	if err != nil {
		t.Fatal(err)
	}
	rec.Finish("reported", "success", false, "")
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "t1.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"source":"control_plane"`) || !strings.Contains(string(b), `"task_type":"ci.job"`) {
		t.Fatalf("记录里没有任务信息：%s", b)
	}
}

func asFailure(err error, target **Failure) bool {
	f, ok := AsFailure(err)
	if ok {
		*target = f
	}
	return ok
}
