// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package isolation

import (
	"os"
	"os/exec"
)

// exitSignal：Windows 没有信号语义。
func exitSignal(_ *exec.ExitError) string { return "" }

// Windows 没有进程组语义（只用于本地开发，进程类测试在 Windows 上跳过）。
func setProcessGroup(_ *exec.Cmd) {}

// killGroup：Windows 只能杀直接子进程。
func killGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	return p.Kill()
}

// openNonBlock：Windows 上打开文件没有非阻塞位，也没有命名管道文件能放在任务目录里冒充普通文件（见 openRegular）。
const openNonBlock = 0
