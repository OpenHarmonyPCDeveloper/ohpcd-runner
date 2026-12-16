// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package seal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

/* ───────── 过滤规则：用一个小解释器逐条指令核对 ─────────
 *
 * seccomp 把每次系统调用的信息装在 struct seccomp_data 里交给过滤程序（一段 BPF）。下面按 linux/seccomp.h 的布局
 * 把它摆成字节，再按 BPF 的语义把过滤程序从头执行一遍，看它交回的是什么。
 */

// seccompData 是 struct seccomp_data 的布局：系统调用号、指令集标记、指令指针、六个参数。
type seccompData struct {
	nr   uint32
	arch uint32
	ip   uint64
	args [6]uint64
}

// auditArch：两种指令集在 seccomp_data.arch 里的取值（AUDIT_ARCH_AARCH64 / AUDIT_ARCH_X86_64），以及一个不该出现的。
const (
	auditArchArm64 = 0xc00000b7
	auditArchX86   = 0xc000003e
	auditArchI386  = 0x40000003
)

// eval 把过滤程序 p 在 d 上执行一遍，返回它交回的值（SECCOMP_RET_*）。
func eval(t *testing.T, p []insn, d seccompData) uint32 {
	t.Helper()
	var raw bytes.Buffer
	if err := binary.Write(&raw, binary.LittleEndian, d); err != nil {
		t.Fatalf("摆 seccomp_data：%v", err)
	}
	mem := raw.Bytes()
	var acc uint32
	for pc, steps := 0, 0; steps < 64; steps++ {
		if pc >= len(p) {
			t.Fatalf("程序在 %d 处跑出了范围（共 %d 条）", pc, len(p))
		}
		in := p[pc]
		switch in.code {
		case bpfLD | bpfW | bpfAbs: // 取出一个 32 位的字
			if int(in.k)+4 > len(mem) {
				t.Fatalf("第 %d 条：取数的位置 %d 超出了 seccomp_data", pc, in.k)
			}
			acc = binary.LittleEndian.Uint32(mem[in.k : in.k+4])
			pc++
		case bpfJMP | bpfJEQ | bpfK: // 等于 K？
			if acc == in.k {
				pc += 1 + int(in.jt)
			} else {
				pc += 1 + int(in.jf)
			}
		case bpfJMP | bpfJSET | bpfK: // 与 K 有共同的位？
			if acc&in.k != 0 {
				pc += 1 + int(in.jt)
			} else {
				pc += 1 + int(in.jf)
			}
		case bpfRET | bpfK: // 交回 K
			return in.k
		default:
			t.Fatalf("第 %d 条：不是预期的指令（code=%#04x）", pc, in.code)
		}
	}
	t.Fatal("程序没有在 64 步之内结束")
	return 0
}

// 交回的值（linux/seccomp.h 的 SECCOMP_RET_*）
const (
	retKillProcess    = 0x00000000 // SECCOMP_RET_KILL_THREAD：终止这个线程
	retErrnoNotPermit = 0x00050001 // SECCOMP_RET_ERRNO | EPERM：返回「不允许」
	retAllowed        = 0x7fff0000 // SECCOMP_RET_ALLOW
)

// syscallSample 是一次系统调用的样本：名字、调用号、应得的结果。
type syscallSample struct {
	name string
	nr   uint32
	want uint32
}

// samplesFor：一种指令集上的样本。四个被禁止的调用必须得到「不允许」；别的调用（读写文件、起进程、内存、
// pidfd_open 这类相邻的调用）必须放行。
func samplesFor(calls [4]uint32, read, write, openat, execve, clone, mmap, pidfdOpen uint32, x32 uint32) []syscallSample {
	s := []syscallSample{
		{"ptrace", calls[0], retErrnoNotPermit},
		{"process_vm_readv", calls[1], retErrnoNotPermit},
		{"process_vm_writev", calls[2], retErrnoNotPermit},
		{"pidfd_getfd", calls[3], retErrnoNotPermit},
		{"read", read, retAllowed},
		{"write", write, retAllowed},
		{"openat", openat, retAllowed},
		{"execve", execve, retAllowed},
		{"clone", clone, retAllowed},
		{"mmap", mmap, retAllowed},
		{"pidfd_open", pidfdOpen, retAllowed},
	}
	if x32 != 0 {
		s = append(s,
			syscallSample{"x32 的 read", x32 | 0, retKillProcess},
			syscallSample{"x32 的 ptrace", x32 | calls[0], retKillProcess},
			syscallSample{"x32 的 pidfd_getfd", x32 | calls[3], retKillProcess},
		)
	}
	return s
}

