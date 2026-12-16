// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package seal：作业进程的系统调用过滤。
//
// 工作目录后端没有内核边界：作业步骤与 Runner、工位应用是同一个系统用户，按默认的 ptrace 范围设置，一个进程能
// 用 ptrace 或 process_vm_readv 读到同用户的别的进程的内存，也能用 pidfd_getfd 拿走别的进程的描述符——
// Runner 内存里的工位令牌、任务级凭据、身份通道因此都可能被作业步骤读到。
//
// 这个包在作业进程启动之前给它装上两道限制，之后才执行作业的命令：
//
//   - prctl(PR_SET_NO_NEW_PRIVS)：之后 exec 的程序不能借 setuid 之类获得更多权限，这也是非特权用户装 seccomp 过滤的前提；
//   - seccomp(SECCOMP_SET_MODE_FILTER)：下列四个系统调用一律返回 EPERM——ptrace、process_vm_readv、
//     process_vm_writev、pidfd_getfd。其余系统调用不限制。
//
// 过滤装在进程上，exec 之后仍然有效，并且被它启动的所有子进程继承。
//
// 用法是子命令 `ohpcd-runner seal --status-fd 3 -- <命令> [参数…]`（见 Command）。Runner 那边读状态管道上的握手：
// 先收到「已装好」才算这一步带着过滤在跑；收到「失败」与原因、管道提前关闭或超时，都算没装上。
//
// 只支持 Linux 的 arm64 与 x86_64；别的平台、别的指令集一律按「不支持」处理，由调用方决定怎么办
// （工作目录后端的办法是照原方式重新启动这一步，并留下提醒）。
//
// 这里只用标准库：seccomp 的过滤程序按 BPF 指令的格式手工拼出来（结构同套接字过滤用的 SockFilter）。
package seal

import (
	"errors"
	"fmt"
	"strings"
)

// ErrUnsupported：本平台或本指令集不支持系统调用过滤。
var ErrUnsupported = errors.New("本平台不支持作业进程的系统调用过滤（只在 Linux 的 arm64 与 x86_64 上可用）")

// InnerArg 是 `seal` 重新以自身为程序启动时用的内部子命令（见 Command）。
const InnerArg = "seal-inner"

// 状态管道上的握手：一个字节，后面可以跟一行文字。
const (
	// Installed：过滤已装好，紧接着就执行目标命令。
	Installed byte = '+'
	// Failed：没装上。后面跟原因（一行，不超过 ReasonMax 个字符），目标命令不会执行。
	Failed byte = '-'
	// ReasonMax 是失败原因的长度上限（按字符计）。
	ReasonMax = 200
	// DefaultStatusFD：状态管道写入端的缺省描述符编号。
	DefaultStatusFD = 3
)

// blockedCalls 是被禁止的四个系统调用，顺序固定：下面的规则表按这个顺序取系统调用号。
var blockedCalls = [4]string{"ptrace", "process_vm_readv", "process_vm_writev", "pidfd_getfd"}

// archSpec 是一种指令集的过滤规则：seccomp 看到的指令集标记，与四个被禁止的系统调用在这一种指令集上的调用号。
type archSpec struct {
	name string
	// arch 是 seccomp_data.arch 里该指令集的取值（AUDIT_ARCH_*）。指令集对不上的请求一律终止发起调用的线程。
	arch uint32
	// calls 与 blockedCalls 一一对应。
	calls [4]uint32
	// nrSeccomp 是 seccomp(2) 在这一种指令集上的调用号（arm64 277、x86_64 317）。Go 的 syscall 包在 amd64 上
	// 没有给出这个常量，所以记在规则表里。
	nrSeccomp uint32
	// nrMask：系统调用号里这些位只要有一位是 1，就直接终止发起调用的线程。x86_64 上用它挡住 x32 的调用号
	//（bit 30 置位），否则同一种调用换一个 ABI 就绕过去了。arm64 上是 0（没有这种写法）。
	nrMask uint32
}

// specs：支持的两种指令集。系统调用号见 Linux 的 arch/*/include/uapi/asm/unistd.h
// （arm64：ptrace 117、process_vm_readv 270、process_vm_writev 271、pidfd_getfd 438；
// x86_64：ptrace 101、process_vm_readv 310、process_vm_writev 311、pidfd_getfd 438）。
var specs = []archSpec{
	{name: "arm64", arch: 0xc00000b7, calls: [4]uint32{117, 270, 271, 438}, nrMask: 0, nrSeccomp: 277},
	{name: "x86_64", arch: 0xc000003e, calls: [4]uint32{101, 310, 311, 438}, nrMask: 0x40000000, nrSeccomp: 317},
}

