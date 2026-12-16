// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

// 在 Linux 上验证工作目录后端确实经 seal 子命令启动作业步骤（只能在 Linux 上跑）：
//
//	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o isolation.test ./internal/isolation
//	TMPDIR=<可写的目录> ./isolation.test -test.run 'TestWorkspace.*Seal' -test.v
//
// 测试二进制自己充当三个角色，都经产品的代码路径（产品里没有任何测试开关）：
//
//	<测试程序> seal …              相当于 `ohpcd-runner seal …`（转给 seal.Command）
//	<测试程序> seal-inner …        由 seal.Command 重新启动自身之后出现（转给 seal.Inner）
//	<测试程序> isolation-probe     目标命令：在作业进程的位置上报自己的过滤状态与几个调用的结果
//
// 「装不上」的两种情形由测试环境变量 OHPCD_ISOLATION_TEST_SEAL_MODE 模拟（只在这个测试二进制的 TestMain 里认）：
// fail = 报告「失败」与原因、不执行目标命令；silent = 没报告握手就退出。产品的 seal 子命令不读它。

import (
	"bufio"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/seal"
)

const (
	sealTestMode   = "OHPCD_ISOLATION_TEST_SEAL_MODE"
	sealTestReason = "模拟：内核不允许装过滤"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "seal":
			os.Exit(testSeal(os.Args[2:]))
		case seal.InnerArg:
			os.Exit(seal.Inner(os.Args[2:]))
		case "isolation-probe":
			os.Exit(isolationProbe())
		}
	}
	os.Exit(m.Run())
}

// testSeal 充当 `ohpcd-runner seal`：没有模拟开关时就是产品的 seal 子命令。
func testSeal(args []string) int {
	switch os.Getenv(sealTestMode) {
	case "fail":
		// 状态管道的写入端在 3 号描述符上：写「失败」与原因，不执行目标命令
		status := os.NewFile(3, "seal-status")
		if status != nil {
			_, _ = status.WriteString(string(seal.Failed) + sealTestReason + "\n")
		}
		return 1
	case "silent":
		return 0
	}
	return seal.Command(args, os.Stderr)
}

// isolationProbe 在作业进程的位置上报：过滤模式、能不能获得特权、几个被禁止的调用各自的结果。一行一个「键=值」。
func isolationProbe() int {
	kv := func(k, v string) { fmt.Printf("%s=%s\n", k, v) }
	kv("seccomp", procField("Seccomp"))
	kv("noprivs", procField("NoNewPrivs"))
	kv("vm_readv", vmOp(nr("process_vm_readv")))
	kv("vm_writev", vmOp(nr("process_vm_writev")))
	kv("pidfd_getfd", pidfdGetFD())
	// ptrace(PTRACE_TRACEME) 不装过滤时会成功、把进程变成被跟踪的：只在装了过滤的时候做
	if procField("Seccomp") == "2" {
		kv("ptrace", ptraceTraceme())
	}
	return 0
}

func parseProbe(b []byte) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			m[k] = v
		}
	}
	return m
}

