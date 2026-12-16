// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package seal

// 在 Linux 上对 seal 子命令做端到端验证。这些测试只能在 Linux 上跑：
//
//	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o seal.test ./internal/seal
//	./seal.test -test.run 'TestSeal' -test.v
//
// 测试二进制自己充当四个角色，都经产品的代码路径（产品里没有任何测试开关）：
//
//	ohpcd-runner seal …       Command：以自身为程序重新启动、装过滤、握手、exec 目标命令
//	ohpcd-runner seal-inner … Inner：由 TestMain 转进去
//	seal-probe …              探针：在目标进程里做各种系统调用，把结果打成「键=值」
//	seal-act …                按指定的方式结束的目标命令（退出码、信号、等标准输入、x32 的调用），见 actMain
//
// 「装不上」的情形由测试环境变量 OHPCD_SEAL_TEST_FAIL=1 模拟——只在这个测试二进制的 TestMain 里认，
// 产品的 Inner 不读它。

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// probeFailEnv：让这个测试二进制里的 seal-inner 报告「装不上」。
const probeFailEnv = "OHPCD_SEAL_TEST_FAIL"

// failReason 是模拟「装不上」时给出的原因。
const failReason = "模拟：内核不支持 seccomp"

// nrPidfdOpen 是 pidfd_open 的系统调用号（两种指令集上都是 434）。它不在被禁止的四个调用里，过滤之后照样可用。
const nrPidfdOpen = 434

