// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

type fixture struct {
	fc       *fakecontrol.Server
	client   *protocol.Client
	deps     *Deps
	logs     *lockedBuffer
	workRoot string
	execs    map[string]executor.Executor
}

// lockedBuffer：日志器自己有锁，但测试线程同时读它。
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func skipNoShell(t *testing.T) {
	t.Helper()
	if isolation.Shell() == "" {
		t.Skip("没有 /bin/sh：进程类测试只在类 Unix 平台跑")
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fc := fakecontrol.New(t)
	client, err := protocol.New(fc.URL, protocol.Options{})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	backend, err := isolation.New(filepath.Join(work, "work"), "", "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	execs := map[string]executor.Executor{
		config.CIJob:     &executor.CIJob{StepTimeout: 10 * time.Second, ArtifactMaxBytes: 1 << 20},
		config.CIActions: executor.NewCIActions(),
	}
	deps := &Deps{
		Client: client, Token: fc.WorkerToken, Backend: backend, Executors: execs,
		Log: logx.New(logs, logx.Debug, nil), HeartbeatInterval: 50 * time.Millisecond,
		FetchMaxBytes: 1 << 20, ArtifactMaxBytes: 1 << 20, Signal: context.Background(),
	}
	return &fixture{fc: fc, client: client, deps: deps, logs: logs, workRoot: filepath.Join(work, "work"), execs: execs}
}

// payloadOf 走一遍 JSON：执行器看到的是解码后的形态（[]any / map[string]any / float64）。
func payloadOf(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	return m
}

func ciTask(id string, payload any, scope ...string) *protocol.ClaimedTask {
	return &protocol.ClaimedTask{
		TaskID: id, Mode: "inline", Priority: 5, Type: config.CIJob, Payload: payloadOf(payload),
		CredentialsScope: scope, IsolationRequirement: isolation.Degraded,
	}
}

func strp(s string) *string { return &s }

func count(ops []string, op string) int {
	n := 0
	for _, o := range ops {
		if o == op {
			n++
		}
	}
	return n
}

func dirExists(t *testing.T, workRoot, id string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(workRoot, "task-"+id))
	if err == nil {
		return true
	}
	if !os.IsNotExist(err) {
		t.Fatalf("stat 任务目录失败：%v", err)
	}
	return false
}

// auxExists：任务的辅助目录（任务目录旁边的 <任务目录>.etc，作业日志放这里）还在不在。
func auxExists(t *testing.T, workRoot, id string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(workRoot, "task-"+id+".etc"))
	if err == nil {
		return true
	}
	if !os.IsNotExist(err) {
		t.Fatalf("stat 辅助目录失败：%v", err)
	}
	return false
}

func TestCIRunHappyPath(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	job := map[string]any{
		"env": map[string]any{"FOO": "bar"},
		"steps": []any{
			map[string]any{"name": "build", "run": "echo building $FOO > out.txt"},
			map[string]any{"name": "test", "run": `echo '{"tests": 3, "failed": 0}' > report.json; echo '{"answer": 42}' > result.json`},
		},
		"tests":    map[string]any{"report": "report.json", "format": "json"},
		"artifact": map[string]any{"path": "out.txt"},
		"result":   map[string]any{"from": "result.json"},
	}
	claim := f.fc.HandOut(ciTask("t-happy", map[string]any{"type": "ci.job", "job": job}))
	res := Run(f.deps, claim)
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s）， want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}

	want := []string{"heartbeat", "start", "report", "report", "report", "report", "artifact", "report", "result"}
	if ops := f.fc.Ops(); !reflect.DeepEqual(ops, want) {
		t.Fatalf("调用序列 = %v，want %v", ops, want)
	}
	for _, c := range f.fc.Calls() {
		if c.Auth != "Bearer "+f.fc.WorkerToken() {
			t.Errorf("%s 没带工位令牌：%q", c.Op, c.Auth)
		}
		if c.Op != "heartbeat" && c.Fencing != claim.Lease.FencingToken {
			t.Errorf("%s 没带正确的 fencing：%d", c.Op, c.Fencing)
		}
	}
	st := f.fc.State("t-happy")
	if !st.Started {
		t.Error("任务没有 start")
	}
	artifact := []byte("building bar\n")
	sum := sha256.Sum256(artifact)
	if string(st.Artifact) != string(artifact) || st.ArtifactSHA != hex.EncodeToString(sum[:]) {
		t.Errorf("产物不对：body=%q sha=%s", st.Artifact, st.ArtifactSHA)
	}
	last := st.Reports[len(st.Reports)-1]
	if last["phase"] != "done" || last["cleaned"] != true || last["artifact_bytes"] != float64(len(artifact)) {
		t.Errorf("最后一次进度不对：%v", last)
	}
	if _, has := last["job_log"]; has {
		t.Errorf("ci.job 没有作业日志，收尾进度不该带 job_log 字段：%v", last)
	}
	iso, _ := last["isolation"].(map[string]any)
	if iso == nil || iso["level"] != isolation.Workspace || iso["backend"] != "workspace" {
		t.Errorf("最后一次进度没带隔离证据：%v", last)
	}
	if st.Result == nil || st.Result.ResultRef == nil || *st.Result.ResultRef != "artifact://t-happy" {
		t.Fatalf("结果上报不对：%+v", st.Result)
	}
	result, _ := st.Result.ResultSummary["result"].(map[string]any)
	if result["answer"] != float64(42) {
		t.Errorf("result_summary.result 不是 result.json 的内容：%v", st.Result.ResultSummary)
	}
	tests, _ := st.Result.ResultSummary["tests"].(map[string]any)
	if tests["passed"] != true || tests["total"] != float64(3) {
		t.Errorf("测试摘要不对：%v", tests)
	}
	if dirExists(t, f.workRoot, "t-happy") {
		t.Error("任务目录没有清理")
	}
}

func TestCIStepFailureIsTaskFailure(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	payload := map[string]any{
		"type": "ci.job",
		"job":  map[string]any{"steps": []any{map[string]any{"name": "boom", "run": "echo oops >&2; exit 2"}}},
		"acceptance": map[string]any{
			"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false},
		},
	}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-fail", payload)))
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Outcome = %+v，want Failed 且非基础设施错误", res)
	}
	want := []string{"heartbeat", "start", "report", "report", "fail"}
	if ops := f.fc.Ops(); !reflect.DeepEqual(ops, want) {
		t.Fatalf("调用序列 = %v，want %v", ops, want)
	}
	st := f.fc.State("t-fail")
	if st.Failed == nil || st.Failed.IsInfraError || !strings.Contains(st.Failed.Error, "步骤 1/1 boom 失败（exit 2）") {
		t.Errorf("失败上报不对：%+v", st.Failed)
	}
	last := st.Reports[len(st.Reports)-1]
	if last["phase"] != "failed" || last["cleaned"] != true || !strings.Contains(fmt.Sprint(last["stderr_tail"]), "oops") {
		t.Errorf("最后一次进度不对：%v", last)
	}
	if dirExists(t, f.workRoot, "t-fail") {
		t.Error("任务目录没有清理")
	}
}

// actionsPayload 是控制面下发的 ci.actions 载荷（PROTOCOL §3.13 的形状）；缺省 shell 用 sh，哪里都跑得了。
func actionsPayload(steps ...any) map[string]any {
	return map[string]any{
		"type": config.CIActions,
		"job": map[string]any{
			"id": "build", "name": "build",
			"defaults": map[string]any{"run": map[string]any{"shell": "sh -e {0}"}},
			"steps":    steps,
			"artifact": map[string]any{"path": ".ohpcd-ci/job-result.json"},
		},
		"acceptance": map[string]any{"artifact": map[string]any{"required": true}, "assertions": []any{
			map[string]any{"path": "conclusion", "op": "exists"}, map[string]any{"path": "steps", "op": "exists"},
		}},
	}
}

// withoutHeartbeats：心跳按节拍发，执行慢了会多出几拍——比对调用序列时把它摘掉，只单独看第一拍。
func withoutHeartbeats(ops []string) []string {
	var out []string
	for _, op := range ops {
		if op != "heartbeat" {
			out = append(out, op)
		}
	}
	return out
}

