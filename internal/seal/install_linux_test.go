// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package seal

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// install() 是真的往内核里装过滤，装上就撤不掉，所以不在本测试进程里调用它：调用它的那一半放在子进程里跑
// （TestInstallReachesEveryThread）。install() 自己的执行因此不记在本进程的覆盖结果里。

// installChildEnv：子进程那一半的标记，看到它就真的调用 install。
const installChildEnv = "OHPCD_SEAL_TEST_INSTALL"

// installThreads 是子进程里核对用的线程数。
const installThreads = 4

// TestSockFprogCarriesInstructions：sockFprog 把过滤程序原样转成内核要的结构——指令条数、每一条的四个字段
// （跳转量取到最大、K 取到边界值时也一样），Filter 指向第一条指令。
func TestSockFprogCarriesInstructions(t *testing.T) {
	insns := []insn{
		{code: bpfLD | bpfW | bpfAbs, k: offArch},
		{code: bpfJMP | bpfJEQ | bpfK, jt: 0, jf: 255, k: 0xffffffff},
		{code: bpfJMP | bpfJSET | bpfK, jt: 255, jf: 1, k: 0x40000000},
		{code: bpfRET | bpfK, k: retErrno | errnoEPERM},
	}
	type namedProgram struct {
		name string
		p    []insn
	}
	programs := []namedProgram{{"任意一批指令", insns}}
	for _, goarch := range []string{"arm64", "amd64"} {
		s, ok := specFor(goarch)
		if !ok {
			t.Fatalf("%s 应当受支持", goarch)
		}
		programs = append(programs, namedProgram{s.name + " 的过滤程序", program(s)})
	}
	for _, pr := range programs {
		f := sockFprog(pr.p)
		if f.Len != uint16(len(pr.p)) || f.Filter == nil {
			t.Errorf("%s：应有 %d 条指令，实际 Len=%d Filter=%v", pr.name, len(pr.p), f.Len, f.Filter)
			continue
		}
		got := unsafe.Slice(f.Filter, int(f.Len))
		for i, in := range pr.p {
			if want := (syscall.SockFilter{Code: in.code, Jt: in.jt, Jf: in.jf, K: in.k}); got[i] != want {
				t.Errorf("%s：第 %d 条应为 %+v，实际 %+v", pr.name, i, want, got[i])
			}
		}
	}
}

// TestInstallReachesEveryThread：install 带上 TSYNC——装好之后，进程里原有的每一个线程都受过滤约束，不只是调用
// install 的那一个线程。做法：几个各自占着一个线程的协程先确认「现在读得了自己的内存」，等主线程调用 install
// 之后再读一次，都应当被拒绝。
func TestInstallReachesEveryThread(t *testing.T) {
	if os.Getenv(installChildEnv) == "1" {
		installInThisProcess(t)
		return
	}
	if !Supported() {
		t.Skipf("本机的指令集不支持：%v", UnsupportedReason(runtime.GOARCH))
	}
	// 内核 3.17 起才认 TSYNC；更早的内核上 install 会退回只给调用线程装，这里核对的结论就不成立
	if major, minor, ok := kernelVersion(); ok && (major < 3 || major == 3 && minor < 17) {
		t.Skipf("内核 %d.%d 不支持 SECCOMP_FILTER_FLAG_TSYNC：过滤只装到调用线程上", major, minor)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestInstallReachesEveryThread$", "-test.v")
	cmd.Env = append(os.Environ(), installChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("在子进程里装过滤：%v\n%s", err, out)
	}
	if want := fmt.Sprintf("FILTERED_THREADS=%d/%d", installThreads, installThreads); !strings.Contains(string(out), want) {
		t.Fatalf("子进程没有报告「每个线程上的调用都被拦住」（应有 %s）：%s", want, out)
	}
}

// installInThisProcess 是 TestInstallReachesEveryThread 的子进程那一半：先确认没有过滤，调用 install，再核对每个线程。
func installInThisProcess(t *testing.T) {
	if s, n := procStatus("Seccomp"), procStatus("NoNewPrivs"); s != "0" || n != "0" {
		t.Fatalf("子进程一开始就带着过滤或 no_new_privs（Seccomp=%s NoNewPrivs=%s），看不出「装上之前、装上之后」的差别", s, n)
	}
	before := make(chan error, installThreads)
	goAhead := make(chan struct{})
	after := make(chan error, installThreads)
	for i := 0; i < installThreads; i++ {
		go func() {
			runtime.LockOSThread() // 这个协程始终在同一个线程上：它的调用结果说的就是那个线程的情况
			before <- readOwnMemory()
			<-goAhead
			after <- readOwnMemory()
		}()
	}
	for i := 0; i < installThreads; i++ {
		if err := <-before; err != nil {
			t.Fatalf("装过滤之前 process_vm_readv 应当成功，实际 %v", err)
		}
	}
	if err := install(); err != nil {
		t.Fatalf("install：%v", err)
	}
	close(goAhead)
	filtered := 0
	for i := 0; i < installThreads; i++ {
		err := <-after
		if errors.Is(err, syscall.EPERM) {
			filtered++
		} else {
			t.Errorf("装好之后另一个线程上的 process_vm_readv 应返回 EPERM，实际 %v", err)
		}
	}
	if s, n := procStatus("Seccomp"), procStatus("NoNewPrivs"); s != "2" || n != "1" {
		t.Errorf("装好之后应处于过滤模式并带着 no_new_privs（Seccomp: 2，NoNewPrivs: 1），实际 Seccomp=%s NoNewPrivs=%s", s, n)
	}
	fmt.Printf("FILTERED_THREADS=%d/%d\n", filtered, installThreads)
}

// probeLen 是 readOwnMemory 读的那一小块内存的大小（字节）。
const probeLen = 8

// readOwnMemory 用 process_vm_readv 读自己的一小块内存：没装过滤时成功，装了过滤返回 EPERM。
func readOwnMemory() error {
	var local, remote [probeLen]byte
	// Len 的类型随平台不同（有的 32 位平台上是 32 位整数），所以给的是不带类型的常量
	l := syscall.Iovec{Base: &local[0], Len: probeLen}
	r := syscall.Iovec{Base: &remote[0], Len: probeLen}
	_, _, errno := syscall.Syscall6(nr(1), uintptr(os.Getpid()), uintptr(unsafe.Pointer(&l)), 1, uintptr(unsafe.Pointer(&r)), 1, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// kernelVersion 取内核的主、次版本号。
func kernelVersion() (major, minor int, ok bool) {
	var u syscall.Utsname
	if err := syscall.Uname(&u); err != nil {
		return 0, 0, false
	}
	var release strings.Builder
	for _, c := range u.Release {
		if c == 0 {
			break
		}
		release.WriteByte(byte(c))
	}
	if _, err := fmt.Sscanf(release.String(), "%d.%d", &major, &minor); err != nil {
		return 0, 0, false
	}
	return major, minor, true
}
