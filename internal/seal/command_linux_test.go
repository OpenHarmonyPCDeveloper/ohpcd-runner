// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package seal

// 这个文件里的用例直接在本测试进程里调用 seal 子命令的入口（Command、Inner）和状态描述符上的几个函数：不重新启动自身、
// 不装过滤，所以它们的执行都记在本进程的覆盖结果里。三条约束决定了下面的写法：
//
//   - Command 在参数合法时会真的以自身为程序重新启动，exec 成功之后本进程就不存在了。要让它走到那一步又回到这里，
//     用例先把一个环境变量撑得过大：execve 对单个参数（环境变量也算一个）有长度上限，超了就失败，Command 于是走
//     「无法重新启动自身」那条路返回。
//   - Inner 装过滤是真的装，装上就撤不掉。所以这里只让它走到「没有给出要执行的命令」就返回，不去碰 install
//     （真正装过滤的验证在 install_linux_test.go 的子进程里做）。
//   - 调用 Command / Inner 时，缺省的 DefaultStatusFD 号描述符（也就是 3 号）可能被写进握手。测试进程的 3 号上是什么
//     并不确定，所以每一次调用都先把这个编号换成自己建的管道（withDescriptorNumber），用完恢复。

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

/* ───────── 管道与描述符 ───────── */

// pipeForTest 建一条管道，测试结束时两端都关掉。
func pipeForTest(t *testing.T) (r *os.File, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("建管道：%v", err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	return r, w
}

// dupWriteEnd 把 w 的描述符复制一份，交给被测代码的只是这个编号（它可能把这个编号关掉），w 本身仍在测试手里。
func dupWriteEnd(t *testing.T, w *os.File) int {
	t.Helper()
	fd, err := syscall.Dup(int(w.Fd()))
	if err != nil {
		t.Fatalf("复制管道的写端：%v", err)
	}
	return fd
}

// releaseFD 交还 dupWriteEnd 给出的编号；被测代码已经把它关掉时这里得到 EBADF，是预期的。
// 必须紧跟在被测代码之后调用：编号一空出来就可能被后来打开的文件占用，不能拖到测试结束再关。
func releaseFD(fd int) {
	_ = syscall.Close(fd)
}

// readPipe 读出 r 上的全部内容，直到文件结束（最多等 5 秒）。一直等不到文件结束说明写端还开着，按失败处理。
func readPipe(t *testing.T, r *os.File) []byte {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	got := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(r)
		got <- result{data, err}
	}()
	select {
	case res := <-got:
		if res.err != nil {
			t.Fatalf("读管道：%v", res.err)
		}
		return res.data
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒内没有读到文件结束：管道的写端还开着")
	}
	return nil
}

// withDescriptorNumber 让描述符编号 n 在 run 运行期间指向 w；run 返回（包括用例中途失败）后，n 号恢复成原来的样子。
// 给 0、1、2 号时，run 期间标准输入、输出、错误就是这个管道，往它们里面写的东西都落进管道，不会混进测试输出。
func withDescriptorNumber(t *testing.T, n int, w *os.File, run func()) {
	t.Helper()
	if n < 0 {
		t.Fatalf("描述符编号不能是 %d", n)
	}
	// 原来（如果有）占着 n 号的描述符先复制一份留底；EBADF 表示 n 号没有被占用
	saved, err := syscall.Dup(n)
	if err != nil && err != syscall.EBADF {
		t.Fatalf("复制 %d 号描述符：%v", n, err)
	}
	hadOriginal := err == nil
	if hadOriginal {
		defer syscall.Close(saved)
	}
	// Dup3 不带标志，相当于 dup2：n 号原来开着的话先隐式关掉
	if err := syscall.Dup3(int(w.Fd()), n, 0); err != nil {
		t.Fatalf("把管道的写端放到 %d 号：%v", n, err)
	}
	defer func() {
		_ = syscall.Close(n)
		if hadOriginal {
			_ = syscall.Dup3(saved, n, 0)
		}
	}()
	run()
}

// handshakeFrom 建一条状态管道，把写端的编号交给 run（run 把它当作 --status-fd 的取值）。run 返回后交还这个编号、
// 关掉测试手里的写端，读出管道里的全部内容——也就是被测代码写上来的握手。
func handshakeFrom(t *testing.T, run func(statusFD int)) []byte {
	t.Helper()
	r, w := pipeForTest(t)
	fd := dupWriteEnd(t, w)
	run(fd)
	releaseFD(fd)
	_ = w.Close()
	return readPipe(t, r)
}

