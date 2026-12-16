// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

func skipNoBwrap(t *testing.T) {
	t.Helper()
	skipNoShell(t)
	if !exists("/usr/bin/bwrap") {
		t.Skip("没有 /usr/bin/bwrap：bwrap 测试只在装了 bubblewrap 的 Linux 上跑")
	}
}

func newTestBwrap(t *testing.T, useScope bool) *BwrapBackend {
	t.Helper()
	b, err := NewBwrap(t.TempDir(), "", config.Limits{MemoryMax: "256M", CPUQuota: "150%", TasksMax: 64})
	if err != nil {
		t.Fatal(err)
	}
	b.bwrapPath, b.systemdRunPath = "/usr/bin/bwrap", "/usr/bin/systemd-run"
	b.useScope = useScope
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	return b
}

const sandboxProbe = `echo "uid=$(id -u)"
echo "user=$(id -un)"
echo "home=$HOME"
echo "host=$(hostname)"
[ -e /root ] && echo root=yes || echo root=no
[ -w /usr ] && echo usr=rw || echo usr=ro
echo "leak=${OHPCD_TEST_LEAK:-unset}"
echo "vars=$(env | wc -l)"
echo "net=$(awk 'NR>2{gsub(":","",$1); printf "%s,", $1}' /proc/net/dev)"
echo "passwd=$(grep -c . /etc/passwd)"
touch /work/wrote && echo work=rw
cd /work && pwd`

func kvOf(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

func TestBwrapRunSandbox(t *testing.T) {
	skipNoBwrap(t)
	t.Setenv("OHPCD_TEST_LEAK", "x")
	b := newTestBwrap(t, exists(os.Getenv("XDG_RUNTIME_DIR")+"/bus"))
	dir, err := b.Prepare("run-1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r, err := b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", sandboxProbe}, Env: b.BaseEnv(), Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("沙箱里跑探针失败（scope=%t）：%v", b.useScope, err)
	}
	kv := kvOf(string(r.Stdout))
	if r.Code != 0 {
		t.Fatalf("退出码 %d：%s", r.Code, tail(string(r.Stderr), 300))
	}
	if kv["uid"] != strconv.Itoa(os.Getuid()) || kv["user"] != "runner" {
		t.Errorf("沙箱里的身份应是合成 passwd 里的 runner + 宿主 uid：%v", kv)
	}
	for k, want := range map[string]string{"home": "/tmp/home", "host": "ohpcd-task", "root": "no", "usr": "ro", "leak": "unset", "net": "lo,", "work": "rw", "passwd": "1"} {
		if kv[k] != want {
			t.Errorf("%s=%q，应为 %q", k, kv[k], want)
		}
	}
	if n, _ := strconv.Atoi(kv["vars"]); n > len(b.BaseEnv())+2 {
		t.Errorf("沙箱环境应只有 --setenv 给的那些：%d 个", n)
	}
	if _, err := os.Stat(filepath.Join(dir.Host, "wrote")); err != nil {
		t.Errorf("沙箱里的 /work 应就是任务目录：%v", err)
	}
	ev := b.Evidence(dir)
	if b.useScope {
		if !scopeUnitRe.MatchString(ev["cgroup"]) || ev["memory_max"] != strconv.Itoa(256<<20) || ev["pids_max"] != "64" || !cpuQuotaIs(ev["cpu_max"], 1.5) {
			t.Errorf("scope 证据应带真实 cgroup 与上限：%v", ev)
		}
	} else if len(ev) != 0 {
		t.Errorf("没有 scope 就不该有 cgroup 证据：%v", ev)
	}
	if !b.Cleanup(dir) {
		t.Error("清理后任务目录与 aux 目录都应不存在")
	}
}

