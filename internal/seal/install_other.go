// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package seal

// 非 Linux 平台没有 seccomp：一律按「不支持」处理，由调用方决定怎么办。
const supported = false

func install() error { return ErrUnsupported }
