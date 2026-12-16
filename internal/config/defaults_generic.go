// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !ohos

package config

// 通用构建。DefaultIsolation 是没有内核边界时如实登记的级别（工作目录后端：一次性目录 + 清理）；
// Linux 上装了 bubblewrap 且命名空间探针通过，--isolation auto 会自评到 strong（bwrap + 用户级 scope + 无网络），
// 见 README.md「Linux strong 工位」。
var (
	DefaultOS             = "linux"
	DefaultCapabilities   = []string{"linux", "shell"}
	DefaultHostnamePrefix = "runner"
	DefaultIsolation      = "workspace"
	DefaultBasePath       = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)