// ci.actions 任务（PROTOCOL §3.13）：作业没成功 ≠ 任务失败——不管是步骤失败还是本阶段不执行的写法，
// 任务都照常 completed（结果文件当产物上传 + /result），作业结论随 result_summary 带出，不走 /fail。
func TestCIActionsJobConclusionIsReportedNotFailed(t *testing.T) {
	skipNoShell(t)
	cases := []struct {
		name, task   string
		steps        []any
		conclusion   string
		wantError    any    // 结果文件的 error（nil = 没有错误）
		wantProgress int    // 执行器上报的进度次数（跑起来的步骤报 running + 结果各一次，跳过的报一次）
		wantSteps    string // 结果文件里的步骤，"名字/outcome/conclusion" 用空格连起来
	}{
		// 失败后循环不中断：后面的步骤照常判 if，没写 if 的（= success()）记 skipped，各报一次进度
		{"步骤失败：后面的步骤按 if 逐个判，任务照常完成", "t-actions-fail", []any{
			map[string]any{"name": "boom", "run": "echo oops >&2; exit 3"},
			map[string]any{"name": "never", "run": "touch never.txt"},
		}, "failure", "步骤 1（boom）以退出码 3 失败", 3, "boom/failure/failure never/skipped/skipped"},
		{"步骤失败：always() 的步骤照跑，作业结论仍是 failure", "t-actions-always", []any{
			map[string]any{"name": "boom", "run": "echo oops >&2; exit 3"},
			map[string]any{"name": "after", "if": "${{ always() }}", "run": "echo cleanup"},
			map[string]any{"name": "never", "run": "touch never.txt"},
		}, "failure", "步骤 1（boom）以退出码 3 失败", 5, "boom/failure/failure after/success/success never/skipped/skipped"},
		{"成功", "t-actions-ok", []any{map[string]any{"name": "hi", "run": "echo hello"}}, "success", nil, 2, "hi/success/success"},
		{"本阶段不执行的写法：预检不过一步不跑，任务照样完成", "t-actions-unsupported", []any{
			map[string]any{"run": "touch ran.txt"},
			map[string]any{"uses": "docker://alpine:3.20"},
		}, "failure", "unsupported: steps[2].uses（Docker 动作 docker://alpine:3.20 需要 Docker，这台工位不支持）", 1, ""},
		// 内置 actions/checkout 是执行的：载荷里没有 job.source 时这一步失败（不是预检拦下），前面的步骤照跑，任务照常完成
		{"内置 checkout 没有源码可取：这一步失败，任务照样完成", "t-actions-nosource", []any{
			map[string]any{"name": "prep", "run": "touch ran.txt"},
			map[string]any{"name": "pull", "uses": "actions/checkout@v4"},
		}, "failure", "步骤 2（pull）：控制面没有提供源码（payload.job.source 没有给出 available: true）：内置 actions/checkout 取不到仓库", 4,
			"prep/success/success pull/failure/failure"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			task := ciTask(c.task, actionsPayload(c.steps...))
			task.Type = config.CIActions
			res := Run(f.deps, f.fc.HandOut(task))
			if res.Outcome != Reported || res.Conclusion != c.conclusion {
				t.Fatalf("Result = %+v，want Reported + 作业结论 %s；日志：\n%s", res, c.conclusion, f.logs.String())
			}
			ops := f.fc.Ops()
			want := []string{"start"}
			for i := 0; i < c.wantProgress; i++ {
				want = append(want, "report")
			}
			want = append(want, "artifact", "logs", "report", "result")
			if len(ops) == 0 || ops[0] != "heartbeat" {
				t.Errorf("认领后应立刻发一次心跳：%v", ops)
			}
			if got := withoutHeartbeats(ops); !reflect.DeepEqual(got, want) {
				t.Fatalf("调用序列 = %v，want %v（产物 + /result，没有 fail）", got, want)
			}
			st := f.fc.State(c.task)
			if st.Failed != nil {
				t.Errorf("作业没成功不该走 /fail：%+v", st.Failed)
			}
			// 自报摘要：{success, conclusion, result}——没有 tests
			summary := st.Result.ResultSummary
			if wantSuccess := c.conclusion == "success"; summary["success"] != wantSuccess || summary["conclusion"] != c.conclusion {
				t.Errorf("result_summary 应带作业结论：%v", summary)
			}
			if _, has := summary["tests"]; has {
				t.Errorf("带作业结论的摘要不带 tests：%v", summary)
			}
			result, _ := summary["result"].(map[string]any)
			if result["conclusion"] != c.conclusion || result["error"] != c.wantError {
				t.Errorf("result_summary.result 应是结果文件的内容：conclusion=%v error=%v", result["conclusion"], result["error"])
			}
			var gotSteps []string
			if raw, ok := result["steps"].([]any); ok {
				for _, s := range raw {
					if m, ok := s.(map[string]any); ok {
						gotSteps = append(gotSteps, fmt.Sprintf("%v/%v/%v", m["name"], m["outcome"], m["conclusion"]))
					}
				}
			}
			if strings.Join(gotSteps, " ") != c.wantSteps {
				t.Errorf("结果文件里的步骤 = %v，want %q", gotSteps, c.wantSteps)
			}
			// 产物 = 结果文件本身
			var file map[string]any
			if err := json.Unmarshal(st.Artifact, &file); err != nil || !reflect.DeepEqual(file, result) {
				t.Errorf("上传的产物应是结果文件本身：%v", err)
			}
			sum := sha256.Sum256(st.Artifact)
			if st.ArtifactSHA != hex.EncodeToString(sum[:]) || st.Result.ResultRef == nil || *st.Result.ResultRef != "artifact://"+c.task {
				t.Errorf("产物 sha / result_ref 不对：sha=%s ref=%v", st.ArtifactSHA, st.Result.ResultRef)
			}
			last := st.Reports[len(st.Reports)-1]
			if last["phase"] != "done" || last["cleaned"] != true || last["artifact_bytes"] != float64(len(st.Artifact)) {
				t.Errorf("最后一次进度不对：%v", last)
			}
			// 作业日志（PROTOCOL §3.14）：预检不过的作业也有日志（只有两个虚拟步骤），照样传上去、写进收尾进度
			jl, ok := last["job_log"].(map[string]any)
			if !ok || jl["uploaded"] != true || jl["bytes"] != float64(len(st.Logs)) || jl["sha256"] != st.LogsSHA || jl["error"] != "" {
				t.Errorf("收尾进度的 job_log 不对：%v（上传了 %d 字节，摘要 %s）", last["job_log"], len(st.Logs), st.LogsSHA)
			}
			if dirExists(t, f.workRoot, c.task) || auxExists(t, f.workRoot, c.task) {
				t.Error("任务目录与辅助目录没有清理")
			}
			if !strings.Contains(f.logs.String(), `"job_conclusion":"`+c.conclusion+`"`) {
				t.Errorf("日志应记作业结论：\n%s", f.logs.String())
			}
			if dirExists(t, f.workRoot, c.task) {
				t.Error("任务目录没有清理")
			}
		})
	}
}