// 这些测试的辅助进程里只有一条路径会真的调用 ptrace(PTRACE_TRACEME)：不装过滤的对照（seal-probe control）启动的子进程
// （seal-probe child）。调用成功之后子进程就由对照进程跟踪，它收到信号时会先停下来等跟踪者放行，结束时也要由跟踪者来收
// （见 runChildProbe）。被跟踪的必须是进程的主线程：跟踪的是别的线程时，按进程号等待的跟踪者既收不到它的停顿，也收不走它，
// 辅助进程就会永远等下去（测试程序到时被终止，辅助进程留在机器上）。Go 的主协程在初始化结束之后可以被调度到别的线程上，
// 机器负载高时偶尔会发生，所以在初始化阶段把它锁在主线程上——各个包的初始化函数一定在主线程上运行，在这里加锁之后
// 主函数就一直在主线程上。测试函数各在自己的协程里运行，不受影响。
func init() {
	runtime.LockOSThread()
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "seal":
			os.Exit(Command(os.Args[2:], os.Stderr))
		case InnerArg:
			os.Exit(testInner(os.Args[2:]))
		case "seal-probe":
			os.Exit(probeMain(os.Args[2]))
		case "seal-act":
			os.Exit(actMain(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

// actMain 是「按指定的方式结束的目标命令」那一半，用来核对目标命令的退出状态怎么传给启动它的 Runner。动作有四种：
//
//	exit <编号>     以这个退出码结束
//	signal <编号>   被这个信号结束（不装处理函数，按缺省动作终止）
//	wait            等标准输入关闭，再以 0 结束（这期间进程一直活着）
//	x32             发一个 x32 形式的系统调用，再以 0 结束——装了过滤时进程走不到调用返回之后
//
// 参数不对时以 64 结束，什么都不做。
func actMain(args []string) int {
	if len(args) == 0 {
		return 64
	}
	number := func(want int) (int, bool) { // 动作后面正好跟 want-1 个数字参数
		if len(args) != want {
			return 0, false
		}
		n, err := strconv.Atoi(args[1])
		return n, err == nil
	}
	switch args[0] {
	case "exit":
		if code, ok := number(2); ok && code >= 0 && code <= 255 {
			os.Exit(code)
		}
	case "signal":
		if sig, ok := number(2); ok && sig > 0 {
			if err := syscall.Kill(os.Getpid(), syscall.Signal(sig)); err != nil {
				fmt.Println("kill failed:", err)
				return 65
			}
			time.Sleep(time.Second) // 信号没有结束它
			fmt.Println("signal did not terminate the process")
			return 66
		}
	case "wait":
		if len(args) == 1 {
			_, _ = io.Copy(io.Discard, os.Stdin)
			return 0
		}
	case "x32":
		if len(args) == 1 && runtime.GOARCH == "amd64" {
			// x32 形式的 getpid：调用号带上 x32 的标记位（bit 30）。不装过滤时它只是返回一个值
			_, _, errno := syscall.Syscall(0x40000000|39, 0, 0, 0)
			fmt.Println(x32Marker, errno)
			return 0
		}
	}
	return 64
}

// testInner 是这个测试二进制里的 seal-inner：没有模拟开关时走产品的 Inner。
func testInner(args []string) int {
	if os.Getenv(probeFailEnv) != "1" {
		return Inner(args)
	}
	fs := flag.NewFlagSet(InnerArg, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	statusFD := fs.Int("status-fd", DefaultStatusFD, "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	return runInner(func() error { return errors.New(failReason) }, execTarget, statusPipe{*statusFD}, fs.Args(), os.Stderr)
}

/* ───────── 探针 ───────── */

// probeMain 在目标进程里做一遍系统调用，结果写成「键=值」。mode 有三种：
//
//	direct   被测的那一个进程（经 seal 启动，装了过滤）
//	control  不装过滤时的对照（直接运行）
//	child    被测进程启动的子进程（看过滤有没有被继承）
func probeMain(mode string) int {
	kv := func(k, v string) { fmt.Printf("%s=%s\n", k, v) }
	kv("ran", mode)
	kv("thread", onMainThread())
	kv("seccomp", procStatus("Seccomp"))
	kv("noprivs", procStatus("NoNewPrivs"))
	if mode == "child" {
		kv("ptrace", errName(ptraceTraceme()))
		return 0
	}
	if mode != "control" {
		kv("ptrace", errName(ptraceTraceme()))
	}
	kv("vm_readv", vmOp(false))
	kv("vm_writev", vmOp(true))
	kv("pidfd", pidfdOps())
	// 读写文件：过滤不该影响它
	tmp, err := os.CreateTemp("", "ohpcd-seal-probe-")
	if err != nil {
		kv("file", err.Error())
	} else {
		name := tmp.Name()
		_, werr := tmp.WriteString("hello")
		_ = tmp.Close()
		data, rerr := os.ReadFile(name)
		_ = os.Remove(name)
		switch {
		case werr != nil || rerr != nil || string(data) != "hello":
			kv("file", "fail")
		default:
			kv("file", "ok")
		}
	}
	// 启动一个子进程，看过滤有没有被继承
	out, err := runChildProbe()
	if err != nil {
		kv("child", "fail:"+err.Error())
		return 0
	}
	for k, v := range parseKV(out) {
		if k == "seccomp" || k == "noprivs" || k == "ptrace" || k == "thread" {
			kv("child_"+k, v)
		}
	}
	return 0
}

// runChildProbe 启动子进程探针，等它结束，交回它的输出。
//
// 子进程探针会调用 ptrace(PTRACE_TRACEME)：装了过滤时调用被拒绝，它和平常的子进程一样；没有过滤时（对照）调用成功，
// 它从此由本进程跟踪——每收到一个信号都先停下来等跟踪者放行（Go 运行时会给自己发信号，例如抢占用的 SIGURG），结束时
// 也要由跟踪者来收。所以这里像跟踪者那样等它：它一停就把信号交还给它，直到它结束。不用 exec.Cmd 的 Wait：它只等进程结束。
func runChildProbe() ([]byte, error) {
	self, _ := os.Executable()
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	cmd := exec.Command(self, "seal-probe", "child")
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		w.Close()
		return nil, err
	}
	w.Close()
	pid := cmd.Process.Pid
	var waitErr error
	for waitErr == nil {
		var status syscall.WaitStatus
		if _, err := syscall.Wait4(pid, &status, 0, nil); err != nil {
			if err == syscall.EINTR {
				continue
			}
			waitErr = err
			break
		}
		if status.Exited() || status.Signaled() {
			break
		}
		if status.Stopped() {
			// 信号投递之前的停顿：把信号交还给子进程，由它自己的处理函数处理；作业控制类的停止信号不交还，直接继续
			signal := status.StopSignal()
			switch signal {
			case syscall.SIGSTOP, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU:
				signal = 0
			}
			if _, _, errno := syscall.Syscall6(nr(0), uintptr(syscall.PTRACE_CONT), uintptr(pid), 0, uintptr(signal), 0, 0); errno != 0 && errno != syscall.ESRCH {
				waitErr = errno
			}
		}
	}
	_ = cmd.Process.Release()
	out, _ := io.ReadAll(r)
	return out, waitErr
}

// parseKV 把探针的输出读成一张表。
func parseKV(b []byte) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			m[k] = v
		}
	}
	return m
}

// procStatus 取 /proc/self/status 里一个字段的值；读不到返回 "?"。
func procStatus(field string) string {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return "?"
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok && k == field {
			return strings.TrimSpace(v)
		}
	}
	return "?"
}

