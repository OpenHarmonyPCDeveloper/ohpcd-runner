// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package seal

import (
	"fmt"
	"syscall"
)

// prctl(2) 的两个请求（Linux 的 linux/prctl.h）。
const (
	prGetDumpable = 3
	prSetDumpable = 4
)

// Hide 把当前进程（Runner 自己）设成「不可转储」，让同一个系统用户的其他进程——包括作业进程——读不到它的内存。
//
// 为什么还要这一道：上面的系统调用过滤装在作业进程上，禁掉的是 ptrace、process_vm_readv 这几个调用；作业进程不经过
// 这些调用也读得了别的进程的内存——直接打开 /proc/<进程号>/mem 再读。能不能打开，内核看的是「调用的人有没有资格跟踪
// 这个进程」：目标进程可转储、并且与调用的人是同一个用户时就可以，除非系统另外启用了 Yama 一类的限制（只允许跟踪自己的
// 后代；作业进程是 Runner 的后代，在那种系统上本来就读不到 Runner）。鸿蒙上没有这层限制。
//
// 进程设成不可转储之后，没有 CAP_SYS_PTRACE 的进程打不开它的 /proc/<进程号>/mem，经 /proc/<进程号>/fd 也再次打开不了
// 它的文件描述符，ptrace 与 process_vm_readv 同样被拒。也就是说，读 Runner 内存的几条路一起关上了，不依赖系统有没有
// 另外的限制。
//
// 代价：Runner 自己不再产生核心转储文件，调试器也附加不到 Runner 上（排查 Runner 自身的问题时，用
// OHPCD_RUNNER_DUMPABLE=1 关掉这一道）。exec 出去的子进程（作业步骤）不受影响：exec 之后新进程映像照常是可转储的。
func Hide() error {
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
		return fmt.Errorf("prctl(PR_SET_DUMPABLE) 返回 %v", errno)
	}
	return nil
}

// Dumpable 报告当前进程现在是不是可转储的。
func Dumpable() (bool, error) {
	n, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prGetDumpable, 0, 0)
	if errno != 0 {
		return false, fmt.Errorf("prctl(PR_GET_DUMPABLE) 返回 %v", errno)
	}
	return n == 1, nil
}