// ci.actions 的作业日志（PROTOCOL §3.14）：产物上传之后、/result 之前传上去；请求带工位令牌、fencing 头、
// NDJSON 的 Content-Type、Content-Length 与 sha256；正文就是日志文件本身。
func TestCIActionsJobLogUpload(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	task := ciTask("t-joblog", actionsPayload(
		map[string]any{"name": "talk", "run": "echo hello; echo oops >&2"},
		map[string]any{"name": "boom", "run": "exit 3"},
	))
	task.Type = config.CIActions
	claim := f.fc.HandOut(task)
	res := Run(f.deps, claim)
	if res.Outcome != Reported || res.Conclusion != "failure" {
		t.Fatalf("Result = %+v，want Reported + failure；日志：\n%s", res, f.logs.String())
	}
	want := []string{"start", "report", "report", "report", "report", "artifact", "logs", "report", "result"}
	if got := withoutHeartbeats(f.fc.Ops()); !reflect.DeepEqual(got, want) {
		t.Fatalf("调用序列 = %v，want %v（日志在产物之后、/result 之前）", got, want)
	}
	var call fakecontrol.Call
	hits := 0
	for _, c := range f.fc.Calls() {
		if c.Op == "logs" {
			call, hits = c, hits+1
		}
	}
	if hits != 1 {
		t.Fatalf("日志应上传一次，实际 %d 次", hits)
	}
	if call.Auth != "Bearer "+f.fc.WorkerToken() || call.Fencing != claim.Lease.FencingToken {
		t.Errorf("日志上传应带工位令牌与 fencing 头：%+v", call)
	}
	if call.ContentType != "application/x-ndjson" {
		t.Errorf("Content-Type 应是 application/x-ndjson：%q", call.ContentType)
	}
	if call.ContentLength <= 0 || call.ContentLength != int64(len(call.Body)) {
		t.Errorf("应带与正文一致的 Content-Length（不是分块传输）：声明 %d，实际 %d 字节", call.ContentLength, len(call.Body))
	}
	sum := sha256.Sum256(call.Body)
	if call.Sha256 != hex.EncodeToString(sum[:]) || string(call.Body) != string(f.fc.State("t-joblog").Logs) {
		t.Errorf("X-Ohpcd-Sha256 应是正文的摘要：%q", call.Sha256)
	}
	// 正文是 NDJSON 日志：首行 header（带任务号），末行 end，中间有步骤输出
	lines := bytes.Split(bytes.TrimSuffix(call.Body, []byte("\n")), []byte("\n"))
	var first, lastLine map[string]any
	if err := json.Unmarshal(lines[0], &first); err != nil {
		t.Fatalf("首行不是 JSON：%q", lines[0])
	}
	_ = json.Unmarshal(lines[len(lines)-1], &lastLine)
	if first["kind"] != "header" || first["task_id"] != "t-joblog" || first["v"] != float64(1) {
		t.Errorf("首行应是 header：%s", lines[0])
	}
	if lastLine["kind"] != "end" || lastLine["truncated"] != false {
		t.Errorf("末行应是 end：%s", lines[len(lines)-1])
	}
	if !bytes.Contains(call.Body, []byte(`"kind":"out"`)) || !bytes.Contains(call.Body, []byte(`"name":"Complete job"`)) {
		t.Errorf("正文应包含步骤输出与 Complete job：%s", call.Body)
	}
	if !strings.Contains(f.logs.String(), "作业日志已上传") {
		t.Errorf("Runner 自己的日志里应记一条：%s", f.logs.String())
	}
}

// 日志传不上去是尽力而为（PROTOCOL §3.14）：413 / 422 / 503 或别的拒绝都只记一条、如实写进收尾进度；
// 作业结论照常经 /result 上报，不走 /fail，不算基础设施错误，也不重试。
func TestJobLogUploadFailureIsBestEffort(t *testing.T) {
	skipNoShell(t)
	for _, status := range []int{413, 422, 503, 500} {
		f := newFixture(t)
		f.fc.SetAlways("logs", status)
		task := ciTask(fmt.Sprintf("t-logfail-%d", status), actionsPayload(map[string]any{"name": "ok", "run": "echo hello"}))
		task.Type = config.CIActions
		res := Run(f.deps, f.fc.HandOut(task))
		if res.Outcome != Reported || res.Conclusion != "success" || res.IsInfra {
			t.Fatalf("HTTP %d：日志传不上去不该改变任务的结论：%+v；日志：\n%s", status, res, f.logs.String())
		}
		st := f.fc.State(task.TaskID)
		if st.Failed != nil || st.Result == nil {
			t.Errorf("HTTP %d：不该走 /fail，/result 照常：%+v %v", status, st.Failed, st.Result)
		}
		if n := count(f.fc.Ops(), "logs"); n != 1 {
			t.Errorf("HTTP %d：被拒不重试，实际 %d 次", status, n)
		}
		last := st.Reports[len(st.Reports)-1]
		jl, ok := last["job_log"].(map[string]any)
		if !ok || jl["uploaded"] != false {
			t.Errorf("HTTP %d：收尾进度应记下没传上去：%v", status, last["job_log"])
			continue
		}
		if msg := fmt.Sprint(jl["error"]); !strings.Contains(msg, fmt.Sprintf("HTTP %d", status)) {
			t.Errorf("HTTP %d：job_log.error 应写明原因：%q", status, msg)
		}
		if b, ok := jl["bytes"].(float64); !ok || b <= 0 {
			t.Errorf("HTTP %d：job_log.bytes 应是本地日志的字节数：%v", status, jl["bytes"])
		}
		if s, ok := jl["sha256"].(string); !ok || len(s) != 64 {
			t.Errorf("HTTP %d：job_log.sha256 应是 64 位十六进制：%v", status, jl["sha256"])
		}
		if !strings.Contains(f.logs.String(), "作业日志没有上传") {
			t.Errorf("HTTP %d：Runner 自己的日志里应记一条：%s", status, f.logs.String())
		}
	}
}

// 上传日志时发现租约已丢（409）：与任何回写一样立刻停手——不发收尾进度、不上报结果，本地照常清理。
func TestJobLogUploadLeaseLostStopsTask(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	f.fc.SetAlways("logs", 409)
	task := ciTask("t-loglost", actionsPayload(map[string]any{"name": "ok", "run": "echo hello"}))
	task.Type = config.CIActions
	res := Run(f.deps, f.fc.HandOut(task))
	if res.Outcome != LeaseLost {
		t.Fatalf("Outcome = %+v，want LeaseLost", res)
	}
	st := f.fc.State("t-loglost")
	if n := count(f.fc.Ops(), "result") + count(f.fc.Ops(), "fail"); n != 0 {
		t.Errorf("租约丢失后不该再回写，实际 %d 次", n)
	}
	for _, p := range st.Reports {
		if p["phase"] == "done" {
			t.Errorf("租约丢失后不该再发收尾进度：%v", p)
		}
	}
	if dirExists(t, f.workRoot, "t-loglost") || auxExists(t, f.workRoot, "t-loglost") {
		t.Error("任务目录与辅助目录没有清理")
	}
}

// 上传日志时遇到 401：工位令牌失效，任务报不出去（与产物上传遇到 401 同样处理），不走 /fail。
func TestJobLogUploadUnauthorizedIsUnreported(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	f.fc.SetAlways("logs", 401)
	task := ciTask("t-log401", actionsPayload(map[string]any{"name": "ok", "run": "echo hello"}))
	task.Type = config.CIActions
	res := Run(f.deps, f.fc.HandOut(task))
	if res.Outcome != Unreported || !res.Unauthorized {
		t.Fatalf("Outcome = %+v，want Unreported + Unauthorized", res)
	}
	if n := count(f.fc.Ops(), "result") + count(f.fc.Ops(), "fail"); n != 0 {
		t.Errorf("令牌失效后不该再回写，实际 %d 次", n)
	}
}

