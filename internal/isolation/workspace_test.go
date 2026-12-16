// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

func skipNoShell(t *testing.T) {
	t.Helper()
	if Shell() == "" {
		t.Skip("没有 /bin/sh：进程类测试只在类 Unix 平台跑")
	}
}

func TestNewNeverOverclaims(t *testing.T) {
	if _, err := New(t.TempDir(), "", "strong", Degraded); !errors.Is(err, config.ErrConfig) {
		t.Errorf("degraded 平台不能登记 strong：%v", err)
	}
	if _, err := New(t.TempDir(), "", "workspace", Degraded); !errors.Is(err, config.ErrConfig) {
		t.Errorf("degraded 平台不能登记 workspace：%v", err)
	}
	b, err := New(t.TempDir(), "", "auto", Degraded)
	if err != nil || b.Level() != Degraded {
		t.Fatalf("auto 应取平台默认：%v %v", b, err)
	}
	b, err = New(t.TempDir(), "", "degraded", Workspace)
	if err != nil || b.Level() != Degraded {
		t.Fatalf("显式往低报应允许：%v %v", b, err)
	}
	b, err = New(t.TempDir(), "", "auto", Workspace)
	if err != nil || b.Level() != Workspace || b.Kind() != "workspace" {
		t.Fatalf("workspace 平台：%v %v", b, err)
	}
}

func TestSetLevelOnlyDownward(t *testing.T) {
	b, _ := New(t.TempDir(), "", "auto", Workspace)
	b.SetLevel(Degraded)
	if b.Level() != Degraded {
		t.Error("应允许往低报")
	}
	b.SetLevel(Strong)
	if b.Level() != Degraded {
		t.Error("不允许往高报")
	}
	b.SetLevel(Workspace)
	if b.Level() != Workspace {
		t.Error("回到平台上限应允许")
	}
}

func TestBaseEnvIsClosed(t *testing.T) {
	t.Setenv("OHPCD_RUNNER_SECRET_LEAK", "x")
	t.Setenv("HOME", "/home/leaker")
	b, _ := New(t.TempDir(), "", "auto", Workspace)
	env := b.BaseEnv()
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "SECRET_LEAK") || strings.Contains(joined, "/home/leaker") {
		t.Errorf("工位进程的环境变量不能漏给任务：%v", env)
	}
	if !strings.Contains(joined, "PATH=") || !strings.Contains(joined, "OHPCD_SANDBOX=workspace") {
		t.Errorf("基础变量不全：%v", env)
	}
	if b, _ := New(t.TempDir(), "/custom/bin", "auto", Workspace); !strings.Contains(strings.Join(b.BaseEnv(), "\n"), "PATH=/custom/bin") {
		t.Error("宿主给的 PATH 应生效")
	}
}

func TestLevelForAndRank(t *testing.T) {
	if Rank(Strong) <= Rank(Workspace) || Rank(Workspace) <= Rank(Degraded) || Rank("nope") != 0 {
		t.Error("级别排序不对")
	}
	if LevelFor(Caps{Namespaces: true, CgroupLimits: true, NetworkIsolated: true}, Degraded) != Strong {
		t.Error("三件齐备才是 strong")
	}
	if LevelFor(Caps{Namespaces: true, CgroupLimits: true}, Degraded) != Degraded {
		t.Error("缺一件就不是 strong")
	}
}