// nr 取第 i 个被禁止的调用在本指令集上的调用号（规则表与过滤程序用的是同一张表）。
func nr(i int) uintptr {
	s, _ := specFor(runtime.GOARCH)
	return uintptr(s.calls[i])
}

func errName(err error) string {
	if err == nil {
		return "OK"
	}
	return err.Error()
}

// onMainThread 报告当前协程是不是在进程的主线程上（线程号等于进程号）。探针把结果打进输出，测试据此核对文件开头那段加锁
// 还在起作用。
func onMainThread() string {
	if syscall.Gettid() == syscall.Getpid() {
		return "main"
	}
	return "other"
}

// ptraceTraceme 调一次 ptrace(PTRACE_TRACEME)。
func ptraceTraceme() error {
	_, _, errno := syscall.Syscall6(nr(0), uintptr(syscall.PTRACE_TRACEME), 0, 0, 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// vmOp 对自己调用一次 process_vm_readv（write=false）或 process_vm_writev（write=true）。
func vmOp(write bool) string {
	var target [8]byte
	source := []byte("sealed!\x00")
	buf := make([]byte, len(source))
	local := syscall.Iovec{Base: &buf[0], Len: uint64(len(buf))}
	remote := syscall.Iovec{Base: &target[0], Len: uint64(len(target))}
	call := nr(1)
	if write {
		local.Base = &source[0]
		call = nr(2)
	}
	n, _, errno := syscall.Syscall6(call, uintptr(os.Getpid()), uintptr(unsafe.Pointer(&local)), 1, uintptr(unsafe.Pointer(&remote)), 1, 0)
	if errno != 0 {
		return errno.Error()
	}
	return "OK(" + strconv.FormatInt(int64(n), 10) + ")"
}

// pidfdOps 先 pidfd_open 自己，再 pidfd_getfd 取自己的 1 号描述符。
func pidfdOps() string {
	fd, _, errno := syscall.Syscall(nrPidfdOpen, uintptr(os.Getpid()), 0, 0)
	if errno != 0 {
		return "open:" + errno.Error()
	}
	defer syscall.Close(int(fd))
	got, _, errno := syscall.Syscall(nr(3), fd, 1, 0)
	if errno != 0 {
		return "getfd:" + errno.Error()
	}
	_ = syscall.Close(int(got))
	return "OK"
}

/* ───────── 测试 ───────── */

// startSeal 像 Runner 那样经 `seal` 启动一个目标命令：状态管道的写入端作为 3 号描述符传进去，
// 目标命令的标准输出与标准错误接到 stdout / stderr。返回状态管道的读端与启动的命令；调用方读完握手后 Wait 并检查结果。
func startSeal(t *testing.T, stdout, stderr io.Writer, target []string, env ...string) (*os.File, *exec.Cmd) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("找不到测试二进制：%v", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("建状态管道：%v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	cmd := exec.Command(self, append([]string{"seal", "--status-fd", "3", "--"}, target...)...)
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		t.Fatalf("启动 seal 子命令：%v", err)
	}
	_ = w.Close() // 写入端交给了子进程
	return r, cmd
}

// readHandshake 读握手的第一个字节与其后的原因（最多等 10 秒）。
func readHandshake(t *testing.T, r *os.File) (byte, string) {
	t.Helper()
	type reply struct {
		b   []byte
		err error
	}
	got := make(chan reply, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(r, 4096))
		got <- reply{data, err}
	}()
	select {
	case rep := <-got:
		if len(rep.b) == 0 {
			t.Fatalf("没有读到握手（%v）", rep.err)
		}
		return rep.b[0], strings.TrimSpace(string(rep.b[1:]))
	case <-time.After(10 * time.Second):
		t.Fatal("等握手超过 10 秒")
	}
	return 0, ""
}

func TestSealCommandInstallsFilterAndRunsTarget(t *testing.T) {
	if !Supported() {
		t.Skipf("本机的指令集或内核不支持：%v", UnsupportedReason(runtime.GOARCH))
	}
	self, _ := os.Executable()
	var out, errOut bytes.Buffer
	r, cmd := startSeal(t, &out, &errOut, []string{self, "seal-probe", "direct"})
	mark, reason := readHandshake(t, r)
	if mark != Installed {
		t.Fatalf("握手应为「已装好」，实际 %q（%s）；stderr：%s", mark, reason, errOut.String())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("目标命令应正常结束，实际 %v；stderr：%s", err, errOut.String())
	}
	got := parseKV(out.Bytes())
	// 被过滤的进程自己
	for _, k := range []string{"ptrace", "vm_readv", "vm_writev", "pidfd"} {
		if v := got[k]; !strings.Contains(v, "operation not permitted") {
			t.Errorf("%s 应返回「不允许」（EPERM），实际 %q", k, v)
		}
	}
	if got["seccomp"] != "2" || got["noprivs"] != "1" {
		t.Errorf("进程应处于过滤模式（Seccomp: 2）且不再能获得特权（NoNewPrivs: 1），实际 Seccomp=%s NoNewPrivs=%s", got["seccomp"], got["noprivs"])
	}
	if got["file"] != "ok" {
		t.Errorf("读写文件应不受影响，实际 %q", got["file"])
	}
	// 过滤被它启动的子进程继承
	if got["child_seccomp"] != "2" || got["child_noprivs"] != "1" || !strings.Contains(got["child_ptrace"], "operation not permitted") {
		t.Errorf("子进程应继承过滤，实际 Seccomp=%s NoNewPrivs=%s ptrace=%q", got["child_seccomp"], got["child_noprivs"], got["child_ptrace"])
	}
	// 经 seal 启动的探针同样在主线程上运行（见文件开头的 init）
	if got["thread"] != "main" || got["child_thread"] != "main" {
		t.Errorf("探针应在主线程上运行，实际 direct=%q child=%q", got["thread"], got["child_thread"])
	}
}

// TestSealCommandTargetStartFailureIsVisible：握手指令交出去之后目标命令起不来时，原因要留在 stderr 里。
func TestSealCommandTargetStartFailureIsVisible(t *testing.T) {
	if !Supported() {
		t.Skip("本机不支持系统调用过滤")
	}
	var errOut bytes.Buffer
	r, cmd := startSeal(t, io.Discard, &errOut, []string{"/nonexistent/ohpcd-seal-target"})
	if mark, _ := readHandshake(t, r); mark != Installed {
		t.Fatalf("握手应为「已装好」，实际 %q", mark)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("目标命令不存在时应非零退出")
	}
	if !strings.Contains(errOut.String(), "无法执行目标命令") {
		t.Errorf("stderr 里应有目标命令起不来的原因，实际 %q", errOut.String())
	}
}

// TestSealCommandFailsWithoutRunningTarget：模拟「装不上」——写「失败」字节与原因，不执行目标命令，非零退出。
func TestSealCommandFailsWithoutRunningTarget(t *testing.T) {
	if !Supported() {
		t.Skip("本机不支持系统调用过滤")
	}
	self, _ := os.Executable()
	var out, errOut bytes.Buffer
	r, cmd := startSeal(t, &out, &errOut, []string{self, "seal-probe", "direct"}, probeFailEnv+"=1")
	mark, reason := readHandshake(t, r)
	if mark != Failed {
		t.Fatalf("握手应为「失败」，实际 %q（%s）", mark, reason)
	}
	if !strings.Contains(reason, failReason) {
		t.Errorf("原因里应有模拟的说明，实际 %q", reason)
	}
	if n := len([]rune(reason)); n > ReasonMax {
		t.Errorf("原因不应超过 %d 个字符，实际 %d 个", ReasonMax, n)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("装不上时应非零退出")
	}
	if strings.Contains(out.String(), "ran=") {
		t.Errorf("装不上时不应执行目标命令，实际执行了：%s", out.String())
	}
}

// TestSealCommandRefusesWithoutCommand：没有给出目标命令时不启动任何东西，写「失败」与原因，退出码 2。
func TestSealCommandRefusesWithoutCommand(t *testing.T) {
	if !Supported() {
		t.Skip("本机不支持系统调用过滤")
	}
	self, _ := os.Executable()
	r, w, _ := os.Pipe()
	defer r.Close()
	cmd := exec.Command(self, "seal", "--status-fd", "3")
	cmd.ExtraFiles = []*os.File{w}
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	err := cmd.Start()
	_ = w.Close()
	if err != nil {
		t.Fatalf("启动：%v", err)
	}
	mark, reason := readHandshake(t, r)
	if mark != Failed || !strings.Contains(reason, "没有给出要执行的命令") {
		t.Errorf("应写「失败」与原因，实际 %q（%s）", mark, reason)
	}
	werr := cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(werr, &ee) || ee.ExitCode() != 2 {
		t.Errorf("没有目标命令时退出码应为 2，实际 %v", werr)
	}
}

// TestProbeControlWithoutFilter：对照——不装过滤直接运行探针时，这几个调用是能成功的（说明探针的调用写法没有错，
// 上面测试里的「不允许」确实来自过滤）。对照进程自己不调用 ptrace（调了它就成了被跟踪的进程），它启动的子进程照常调用，
// 没有过滤时调用成功——所以这个子进程必须在主线程上运行，见文件开头的 init。
func TestProbeControlWithoutFilter(t *testing.T) {
	self, _ := os.Executable()
	out, err := exec.Command(self, "seal-probe", "control").Output()
	if err != nil {
		t.Fatalf("探针运行失败：%v", err)
	}
	got := parseKV(out)
	if !strings.HasPrefix(got["vm_readv"], "OK") || !strings.HasPrefix(got["vm_writev"], "OK") {
		t.Errorf("不装过滤时 process_vm_readv / process_vm_writev 应成功，实际 readv=%q writev=%q", got["vm_readv"], got["vm_writev"])
	}
	if got["seccomp"] != "0" {
		t.Errorf("不装过滤时 Seccomp 应为 0，实际 %q", got["seccomp"])
	}
	// 对照进程和它启动的子进程都要在主线程上运行：子进程在这一轮里真的会调用 ptrace(PTRACE_TRACEME)（见文件开头的 init）
	if got["thread"] != "main" || got["child_thread"] != "main" {
		t.Errorf("探针应在主线程上运行，实际 control=%q child=%q", got["thread"], got["child_thread"])
	}
	// 子进程里的调用没有被拦下，这正是「装了过滤时的『不允许』来自过滤」的对照
	if got["child_ptrace"] != "OK" {
		t.Errorf("不装过滤时子进程调用 ptrace(PTRACE_TRACEME) 应成功，实际 %q", got["child_ptrace"])
	}
	// pidfd_getfd 需要 5.6 及以上的内核：老内核上是 ENOSYS，不算失败
	if v := got["pidfd"]; v != "OK" && !strings.Contains(v, "not implemented") {
		t.Errorf("不装过滤时 pidfd 应成功（或内核太老没有这个调用），实际 %q", v)
	}
}

/* ───────── 目标命令的退出状态、状态管道的去向 ───────── */

// terminatedBy：err 是不是「进程被信号 sig 结束」。
func terminatedBy(err error, sig syscall.Signal) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	st, ok := ee.Sys().(syscall.WaitStatus)
	return ok && st.Signaled() && st.Signal() == sig
}