// 只有放在任务目录之外的文件才会被当成作业日志上传（作业写不到那里）；读不到的文件同样只记一条。
func TestJobLogMustBeOutsideTaskDir(t *testing.T) {
	f := newFixture(t)
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-logguard", nil)))
	defer cleanup()
	var err error
	if r.dir, err = f.deps.Backend.Prepare("t-logguard"); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(r.dir.Host, "job-log.ndjson")
	if err := os.WriteFile(inside, []byte("{\"v\":1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, early := r.uploadJobLog(&executor.JobLog{Path: inside})
	if early != nil || rep == nil || rep.Uploaded || !strings.Contains(rep.Error, "任务目录之外") {
		t.Errorf("任务目录里的文件不该上传：%+v %v", rep, early)
	}
	if n := count(f.fc.Ops(), "logs"); n != 0 {
		t.Errorf("不该发出上传请求，实际 %d 次", n)
	}
	// 辅助目录里的才传；内存里的开头（header、Set up job）排在正文文件前面
	body := "{\"v\":1,\"kind\":\"end\",\"truncated\":false}\n"
	outside := filepath.Join(r.dir.AuxDir(), "job-log.ndjson")
	if err := os.WriteFile(outside, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	head := "{\"v\":1,\"kind\":\"header\"}\n"
	rep, early = r.uploadJobLog(&executor.JobLog{Head: []byte(head), Path: outside})
	if early != nil || rep == nil || !rep.Uploaded {
		t.Fatalf("任务目录外的日志应上传：%+v %v；日志：\n%s", rep, early, f.logs.String())
	}
	want := head + body
	if got := string(f.fc.State("t-logguard").Logs); got != want || rep.Bytes != int64(len(want)) || rep.Error != "" {
		t.Errorf("上传的应是开头 + 正文：%q（%d 字节，%q）", got, rep.Bytes, rep.Error)
	}
	if sum := sha256.Sum256([]byte(want)); rep.Sha256 != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 应是整份日志的摘要：%s", rep.Sha256)
	}
	// 文件不在：不上传，原因写进 job_log
	rep, early = r.uploadJobLog(&executor.JobLog{Path: filepath.Join(r.dir.AuxDir(), "missing.ndjson")})
	if early != nil || rep == nil || rep.Uploaded || rep.Error == "" || rep.Bytes != 0 {
		t.Errorf("读不到的日志只记一条：%+v %v", rep, early)
	}
	// 日志根本没写成（执行器没交出文件）：没有请求可发，原因照写进 job_log
	before := len(f.fc.Ops())
	rep, early = r.uploadJobLog(&executor.JobLog{WriteError: "作业日志没写成：disk full"})
	if early != nil || rep == nil || rep.Uploaded || rep.Error != "作业日志没写成：disk full" || rep.Bytes != 0 || rep.Sha256 != "" {
		t.Errorf("日志没写成应如实记进 job_log：%+v %v", rep, early)
	}
	if len(f.fc.Ops()) != before {
		t.Errorf("日志没写成不该发任何请求")
	}
	// 执行器没有日志（ci.job、外部执行器）：不写 job_log 字段
	if rep, early = r.uploadJobLog(nil); rep != nil || early != nil {
		t.Errorf("没有作业日志的任务不该带 job_log：%+v %v", rep, early)
	}
	if b, _ := json.Marshal(&jobLogReport{Bytes: 12, Sha256: "ab", Uploaded: false, Error: "why"}); string(b) != `{"bytes":12,"sha256":"ab","uploaded":false,"error":"why"}` {
		t.Errorf("job_log 字段的形状不对：%s", b)
	}
}

func TestInsideDir(t *testing.T) {
	root := filepath.Join(string(os.PathSeparator), "srv", "work", "task-1")
	for _, p := range []string{filepath.Join(root, "a", "b.txt"), filepath.Join(root, "x.txt"), root} {
		if !insideDir(root, p) {
			t.Errorf("%s 在 %s 里面", p, root)
		}
	}
	for _, p := range []string{filepath.Join(root, "..", "task-1x", "a"), filepath.Join(root, "..", "task-1.etc", "job-log.ndjson")} {
		if insideDir(root, p) {
			t.Errorf("%s 不在 %s 里面", p, root)
		}
	}
}

func TestTestsRequiredButMissingReportFails(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	payload := map[string]any{
		"type":       "ci.job",
		"job":        map[string]any{"steps": []any{map[string]any{"run": "true"}}},
		"acceptance": map[string]any{"tests": map[string]any{"required": true}, "artifact": map[string]any{"required": false}},
	}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-notests", payload)))
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Outcome = %+v", res)
	}
	if st := f.fc.State("t-notests"); st.Failed == nil || !strings.Contains(st.Failed.Error, "不伪造测试通过") {
		t.Errorf("要求测试却没有报告应当失败：%+v", st.Failed)
	}
}

func TestLeaseLostStopsWithoutWritingBack(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	f.fc.SetAlways("report", 409)
	payload := map[string]any{"type": "ci.job", "job": map[string]any{"steps": []any{map[string]any{"run": "echo hi"}}},
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-lost", payload)))
	if res.Outcome != LeaseLost {
		t.Fatalf("Outcome = %+v，want LeaseLost", res)
	}
	if st := f.fc.State("t-lost"); st.Failed != nil {
		t.Errorf("租约丢失后不该再写 fail：%+v", st.Failed)
	}
	if n := count(f.fc.Ops(), "fail") + count(f.fc.Ops(), "result"); n != 0 {
		t.Errorf("租约丢失后不该有任何任务级回写，实际 %d 次", n)
	}
	if dirExists(t, f.workRoot, "t-lost") {
		t.Error("任务目录没有清理")
	}
	if !strings.Contains(f.logs.String(), "租约丢失") {
		t.Error("日志里应有租约丢失的记录")
	}
}

func TestUnauthorizedIsUnreported(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	f.fc.SetAlways("start", 401)
	payload := map[string]any{"type": "ci.job", "job": map[string]any{"steps": []any{map[string]any{"run": "true"}}},
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-401", payload)))
	if res.Outcome != Unreported || !res.Unauthorized {
		t.Fatalf("Outcome = %+v，want Unreported + Unauthorized", res)
	}
	if count(f.fc.Ops(), "fail") != 0 {
		t.Error("令牌失效后不该再尝试 fail")
	}
	if dirExists(t, f.workRoot, "t-401") {
		t.Error("任务目录没有清理")
	}
}

// 主循环在任务执行途中续期令牌后，任务后半程的回写必须用新令牌（旧令牌固化在任务里会吃 401）。
func TestTaskUsesCurrentTokenAfterRenewal(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	job := map[string]any{"steps": []any{map[string]any{"run": "sleep 1; echo hi"}}}
	claim := f.fc.HandOut(ciTask("t-renew", map[string]any{"type": "ci.job", "job": job,
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}))
	// 执行器跑起来之后（第一次 report 之后）再换令牌：之前的调用用旧令牌，之后的全部用新令牌
	var mu sync.Mutex
	current := f.fc.WorkerToken()
	f.deps.Token = func() string { mu.Lock(); defer mu.Unlock(); return current }
	waitReport := func() {
		deadline := time.Now().Add(5 * time.Second)
		for count(f.fc.Ops(), "report") == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	go func() {
		waitReport()
		mu.Lock()
		current = f.fc.RotateToken() // 旧令牌立即失效——真实控制面留 10 分钟宽限，这里故意不留
		mu.Unlock()
	}()
	res := Run(f.deps, claim)
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	mu.Lock()
	fresh := current
	mu.Unlock()
	old, sawOld, sawNew := f.fc.WorkerToken(), false, false
	for i, c := range f.fc.Calls() {
		switch c.Auth {
		case "Bearer " + old:
			sawOld = true // 换令牌之前发出的
		case "Bearer " + fresh:
			sawNew = true
		default:
			t.Errorf("第 %d 个调用 %s 带的不是工位令牌", i, c.Op)
		}
	}
	if !sawOld || !sawNew {
		t.Errorf("换令牌前后应分别用旧 / 新令牌（旧 %v 新 %v）", sawOld, sawNew)
	}
}

func TestMissingExecutorIsInfraFailure(t *testing.T) {
	f := newFixture(t)
	claim := f.fc.HandOut(&protocol.ClaimedTask{TaskID: "t-noexec", Type: "x.y", Payload: map[string]any{"type": "x.y"}})
	res := Run(f.deps, claim)
	if res.Outcome != Failed || !res.IsInfra {
		t.Fatalf("Outcome = %+v，want Failed + IsInfra", res)
	}
	st := f.fc.State("t-noexec")
	if st.Failed == nil || !st.Failed.IsInfraError || !strings.Contains(st.Failed.Error, "x.y") {
		t.Errorf("应当按基础设施错误上报没有执行器：%+v", st.Failed)
	}
}

func TestSecretsOnlyInEnvAndRedacted(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	job := map[string]any{
		"secrets": map[string]any{"NPM_TOKEN": "npm-token"},
		"steps": []any{
			map[string]any{"run": `echo "got: $NPM_TOKEN"; test "$NPM_TOKEN" = "npm_secret_value_xyz"`},
			map[string]any{"run": `echo "again: $NPM_TOKEN" >&2`},
		},
	}
	payload := map[string]any{"type": "ci.job", "job": job,
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-secret", payload, "npm-token")))
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %+v（%s）", res, res.Err)
	}
	if n := count(f.fc.Ops(), "resolve"); n != 1 {
		t.Errorf("同一个标签只该换一次明文，实际 %d 次", n)
	}
	for _, c := range f.fc.Calls() {
		if c.Op == "resolve" && strings.HasPrefix(c.Auth, "Bearer wtok") {
			t.Errorf("换明文必须用 scoped token，不能用工位令牌：%q", c.Auth)
		}
	}
	if strings.Contains(f.logs.String(), "npm_secret_value_xyz") {
		t.Error("明文泄漏到日志")
	}
	for _, p := range f.fc.State("t-secret").Reports {
		if strings.Contains(fmt.Sprint(p), "npm_secret_value_xyz") {
			t.Error("明文泄漏到进度")
		}
	}
	if body := fmt.Sprint(f.fc.State("t-secret").Result); strings.Contains(body, "npm_secret_value_xyz") {
		t.Error("明文泄漏到结果")
	}
}

func TestSecretLabelNotGrantedIsTaskFailure(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	job := map[string]any{"secrets": map[string]any{"X": "not-in-scope"}, "steps": []any{map[string]any{"run": "true"}}}
	payload := map[string]any{"type": "ci.job", "job": job,
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-scope", payload)))
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Outcome = %+v", res)
	}
	if st := f.fc.State("t-scope"); st.Failed == nil || !strings.Contains(st.Failed.Error, "not-in-scope") {
		t.Errorf("标签不在授权范围应按任务失败上报：%+v", st.Failed)
	}
}

func TestArtifactRejectedByControlPlaneIsInfra(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	f.fc.SetAlways("artifact", 500)
	job := map[string]any{"steps": []any{map[string]any{"run": "echo data > a.bin"}}, "artifact": map[string]any{"path": "a.bin"}}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-art", map[string]any{"type": "ci.job", "job": job})))
	if res.Outcome != Failed || !res.IsInfra {
		t.Fatalf("Outcome = %+v，want Failed + IsInfra", res)
	}
	if st := f.fc.State("t-art"); st.Failed == nil || !strings.Contains(st.Failed.Error, "产物上传失败") {
		t.Errorf("产物被拒应按基础设施错误上报：%+v", st.Failed)
	}
}

type panicExecutor struct{}

func (panicExecutor) Type() string { return "x.panic" }
func (panicExecutor) Run(*executor.Context) (*executor.Outcome, error) {
	panic("boom in executor")
}

func TestExecutorPanicIsReportedAsInfra(t *testing.T) {
	f := newFixture(t)
	f.execs["x.panic"] = panicExecutor{}
	res := Run(f.deps, f.fc.HandOut(&protocol.ClaimedTask{TaskID: "t-panic", Type: "x.panic", Payload: map[string]any{"type": "x.panic"}}))
	if res.Outcome != Failed || !res.IsInfra {
		t.Fatalf("Outcome = %+v，want Failed + IsInfra", res)
	}
	if st := f.fc.State("t-panic"); st.Failed == nil || !strings.Contains(st.Failed.Error, "执行器崩溃") {
		t.Errorf("执行器崩溃应当按基础设施错误上报：%+v", st.Failed)
	}
}

func TestApprovalWaitsForDecision(t *testing.T) {
	f := newFixture(t)
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-approval", nil)))
	defer cleanup()

	done := make(chan error, 1)
	go func() {
		done <- r.askApproval(protocol.AskApprovalBody{Action: "deploy", Target: strp("prod"), Reason: strp("release")})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for f.fc.State("t-approval").Approval == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.fc.State("t-approval").Approval == nil {
		t.Fatal("审批请求没有送达")
	}
	select {
	case err := <-done:
		t.Fatalf("审批未决时不该返回（err=%v）", err)
	case <-time.After(120 * time.Millisecond):
	}
	f.fc.SetTaskStatus("running") // 心跳带回 task_status=running = 已批准
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("批准后应返回 nil：%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("批准后没有返回")
	}

	f.fc.SetAutoReject(true)
	err := r.askApproval(protocol.AskApprovalBody{Action: "deploy"})
	var tf *executor.Failure
	if !errors.As(err, &tf) || tf.IsInfra || !strings.Contains(err.Error(), "自动拒绝") {
		t.Fatalf("auto_rejected 应当是任务级失败：%v", err)
	}
}

// 控制面请求取消（心跳带回 task_status=cancel_requested，PROTOCOL §3.4）的用例：执行器用替身，不起进程，哪里都跑得了；
// 真跑一个 ci.actions 作业的那条用例要 shell（下面单独一个）。替身在等待时把执行器拿到的取消通道与任务上下文看清楚。

// cancelProbe 是替身执行器：跑起来先报个到（started），然后等取消通道关上（ctxErr 记下那一刻任务上下文的状态），
// 关上之后再按 afterCancel 的意思办：立刻交回结果（收尾步骤跑完了），或者一直等到任务上下文被取消（收尾步骤停不下来）。
type cancelProbe struct {
	typ         string
	afterCancel func(c *executor.Context) (*executor.Outcome, error)
	started     chan struct{}
	ctxErr      chan error
	got         chan string // "cancelled" = 取消通道关上了；"ctx" = 没关通道、任务上下文先被取消；"none" = 两者都没有
}

func newCancelProbe(typ string) *cancelProbe {
	return &cancelProbe{typ: typ, started: make(chan struct{}), ctxErr: make(chan error, 1), got: make(chan string, 1)}
}

func (p *cancelProbe) Type() string { return p.typ }

func (p *cancelProbe) Run(c *executor.Context) (*executor.Outcome, error) {
	close(p.started)
	if p.afterCancel == nil {
		p.afterCancel = func(*executor.Context) (*executor.Outcome, error) {
			return &executor.Outcome{Result: map[string]any{"conclusion": "cancelled"}, Conclusion: "cancelled"}, nil
		}
	}
	if c.Cancelled == nil {
		p.got <- "none"
		return nil, errors.New("执行器没有拿到取消通道")
	}
	select {
	case <-c.Cancelled:
		p.got <- "cancelled"
		p.ctxErr <- c.Ctx.Err()
		return p.afterCancel(c)
	case <-c.Ctx.Done():
		// 没等取消通道就看见任务上下文被取消：其它任务类型的做法（不关通道、直接停）
		p.got <- "ctx"
		return nil, c.Ctx.Err()
	case <-time.After(10 * time.Second):
		p.got <- "none"
		return nil, errors.New("等不到取消请求")
	}
}

// waitFor 轮询直到 cond 成立（最多 5 秒）。假控制面在任务发出去之前查不到状态（State 返回 nil），cond 自己要防这个。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("等不到：%s", what)
	}
}

// lastReportOf 是假控制面为一个任务记下的最后一次进度。
func lastReportOf(t *testing.T, st *fakecontrol.TaskState) map[string]any {
	t.Helper()
	if st == nil || len(st.Reports) == 0 {
		t.Fatalf("没有任何进度上报：%+v", st)
	}
	return st.Reports[len(st.Reports)-1]
}

// 心跳带回 cancel_requested：取消通道关上、任务上下文没有被取消（租约还有效）；执行器把收尾步骤跑完、交回结果，
// 任务照常上报结果（不走 /fail），作业结论 cancelled。
func TestCancelRequestReachesActionsExecutor(t *testing.T) {
	f := newFixture(t)
	probe := newCancelProbe(config.CIActions)
	f.execs[config.CIActions] = probe
	task := ciTask("t-cancel-ask", actionsPayload())
	task.Type = config.CIActions
	done := make(chan *Result, 1)
	go func() { done <- Run(f.deps, f.fc.HandOut(task)) }()
	<-probe.started // 执行器跑起来之后，控制面才请求取消（走的是按节拍发的那次心跳）
	f.fc.SetTaskStatus("cancel_requested")
	res := <-done
	if got := <-probe.got; got != "cancelled" {
		t.Errorf("执行器应看到取消通道关上，实际 %q；日志：\n%s", got, f.logs.String())
	}
	if err := <-probe.ctxErr; err != nil {
		t.Errorf("取消通道关上的那一刻任务上下文不该被取消（租约还有效）：%v", err)
	}
	if res.Outcome != Reported || res.Conclusion != "cancelled" {
		t.Fatalf("Result = %+v，want Reported + 作业结论 cancelled；日志：\n%s", res, f.logs.String())
	}
	st := f.fc.State("t-cancel-ask")
	if st.Failed != nil || st.Result == nil || st.Result.ResultSummary["conclusion"] != "cancelled" {
		t.Errorf("收尾步骤跑完应照常 /result（不走 /fail）：failed=%+v summary=%v", st.Failed, st.Result.ResultSummary)
	}
	if n := count(f.fc.Ops(), "fail"); n != 0 {
		t.Errorf("不该走 /fail，实际 %d 次", n)
	}
	if !strings.Contains(f.logs.String(), "task 收到取消请求：终止正在运行的步骤，收尾步骤") || !strings.Contains(f.logs.String(), `"job_conclusion":"cancelled"`) {
		t.Errorf("日志应记下取消请求与作业结论：\n%s", f.logs.String())
	}
	if dirExists(t, f.workRoot, "t-cancel-ask") {
		t.Error("任务目录没有清理")
	}
}

// 宽限期到了任务还没结束（收尾步骤停不下来）：强制停止——任务上下文被取消；按失败上报，但不是基础设施错误，
// detail 带 cancelled 与 cancel_grace_exceeded。
func TestCancelGraceExceededForcesStop(t *testing.T) {
	f := newFixture(t)
	f.deps.CancelGrace = 150 * time.Millisecond
	probe := newCancelProbe(config.CIActions)
	probe.afterCancel = func(c *executor.Context) (*executor.Outcome, error) {
		<-c.Ctx.Done() // 收尾步骤一直不结束：等到被强制停止
		return nil, c.Ctx.Err()
	}
	f.execs[config.CIActions] = probe
	task := ciTask("t-cancel-force", actionsPayload())
	task.Type = config.CIActions
	done := make(chan *Result, 1)
	go func() { done <- Run(f.deps, f.fc.HandOut(task)) }()
	<-probe.started
	f.fc.SetTaskStatus("cancel_requested")
	start := time.Now()
	res := <-done
	if got := <-probe.got; got != "cancelled" {
		t.Errorf("应先看到取消通道关上，实际 %q；日志：\n%s", got, f.logs.String())
	}
	if err := <-probe.ctxErr; err != nil {
		t.Fatalf("宽限期之内任务上下文不该被取消：%v", err)
	}
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Result = %+v，want Failed 且不是基础设施错误；日志：\n%s", res, f.logs.String())
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Errorf("应当等满宽限期才强制停止，实际 %s 后就结束了", elapsed)
	}
	st := f.fc.State("t-cancel-force")
	if st.Failed == nil || st.Failed.IsInfraError || !strings.Contains(st.Failed.Error, "操作已被取消：收尾步骤没有在宽限期内结束") {
		t.Errorf("失败上报不对：%+v", st.Failed)
	}
	if st.Result != nil || count(f.fc.Ops(), "result") != 0 {
		t.Error("强制停止的任务没有结果可报，不该走 /result")
	}
	last := lastReportOf(t, st)
	if last["phase"] != "failed" || last["cleaned"] != true || last["cancelled"] != true || last["cancel_grace_exceeded"] != true {
		t.Errorf("最后一次进度不对：%v", last)
	}
	if !strings.Contains(f.logs.String(), "强制停止") {
		t.Errorf("日志应记下强制停止：\n%s", f.logs.String())
	}
}

// 其它任务类型的执行器不认取消通道：收到取消请求立刻停止（同从前租约丢失时的做法），按「被取消」上报——
// 不是基础设施错误，detail 带 cancelled、不带 cancel_grace_exceeded。
func TestCancelRequestStopsOtherTaskTypes(t *testing.T) {
	f := newFixture(t)
	probe := newCancelProbe("x.slow")
	f.execs["x.slow"] = probe
	task := &protocol.ClaimedTask{TaskID: "t-cancel-other", Type: "x.slow", Payload: map[string]any{"type": "x.slow"}, IsolationRequirement: isolation.Degraded}
	done := make(chan *Result, 1)
	go func() { done <- Run(f.deps, f.fc.HandOut(task)) }()
	<-probe.started
	f.fc.SetTaskStatus("cancel_requested")
	res := <-done
	if got := <-probe.got; got != "ctx" {
		t.Errorf("其它任务类型不关取消通道、直接取消任务上下文，实际 %q；日志：\n%s", got, f.logs.String())
	}
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Result = %+v，want Failed 且不是基础设施错误；日志：\n%s", res, f.logs.String())
	}
	st := f.fc.State("t-cancel-other")
	if st.Failed == nil || st.Failed.IsInfraError || st.Failed.Error != "操作已被取消" {
		t.Errorf("失败上报不对：%+v", st.Failed)
	}
	last := lastReportOf(t, st)
	if last["phase"] != "failed" || last["cancelled"] != true {
		t.Errorf("最后一次进度应带 cancelled：%v", last)
	}
	if _, has := last["cancel_grace_exceeded"]; has {
		t.Errorf("没有等宽限期的任务不该带 cancel_grace_exceeded：%v", last)
	}
	if strings.Contains(f.logs.String(), "租约丢失") {
		t.Errorf("取消请求不是租约丢失：\n%s", f.logs.String())
	}
}

// 认领后的第一拍心跳就带回取消请求（执行器还没起）：其它任务类型同样按「被取消」上报，不该当成工位令牌失效。
func TestCancelRequestBeforeStart(t *testing.T) {
	f := newFixture(t)
	probe := newCancelProbe("x.slow")
	f.execs["x.slow"] = probe
	f.fc.SetTaskStatus("cancel_requested") // 任务一交到工位手上，第一次心跳就看到取消请求
	task := &protocol.ClaimedTask{TaskID: "t-cancel-early", Type: "x.slow", Payload: map[string]any{"type": "x.slow"}, IsolationRequirement: isolation.Degraded}
	res := Run(f.deps, f.fc.HandOut(task))
	if res.Outcome != Failed || res.IsInfra || res.Err != "操作已被取消" {
		t.Fatalf("Result = %+v，want Failed、不是基础设施错误、操作已被取消；日志：\n%s", res, f.logs.String())
	}
	select {
	case <-probe.started:
		t.Error("开始之前就被取消的任务不该再起执行器")
	default:
	}
	st := f.fc.State("t-cancel-early")
	if st == nil || st.Failed == nil || st.Failed.IsInfraError || st.Failed.Error != "操作已被取消" {
		t.Errorf("失败上报不对：%+v", st)
	}
	last := lastReportOf(t, st)
	if last["phase"] != "failed" || last["cancelled"] != true {
		t.Errorf("最后一次进度应带 cancelled：%v", last)
	}
	if _, has := last["cancel_grace_exceeded"]; has {
		t.Errorf("没有等宽限期的任务不该带 cancel_grace_exceeded：%v", last)
	}
}

// 同样是开始之前就被请求取消，ci.actions 的作业照常起：执行器拿到的是取消通道（不是被取消的任务上下文），
// 收尾步骤跑完，结果照常 /result（不走 /fail）。
func TestCancelRequestBeforeStartActionsJob(t *testing.T) {
	f := newFixture(t)
	probe := newCancelProbe(config.CIActions)
	f.execs[config.CIActions] = probe
	f.fc.SetTaskStatus("cancel_requested")
	task := ciTask("t-cancel-early-job", actionsPayload())
	task.Type = config.CIActions
	res := Run(f.deps, f.fc.HandOut(task))
	if got := <-probe.got; got != "cancelled" {
		t.Errorf("执行器应看到取消通道关上，实际 %q；日志：\n%s", got, f.logs.String())
	}
	if err := <-probe.ctxErr; err != nil {
		t.Errorf("任务上下文不该被取消（租约还有效）：%v", err)
	}
	if res.Outcome != Reported || res.Conclusion != "cancelled" {
		t.Fatalf("Result = %+v，want Reported + 作业结论 cancelled；日志：\n%s", res, f.logs.String())
	}
	st := f.fc.State("t-cancel-early-job")
	if st.Failed != nil || st.Result == nil || count(f.fc.Ops(), "fail") != 0 {
		t.Errorf("开始前被取消的作业应照常 /result（不走 /fail）：failed=%+v result=%v", st.Failed, st.Result)
	}
}

// 等待人工审批时收到取消请求：不再等审批，按「等待人工审批时任务被取消」上报（不是基础设施错误，detail 带 cancelled）。
func TestApprovalCancelRequest(t *testing.T) {
	f := newFixture(t)
	ask := &approvalExecutor{}
	f.execs[config.CIActions] = ask
	task := ciTask("t-cancel-approval", nil)
	task.Type = config.CIActions
	done := make(chan *Result, 1)
	go func() { done <- Run(f.deps, f.fc.HandOut(task)) }()
	waitFor(t, "审批请求送达", func() bool {
		st := f.fc.State("t-cancel-approval")
		return st != nil && st.Approval != nil
	})
	time.Sleep(150 * time.Millisecond) // 等几拍心跳：审批未决时它一直等着
	select {
	case res := <-done:
		t.Fatalf("审批未决、也没有取消时不该返回：%+v", res)
	default:
	}
	f.fc.SetTaskStatus("cancel_requested")
	res := <-done
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Result = %+v，want Failed 且不是基础设施错误；日志：\n%s", res, f.logs.String())
	}
	st := f.fc.State("t-cancel-approval")
	if st.Failed == nil || st.Failed.IsInfraError || st.Failed.Error != "等待人工审批时任务被取消" {
		t.Errorf("失败上报不对：%+v", st.Failed)
	}
	last := lastReportOf(t, st)
	if last["phase"] != "failed" || last["cancelled"] != true {
		t.Errorf("最后一次进度应带 cancelled：%v", last)
	}
	if _, has := last["cancel_grace_exceeded"]; has {
		t.Errorf("等审批被取消不该带 cancel_grace_exceeded：%v", last)
	}
}

