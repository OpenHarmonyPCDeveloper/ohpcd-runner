// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

// newArgsLauncher 给出一个只用来拼参数的 bwrapLauncher：不看主机上装没装 bwrap，也不起进程，所以在非 Linux 平台上
// 也能跑。辅助目录里的文件要从任务目录旁边拼出来，所以带一个任务目录（不建）。
func newArgsLauncher(t *testing.T) (*bwrapLauncher, *TaskDir) {
	t.Helper()
	l := &bwrapLauncher{
		basePath:       "",
		bwrapPath:      "/usr/bin/bwrap",
		systemdRunPath: "/usr/bin/systemd-run",
		runtimeDir:     "/run/user/4242",
		limits:         config.Limits{MemoryMax: "256M", CPUQuota: "150%", TasksMax: 64},
		hostRo:         hostRoCandidates,
		etcRo:          etcRoCandidates,
		inst:           "ab12",
		startSignal:    true,
		shell:          "/bin/sh",
	}
	dir := &TaskDir{TaskID: "abc123", Host: filepath.Join(t.TempDir(), "task-abc123"), Guest: SandboxWork}
	return l, dir
}

// has 返回 args 里紧跟 key 之后的值们（找不到返回 nil）
func has(args []string, key string, n int) []string {
	for i, a := range args {
		if a == key && i+n < len(args) {
			return args[i+1 : i+1+n]
		}
	}
	return nil
}

func contains(items []string, want string) bool {
	for _, x := range items {
		if x == want {
			return true
		}
	}
	return false
}

func TestBwrapArgsShape(t *testing.T) {
	b, dir := newArgsLauncher(t)
	args, err := b.bwrapArgs(dir, RunSpec{Command: []string{"/bin/sh", "-c", "echo hi"}, Cwd: "sub/dir", Env: []string{"FOO=bar", "HOME=/elsewhere"}})
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != "/usr/bin/bwrap" {
		t.Fatalf("第一个参数应是 bwrap 路径：%v", args[0])
	}
	for _, flag := range []string{"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--disable-userns", "--die-with-parent", "--new-session", "--proc", "--dev"} {
		if !strings.Contains(" "+strings.Join(args, " ")+" ", " "+flag+" ") {
			t.Errorf("缺少 %s", flag)
		}
	}
	if got := has(args, "--cap-drop", 1); got == nil || got[0] != "ALL" {
		t.Errorf("--cap-drop ALL 不对：%v", got)
	}
	if got := has(args, "--ro-bind", 2); got == nil || got[0] != "/usr" || got[1] != "/usr" {
		t.Errorf("/usr 应只读带进沙箱：%v", got)
	}
	if got := has(args, "--bind", 2); got == nil || got[0] != dir.Host || got[1] != "/work" {
		t.Errorf("任务目录应绑到 /work：%v", got)
	}
	if got := has(args, "--chdir", 1); got == nil || got[0] != "/work/sub/dir" {
		t.Errorf("--chdir 不对：%v", got)
	}
	for _, f := range syntheticEtc {
		found := false
		for i := 0; i+2 < len(args); i++ {
			if args[i] == "--ro-bind" && args[i+1] == filepath.Join(auxDir(dir), f) && args[i+2] == "/etc/"+f {
				found = true
			}
		}
		if !found {
			t.Errorf("合成 /etc/%s 没有绑进沙箱", f)
		}
	}
	// 环境只经 --setenv；HOME / TMPDIR 永远是最后两个（重复键后者胜）
	sets := map[string]string{}
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--setenv" {
			sets[args[i+1]] = args[i+2]
		}
	}
	if sets["FOO"] != "bar" || sets["HOME"] != "/tmp/home" || sets["TMPDIR"] != "/tmp" {
		t.Errorf("沙箱环境不对：%v", sets)
	}
	// -- 之后是「先报启动信号、再原样执行作业」的那段 shell，作业命令与参数原样跟在它后面
	job := argsAfterSeparator(t, args)
	want := []string{"/bin/sh", "-c", sandboxStartWrapper, "ohpcd-job", "/bin/sh", "-c", "echo hi"}
	if strings.Join(job, " ") != strings.Join(want, " ") {
		t.Errorf("-- 之后应是启动信号包装 + 任务命令：\n得到 %v\n应为 %v", job, want)
	}
}

