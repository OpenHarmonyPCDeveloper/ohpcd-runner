// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// 作业日志（PROTOCOL §3.14）对着真 shell 跑的那部分：整个执行器跑完，日志的内容与顺序、两个流、虚拟步骤、
// 上限截断、日志文件不在任务目录里、写不成不影响作业。读回与核对的辅助函数在 ciactions_log_test.go。

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

func TestActionsJobLogEndToEnd(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "talk", "run": "echo hello; echo oops >&2; printf no-newline"},
		map[string]any{"name": "later", "run": "echo later", "if": "false"},
		map[string]any{"name": "boom", "run": "echo before; echo 'bad thing' >&2; exit 3"},
		map[string]any{"name": "never", "run": "echo never"},
	}, map[string]any{"name": "build (linux)"}))
	if out.Conclusion != "failure" {
		t.Fatalf("conclusion = %s，want failure", out.Conclusion)
	}
	recs, raw := readJobLog(t, out.JobLog)
	if out.JobLog.WriteError != "" {
		t.Fatalf("日志写成时不该带错误：%q", out.JobLog.WriteError)
	}
	assertElapsedMs(t, recs) // 真实进程：每条 out 记录都带距本步骤开始的毫秒数，同一步里单调不减
	// 4 个步骤（第 2、4 步被跳过，照样有 start / end）：Complete job 的编号是 5
	want := []string{"header", "step0:start", "step0:end", "step1:start", "out", "step1:end",
		"step2:start", "step2:end", "step3:start", "out", "step3:end", "step4:start", "step4:end", "step5:start", "step5:end", "end"}
	if got := logSkeleton(recs); !reflect.DeepEqual(got, want) {
		t.Fatalf("记录的顺序不对：\n got %v\nwant %v", got, want)
	}
	if recs[0].str("task_id") != actionsTestTaskID || recs[0].str("job") != "build (linux)" {
		t.Errorf("header 不对：%v", recs[0].fields)
	}
	// 两个流都进去了，各路的内容与结果文件里的尾巴一致
	doc := actionsDocOf(t, out)
	if got := logDataOf(t, recs, 1, streamOut); got != "hello\nno-newline" {
		t.Errorf("第 1 步的 stdout：%q", got)
	}
	if got := logDataOf(t, recs, 1, streamErr); got != "oops\n" {
		t.Errorf("第 1 步的 stderr：%q", got)
	}
	// 进程以非零的退出码结束：这一步的日志末尾多一行 Runner 自己的说明（同 actions/runner），记在 stdout 里
	if got := logDataOf(t, recs, 3, streamOut); got != "before\n##[error]Process completed with exit code 3.\n" {
		t.Errorf("第 3 步的 stdout：%q", got)
	}
	if got := logDataOf(t, recs, 3, streamErr); got != "bad thing\n" {
		t.Errorf("第 3 步的 stderr：%q", got)
	}
	if s := actionsStepAt(t, doc, 0); actionsStr(s.StdoutTail) != "hello\nno-newline" || actionsStr(s.StderrTail) != "oops\n" {
		t.Errorf("结果文件里的 stdout_tail / stderr_tail 照旧：%+v", s)
	}
	// 步骤的 start 带展示名与 shell；end 与结果文件里同一步的值一致
	if start, _ := logStepRecs(t, recs, 1); start.str("name") != "talk" || start.str("shell") != "bash -e {0}" {
		t.Errorf("第 1 步的 start：%v", start.fields)
	}
	for _, s := range doc.Steps {
		assertSameAsResult(t, recs, s)
	}
	// 跳过的步骤也有 start / end：没有 shell、没有 duration_ms、exit_code 为 null
	if start, end := logStepRecs(t, recs, 2); start.str("name") != "later" || start.has("shell") ||
		end.str("outcome") != "skipped" || end.has("duration_ms") || !end.isNull("exit_code") {
		t.Errorf("跳过的步骤：start %v / end %v", start.fields, end.fields)
	}
	if start, _ := logStepRecs(t, recs, 4); start.str("name") != "never" {
		t.Errorf("第 4 步的 start：%v", start.fields)
	}
	// 虚拟步骤只在自己出错时才失败（同 GitHub）：作业败在业务步骤上，两个都是 success
	assertVirtualStep(t, recs, 0, "Set up job", "success")
	assertVirtualStep(t, recs, 5, "Complete job", "success")
	assertLogEnd(t, recs, false)
	assertLogOutsideTaskDir(t, out.JobLog, h.dir, raw)
	if strings.Contains(h.logs.String(), "作业日志") {
		t.Errorf("日志写成时不该有告警：%s", h.logs.String())
	}
	// 任务结束后辅助目录随任务目录一起清掉（清理任务目录之前先关根句柄，同任务层）
	h.dir.CloseRoot()
	if !h.backend.Cleanup(h.dir) {
		t.Error("Cleanup 应清干净")
	}
	if _, err := os.Stat(out.JobLog.Path); !os.IsNotExist(err) {
		t.Errorf("Cleanup 后日志文件不应还在：%v", err)
	}
}