// approvalExecutor 只做一件事：申请人工审批，把结果原样交回。
type approvalExecutor struct{}

func (*approvalExecutor) Type() string { return config.CIActions }
func (*approvalExecutor) Run(c *executor.Context) (*executor.Outcome, error) {
	if err := c.AskApproval(c.Ctx, protocol.AskApprovalBody{Action: "deploy", Target: strp("prod"), Reason: strp("release")}); err != nil {
		return nil, err
	}
	return &executor.Outcome{}, nil
}

// 真跑一个 ci.actions 作业：控制面在第一步运行途中请求取消——这一步被终止、记 cancelled，没写 if 的步骤 skipped，
// if: always() 的收尾步骤照跑；任务照常上报结果（不走 /fail），作业结论 cancelled，结果文件是产物。
func TestCIActionsCancelRequestRunsAlwaysSteps(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	steps := []any{
		map[string]any{"name": "long", "run": "echo started; sleep 20 >/dev/null 2>&1"},
		map[string]any{"name": "never", "run": "touch never.txt"},
		map[string]any{"name": "after", "if": "${{ always() }}", "run": "echo cleanup"},
	}
	task := ciTask("t-cancel-job", actionsPayload(steps...))
	task.Type = config.CIActions
	done := make(chan *Result, 1)
	go func() { done <- Run(f.deps, f.fc.HandOut(task)) }()
	waitFor(t, "第一步跑起来", func() bool {
		st := f.fc.State("t-cancel-job")
		if st == nil {
			return false
		}
		for _, p := range st.Reports {
			if p["step"] == float64(1) && p["state"] == "running" {
				return true
			}
		}
		return false
	})
	f.fc.SetTaskStatus("cancel_requested")
	res := <-done
	if res.Outcome != Reported || res.Conclusion != "cancelled" {
		t.Fatalf("Result = %+v，want Reported + 作业结论 cancelled；日志：\n%s", res, f.logs.String())
	}
	st := f.fc.State("t-cancel-job")
	if st.Failed != nil || count(f.fc.Ops(), "fail") != 0 {
		t.Errorf("作业被取消不是任务失败，不该走 /fail：%+v", st.Failed)
	}
	result, _ := st.Result.ResultSummary["result"].(map[string]any)
	if result["conclusion"] != "cancelled" || result["error"] != "操作已被取消" {
		t.Errorf("结果文件不对：%v", result)
	}
	var got []string
	if raw, ok := result["steps"].([]any); ok {
		for _, s := range raw {
			if m, ok := s.(map[string]any); ok {
				got = append(got, fmt.Sprintf("%v/%v/%v/%v", m["name"], m["outcome"], m["conclusion"], m["error"]))
			}
		}
	}
	if want := []string{"long/cancelled/cancelled/cancelled", "never/skipped/skipped/<nil>", "after/success/success/<nil>"}; !reflect.DeepEqual(got, want) {
		t.Errorf("结果文件里的步骤 = %v，want %v", got, want)
	}
	last := lastReportOf(t, st)
	if last["phase"] != "done" || last["cleaned"] != true {
		t.Errorf("最后一次进度不对：%v", last)
	}
}