// cpuQuotaIs：cgroup 的 cpu.max 是「配额 周期」（微秒）；比值等于要的核数倍数即成立。
func cpuQuotaIs(cpuMax string, cores float64) bool {
	q, p, ok := strings.Cut(cpuMax, " ")
	if !ok {
		return false
	}
	quota, err1 := strconv.ParseFloat(q, 64)
	period, err2 := strconv.ParseFloat(p, 64)
	return err1 == nil && err2 == nil && period > 0 && quota/period == cores
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// 辅助目录不进沙箱：合成的 /etc、cgroup 证据、作业日志（ci.actions）都放在那里，任务进程连它的宿主路径都看不到，
// 更改不了里面的文件——作业日志必须放在作业写不到的地方（PROTOCOL §3.14）。
func TestBwrapAuxDirInvisibleInSandbox(t *testing.T) {
	skipNoBwrap(t)
	b := newTestBwrap(t, exists(os.Getenv("XDG_RUNTIME_DIR")+"/bus"))
	dir, err := b.Prepare("aux-1")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup(dir)
	aux := dir.AuxDir()
	if aux != dir.Host+".etc" {
		t.Errorf("辅助目录应是任务目录的同级目录：<Host>.etc，得到 %q", aux)
	}
	logFile := filepath.Join(aux, "job-log.ndjson")
	if err := os.WriteFile(logFile, []byte("runner-only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := fmt.Sprintf(`if [ -e %q ]; then echo log=visible; else echo log=hidden; fi; `, logFile) +
		fmt.Sprintf(`(echo tampered > %q) 2>/dev/null && echo write=ok || echo write=denied; `, logFile) +
		fmt.Sprintf(`[ -e %q ] && echo parent=visible || echo parent=hidden; ls -a /work | tr '\n' ' '`, aux)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r, err := b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", probe}, Env: b.BaseEnv(), Timeout: 30 * time.Second})
	if err != nil || r.Code != 0 {
		t.Fatalf("沙箱里跑探针失败：%+v %v", r, err)
	}
	out := string(r.Stdout)
	for _, want := range []string{"log=hidden", "write=denied", "parent=hidden"} {
		if !strings.Contains(out, want) {
			t.Errorf("沙箱里应看不到也写不到辅助目录，缺 %q：%s", want, out)
		}
	}
	if strings.Contains(out, "job-log") {
		t.Errorf("任务目录（/work）里不该出现日志文件：%s", out)
	}
	if data, err := os.ReadFile(logFile); err != nil || string(data) != "runner-only\n" {
		t.Errorf("沙箱里的写入不该改动日志文件：%q %v", data, err)
	}
	if !b.Cleanup(dir) {
		t.Error("清理后任务目录与辅助目录都应不存在")
	}
}

// bwrap 后端同样支持可选的合并输出入口；不传时行为不变。
func TestBwrapRunMergedOutput(t *testing.T) {
	skipNoBwrap(t)
	b := newTestBwrap(t, exists(os.Getenv("XDG_RUNTIME_DIR")+"/bus"))
	dir, err := b.Prepare("merge-1")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup(dir)
	spec := func(rec *outputRecorder) RunSpec {
		return RunSpec{Command: []string{Shell(), "-c", "printf 'out-1\\n'; printf 'err-1\\n' >&2; printf 'out-2'"}, Env: b.BaseEnv(), Timeout: 30 * time.Second, Output: rec}
	}
	plain, err := b.Run(context.Background(), dir, spec(nil))
	if err != nil || plain.Code != 0 || string(plain.Stdout) != "out-1\nout-2" || string(plain.Stderr) != "err-1\n" {
		t.Fatalf("不传 Output：结果应与从前一样：%+v %v", plain, err)
	}
	rec := &outputRecorder{}
	merged, err := b.Run(context.Background(), dir, spec(rec))
	if err != nil || merged.Code != 0 || string(merged.Stdout) != "out-1\nout-2" || string(merged.Stderr) != "err-1\n" {
		t.Fatalf("传了 Output：子进程照常跑完，两路尾巴不变：%+v %v", merged, err)
	}
	if rec.joined(StreamOut) != "out-1\nout-2" || rec.joined(StreamErr) != "err-1\n" {
		t.Errorf("合并输出入口应按流收到沙箱里的全部输出：out=%q err=%q", rec.joined(StreamOut), rec.joined(StreamErr))
	}
}

func TestBwrapRunExitAndTimeout(t *testing.T) {
	skipNoBwrap(t)
	b := newTestBwrap(t, false)
	dir, _ := b.Prepare("run-2")
	ctx := context.Background()
	r, err := b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", "echo out; echo err >&2; exit 7"}, Env: b.BaseEnv(), Timeout: 10 * time.Second})
	if err != nil || r.Code != 7 {
		t.Fatalf("应原样带回任务的退出码 7：%v %v", r, err)
	}
	if !strings.Contains(string(r.Stdout), "out") || !strings.Contains(string(r.Stderr), "err") {
		t.Errorf("输出尾巴应带回：%q %q", r.Stdout, r.Stderr)
	}
	start := time.Now()
	r, err = b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", "sleep 30"}, Env: b.BaseEnv(), Timeout: time.Second})
	if err != nil || !r.TimedOut || time.Since(start) > 20*time.Second {
		t.Fatalf("超时应杀掉沙箱并如实报 timed_out：%v %v（用时 %s）", r, err, time.Since(start))
	}
}

func TestBwrapSetupFailureIsInfra(t *testing.T) {
	skipNoShell(t)
	b := newTestBwrap(t, true)
	b.systemdRunPath = "/bin/false" // scope 建不出来：任务命令根本没起过
	dir, _ := b.Prepare("run-3")
	if _, err := b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "true"}, Env: b.BaseEnv(), Timeout: 5 * time.Second}); err == nil || !strings.Contains(err.Error(), "沙箱启动失败") {
		t.Errorf("scope 没搭起来应是基础设施错误：%v", err)
	}
	b.useScope = false
	b.bwrapPath = "/nonexistent/bwrap"
	r, err := b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "true"}, Env: b.BaseEnv(), Timeout: 5 * time.Second})
	if err != nil || r.Code != 127 {
		t.Errorf("bwrap 不存在应带回 env 的 127：%v %v", r, err)
	}
}

