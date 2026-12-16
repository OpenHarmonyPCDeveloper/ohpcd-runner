// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package seal

import "errors"

func execSelf(string, []string) error {
	return errors.New("本平台不支持以自身为程序重新启动")
}

func execTarget([]string) error { return errors.New("本平台不支持执行目标命令") }
