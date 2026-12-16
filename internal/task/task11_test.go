// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

// 协议 1.1 的用例：续做的准备、回环任务接口的受限令牌、任务树请求与交还工位、申请审批、/result 的 waiting_children。
// 执行器一律用替身（probe），不依赖 /bin/sh——这一组在 Windows 上也跑。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// probe 是替身执行器：把执行器上下文交给测试给的那段代码，由它决定交回什么。
type probe struct {
	typ string
	run func(c *executor.Context) (*executor.Outcome, error)
}

func (p *probe) Type() string { return p.typ }
func (p *probe) Run(c *executor.Context) (*executor.Outcome, error) {
	return p.run(c)
}

const typeTree = "stub.tree"

// okOutcome 是一个普普通通的成功结果。
func okOutcome() *executor.Outcome {
	return &executor.Outcome{Result: map[string]any{"done": true}}
}

// treeTask 造一个要求协议 1.1 的任务并发出租约：带 task.protocol（task_api 列出 taskAPI），带 task.tree。
func (f *fixture) treeTask(id string, taskAPI ...string) *protocol.ClaimResponse {
	task := &protocol.ClaimedTask{
		TaskID: id, Mode: "inline", Priority: 5, Type: typeTree, Payload: payloadOf(map[string]any{"type": typeTree}),
		IsolationRequirement: isolation.Degraded,
		Tree:                 &protocol.TaskTree{TreeID: "tree-1", Depth: 1, ParentTaskID: strp("t-parent")},
		Protocol:             &protocol.TaskProtocol{MinVersion: "1.1", TaskAPI: taskAPI},
	}
	return f.fc.HandOut(task)
}

// resumeFrom 按认领应答里 resume 一段的 JSON 原文解出 Resume（与真实认领走同一条路）。
func resumeFrom(t *testing.T, raw string) *protocol.Resume {
	t.Helper()
	var res protocol.Resume
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("resume JSON 不合法：%v", err)
	}
	return &res
}

// apiCall 用执行器拿到的令牌调回环任务接口，返回状态码、应答头与解出来的信封。
func apiCall(t *testing.T, c *executor.Context, method, path, body string) (int, http.Header, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, c.TaskAPIURL+path, rd)
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.TaskAPIToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s：%v", method, path, err)
	}
	defer resp.Body.Close()
	m := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, resp.Header, m
}

func errCode(m map[string]any) string {
	if e, ok := m["error"].(map[string]any); ok {
		code, _ := e["code"].(string)
		return code
	}
	return ""
}

// assertHandedBack：已交还的任务不发 /result、/fail，也不发收尾进度；工作目录清掉了。
func assertHandedBack(t *testing.T, f *fixture, res *Result, id, why string) {
	t.Helper()
	if res.Outcome != HandedBack || res.HandBack != why {
		t.Fatalf("结论 = %s（%q），want handed_back（%q）；日志：\n%s", res.Outcome, res.HandBack, why, f.logs.String())
	}
	ops := f.fc.Ops()
	if count(ops, "result") != 0 || count(ops, "fail") != 0 {
		t.Errorf("交还之后不该再回写：调用序列 = %v", ops)
	}
	st := f.fc.State(id)
	for _, rep := range st.Reports {
		if phase, _ := rep["phase"].(string); phase == "done" || phase == "failed" {
			t.Errorf("交还之后不该发收尾进度：%v", rep)
		}
	}
	if st.Result != nil || st.Failed != nil {
		t.Errorf("控制面不该收到 result / fail：%+v %+v", st.Result, st.Failed)
	}
	if dirExists(t, f.workRoot, id) {
		t.Error("交还之后工作目录没有清理")
	}
	if strings.Contains(f.logs.String(), "租约丢失") {
		t.Errorf("交还不是租约丢失，日志里不该出现租约丢失：\n%s", f.logs.String())
	}
}

/* ───────── 3.2 认领应答 / 3.4 续做的准备 ───────── */

func TestResumePrepDownloadsArtifactsAndInjectsEnv(t *testing.T) {
	f := newFixture(t)
	content := []byte("child artifact bytes\n")
	f.fc.SetArtifact("t-resume", "child-a", content, "", 0)
	raw := `{"kind":"children","own_summary":{"note":"已委派两件事"},"own_notes":"续做时先看子任务的结果",
	  "children":[{"task_id":"child-a","delegation_id":"del-1","state":"completed","summary":{"success":true},
	               "artifact":{"ref":"artifact://child-a","sha256":"` + protocol.Sha256Hex(content) + `","bytes":` +
		jsonInt(len(content)) + `}},
	              {"task_id":"child-b","delegation_id":"del-2","state":"failed","error":"构建失败"}]}`
	claim := f.treeTask("t-resume", "delegate", "ask", "return")
	claim.Resume = resumeFrom(t, raw)

	// 执行器跑的时候把这些读出来：任务结束后工作目录就清掉了
	var seen executor.Context
	var artifact, written []byte
	var childDirErr, partErr error
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		seen = *c
		host := c.Dir.Host
		artifact, _ = os.ReadFile(filepath.Join(host, ".ohpcd-resume", "children", "child-a", "artifact"))
		written, _ = os.ReadFile(filepath.Join(host, ".ohpcd-resume", "resume.json"))
		_, childDirErr = os.Stat(filepath.Join(host, ".ohpcd-resume", "children", "child-b"))
		_, partErr = os.Stat(filepath.Join(host, ".ohpcd-resume", "resume.json.part"))
		return okOutcome(), nil
	}}
	res := Run(f.deps, claim)
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}

	if seen.ResumeKind != "children" {
		t.Errorf("ResumeKind = %q，want children", seen.ResumeKind)
	}
	if seen.ResumeFile == "" {
		t.Fatal("续做的任务没有给 ResumeFile")
	}
	wantFile, err := seen.Dir.TaskPath(".ohpcd-resume/resume.json")
	if err != nil || seen.ResumeFile != wantFile {
		t.Errorf("ResumeFile = %q，want %q（任务进程眼里的路径）：%v", seen.ResumeFile, wantFile, err)
	}
	// 文件都在第一步之前写好了：执行器跑的时候它们已经在任务目录里
	if string(artifact) != string(content) {
		t.Errorf("子任务的产物不对：%q", artifact)
	}
	if !os.IsNotExist(childDirErr) {
		t.Errorf("没有产物引用的子任务不该有目录：err = %v", childDirErr)
	}
	// resume.json 是认领应答里 resume 的原文
	if len(written) == 0 {
		t.Fatal("resume.json 没有写")
	}
	var wantRaw, gotRaw any
	_ = json.Unmarshal([]byte(raw), &wantRaw)
	if err := json.Unmarshal(written, &gotRaw); err != nil || !reflect.DeepEqual(wantRaw, gotRaw) {
		t.Errorf("resume.json 与认领应答里的 resume 不一致：\n得到 %s\n应得 %s", written, raw)
	}
	if !os.IsNotExist(partErr) {
		t.Errorf("临时文件没有清掉：err = %v", partErr)
	}
	// 取产物发生在 start 之后、第一步之前；取了一次就成
	ops := f.fc.Ops()
	if n := count(ops, "resume-artifacts"); n != 1 {
		t.Errorf("应取一次子任务的产物，实际 %d 次：%v", n, ops)
	}
	startAt, fetchAt := -1, -1
	for i, op := range ops {
		if op == "start" && startAt < 0 {
			startAt = i
		}
		if op == "resume-artifacts" && fetchAt < 0 {
			fetchAt = i
		}
	}
	if startAt < 0 || fetchAt < startAt {
		t.Errorf("取产物应在 start 之后：%v", ops)
	}
	for _, c := range f.fc.Calls() {
		if c.Op == "resume-artifacts" {
			if c.Path != "/v1/runners/tasks/t-resume/resume-artifacts/child-a" || c.Fencing != claim.Lease.FencingToken || c.Auth != "Bearer "+f.fc.WorkerToken() {
				t.Errorf("取产物的请求不对：%+v", c)
			}
		}
	}
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestResumePrepAnswerKind(t *testing.T) {
	f := newFixture(t)
	raw := `{"kind":"answer","question":{"question_id":"q-9","kind":"approval","title":"可以发布吗","body":"","options":[]},
	  "answer":{"status":"approved","value":null,"note":"可以","by":"u-1","at":"2026-12-09T00:00:00Z"}}`
	claim := f.treeTask("t-answer")
	claim.Resume = resumeFrom(t, raw)
	var kind, file string
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		kind, file = c.ResumeKind, c.ResumeFile
		return okOutcome(), nil
	}}
	if res := Run(f.deps, claim); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s）；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if kind != "answer" || file == "" {
		t.Errorf("等回答的续做：ResumeKind = %q ResumeFile = %q", kind, file)
	}
	if ops := f.fc.Ops(); count(ops, "resume-artifacts") != 0 {
		t.Errorf("等回答的续做没有产物可取：%v", ops)
	}
}