// TestFilterRulesArm64：arm64 的规则——四个调用返回「不允许」，其余放行。
func TestFilterRulesArm64(t *testing.T) {
	s, ok := specFor("arm64")
	if !ok {
		t.Fatal("arm64 应当受支持")
	}
	p := program(s)
	// arm64 的调用号：read 63、write 64、openat 56、execve 221、clone 220、mmap 222、pidfd_open 434
	for _, c := range samplesFor(s.calls, 63, 64, 56, 221, 220, 222, 434, 0) {
		if got := eval(t, p, seccompData{nr: c.nr, arch: auditArchArm64}); got != c.want {
			t.Errorf("%s（%d）：交回 %#08x，应为 %#08x", c.name, c.nr, got, c.want)
		}
	}
}

// TestFilterRulesX86_64：x86_64 的规则——四个调用返回「不允许」，其余放行，x32 的调用号直接终止。
func TestFilterRulesX86_64(t *testing.T) {
	s, ok := specFor("amd64")
	if !ok {
		t.Fatal("x86_64 应当受支持")
	}
	p := program(s)
	// x86_64 的调用号：read 0、write 1、openat 257、execve 59、clone 56、mmap 9、pidfd_open 434
	for _, c := range samplesFor(s.calls, 0, 1, 257, 59, 56, 9, 434, 0x40000000) {
		if got := eval(t, p, seccompData{nr: c.nr, arch: auditArchX86}); got != c.want {
			t.Errorf("%s（%d）：交回 %#08x，应为 %#08x", c.name, c.nr, got, c.want)
		}
	}
}

// TestFilterKillsOtherArch：指令集不是预期的哪一种时直接终止——哪怕系统调用本身是放行的那个。
func TestFilterKillsOtherArch(t *testing.T) {
	for _, goarch := range []string{"arm64", "amd64"} {
		s, _ := specFor(goarch)
		p := program(s)
		for _, arch := range []uint32{auditArchArm64, auditArchX86, auditArchI386} {
			for _, nr := range []uint32{0, 1, s.calls[0], s.calls[3], 0xffffffff, 0x40000000} {
				var want uint32 = retAllowed
				switch {
				case arch != s.arch:
					want = retKillProcess // 指令集不对：不管什么调用都终止
				case nr&s.nrMask != 0:
					want = retKillProcess // x32 的调用号
				case nr == s.calls[0] || nr == s.calls[3]:
					want = retErrnoNotPermit
				}
				if got := eval(t, p, seccompData{nr: nr, arch: arch}); got != want {
					t.Errorf("%s 的程序：arch=%#x nr=%#x 交回 %#08x，应为 %#08x", goarch, arch, nr, got, want)
				}
			}
		}
	}
}

// TestFilterIgnoresArguments：结果只看指令集与调用号，不看参数与指令指针。
func TestFilterIgnoresArguments(t *testing.T) {
	for _, goarch := range []string{"arm64", "amd64"} {
		s, _ := specFor(goarch)
		p := program(s)
		a := seccompData{nr: s.calls[1], arch: s.arch}
		b := a
		b.ip, b.args = 0xdeadbeefcafe, [6]uint64{1, 2, 3, 4, 5, 6}
		if eval(t, p, a) != eval(t, p, b) {
			t.Errorf("%s：参数不同，结果却不同", goarch)
		}
	}
}