func TestBwrapSelfCheckHonest(t *testing.T) {
	skipNoBwrap(t)
	scoped := exists(os.Getenv("XDG_RUNTIME_DIR") + "/bus")
	want := map[bool]string{true: Strong, false: Workspace}[scoped]
	b := newTestBwrap(t, scoped)
	caps, detail, err := b.SelfCheck(context.Background())
	if err != nil {
		if !scoped {
			t.Fatalf("不套 scope 的自评不应失败：%v %v", err, detail)
		}
		// 有 user manager 但 scope 没建起来：退回只测命名空间
		b = newTestBwrap(t, false)
		want = Workspace
		if caps, detail, err = b.SelfCheck(context.Background()); err != nil {
			t.Fatalf("自评失败：%v %v", err, detail)
		}
	}
	if !caps.Namespaces || !caps.NetworkIsolated {
		t.Fatalf("装了 bwrap 的 Linux 上命名空间与无网络应成立：%+v %v", caps, detail)
	}
	if caps.CgroupLimits != b.useScope {
		t.Errorf("cgroup 上限应与是否套 scope 一致：%+v（useScope=%t）", caps, b.useScope)
	}
	if b.Level() != want || b.MaxLevel() != want {
		t.Errorf("级别应如实为 %s：%s / %s", want, b.Level(), b.MaxLevel())
	}
	b.SetLevel(Strong)
	if b.Level() != want {
		t.Errorf("SetLevel 不得往高报：%s", b.Level())
	}
	b.SetLevel(Degraded)
	if b.Level() != Degraded {
		t.Errorf("应允许往低报到 degraded：%s", b.Level())
	}
}

func TestSelectWithoutBwrap(t *testing.T) {
	opt := SelectOptions{WorkRoot: t.TempDir(), PlatformLevel: Workspace, BwrapPath: "/nonexistent/bwrap", SystemdRunPath: "/nonexistent/systemd-run"}
	b, a, err := Select(opt)
	if err != nil || b.Kind() != "workspace" || b.Level() != Workspace {
		t.Fatalf("没有 bwrap 应回工作目录后端：%v %v %v", b, a, err)
	}
	if len(a.Notes) == 0 || a.Notes[0] == "" {
		t.Errorf("降级原因应写进 Notes：%v", a.Notes)
	}
	if _, _, err := Select(opt); err != nil {
		t.Fatal(err)
	}
	opt.Isolation = "strong"
	if _, _, err := Select(opt); !errors.Is(err, config.ErrConfig) {
		t.Errorf("本机只到 workspace 却要登记 strong：应配置错误（不得虚报）：%v", err)
	}
	opt.Isolation = "degraded"
	b, a, err = Select(opt)
	if err != nil || b.Level() != Degraded || a.Level != Degraded {
		t.Errorf("显式往低报应允许：%v %v", a, err)
	}
}

