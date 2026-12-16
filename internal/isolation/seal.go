// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

// 工作目录后端的作业进程系统调用过滤（规则与握手见 internal/seal）。
//
// 每个作业步骤都先经 `ohpcd-runner seal` 启动：它在子进程里装上过滤、经状态管道报告「已装好」，然后才执行作业的命令。
// Runner 这边读到「已装好」就照常等它结束；读到「失败」与原因、管道提前关闭（对端退出了）或者等得太久，
// 就结束这个子进程，照原方式（不过滤）重新启动这一步，并在结果里带上 Unsealed 与原因——调用方据此留下提醒。

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/seal"
)

// sealHandshakeTimeout：等「已装好」的上限。正常情况下装过滤只要几毫秒；等到上限说明子进程卡住了。
const sealHandshakeTimeout = 10 * time.Second

// sealReasonMax：握手里读到的原因最多留这么多字节（seal 那边自己限制在 200 个字符以内）。
const sealReasonMax = 1024

// SetSeal 配置这个后端要不要给作业步骤装系统调用过滤。program 是 ohpcd-runner 自己的可执行文件路径（空 = 不装），
// noSeal 是关闭开关（OHPCD_RUNNER_NO_SEAL=1）。主程序在选定后端之后调用。
func (b *WorkspaceBackend) SetSeal(program string, noSeal bool) {
	b.sealProgram, b.noSeal = program, noSeal
}

// noSealReason：开关 OHPCD_RUNNER_NO_SEAL=1 关闭了系统调用过滤时，每一步的结果里带的原因。
const noSealReason = "开关 OHPCD_RUNNER_NO_SEAL=1 关闭了系统调用过滤"

// unsealedReason：这一步在启动之前就已经确定不带系统调用过滤运行时，返回原因（开关关闭，或者本平台的指令集 / 内核
// 不支持），调用方据此留下提醒。返回空串 = 启动之前没有这样的原因：要么经 seal 子命令启动（见 sealsSteps），要么是
// 没有接入 seal 的后端（sealProgram 为空）或声明了不装过滤的运行（RunSpec.NoSeal）——那两种不算「没带过滤运行」。
func (b *WorkspaceBackend) unsealedReason(spec RunSpec) string {
	if spec.NoSeal || b.sealProgram == "" {
		return ""
	}
	switch {
	case b.noSeal:
		return noSealReason
	case !seal.Supported():
		return "本平台不支持系统调用过滤：" + seal.UnsupportedReason(runtime.GOARCH)
	}
	return ""
}

// sealsSteps：这一次执行是不是经 `ohpcd-runner seal` 启动——给了 seal 子命令所在的程序、开关没关、这一次没有声明
// 不装（外部执行器的处理程序）、并且本平台支持。四个都成立才装过滤；否则照原方式启动（带不带提醒看 unsealedReason）。
func (b *WorkspaceBackend) sealsSteps(spec RunSpec) bool {
	return b.sealProgram != "" && !b.noSeal && !spec.NoSeal && seal.Supported()
}

// SealState 是自评时看到的过滤状态，给 self-check 看。
func (b *WorkspaceBackend) SealState() string {
	switch {
	case b.sealProgram == "":
		return "off"
	case b.noSeal:
		return "disabled"
	case !seal.Supported():
		return "unsupported"
	}
	return "on"
}

// waitSealed 读子进程经状态管道交来的握手。p 是这个子进程（超时的时候由调用方结束它）。
// ok 为 false 时 reason 说明没装上的原因。
func waitSealed(r *os.File, p *os.Process) (reason string, ok bool) {
	type reply struct {
		first byte
		rest  []byte
		err   error
	}
	got := make(chan reply, 1)
	go func() {
		var one [1]byte
		if _, err := io.ReadFull(r, one[:]); err != nil {
			got <- reply{err: err}
			return
		}
		rest, _ := io.ReadAll(io.LimitReader(r, sealReasonMax))
		got <- reply{first: one[0], rest: rest}
	}()
	timer := time.NewTimer(sealHandshakeTimeout)
	defer timer.Stop()
	select {
	case rep := <-got:
		switch {
		case rep.err != nil:
			// 一个字节都没读到，管道就关了：seal 进程没能启动，或者启动后没写握手就退出了
			return fmt.Sprintf("seal 进程没有报告握手就结束了（%v）", rep.err), false
		case rep.first == seal.Installed:
			return "", true
		default:
			// 「失败」与一行原因（写法不对也按失败处理）
			return "seal 子命令：" + clipRunes(string(trimSpaceBytes(rep.rest)), 300), false
		}
	case <-timer.C:
		// 读端留给那个协程去收尾（子进程结束后它自然返回）；这里不能再读它
		return fmt.Sprintf("等系统调用过滤装好超过 %s", sealHandshakeTimeout), false
	}
}

func trimSpaceBytes(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && isSpaceByte(b[start]) {
		start++
	}
	for end > start && isSpaceByte(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isSpaceByte(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

// clipRunes 把 s 截到 n 个字符以内（超出的末尾换成 …）。
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