func TestWorkspacePrepareRunCleanup(t *testing.T) {
	skipNoShell(t)
	root := t.TempDir()
	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := b.Prepare("job-1")
	if err != nil {
		t.Fatal(err)
	}
	if dir.Host != filepath.Join(root, "task-job-1") {
		t.Errorf("任务目录位置不对：%s", dir.Host)
	}
	if st, err := os.Stat(filepath.Join(dir.Host, ".home")); err != nil || !st.IsDir() {
		t.Errorf("应创建 .home：%v", err)
	}
	r, err := b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "echo $PWD | sed 's,.*/,,'; printf '%s' \"$CUSTOM\""}, Env: append(b.BaseEnv(), "CUSTOM=ok"), Timeout: 10 * time.Second})
	if err != nil || r.Code != 0 || strings.TrimSpace(string(r.Stdout)) != "task-job-1\nok" {
		t.Fatalf("子进程结果不对：%+v %v", r, err)
	}
	// HOME / TMPDIR 缺省落进一次性目录；作业给的重复键被覆盖
	r, err = b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", `echo "$HOME|$TMPDIR"`}, Env: append(b.BaseEnv(), "HOME=/elsewhere"), Timeout: 10 * time.Second})
	home, tmp := filepath.Join(dir.Host, ".home"), filepath.Join(dir.Host, "tmp")
	if err != nil || strings.TrimSpace(string(r.Stdout)) != home+"|"+tmp {
		t.Fatalf("HOME / TMPDIR 应落进一次性目录且不可被作业改写：%q %v", r.Stdout, err)
	}
	// 宿主指定了真实家目录：任务子进程用它
	b.SetTaskHome(filepath.Join(root, "userhome"))
	r, err = b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", `echo "$HOME|$TMPDIR"`}, Env: b.BaseEnv(), Timeout: 10 * time.Second})
	if want := filepath.Join(root, "userhome") + "|" + filepath.Join(root, "userhome", "tmp"); err != nil || strings.TrimSpace(string(r.Stdout)) != want {
		t.Fatalf("SetTaskHome 后 HOME 应指向它：%q %v", r.Stdout, err)
	}
	b.SetTaskHome("")
	// 相对 cwd
	r, err = b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "basename \"$PWD\""}, Cwd: ".home", Env: b.BaseEnv(), Timeout: 10 * time.Second})
	if err != nil || strings.TrimSpace(string(r.Stdout)) != ".home" {
		t.Fatalf("相对 cwd 不对：%+v %v", r, err)
	}
	// 绝对 cwd / 越界 cwd 拒绝
	for _, cwd := range []string{"/", "../.."} {
		if _, err := b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "true"}, Cwd: cwd, Env: b.BaseEnv()}); err == nil {
			t.Errorf("cwd %q 应被拒绝", cwd)
		}
	}
	// 超时：整个进程组一起收（后台子进程不残留）
	start := time.Now()
	r, err = b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "sleep 30 & wait"}, Env: b.BaseEnv(), Timeout: 300 * time.Millisecond})
	if err != nil || !r.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("超时应及时返回：%+v %v（耗时 %s）", r, err, time.Since(start))
	}
	// 取消：Aborted
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	r, err = b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", "sleep 20"}, Env: b.BaseEnv(), Timeout: time.Minute})
	if err != nil || !r.Aborted {
		t.Fatalf("上下文取消应判 Aborted：%+v %v", r, err)
	}
	if !b.Cleanup(dir) {
		t.Error("Cleanup 应返回已清干净")
	}
	if _, err := os.Stat(dir.Host); !os.IsNotExist(err) {
		t.Error("Cleanup 后目录应不存在")
	}
	if !b.Cleanup(dir) {
		t.Error("再清一次也应报已清干净")
	}
	if ev := b.Evidence(dir); len(ev) != 0 {
		t.Error("工作目录后端没有隔离证据，应为空")
	}
}

func TestRunRejectsBadCommand(t *testing.T) {
	b, _ := New(t.TempDir(), "", "auto", Workspace)
	dir, _ := b.Prepare("x")
	if _, err := b.Run(context.Background(), dir, RunSpec{}); err == nil {
		t.Error("空命令应报错")
	}
	skipNoShell(t)
	if _, err := b.Run(context.Background(), dir, RunSpec{Command: []string{"/no/such/binary-xyz"}, Env: b.BaseEnv()}); err == nil {
		t.Error("起不来的进程应报错（交给调用方按基础设施错误处理）")
	}
}

func TestSelfCheck(t *testing.T) {
	skipNoShell(t)
	b, _ := New(t.TempDir(), "", "auto", Workspace)
	caps, detail, err := b.SelfCheck(context.Background())
	if err != nil || caps != (Caps{}) || detail["exit"] != "0" {
		t.Fatalf("自评不对：%+v %v %v", caps, detail, err)
	}
	// 自评探针目录应清理：工作目录里只留本 Runner 的标记文件
	entries, _ := os.ReadDir(b.workRoot)
	for _, e := range entries {
		if e.Name() != workRootMark {
			t.Errorf("自评探针目录应清理：%v", entries)
			break
		}
	}
}

// outputRecorder 把到达合并输出入口的每一段按到达顺序记下来（"流:内容"）。
type outputRecorder struct {
	mu  sync.Mutex
	got []string
}

func (r *outputRecorder) WriteOutput(stream string, p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, stream+":"+string(p))
}