func TestLLMKey(t *testing.T) {
	f := newFixture(t)
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-llm", nil)))
	defer cleanup()
	k, err := r.llmKey()
	if err != nil || k.Key == "" || k.KeyID != "key-1" {
		t.Fatalf("llmKey = %+v, %v", k, err)
	}
	if scrubbed := f.deps.Log.Redactor().Scrub("x " + k.Key + " y"); scrubbed != "x *** y" {
		t.Errorf("模型 key 应登记进遮蔽器：%q", scrubbed)
	}
	f.fc.SetLLMDeny(true)
	_, err = r.llmKey()
	var tf *executor.Failure
	if !errors.As(err, &tf) || tf.IsInfra || !strings.Contains(err.Error(), "预算") {
		t.Fatalf("预算超限应当是任务级失败：%v", err)
	}
}

func TestTaskAPI(t *testing.T) {
	f := newFixture(t)
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-api", nil, "npm-token")))
	defer cleanup()
	api, err := startTaskAPI()
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	api.setHandler(r.handleAPI)
	if !strings.HasPrefix(api.URL, "http://127.0.0.1:") || len(api.Token) != 64 {
		t.Fatalf("回环接口应只听 127.0.0.1 且令牌为 64 位十六进制：%s %s", api.URL, api.Token)
	}

	post := func(path string, body string, auth bool) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, api.URL+path, strings.NewReader(body))
		if auth {
			req.Header.Set("Authorization", "Bearer "+api.Token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s：%v", path, err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	if code, m := post("/secret", `{"label":"npm-token"}`, false); code != 401 || m["ok"] != false {
		t.Errorf("没带令牌应 401：%d %v", code, m)
	}
	code, m := post("/secret", `{"label":"npm-token"}`, true)
	data, _ := m["data"].(map[string]any)
	if code != 200 || data["value"] != "npm_secret_value_xyz" {
		t.Errorf("换明文失败：%d %v", code, m)
	}
	if strings.Contains(f.logs.String(), "npm_secret_value_xyz") {
		t.Error("明文泄漏到日志")
	}
	if code, m := post("/secret", `not json`, true); code != 400 || m["error"].(map[string]any)["code"] != "task_failed" {
		t.Errorf("请求体不合法应 400 task_failed：%d %v", code, m)
	}
	if code, m := post("/secret", `{"label":"nope"}`, true); code != 400 {
		t.Errorf("标签不在授权范围应 400：%d %v", code, m)
	}
	if code, m := post("/report", `{"progress":{"step":1,"state":"running"}}`, true); code != 200 {
		t.Errorf("report 失败：%d %v", code, m)
	}
	if n := len(f.fc.State("t-api").Reports); n != 1 {
		t.Errorf("进度应到达控制面一次，实际 %d", n)
	}
	if code, _ := post("/bogus", `{}`, true); code != 400 {
		t.Errorf("未知接口应 400：%d", code)
	}

	req, _ := http.NewRequest(http.MethodGet, api.URL+"/ctx", nil)
	req.Header.Set("Authorization", "Bearer "+api.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	m = map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&m)
	data, _ = m["data"].(map[string]any)
	task, _ := data["task"].(map[string]any)
	if task["task_id"] != "t-api" {
		t.Errorf("ctx 应带任务：%v", m)
	}
	if b, _ := json.Marshal(data); strings.Contains(string(b), "grant-") || strings.Contains(string(b), "wtok") {
		t.Error("ctx 不得带任何令牌")
	}
	if code, _ := post("/ctx", ``, true); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /ctx 应 405：%d", code)
	}
}

