// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeExecArgs：一个假的 bwrap（或假的 systemd-run）——不建沙箱，只把 -- 之后的命令原样执行。
// 用来在没有 bubblewrap 的机器上也走一遍「启动信号包装 → 作业」这一段。
const fakeExecArgs = `while [ $# -gt 0 ]; do
	if [ "$1" = "--" ]; then shift; exec "$@"; fi
	shift
done
echo "bwrap: no command given" >&2
exit 1
`

// forgedSetupLine：作业伪造的「沙箱没搭起来」——往标准错误打印一行 bwrap 的报错，再以 1 退出。
const forgedSetupLine = `echo "bwrap: Can't find source path /nope: No such file or directory" >&2; exit 1`

// writeScript 在临时目录里写一个可执行的 shell 脚本，返回路径。
func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func skipNoEnv(t *testing.T) {
	t.Helper()
	if !exists("/usr/bin/env") {
		t.Skip("没有 /usr/bin/env：进沙箱前要用它清空环境")
	}
}

// 作业伪造 bwrap 的报错行（安全审计 R-08）：沙箱搭好之后作业才开始运行，Runner 这时已经收到沙箱里的启动信号，
// 所以标准错误里的「bwrap: 」行不算「沙箱没搭起来」，按作业失败带回退出码与输出；作业要运行的程序不存在同样是
// 作业失败。这里用一个假的 bwrap 把判断固定下来，不依赖主机上装没装 bubblewrap。
func TestBwrapForgedSetupLineIsJobFailure(t *testing.T) {
	skipNoShell(t)
	skipNoEnv(t)
	b := newTestBwrap(t, false)
	b.bwrapPath = writeScript(t, "bwrap.sh", fakeExecArgs)
	dir, err := b.Prepare("forge-1")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := func(command []string) (*RunResult, error) {
		return b.Run(ctx, dir, RunSpec{Command: command, Env: b.BaseEnv(), Timeout: 10 * time.Second})
	}
	r, err := run([]string{Shell(), "-c", forgedSetupLine})
	if err != nil || r.Code != 1 || !strings.Contains(string(r.Stderr), "bwrap: Can't find source path") {
		t.Fatalf("作业伪造的 bwrap 报错行应按作业失败带回（退出码 1、输出保留）：%+v %v", r, err)
	}
	r, err = run([]string{"/nonexistent-prog-ohpcd"})
	if err != nil || r.Code != 127 {
		t.Fatalf("作业要运行的程序不存在应是作业失败（退出码 127），不是沙箱没搭起来：%+v %v", r, err)
	}
	r, err = run([]string{Shell(), "-c", "echo job-ok; exit 3"})
	if err != nil || r.Code != 3 || strings.TrimSpace(string(r.Stdout)) != "job-ok" {
		t.Fatalf("正常作业应不受影响：%+v %v", r, err)
	}

	// 这台机器上启动信号不可用时（自评没有确认）退回原有的判断：没有信号，这几行仍按 bwrap 自己的报错处理
	b.startSignal = false
	if r, err = run([]string{Shell(), "-c", forgedSetupLine}); err == nil || !strings.Contains(err.Error(), "沙箱启动失败") {
		t.Errorf("不靠启动信号时应按标准错误判断沙箱没搭起来：%+v %v", r, err)
	}
}

