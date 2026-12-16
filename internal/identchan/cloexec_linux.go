// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package identchan

import (
	"os"
	"syscall"
)

// setCloseOnExec：给描述符设 close-on-exec（fcntl(F_SETFD, FD_CLOEXEC)），exec 之后的程序不会继承它。
func setCloseOnExec(f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var opErr error
	if err := rc.Control(func(p uintptr) {
		_, _, e := syscall.Syscall(syscall.SYS_FCNTL, p, syscall.F_SETFD, syscall.FD_CLOEXEC)
		if e != 0 {
			opErr = os.NewSyscallError("fcntl(F_SETFD, FD_CLOEXEC)", e)
		}
	}); err != nil {
		return err
	}
	return opErr
}
