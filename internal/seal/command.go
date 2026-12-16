// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package seal

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// Supported：本平台能不能装系统调用过滤（Linux 的 arm64 与 x86_64）。
func Supported() bool {
	_, ok := specFor(runtime.GOARCH)
	return ok && supported
}

// Command 是子命令 `ohpcd-runner seal [--status-fd 编号] -- <命令> [参数…]`，返回值直接作为进程的退出码。
//
// 它不 fork：先以自身为程序重新启动一次（带上内部子命令 InnerArg），新的进程映像装上过滤，经状态管道报告「已装好」，
// 然后 exec 目标命令——对启动它的 Runner 来说，始终是同一个子进程。过滤装在进程上，exec 之后依然有效。
//
// status-fd 是状态管道写入端的描述符编号（缺省 3），由启动它的 Runner 创建并传进来。握手见包说明。
// 这个函数返回（而不是被 exec 替换掉）就说明没有执行目标命令：这时一定已经往状态管道写了「失败」与原因。
func Command(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("seal", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	statusFD := fs.Int("status-fd", DefaultStatusFD, "状态管道写入端的描述符编号")
	usage := "用法：ohpcd-runner seal [--status-fd 编号] -- <命令> [参数…]"
	// 用法错误同样经状态管道报告：启动它的 Runner 拿得到原因（否则只能按「对端没报告握手就结束了」处理）
	// 解析失败时也按 Runner 给的编号报告：从参数里把编号单独取出来
	status := statusPipe{statusFDOf(args)}
	if err := fs.Parse(args); err != nil {
		reportFailure(status, "seal 子命令的参数不对："+err.Error())
		fmt.Fprintln(stderr, "ohpcd-runner seal: 参数不对。"+usage)
		return 2
	}
	status.fd = *statusFD
	rest := fs.Args()
	if len(rest) == 0 || rest[0] == "" {
		reportFailure(status, "seal 子命令没有给出要执行的命令")
		fmt.Fprintln(stderr, "ohpcd-runner seal: 没有给出要执行的命令。"+usage)
		return 2
	}
	fail := func(reason string) int {
		// 装不上就不执行目标命令：把「失败」与原因交给启动它的 Runner，自己以非零退出
		reportFailure(status, reason)
		fmt.Fprintln(stderr, "ohpcd-runner seal: "+reason)
		return 1
	}
	if !Supported() {
		return fail(UnsupportedReason(runtime.GOARCH))
	}
	exe, err := os.Executable()
	if err != nil {
		return fail("找不到自己的可执行文件：" + err.Error())
	}
	// 以自身为程序重新启动：新的映像看到 InnerArg 就装过滤、报告握手、再 exec 目标命令。
	// 环境变量原样带过去（其中是 Runner 给这一步准备好的变量），不另外添加任何东西。
	argv := append([]string{exe, InnerArg, "--status-fd", strconv.Itoa(*statusFD), "--"}, rest...)
	if err := execSelf(exe, argv); err != nil {
		return fail("无法重新启动自身：" + err.Error())
	}
	return 1 // execSelf 只在失败时返回
}

// Inner 是内部子命令（seal-inner）的入口，参数在 InnerArg 之后。它只在 Command 重新启动自身之后出现，
// 平时不需要手工调用。没有可写的状态管道时什么都执行不了。
func Inner(args []string) int {
	fs := flag.NewFlagSet("seal-inner", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	statusFD := fs.Int("status-fd", DefaultStatusFD, "")
	status := statusPipe{statusFDOf(args)} // 解析失败时握手写到这个编号
	if err := fs.Parse(args); err != nil {
		reportFailure(status, "seal-inner 的参数不对："+err.Error())
		return 2
	}
	status.fd = *statusFD
	return runInner(install, execTarget, status, fs.Args(), os.Stderr)
}

// statusFDOf 从参数里找出 --status-fd 的编号，只看第一个「--」之前的参数。参数解析失败时用它决定失败原因写到哪：
// 解析失败的原因也要送到 Runner 指定的描述符上。编号找不到或不是整数时用缺省值。
func statusFDOf(args []string) int {
	for i, a := range args {
		var v string
		switch {
		case a == "--":
			return DefaultStatusFD
		case a == "--status-fd":
			if i+1 == len(args) {
				return DefaultStatusFD
			}
			v = args[i+1]
		case strings.HasPrefix(a, "--status-fd="):
			v = strings.TrimPrefix(a, "--status-fd=")
		default:
			continue
		}
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		return DefaultStatusFD
	}
	return DefaultStatusFD
}

// statusWriter 是握手的出口（生产上是状态管道的写入端 statusPipe；测试里换成内存里的）。
type statusWriter interface {
	write(b []byte) error
	close()
}

// statusPipe：状态管道的写入端，按描述符编号。
type statusPipe struct{ fd int }

func (p statusPipe) write(b []byte) error { return writeStatus(p.fd, b) }
func (p statusPipe) close()               { closeStatus(p.fd) }

// reportFailure 往状态出口写「失败」字节与一行原因（不超过 ReasonMax 个字符）。
func reportFailure(status statusWriter, reason string) {
	_ = status.write([]byte(string(Failed) + clipReason(reason) + "\n"))
}

// runInner：装过滤 → 经状态出口报告 → 执行目标命令。install / exec / status 当参数传，是为了「装不上」等几条路径
// 能在同一个进程里验证（真正执行目标命令的 execTarget 成功时不返回）。
//
// 顺序是有讲究的：装好之前不写「已装好」；写不出「已装好」就不执行目标命令——否则 Runner 会把一个没有过滤的
// 进程当成装好了的。状态出口用完就关掉：目标命令（作业步骤）不该拿到它。
func runInner(install func() error, exec func(argv []string) error, status statusWriter, argv []string, stderr io.Writer) int {
	if len(argv) == 0 {
		reportFailure(status, "没有给出要执行的命令")
		return 1
	}
	if err := install(); err != nil {
		// 装不上就不执行目标命令：把「失败」与原因交给启动它的 Runner，自己以非零退出
		reportFailure(status, err.Error())
		return 1
	}
	if err := status.write([]byte{Installed}); err != nil {
		// 握手交不出去：Runner 会当作没装上而照原方式重来，这里不能也把目标跑起来
		return 1
	}
	status.close()
	if err := exec(argv); err != nil {
		// 已经报告过「已装好」：Runner 把这个进程当成装好了的那一个。目标命令起不来时要让作业日志里看得到原因
		fmt.Fprintln(stderr, "ohpcd-runner seal: 无法执行目标命令："+err.Error())
		return 1
	}
	return 0
}

// writeStatus 往状态管道的写入端写握手。写入端不存在或已关闭都返回错误。
func writeStatus(fd int, b []byte) error {
	if fd < 3 {
		return errors.New("状态管道的描述符编号不对")
	}
	return writeFD(fd, b)
}

// closeStatus 关掉状态管道的写入端（描述符不存在就算了）。
func closeStatus(fd int) {
	if fd >= 3 {
		closeFD(fd)
	}
}