func TestTaskWithoutResumeGetsNoResumeEnv(t *testing.T) {
	f := newFixture(t)
	var seen *executor.Context
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		seen = c
		return okOutcome(), nil
	}}
	if res := Run(f.deps, f.treeTask("t-plain", "delegate")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s）；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if seen.ResumeFile != "" || seen.ResumeKind != "" {
		t.Errorf("不是续做的任务不该带续做的环境变量：%q %q", seen.ResumeFile, seen.ResumeKind)
	}
	if _, err := os.Stat(filepath.Join(seen.Dir.Host, resumeDirName)); !os.IsNotExist(err) {
		t.Errorf("不是续做的任务不该有 %s 目录：err = %v", resumeDirName, err)
	}
	if count(f.fc.Ops(), "resume-artifacts") != 0 {
		t.Error("不是续做的任务不该去取产物")
	}
}

func TestResumeArtifactFailuresRetryThenReportInfra(t *testing.T) {
	good := []byte("payload of the child")
	cases := []struct {
		name   string
		set    func(f *fixture)
		inLogs string
	}{
		{"应答头的摘要不符", func(f *fixture) { f.fc.SetArtifact("t-retry", "child-a", good, strings.Repeat("ab", 32), 0) }, "摘要不符"},
		{"控制面存储故障", func(f *fixture) { f.fc.SetArtifact("t-retry", "child-a", good, "", 503) }, ""},
		{"子任务没有产物", func(f *fixture) { f.fc.SetArtifact("t-retry", "child-a", good, "", 404) }, ""},
		{"产物取不到", func(f *fixture) {}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.ResumeRetryWait = time.Millisecond // 重试之间的等待缩到最短：这一组只看次数与结论
			c.set(f)
			raw := `{"kind":"children","children":[{"task_id":"child-a","delegation_id":"del-1","state":"completed",
			  "artifact":{"ref":"artifact://child-a","sha256":"` + protocol.Sha256Hex(good) + `","bytes":` + jsonInt(len(good)) + `}}]}`
			claim := f.treeTask("t-retry")
			claim.Resume = resumeFrom(t, raw)
			ran := false
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				ran = true
				return okOutcome(), nil
			}}
			res := Run(f.deps, claim)
			if res.Outcome != Failed || !res.IsInfra {
				t.Fatalf("Outcome = %s infra=%v（%s），want failed + 基础设施错误；日志：\n%s", res.Outcome, res.IsInfra, res.Err, f.logs.String())
			}
			if ran {
				t.Error("续做的准备没做成，不该带着残缺的进度去跑第一步")
			}
			ops := f.fc.Ops()
			if n := count(ops, "resume-artifacts"); n != resumeAttempts {
				t.Errorf("应首次一次加重试三次，共 %d 次；实际 %d 次：%v", resumeAttempts, n, ops)
			}
			st := f.fc.State("t-retry")
			if st.Failed == nil || !st.Failed.IsInfraError || !strings.Contains(st.Failed.Error, "取子任务") {
				t.Errorf("/fail 应带 is_infra_error: true 与原因：%+v", st.Failed)
			}
			if st.Result != nil {
				t.Errorf("不该上报结果：%+v", st.Result)
			}
			if last := lastReportOf(t, st); last["phase"] != "failed" {
				t.Errorf("失败前的最后一次进度应为 phase=failed：%v", last)
			}
			if c.inLogs != "" && !strings.Contains(f.logs.String(), c.inLogs) {
				t.Errorf("日志里应说明原因（%s）：\n%s", c.inLogs, f.logs.String())
			}
		})
	}
}

func TestResumeArtifactRecoversOnRetry(t *testing.T) {
	f := newFixture(t)
	f.deps.ResumeRetryWait = time.Millisecond
	good := []byte("payload of the child")
	f.fc.SetArtifact("t-recover", "child-a", good, "", 0)
	// 第一次、第二次存储故障，第三次成功：任务照常跑
	f.fc.Configure(func(s *fakecontrol.Server) { s.Once["resume-artifacts"] = 503 })
	raw := `{"kind":"children","children":[{"task_id":"child-a","state":"completed",
	  "artifact":{"ref":"artifact://child-a","sha256":"` + protocol.Sha256Hex(good) + `"}}]}`
	claim := f.treeTask("t-recover")
	claim.Resume = resumeFrom(t, raw)
	var got []byte
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		got, _ = os.ReadFile(filepath.Join(c.Dir.Host, ".ohpcd-resume", "children", "child-a", "artifact"))
		return okOutcome(), nil
	}}
	if res := Run(f.deps, claim); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s）；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if string(got) != string(good) {
		t.Errorf("重试成功后产物应已就位：%q", got)
	}
	if n := count(f.fc.Ops(), "resume-artifacts"); n != 2 {
		t.Errorf("第一次失败、第二次成功：应共 2 次，实际 %d", n)
	}
}

func TestResumeArtifactSizeMismatchFails(t *testing.T) {
	f := newFixture(t)
	f.deps.ResumeRetryWait = time.Millisecond
	good := []byte("payload of the child")
	f.fc.SetArtifact("t-bytes", "child-a", good, "", 0)
	// 认领应答里的字节数与实际不符：摘要对得上也不能要
	raw := `{"kind":"children","children":[{"task_id":"child-a","state":"completed",
	  "artifact":{"ref":"artifact://child-a","sha256":"` + protocol.Sha256Hex(good) + `","bytes":` + jsonInt(len(good)+1) + `}}]}`
	claim := f.treeTask("t-bytes")
	claim.Resume = resumeFrom(t, raw)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		return okOutcome(), nil
	}}
	if res := Run(f.deps, claim); res.Outcome != Failed || !res.IsInfra || !strings.Contains(res.Err, "长度不符") {
		t.Fatalf("Outcome = %s infra=%v（%s），want failed + 基础设施错误（长度不符）；日志：\n%s", res.Outcome, res.IsInfra, res.Err, f.logs.String())
	}
}

func TestMalformedResumeFailsAsInfraAndBadTreeMeansProtocol10(t *testing.T) {
	// resume 写坏了：不能按「没有」处理（续做的任务从头再跑会把子任务再委派一次），按基础设施错误上报
	f := newFixture(t)
	claim := f.treeTask("t-badresume")
	var res protocol.Resume
	if err := json.Unmarshal([]byte(`{"kind":"children","children":[{"task_id":42}]}`), &res); err != nil {
		t.Fatalf("写坏的 resume 不该让认领应答解码失败：%v", err)
	}
	if res.Problem() == nil {
		t.Fatal("写坏的 resume 应记下原因")
	}
	claim.Resume = &res
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		t.Error("resume 不合法时不该跑第一步")
		return okOutcome(), nil
	}}
	if got := Run(f.deps, claim); got.Outcome != Failed || !got.IsInfra {
		t.Fatalf("Outcome = %s infra=%v（%s），want failed + 基础设施错误；日志：\n%s", got.Outcome, got.IsInfra, got.Err, f.logs.String())
	}

	// tree / protocol 写坏了：按没有处理——不给步骤任务接口，作业照常跑（1.0 的行为）。
	// 租约从假控制面发（fencing 要对得上），再把写坏的 tree / protocol 塞回应答里，走真实认领的解码路
	f2 := newFixture(t)
	plain := &protocol.ClaimedTask{TaskID: "t-badtree", Mode: "inline", Priority: 5, Type: typeTree, Payload: payloadOf(map[string]any{"type": typeTree}),
		IsolationRequirement: isolation.Degraded}
	raw2, err := json.Marshal(f2.fc.HandOut(plain))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw2, &doc); err != nil {
		t.Fatal(err)
	}
	var tdoc map[string]json.RawMessage
	if err := json.Unmarshal(doc["task"], &tdoc); err != nil {
		t.Fatal(err)
	}
	tdoc["tree"] = json.RawMessage(`{"depth":"zero"}`)
	tdoc["protocol"] = json.RawMessage(`{"task_api":"delegate,ask"}`)
	doc["task"], _ = json.Marshal(tdoc)
	raw2, _ = json.Marshal(doc)
	var claim2 protocol.ClaimResponse
	if err := json.Unmarshal(raw2, &claim2); err != nil {
		t.Fatalf("新字段写坏了不该让认领失败：%v", err)
	}
	if claim2.Task.Tree == nil || claim2.Task.Tree.Problem() == nil || claim2.Task.Protocol == nil || claim2.Task.Protocol.Problem() == nil {
		t.Fatalf("写坏的字段应留出原因：tree=%+v protocol=%+v", claim2.Task.Tree, claim2.Task.Protocol)
	}
	var seen *executor.Context
	f2.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		seen = c
		return okOutcome(), nil
	}}
	if got := Run(f2.deps, &claim2); got.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", got.Outcome, got.Err, f2.logs.String())
	}
	if seen.TaskAPIURL != "" || seen.TaskAPIToken != "" {
		t.Errorf("task.protocol 写坏了不该给步骤任务接口：%q %q", seen.TaskAPIURL, seen.TaskAPIToken)
	}
}

