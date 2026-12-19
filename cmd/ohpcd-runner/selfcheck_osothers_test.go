// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build !ohos

package main

import (
	"runtime"
	"testing"
)

// 通用构建：自检输出的 os 照实报 GOOS，不会是 HarmonyOS。
func TestSelfCheckOSOnOtherBuilds(t *testing.T) {
	if got := selfCheckReportedOS(t); got != runtime.GOOS || got == "HarmonyOS" {
		t.Fatalf("自检输出的 os = %q，应为 %q", got, runtime.GOOS)
	}
}
