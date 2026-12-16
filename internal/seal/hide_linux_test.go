// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package seal

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 受保护的进程由环境变量 helperEnv 识别：测试程序自己再启动一份，按它的取值决定设不设不可转储，然后等标准输入关闭。
const helperEnv = "OHPCD_SEAL_HIDE_HELPER"

// 测试办法：「受保护的进程」是本测试进程启动的一个子进程（测试程序自己，带环境变量 helperEnv），由它决定设不设不可转储，
// 再报告自己就绪；本测试进程充当「同一个用户的别的进程」去打开它的 /proc/<进程号>/mem。
//
// 方向之所以是这样（去读自己的子进程）：启用了 Yama 的系统（ptrace_scope = 1）只允许跟踪自己的后代。真实情形里作业进程是
// Runner 的后代，在那种系统上它本来就读不到 Runner；要让「可转储时读得到、不可转储时读不到」的差别显现出来，受保护的
// 一方必须是探测者的后代。在没有这种限制的系统上（鸿蒙），两个方向读得到与读不到只取决于可转储这一项。

// yamaScope 读 /proc/sys/kernel/yama/ptrace_scope；没有这个文件表示系统没有启用 Yama。
func yamaScope() int {
	b, err := os.ReadFile("/proc/sys/kernel/yama/ptrace_scope")
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0
	}
	return n
}

// helper 是一个受保护的子进程。
type helper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	pid    int
	hidden bool
}

// startHelper 启动一个子进程；hidden 为 true 时它先把自己设成不可转储。它一直等到标准输入关闭才退出。
func startHelper(t *testing.T, hidden bool) *helper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHideHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"="+strconv.FormatBool(hidden))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	h := &helper{cmd: cmd, stdin: stdin, pid: cmd.Process.Pid, hidden: hidden}
	t.Cleanup(func() {
		_, _ = io.WriteString(h.stdin, "quit\n")
		_ = h.stdin.Close()
		_ = cmd.Wait()
	})
	// 等它报告就绪（最多 10 秒：测试程序自己再启动一份要一点时间）
	line := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if s := strings.TrimSpace(sc.Text()); strings.HasPrefix(s, "READY ") {
				line <- strings.TrimPrefix(s, "READY ")
				return
			}
		}
		line <- ""
	}()
	var state string
	select {
	case state = <-line:
	case <-time.After(10 * time.Second):
		t.Fatalf("helper (hidden=%v) did not report readiness", hidden)
	}
	want := "dumpable=1"
	if hidden {
		want = "dumpable=0"
	}
	if state != want {
		t.Fatalf("helper (hidden=%v) reported %q, want %q", hidden, state, want)
	}
	return h
}

// openMem 打开 /proc/<进程号>/mem。打不打得开在这一步就有结论（内核在打开时就判断有没有资格），不读任何内容。
func openMem(pid int) error {
	f, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err == nil {
		_ = f.Close()
	}
	return err
}

// TestHideHelperProcess 是子进程那一半（只在带 helperEnv 时做事）。
func TestHideHelperProcess(t *testing.T) {
	v := os.Getenv(helperEnv)
	if v == "" {
		t.Skip("helper process: only runs when started by another test")
	}
	hidden := v == "true"
	if hidden {
		if err := Hide(); err != nil {
			fmt.Println("READY error: " + err.Error())
			os.Exit(3)
		}
	}
	d, err := Dumpable()
	if err != nil {
		fmt.Println("READY error: " + err.Error())
		os.Exit(3)
	}
	fmt.Printf("READY dumpable=%d\n", boolInt(d))
	// 等到标准输入关闭
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestHideBlocksProcMemFromSameUser：可转储的子进程，同用户的父进程打得开它的 /proc/<进程号>/mem；
// 设成不可转储之后就打不开了，它的 fd 目录也列不了。
func TestHideBlocksProcMemFromSameUser(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root has CAP_SYS_PTRACE and is not subject to this restriction; run as a regular user")
	}
	if scope := yamaScope(); scope >= 2 {
		t.Skipf("ptrace_scope=%d: only administrators may trace, the control case cannot be exercised", scope)
	}
	plain := startHelper(t, false)
	hidden := startHelper(t, true)

	if err := openMem(plain.pid); err != nil {
		t.Fatalf("control: /proc/%d/mem of a dumpable child should open for the same user, got %v", plain.pid, err)
	}
	if err := openMem(hidden.pid); err == nil {
		t.Fatalf("/proc/%d/mem still opens after Hide()", hidden.pid)
	}
	if _, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", hidden.pid)); err == nil {
		t.Errorf("/proc/%d/fd is still listable after Hide()", hidden.pid)
	}
	if _, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", plain.pid)); err != nil {
		t.Errorf("control: /proc/%d/fd of a dumpable child should be listable, got %v", plain.pid, err)
	}
}

// TestHideDoesNotCarryIntoExecutedChildren：不可转储只作用于调用它的那个进程映像；它 exec 出去的子进程照常是可转储的
// （作业步骤里的调试工具不受影响）。
func TestHideDoesNotCarryIntoExecutedChildren(t *testing.T) {
	if err := Hide(); err != nil {
		t.Skipf("Hide is unavailable here: %v", err)
	}
	if d, err := Dumpable(); err != nil || d {
		t.Fatalf("after Hide() the process should not be dumpable (dumpable=%v, err=%v)", d, err)
	}
	// 设成不可转储之后，/proc/self 下属于「只有属主能读」的文件（mem、environ、fd 目录）的属主变成了 root，普通用户连自己的
	// 也读不了；谁都能读的文件（maps、stat、status）照常能读。Runner 不读前面那几种，这里核对后面这种。
	b, err := os.ReadFile("/proc/self/maps")
	if err != nil || len(b) == 0 {
		t.Fatalf("/proc/self/maps should stay readable for the process itself (len=%d, err=%v)", len(b), err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestHideChildReportsDumpable$", "-test.v")
	cmd.Env = append(os.Environ(), hideChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child run: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "CHILD_DUMPABLE=1") {
		t.Fatalf("a process started after Hide() should be dumpable again; output:\n%s", out)
	}
}

// hideChildEnv 标出「上一条用例启动的子进程」（不带它时那条用例直接跳过）。
const hideChildEnv = "OHPCD_SEAL_HIDE_CHILD"

// TestHideChildReportsDumpable 是上一条用例启动的子进程那一半：只报告自己是不是可转储的。
func TestHideChildReportsDumpable(t *testing.T) {
	if os.Getenv(hideChildEnv) != "1" {
		t.Skip("child probe: only meaningful when started by TestHideDoesNotCarryIntoExecutedChildren")
	}
	d, err := Dumpable()
	if err != nil {
		t.Fatalf("Dumpable: %v", err)
	}
	fmt.Printf("CHILD_DUMPABLE=%d\n", boolInt(d))
}

// TestHideIsIdempotent：重复设置不报错，状态不变。
func TestHideIsIdempotent(t *testing.T) {
	if err := Hide(); err != nil {
		t.Skipf("Hide is unavailable here: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := Hide(); err != nil {
			t.Fatalf("Hide() #%d: %v", i+1, err)
		}
	}
	if d, _ := Dumpable(); d {
		t.Fatal("process is dumpable after repeated Hide()")
	}
}