func TestSelectWithBwrap(t *testing.T) {
	skipNoBwrap(t)
	scoped := exists(os.Getenv("XDG_RUNTIME_DIR") + "/bus")
	b, a, err := Select(SelectOptions{WorkRoot: t.TempDir(), PlatformLevel: Workspace, Limits: config.Limits{MemoryMax: "128M", CPUQuota: "100%", TasksMax: 32}})
	if err != nil {
		t.Fatal(err)
	}
	if b.Kind() != "bwrap" || a.Backend != "bwrap" || b.MaxLevel() != Strong {
		t.Fatalf("装了 bwrap 且探针通过应采用 bwrap 后端：%+v", a)
	}
	want := map[bool]string{true: Strong, false: Workspace}[scoped]
	if b.Level() != want || a.Level != want {
		t.Errorf("级别应如实为 %s：%s（notes=%v）", want, b.Level(), a.Notes)
	}
	if (want == Strong) != (a.Caps.Namespaces && a.Caps.CgroupLimits && a.Caps.NetworkIsolated) {
		t.Errorf("caps 与级别不一致：%+v", a.Caps)
	}
	if !scoped && !regexp.MustCompile(`只到 workspace`).MatchString(strings.Join(a.Notes, " ")) {
		t.Errorf("没到 strong 时 Notes 应说明： %v", a.Notes)
	}
	b.SetLevel(Workspace)
	if b.Level() != Workspace || b.MaxLevel() != Strong {
		t.Errorf("往低报只改登记级别：%s / %s", b.Level(), b.MaxLevel())
	}
	// 显式 strong：本机自评到得了就通过，到不了就配置错误——两种都对，不能出现「登记了 strong 但 caps 不齐」
	sb, sa, err := Select(SelectOptions{WorkRoot: t.TempDir(), PlatformLevel: Workspace, Isolation: "strong"})
	if err != nil {
		if scoped {
			t.Errorf("本机能到 strong，显式 strong 不该报错：%v（notes=%v）", err, sa.Notes)
		}
		return
	}
	if sb.Level() != Strong || !sa.Caps.CgroupLimits {
		t.Errorf("显式 strong 登记成功时三件必须齐：%s %+v", sb.Level(), sa.Caps)
	}
}

// Select 把工作目录换成绝对路径：任务目录是作业步骤的当前目录，交给作业步骤的路径（步骤脚本就在任务目录里）
// 必须是从根算起的。2026-12-14 在鸿蒙电脑上用相对的工作目录启动 GitHub 任务来源的 Runner，第一个 run 步骤
// 找不到自己的脚本（退出码 127）。
func TestSelectMakesWorkRootAbsolute(t *testing.T) {
	t.Chdir(t.TempDir())
	opt := SelectOptions{WorkRoot: "work", PlatformLevel: Workspace, BwrapPath: "/nonexistent/bwrap", SystemdRunPath: "/nonexistent/systemd-run"}
	b, _, err := Select(opt)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := b.Prepare("sel-1")
	if err != nil {
		t.Fatal(err)
	}
	script, err := dir.TaskPath(".ohpcd-ci/steps/01.sh")
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"任务目录": dir.Host, "步骤脚本": script} {
		if !filepath.IsAbs(p) {
			t.Errorf("%s应是绝对路径：%q", name, p)
		}
	}
}

// 只用工作目录后端（GitHub 任务来源没有指定隔离级别时）：不试 bwrap 后端，自评结果里不写它，登记的级别是平台上
// 如实达到的级别。平台上限按鸿蒙电脑取 degraded：以前没有指定时按 workspace 去选，在鸿蒙电脑上启动就报配置错误。
func TestSelectWorkspaceOnly(t *testing.T) {
	opt := SelectOptions{WorkRoot: t.TempDir(), PlatformLevel: Degraded, WorkspaceOnly: true, BwrapPath: "/nonexistent/bwrap", SystemdRunPath: "/nonexistent/systemd-run"}
	b, a, err := Select(opt)
	if err != nil || b.Kind() != "workspace" || b.Level() != Degraded || a.Backend != "workspace" || a.Level != Degraded {
		t.Fatalf("只用工作目录后端时应如实登记 %s：%+v %v", Degraded, a, err)
	}
	if len(a.Notes) != 0 {
		t.Errorf("不试 bwrap 后端时自评结果里不应有关于它的说明：%v", a.Notes)
	}
	// 显式指定的级别高于本机如实达到的级别：仍然是配置错误（不得虚报）。
	for _, level := range []string{Workspace, Strong} {
		opt.Isolation = level
		if _, _, err := Select(opt); !errors.Is(err, config.ErrConfig) {
			t.Errorf("只到 %s 却要登记 %s：应配置错误：%v", Degraded, level, err)
		}
	}
}

// 装了 bwrap 的机器上，只用工作目录后端时也不采用 bwrap 后端：bwrap 后端里没有网络，GitHub 的作业步骤要联网。
func TestSelectWorkspaceOnlySkipsBwrap(t *testing.T) {
	skipNoBwrap(t)
	b, a, err := Select(SelectOptions{WorkRoot: t.TempDir(), PlatformLevel: Workspace, WorkspaceOnly: true})
	if err != nil || b.Kind() != "workspace" || b.Level() != Workspace || a.Backend != "workspace" {
		t.Fatalf("只用工作目录后端时应采用工作目录后端：%s %s %+v %v", b.Kind(), b.Level(), a, err)
	}
}