/* ───────── 3.3 受限令牌与任务树请求 ───────── */

func TestRestrictedTaskAPIToken(t *testing.T) {
	f := newFixture(t)
	task := &protocol.ClaimedTask{
		TaskID: "t-restricted", Mode: "inline", Priority: 5, Type: typeTree, Payload: payloadOf(map[string]any{"type": typeTree}),
		IsolationRequirement: isolation.Degraded, CredentialsScope: []string{"npm-token"},
		Protocol: &protocol.TaskProtocol{MinVersion: "1.1", TaskAPI: []string{"delegate", "ask", "return"}},
	}
	// 经 execute 直接跑：替身在执行器里跑，测试手里同时有 run（拿得到完整令牌，用来对比）
	r, cleanup := newRun(f.deps, f.fc.HandOut(task))
	defer cleanup()
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		if c.TaskAPIURL == "" || c.TaskAPIToken == "" {
			t.Fatal("认领应答带 task.protocol.task_api：ci.job 的步骤应拿到回环任务接口的地址与令牌")
		}
		if !c.RestrictedToken {
			t.Error("给步骤的应是受限令牌")
		}
		if len(c.TaskAPIToken) != 64 || c.TaskAPIToken == r.api.Token {
			t.Errorf("受限令牌应是另一枚 64 位十六进制的随机值：%q", c.TaskAPIToken)
		}
		// ctx 与 report 可以用
		if code, _, m := apiCall(t, c, http.MethodGet, "/ctx", ""); code != 200 {
			t.Errorf("受限令牌应能调 ctx：%d %v", code, m)
		} else if data, _ := m["data"].(map[string]any); data["protocol"] != protocol.Version13 {
			t.Errorf("ctx 里的协议版本应为 %s：%v", protocol.Version13, data)
		}
		if code, _, m := apiCall(t, c, http.MethodPost, "/report", `{"progress":{"step":1,"state":"running"}}`); code != 200 {
			t.Errorf("受限令牌应能调 report：%d %v", code, m)
		}
		// task_api 里列出的种类可以用：委派成功，任务不交还
		body := `{"requirement":{"title":"给构建脚本补安装说明","body":"做什么","payload":{"steps":[{"run":"echo hello"}]},"task_type":"docs-web"}}`
		code, h, m := apiCall(t, c, http.MethodPost, "/delegate", body)
		data, _ := m["data"].(map[string]any)
		if code != 200 || m["ok"] != true || data["delegation_id"] != "del-1" || data["state"] != "open" || h.Get("X-Ohpcd-Relayed") != "" {
			t.Errorf("受限令牌应能委派：%d %v", code, m)
		}
		if executor.HandedBack(c) {
			t.Error("委派成功不交还工位：父任务继续执行")
		}
		// 换明文、取模型 key、申请审批（1.0 的那种）一律被拒——控制面那边一次都不该收到
		for _, kind := range []string{"secret", "llm-key", "approval"} {
			if code, _, m := apiCall(t, c, http.MethodPost, "/"+kind, `{"label":"npm-token"}`); code != http.StatusForbidden || errCode(m) != "forbidden" {
				t.Errorf("受限令牌调 %s 应 403 forbidden：%d %v", kind, code, m)
			}
		}
		return okOutcome(), nil
	}}
	if res := r.execute(); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	ops := f.fc.Ops()
	if st := f.fc.State("t-restricted"); st == nil || len(st.Delegations) != 1 {
		t.Errorf("控制面应收到一次委派：%+v", st)
	}
	if count(ops, "resolve") != 0 || count(ops, "llm-key") != 0 || count(ops, "approval") != 0 {
		t.Errorf("受限令牌换不到明文、取不到模型 key、申请不了审批：不应有这些调用，实际 %v", ops)
	}

	// 完整令牌照旧：能换明文；错的令牌、不带令牌都是 401
	api, err := startTaskAPI()
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	api.setHandler(r.handleAPI)
	api.allowRestricted(r.taskAPIKinds())
	call := func(tok, method, path, body string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(method, api.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s：%v", method, path, err)
		}
		defer resp.Body.Close()
		m := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	if code, m := call(api.Token, http.MethodPost, "/secret", `{"label":"npm-token"}`); code != 200 || m["ok"] != true {
		t.Errorf("完整令牌应能换明文：%d %v", code, m)
	}
	if code, _ := call(api.Token, http.MethodGet, "/ctx", ``); code != 200 {
		t.Errorf("完整令牌应能调 ctx：%d", code)
	}
	if code, _ := call("not-a-token", http.MethodGet, "/ctx", ``); code != 401 {
		t.Errorf("错的令牌应 401：%d", code)
	}
	if code, _ := call("", http.MethodGet, "/ctx", ``); code != 401 {
		t.Errorf("不带令牌应 401：%d", code)
	}
}

func TestNoTaskProtocolMeansNoTaskAPIForSteps(t *testing.T) {
	f := newFixture(t)
	task := &protocol.ClaimedTask{TaskID: "t-plain", Mode: "inline", Priority: 5, Type: typeTree, Payload: payloadOf(map[string]any{"type": typeTree}),
		IsolationRequirement: isolation.Degraded, CredentialsScope: []string{"npm-token"}}
	claim := f.fc.HandOut(task)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		if c.TaskAPIURL != "" || c.TaskAPIToken != "" || c.RestrictedToken {
			t.Errorf("没有 task.protocol 的任务不该给步骤回环任务接口：%q %q %v", c.TaskAPIURL, c.TaskAPIToken, c.RestrictedToken)
		}
		return okOutcome(), nil
	}}
	if res := Run(f.deps, claim); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s）；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}

	// task_api 只列了一项：没列的种类也不给用
	f2 := newFixture(t)
	f2.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		if code, _, m := apiCall(t, c, http.MethodPost, "/delegate", `{"requirement":{"title":"t","body":"b"}}`); code != 200 {
			t.Errorf("列出的种类应可用：%d %v", code, m)
		}
		if code, _, m := apiCall(t, c, http.MethodPost, "/ask", `{"question":{"title":"q"}}`); code != http.StatusForbidden {
			t.Errorf("没列出的种类应 403：%d %v", code, m)
		}
		return okOutcome(), nil
	}}
	if res := Run(f2.deps, f2.treeTask("t-only-delegate", "delegate")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s）；日志：\n%s", res.Outcome, res.Err, f2.logs.String())
	}
}

func TestTaskAPIKindsIgnoreNonTreeKinds(t *testing.T) {
	f := newFixture(t)
	for _, list := range [][]string{{"secret", "approval", "llm-key"}, {"delegate", "secret"}, {}, nil} {
		r, cleanup := newRun(f.deps, f.treeTask("t-kinds-"+strings.Join(list, "-"), list...))
		kinds := r.taskAPIKinds()
		for _, k := range kinds {
			if !protocol.IsTreeAPIKind(k) {
				t.Errorf("task_api = %v：放行了不是任务树请求的种类 %q", list, k)
			}
		}
		cleanup()
	}
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-10", nil)))
	defer cleanup()
	if kinds := r.taskAPIKinds(); kinds != nil {
		t.Errorf("没有 task.protocol 的任务不该有可调用的种类：%v", kinds)
	}
}