// handshakeOnDefaultDescriptor 让缺省的 DefaultStatusFD 号描述符在 run 运行期间是一条管道的写端，读出上面写来的握手。
func handshakeOnDefaultDescriptor(t *testing.T, run func()) []byte {
	t.Helper()
	r, w := pipeForTest(t)
	withDescriptorNumber(t, DefaultStatusFD, w, run)
	_ = w.Close()
	return readPipe(t, r)
}

// assertStillUnsealed：本测试进程现在没有带着过滤，也没有 no_new_privs。带着的话「没有去装过滤」的结论就不成立。
func assertStillUnsealed(t *testing.T) {
	t.Helper()
	if s, n := procStatus("Seccomp"), procStatus("NoNewPrivs"); s != "0" || n != "0" {
		t.Fatalf("本测试进程已经带着过滤或 no_new_privs（Seccomp=%s NoNewPrivs=%s），看不出「有没有装」", s, n)
	}
}

/* ───────── seal 子命令：参数 ───────── */

// TestCommandUsageErrors：参数不对、没有给出要执行的命令——退出码 2，「失败」与原因写进状态管道（缺省的
// DefaultStatusFD 号描述符），stderr 上说明用法。这些情形都不会去重新启动自身。
func TestCommandUsageErrors(t *testing.T) {
	const usage = "用法：ohpcd-runner seal [--status-fd 编号] -- <命令> [参数…]"
	cases := []struct {
		name   string
		args   []string
		reason string // 握手里应有的原因
		flag   string // 参数不对的原因里应点出的选项；没有命令时为空
		stderr string // stderr 上那句说明的后半句
	}{
		{"不认识的选项", []string{"--bogus"}, "seal 子命令的参数不对", "bogus", "参数不对"},
		{"选项后面缺了值", []string{"--status-fd"}, "seal 子命令的参数不对", "status-fd", "参数不对"},
		{"描述符编号不是整数", []string{"--status-fd", "x"}, "seal 子命令的参数不对", "status-fd", "参数不对"},
		{"什么参数都没有", nil, "seal 子命令没有给出要执行的命令", "", "没有给出要执行的命令"},
		{"只有 --", []string{"--"}, "seal 子命令没有给出要执行的命令", "", "没有给出要执行的命令"},
		{"命令是空字符串", []string{"--", ""}, "seal 子命令没有给出要执行的命令", "", "没有给出要执行的命令"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stderr bytes.Buffer
			var code int
			got := handshakeOnDefaultDescriptor(t, func() {
				code = Command(c.args, &stderr)
			})
			if code != 2 {
				t.Errorf("退出码应为 2，实际 %d", code)
			}
			if want := string(Failed) + c.reason; !bytes.HasPrefix(got, []byte(want)) || !bytes.HasSuffix(got, []byte("\n")) {
				t.Errorf("状态管道里应以「失败」与「%s」开头、以换行结束，实际 %q", c.reason, got)
			}
			if c.flag != "" && !bytes.Contains(got, []byte(c.flag)) {
				t.Errorf("参数不对的原因里应点出选项 %s，实际 %q", c.flag, got)
			}
			if want := "ohpcd-runner seal: " + c.stderr + "。" + usage + "\n"; stderr.String() != want {
				t.Errorf("stderr 应为 %q，实际 %q", want, stderr.String())
			}
		})
	}
}

// TestCommandReportsEarlyFailuresToGivenDescriptor：执行目标命令之前的几种失败——参数不对、没有给出要执行的命令、
// 无法重新启动自身——「失败」与原因写到 --status-fd 给的描述符上，缺省的 DefaultStatusFD 号上没有握手。
func TestCommandReportsEarlyFailuresToGivenDescriptor(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		reason string
		code   int
	}{
		{"参数不对", []string{"--bogus"}, "seal 子命令的参数不对", 2},
		{"只给了选项", nil, "seal 子命令没有给出要执行的命令", 2},
		{"无法重新启动自身", []string{"--", "/bin/true"}, "无法重新启动自身", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.code == 1 {
				t.Setenv("OHPCD_SEAL_TEST_OVERSIZED", strings.Repeat("x", 4<<20)) // 让重新启动失败，见下一个用例
			}
			var given []byte
			var code int
			onDefault := handshakeOnDefaultDescriptor(t, func() {
				given = handshakeFrom(t, func(fd int) {
					code = Command(append([]string{"--status-fd", strconv.Itoa(fd)}, c.args...), io.Discard)
				})
			})
			if code != c.code {
				t.Errorf("退出码应为 %d，实际 %d", c.code, code)
			}
			if !bytes.HasPrefix(given, []byte(string(Failed)+c.reason)) {
				t.Errorf("握手应写到 --status-fd 给的描述符，实际 %q", given)
			}
			if len(onDefault) != 0 {
				t.Errorf("缺省的 %d 号描述符上不应有握手，实际 %q", DefaultStatusFD, onDefault)
			}
		})
	}
}

