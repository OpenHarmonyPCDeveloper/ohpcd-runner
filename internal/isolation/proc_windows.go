// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package isolation

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// exitSignal：Windows 没有信号语义。
func exitSignal(_ *exec.ExitError) string { return "" }

// Windows 没有进程组。一个步骤的进程连同它之后启动的后代装进一个作业对象，终止时整个作业一起结束。
// 只结束直接子进程是不够的：Git 自带的 bash 是一个启动器，真正的 bash 是它的子进程；
// 被结束的只有启动器时，步骤其实还在跑，输出还会继续写进日志。
// 作业对象要等进程启动之后才装得上（见 afterStart），这里无事可做。
func setProcessGroup(_ *exec.Cmd) {}

var (
	kernel32Job                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32Job.NewProc("CreateJobObjectW")
	procAssignProcessToJobObject = kernel32Job.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32Job.NewProc("TerminateJobObject")

	// 把进程装进作业对象，进程句柄要带的两项权限（WinAPI 的 PROCESS_TERMINATE 与 PROCESS_SET_QUOTA）
	processTerminate uint32 = 0x0001
	processSetQuota  uint32 = 0x0100

	jobsMu sync.Mutex
	jobs   = map[int]syscall.Handle{} // 子进程的进程号 → 它所在的作业对象的句柄
)

// afterStart 在子进程启动之后立刻调用，把它装进一个新的作业对象；晚于这一刻启动的后代自动在作业里。
// 装不上时（例如这台机器上的作业层级不允许再套一层）照旧只结束直接子进程。
func afterStart(cmd *exec.Cmd) {
	p := cmd.Process
	if p == nil {
		return
	}
	// 装进作业需要带 PROCESS_SET_QUOTA 与 PROCESS_TERMINATE 的进程句柄；os.Process 不交出它的句柄，这里自己开一份
	proc, err := syscall.OpenProcess(processTerminate|processSetQuota, false, uint32(p.Pid))
	if err != nil {
		return
	}
	defer syscall.CloseHandle(proc)
	job, _, _ := procCreateJobObjectW.Call(0, 0)
	if job == 0 {
		return
	}
	if ok, _, _ := procAssignProcessToJobObject.Call(job, uintptr(proc)); ok == 0 {
		_ = syscall.CloseHandle(syscall.Handle(job))
		return
	}
	jobsMu.Lock()
	jobs[p.Pid] = syscall.Handle(job)
	jobsMu.Unlock()
}

// afterWait 在子进程收尸之后调用，放掉作业对象的句柄。作业里还留着的进程（步骤有意留在后台的）
// 不受影响，与 Linux 上步骤结束后后台进程照旧存活一致。
func afterWait(cmd *exec.Cmd) {
	p := cmd.Process
	if p == nil {
		return
	}
	jobsMu.Lock()
	job, ok := jobs[p.Pid]
	delete(jobs, p.Pid)
	jobsMu.Unlock()
	if ok {
		_ = syscall.CloseHandle(job)
	}
}

// killGroup 结束整个作业（子进程与它的后代）；没装进作业对象时只结束直接子进程。
func killGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	jobsMu.Lock()
	job, ok := jobs[p.Pid]
	jobsMu.Unlock()
	if ok {
		_, _, _ = procTerminateJobObject.Call(uintptr(job), 1)
	}
	return p.Kill()
}

// openNonBlock：Windows 上打开文件没有非阻塞位，也没有命名管道文件能放在任务目录里冒充普通文件（见 openRegular）。
const openNonBlock = 0
