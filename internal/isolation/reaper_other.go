// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package isolation

import "errors"

// BecomeSubreaper：只有 Linux 有子收割者。别的平台返回错误，调用方记一条告警；
// 残留进程的清理在那里做不了（这些平台上工作目录后端本来就只能如实登记 degraded / workspace）。
func BecomeSubreaper() error {
	return errors.New("本平台没有子收割者（prctl(PR_SET_CHILD_SUBREAPER)），残留进程的清理做不了")
}

// killStray：非 Linux 平台没有 /proc 可查，什么都不做。
func killStray(*taskTrace, func() (map[int]bool, bool)) int { return 0 }

// killUnder：同上，非 Linux 平台找不到进程，什么都不做。
func killUnder([]string) int { return 0 }
