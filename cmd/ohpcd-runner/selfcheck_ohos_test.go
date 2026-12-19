// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build ohos

package main

import "testing"

// 鸿蒙构建：自检输出的 os 是 HarmonyOS，不借用 Linux 的名字——工位应用的界面读这份输出。
func TestSelfCheckReportsHarmonyOSOnHarmonyOSBuild(t *testing.T) {
	if got := selfCheckReportedOS(t); got != "HarmonyOS" {
		t.Fatalf("鸿蒙构建下自检输出的 os = %q，应为 HarmonyOS", got)
	}
}