// 套了 scope 时启动链更长（systemd-run → 写证据的 launcher → env -i → bwrap）：Runner 交下来的描述符 3 要一路
// 传到沙箱里的包装才行。这里用一个假的 systemd-run 把这条链走一遍。
func TestBwrapStartSignalPassesScopeChain(t *testing.T) {
	skipNoShell(t)
	skipNoEnv(t)
	b := newTestBwrap(t, true)
	b.systemdRunPath = writeScript(t, "systemd-run.sh", fakeExecArgs)
	b.bwrapPath = writeScript(t, "bwrap.sh", fakeExecArgs)
	dir, err := b.Prepare("scope-1")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", forgedSetupLine}, Env: b.BaseEnv(), Timeout: 10 * time.Second})
	if err != nil || r.Code != 1 {
		t.Fatalf("启动信号应穿过整条启动链；作业伪造的报错行按作业失败带回：%+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(auxDir(dir), "cgroup.txt")); err != nil {
		t.Errorf("launcher 应已写下 cgroup 证据文件：%v", err)
	}
}

// 真 bwrap 上的回归（需要 bubblewrap）：作业打印「bwrap: …」并以 1 退出是作业失败；要运行的程序不存在也是作业
// 失败；正常作业照常。这台机器上收不到沙箱里的启动信号时这几条不成立，跳过（那台机器上退回按标准错误判断）。
func TestBwrapForgedSetupLineWithRealBwrap(t *testing.T) {
	skipNoBwrap(t)
	b := newTestBwrap(t, exists(os.Getenv("XDG_RUNTIME_DIR")+"/bus"))
	if !startSignalConfirmed(t, b) {
		t.Skip("这台机器上没有确认沙箱里的启动信号：退回按标准错误判断，见 TestBwrapSelfCheckReportsStartSignal")
	}
	dir, err := b.Prepare("real-1")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	run := func(command []string) (*RunResult, error) {
		return b.Run(ctx, dir, RunSpec{Command: command, Env: b.BaseEnv(), Timeout: 20 * time.Second})
	}
	r, err := run([]string{Shell(), "-c", forgedSetupLine})
	if err != nil || r.Code != 1 || !strings.Contains(string(r.Stderr), "bwrap: Can't find source path") {
		t.Fatalf("作业伪造的 bwrap 报错行应按作业失败带回：%+v %v", r, err)
	}
	r, err = run([]string{"/nonexistent-prog-ohpcd"})
	if err != nil || r.Code != 127 {
		t.Fatalf("作业要运行的程序不存在应是作业失败（退出码 127）：%+v %v", r, err)
	}
	r, err = run([]string{Shell(), "-c", "echo job-ok; exit 3"})
	if err != nil || r.Code != 3 || strings.TrimSpace(string(r.Stdout)) != "job-ok" {
		t.Fatalf("正常作业应不受影响：%+v %v", r, err)
	}
}

// startSignalConfirmed 自评一次，看这台机器上收不收得到沙箱里的启动信号；套 scope 的自评做不了时改试不套 scope。
func startSignalConfirmed(t *testing.T, b *BwrapBackend) bool {
	t.Helper()
	_, detail, err := b.SelfCheck(context.Background())
	if err != nil && b.useScope {
		b = newTestBwrap(t, false)
		_, detail, err = b.SelfCheck(context.Background())
	}
	if err != nil {
		t.Logf("自评没有完成：%v %v", detail, err)
		return false
	}
	return detail["start_signal"] == "ok"
}

// 沙箱真的没搭起来（让 bwrap 去绑定一个不存在的目录）：仍是基础设施错误「沙箱启动失败」，作业没有运行。
func TestBwrapRealSetupFailureIsInfra(t *testing.T) {
	skipNoBwrap(t)
	b := newTestBwrap(t, exists(os.Getenv("XDG_RUNTIME_DIR")+"/bus"))
	// 真 bwrap 外面包一层：多加一个注定失败的绑定，其余参数原样交给它
	b.bwrapPath = writeScript(t, "bwrap-fail.sh", `exec /usr/bin/bwrap --ro-bind /nonexistent-ohpcd-test-dir /mnt "$@"`+"\n")
	dir, err := b.Prepare("setup-1")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	begin := time.Now()
	r, err := b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", "touch /work/ran"}, Env: b.BaseEnv(), Timeout: 20 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "沙箱启动失败") || !strings.Contains(err.Error(), "nonexistent-ohpcd-test-dir") {
		t.Fatalf("沙箱没搭起来应是基础设施错误，并带出 bwrap 的报错：%+v %v", r, err)
	}
	if took := time.Since(begin); took > 1500*time.Millisecond {
		t.Errorf("没有启动信号时子进程一退出就该下结论，不应等满 %s：用时 %s", startSignalWait, took)
	}
	if r != nil {
		t.Errorf("沙箱没搭起来时不应带回作业结果：%+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir.Host, "ran")); !os.IsNotExist(err) {
		t.Errorf("沙箱没搭起来时作业不应运行：%v", err)
	}
}

// 自评详情里写明启动信号收没收到：收得到就靠它判断沙箱是否启动，收不到就退回按标准错误判断，并在详情里注明。
func TestBwrapSelfCheckReportsStartSignal(t *testing.T) {
	skipNoBwrap(t)
	b := newTestBwrap(t, exists(os.Getenv("XDG_RUNTIME_DIR")+"/bus"))
	_, detail, err := b.SelfCheck(context.Background())
	if err != nil && b.useScope {
		b = newTestBwrap(t, false)
		_, detail, err = b.SelfCheck(context.Background())
	}
	if err != nil {
		t.Fatalf("自评失败：%v %v", err, detail)
	}
	signal, ok := detail["start_signal"]
	if !ok {
		t.Fatalf("自评详情应写明启动信号收没收到：%v", detail)
	}
	switch {
	case b.usesStartSignal():
		if signal != "ok" {
			t.Errorf("靠启动信号判断时详情应写 ok：%q", signal)
		}
	default:
		if !strings.HasPrefix(signal, "unconfirmed") {
			t.Errorf("不靠启动信号时详情应注明原因：%q", signal)
		}
	}
}

// 启动信号管道本身：写端交给了子进程的描述符 3，读到字节就是收到了信号；子进程没有写就是没收到，并且子进程
// 一退出就给出结论，不会等满 startSignalWait。
// runWithWatcher 起一个子进程，等它退出后看启动信号到没到；返回结论与等待用时。
// 流程与后端里的一样：子进程启动之后马上关掉 Runner 这一侧的写端，再等它退出。
func runWithWatcher(t *testing.T, script string) (bool, time.Duration) {
	t.Helper()
	cmd := exec.Command(Shell(), "-c", script)
	sw, err := attachStartSignal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.ExtraFiles) != 1 {
		t.Fatalf("启动信号的写端应作为唯一的额外文件交给子进程：%v", cmd.ExtraFiles)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("%q：%v", script, err)
	}
	sw.releaseWriter()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("%q：%v", script, err)
	}
	begin := time.Now()
	got := sw.confirm()
	took := time.Since(begin)
	sw.close()
	return got, took
}