func (r *outputRecorder) joined(stream string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, g := range r.got {
		if s, data, ok := strings.Cut(g, ":"); ok && s == stream {
			out = append(out, data)
		}
	}
	return strings.Join(out, "")
}

// RunSpec.Output 是可选的：不传，子进程的两路输出照旧只进各自的尾巴；传了，尾巴照旧，另外按到达顺序多交一份。
func TestRunOptionalMergedOutput(t *testing.T) {
	skipNoShell(t)
	b, _ := New(t.TempDir(), "", "auto", Workspace)
	dir, _ := b.Prepare("merge")
	script := "printf 'out-1\\n'; printf 'err-1\\n' >&2; printf 'out-2'"
	spec := func(rec *outputRecorder) RunSpec {
		return RunSpec{Command: []string{Shell(), "-c", script}, Env: b.BaseEnv(), Timeout: 10 * time.Second, Output: rec}
	}
	plain, err := b.Run(context.Background(), dir, spec(nil))
	if err != nil || plain.Code != 0 || string(plain.Stdout) != "out-1\nout-2" || string(plain.Stderr) != "err-1\n" {
		t.Fatalf("不传 Output：结果应与从前一样：%+v %v", plain, err)
	}
	rec := &outputRecorder{}
	merged, err := b.Run(context.Background(), dir, spec(rec))
	if err != nil || merged.Code != 0 {
		t.Fatalf("传了 Output：子进程照常跑完：%+v %v", merged, err)
	}
	// 尾巴不受影响：还是各自那一路的完整内容
	if string(merged.Stdout) != string(plain.Stdout) || string(merged.Stderr) != string(plain.Stderr) {
		t.Errorf("传了 Output，RunResult 的两路尾巴应与不传时一致：out=%q err=%q", merged.Stdout, merged.Stderr)
	}
	if rec.joined(StreamOut) != "out-1\nout-2" || rec.joined(StreamErr) != "err-1\n" {
		t.Errorf("合并输出入口应按流收到全部输出：out=%q err=%q（%v）", rec.joined(StreamOut), rec.joined(StreamErr), rec.got)
	}
	// 压根没有输出时不该被调用（空片段没有意义）
	empty := &outputRecorder{}
	if _, err := b.Run(context.Background(), dir, RunSpec{Command: []string{Shell(), "-c", "true"}, Env: b.BaseEnv(), Timeout: 10 * time.Second, Output: empty}); err != nil || len(empty.got) != 0 {
		t.Errorf("没有输出就不该调用合并输出入口：%v %v", empty.got, err)
	}
}

// 辅助目录在任务目录外：两个后端都建、都清；任务目录里看不到它。
func TestAuxDirIsSiblingAndCleaned(t *testing.T) {
	b, _ := New(t.TempDir(), "", "auto", Workspace)
	dir, err := b.Prepare("aux-1")
	if err != nil {
		t.Fatal(err)
	}
	aux := dir.AuxDir()
	if aux != dir.Host+".etc" {
		t.Errorf("辅助目录应是任务目录的同级目录：<Host>.etc，得到 %q", aux)
	}
	if st, err := os.Stat(aux); err != nil || !st.IsDir() {
		t.Errorf("Prepare 应建好辅助目录：%v", err)
	}
	if inside, err := filepath.Rel(dir.Host, aux); err != nil || inside == "." || !strings.HasPrefix(inside, "..") {
		t.Errorf("辅助目录不能在任务目录里面：%q → %q（相对路径 %q，%v）", dir.Host, aux, inside, err)
	}
	if _, err := dir.HostPath(".etc"); err != nil {
		t.Errorf("（对照）任务目录里的路径照旧能解析：%v", err)
	}
	// Runner 在里面放的东西随任务一起清掉
	if err := os.WriteFile(filepath.Join(aux, "job-log.ndjson"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !b.Cleanup(dir) {
		t.Error("Cleanup 应把任务目录与辅助目录都清干净，并如实报告")
	}
	for _, p := range []string{dir.Host, aux} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("Cleanup 后 %s 不应还在：%v", p, err)
		}
	}
	if !b.Cleanup(dir) {
		t.Error("再清一次也应报已清干净")
	}
	// 测试之外直接构造的 TaskDir（没有过后端）也算得出同一个位置
	if d := (&TaskDir{TaskID: "x", Host: filepath.Join("w", "task-x")}).AuxDir(); d != filepath.Join("w", "task-x.etc") {
		t.Errorf("AuxDir = %q", d)
	}
}
