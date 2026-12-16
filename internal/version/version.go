// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package version：二进制的身份。Version / Commit / Date 由构建脚本用 -ldflags "-X" 注入。
package version

import "runtime"

// Version 是对外的版本号：缺省 0.0.1，不随提交变化（发新版本时改这一处）；区分一次构建用 Commit 与 Date。
var (
	Version = "0.0.1"
	Commit  = "unknown"
	Date    = "unknown"
)

// String 是一行身份：`ohpcd-runner <version> (<commit>, <date>) <os>/<arch>`。
func String() string {
	return "ohpcd-runner " + Version + " (" + Commit + ", " + Date + ") " + runtime.GOOS + "/" + runtime.GOARCH
}
