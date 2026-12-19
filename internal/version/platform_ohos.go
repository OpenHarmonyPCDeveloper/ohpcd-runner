// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build ohos

package version

// HarmonyOSBuild 说明这一份是不是鸿蒙电脑的构建（构建时加 ohos 标记）。是的话，Runner 对作业与 GitHub
// 报的系统名是 HarmonyOS：工位是鸿蒙工位，不借用 Linux 的名字。
const HarmonyOSBuild = true