func TestFetch(t *testing.T) {
	f := newFixture(t)
	content := "hello world"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "404") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(content))
	}))
	defer srv.Close()
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	client, err := protocol.New(f.fc.URL, protocol.Options{CABundle: pemBytes})
	if err != nil {
		t.Fatal(err)
	}
	f.deps.Client = client
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-fetch", nil)))
	defer cleanup()
	r.dir, err = f.deps.Backend.Prepare("t-fetch")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	ctx := context.Background()

	if err := r.fetch(ctx, srv.URL+"/pkg.txt?sig=SECRETQUERY", "sub/dir/a.txt", executor.FetchOptions{Sha256: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatalf("正常下载失败：%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(r.dir.Host, "sub", "dir", "a.txt")); err != nil || string(b) != content {
		t.Fatalf("下载内容不对：%q %v", b, err)
	}
	if strings.Contains(f.logs.String(), "SECRETQUERY") {
		t.Error("签名 URL 的查询串不该进日志")
	}

	cases := []struct {
		name, url, to string
		opts          executor.FetchOptions
		wantIn        string
	}{
		{"sha 不符", srv.URL, "b.txt", executor.FetchOptions{Sha256: strings.Repeat("0", 64)}, "sha256"},
		{"超过上限", srv.URL, "c.txt", executor.FetchOptions{MaxBytes: 2}, "大小上限"},
		{"非 https", "http://127.0.0.1:1/a", "d.txt", executor.FetchOptions{}, "https"},
		{"越界", srv.URL, "../escape", executor.FetchOptions{}, "相对路径"},
		{"绝对路径", srv.URL, "/tmp/escape", executor.FetchOptions{}, "相对路径"},
		{"HTTP 404", srv.URL + "/missing-should-be-404", "e.txt", executor.FetchOptions{}, ""},
	}
	for _, c := range cases {
		err := r.fetch(ctx, c.url, c.to, c.opts)
		var tf *executor.Failure
		if !errors.As(err, &tf) || tf.IsInfra {
			t.Errorf("%s：应当是任务级失败，实际 %v", c.name, err)
			continue
		}
		if c.wantIn != "" && !strings.Contains(err.Error(), c.wantIn) {
			t.Errorf("%s：错误信息应含 %q：%v", c.name, c.wantIn, err)
		}
	}
	if _, err := os.Stat(filepath.Join(r.dir.Host, "b.txt")); !os.IsNotExist(err) {
		t.Error("校验失败的下载不该留下成品文件")
	}
	leftovers, _ := filepath.Glob(filepath.Join(r.dir.Host, "*.part"))
	if len(leftovers) != 0 {
		t.Errorf("不该留下 .part 临时文件：%v", leftovers)
	}
}

func TestOpenArtifactRejectsEscapeAndOversize(t *testing.T) {
	f := newFixture(t)
	dir, err := f.deps.Backend.Prepare("t-read")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.CloseRoot()
	if art, err := openArtifact(dir, "../x", 100); err == nil || art != nil {
		t.Error("越界路径应当拒绝")
	}
	if art, err := openArtifact(dir, "missing.txt", 100); err == nil || art != nil {
		t.Error("不存在的文件应当拒绝")
	}
	if art, err := openArtifact(dir, ".", 100); err == nil || art != nil {
		t.Error("目录应当拒绝")
	}
	if err := os.WriteFile(filepath.Join(dir.Host, "big.txt"), make([]byte, 101), 0o600); err != nil {
		t.Fatal(err)
	}
	if art, err := openArtifact(dir, "big.txt", 100); err == nil || art != nil {
		t.Error("超过上限应当拒绝")
	}
}

// 产物不整份读进内存（审计二 Q-02）：打开时只算出字节数与摘要，正文到发送时才从文件里读。
// 字节数、摘要同直接读文件算出来的一致；「重新打开」给出同样的一份。
func TestOpenArtifactStreamsFromFile(t *testing.T) {
	f := newFixture(t)
	dir, err := f.deps.Backend.Prepare("t-stream")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.CloseRoot()
	// 3 MiB 多一点：比一次读的缓冲大得多，前后内容不重复（伪随机就够了，不必不可预测）
	content := make([]byte, 3<<20+12345)
	x := uint32(0x9E3779B9)
	for i := range content {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		content[i] = byte(x)
	}
	if err := os.WriteFile(filepath.Join(dir.Host, "out.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	art, err := openArtifact(dir, "out.bin", int64(len(content)))
	if err != nil {
		t.Fatalf("openArtifact：%v", err)
	}
	defer art.Close()
	if art.size != int64(len(content)) || art.sum != hex.EncodeToString(sum[:]) {
		t.Errorf("字节数与摘要不对：size=%d sum=%s", art.size, art.sum)
	}
	got, err := io.ReadAll(art)
	if err != nil || !bytes.Equal(got, content) {
		t.Errorf("从头读一遍应得到文件的全部内容：读了 %d 字节（文件 %d 字节），错误 %v", len(got), len(content), err)
	}
	again, err := art.reopen()
	if err != nil {
		t.Fatalf("重新打开：%v", err)
	}
	if closer, ok := again.(io.Closer); ok {
		defer closer.Close()
	}
	got2, err := io.ReadAll(again)
	if err != nil || !bytes.Equal(got2, content) {
		t.Errorf("重新打开的一份应与文件内容一致：读了 %d 字节，错误 %v", len(got2), err)
	}
	// 上限正好等于文件大小时能打开；小一个字节就拒绝
	art2, err := openArtifact(dir, "out.bin", int64(len(content)))
	if err != nil {
		t.Fatalf("上限等于文件大小应能打开：%v", err)
	}
	_ = art2.Close()
	if art3, err := openArtifact(dir, "out.bin", int64(len(content))-1); err == nil || art3 != nil {
		t.Error("比上限多一个字节应当拒绝")
	}
}

// 产物上传走的是文件流：控制面收到的内容与文件逐字节一致、长度与摘要对得上，最后一次进度里的 artifact_bytes
// 是文件的字节数。
func TestArtifactIsUploadedFromFileStream(t *testing.T) {
	f := newFixture(t)
	content := []byte("artifact content \x00\x01\xff\nsecond line\n")
	creator := func(c *executor.Context) (*executor.Outcome, error) {
		if err := os.WriteFile(filepath.Join(c.Dir.Host, "result.bin"), content, 0o600); err != nil {
			return nil, err
		}
		return &executor.Outcome{Result: map[string]any{"done": true}, ArtifactPath: "result.bin"}, nil
	}
	claim := f.treeTask("t-artifact-stream")
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: creator}
	r, cleanup := newRun(f.deps, claim)
	defer cleanup()
	res := r.execute()
	if res == nil || res.Outcome != Reported {
		t.Fatalf("应正常上报结果，实际 %+v；日志：\n%s", res, f.logs.String())
	}
	sum := sha256.Sum256(content)
	want := hex.EncodeToString(sum[:])
	calls := f.fc.Calls()
	uploads, reported := 0, int64(-1)
	for i := range calls {
		switch calls[i].Op {
		case "artifact":
			uploads++
			if !bytes.Equal(calls[i].Body, content) || calls[i].Sha256 != want || calls[i].ContentLength != int64(len(content)) {
				t.Errorf("产物上传的请求不对：长度 %d（应 %d），摘要 %s（应 %s），内容一致=%t",
					calls[i].ContentLength, len(content), calls[i].Sha256, want, bytes.Equal(calls[i].Body, content))
			}
		case "report":
			if v, ok := calls[i].Progress["artifact_bytes"].(float64); ok {
				reported = int64(v)
			}
		}
	}
	if uploads != 1 {
		t.Errorf("产物应只上传一次，实际 %d 次", uploads)
	}
	if reported != int64(len(content)) {
		t.Errorf("最后一次进度里的 artifact_bytes 应为 %d，实际 %d", len(content), reported)
	}
	if st := f.fc.State("t-artifact-stream"); st == nil || !bytes.Equal(st.Artifact, content) {
		t.Errorf("控制面存下的产物应与文件一致，实际 %+v", st)
	}
}

func TestResolveInside(t *testing.T) {
	dir := &isolation.TaskDir{TaskID: "x", Host: filepath.Join(string(os.PathSeparator), "srv", "work", "task-x")}
	for _, bad := range []string{"", "/etc/passwd", "a/../../b", "..", "a\\b", "."} {
		if _, err := resolveInside(dir, bad); err == nil {
			t.Errorf("%q 应当拒绝", bad)
		}
	}
	if p, err := resolveInside(dir, "a/b/../c.txt"); err != nil || p != filepath.Join(dir.Host, "a", "c.txt") {
		t.Errorf("正规化的相对路径应当放行：%q %v", p, err)
	}
}

func TestGuardAndBackoffHelpers(t *testing.T) {
	f := newFixture(t)
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-guard", nil)))
	defer cleanup()
	pe := &protocol.ProtocolError{Status: 409, Code: "fencing_conflict"}
	if err := r.guard(pe); !errors.Is(err, errLeaseLost) || !r.leaseLost.Load() || r.abort.Err() == nil {
		t.Errorf("409 应判为租约丢失并取消任务上下文：%v", err)
	}
	if err := r.guard(&protocol.ProtocolError{Status: 401}); !errors.Is(err, errUnauthorized) {
		t.Errorf("401 应判为令牌失效：%v", err)
	}
	other := &protocol.ProtocolError{Status: 400, Code: "bad"}
	if err := r.guard(other); !errors.Is(err, other) {
		t.Errorf("其它错误应原样返回：%v", err)
	}
}