// TestCommandFallsBackToDefaultDescriptor：--status-fd 的编号写得不对时，不知道该写哪个编号，失败原因写回缺省的
// DefaultStatusFD 号描述符。
func TestCommandFallsBackToDefaultDescriptor(t *testing.T) {
	var code int
	got := handshakeOnDefaultDescriptor(t, func() {
		code = Command([]string{"--status-fd", "x", "--bogus"}, io.Discard)
	})
	if code != 2 {
		t.Errorf("退出码应为 2，实际 %d", code)
	}
	if !bytes.HasPrefix(got, []byte(string(Failed)+"seal 子命令的参数不对")) {
		t.Errorf("握手应写到缺省的 %d 号描述符，实际 %q", DefaultStatusFD, got)
	}
}

// TestCommandReportsFailureToRestartItself：重新启动自身失败时（这里让一个环境变量超过 execve 的长度上限来制造失败），
// 不执行目标命令，退出码 1；「失败」与原因交给状态管道，stderr 上也留一份。
//
// 如果 exec 意外地成功了，本进程会被替换掉，整个测试运行以失败告终——不会悄悄通过。
func TestCommandReportsFailureToRestartItself(t *testing.T) {
	t.Setenv("OHPCD_SEAL_TEST_OVERSIZED", strings.Repeat("x", 4<<20))
	var stderr bytes.Buffer
	var code int
	got := handshakeOnDefaultDescriptor(t, func() {
		code = Command([]string{"--", "/bin/true"}, &stderr)
	})
	want := "无法重新启动自身：" + syscall.E2BIG.Error()
	if code != 1 {
		t.Errorf("退出码应为 1，实际 %d", code)
	}
	if string(got) != string(Failed)+want+"\n" {
		t.Errorf("状态管道里应为「失败」与原因，实际 %q", got)
	}
	if stderr.String() != "ohpcd-runner seal: "+want+"\n" {
		t.Errorf("stderr 上应有原因，实际 %q", stderr.String())
	}
}

/* ───────── seal-inner：参数 ───────── */

// TestInnerUsageErrors：seal-inner 的参数不对——退出码 2，「失败」与原因写到缺省的 DefaultStatusFD 号描述符。
func TestInnerUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		flag string // 原因里应点出的选项
	}{
		{"不认识的选项", []string{"--bogus"}, "bogus"},
		{"选项后面缺了值", []string{"--status-fd"}, "status-fd"},
		{"描述符编号不是整数", []string{"--status-fd", "x"}, "status-fd"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var code int
			got := handshakeOnDefaultDescriptor(t, func() {
				code = Inner(c.args)
			})
			if code != 2 {
				t.Errorf("退出码应为 2，实际 %d", code)
			}
			if !bytes.HasPrefix(got, []byte(string(Failed)+"seal-inner 的参数不对")) || !bytes.Contains(got, []byte(c.flag)) {
				t.Errorf("状态管道里应是「失败」与点出 %s 的原因，实际 %q", c.flag, got)
			}
		})
	}
}

// TestInnerUsageErrorGoesToGivenDescriptor：--status-fd 给了别的编号时，参数不对的失败原因写到那个编号上，
// 缺省的 DefaultStatusFD 号上什么都没有。
func TestInnerUsageErrorGoesToGivenDescriptor(t *testing.T) {
	var given []byte
	onDefault := handshakeOnDefaultDescriptor(t, func() {
		given = handshakeFrom(t, func(fd int) {
			Inner([]string{"--status-fd", strconv.Itoa(fd), "--bogus"})
		})
	})
	if !bytes.HasPrefix(given, []byte(string(Failed)+"seal-inner 的参数不对")) {
		t.Errorf("参数不对时握手应写到 --status-fd 给的描述符，实际 %q", given)
	}
	if len(onDefault) != 0 {
		t.Errorf("缺省的 %d 号描述符上不应有东西，实际 %q", DefaultStatusFD, onDefault)
	}
}