// specFor 返回 goarch 的规则；不支持返回 false。
func specFor(goarch string) (archSpec, bool) {
	switch goarch {
	case "arm64":
		return specs[0], true
	case "amd64":
		return specs[1], true
	}
	return archSpec{}, false
}

/* ───────── 过滤程序 ───────── */

// BPF 指令的几个常量（Linux 的 linux/bpf_common.h、linux/seccomp.h）。指令的格式与套接字过滤用的一样。
const (
	bpfLD   = 0x00 // BPF_LD
	bpfW    = 0x00 // BPF_W
	bpfAbs  = 0x20 // BPF_ABS
	bpfJMP  = 0x05 // BPF_JMP
	bpfJEQ  = 0x10 // BPF_JEQ
	bpfJSET = 0x40 // BPF_JSET
	bpfK    = 0x00 // BPF_K
	bpfRET  = 0x06 // BPF_RET

	// seccomp_data 里两个字段的偏移：nr（系统调用号）与 arch（指令集标记）。
	offNR   = 0
	offArch = 4

	// retKill：终止发起调用的线程（SECCOMP_RET_KILL_THREAD）。没有用 SECCOMP_RET_KILL_PROCESS（终止整个进程）：
	// 它要 Linux 4.11 起才有，旧内核上整条过滤都装不上。多线程的程序被终止了一个线程之后其余的线程还在，
	// 进程要到作业步骤超时才由 Runner 结束；被拦住的调用本身没有执行。
	retKill    = 0x00000000
	retErrno   = 0x00050000 // SECCOMP_RET_ERRNO：返回 K 里的 errno
	retAllow   = 0x7fff0000 // SECCOMP_RET_ALLOW
	errnoEPERM = 1
)

// insn 是一条 BPF 指令（同 linux 的 sock_filter）。
type insn struct {
	code uint16
	jt   uint8 // 条件成立时跳过几条指令
	jf   uint8 // 条件不成立时跳过几条指令
	k    uint32
}

// program 生成一种指令集的过滤程序，共 11 条指令：
//
//	 0 取出 arch
//	 1 指令集不是预期的那一种 → 终止（跳到 9）
//	 2 取出系统调用号
//	 3 调用号里带有 nrMask 的位（x32 的调用号）→ 终止（跳到 9）
//	 4-7 调用号等于四个被禁止的调用之一 → 返回 EPERM（分别跳到 10）
//	 8 其余：放行
//	 9 终止发起调用的线程
//	10 返回 EPERM
func program(s archSpec) []insn {
	p := []insn{
		{code: bpfLD | bpfW | bpfAbs, k: offArch},                   // 0
		{code: bpfJMP | bpfJEQ | bpfK, jt: 0, jf: 7, k: s.arch},     // 1
		{code: bpfLD | bpfW | bpfAbs, k: offNR},                     // 2
		{code: bpfJMP | bpfJSET | bpfK, jt: 5, jf: 0, k: s.nrMask},  // 3
		{code: bpfJMP | bpfJEQ | bpfK, jt: 5, jf: 0, k: s.calls[0]}, // 4
		{code: bpfJMP | bpfJEQ | bpfK, jt: 4, jf: 0, k: s.calls[1]}, // 5
		{code: bpfJMP | bpfJEQ | bpfK, jt: 3, jf: 0, k: s.calls[2]}, // 6
		{code: bpfJMP | bpfJEQ | bpfK, jt: 2, jf: 0, k: s.calls[3]}, // 7
		{code: bpfRET | bpfK, k: retAllow},                          // 8
		{code: bpfRET | bpfK, k: retKill},                           // 9
		{code: bpfRET | bpfK, k: retErrno | errnoEPERM},             // 10
	}
	return p
}

// UnsupportedReason 是「不支持」时写进握手原因里的话。
func UnsupportedReason(goarch string) string {
	if _, ok := specFor(goarch); !ok {
		return fmt.Sprintf("本二进制的指令集是 %s，系统调用过滤只在 arm64 与 x86_64 上可用", goarch)
	}
	return ErrUnsupported.Error()
}

// clipReason 把原因截到 ReasonMax 个字符以内，并把回车、换行换成空格（握手里的原因只有一行）。
func clipReason(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	r := []rune(s)
	if len(r) > ReasonMax {
		r = append(r[:ReasonMax-1], '…')
	}
	return string(r)
}
