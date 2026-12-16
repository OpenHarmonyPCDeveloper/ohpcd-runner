// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package seal

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// supported：Linux 上两种指令集之外的平台上 specFor 也返回 false，所以 Supported 仍然只对 arm64 与 x86_64 成立。
const supported = true

// prctl(2) 与 seccomp(2) 的几个取值（Linux 的 linux/prctl.h、linux/seccomp.h）。
const (
	prSetNoNewPrivs        = 38 // PR_SET_NO_NEW_PRIVS
	seccompSetModeFilter   = 1  // SECCOMP_SET_MODE_FILTER
	seccompFilterFlagTSync = 1  // SECCOMP_FILTER_FLAG_TSYNC：同一步装到这个进程的所有线程上
)

// install 装上两道限制：先 no_new_privs（非特权用户装 seccomp 过滤的前提），再装过滤程序本身。
// 内核不支持（没有 seccomp(2) 系统调用，或者不允许装过滤）时返回的错误都以 ErrUnsupported 为底。
func install() error {
	s, ok := specFor(runtime.GOARCH)
	if !ok {
		return ErrUnsupported
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0); errno != 0 {
		return fmt.Errorf("%w：prctl(PR_SET_NO_NEW_PRIVS) 返回 %v", ErrUnsupported, errno)
	}
	prog := sockFprog(program(s))
	// 先带上 TSYNC（整个进程的线程一起装，内核 3.17 起）；内核不认这个标志时退回只装当前线程——
	// 接下来就 exec，exec 之后进程里只剩这一个线程，效果相同
	if _, _, errno := syscall.RawSyscall(uintptr(s.nrSeccomp), seccompSetModeFilter, seccompFilterFlagTSync,
		uintptr(unsafe.Pointer(&prog))); errno != 0 {
		if _, _, errno := syscall.RawSyscall(uintptr(s.nrSeccomp), seccompSetModeFilter, 0,
			uintptr(unsafe.Pointer(&prog))); errno != 0 {
			return fmt.Errorf("%w：seccomp(SECCOMP_SET_MODE_FILTER) 返回 %v", ErrUnsupported, errno)
		}
	}
	return nil
}

// sockFprog 把过滤程序转成内核要的结构（同套接字过滤的 sock_fprog）。
func sockFprog(p []insn) syscall.SockFprog {
	f := make([]syscall.SockFilter, len(p))
	for i, in := range p {
		f[i] = syscall.SockFilter{Code: in.code, Jt: in.jt, Jf: in.jf, K: in.k}
	}
	return syscall.SockFprog{Len: uint16(len(f)), Filter: &f[0]}
}