// TestSealCommandPropagatesExitCode：seal 不另外起进程，目标命令就在同一个进程里接着跑——它的退出码原样成为
// seal 子命令的退出码。
func TestSealCommandPropagatesExitCode(t *testing.T) {
	if !Supported() {
		t.Skip("本机不支持系统调用过滤")
	}
	self, _ := os.Executable()
	for _, code := range []int{0, 7} {
		r, cmd := startSeal(t, io.Discard, io.Discard, []string{self, "seal-act", "exit", strconv.Itoa(code)})
		if mark, reason := readHandshake(t, r); mark != Installed {
			t.Fatalf("目标命令的退出码 %d：握手应为「已装好」，实际 %q（%s）", code, mark, reason)
		}
		err := cmd.Wait()
		var ee *exec.ExitError
		switch {
		case code == 0 && err != nil:
			t.Errorf("目标命令以 0 结束时 seal 子命令应正常退出，实际 %v", err)
		case code != 0 && (!errors.As(err, &ee) || ee.ExitCode() != code):
			t.Errorf("目标命令以 %d 结束时退出码应为 %d，实际 %v", code, code, err)
		}
	}
}

// TestSealCommandPropagatesTerminationBySignal：目标命令被信号结束时，启动它的 Runner 看到的也是「被这个信号结束」，
// 与不经 seal 直接启动时一样。
func TestSealCommandPropagatesTerminationBySignal(t *testing.T) {
	if !Supported() {
		t.Skip("本机不支持系统调用过滤")
	}
	self, _ := os.Executable()
	target := []string{self, "seal-act", "signal", strconv.Itoa(int(syscall.SIGTERM))}
	if err := exec.Command(target[0], target[1:]...).Run(); !terminatedBy(err, syscall.SIGTERM) {
		t.Fatalf("对照：不经 seal 启动的目标命令应被 SIGTERM 结束，实际 %v", err)
	}
	r, cmd := startSeal(t, io.Discard, io.Discard, target)
	if mark, reason := readHandshake(t, r); mark != Installed {
		t.Fatalf("握手应为「已装好」，实际 %q（%s）", mark, reason)
	}
	if err := cmd.Wait(); !terminatedBy(err, syscall.SIGTERM) {
		t.Errorf("经 seal 启动的目标命令应被 SIGTERM 结束，实际 %v", err)
	}
}

