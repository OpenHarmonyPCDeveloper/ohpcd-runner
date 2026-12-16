// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

// newSandboxBackend 给端到端用例建一个真的 bubblewrap 后端（工作目录在临时目录里；有没有用户级服务管理器决定套不套 scope）。
func newSandboxBackend(t *testing.T) *isolation.BwrapBackend {
	t.Helper()
	b, err := isolation.NewBwrap(filepath.Join(t.TempDir(), "work"), "", config.Limits{MemoryMax: "256M", CPUQuota: "150%", TasksMax: 64})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	return b
}

// requireSandbox：下面两条用例要在真的 bubblewrap 沙箱里跑，只在装了 bubblewrap 的 Linux 上有意义。
func requireSandbox(t *testing.T) {
	t.Helper()
	skipWithoutBash(t)
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		t.Skip("没有 /usr/bin/bwrap：这一条只在装了 bubblewrap 的 Linux 上跑")
	}
}

// 作业在沙箱里能建符号链接（下面那个用例的前提）。指向任务目录内部、目标写成相对路径的链接 Runner 照常跟随：
// 第 2 步的 PATH 里有被链接的那个文件的内容。
//
// 目标不能写成绝对路径：沙箱里任务目录是 /work，作业照自己看到的工作目录拼出来的绝对路径在 Runner 这边不在任务目录里，
// Runner 打开任务目录里的路径时也不跟随目标写成绝对路径的链接。
func TestActionsSandboxInsideSymlinkIsFollowed(t *testing.T) {
	requireSandbox(t)
	h := useActionsHarness(t, newSandboxBackend(t))
	// 链接在 .ohpcd-ci/file-commands/ 之下，目标相对链接所在的目录写：两级之上就是任务目录
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "link inside", "run": strings.Join([]string{
			`echo INSIDE-LINE-7f3a > inside.txt`,
			`ln -sfn ../../inside.txt "$GITHUB_PATH"`,
			`[ -L "$GITHUB_PATH" ]`,
		}, "\n")},
		map[string]any{"name": "after", "run": `echo "path=$PATH"`},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || len(doc.Steps) != 2 || doc.Steps[0].Conclusion != "success" || doc.Steps[1].Conclusion != "success" {
		t.Fatalf("指向任务目录内部的相对链接照常跟随，两步都成功：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 2, streamOut); !strings.Contains(got, "INSIDE-LINE-7f3a") {
		t.Errorf("第 2 步的 PATH 里应该有被链接的文件的内容：%q", got)
	}
}

// 安全审计 R-01 的端到端核对，要在真沙箱里做：作业在 bubblewrap 沙箱里把文件命令文件换成符号链接，目标在任务目录之外
// （沙箱里看不到外面的文件，链接照样可以指过去）。第 2 步开始之前 Runner 在宿主侧读这个文件——经任务目录的根句柄读不出去：
// 按作业的失败结案，说明里只有任务目录里的相对路径，外面那个文件的内容不进后面的步骤与结果。
func TestActionsSymlinkPlacedInsideSandboxIsNotFollowed(t *testing.T) {
	requireSandbox(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("OHPCD-OUTSIDE-ONLY-LINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		target string
	}{
		// 目标写成绝对路径：照宿主机上的写法指名一个文件
		{"absolute target", outside},
		// 目标写成相对路径、往上走出任务目录：在沙箱里它指到 /etc/hostname
		{"relative target leaving the task directory", "../../../../../../../../../../../etc/hostname"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := useActionsHarness(t, newSandboxBackend(t))
			out, err := h.run(context.Background(), actionsBashPayload([]any{
				map[string]any{"name": "place link", "run": "ln -sfn " + c.target + ` "$GITHUB_PATH" && [ -L "$GITHUB_PATH" ]`},
				map[string]any{"name": "after", "run": `echo "path=$PATH"`},
			}, nil))
			// 是「读不出去」而不是别的失败（比如沙箱里建不了链接）：整个作业按作业的失败返回，不是基础设施错误
			fault, ok := AsFailure(err)
			if !ok || fault.IsInfra {
				t.Fatalf("作业放的链接是作业的失败，不是基础设施错误：%v", err)
			}
			if !strings.Contains(fault.Msg, "GITHUB_PATH 读不出：.ohpcd-ci/file-commands/add_path_01 指向了任务目录之外") {
				t.Errorf("说明里应写明任务目录里的哪个路径指向了任务目录之外：%q", fault.Msg)
			}
			all := fault.Msg + resultJSON(t, out) + h.logs.String()
			if strings.Contains(all, "OHPCD-OUTSIDE-ONLY-LINE") {
				t.Error("任务目录之外那个文件的内容进了说明或结果")
			}
			if strings.Contains(all, c.target) {
				t.Errorf("说明与结果里不该带链接目标：%s", c.target)
			}
			if out != nil {
				if next := actionsStepAt(t, actionsDocOf(t, out), 1); next.Outcome != "skipped" {
					t.Errorf("后面的步骤不跑：%+v", next)
				}
			}
		})
	}
}
