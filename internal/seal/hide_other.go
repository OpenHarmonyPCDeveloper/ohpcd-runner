// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package seal

// Hide 在别的平台上做不了（「不可转储」是 Linux 的进程设置，见 hide_linux.go）。
func Hide() error { return ErrUnsupported }

// Dumpable 在别的平台上不报告。
func Dumpable() (bool, error) { return false, ErrUnsupported }