// TestSealCommandKeepsStatusPipeFromTarget：状态管道的写入端不一定是 3 号——Runner 给的是几号，seal 就把这个编号带到
// 重新启动后的自己那里，握手写回这个编号。装好之后、执行目标命令之前，这个写入端就关掉了：目标命令拿不到它
// （Runner 读到「已装好」之后紧接着就读到文件结束，而目标命令还在运行）。
func TestSealCommandKeepsStatusPipeFromTarget(t *testing.T) {
	if !Supported() {
		t.Skip("本机不支持系统调用过滤")
	}
	self, _ := os.Executable()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("建状态管道：%v", err)
	}
	defer r.Close()
	// ExtraFiles 里的第 i 个文件成为子进程的 3+i 号描述符：前两个只用来占住 3、4 号
	filler, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("打开空设备：%v", err)
	}
	defer filler.Close()
	const statusFD = 5
	cmd := exec.Command(self, "seal", "--status-fd", strconv.Itoa(statusFD), "--", self, "seal-act", "wait")
	cmd.ExtraFiles = []*os.File{filler, filler, w}
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("建标准输入管道：%v", err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 seal 子命令：%v", err)
	}
	_ = w.Close() // 写入端交给了子进程

	_ = r.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 16)
	if _, err := io.ReadFull(r, buf[:1]); err != nil || buf[0] != Installed {
		t.Fatalf("应在 %d 号描述符上读到「已装好」，实际读到 %q（%v）", statusFD, buf[:1], err)
	}
	if n, err := r.Read(buf); n != 0 || err != io.EOF {
		t.Fatalf("「已装好」之后状态管道应已关闭，实际又读到 %q（%v）——目标命令还拿着写入端", buf[:n], err)
	}
	// 目标命令还在运行（它在等标准输入）：上面的文件结束不是因为它退出了
	if err := syscall.Kill(cmd.Process.Pid, 0); err != nil {
		t.Fatalf("目标命令应还在运行：%v", err)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Errorf("目标命令应正常结束，实际 %v", err)
	}
}

