// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build !ohos

package main

import (
	"runtime"
	"testing"
)

// 通用构建：缺省系统标签按运行它的这台机器定，不会是 HarmonyOS。
func TestGithubDefaultOSLabelOtherBuilds(t *testing.T) {
	want := "Linux"
	switch runtime.GOOS {
	case "windows":
		want = "Windows"
	case "darwin":
		want = "macOS"
	}
	if got := defaultOSLabel(); got != want || got == "HarmonyOS" {
		t.Fatalf("缺省系统标签 = %q，应为 %q", got, want)
	}
}