// procField 取 /proc/self/status 里一个字段的值；读不到返回 "?"。
func procField(field string) string {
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

// nr 是几个系统调用在本指令集上的调用号（Linux 的 arch/*/include/uapi/asm/unistd.h）。
// 与过滤规则里的号码各写一遍：这里要用它们独立地核对过滤的结果。
func nr(name string) uintptr {
	numbers := map[string]map[string]uintptr{
		"arm64": {"ptrace": 117, "process_vm_readv": 270, "process_vm_writev": 271, "pidfd_open": 434, "pidfd_getfd": 438},
		"amd64": {"ptrace": 101, "process_vm_readv": 310, "process_vm_writev": 311, "pidfd_open": 434, "pidfd_getfd": 438},
	}
	return numbers[runtime.GOARCH][name]
}

// vmOp 对自己调用一次 process_vm_readv 或 process_vm_writev。
func vmOp(call uintptr) string {
	var remote [8]byte
	local := make([]byte, 8)
	li := syscall.Iovec{Base: &local[0], Len: uint64(len(local))}
	ri := syscall.Iovec{Base: &remote[0], Len: uint64(len(remote))}
	n, _, errno := syscall.Syscall6(call, uintptr(os.Getpid()), uintptr(unsafe.Pointer(&li)), 1, uintptr(unsafe.Pointer(&ri)), 1, 0)
	if errno != 0 {
		return errno.Error()
	}
	return "OK(" + strconv.Itoa(int(n)) + ")"
}

// pidfdGetFD 先 pidfd_open 自己（这个调用没有被禁止），再 pidfd_getfd 取自己的 1 号描述符（被禁止）。
func pidfdGetFD() string {
	pfd, _, errno := syscall.Syscall(nr("pidfd_open"), uintptr(os.Getpid()), 0, 0)
	if errno != 0 {
		return "open:" + errno.Error()
	}
	defer syscall.Close(int(pfd))
	got, _, errno := syscall.Syscall(nr("pidfd_getfd"), pfd, 1, 0)
	if errno != 0 {
		return "getfd:" + errno.Error()
	}
	_ = syscall.Close(int(got))
	return "OK"
}

func ptraceTraceme() string {
	if _, _, errno := syscall.Syscall6(nr("ptrace"), uintptr(syscall.PTRACE_TRACEME), 0, 0, 0, 0, 0); errno != 0 {
		return errno.Error()
	}
	return "OK"
}

// sealFixture 准备一个接入了系统调用过滤的工作目录后端，seal 程序就是测试程序自己。
func sealFixture(t *testing.T) (*WorkspaceBackend, []string) {
	t.Helper()
	if !seal.Supported() {
		t.Skipf("本机的指令集不支持系统调用过滤：%v", seal.UnsupportedReason(runtime.GOARCH))
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(t.TempDir(), "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	b.SetSeal(self, false)
	return b, []string{self, "isolation-probe"}
}

// 工作目录后端启动的作业步骤经 seal 启动：作业进程处于过滤模式，被禁止的调用返回「不允许」。
func TestWorkspaceStepRunsUnderSeal(t *testing.T) {
	b, probe := sealFixture(t)
	res, _ := runQuiet(t, b, "sealed", RunSpec{Command: probe})
	if res.Code != 0 {
		t.Fatalf("这一步应正常结束，实际 %+v；输出 %s", res, res.Stdout)
	}
	if res.Unsealed {
		t.Errorf("装上了过滤就不该带「没带过滤运行」的提醒：%q", res.UnsealedReason)
	}
	got := parseProbe(res.Stdout)
	if got["seccomp"] != "2" || got["noprivs"] != "1" {
		t.Errorf("作业进程应处于过滤模式（Seccomp: 2）且不能获得特权（NoNewPrivs: 1），实际 %q %q", got["seccomp"], got["noprivs"])
	}
	for _, k := range []string{"vm_readv", "vm_writev", "pidfd_getfd", "ptrace"} {
		if !strings.Contains(got[k], "operation not permitted") {
			t.Errorf("%s 应返回「不允许」，实际 %q", k, got[k])
		}
	}
}

// seal 报告「失败」：目标命令不执行；这一步照原方式（不过滤）重新启动并正常结束，结果里带上原因。
func TestWorkspaceRestartsUnsealedWhenSealReportsFailure(t *testing.T) {
	b, probe := sealFixture(t)
	res, _ := runQuiet(t, b, "seal-fail", RunSpec{Command: probe, Env: append(b.BaseEnv(), sealTestMode+"=fail")})
	if res.Code != 0 {
		t.Fatalf("照原方式重新启动后这一步应正常结束，实际 %+v", res)
	}
	if !res.Unsealed || !strings.Contains(res.UnsealedReason, "seal 子命令：") || !strings.Contains(res.UnsealedReason, sealTestReason) {
		t.Errorf("应带提醒，原因里应有 seal 子命令给的原因，实际 Unsealed=%v reason=%q", res.Unsealed, res.UnsealedReason)
	}
	// 重新启动的那一次确实没有过滤（对照），而且只运行了一次（第一次尝试没有执行目标命令）
	if n := strings.Count(string(res.Stdout), "seccomp="); n != 1 {
		t.Errorf("目标命令应只运行一次，实际 %d 次：%s", n, res.Stdout)
	}
	if got := parseProbe(res.Stdout); got["seccomp"] != "0" {
		t.Errorf("照原方式重新启动的那一次应没有过滤，实际 Seccomp=%q", got["seccomp"])
	}
}

// seal 进程没有报告握手就退出：同样照原方式重新启动，原因里说明「没有报告握手」。
func TestWorkspaceRestartsUnsealedWhenSealExitsWithoutHandshake(t *testing.T) {
	b, probe := sealFixture(t)
	res, _ := runQuiet(t, b, "seal-silent", RunSpec{Command: probe, Env: append(b.BaseEnv(), sealTestMode+"=silent")})
	if res.Code != 0 {
		t.Fatalf("照原方式重新启动后这一步应正常结束，实际 %+v", res)
	}
	if !res.Unsealed || !strings.Contains(res.UnsealedReason, "没有报告握手") {
		t.Errorf("应带提醒，原因里说明没有报告握手，实际 Unsealed=%v reason=%q", res.Unsealed, res.UnsealedReason)
	}
	if n := strings.Count(string(res.Stdout), "seccomp="); n != 1 {
		t.Errorf("目标命令应只运行一次，实际 %d 次：%s", n, res.Stdout)
	}
}

// 装了过滤的步骤结束得很快：握手与多启动一次程序的开销不应该让一步「立刻退出」的命令明显变慢（这里只卡一个很宽的上限）。
func TestWorkspaceSealedStepStartsPromptly(t *testing.T) {
	b, probe := sealFixture(t)
	begin := time.Now()
	res, _ := runQuiet(t, b, "sealed-prompt", RunSpec{Command: probe})
	if res.Code != 0 || res.Unsealed {
		t.Fatalf("这一步应带着过滤正常结束，实际 %+v", res)
	}
	if d := time.Since(begin); d > 20*time.Second {
		t.Errorf("经 seal 启动的一步用了 %s，太慢（握手超时是 %s）", d, sealHandshakeTimeout)
	}
}
