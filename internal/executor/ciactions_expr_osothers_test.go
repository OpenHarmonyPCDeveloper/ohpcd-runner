// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build !ohos

package executor

import (
	"runtime"
	"testing"
)

// 通用构建：runner.os 按运行它的这台机器报，不会是 HarmonyOS。
func TestRunnerOSOtherBuilds(t *testing.T) {
	want := "Linux"
	switch runtime.GOOS {
	case "windows":
		want = "Windows"
	case "darwin":
		want = "macOS"
	}
	if got := runnerOS(); got != want || got == "HarmonyOS" {
		t.Fatalf("runner.os = %q，应为 %q", got, want)
	}
	if got := runnerOSOf(); got != want {
		t.Fatalf("用例里的期望值 = %q，应为 %q", got, want)
	}
}
