// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

// 需要 /bin/sh 的端到端用例（类 Unix 平台才跑）：ci.job 的步骤真的起进程，拿着环境变量里的回环任务接口
// 向人提问 / 申请审批 / 读续做的文件。步骤进程就是本测试程序自己（TestHelperTaskStep），用例不依赖 curl / python。

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// TestHelperTaskStep 不是测试：ci.job 的步骤以「本测试程序 -- <模式>」的形式启动它（见 stepHelper）。
// 它从环境变量里拿回环任务接口的地址与令牌，按参数做事；一切符合预期时退出码为 0，否则非 0。
// 「--」后面有参数才是替身进程；测试框架自己运行它时没有参数，跳过。
// （模式不能经 job.env 传：job.env 的键不许用 OHPCD_ 前缀，那是 Runner 留给自己的。）
func TestHelperTaskStep(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 {
		t.Skip("只作为 ci.job 步骤的替身进程运行")
	}
	api, tok := os.Getenv("OHPCD_TASK_API"), os.Getenv("OHPCD_TASK_TOKEN")
	call := func(method, path, body string) (int, map[string]any) {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, api+path, rd)
		if err != nil {
			return -1, nil
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			fmt.Fprintln(os.Stderr, "helper: 调不到回环任务接口：", err)
			return -1, nil
		}
		defer resp.Body.Close()
		m := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	fail := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "helper: "+format+"\n", a...)
		os.Exit(1)
	}
	switch args[0] {
	case "ask":
		// 向人提问：成功即已交还。之后换明文必须被拒（步骤拿到的是受限令牌）
		code, m := call(http.MethodPost, "/ask", `{"question":{"title":"用哪个版本号？","body":"上游已经发了 1.0.1","options":["1.0.0","1.0.1"]}}`)
		data, _ := m["data"].(map[string]any)
		if code != 200 || m["ok"] != true || data["state"] != "open" || data["task_status"] != "waiting_answer" {
			fail("ask：%d %v", code, m)
		}
		if code, m = call(http.MethodPost, "/secret", `{"label":"npm-token"}`); code != http.StatusForbidden {
			fail("步骤的令牌不该换得到明文：%d %v", code, m)
		}
	case "approval-not-required", "approval-open", "approval-auto-rejected", "approval-denied":
		// 申请审批：三种应答都是 200，脚本要自己读 data 里的 state（not_required 继续，open / auto_rejected 立即结束）。
		// approval-denied：task_api 没有列出这个种类，拿到的是回环接口自己的 403
		want := map[string]string{"approval-not-required": "not_required", "approval-open": "open", "approval-auto-rejected": "auto_rejected"}[args[0]]
		code, m := call(http.MethodPost, "/request-approval", `{"action":{"category":"publish_external","action":"npm publish","target":"registry/ohpcd","reason":"发布适配包"}}`)
		data, _ := m["data"].(map[string]any)
		if args[0] == "approval-denied" {
			e, _ := m["error"].(map[string]any)
			if code != http.StatusForbidden || e["code"] != "forbidden" {
				fail("request-approval 没有列出时应 403 forbidden：%d %v", code, m)
			}
		} else if code != 200 || m["ok"] != true || data["state"] != want {
			fail("request-approval：%d %v", code, m)
		}
		if code, m = call(http.MethodPost, "/secret", `{"label":"npm-token"}`); code != http.StatusForbidden {
			fail("步骤的令牌不该换得到明文：%d %v", code, m)
		}
	case "env-check":
		// 回环任务接口的地址与令牌要么都给、要么都不给；给了的话是受限令牌（换不了明文），且没有续做的环境变量
		if (api == "") != (tok == "") {
			fail("OHPCD_TASK_API 与 OHPCD_TASK_TOKEN 应同时给或同时不给：%q %q", api, tok)
		}
		if api != "" {
			if !strings.HasPrefix(api, "http://127.0.0.1:") {
				fail("回环任务接口应只监听本机回环地址：%s", api)
			}
			if code, m := call(http.MethodGet, "/ctx", ""); code != 200 {
				fail("ctx：%d %v", code, m)
			}
			if code, m := call(http.MethodPost, "/secret", `{"label":"npm-token"}`); code != http.StatusForbidden {
				fail("步骤的令牌不该换得到明文：%d %v", code, m)
			}
		}
		if os.Getenv("OHPCD_RESUME_FILE") != "" || os.Getenv("OHPCD_RESUME_KIND") != "" {
			fail("不是续做的任务不该带续做的环境变量")
		}
		if os.Getenv("OHPCD_TASK_ID") == "" || os.Getenv("OHPCD_TASK_TYPE") != config.CIJob {
			fail("任务标识的环境变量不对：%q %q", os.Getenv("OHPCD_TASK_ID"), os.Getenv("OHPCD_TASK_TYPE"))
		}
	case "resume-check":
		// 续做的准备：resume.json 与子任务的产物都在 OHPCD_RESUME_FILE 所在的目录下
		file, kind := os.Getenv("OHPCD_RESUME_FILE"), os.Getenv("OHPCD_RESUME_KIND")
		if file == "" || kind != "children" {
			fail("续做的环境变量不对：%q %q", file, kind)
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			fail("读不到 %s：%v", file, err)
		}
		var res protocol.Resume
		if err := json.Unmarshal(raw, &res); err != nil || res.Kind != "children" || len(res.Children) != 2 {
			fail("resume.json 的内容不对：%s", raw)
		}
		dir := file[:strings.LastIndexByte(file, '/')]
		art, err := os.ReadFile(dir + "/children/child-a/artifact")
		if err != nil || string(art) != "child artifact bytes\n" {
			fail("子任务的产物不对：%q %v", art, err)
		}
		if _, err := os.Stat(dir + "/children/child-b"); !os.IsNotExist(err) {
			fail("没有产物的子任务不该有目录：%v", err)
		}
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

// stepHelper 是让 ci.job 的某一步跑本测试程序替身进程的命令（模式经参数传，不走 job.env）。
func stepHelper(t *testing.T, args ...string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil || strings.Contains(exe, "'") {
		t.Skipf("拿不到可用的测试程序路径：%q %v", exe, err)
	}
	return "'" + exe + "' -test.run=^TestHelperTaskStep$ -- " + strings.Join(args, " ")
}

// shellTreeTask 造一个 ci.job 任务（协议 1.1，可带 task.protocol.task_api）并发出租约。
func shellTreeTask(f *fixture, id string, steps []any, taskAPI []string) *protocol.ClaimResponse {
	job := map[string]any{"steps": steps}
	payload := map[string]any{
		"type": config.CIJob, "job": job,
		// 这几个用例的作业不交产物；验收默认要求产物，这里明说不要
		"acceptance": map[string]any{"artifact": map[string]any{"required": false}},
	}
	task := &protocol.ClaimedTask{
		TaskID: id, Mode: "inline", Priority: 5, Type: config.CIJob, Payload: payloadOf(payload),
		IsolationRequirement: isolation.Degraded,
	}
	if taskAPI != nil {
		task.Protocol = &protocol.TaskProtocol{MinVersion: "1.1", TaskAPI: taskAPI}
	}
	return f.fc.HandOut(task)
}

// stepReports 挑出步骤进度（按到达控制面的顺序）：每一步是「名称:状态」。
func stepReports(st *fakecontrol.TaskState) []string {
	var out []string
	for _, rep := range st.Reports {
		name, hasName := rep["step_name"].(string)
		state, _ := rep["state"].(string)
		if hasName {
			out = append(out, name+":"+state)
		}
	}
	return out
}

func TestCIJobStepAskHandsBackWorker(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	askCmd := stepHelper(t, "ask")
	steps := []any{
		map[string]any{"name": "ask", "run": askCmd},
		map[string]any{"name": "after", "run": "echo should-not-run > after.txt"},
	}
	claim := shellTreeTask(f, "t-shell-ask", steps, []string{"ask", "return"})
	res := Run(f.deps, claim)
	assertHandedBack(t, f, res, "t-shell-ask", "ask:open")
	st := f.fc.State("t-shell-ask")
	if len(st.Asks) != 1 {
		t.Fatalf("控制面应收到一次提问：%q；日志：\n%s", st.Asks, f.logs.String())
	}
	// 控制面看得到「提问」这一步开始跑的进度；提问一经成功租约就已交还，这一步的收尾进度与后面那一步都不会再到达控制面
	if got := stepReports(st); len(got) != 1 || got[0] != "ask:running" {
		t.Errorf("应只看到「提问」这一步开始的进度：%v", got)
	}
}

func TestCIJobStepsGetTaskAPIOnlyWithTaskProtocol(t *testing.T) {
	skipNoShell(t)
	for _, tc := range []struct {
		name     string
		taskAPI  []string
		withTask bool
	}{
		{"认领应答带 task.protocol.task_api", []string{"delegate", "ask", "return"}, true},
		{"不带 task.protocol（1.0 的控制面）", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			check := stepHelper(t, "env-check")
			claim := shellTreeTask(f, "t-shell-env", []any{map[string]any{"name": "check", "run": check}}, tc.taskAPI)
			res := Run(f.deps, claim)
			st := f.fc.State("t-shell-env")
			if res.Outcome != Reported || st.Result == nil || st.Result.ResultSummary["success"] != true {
				t.Fatalf("替身进程的检查没有通过：Outcome = %s（%s）；控制面看到的失败：%+v；日志：\n%s", res.Outcome, res.Err, st.Failed, f.logs.String())
			}
			ops := f.fc.Ops()
			if n := count(ops, "resolve"); n != 0 {
				t.Errorf("步骤的令牌换不了明文，不该有换明文的调用，实际 %d 次", n)
			}
		})
	}
}