// TestProgramInstructions 逐条核对程序的形状：先判断指令集、再取系统调用号、四个被禁止的号各跳到「返回 EPERM」、
// 其余放行，指令集不对与 x32 的调用号跳到「终止」。
func TestProgramInstructions(t *testing.T) {
	for _, goarch := range []string{"arm64", "amd64"} {
		s, _ := specFor(goarch)
		p := program(s)
		if len(p) != 11 {
			t.Fatalf("%s：程序应有 11 条指令，实际 %d 条", goarch, len(p))
		}
		const idxKill, idxErrno = 9, 10
		// 0：取出指令集标记
		if p[0].code != bpfLD|bpfW|bpfAbs || p[0].k != offArch {
			t.Errorf("%s：第 0 条应取出 arch（偏移 %d），实际 code=%#04x k=%d", goarch, offArch, p[0].code, p[0].k)
		}
		// 1：不是预期的指令集 → 终止
		if p[1].code != bpfJMP|bpfJEQ|bpfK || p[1].k != s.arch || int(p[1].jf) != idxKill-2 || p[1].jt != 0 {
			t.Errorf("%s：第 1 条应是比较指令集（成立往下走，不成立跳到终止），实际 %+v", goarch, p[1])
		}
		// 2：取出系统调用号
		if p[2].code != bpfLD|bpfW|bpfAbs || p[2].k != offNR {
			t.Errorf("%s：第 2 条应取出系统调用号（偏移 %d），实际 %+v", goarch, offNR, p[2])
		}
		// 3：调用号里带有不该有的位 → 终止
		if p[3].code != bpfJMP|bpfJSET|bpfK || p[3].k != s.nrMask || int(p[3].jt) != idxKill-4 || p[3].jf != 0 {
			t.Errorf("%s：第 3 条应是检查 x32 的位（成立跳到终止），实际 %+v", goarch, p[3])
		}
		// 4-7：四个被禁止的调用，各跳到「返回 EPERM」
		for i := 0; i < 4; i++ {
			in := p[4+i]
			if in.code != bpfJMP|bpfJEQ|bpfK || in.k != s.calls[i] || int(in.jt) != idxErrno-(4+i)-1 || in.jf != 0 {
				t.Errorf("%s：第 %d 条应是「调用号 == %s（%d）→ 返回 EPERM」，实际 %+v", goarch, 4+i, blockedCalls[i], s.calls[i], in)
			}
		}
		// 8：其余放行
		if p[8].code != bpfRET|bpfK || p[8].k != retAllow {
			t.Errorf("%s：第 8 条应是放行，实际 %+v", goarch, p[8])
		}
		// 9：终止进程
		if p[9].code != bpfRET|bpfK || p[9].k != retKill {
			t.Errorf("%s：第 9 条应是终止进程，实际 %+v", goarch, p[9])
		}
		// 10：返回 EPERM
		if p[10].code != bpfRET|bpfK || p[10].k != retErrno|errnoEPERM {
			t.Errorf("%s：第 10 条应是返回 EPERM，实际 %+v", goarch, p[10])
		}
	}
}

// TestSpecNumbers：规则表里的调用号与指令集标记就是约定的那几个。
func TestSpecNumbers(t *testing.T) {
	want := []struct {
		name      string
		arch      uint32
		nrs       [4]uint32
		nrMask    uint32
		nrSeccomp uint32
	}{
		{"arm64", 0xc00000b7, [4]uint32{117, 270, 271, 438}, 0, 277},
		{"x86_64", 0xc000003e, [4]uint32{101, 310, 311, 438}, 0x40000000, 317},
	}
	if len(specs) != len(want) {
		t.Fatalf("规则表应有 %d 种指令集，实际 %d 种", len(want), len(specs))
	}
	for i, w := range want {
		if specs[i].name != w.name || specs[i].arch != w.arch || specs[i].calls != w.nrs || specs[i].nrMask != w.nrMask || specs[i].nrSeccomp != w.nrSeccomp {
			t.Errorf("规则表第 %d 项：应为 %s arch=%#x 调用号 %v x32 位 %#x seccomp(2) %d，实际 %+v", i, w.name, w.arch, w.nrs, w.nrMask, w.nrSeccomp, specs[i])
		}
	}
	if blockedCalls != [4]string{"ptrace", "process_vm_readv", "process_vm_writev", "pidfd_getfd"} {
		t.Errorf("被禁止的调用应为约定的四个，实际 %v", blockedCalls)
	}
}

// TestSupportedOnlyOnLinuxArm64AndX86_64：别的指令集一律是「不支持」，并说明原因。
func TestSupportedOnlyOnLinuxArm64AndX86_64(t *testing.T) {
	for _, goarch := range []string{"arm64", "amd64"} {
		if _, ok := specFor(goarch); !ok {
			t.Errorf("%s 应当在规则表里", goarch)
		}
		reason := UnsupportedReason(goarch)
		if !strings.Contains(reason, "不支持") {
			t.Errorf("%s：不支持的原因应说明「不支持」，实际 %q", goarch, reason)
		}
	}
	for _, goarch := range []string{"386", "arm", "riscv64", "loong64", "mips64le"} {
		if _, ok := specFor(goarch); ok {
			t.Errorf("%s 不应在规则表里", goarch)
		}
		if reason := UnsupportedReason(goarch); !strings.Contains(reason, goarch) {
			t.Errorf("%s：不支持的原因应点明指令集，实际 %q", goarch, reason)
		}
	}
}