func TestStartWatcher(t *testing.T) {
	skipNoShell(t)
	if got, _ := runWithWatcher(t, "echo x >&3"); !got {
		t.Error("子进程往描述符 3 写了：应算收到了启动信号")
	}
	got, took := runWithWatcher(t, "true")
	if got {
		t.Error("子进程没有往描述符 3 写：应算没有启动信号")
	}
	if took > time.Second {
		t.Errorf("子进程退出、写端都关了：应马上给出结论，用时 %s", took)
	}
	// 作业留下的后台进程还攥着写端，管道读不到结尾；信号已经到了，同样马上给出结论
	got, took = runWithWatcher(t, `(sleep 3 >/dev/null 2>&1 &); echo x >&3`)
	if !got {
		t.Error("启动信号已到：即使还有进程攥着写端，也应算收到了")
	}
	if took > time.Second {
		t.Errorf("启动信号已到：不应等管道读到结尾，用时 %s", took)
	}
}

// bwrap 后端启动时的清理：上一次运行中断时留下的任务目录与辅助目录都要清掉（重试的任务不会带着上一次的旧内容
// 开始），名字不是 task- 开头的项不碰。
func TestBwrapSweepStale(t *testing.T) {
	b := newTestBwrap(t, false)
	old := []*TaskDir{}
	for _, id := range []string{"abc123", "selfcheck-1"} {
		dir, err := b.Prepare(id)
		if err != nil {
			t.Fatal(err)
		}
		old = append(old, dir)
		if err := os.WriteFile(filepath.Join(dir.Host, "leftover"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(b.workRoot, "other")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(b.workRoot, "task-note.txt")
	if err := os.WriteFile(staleFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleLink := filepath.Join(b.workRoot, "task-link")
	if err := os.Symlink(outside, staleLink); err != nil {
		t.Fatal(err)
	}

	res := b.SweepStale()
	if res.Directories != 6 {
		t.Errorf("应清掉 4 个目录（两个任务目录、两个辅助目录）、1 个文件、1 个符号链接，共 6 项：%+v", res)
	}
	for _, p := range []string{old[0].Host, old[0].AuxDir(), old[1].Host, old[1].AuxDir(), staleFile, staleLink} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("上一次运行留下的 %s 应已清掉：%v", p, err)
		}
	}
	for _, p := range []string{keep, filepath.Join(outside, "keep")} {
		if !exists(p) {
			t.Errorf("名字不是 task- 开头的项（以及符号链接指向的地方）不应被动：%s", p)
		}
	}
	if again := b.SweepStale(); again.Directories != 0 {
		t.Errorf("第二遍已没有可清的：%+v", again)
	}
}