func TestExternalExecutorKeepsFullToken(t *testing.T) {
	f := newFixture(t)
	claim := f.treeTask("t-ext", "delegate")
	r, cleanup := newRun(f.deps, claim)
	defer cleanup()
	api, err := startTaskAPI()
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	api.allowRestricted(r.taskAPIKinds())
	r.api = api
	ext := executor.NewExternal("x.ext", "true", time.Second)
	c := r.contextFor(ext)
	if c.TaskAPIToken != api.Token || c.RestrictedToken || c.TaskAPIURL != api.URL {
		t.Errorf("外部执行器应拿到完整令牌：%q restricted=%v", c.TaskAPIToken, c.RestrictedToken)
	}
	if r.handed == nil {
		t.Error("执行器应拿到交还工位的通道")
	}
}

func TestDelegateRejectedIsRelayedAsIs(t *testing.T) {
	f := newFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) { s.DelegationReject = true })
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		code, h, m := apiCall(t, c, http.MethodPost, "/delegate", `{"requirement":{"title":"t","body":"b"}}`)
		if code != 422 || h.Get("X-Ohpcd-Relayed") != "control-plane" || m["ok"] != false {
			t.Fatalf("被拒绝的委派应按控制面的状态码原样带回：%d %v", code, m)
		}
		// error 对象原样带回：结构化的附加信息都在，Runner 不改写
		e, _ := m["error"].(map[string]any)
		if e["code"] != "delegation_rejected" || e["delegation_id"] != "del-rejected" || e["message"] != "委派被拒绝：已达到最大深度 4" {
			t.Errorf("error 对象不对：%v", e)
		}
		rules, _ := e["rule_check"].([]any)
		if len(rules) != 2 {
			t.Errorf("rule_check 应原样带回：%v", e["rule_check"])
		}
		if executor.HandedBack(c) {
			t.Error("委派被拒不交还工位：租约还在手里，作业可以据此分支")
		}
		// 被拒绝之后任务照常进行：还能上报进度、交回结果
		if err := c.Report(c.Ctx, map[string]any{"after": "reject"}); err != nil {
			t.Errorf("被拒绝之后应还能上报进度：%v", err)
		}
		return okOutcome(), nil
	}}
	if res := Run(f.deps, f.treeTask("t-rejected", "delegate")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
}

func TestTreeRequestsPassBodiesThrough(t *testing.T) {
	f := newFixture(t)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		// 请求体有以后才会有的字段、顺序也乱：原样转给控制面，一个字节都不改
		delegate := "{\n  \"future_field\": 1,  \"requirement\": {\"title\": \"t\", \"body\": \"b\", \"payload\": {\"steps\": []}, \"extra\": [1,2]}}\n"
		if code, _, m := apiCall(t, c, http.MethodPost, "/delegate", delegate); code != 200 {
			t.Fatalf("delegate：%d %v", code, m)
		}
		ask := `{"question":{"title":"用哪个版本号？","body":"上游已经发了 1.0.1","options":["1.0.0","1.0.1"],"deadline_at":null},"zzz":9}`
		if code, _, m := apiCall(t, c, http.MethodPost, "/ask", ask); code != 200 {
			t.Fatalf("ask：%d %v", code, m)
		} else if data, _ := m["data"].(map[string]any); data["state"] != "open" || data["task_status"] != "waiting_answer" || data["question_id"] != "q-1" {
			t.Errorf("ask 的应答应原样带回：%v", m)
		}
		// 提问成功即已交还：之后再发的任务树请求到不了控制面（回环接口直接回 409 handed_back）
		if code, _, m := apiCall(t, c, http.MethodPost, "/return", `{"intent":"wait_children"}`); code != http.StatusConflict || errCode(m) != "handed_back" {
			t.Errorf("交还之后再发 return 应 409 handed_back：%d %v", code, m)
		}
		return okOutcome(), nil
	}}
	res := Run(f.deps, f.treeTask("t-passthrough", "delegate", "ask", "return"))
	if res.Outcome != HandedBack {
		t.Fatalf("Outcome = %s（%s），want handed_back；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	st := f.fc.State("t-passthrough")
	if len(st.Delegations) != 1 || string(st.Delegations[0]) == "" {
		t.Fatalf("控制面应收到委派请求体：%q", st.Delegations)
	}
	var sent map[string]any
	if err := json.Unmarshal(st.Delegations[0], &sent); err != nil || sent["future_field"] != float64(1) {
		t.Errorf("委派的请求体应原样到达：%s", st.Delegations[0])
	}
	if len(st.Asks) != 1 {
		t.Fatalf("控制面应收到提问请求体：%q", st.Asks)
	}
	if err := json.Unmarshal(st.Asks[0], &sent); err != nil || sent["zzz"] != float64(9) {
		t.Errorf("提问的请求体应原样到达：%s", st.Asks[0])
	}
	if len(st.Returns) != 0 {
		t.Errorf("交还之后控制面不该再收到 return：%q", st.Returns)
	}
}

func TestInvalidTreeBodyIsRejectedBeforeControlPlane(t *testing.T) {
	f := newFixture(t)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		code, _, m := apiCall(t, c, http.MethodPost, "/delegate", `{not json`)
		if code != 400 || errCode(m) != "task_failed" {
			t.Errorf("请求体不合法应 400 task_failed：%d %v", code, m)
		}
		return okOutcome(), nil
	}}
	if res := Run(f.deps, f.treeTask("t-badbody", "delegate")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s）；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if st := f.fc.State("t-badbody"); st == nil || len(st.Delegations) != 0 {
		t.Error("请求体不合法不该转给控制面")
	}
}

/* ───────── 3.4 交还工位之后的收场 ───────── */

func TestAskHandsBackWorker(t *testing.T) {
	for _, state := range []string{"open", "auto_rejected"} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(func(s *fakecontrol.Server) {
				s.AskState = map[string]string{"open": "", "auto_rejected": "auto_rejected"}[state]
			})
			var afterwards int
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				code, _, m := apiCall(t, c, http.MethodPost, "/ask", `{"question":{"title":"用哪个版本号？","body":"上游已经发了 1.0.1","options":["1.0.0","1.0.1"]}}`)
				if code != 200 || m["ok"] != true {
					t.Fatalf("ask：%d %v", code, m)
				}
				if data, _ := m["data"].(map[string]any); data["state"] != state || data["task_status"] == "" {
					t.Errorf("ask 的应答应原样带回：%v", m)
				}
				// 从这一刻起租约不在工位手里：执行器拿到交还的通道；作业这一步可以收尾，但不能再回写
				if !executor.HandedBack(c) {
					t.Fatal("ask 返回后执行器应看到已交还")
				}
				if err := c.Report(c.Ctx, map[string]any{"after": "ask"}); err != nil {
					t.Errorf("交还之后上报进度应当无声无事（不发请求），不该报错：%v", err)
				}
				if _, err := c.Secret(c.Ctx, "npm-token"); !errors.Is(err, executor.ErrHandedBack) {
					t.Errorf("交还之后换明文应直接拒绝：%v", err)
				}
				afterwards++
				// 模拟「当前这一步跑完」：交还之后作业还会跑一小会儿，这期间心跳到不了控制面（已停）
				time.Sleep(120 * time.Millisecond)
				return &executor.Outcome{Result: map[string]any{"ignored": true}}, nil
			}}
			res := Run(f.deps, f.treeTask("t-ask", "ask", "return"))
			assertHandedBack(t, f, res, "t-ask", "ask:"+state)
			if afterwards != 1 {
				t.Errorf("当前这一步应跑完：%d", afterwards)
			}
			// 交还之后控制面不再认这个工位对这个任务的租约
			if hb := f.fc.State("t-ask"); !hb.LeaseReleased {
				t.Error("假控制面应已收走租约")
			}
		})
	}
}

func TestReturnHandsBackWorker(t *testing.T) {
	f := newFixture(t)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		code, _, m := apiCall(t, c, http.MethodPost, "/return", `{"intent":"wait_children","summary":{"note":"已委派两件事"},"notes":"续做时先看两个子任务的结果"}`)
		data, _ := m["data"].(map[string]any)
		if code != 200 || data["task_status"] != "waiting_children" || data["open_children"] != float64(2) {
			t.Fatalf("return：%d %v", code, m)
		}
		if !executor.HandedBack(c) {
			t.Fatal("return 成功后执行器应看到已交还")
		}
		return okOutcome(), nil
	}}
	res := Run(f.deps, f.treeTask("t-return", "return"))
	assertHandedBack(t, f, res, "t-return", "return:waiting_children")
	if st := f.fc.State("t-return"); len(st.Returns) != 1 || string(st.Returns[0]) == "" {
		t.Errorf("控制面应收到交还的请求体：%q", st.Returns)
	}
}

