// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build ohos

package executor

import "testing"

// 鸿蒙构建：作业里的 runner.os 与 RUNNER_OS 如实报 HarmonyOS，不借用 Linux 的名字。
func TestRunnerOSHarmonyOSBuild(t *testing.T) {
	if got := runnerOS(); got != "HarmonyOS" {
		t.Fatalf("鸿蒙构建的 runner.os = %q，应为 HarmonyOS", got)
	}
	if got := runnerOSOf(); got != "HarmonyOS" {
		t.Fatalf("用例里的期望值 = %q，应为 HarmonyOS", got)
	}
}