/* ───────── 握手与「装不上」的路径（不依赖内核） ───────── */

// memStatus 是内存里的状态出口：记下写进来的握手、是不是先关掉再执行目标命令。
type memStatus struct {
	buf      bytes.Buffer
	closed   bool
	writeErr error // 非空 = 写不出去（模拟管道已经断了）
}

func (m *memStatus) write(b []byte) error {
	if m.writeErr != nil {
		return m.writeErr
	}
	m.buf.Write(b)
	return nil
}
func (m *memStatus) close() { m.closed = true }

// okInstall / failInstall 是「装得上」「装不上」两种安装。
func okInstall() error { return nil }

func failInstall() error { return errors.New("模拟：内核不支持 seccomp") }

// TestRunInnerInstallsBeforeExec：装好 → 写「已装好」→ 关掉状态出口 → 才执行目标命令（参数原样）。
func TestRunInnerInstallsBeforeExec(t *testing.T) {
	st := &memStatus{}
	var got []string
	installed := false
	code := runInner(func() error { installed = true; return nil }, func(argv []string) error {
		if !installed {
			t.Error("还没有装过滤就执行了目标命令")
		}
		if st.buf.Len() == 0 || st.buf.Bytes()[0] != Installed {
			t.Errorf("执行目标命令之前应已写出「已装好」，实际写了 %q", st.buf.String())
		}
		if !st.closed {
			t.Error("执行目标命令之前应已关掉状态出口（目标命令不该拿到它）")
		}
		got = append(got, argv...)
		return nil
	}, st, []string{"/bin/sh", "-c", "echo hi"}, io.Discard)
	if code != 0 {
		t.Errorf("应返回 0，实际 %d", code)
	}
	if strings.Join(got, " ") != "/bin/sh -c echo hi" {
		t.Errorf("目标命令的参数应原样交过去，实际 %q", got)
	}
	if st.buf.String() != string(Installed) {
		t.Errorf("握手里只应有一个「已装好」字节，实际 %q", st.buf.String())
	}
}

// TestRunInnerFailsWithoutExec：装不上时不执行目标命令，写「失败」字节与一行原因，非零退出。
func TestRunInnerFailsWithoutExec(t *testing.T) {
	st := &memStatus{}
	ran := false
	var stderr bytes.Buffer
	code := runInner(failInstall, func([]string) error { ran = true; return nil }, st, []string{"/bin/echo", "x"}, &stderr)
	if ran {
		t.Error("装不上过滤时执行了目标命令")
	}
	if code == 0 {
		t.Errorf("装不上时应非零退出，实际 %d", code)
	}
	if st.buf.Len() == 0 || st.buf.Bytes()[0] != Failed {
		t.Fatalf("应写出「失败」字节，实际写了 %q", st.buf.String())
	}
	reason := strings.TrimSuffix(st.buf.String()[1:], "\n")
	if !strings.Contains(reason, "seccomp") {
		t.Errorf("原因里应有安装时给出的说明，实际 %q", reason)
	}
	if !strings.HasSuffix(st.buf.String(), "\n") {
		t.Errorf("握手应以换行结束，实际 %q", st.buf.String())
	}
	if strings.ContainsAny(reason, "\r\n") {
		t.Errorf("握手里的原因只能有一行，实际 %q", st.buf.String())
	}
	if st.closed {
		t.Error("这条路径上没有交出握手，不应把状态出口当成用完了")
	}
}

// TestRunInnerClipsReason：原因不超过 200 个字符（按字符计，不按字节），多行并成一行。
func TestRunInnerClipsReason(t *testing.T) {
	long := strings.Repeat("原因很长；", 100) + "\n第二行\n"
	st := &memStatus{}
	runInner(func() error { return errors.New(long) }, func([]string) error { return nil }, st, []string{"x"}, io.Discard)
	reason := strings.TrimSuffix(st.buf.String()[1:], "\n")
	if n := utf8.RuneCountInString(reason); n > ReasonMax {
		t.Errorf("原因应有不超过 %d 个字符，实际 %d 个", ReasonMax, n)
	}
	if strings.ContainsAny(reason, "\r\n") {
		t.Errorf("原因应只有一行，实际 %q", reason)
	}
	if !strings.Contains(reason, "…") {
		t.Errorf("截短之后末尾应有省略号，实际 %q", reason)
	}
}