func TestActionsJobLogTruncatedAtLimit(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.logMax = config.MinJobLogMaxBytes // 64 KiB
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "noisy", "run": "head -c 200000 /dev/zero | tr '\\0' x"},
		map[string]any{"name": "after", "run": "echo still-here"},
	}, nil))
	if out.Conclusion != "success" {
		t.Fatalf("输出多不是失败：conclusion = %s（%s）", out.Conclusion, actionsStr(actionsDocOf(t, out).Error))
	}
	max := int64(config.MinJobLogMaxBytes)
	recs, raw := readJobLog(t, out.JobLog)
	assertLogEnd(t, recs, true)
	assertElapsedMs(t, recs)
	// 上限按整份日志文件的字节数计（含 JSON 包装与 base64）：上传的请求体就是它，不能超过上限
	if int64(len(raw)) > max {
		t.Errorf("整份日志 %d 字节，超过上限 %d", len(raw), max)
	}
	if int64(len(raw)) < max-int64(jobLogTailRoom) {
		t.Errorf("输出应记到距上限还差 %d 字节为止，整份日志只有 %d 字节（上限 %d）", jobLogTailRoom, len(raw), max)
	}
	// 留下的输出是开头的那一段：输出记录写在「上限减去留给其余记录的 jobLogTailRoom」之内，
	// 按 base64 的 4/3 折算、再扣掉最后一条记录的零头，至少有这么多
	if got := logDataOf(t, recs, 1, streamOut); int64(len(got)) < (max-int64(jobLogTailRoom+jobLogEndRoom)-4096-2*jobLogChunk)*3/4 || strings.Trim(got, "x") != "" {
		t.Errorf("第 1 步应留下开头的一大段输出，实际 %d 个字节", len(got))
	}
	// 超限只影响输出：后面的步骤照常有 start / end，只是不再记输出
	if got := logDataOf(t, recs, 2, streamOut); got != "" {
		t.Errorf("超限之后的步骤不再记输出，实际记了 %q", got)
	}
	if start, end := logStepRecs(t, recs, 2); start.str("name") != "after" || end.str("outcome") != "success" {
		t.Errorf("超限之后的步骤：start %v / end %v", start.fields, end.fields)
	}
	if start, end := logStepRecs(t, recs, 3); start.str("name") != "Complete job" || end.str("outcome") != "success" {
		t.Errorf("Complete job：start %v / end %v", start.fields, end.fields)
	}
	// 结果文件里的尾巴不受日志上限的影响
	if s := actionsStepAt(t, actionsDocOf(t, out), 0); len(actionsStr(s.StdoutTail)) != actionsTailBytes {
		t.Errorf("结果文件里的 stdout_tail 照旧是末尾 1 KiB：%d 字节", len(actionsStr(s.StdoutTail)))
	}
}

