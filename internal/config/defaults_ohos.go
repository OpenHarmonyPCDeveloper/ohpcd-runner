// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build ohos

package config

// 鸿蒙构建（-tags ohos）：没有内核级隔离，只能如实登记 degraded（ADR-004）；
// 主机名缺省用 ohos-<稳定随机 id>（设备主机名通常是 localhost）。
var (
	DefaultOS             = "harmonyos"
	DefaultCapabilities   = []string{"harmonyos", "shell"}
	DefaultHostnamePrefix = "ohos"
	DefaultIsolation      = "degraded"
	DefaultBasePath       = "/usr/local/bin:/bin:/usr/bin:/system/bin:/vendor/bin"
)
