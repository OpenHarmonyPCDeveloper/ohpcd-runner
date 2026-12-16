// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package seal

import (
	"os"
	"os/exec"
	"syscall"
)

// execSelf 以 exe 为程序、argv 为参数替换当前进程映像。环境变量原样带过去。被信号打断时重来（见 retryExec）。
func execSelf(exe string, argv []string) error {
	return retryExec(func() error { return syscall.Exec(exe, argv, os.Environ()) })
}

// execTarget 执行目标命令（替换当前进程映像）。命令按 PATH 解析，与直接启动它的写法一致。被信号打断时重来（见 retryExec）。
func execTarget(argv []string) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return retryExec(func() error { return syscall.Exec(path, argv, os.Environ()) })
}