func argsAfterSeparator(t *testing.T, args []string) []string {
	t.Helper()
	for i, a := range args {
		if a == "--" {
			return args[i+1:]
		}
	}
	t.Fatalf("参数里没有 --：%v", args)
	return nil
}

func TestBwrapArgsReject(t *testing.T) {
	b, dir := newArgsLauncher(t)
	base := RunSpec{Command: []string{"/bin/sh", "-c", "true"}}
	for name, spec := range map[string]RunSpec{
		"绝对路径 cwd": {Command: base.Command, Cwd: "/etc"},
		"越界 cwd":   {Command: base.Command, Cwd: "../x"},
		"反斜杠 cwd":  {Command: base.Command, Cwd: `a\b`},
		"非法变量名":    {Command: base.Command, Env: []string{"BAD-NAME=1"}},
		"空命令":      {},
	} {
		if _, err := b.bwrapArgs(dir, spec); err == nil {
			t.Errorf("%s：应拒绝", name)
		}
	}
}

// 沙箱里最后执行的命令：靠启动信号时是「包装 + 作业命令」，不靠时（或者沙箱里没有 shell）就是作业命令本身。
func TestBwrapJobCommandStartSignal(t *testing.T) {
	job := []string{"/usr/bin/make", "-C", "build", "all"}
	b, _ := newArgsLauncher(t)
	wrapped := b.jobCommand(RunSpec{Command: job})
	want := []string{"/bin/sh", "-c", sandboxStartWrapper, "ohpcd-job", "/usr/bin/make", "-C", "build", "all"}
	if strings.Join(wrapped, " ") != strings.Join(want, " ") {
		t.Errorf("应先报启动信号再原样执行作业：得到 %v", wrapped)
	}
	// 包装先往 ExtraFiles 交下来的那个描述符写一个字节，再用 exec 原样换成作业（进程号、参数、环境都不变）
	if !strings.HasPrefix(sandboxStartWrapper, "echo x 2>/dev/null >&3; exec ") {
		t.Errorf("启动信号包装的写法变了：%q", sandboxStartWrapper)
	}
	if startSignalFD != 3 {
		t.Errorf("启动信号用的是 ExtraFiles 的第 0 项，在子进程里应是描述符 3：%d", startSignalFD)
	}

	b.startSignal = false
	if got := b.jobCommand(RunSpec{Command: job}); strings.Join(got, " ") != strings.Join(job, " ") {
		t.Errorf("不靠启动信号时应原样执行作业命令：得到 %v", got)
	}
	b.startSignal, b.shell = true, ""
	if got := b.jobCommand(RunSpec{Command: job}); strings.Join(got, " ") != strings.Join(job, " ") {
		t.Errorf("沙箱里没有 shell 时应原样执行作业命令：得到 %v", got)
	}
}

func TestBwrapCommandScope(t *testing.T) {
	b, dir := newArgsLauncher(t)
	b.useScope = true
	spec := RunSpec{Command: []string{"/bin/sh", "-c", "true"}, Env: []string{"A=1"}}
	cmd, env, unit, cgroup, err := b.command(dir, spec)
	if err != nil {
		t.Fatal(err)
	}
	if cmd[0] != "/usr/bin/systemd-run" {
		t.Fatalf("套 scope 时第一段应是 systemd-run：%v", cmd[0])
	}
	for _, want := range []string{"--user", "--scope", "--quiet", "--collect", "-p", "MemoryMax=256M", "-p", "MemorySwapMax=0", "-p", "CPUQuota=150%", "-p", "TasksMax=64", "-p", "OOMPolicy=kill"} {
		if !contains(cmd, want) {
			t.Errorf("缺少 %s", want)
		}
	}
	if !strings.HasPrefix(unit, "ohpcd-task-") {
		t.Errorf("单元名不对：%s", unit)
	}
	if cgroup != filepath.Join(auxDir(dir), "cgroup.txt") {
		t.Errorf("证据文件应在 aux 目录：%s", cgroup)
	}
	if got := has(cmd, "ohpcd-launch", 1); got == nil || got[0] != cgroup {
		t.Errorf("launcher 应收到证据文件路径：%v", cmd)
	}
	if !strings.Contains(strings.Join(cmd, " "), "/usr/bin/env -i PATH=") {
		t.Errorf("进 bwrap 前应 env -i 清空环境：%v", cmd)
	}
	if !contains(env, "XDG_RUNTIME_DIR=/run/user/4242") || !contains(env, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/4242/bus") {
		t.Errorf("建 scope 要连 user manager：%v", env)
	}
	_, _, unit2, _, _ := b.command(dir, spec)
	if unit2 == unit {
		t.Errorf("每个任务的 scope 单元名应不同：%s", unit)
	}

	b.useScope = false
	cmd, env, unit, cgroup, _ = b.command(dir, spec)
	if cmd[0] != "/usr/bin/env" || cmd[1] != "-i" || unit != "" || cgroup != "" || len(env) != 1 || !strings.HasPrefix(env[0], "PATH=") {
		t.Errorf("不套 scope 时应直接 env -i 起 bwrap：%v %v", cmd, env)
	}
}