// TestInnerRefusesWithoutArguments：什么参数都没有——没有要执行的命令，也就不去装过滤：退出码 1，
// 「失败」与原因写到缺省的 DefaultStatusFD 号描述符。
func TestInnerRefusesWithoutArguments(t *testing.T) {
	assertStillUnsealed(t)
	var code int
	got := handshakeOnDefaultDescriptor(t, func() {
		code = Inner(nil)
	})
	if code != 1 || string(got) != string(Failed)+"没有给出要执行的命令\n" {
		t.Errorf("应退出 1 并在 %d 号描述符上写出「失败」与原因，实际退出码 %d、管道里 %q", DefaultStatusFD, code, got)
	}
	assertStillUnsealed(t)
}

// TestInnerRefusesWithoutCommand：给了 --status-fd（有没有 -- 都一样）但没有命令——不装过滤、什么都不执行，退出码 1，
// 「失败」与原因写到 --status-fd 给的描述符。
func TestInnerRefusesWithoutCommand(t *testing.T) {
	assertStillUnsealed(t)
	cases := []struct {
		name string
		args func(statusFD int) []string
	}{
		{"只给了 --status-fd", func(fd int) []string { return []string{"--status-fd", strconv.Itoa(fd)} }},
		{"-- 后面没有命令", func(fd int) []string { return []string{"--status-fd", strconv.Itoa(fd), "--"} }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assertStillUnsealed(t)
			var code int
			got := handshakeFrom(t, func(fd int) {
				code = Inner(c.args(fd))
			})
			if code != 1 || string(got) != string(Failed)+"没有给出要执行的命令\n" {
				t.Errorf("应退出 1 并写出「失败」与原因，实际退出码 %d、管道里 %q", code, got)
			}
			assertStillUnsealed(t)
		})
	}
}

// TestInnerRefusesStandardStreamsAsStatus：--status-fd 给的是标准输入、标准输出、标准错误或负数时，握手写不出去
// （这些描述符上什么都没有出现），目标命令照样不执行，退出码 1。
func TestInnerRefusesStandardStreamsAsStatus(t *testing.T) {
	for _, n := range []int{-1, 0, 1, 2} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			assertStillUnsealed(t)
			var code int
			run := func() {
				code = Inner([]string{"--status-fd", strconv.Itoa(n)})
			}
			if n >= 0 {
				r, w := pipeForTest(t)
				withDescriptorNumber(t, n, w, run)
				_ = w.Close()
				if got := readPipe(t, r); len(got) != 0 {
					t.Errorf("--status-fd %d：不应往这个描述符写握手，实际 %q", n, got)
				}
			} else {
				run()
			}
			if code != 1 {
				t.Errorf("--status-fd %d：没有命令应退出 1，实际 %d", n, code)
			}
			assertStillUnsealed(t)
		})
	}
}

/* ───────── 状态描述符 ───────── */

// TestWriteStatusRejectsStandardStreams：标准输入、输出、错误与负数不能当状态管道，返回的错误里说明了原因；
// 这些描述符上什么都没有写。
func TestWriteStatusRejectsStandardStreams(t *testing.T) {
	for _, fd := range []int{0, 1, 2} {
		r, w := pipeForTest(t)
		var err error
		withDescriptorNumber(t, fd, w, func() {
			err = writeStatus(fd, []byte("+"))
		})
		_ = w.Close()
		if err == nil || !strings.Contains(err.Error(), "描述符编号不对") {
			t.Errorf("描述符 %d：应返回「描述符编号不对」，实际 %v", fd, err)
		}
		if got := readPipe(t, r); len(got) != 0 {
			t.Errorf("描述符 %d：不应写进去任何东西，实际 %q", fd, got)
		}
	}
	if err := writeStatus(-1, []byte("+")); err == nil || !strings.Contains(err.Error(), "描述符编号不对") {
		t.Errorf("描述符 -1：应返回「描述符编号不对」，实际 %v", err)
	}
}

