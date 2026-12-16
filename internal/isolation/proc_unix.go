// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package isolation

import (
	"os"
	"os/exec"
	"syscall"
)

// exitSignal 返回导致进程终止的信号名；正常退出返回空串。
func exitSignal(ee *exec.ExitError) string {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}

// setProcessGroup 让子进程自成进程组：终止时整组 SIGKILL。
func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killGroup 杀整个进程组；组已经不在了就算了。
func killGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	return syscall.Kill(-p.Pid, syscall.SIGKILL)
}

// 进程组在启动之前就设好了（见 setProcessGroup），启动之后与收尸之后都无事可做。
// Windows 没有进程组，用这两个时机管理作业对象（见 proc_windows.go）。
func afterStart(*exec.Cmd) {}

func afterWait(*exec.Cmd) {}

// openNonBlock 是打开文件时加在标志里的非阻塞位（见 openRegular）：打开命名管道的读端时不去等写端。
const openNonBlock = syscall.O_NONBLOCK
