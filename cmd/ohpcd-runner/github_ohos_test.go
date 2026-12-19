// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build ohos

package main

import "testing"

// 鸿蒙构建：github register 缺省登记的操作系统标签是 HarmonyOS，不借用 Linux 的名字。
// （架构标签按构建目标的架构定，与这个标记无关。）
func TestGithubDefaultOSLabelHarmonyOSBuild(t *testing.T) {
	if got := defaultOSLabel(); got != "HarmonyOS" {
		t.Fatalf("缺省系统标签 = %q，应为 HarmonyOS", got)
	}
}