// TestWriteStatusWritesAndKeepsDescriptor：写进去的内容原样出现在读端，可以接着再写；写不会关掉描述符
// （关不关由 closeStatus 决定）。
func TestWriteStatusWritesAndKeepsDescriptor(t *testing.T) {
	r, w := pipeForTest(t)
	fd := dupWriteEnd(t, w)
	if err := writeStatus(fd, []byte("ab")); err != nil {
		t.Fatalf("第一次写：%v", err)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		t.Fatalf("写握手之后描述符 %d 应当还开着：%v", fd, err)
	}
	if err := writeStatus(fd, []byte("cd")); err != nil {
		t.Fatalf("第二次写：%v", err)
	}
	releaseFD(fd)
	_ = w.Close()
	if got := readPipe(t, r); string(got) != "abcd" {
		t.Errorf("读端应读到 %q，实际 %q", "abcd", got)
	}
}

// TestWriteStatusReportsUnwritableDescriptor：给出的编号不是一个能写的写入端（这里给的是管道的读端）时返回错误。
func TestWriteStatusReportsUnwritableDescriptor(t *testing.T) {
	r, w := pipeForTest(t)
	defer w.Close()
	if err := writeStatus(int(r.Fd()), []byte("+")); !errors.Is(err, syscall.EBADF) {
		t.Errorf("往管道的读端写应返回 EBADF，实际 %v", err)
	}
}

// TestStatusPipeWriteAndClose：statusPipe 把握手写到给定的编号；close 关掉这个编号；再关一次也不出事（描述符已经不在了）。
func TestStatusPipeWriteAndClose(t *testing.T) {
	r, w := pipeForTest(t)
	p := statusPipe{fd: dupWriteEnd(t, w)}
	if err := p.write([]byte("+")); err != nil {
		t.Fatalf("写握手：%v", err)
	}
	p.close()
	var st syscall.Stat_t
	if err := syscall.Fstat(p.fd, &st); err == nil {
		t.Fatalf("close 之后描述符 %d 应当已经关掉", p.fd)
	}
	p.close()
	releaseFD(p.fd)
	_ = w.Close()
	if got := readPipe(t, r); string(got) != "+" {
		t.Errorf("读端应只读到「已装好」，实际 %q", got)
	}
}

// TestRunInnerHandshakeOnRealPipe：拿真正的状态管道走一遍成功的顺序——装好、写「已装好」、关掉写入端、才执行目标命令。
// 执行目标命令的那一刻：读端上只有一个「已装好」，写入端已经关掉（目标命令拿不到它）。
func TestRunInnerHandshakeOnRealPipe(t *testing.T) {
	r, w := pipeForTest(t)
	fd := dupWriteEnd(t, w)
	ran := false
	code := runInner(okInstall, func(argv []string) error {
		ran = true
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err == nil {
			t.Error("执行目标命令时状态管道的写入端应当已经关掉")
		}
		_ = w.Close()
		if got := readPipe(t, r); string(got) != string(Installed) {
			t.Errorf("读端应只读到「已装好」，实际 %q", got)
		}
		return nil
	}, statusPipe{fd}, []string{"/bin/true"}, io.Discard)
	releaseFD(fd)
	if code != 0 || !ran {
		t.Errorf("应返回 0 并执行过目标命令，实际 code=%d ran=%v", code, ran)
	}
}

// TestRunInnerFailureOnRealPipe：装不上时——「失败」与原因在管道里，目标命令没有执行；这条路径上写入端没有被交出去，
// 也就没有被关掉。
func TestRunInnerFailureOnRealPipe(t *testing.T) {
	r, w := pipeForTest(t)
	fd := dupWriteEnd(t, w)
	var stderr bytes.Buffer
	ran := false
	code := runInner(failInstall, func([]string) error { ran = true; return nil }, statusPipe{fd}, []string{"/bin/true"}, &stderr)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		t.Errorf("装不上时不应关掉状态管道的写入端：%v", err)
	}
	releaseFD(fd)
	_ = w.Close()
	got := readPipe(t, r)
	if code != 1 || ran {
		t.Errorf("应退出 1 且不执行目标命令，实际 code=%d ran=%v", code, ran)
	}
	if string(got) != string(Failed)+failInstall().Error()+"\n" {
		t.Errorf("管道里应是「失败」与原因，实际 %q", got)
	}
	if stderr.Len() != 0 {
		t.Errorf("这条路径上 stderr 上不应有东西，实际 %q", stderr.String())
	}
}
