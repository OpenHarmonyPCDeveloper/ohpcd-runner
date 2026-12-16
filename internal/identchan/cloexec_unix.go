// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build unix && !linux

package identchan

import (
	"os"
	"syscall"
)

// setCloseOnExec：Linux 之外的 Unix 平台（不是发布的目标平台，见 scripts/build.sh）上也给描述符设 close-on-exec，
// 做法与 Linux 上相同——fcntl(F_SETFD, FD_CLOEXEC)，exec 之后的程序不会继承它。有朝一日在这些平台上用到了身份通道，
// Runner 启动的子进程同样拿不到它。
//
// 与 Linux 上一样经 SyscallConn 取描述符编号，不用 f.Fd()：Fd 会把这个套接字改成阻塞方式，而实际收发用的那份副本
// （net.FileConn 复制出来的）与它共用这个标志。
func setCloseOnExec(f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	return rc.Control(func(p uintptr) { syscall.CloseOnExec(int(p)) })
}
