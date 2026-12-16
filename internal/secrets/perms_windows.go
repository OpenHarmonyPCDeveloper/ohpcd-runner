// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package secrets

// Windows 的 mode 没有权限语义（只用于本地开发），不校验也不 chmod。
func isWindows() bool { return true }