// 预检不过（一步都不跑）：日志里只有两个虚拟步骤。作业败在 Set up job 上，它才是 failure；
// Complete job 自己没出错，是 success（同 GitHub）。
func TestActionsJobLogPreflightFailed(t *testing.T) {
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsPayload([]any{
		map[string]any{"run": "echo ran"},
		map[string]any{"uses": "docker://alpine:3.8"},
	}, nil))
	if out.Conclusion != "failure" {
		t.Fatalf("conclusion = %s，want failure", out.Conclusion)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logSkeleton(recs); !reflect.DeepEqual(got, []string{"header", "step0:start", "step0:end", "step3:start", "step3:end", "end"}) {
		t.Fatalf("预检不过的日志：%v", got)
	}
	assertVirtualStep(t, recs, 0, "Set up job", "failure")
	assertVirtualStep(t, recs, 3, "Complete job", "success")
	assertLogEnd(t, recs, false)
}

// outputs 求值失败：作业败在 Complete job 上——它才是 failure；Set up job 与跑成功的步骤都是 success（同 GitHub）。
func TestActionsJobLogOutputsFailed(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"name": "ok", "run": "echo fine"}},
		map[string]any{"outputs": map[string]any{"bad": "${{ fromJSON('x') }}"}}))
	if out.Conclusion != "failure" {
		t.Fatalf("conclusion = %s，want failure", out.Conclusion)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logSkeleton(recs); !reflect.DeepEqual(got, []string{"header", "step0:start", "step0:end", "step1:start", "out", "step1:end", "step2:start", "step2:end", "end"}) {
		t.Fatalf("记录的顺序不对：%v", got)
	}
	assertVirtualStep(t, recs, 0, "Set up job", "success")
	if _, end := logStepRecs(t, recs, 1); end.str("conclusion") != "success" {
		t.Errorf("跑过的步骤照常是 success：%v", end.fields)
	}
	assertVirtualStep(t, recs, 2, "Complete job", "failure")
	assertLogEnd(t, recs, false)
}

// 作业日志建不出来（辅助目录被占了）：作业照常跑完、照常有结论，只是没有日志。原因随 Outcome.JobLog 带出去
// （任务层把它写进收尾进度），Runner 自己的日志里也记一条。
func TestActionsJobLogCannotBeCreated(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	aux := h.dir.AuxDir()
	if err := os.RemoveAll(aux); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aux, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"name": "ok", "run": "echo fine"}}, nil))
	if out.Conclusion != "success" {
		t.Fatalf("日志建不出来不该影响作业：conclusion=%s", out.Conclusion)
	}
	if out.JobLog == nil || out.JobLog.WriteError == "" || out.JobLog.Path != "" || len(out.JobLog.Head) != 0 {
		t.Errorf("没有日志时应把原因带出去、不带文件：%+v", out.JobLog)
	}
	if s := actionsStepAt(t, actionsDocOf(t, out), 0); actionsStr(s.StdoutTail) != "fine\n" {
		t.Errorf("步骤的输出照旧进结果文件的尾巴：%+v", s)
	}
	if !h.exists(actionsDefaultPath) {
		t.Error("结果文件照旧写出")
	}
	if !strings.Contains(h.logs.String(), "作业日志建不出来") {
		t.Errorf("Runner 自己的日志里应记一条：%s", h.logs.String())
	}
}