// x32Marker：seal-act x32 那一半在 x32 的系统调用返回之后打印的开头（调用没有返回就看不到它）。
const x32Marker = "x32 returned errno="

// TestSealCommandStopsX32Syscall：x86_64 上，调用号带上 x32 标记位的系统调用不会被执行——同一个调用换一个 ABI 也
// 绕不过去。过滤程序对它的答复是终止发起调用的线程（内核发出 SIGSYS），所以目标命令走不到这个调用后面的一行。
//
// 被终止的只是发起调用的那个线程（SECCOMP_RET_KILL_THREAD），进程不一定跟着结束：目标命令是 Go 程序，运行时还有
// 别的线程，它们还在，进程就留着。所以这里看两件事：目标命令的输出里没有「调用返回了」的标记；目标进程里有一个
// 线程已经终止（或者整个进程已经结束）。留下的进程由这里结束掉。对照：不装过滤时同一个调用只是返回一个值，目标
// 命令接着往下执行。
func TestSealCommandStopsX32Syscall(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("x32 的调用号只在 x86_64 上有")
	}
	if !Supported() {
		t.Skip("本机不支持系统调用过滤")
	}
	self, _ := os.Executable()
	out, err := exec.Command(self, "seal-act", "x32").Output()
	if err != nil || !strings.Contains(string(out), x32Marker) {
		t.Fatalf("对照：不装过滤时 x32 的调用应当返回、目标命令正常结束，实际 %v\n%s", err, out)
	}

	// 目标命令的输出直接写进文件：进程留着不动的时候，没有别的协程还在往缓冲区里抄
	outFile, err := os.Create(filepath.Join(t.TempDir(), "x32.out"))
	if err != nil {
		t.Fatalf("建输出文件：%v", err)
	}
	t.Cleanup(func() { _ = outFile.Close() })
	r, cmd := startSeal(t, outFile, io.Discard, []string{self, "seal-act", "x32"})
	if mark, reason := readHandshake(t, r); mark != Installed {
		t.Fatalf("握手应为「已装好」，实际 %q（%s）", mark, reason)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// 等到看得见结果为止：进程自己结束，或者里面有一个线程已经终止
	deadline := time.Now().Add(5 * time.Second)
	stopped := false
	for !stopped && time.Now().Before(deadline) {
		select {
		case <-done:
			stopped = true // 进程自己结束了
		default:
			stopped = deadThread(cmd.Process.Pid)
		}
		if !stopped {
			time.Sleep(10 * time.Millisecond)
		}
	}
	// 进程还留着的话由这里结束它，不给后面留下一个不退出的进程
	_ = cmd.Process.Kill()
	<-done
	data, _ := os.ReadFile(outFile.Name())
	if strings.Contains(string(data), x32Marker) {
		t.Errorf("装了过滤时 x32 的调用不应返回（发起调用的线程被终止），目标命令却接着执行了：%q", data)
	}
	if !stopped {
		t.Errorf("装了过滤时 x32 的调用没有返回，也没有看到目标进程里有线程被终止")
	}
}

// deadThread：进程 pid 里是不是已经有一个线程终止了（状态 Z）、还没被回收。进程已经整个不在了也算。
func deadThread(pid int) bool {
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return true
	}
	for _, task := range tasks {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/stat", pid, task.Name()))
		if err != nil {
			continue // 读的时候这个线程刚好被回收了
		}
		// 状态是第 3 个字段；进程名里可能有空格和括号，所以从最后一个右括号后面取
		if i := bytes.LastIndexByte(data, ')') + 2; i < len(data) && data[i] == 'Z' {
			return true
		}
	}
	return false
}