// treeAPIAll 是本版 task_api 的四项。
var treeAPIAll = []string{"delegate", "ask", "return", protocol.TreeAPIRequestApproval}

func TestCIJobStepRequestApprovalNotRequiredContinues(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	request := stepHelper(t, "approval-not-required")
	steps := []any{
		map[string]any{"name": "request", "run": request},
		map[string]any{"name": "after", "run": "echo should-run > after.txt"},
	}
	claim := shellTreeTask(f, "t-shell-ra-ok", steps, treeAPIAll)
	res := Run(f.deps, claim)
	st := f.fc.State("t-shell-ra-ok")
	if res.Outcome != Reported || st.Result == nil || st.Result.ResultSummary["success"] != true {
		t.Fatalf("替身进程的检查没有通过：Outcome = %s（%s）；控制面看到的失败：%+v；日志：\n%s", res.Outcome, res.Err, st.Failed, f.logs.String())
	}
	if len(st.Approvals11) != 1 {
		t.Errorf("控制面应收到一次申请审批：%+v", st.Approvals11)
	}
	// 不需要批准：作业继续——申请这一步与后面那一步都跑完，进度照常到达控制面
	if got, want := strings.Join(stepReports(st), ","), "request:running,request:done,after:running,after:done"; got != want {
		t.Errorf("步骤的进度应为 %s，实际 %s", want, got)
	}
}

