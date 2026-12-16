// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"context"
	"testing"
	"time"
)

// 任务进程已经退出、只是它拉起的后台进程还攥着管道：退出码要原样带回，不能因为等管道超时当成基础设施错误。
func TestWorkspaceExitCodeSurvivesLingeringPipes(t *testing.T) {
	skipNoShell(t)
	b, err := New(t.TempDir(), "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := b.Prepare("linger")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r, err := b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "sleep 4 & exit 3"}, Env: b.BaseEnv(), Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("不该当基础设施错误：%v", err)
	}
	if r.Code != 3 {
		t.Errorf("退出码应原样带回 3，得到 %d", r.Code)
	}
	if r.TimedOut || r.Aborted {
		t.Errorf("既没超时也没中止：%+v", r)
	}
	if d := time.Since(start); d < 3*time.Second || d > 15*time.Second {
		t.Errorf("应在 WaitDelay（3s）之后不久返回，用时 %s", d)
	}
}