// 作业超时：被杀的那步 cancelled，作业 timed_out——两个虚拟步骤自己没出错，都是 success（同 GitHub）。
func TestActionsJobLogTimedOutJob(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "slow", "run": "echo started; sleep 30"},
		map[string]any{"name": "never", "run": "echo never"},
	}, map[string]any{"timeout_sec": 1}))
	if out.Conclusion != "timed_out" {
		t.Fatalf("conclusion = %s，want timed_out", out.Conclusion)
	}
	recs, _ := readJobLog(t, out.JobLog)
	assertElapsedMs(t, recs)
	want := []string{"header", "step0:start", "step0:end", "step1:start", "out", "step1:end", "step3:start", "step3:end", "end"}
	if got := logSkeleton(recs); !reflect.DeepEqual(got, want) {
		t.Fatalf("记录的顺序不对：\n got %v\nwant %v", got, want)
	}
	if got := logDataOf(t, recs, 1, streamOut); got != "started\n" {
		t.Errorf("被杀之前写出的输出应留在日志里：%q", got)
	}
	// 超时之后没轮到的步骤（第 2 步）不在日志里，同结果文件
	for _, r := range recs {
		if r.str("kind") == "step" && int(r.num("step")) == 2 {
			t.Errorf("没轮到的步骤不该出现在日志里：%v", r.fields)
		}
	}
	if _, end := logStepRecs(t, recs, 1); end.str("outcome") != "cancelled" || end.str("conclusion") != "cancelled" || !end.isNull("exit_code") {
		t.Errorf("被杀的那步：%v", end.fields)
	}
	assertVirtualStep(t, recs, 0, "Set up job", "success")
	assertVirtualStep(t, recs, 3, "Complete job", "success")
}

// Windows 的缺省 shell（PowerShell）同样两个流都进日志，shell 记的是 pwsh。
func TestActionsJobLogPowerShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 Windows PowerShell")
	}
	basePath := actionsBasePath(t, "pwsh", "powershell")
	if basePath == "" {
		t.Skip("PATH 上没有 powershell")
	}
	h := newActionsHarness(t, basePath)
	out := h.mustRun(actionsPayload([]any{
		map[string]any{"name": "ps", "run": `Write-Output "ps-out"; Write-Error "ps-err"`},
	}, nil))
	recs, _ := readJobLog(t, out.JobLog)
	assertElapsedMs(t, recs)
	if start, _ := logStepRecs(t, recs, 1); start.str("name") != "ps" || start.str("shell") != "pwsh" {
		t.Errorf("第 1 步的 start：%v", start.fields)
	}
	if got := logDataOf(t, recs, 1, streamOut); !strings.Contains(got, "ps-out") {
		t.Errorf("stdout 没有进日志：%q", got)
	}
	if got := logDataOf(t, recs, 1, streamErr); !strings.Contains(got, "ps-err") {
		t.Errorf("stderr 没有进日志：%q", got)
	}
	assertVirtualStep(t, recs, 2, "Complete job", "success")
}

// ci.job 不产生作业日志，也不往辅助目录里写东西。
func TestCIJobHasNoJobLog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ci.job 的步骤要 /bin/sh：只在 Linux 上跑")
	}
	skipWithoutBash(t)
	h := newActionsHarness(t, "")
	job := map[string]any{"type": "ci.job", "job": map[string]any{"steps": []any{map[string]any{"name": "ok", "run": "echo fine"}}},
		"acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}
	c := &Context{
		Task: &protocol.ClaimedTask{TaskID: actionsTestTaskID, Type: "ci.job", Payload: job},
		Dir:  h.dir, Backend: h.backend, Log: logx.New(h.logs, logx.Debug, nil), Ctx: context.Background(),
		Report: func(context.Context, map[string]any) error { return nil },
	}
	out, err := (&CIJob{StepTimeout: time.Minute}).Run(c)
	if err != nil {
		t.Fatalf("ci.job 应跑成功：%v", err)
	}
	if out.JobLog != nil {
		t.Errorf("ci.job 不该有作业日志：%+v", out.JobLog)
	}
	if entries, _ := os.ReadDir(h.dir.AuxDir()); len(entries) != 0 {
		t.Errorf("ci.job 不该往辅助目录里写东西：%v", entries)
	}
	if _, err := os.Stat(filepath.Join(h.dir.AuxDir(), jobLogFile)); !os.IsNotExist(err) {
		t.Errorf("ci.job 不该留下日志文件：%v", err)
	}
}