func TestCIJobStepRequestApprovalOpenStopsLaterSteps(t *testing.T) {
	skipNoShell(t)
	for _, tc := range []struct{ state, mode string }{{"open", "approval-open"}, {"auto_rejected", "approval-auto-rejected"}} {
		t.Run(tc.state, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(func(s *fakecontrol.Server) { s.Approval11State = tc.state })
			request := stepHelper(t, tc.mode)
			steps := []any{
				map[string]any{"name": "request", "run": request},
				map[string]any{"name": "after", "run": "echo should-not-run > after.txt"},
			}
			res := Run(f.deps, shellTreeTask(f, "t-shell-ra-open", steps, treeAPIAll))
			assertHandedBack(t, f, res, "t-shell-ra-open", protocol.TreeAPIRequestApproval+":"+tc.state)
			st := f.fc.State("t-shell-ra-open")
			if len(st.Approvals11) != 1 {
				t.Errorf("控制面应收到一次申请审批：%+v", st.Approvals11)
			}
			// 需要人批准：应答照常交给步骤（200，state 为 open），但租约已经交还——这一步的收尾进度与后面那一步都不会到达控制面
			if got := stepReports(st); len(got) != 1 || got[0] != "request:running" {
				t.Errorf("应只看到「申请」这一步开始的进度：%v", got)
			}
		})
	}
}

func TestCIJobStepRequestApprovalDeniedWhenNotListed(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	check := stepHelper(t, "approval-denied")
	// task_api 只列了另外三项：步骤拿着受限令牌调 request-approval 得到 403，控制面收不到申请；作业本身照常做完
	claim := shellTreeTask(f, "t-shell-ra-denied", []any{map[string]any{"name": "check", "run": check}}, []string{"delegate", "ask", "return"})
	res := Run(f.deps, claim)
	st := f.fc.State("t-shell-ra-denied")
	if res.Outcome != Reported || st.Result == nil || st.Result.ResultSummary["success"] != true {
		t.Fatalf("替身进程的检查没有通过：Outcome = %s（%s）；控制面看到的失败：%+v；日志：\n%s", res.Outcome, res.Err, st.Failed, f.logs.String())
	}
	if ops := f.fc.Ops(); count(ops, "request-approval") != 0 {
		t.Errorf("没有列出 request-approval：控制面不该收到申请，实际调用 %v", ops)
	}
}

func TestCIJobStepSeesResumeFiles(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	content := []byte("child artifact bytes\n")
	f.fc.SetArtifact("t-shell-resume", "child-a", content, "", 0)
	raw := `{"kind":"children","children":[{"task_id":"child-a","delegation_id":"del-1","state":"completed",
	  "artifact":{"ref":"artifact://child-a","sha256":"` + protocol.Sha256Hex(content) + `","bytes":` + jsonInt(len(content)) + `}},
	  {"task_id":"child-b","delegation_id":"del-2","state":"failed","error":"构建失败"}]}`
	check := stepHelper(t, "resume-check")
	claim := shellTreeTask(f, "t-shell-resume", []any{map[string]any{"name": "resume", "run": check}}, nil)
	claim.Resume = resumeFrom(t, raw)
	res := Run(f.deps, claim)
	if st := f.fc.State("t-shell-resume"); res.Outcome != Reported || st.Result == nil || st.Result.ResultSummary["success"] != true {
		t.Fatalf("替身进程的检查没有通过：Outcome = %s（%s）；控制面看到的失败：%+v；日志：\n%s", res.Outcome, res.Err, st.Failed, f.logs.String())
	}
}
