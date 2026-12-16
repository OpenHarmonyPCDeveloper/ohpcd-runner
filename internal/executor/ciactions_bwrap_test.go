// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

// 回归（2026-12-03）：ci.actions 第一次进 bwrap 沙箱时连 echo 都以退出码 1 失败——执行器把宿主路径的脚本
// 交给了 shell，而沙箱里任务目录挂在 /work、宿主路径不存在。交给任务进程的路径必须走 TaskDir.TaskPath。
func TestCIActionsRunsInBwrapSandbox(t *testing.T) {
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		t.Skip("没有 /usr/bin/bwrap：沙箱里的 ci.actions 只在装了 bubblewrap 的 Linux 上跑")
	}
	b, err := isolation.NewBwrap(filepath.Join(t.TempDir(), "work"), "", config.Limits{MemoryMax: "256M", CPUQuota: "150%", TasksMax: 64})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	h := useActionsHarness(t, b)
	out := h.mustRun(actionsPayload([]any{
		map[string]any{"name": "where", "run": `pwd; echo "home=$HOME"; echo "net=$(awk 'NR>2{gsub(":","",$1); printf "%s,", $1}' /proc/net/dev)"`},
		map[string]any{"name": "write", "run": "echo made-in-sandbox > made.txt; pwd", "working-directory": "sub"},
	}, nil))
	if out.Conclusion != "success" {
		t.Fatalf("作业结论 %s：%v", out.Conclusion, out.Result)
	}
	doc := actionsDocOf(t, out)
	if s := actionsStepAt(t, doc, 0); actionsStr(s.StdoutTail) != "/work\nhome=/tmp/home\nnet=lo,\n" {
		t.Errorf("第一步应跑在沙箱的 /work 里、HOME 是沙箱的、无网络：%+v", s)
	}
	if s := actionsStepAt(t, doc, 1); actionsStr(s.StdoutTail) != "/work/sub\n" {
		t.Errorf("working-directory 应相对沙箱里的任务目录：%+v", s)
	}
	if got := string(h.file("sub/made.txt")); got != "made-in-sandbox\n" {
		t.Errorf("步骤写的文件应落在任务目录里：%q", got)
	}
}

// 作业日志（PROTOCOL §3.14）在强隔离后端下也一样：沙箱里每一步的两个流都进日志，而日志文件在沙箱外——
// 任务进程连它的宿主路径都看不到，更改不了。
func TestCIActionsJobLogOutsideBwrapSandbox(t *testing.T) {
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		t.Skip("没有 /usr/bin/bwrap：沙箱里的 ci.actions 只在装了 bubblewrap 的 Linux 上跑")
	}
	b, err := isolation.NewBwrap(filepath.Join(t.TempDir(), "work"), "", config.Limits{MemoryMax: "256M", CPUQuota: "150%", TasksMax: 64})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	h := useActionsHarness(t, b)
	logFile := filepath.Join(h.dir.AuxDir(), "job-log.ndjson")
	out := h.mustRun(actionsPayload([]any{
		map[string]any{"name": "talk", "run": "echo out-line; echo err-line >&2; printf tail"},
		map[string]any{"name": "peek", "run": fmt.Sprintf("ls -a /work | tr '\\n' ' '; if [ -e %q ]; then echo log=visible; else echo log=hidden; fi", logFile)},
	}, nil))
	if out.Conclusion != "success" {
		t.Fatalf("作业结论 %s：%v", out.Conclusion, out.Result)
	}
	recs, raw := readJobLog(t, out.JobLog)
	assertElapsedMs(t, recs)
	if got := logDataOf(t, recs, 1, streamOut); got != "out-line\ntail" {
		t.Errorf("第 1 步的 stdout：%q", got)
	}
	if got := logDataOf(t, recs, 1, streamErr); got != "err-line\n" {
		t.Errorf("第 1 步的 stderr：%q", got)
	}
	if got := logDataOf(t, recs, 2, streamOut); !strings.Contains(got, "log=hidden") || strings.Contains(got, "job-log") {
		t.Errorf("沙箱里不该看得到日志文件：%q", got)
	}
	assertVirtualStep(t, recs, 0, "Set up job", "success")
	assertVirtualStep(t, recs, 3, "Complete job", "success")
	assertLogEnd(t, recs, false)
	assertLogOutsideTaskDir(t, out.JobLog, h.dir, raw)
}