func TestReturnRejectedKeepsLeaseAndJobContinues(t *testing.T) {
	// 任务没有未结束的委派：控制面回 409 no_open_delegation。这是一次普通的拒绝，租约仍在工位手里
	f := newFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) { s.ReturnReject = true })
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		code, h, m := apiCall(t, c, http.MethodPost, "/return", `{"intent":"wait_children"}`)
		if code != 409 || errCode(m) != "no_open_delegation" || h.Get("X-Ohpcd-Relayed") != "control-plane" {
			t.Fatalf("被拒绝的交还应按控制面的状态码原样带回：%d %v", code, m)
		}
		if executor.HandedBack(c) {
			t.Fatal("交还被拒：租约还在手里，不该标记为已交还")
		}
		// 这种任务应当走 1.0 的 /result
		if err := c.Report(c.Ctx, map[string]any{"after": "reject"}); err != nil {
			t.Errorf("被拒绝之后应还能上报进度：%v", err)
		}
		return okOutcome(), nil
	}}
	res := Run(f.deps, f.treeTask("t-return-rejected", "return"))
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if st := f.fc.State("t-return-rejected"); st.Result == nil || st.LeaseReleased {
		t.Errorf("应照常经 /result 交回：%+v", st)
	}
}

func TestRequestApprovalNotRequiredContinues(t *testing.T) {
	f := newFixture(t)
	continued := false
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		if c.RequestApproval == nil {
			t.Fatal("执行器应拿到申请审批的通道")
		}
		reply, err := c.RequestApproval(c.Ctx, protocol.RequestApprovalBody{Action: protocol.RequestApprovalAction{
			Category: "publish_external", Action: "npm publish", Target: "registry/ohpcd", Reason: "发布适配包",
		}})
		if err != nil || reply == nil || reply.State != protocol.TreeStateNotRequired {
			t.Fatalf("不需要批准时应返回 nil 与应答：%+v %v", reply, err)
		}
		if executor.HandedBack(c) {
			t.Fatal("not_required 不交还工位")
		}
		continued = true
		return okOutcome(), nil
	}}
	if res := Run(f.deps, f.treeTask("t-notrequired", "delegate")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if !continued {
		t.Error("not_required 时作业应继续")
	}
	st := f.fc.State("t-notrequired")
	if len(st.Approvals11) != 1 || st.Approvals11[0].Action.Category != "publish_external" || st.Approvals11[0].Action.Action != "npm publish" {
		t.Errorf("控制面应收到申请审批的请求体：%+v", st.Approvals11)
	}
	if st.Result == nil {
		t.Error("作业应照常交回结果")
	}
}

func TestRequestApprovalOpenHandsBackWorker(t *testing.T) {
	for _, state := range []string{"open", "auto_rejected"} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(func(s *fakecontrol.Server) { s.Approval11State = state })
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				reply, err := c.RequestApproval(c.Ctx, protocol.RequestApprovalBody{Action: protocol.RequestApprovalAction{Category: "other", Action: "做一件事"}})
				if !errors.Is(err, executor.ErrHandedBack) || reply == nil || reply.State != state {
					t.Fatalf("需要人批准 / 被自动拒绝时应返回 ErrHandedBack 与应答：%+v %v", reply, err)
				}
				if !executor.HandedBack(c) {
					t.Fatal("执行器应看到已交还")
				}
				return okOutcome(), nil
			}}
			res := Run(f.deps, f.treeTask("t-approval11"))
			assertHandedBack(t, f, res, "t-approval11", "request-approval:"+state)
		})
	}
}

/* ───────── 3.5 申请审批：作业经回环任务接口调用 ───────── */

// rawBodies 挑出控制面收到的 op 请求的请求体原文（按到达顺序）。
func rawBodies(f *fixture, op string) []string {
	var out []string
	for _, c := range f.fc.Calls() {
		if c.Op == op {
			out = append(out, string(c.Body))
		}
	}
	return out
}

const approvalBody = "{\n  \"action\": {\"reason\": \"发布适配包\", \"category\": \"publish_external\", \"action\": \"npm publish\"," +
	" \"target\": \"registry/ohpcd\", \"deadline_at\": null, \"future\": [1, 2]},\n  \"zzz\": 9}\n"

func TestRequestApprovalDeniedWhenTaskAPIDoesNotListIt(t *testing.T) {
	// task_api 只列了另外三项：受限令牌调不到 request-approval。与 secret / approval / llm-key 一样是回环接口自己的
	// 403 forbidden（不是控制面的拒绝），控制面一次都不该收到
	f := newFixture(t)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		code, h, m := apiCall(t, c, http.MethodPost, "/request-approval", `{"action":{"category":"publish_external","action":"npm publish"}}`)
		if code != http.StatusForbidden || errCode(m) != "forbidden" || h.Get("X-Ohpcd-Relayed") != "" {
			t.Errorf("task_api 没有列出 request-approval 时应 403 forbidden：%d %v", code, m)
		}
		if executor.HandedBack(c) {
			t.Error("被回环接口拒绝不交还工位")
		}
		return okOutcome(), nil
	}}
	if res := Run(f.deps, f.treeTask("t-ra-denied", "delegate", "ask", "return")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if ops := f.fc.Ops(); count(ops, "request-approval") != 0 {
		t.Errorf("没列出 request-approval：控制面不该收到申请，实际调用 %v", ops)
	}
}

func TestRequestApprovalLoopbackNotRequiredContinues(t *testing.T) {
	f := newFixture(t)
	continued := false
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		// 请求体带着以后才会有的字段、顺序也乱：原样转给控制面，一个字节都不改
		code, h, m := apiCall(t, c, http.MethodPost, "/request-approval", approvalBody)
		data, _ := m["data"].(map[string]any)
		if code != 200 || m["ok"] != true || h.Get("X-Ohpcd-Relayed") != "" {
			t.Fatalf("request-approval：%d %v", code, m)
		}
		// 应答原样带回；三种 state 里这是 not_required：不需要批准，作业继续
		if data["state"] != protocol.TreeStateNotRequired || data["task_status"] != "running" {
			t.Errorf("应答的 data 应原样带回：%v", m)
		}
		if qid, has := data["question_id"]; !has || qid != nil {
			t.Errorf("not_required 时 question_id 为 null，字段照带：%v", data)
		}
		if executor.HandedBack(c) {
			t.Fatal("not_required 不交还工位")
		}
		if err := c.Report(c.Ctx, map[string]any{"after": "request-approval"}); err != nil {
			t.Errorf("not_required 之后应还能上报进度：%v", err)
		}
		continued = true
		return okOutcome(), nil
	}}
	if res := Run(f.deps, f.treeTask("t-ra-loop", "delegate", "request-approval")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if !continued {
		t.Error("not_required 时作业应继续")
	}
	if got := rawBodies(f, "request-approval"); len(got) != 1 || got[0] != approvalBody {
		t.Errorf("控制面应收到一次申请，请求体原样到达：%q", got)
	}
	if st := f.fc.State("t-ra-loop"); st.Result == nil || st.LeaseReleased {
		t.Errorf("not_required 之后作业照常经 /result 交回，租约没有交还：%+v", st.Result)
	}
}

func TestRequestApprovalLoopbackOpenHandsBackWorker(t *testing.T) {
	for _, state := range []string{"open", "auto_rejected"} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(func(s *fakecontrol.Server) { s.Approval11State = state })
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				code, _, m := apiCall(t, c, http.MethodPost, "/request-approval", `{"action":{"category":"other","action":"做一件事"}}`)
				data, _ := m["data"].(map[string]any)
				// 需要人批准 / 被自动拒绝也是 200：调用方要自己读 state
				if code != 200 || m["ok"] != true || data["state"] != state || data["task_status"] == "" || data["question_id"] != "qa-1" {
					t.Fatalf("request-approval：%d %v", code, m)
				}
				if !executor.HandedBack(c) {
					t.Fatal("应答为 " + state + "：执行器应看到已交还")
				}
				// 租约已经交还：之后再发的申请到不了控制面（回环接口直接回 409 handed_back）
				if code, _, m := apiCall(t, c, http.MethodPost, "/request-approval", `{"action":{"category":"other","action":"再来一次"}}`); code != http.StatusConflict || errCode(m) != "handed_back" {
					t.Errorf("交还之后再发 request-approval 应 409 handed_back：%d %v", code, m)
				}
				return okOutcome(), nil
			}}
			res := Run(f.deps, f.treeTask("t-ra-loop-open", "request-approval"))
			assertHandedBack(t, f, res, "t-ra-loop-open", protocol.TreeAPIRequestApproval+":"+state)
			if got := rawBodies(f, "request-approval"); len(got) != 1 {
				t.Errorf("控制面应只收到一次申请：%q", got)
			}
			if st := f.fc.State("t-ra-loop-open"); !st.LeaseReleased {
				t.Error("假控制面应已收走租约")
			}
		})
	}
}