// 沙箱有没有搭起来：收到了沙箱里的启动信号，之后的失败都是作业自己的；没有信号时按标准错误里的 bwrap 报错行判断。
// 第一条是安全审计 R-08 的回归用例（作业伪造「bwrap: 」行，冒充沙箱没搭起来）。
func TestBwrapSetupFailed(t *testing.T) {
	const forged = "bwrap: Can't find source path /x: No such file or directory\n"
	cases := []struct {
		name          string
		useScope      bool
		res           RunResult
		cgroupWritten bool
		started       bool
		want          bool
	}{
		{"作业伪造 bwrap 报错行并以 1 退出：沙箱已经启动，算作业失败", true, RunResult{Code: 1, Stderr: []byte(forged)}, true, true, false},
		{"作业要运行的程序不存在：作业失败", true, RunResult{Code: 127, Stderr: []byte("ohpcd-job: 1: exec: /nope: not found\n")}, true, true, false},
		{"作业以 1 退出、没有报错行", false, RunResult{Code: 1}, false, true, false},
		{"沙箱没搭起来：bwrap 自己报错，没有启动信号", false, RunResult{Code: 1, Stderr: []byte(forged)}, false, false, true},
		{"套了 scope、证据文件没有写出来：scope 没建起来", true, RunResult{Code: 1}, false, false, true},
		{"套了 scope、证据文件写出来了，bwrap 报错、没有启动信号", true, RunResult{Code: 1, Stderr: []byte(forged)}, true, false, true},
		{"systemd-run 自己报错", true, RunResult{Code: 1, Stderr: []byte("Failed to start transient scope unit: declined\n")}, false, false, true},
		{"启动信号不可用的机器上，作业伪造的报错行仍按旧办法判断（退回原有行为）", false, RunResult{Code: 1, Stderr: []byte(forged)}, false, false, true},
		{"工作目录在沙箱里不存在：作业写错了", false, RunResult{Code: 1, Stderr: []byte("bwrap: Can't chdir to /work/x: No such file or directory\n")}, false, false, false},
		{"以 1 退出，但不是 bwrap 的报错行", false, RunResult{Code: 1, Stderr: []byte("make: *** [Makefile:3: all] Error 1\n")}, false, false, false},
		{"作业成功", false, RunResult{Code: 0}, false, true, false},
		{"作业以 2 退出", false, RunResult{Code: 2, Stderr: []byte(forged)}, false, false, false},
		{"超时", false, RunResult{Code: -1, TimedOut: true}, false, true, false},
		{"中止", false, RunResult{Code: -1, Aborted: true, Stderr: []byte(forged)}, false, false, false},
		{"被信号杀死", false, RunResult{Code: -1, Signal: "killed"}, false, true, false},
	}
	for _, c := range cases {
		b, _ := newArgsLauncher(t)
		b.useScope = c.useScope
		if got := b.setupFailed(&c.res, c.cgroupWritten, c.started); got != c.want {
			t.Errorf("%s：setupFailed=%t，应为 %t", c.name, got, c.want)
		}
	}
}
