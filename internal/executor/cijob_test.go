// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 回归（2026-12-03）：步骤失败时进审计的 stdout_tail / stderr_tail 要是输出的**尾部**——报错信息在最后几行。
// 原来用的是留头的截法，输出一超过 2000 字节，恰好把报错截掉、留下一屏噪音。
func TestCIJobFailureDetailKeepsTailOfOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ci.job 的步骤要 /bin/sh：只在 Linux 上跑")
	}
	skipWithoutBash(t)
	h := newActionsHarness(t, "")
	job := map[string]any{"type": "ci.job", "job": map[string]any{
		"steps": []any{map[string]any{"name": "noisy", "run": `
i=0; while [ $i -lt 300 ]; do echo "line $i of noise"; i=$((i+1)); done
echo "boom-at-the-end" >&2
exit 3`}},
	}}
	c := &Context{
		Task: &protocol.ClaimedTask{TaskID: actionsTestTaskID, Type: "ci.job", Payload: job},
		Dir:  h.dir, Backend: h.backend, Log: logx.New(io.Discard, logx.Debug, nil), Ctx: context.Background(),
		Report: func(context.Context, map[string]any) error { return nil },
	}
	_, err := (&CIJob{StepTimeout: time.Minute}).Run(c)
	f, ok := AsFailure(err)
	if !ok || f.IsInfra {
		t.Fatalf("应是任务失败：%v", err)
	}
	stderr, _ := f.Detail["stderr_tail"].(string)
	if !strings.HasSuffix(stderr, "boom-at-the-end\n") {
		t.Errorf("stderr_tail 应以最后一行结尾：%q", stderr)
	}
	stdout, _ := f.Detail["stdout_tail"].(string)
	if len(stdout) > stepTailRun || !strings.HasPrefix(stdout, "…") || !strings.HasSuffix(stdout, "line 299 of noise\n") {
		t.Errorf("stdout_tail 应是末尾 %d 字节以内：%q", stepTailRun, stdout)
	}
}