// TestRunInnerRefusesWithoutCommand：没有给出目标命令时不执行任何东西，写「失败」。
func TestRunInnerRefusesWithoutCommand(t *testing.T) {
	st := &memStatus{}
	ran := false
	code := runInner(okInstall, func([]string) error { ran = true; return nil }, st, nil, io.Discard)
	if ran || code == 0 {
		t.Errorf("没有目标命令时不应执行任何东西、应非零退出，实际 ran=%v code=%d", ran, code)
	}
	if st.buf.Len() == 0 || st.buf.Bytes()[0] != Failed || !strings.Contains(st.buf.String(), "没有给出要执行的命令") {
		t.Errorf("应写出「失败」与原因，实际 %q", st.buf.String())
	}
}

// TestRunInnerDoesNotExecWhenStatusUnwritable：「已装好」写不出去时不执行目标命令——
// 否则 Runner 会以为没装上、照原方式再跑一遍，目标命令就跑了两遍。
func TestRunInnerDoesNotExecWhenStatusUnwritable(t *testing.T) {
	st := &memStatus{writeErr: errors.New("模拟：管道断了")}
	ran := false
	code := runInner(okInstall, func([]string) error { ran = true; return nil }, st, []string{"x"}, io.Discard)
	if ran {
		t.Error("握手交不出去时执行了目标命令")
	}
	if code == 0 {
		t.Errorf("应非零退出，实际 %d", code)
	}
}

// TestClipReason：按字符截短，回车与换行换成空格（握手里的原因只占一行）。
func TestClipReason(t *testing.T) {
	if got := clipReason("a\nb\r\nc"); got != "a b  c" {
		t.Errorf("回车与换行应换成空格，实际 %q", got)
	}
	got := clipReason(strings.Repeat("长", ReasonMax+5))
	if n := utf8.RuneCountInString(got); n != ReasonMax {
		t.Errorf("应截到 %d 个字符，实际 %d 个", ReasonMax, n)
	}
	if got := clipReason("短"); got != "短" {
		t.Errorf("不长的原因应原样保留，实际 %q", got)
	}
}

// TestClipReasonBoundary：长度正好是上限时不截短；多一个字符就截到上限，末尾换成省略号。
func TestClipReasonBoundary(t *testing.T) {
	exact := strings.Repeat("字", ReasonMax)
	if got := clipReason(exact); got != exact {
		t.Errorf("长度正好是 %d 个字符的原因应原样保留，实际 %q", ReasonMax, got)
	}
	got := clipReason(exact + "字")
	if n := utf8.RuneCountInString(got); n != ReasonMax {
		t.Errorf("超过上限的原因应截到 %d 个字符，实际 %d 个", ReasonMax, n)
	}
	// 多出的那一个字符换成省略号：省略号前面是原来的前 ReasonMax-1 个字符
	if kept := strings.TrimSuffix(got, "…"); !strings.HasSuffix(got, "…") || kept != strings.Repeat("字", ReasonMax-1) {
		t.Errorf("截短之后应保留前 %d 个字符再加省略号，实际 %q", ReasonMax-1, got)
	}
}

// TestRunInnerReportsTargetStartFailure：已经报告过「已装好」之后目标命令起不来——原因写进 stderr（作业日志里看得到），
// 非零退出；状态出口上仍然只有「已装好」这一个字节。
func TestRunInnerReportsTargetStartFailure(t *testing.T) {
	st := &memStatus{}
	boom := errors.New("fork/exec /bin/no-such-file: no such file or directory")
	var stderr bytes.Buffer
	attempted := false // 目标命令已经试着去执行了（是在启动它的那一步失败的）
	code := runInner(okInstall, func([]string) error { attempted = true; return boom }, st, []string{"/bin/no-such-file"}, &stderr)
	if code != 1 || !attempted {
		t.Errorf("目标命令起不来应退出 1，实际 code=%d attempted=%v", code, attempted)
	}
	if stderr.String() != "ohpcd-runner seal: 无法执行目标命令："+boom.Error()+"\n" {
		t.Errorf("stderr 上应有目标命令起不来的原因，实际 %q", stderr.String())
	}
	if st.buf.String() != string(Installed) {
		t.Errorf("状态出口上应只有「已装好」，实际 %q", st.buf.String())
	}
	if !st.closed {
		t.Error("执行目标命令之前应已关掉状态出口")
	}
}