func TestRequestApprovalRejectedIsRelayedAsIs(t *testing.T) {
	// 控制面拒绝了这次申请（422 入参不合法、409 not_in_tree）：与另外三种任务树请求一样按控制面原样的状态码与
	// error 对象带回，租约仍在工位手里，作业可以据此分支、照常做完
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"入参不合法", http.StatusUnprocessableEntity, "invalid_argument"},
		{"任务不在任务树里", http.StatusConflict, "not_in_tree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(func(s *fakecontrol.Server) { s.Approval11Reject = tc.status })
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				code, h, m := apiCall(t, c, http.MethodPost, "/request-approval", `{"action":{"category":"other","action":"做一件事"}}`)
				if code != tc.status || errCode(m) != tc.code || h.Get("X-Ohpcd-Relayed") != "control-plane" || m["ok"] != false {
					t.Fatalf("被拒绝的申请应按控制面的状态码原样带回：%d %v", code, m)
				}
				if executor.HandedBack(c) {
					t.Fatal("申请被拒：租约还在手里，不该标记为已交还")
				}
				if err := c.Report(c.Ctx, map[string]any{"after": "reject"}); err != nil {
					t.Errorf("被拒绝之后应还能上报进度：%v", err)
				}
				return okOutcome(), nil
			}}
			res := Run(f.deps, f.treeTask("t-ra-rejected", "request-approval"))
			if res.Outcome != Reported {
				t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
			}
			if st := f.fc.State("t-ra-rejected"); st.Result == nil || st.LeaseReleased || len(st.Approvals11) != 1 {
				t.Errorf("应照常经 /result 交回，租约没有交还：%+v", st)
			}
		})
	}
}

/* ───────── 3.17 / 3.18：不认识或缺失的 state 一律按已交还处理 ───────── */

// TestHandBackReason 钉住判断本身。回环任务接口与执行器接口共用这一份：ask 成功即交还，request-approval 只有
// not_required 不交还，return 成功即交还，delegate 不交还。不认识、缺失、解不出来的 state 都算「已交还」——
// 需要人回答或批准的这一关，宁可停下也不放行。
func TestHandBackReason(t *testing.T) {
	const unknown = ":" + treeStateUnknown
	for _, tc := range []struct {
		name string
		kind string
		data string
		want string
	}{
		// ask：只要成功（200）就已交还
		{"ask open", protocol.TreeAPIAsk, `{"question_id":"q-1","state":"open","task_status":"waiting_answer"}`, "ask:open"},
		{"ask auto_rejected", protocol.TreeAPIAsk, `{"state":"auto_rejected","task_status":"dead_letter"}`, "ask:auto_rejected"},
		{"ask 不认识的 state", protocol.TreeAPIAsk, `{"state":"paused","task_status":"waiting_answer"}`, "ask" + unknown},
		{"ask 拼错的 state", protocol.TreeAPIAsk, `{"state":"Open"}`, "ask" + unknown},
		{"ask 没有 state", protocol.TreeAPIAsk, `{"question_id":"q-1","task_status":"waiting_answer"}`, "ask" + unknown},
		{"ask state 为 null", protocol.TreeAPIAsk, `{"state":null}`, "ask" + unknown},
		{"ask state 是数字", protocol.TreeAPIAsk, `{"state":1}`, "ask" + unknown},
		{"ask 空对象", protocol.TreeAPIAsk, `{}`, "ask" + unknown},
		{"ask data 为 null", protocol.TreeAPIAsk, `null`, "ask" + unknown},
		{"ask data 不是 JSON 对象", protocol.TreeAPIAsk, `"ok"`, "ask" + unknown},
		{"ask data 是空的", protocol.TreeAPIAsk, ``, "ask" + unknown},
		{"ask data 不是 JSON", protocol.TreeAPIAsk, `{not json`, "ask" + unknown},
		// request-approval：只有 not_required 不交还
		{"approval not_required", protocol.TreeAPIRequestApproval, `{"question_id":null,"state":"not_required","task_status":"running"}`, ""},
		{"approval open", protocol.TreeAPIRequestApproval, `{"question_id":"qa-1","state":"open","task_status":"waiting_answer"}`, "request-approval:open"},
		{"approval auto_rejected", protocol.TreeAPIRequestApproval, `{"state":"auto_rejected","task_status":"dead_letter"}`, "request-approval:auto_rejected"},
		{"approval 不认识的 state", protocol.TreeAPIRequestApproval, `{"state":"approved","task_status":"waiting_answer"}`, "request-approval" + unknown},
		{"approval 拼错的 state", protocol.TreeAPIRequestApproval, `{"state":"NOT_REQUIRED"}`, "request-approval" + unknown},
		{"approval 没有 state", protocol.TreeAPIRequestApproval, `{"question_id":null,"task_status":"running"}`, "request-approval" + unknown},
		{"approval 空对象", protocol.TreeAPIRequestApproval, `{}`, "request-approval" + unknown},
		{"approval data 为 null", protocol.TreeAPIRequestApproval, `null`, "request-approval" + unknown},
		{"approval data 是空的", protocol.TreeAPIRequestApproval, ``, "request-approval" + unknown},
		// return：成功即交还（与改动之前一样）
		{"return", protocol.TreeAPIReturn, `{"task_status":"waiting_children","open_children":2}`, "return:waiting_children"},
		{"return 没有 task_status", protocol.TreeAPIReturn, `{}`, "return:waiting_children"},
		{"return 别的 task_status", protocol.TreeAPIReturn, `{"task_status":"something_else"}`, "return:something_else"},
		// delegate：不交还（与改动之前一样）
		{"delegate", protocol.TreeAPIDelegate, `{"delegation_id":"del-1","state":"open","child_task_id":"child-1"}`, ""},
		{"delegate 没有 state", protocol.TreeAPIDelegate, `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := handBackReason(tc.kind, json.RawMessage(tc.data)); got != tc.want {
				t.Errorf("handBackReason(%s, %s) = %q，want %q", tc.kind, tc.data, got, tc.want)
			}
		})
	}
}

// TestAskUnknownStateHandsBackWorker：ask 成功（200）就一定已经交还——应答的 state 是不认识的取值，或者应答里
// 没有 state，也一样按已交还处理。应答照常原样交给作业；当前这一步跑完后作业不再继续，结果不再回写。
func TestAskUnknownStateHandsBackWorker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(s *fakecontrol.Server)
		state  string // 应答里原样带回的 state（"" = 应答里没有这一项）
	}{
		{"不认识的 state", func(s *fakecontrol.Server) { s.AskState = "paused" }, "paused"},
		{"没有 state", func(s *fakecontrol.Server) { s.TreeNoState = true }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(tc.config)
			var afterwards int
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				code, _, m := apiCall(t, c, http.MethodPost, "/ask", `{"question":{"title":"用哪个版本号？","body":"上游已经发了 1.0.1"}}`)
				data, _ := m["data"].(map[string]any)
				if code != http.StatusOK || m["ok"] != true {
					t.Fatalf("ask：%d %v", code, m)
				}
				// 应答原样交给作业：不认识的取值还是原来的样子，缺的 state 也不会被补上
				state, _ := data["state"].(string)
				if _, has := data["state"]; state != tc.state || has != (tc.state != "") {
					t.Errorf("应答应原样带给作业，state = %q（有这一项 = %v）：%v", state, has, m)
				}
				if !executor.HandedBack(c) {
					t.Fatal("ask 成功之后执行器应看到已交还")
				}
				afterwards++
				return okOutcome(), nil
			}}
			res := Run(f.deps, f.treeTask("t-ask-unknown", "ask"))
			assertHandedBack(t, f, res, "t-ask-unknown", protocol.TreeAPIAsk+":"+treeStateUnknown)
			if afterwards != 1 {
				t.Errorf("当前这一步应跑完：%d", afterwards)
			}
			if got := rawBodies(f, "ask"); len(got) != 1 {
				t.Errorf("控制面应只收到一次提问：%q", got)
			}
			if !strings.Contains(f.logs.String(), "不认识或缺失的 state") {
				t.Errorf("应记一条日志说明是按已交还处理的：\n%s", f.logs.String())
			}
		})
	}
}

// TestRequestApprovalLoopbackUnknownStateHandsBackWorker：request-approval 的应答里 state 不认识、没有 state，
// 或者 data 根本不是 JSON 对象——回环任务接口都按已交还处理（与 open 相同）。应答照常以 200 原样交给作业。
func TestRequestApprovalLoopbackUnknownStateHandsBackWorker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(s *fakecontrol.Server)
		check  func(t *testing.T, m map[string]any)
	}{
		{"不认识的 state", func(s *fakecontrol.Server) { s.Approval11State = "approved" }, func(t *testing.T, m map[string]any) {
			data, _ := m["data"].(map[string]any)
			if data["state"] != "approved" {
				t.Errorf("不认识的取值应原样交给作业：%v", m)
			}
		}},
		{"没有 state", func(s *fakecontrol.Server) { s.TreeNoState = true }, func(t *testing.T, m map[string]any) {
			data, _ := m["data"].(map[string]any)
			if _, has := data["state"]; has {
				t.Errorf("应答里本没有 state，不该替它补上：%v", m)
			}
		}},
		{"data 不是 JSON 对象", func(s *fakecontrol.Server) { s.Approval11Raw = json.RawMessage(`"ok"`) }, func(t *testing.T, m map[string]any) {
			if m["data"] != "ok" {
				t.Errorf("应答的 data 应原样交给作业：%v", m)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(tc.config)
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				code, h, m := apiCall(t, c, http.MethodPost, "/request-approval", `{"action":{"category":"other","action":"做一件事"}}`)
				if code != http.StatusOK || m["ok"] != true || h.Get("X-Ohpcd-Relayed") != "" {
					t.Fatalf("request-approval：%d %v", code, m)
				}
				tc.check(t, m)
				if !executor.HandedBack(c) {
					t.Fatal("state 不认识或缺失：执行器应看到已交还")
				}
				// 租约按已交还处理：之后再发的申请到不了控制面（回环接口直接回 409 handed_back）
				if code, _, m := apiCall(t, c, http.MethodPost, "/request-approval", `{"action":{"category":"other","action":"再来一次"}}`); code != http.StatusConflict || errCode(m) != "handed_back" {
					t.Errorf("之后再发 request-approval 应 409 handed_back：%d %v", code, m)
				}
				return okOutcome(), nil
			}}
			res := Run(f.deps, f.treeTask("t-ra-loop-unknown", "request-approval"))
			assertHandedBack(t, f, res, "t-ra-loop-unknown", protocol.TreeAPIRequestApproval+":"+treeStateUnknown)
			if got := rawBodies(f, "request-approval"); len(got) != 1 {
				t.Errorf("控制面应只收到一次申请：%q", got)
			}
		})
	}
}

// TestRequestApprovalUnknownStateHandsBackWorker：执行器接口那条路（executor.Context.RequestApproval）与回环任务接口
// 是同一份判定——应答的 state 不认识、没有 state，或者应答的 data 解不出来，都返回 ErrHandedBack，作业停下。
func TestRequestApprovalUnknownStateHandsBackWorker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(s *fakecontrol.Server)
		state  string // 交给执行器的应答里的 state（"" = 应答里没有）
	}{
		{"不认识的 state", func(s *fakecontrol.Server) { s.Approval11State = "approved" }, "approved"},
		{"没有 state", func(s *fakecontrol.Server) { s.TreeNoState = true }, ""},
		{"data 不是 JSON 对象", func(s *fakecontrol.Server) { s.Approval11Raw = json.RawMessage(`"ok"`) }, ""},
		{"data 为 null", func(s *fakecontrol.Server) { s.Approval11Raw = json.RawMessage(`null`) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(tc.config)
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				reply, err := c.RequestApproval(c.Ctx, protocol.RequestApprovalBody{Action: protocol.RequestApprovalAction{Category: "other", Action: "做一件事"}})
				if !errors.Is(err, executor.ErrHandedBack) || reply == nil || reply.State != tc.state {
					t.Fatalf("state 不认识或缺失时应返回 ErrHandedBack 与应答：%+v %v", reply, err)
				}
				if !executor.HandedBack(c) {
					t.Fatal("执行器应看到已交还")
				}
				return okOutcome(), nil
			}}
			res := Run(f.deps, f.treeTask("t-approval11-unknown"))
			assertHandedBack(t, f, res, "t-approval11-unknown", protocol.TreeAPIRequestApproval+":"+treeStateUnknown)
			if got := rawBodies(f, "request-approval"); len(got) != 1 {
				t.Errorf("控制面应只收到一次申请：%q", got)
			}
		})
	}
}

func TestHeartbeatStatusHandsBackWorker(t *testing.T) {
	for _, status := range []string{"waiting_children", "waiting_answer", "ready_to_resume"} {
		t.Run(status, func(t *testing.T) {
			f := newFixture(t)
			started := make(chan struct{})
			var ctxErrAtHandOff error
			f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
				close(started)
				// 作业跑到一半，心跳带回「这个任务已经不占着工位了」：执行器应被告知，任务上下文不被取消
				select {
				case <-c.HandedBack:
					ctxErrAtHandOff = c.Ctx.Err()
					return okOutcome(), nil
				case <-time.After(5 * time.Second):
					return nil, errors.New("等不到交还")
				}
			}}
			resc := make(chan *Result, 1)
			go func() { resc <- Run(f.deps, f.treeTask("t-hb")) }()
			<-started
			f.fc.SetTaskStatus(status)
			res := <-resc
			assertHandedBack(t, f, res, "t-hb", "heartbeat:"+status)
			if ctxErrAtHandOff != nil {
				t.Errorf("按已交还收场不是租约丢失：不该取消任务上下文（%v）", ctxErrAtHandOff)
			}
		})
	}
}

func TestWaitingHumanIsNotHandedBack(t *testing.T) {
	// 任务停在 waiting_human（1.0 的审批等待）：工位仍被占着，不能当成已交还
	f := newFixture(t)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		time.Sleep(200 * time.Millisecond) // 足够几拍心跳
		if executor.HandedBack(c) {
			t.Error("waiting_human 不该被当成已交还")
		}
		return okOutcome(), nil
	}}
	if res := Run(f.deps, f.treeTask("t-human")); res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
}

func TestHandedBackHeartbeatConflictIsNormal(t *testing.T) {
	// 交还之后：心跳不再发；别的调用吃到 409 也不按租约丢失处理
	f := newFixture(t)
	r, cleanup := newRun(f.deps, f.treeTask("t-conflict"))
	defer cleanup()
	r.handBack("test")
	r.heartbeatOnce() // 已交还：直接返回，不发请求
	if ops := f.fc.Ops(); len(ops) != 0 {
		t.Errorf("交还之后不该再发心跳：%v", ops)
	}
	if err := r.guard(&protocol.ProtocolError{Status: 409, Code: "fencing_conflict"}); !errors.Is(err, errHandedBack) || r.leaseLost.Load() {
		t.Errorf("交还之后的 409 不算租约丢失：err=%v leaseLost=%v", err, r.leaseLost.Load())
	}
	if err := r.report(map[string]any{"x": 1}); err != nil || len(f.fc.Ops()) != 0 {
		t.Errorf("交还之后不该再回写：err=%v ops=%v", err, f.fc.Ops())
	}
	if err := r.askApproval(protocol.AskApprovalBody{Action: "x"}); !errors.Is(err, errHandedBack) {
		t.Errorf("交还之后不该再申请审批：%v", err)
	}
	if _, err := r.llmKey(); !errors.Is(err, errHandedBack) {
		t.Errorf("交还之后不该再取模型 key：%v", err)
	}
	select {
	case <-r.handed:
	default:
		t.Error("交给执行器的通道应已关上")
	}
}

func TestConflictDuringTreeRequestIsJudgedByItsReply(t *testing.T) {
	// 向人提问的请求在途时，别的调用吃到 409：这时不能急着按租约丢失处理，等这次请求的应答来定
	asker := func(c *executor.Context) (*executor.Outcome, error) {
		code, _, _ := apiCall(t, c, http.MethodPost, "/ask", `{"question":{"title":"q"}}`)
		if code != 200 {
			return okOutcome(), nil // 提问被拒：租约还在手里，作业照常做完
		}
		return okOutcome(), nil
	}
	t.Run("应答是交还：不算租约丢失", func(t *testing.T) {
		f := newFixture(t)
		r, cleanup := newRun(f.deps, f.treeTask("t-race", "ask"))
		defer cleanup()
		f.deps.Executors[typeTree] = &probe{typ: typeTree, run: asker}
		gate := make(chan struct{})
		f.fc.Configure(func(s *fakecontrol.Server) { s.TreeGate = gate })
		resc := make(chan *Result, 1)
		go func() { resc <- r.execute() }()
		waitFor(t, "提问请求在途", func() bool { return r.handPending.Load() == 1 })
		// 停掉周期心跳：接下来那个 409 只能来自下面这一拍，测的才是「请求在途时吃到 409」
		r.stopHeartbeats()
		f.fc.Configure(func(s *fakecontrol.Server) { s.Once["heartbeat"] = 409 })
		r.heartbeatOnce()
		if r.leaseLost.Load() || r.abort.Err() != nil || !r.conflictPending.Load() {
			t.Fatalf("请求在途时的 409 不该按租约丢失处理，只记下待定：leaseLost=%v ctx=%v pending=%v", r.leaseLost.Load(), r.abort.Err(), r.conflictPending.Load())
		}
		f.fc.Configure(func(s *fakecontrol.Server) { s.TreeGate = nil })
		close(gate)
		res := <-resc
		if res.Outcome != HandedBack || r.leaseLost.Load() {
			t.Fatalf("应按已交还收场：%+v leaseLost=%v；日志：\n%s", res, r.leaseLost.Load(), f.logs.String())
		}
	})
	t.Run("应答是拒绝：那个 409 是真的租约丢失", func(t *testing.T) {
		f := newFixture(t)
		r, cleanup := newRun(f.deps, f.treeTask("t-race2", "ask"))
		defer cleanup()
		f.deps.Executors[typeTree] = &probe{typ: typeTree, run: asker}
		gate := make(chan struct{})
		f.fc.Configure(func(s *fakecontrol.Server) { s.TreeGate = gate; s.Once["ask"] = 422 })
		resc := make(chan *Result, 1)
		go func() { resc <- r.execute() }()
		waitFor(t, "提问请求在途", func() bool { return r.handPending.Load() == 1 })
		r.stopHeartbeats()
		f.fc.Configure(func(s *fakecontrol.Server) { s.Once["heartbeat"] = 409 })
		r.heartbeatOnce()
		if r.leaseLost.Load() || !r.conflictPending.Load() {
			t.Fatalf("应答还没回来：不该急着下结论（leaseLost=%v pending=%v）", r.leaseLost.Load(), r.conflictPending.Load())
		}
		f.fc.Configure(func(s *fakecontrol.Server) { s.TreeGate = nil })
		close(gate)
		res := <-resc
		if res.Outcome != LeaseLost || !r.leaseLost.Load() {
			t.Fatalf("请求被拒、途中又有 409：应按租约丢失收场：%+v leaseLost=%v；日志：\n%s", res, r.leaseLost.Load(), f.logs.String())
		}
		if ops := f.fc.Ops(); count(ops, "fail") != 0 || count(ops, "result") != 0 {
			t.Errorf("租约丢失后不该回写：%v", ops)
		}
	})
}

func TestHandBackGraceForcesLingeringStep(t *testing.T) {
	// 交还之后当前这一步迟迟不结束：过了宽限期强制停止，结论仍是已交还（不发 /result、/fail）
	f := newFixture(t)
	f.deps.HandBackGrace = 80 * time.Millisecond
	r, cleanup := newRun(f.deps, f.treeTask("t-grace", "ask"))
	defer cleanup()
	var sawAbort error
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		code, _, m := apiCall(t, c, http.MethodPost, "/ask", `{"question":{"title":"q"}}`)
		if code != 200 {
			return nil, fmt.Errorf("ask：%d %v", code, m)
		}
		<-c.Ctx.Done() // 模拟收不住的步骤：直到被强制停止
		sawAbort = c.Ctx.Err()
		return nil, c.Ctx.Err()
	}}
	res := r.execute()
	if res.Outcome != HandedBack {
		t.Fatalf("Outcome = %s（%s），want handed_back；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if sawAbort == nil {
		t.Error("宽限期到了应强制停止当前这一步")
	}
	ops := f.fc.Ops()
	if count(ops, "result") != 0 || count(ops, "fail") != 0 {
		t.Errorf("强制停止之后也不该回写：%v", ops)
	}
	if strings.Contains(f.logs.String(), "租约丢失") {
		t.Errorf("强制停止一个已交还的任务不是租约丢失：\n%s", f.logs.String())
	}
}

func TestHandBackWaitsForStepToFinish(t *testing.T) {
	// 交还之后当前这一步在宽限期内自己结束：不强制停止，任务上下文没有被取消
	f := newFixture(t)
	f.deps.HandBackGrace = 5 * time.Second
	var ctxErr error
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		code, _, m := apiCall(t, c, http.MethodPost, "/ask", `{"question":{"title":"q"}}`)
		if code != 200 {
			return nil, fmt.Errorf("ask：%d %v", code, m)
		}
		time.Sleep(150 * time.Millisecond) // 比几拍心跳长：交还之后心跳已停，不会有 409
		ctxErr = c.Ctx.Err()
		return okOutcome(), nil
	}}
	res := Run(f.deps, f.treeTask("t-linger", "ask"))
	assertHandedBack(t, f, res, "t-linger", "ask:open")
	if ctxErr != nil {
		t.Errorf("宽限期内自己结束的步骤不该被取消：%v", ctxErr)
	}
	if n := count(f.fc.Ops(), "heartbeat"); n == 0 {
		t.Error("交还之前应有心跳")
	}
}

/* ───────── /result 应答里的 waiting_children ───────── */

func TestExecutorReturningNothingIsInfra(t *testing.T) {
	// 执行器既不报错也不交回结果：按基础设施错误上报，工位进程不能被带崩
	f := newFixture(t)
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) { return nil, nil }}
	res := Run(f.deps, f.treeTask("t-nothing"))
	if res.Outcome != Failed || !res.IsInfra || !strings.Contains(res.Err, "执行器没有交回结果") {
		t.Fatalf("结论 = %+v，want failed + 基础设施错误；日志：\n%s", res, f.logs.String())
	}
	if st := f.fc.State("t-nothing"); st.Failed == nil || !st.Failed.IsInfraError {
		t.Errorf("/fail 应带 is_infra_error: true：%+v", st.Failed)
	}
}

func TestResultWaitingChildrenIsNormal(t *testing.T) {
	f := newFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) { s.ResultStatus = "waiting_children" })
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		return okOutcome(), nil
	}}
	res := Run(f.deps, f.treeTask("t-waitchildren"))
	if res.Outcome != Reported || !res.WaitingChildren {
		t.Fatalf("结论 = %+v，want Reported + WaitingChildren；日志：\n%s", res, f.logs.String())
	}
	if st := f.fc.State("t-waitchildren"); st.Result == nil {
		t.Error("结果应已交回控制面")
	}
	logs := f.logs.String()
	if !strings.Contains(logs, "等子任务结束后续做") {
		t.Errorf("日志应说明任务转去等子任务：\n%s", logs)
	}
	if strings.Contains(logs, "租约丢失") || strings.Contains(logs, "结果上报失败") {
		t.Errorf("waiting_children 是正常情况，不该按错误或租约丢失记：\n%s", logs)
	}
}

func TestChildDirName(t *testing.T) {
	cases := map[string]string{
		"child-a": "child-a", "a/b": "a_b", "..": "unknown", ".": "unknown", "": "unknown",
		"t/../x": "t_.._x", "编号-1": "__-1", strings.Repeat("a", 200): strings.Repeat("a", 80),
	}
	for in, want := range cases {
		if got := childDirName(in); got != want {
			t.Errorf("childDirName(%q) = %q，want %q", in, got, want)
		}
	}
	if _, err := filepath.Rel(".", childDirName("../escape")); strings.HasPrefix(childDirName("../escape"), "..") || err != nil {
		t.Errorf("目录名不能逃出任务目录：%q", childDirName("../escape"))
	}
}
