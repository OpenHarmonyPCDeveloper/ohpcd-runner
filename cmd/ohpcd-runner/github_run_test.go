// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghjob"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghsource"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/runner"
)

// fakeGithubJobs 是执行作业的一方在测试里的替身：不跑作业，只记下 Wait 被调用了几次。
type fakeGithubJobs struct {
	waitErr error
	waits   int
}

func (f *fakeGithubJobs) RunJob(context.Context, *ghsource.JobRun) {}
func (f *fakeGithubJobs) Wait(context.Context) error               { f.waits++; return f.waitErr }
func (f *fakeGithubJobs) ShutdownWait() time.Duration              { return 7 * time.Minute }

// fakeGithubRun 是 github run 在测试里用的替换件：不联网，记下取任务的循环与执行作业的一方各收到了什么。
type fakeGithubRun struct {
	reg       *ghsource.Registration // nil = 状态目录里没有登记
	loadErr   error
	sel       isolation.SelectOptions
	brokerOpt ghsource.BrokerOptions
	jobOpt    ghjob.Options
	listenOpt ghsource.ListenOptions
	jobs      *fakeGithubJobs
	listenErr error
	hidden    int
}

func (f *fakeGithubRun) deps(t *testing.T) githubRunDeps {
	t.Helper()
	return githubRunDeps{
		load: func(string) (*ghsource.Registration, *ghsource.Key, error) {
			if f.loadErr != nil {
				return nil, nil, f.loadErr
			}
			if f.reg == nil {
				return nil, nil, nil
			}
			return f.reg, mustKey(t), nil
		},
		backend: func(opt isolation.SelectOptions) (isolation.Backend, isolation.Assessment, error) {
			f.sel = opt
			b, err := isolation.New(filepath.Join(t.TempDir(), "work"), "", "auto", isolation.Workspace)
			return b, isolation.Assessment{}, err
		},
		newBroker: func(reg *ghsource.Registration, _ *ghsource.Key, opt ghsource.BrokerOptions) (*ghsource.Broker, error) {
			f.brokerOpt = opt
			if !reg.V2() || reg.ServerURL == "" || reg.AuthURL == "" {
				return nil, errors.New("这个登记不是新流程的，不能从取消息服务取任务")
			}
			return nil, nil
		},
		newJobs: func(opt ghjob.Options) (githubJobRunner, error) { f.jobOpt = opt; return f.jobs, nil },
		listen: func(ctx context.Context, _ *ghsource.Broker, opt ghsource.ListenOptions) error {
			f.listenOpt = opt
			if f.listenErr != nil {
				return f.listenErr
			}
			<-ctx.Done()
			return ctx.Err()
		},
		hide: func() error { f.hidden++; return nil },
	}
}

// runOutput 收 github run 写到标准错误的内容（运行记录与最后的原因）。运行记录经一个排队写入器异步写入，最后的原因
// 是直接写的，两者可能同时写：加一把锁，内容才不会丢。
type runOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *runOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *runOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// githubRunTestParams 给出一份没有问题的参数；状态目录在测试的临时目录里。
func githubRunTestParams(t *testing.T) githubRunParams {
	t.Helper()
	return githubRunParams{
		stateDir: filepath.Join(t.TempDir(), "state"), isolation: "", logLevel: "info", cancelGrace: time.Minute,
		jobLogMaxBytes: config.DefaultJobLogMaxBytes, tasksMax: 512,
	}
}

func TestGithubRunRequiresRegistration(t *testing.T) {
	f := &fakeGithubRun{jobs: &fakeGithubJobs{}}
	var errOut runOutput
	if code := githubRun(context.Background(), githubRunTestParams(t), f.deps(t), &errOut); code != exitConfig {
		t.Fatalf("code = %d，没有登记时不该开始取任务\n%s", code, errOut.String())
	}
	if f.listenOpt.RunJob != nil {
		t.Error("没有登记时也开始了取任务")
	}
	if text := errOut.String(); !strings.Contains(text, "github register") {
		t.Errorf("没有说明先登记：%s", text)
	}
}

func TestGithubRunRejectsBadParams(t *testing.T) {
	cases := []struct {
		name  string
		patch func(*githubRunParams)
	}{
		{"日志级别不对", func(p *githubRunParams) { p.logLevel = "loud" }},
		{"收尾宽限期太短", func(p *githubRunParams) { p.cancelGrace = time.Millisecond }},
		{"内存上限写法不对", func(p *githubRunParams) { p.memoryMax = "a lot" }},
		{"进程数上限太小", func(p *githubRunParams) { p.tasksMax = 1 }},
		{"隔离级别不认识", func(p *githubRunParams) { p.isolation = "sealed" }},
		{"没有状态目录", func(p *githubRunParams) { p.stateDir = "" }},
		{"日志文件单个上限太小", func(p *githubRunParams) { p.logMaxBytes = 1024 }},
		{"日志文件保留个数太多", func(p *githubRunParams) { p.logKeep = 101 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
			p := githubRunTestParams(t)
			c.patch(&p)
			var errOut runOutput
			if code := githubRun(context.Background(), p, f.deps(t), &errOut); code != exitConfig {
				t.Fatalf("code = %d，参数不对时应退出 4\n%s", code, errOut.String())
			}
			if f.listenOpt.RunJob != nil {
				t.Error("参数不对时也开始了取任务")
			}
		})
	}
}

func TestGithubRunRejectsRegistrationItCannotUse(t *testing.T) {
	// 旧流程的登记：不能从取消息服务取任务。
	legacy := savedRegistration()
	legacy.Flow, legacy.ServerURL, legacy.TenantURL, legacy.PoolID = ghsource.FlowLegacy, "", "https://tenant.example", 3
	cases := []struct {
		name string
		f    *fakeGithubRun
		want string
	}{
		{"旧流程的登记", &fakeGithubRun{reg: legacy, jobs: &fakeGithubJobs{}}, "新流程"},
		{"登记文件读不出来", &fakeGithubRun{loadErr: errors.New("权限过宽"), jobs: &fakeGithubJobs{}}, "权限过宽"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var errOut runOutput
			if code := githubRun(context.Background(), githubRunTestParams(t), c.f.deps(t), &errOut); code != exitConfig {
				t.Fatalf("code = %d，登记不能用时应退出 4\n%s", code, errOut.String())
			}
			if text := errOut.String(); !strings.Contains(text, c.want) {
				t.Errorf("输出里没有 %q：%s", c.want, text)
			}
		})
	}
}

func TestGithubRunStopsWhenAsked(t *testing.T) {
	f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
	p := githubRunTestParams(t)
	ctx, cancel := context.WithCancel(context.Background())
	var errOut runOutput
	done := make(chan int, 1)
	go func() { done <- githubRun(ctx, p, f.deps(t), &errOut) }()
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("code = %d，被要求停止时正常退出\n%s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("github run 没有退出")
	}
	// 取任务的循环：作业与运行记录都接上了，退出时等作业的时间取自执行作业的一方。
	if f.listenOpt.Timings.ShutdownWait != 7*time.Minute || f.listenOpt.RunJob == nil || f.listenOpt.Log == nil {
		t.Errorf("取任务的循环收到的输入 = %+v", f.listenOpt)
	}
	// 执行作业的一方：runner 的名字取登记里的，收尾宽限期与作业日志上限照参数传下去。
	if o := f.jobOpt; o.RunnerName != "old-1" || o.CancelGrace != time.Minute || o.JobLogMaxBytes != config.DefaultJobLogMaxBytes ||
		o.Backend == nil || o.Log == nil || o.OnStepUnsealed == nil {
		t.Errorf("执行作业的一方收到的输入 = %+v", o)
	}
	// 隔离后端：工作目录缺省在状态目录下；系统调用过滤的程序是这个可执行文件自己。
	// 这份参数没有指定隔离级别：只用工作目录后端，不去试 bwrap 后端。
	if s := f.sel; s.WorkRoot != p.stateDir+"/work" || s.Isolation != "" || !s.WorkspaceOnly || s.SealProgram == "" ||
		s.PlatformLevel != config.DefaultIsolation || s.Limits.MemoryMax != "2G" {
		t.Errorf("选隔离后端的输入 = %+v", s)
	}
	if !strings.HasPrefix(f.brokerOpt.UserAgent, "ohpcd-runner/") {
		t.Errorf("User-Agent = %q", f.brokerOpt.UserAgent)
	}
	if f.jobs.waits != 1 || f.hidden != 1 {
		t.Errorf("等作业结束 %d 次，设成不可转储 %d 次", f.jobs.waits, f.hidden)
	}
	for _, text := range []string{"开始从 GitHub 取任务", "old-1", "o/r", "已停止"} {
		if !strings.Contains(errOut.String(), text) {
			t.Errorf("运行记录里没有 %q：\n%s", text, errOut.String())
		}
	}
}

// 隔离级别：没有指定时只用工作目录后端，不去试 bwrap 后端——GitHub 的作业步骤要联网，bwrap 后端里没有网络；
// 登记的级别是工作目录后端在这个平台上如实达到的级别（鸿蒙电脑上是 degraded）。不按 workspace 去选：那样的话，
// 在鸿蒙电脑上启动就报配置错误（退出码 4）。显式指定时（参数或环境变量）照 run 子命令的选法。
// 环境变量设了却是空白（OHPCD_RUNNER_ISOLATION=）与没有设一样：不当作指定了 auto，装有 bwrap 的 Linux 上也不去试 bwrap 后端。
func TestGithubRunIsolationChoices(t *testing.T) {
	t.Setenv("OHPCD_RUNNER_ISOLATION", "degraded")
	os.Unsetenv("OHPCD_RUNNER_ISOLATION") // 测试结束时会恢复成测试开始前的状态
	selects := func(t *testing.T, args ...string) isolation.SelectOptions {
		t.Helper()
		p, err := parseGithubRun(args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
		deps := f.deps(t)
		deps.listen = func(context.Context, *ghsource.Broker, ghsource.ListenOptions) error { return nil }
		var errOut runOutput
		if code := githubRun(context.Background(), *p, deps, &errOut); code != exitOK {
			t.Fatalf("code = %d\n%s", code, errOut.String())
		}
		return f.sel
	}
	cases := []struct {
		name  string
		args  []string
		env   string
		blank bool // 环境变量设了，值是空白
		level string
		only  bool
	}{
		{"没有指定", nil, "", false, "", true},
		{"环境变量设了但是空白", nil, "", true, "", true},
		{"参数指定 strong", []string{"--isolation", "strong"}, "", false, "strong", false},
		{"参数指定 workspace", []string{"--isolation", "workspace"}, "", false, "workspace", false},
		{"参数指定 auto", []string{"--isolation", "auto"}, "", false, "auto", false},
		{"参数盖过空白的环境变量", []string{"--isolation", "auto"}, "", true, "auto", false},
		{"环境变量指定", nil, "strong", false, "strong", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			switch {
			case c.blank:
				t.Setenv("OHPCD_RUNNER_ISOLATION", " \t")
			case c.env != "":
				t.Setenv("OHPCD_RUNNER_ISOLATION", c.env)
			}
			if s := selects(t, c.args...); s.Isolation != c.level || s.WorkspaceOnly != c.only {
				t.Errorf("选隔离后端的输入 = %+v；要级别 %q、只用工作目录后端 %t", s, c.level, c.only)
			}
		})
	}
}

// 设不成「进程不可转储」时不启动：登记里的私钥不读进内存，也不去取任务；输出里说明怎么明确放行。
func TestGithubRunStopsWhenNotHidden(t *testing.T) {
	f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
	deps := f.deps(t)
	deps.hide = func() error { f.hidden++; return errors.New("prctl 拒绝了") }
	loaded, listening := false, false
	inner := deps.load
	deps.load = func(path string) (*ghsource.Registration, *ghsource.Key, error) {
		loaded = true
		return inner(path)
	}
	deps.listen = func(context.Context, *ghsource.Broker, ghsource.ListenOptions) error {
		listening = true
		return nil
	}
	var errOut runOutput
	if code := githubRun(context.Background(), githubRunTestParams(t), deps, &errOut); code != exitConfig {
		t.Fatalf("code = %d\n%s", code, errOut.String())
	}
	if loaded || listening || f.hidden != 1 {
		t.Errorf("读登记 %v，取任务 %v，尝试设成不可转储 %d 次", loaded, listening, f.hidden)
	}
	if text := errOut.String(); !strings.Contains(text, "不可转储") || !strings.Contains(text, "OHPCD_RUNNER_DUMPABLE=1") {
		t.Errorf("没有说明原因与放行的办法：%s", text)
	}
}

// --ca-bundle 与取任务用的是同一份根证书包：github run 把它交给执行作业的一方（取源码包与动作包时用）。
func TestGithubRunPassesCABundleToJobs(t *testing.T) {
	f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
	deps := f.deps(t)
	deps.caBundle = []byte("certificate bytes for the test")
	deps.listen = func(context.Context, *ghsource.Broker, ghsource.ListenOptions) error { return nil }
	var errOut runOutput
	if code := githubRun(context.Background(), githubRunTestParams(t), deps, &errOut); code != exitOK {
		t.Fatalf("code = %d\n%s", code, errOut.String())
	}
	if string(f.jobOpt.CABundle) != "certificate bytes for the test" {
		t.Errorf("执行作业的一方收到的根证书包不对：%q", f.jobOpt.CABundle)
	}
}

// hostNotices 让取任务的循环替身把宿主会收到的通知都发一遍：就绪、心跳、连不上、恢复，作业开始、某一步没有装上系统调用过滤、作业结束。
func hostNotices(f *fakeGithubRun) func(context.Context, *ghsource.Broker, ghsource.ListenOptions) error {
	return func(_ context.Context, _ *ghsource.Broker, opt ghsource.ListenOptions) error {
		opt.OnReady()
		opt.OnHeartbeat(runner.HostHeartbeatInterval)
		opt.OnUnreachable("取消息", errors.New("GitHub 接口返回 503"), 2)
		opt.OnReachable(2, 2500*time.Millisecond)
		f.jobOpt.OnEvent(ghjob.Event{TaskID: "gh-7", JobID: "7", JobName: "build"})
		f.jobOpt.OnStepUnsealed("gh-7", "Run", "系统不支持")
		f.jobOpt.OnEvent(ghjob.Event{TaskID: "gh-7", JobID: "7", JobName: "build", Finished: true,
			Conclusion: ghsource.ConclusionFailed, Reported: true})
		return nil
	}
}

func eventLines(t *testing.T, out string) []runner.Event {
	t.Helper()
	var events []runner.Event
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var e runner.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("事件的某一行不是 JSON：%q（%v）", line, err)
		}
		events = append(events, e)
	}
	return events
}

// --events：状态变化逐行 JSON 写到标准输出，形状与 run 子命令相同（runner.Event）。worker_id 是登记里的 runner 名字。
func TestGithubRunEmitsEvents(t *testing.T) {
	f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
	deps := f.deps(t)
	var events runOutput
	deps.events = &events
	deps.listen = hostNotices(f)
	p := githubRunTestParams(t)
	p.events = true
	var errOut runOutput
	if code := githubRun(context.Background(), p, deps, &errOut); code != exitOK {
		t.Fatalf("code = %d\n%s", code, errOut.String())
	}
	got := eventLines(t, events.String())
	want := []runner.Event{
		{Event: "ready", WorkerID: "old-1"},
		// 心跳事件带上发送间隔（毫秒），与控制面来源的 run 子命令相同
		{Event: "heartbeat", WorkerID: "old-1", IntervalMS: 30000},
		{Event: "github_unreachable", WorkerID: "old-1", Error: "取消息：GitHub 接口返回 503", Attempts: 2},
		// 连不上的时长与控制面来源一样只写到秒（向下取整）。
		{Event: "github_reachable", WorkerID: "old-1", Attempts: 2, FailedFor: "2s"},
		{Event: "task_started", WorkerID: "old-1", TaskID: "gh-7", TaskType: config.CIActions, JobName: "build"},
		{Event: "seal_unavailable", WorkerID: "old-1", TaskID: "gh-7", Step: "Run", Reason: "系统不支持"},
		{Event: "task_finished", WorkerID: "old-1", TaskID: "gh-7", TaskType: config.CIActions, JobName: "build", Outcome: "reported", Conclusion: "failed"},
		{Event: "stopped", WorkerID: "old-1"},
	}
	if len(got) != len(want) {
		t.Fatalf("事件 = %+v\n应为 %+v\n输出：%s", got, want, events.String())
	}
	for i := range want {
		g := got[i]
		if g.At.IsZero() {
			t.Errorf("第 %d 条事件没有时间：%+v", i, g)
		}
		g.At = time.Time{}
		if g != want[i] {
			t.Errorf("第 %d 条事件 = %+v，应为 %+v", i, g, want[i])
		}
	}
}

// 不带 --events 时只有必须让宿主看到的事件才写（某个作业步骤没有装上系统调用过滤）。
func TestGithubRunWithoutEventsWritesOnlyUrgentEvents(t *testing.T) {
	f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
	deps := f.deps(t)
	var events runOutput
	deps.events = &events
	deps.listen = hostNotices(f)
	var errOut runOutput
	if code := githubRun(context.Background(), githubRunTestParams(t), deps, &errOut); code != exitOK {
		t.Fatalf("code = %d\n%s", code, errOut.String())
	}
	got := eventLines(t, events.String())
	if len(got) != 1 || got[0].Event != "seal_unavailable" || got[0].TaskID != "gh-7" || got[0].Step != "Run" {
		t.Errorf("事件 = %+v，只应有 seal_unavailable 一条\n输出：%s", got, events.String())
	}
}

// --log-file：运行记录写进文件，不再写到标准错误；退出前的原因（如果有）仍写一行到标准错误。
func TestGithubRunWritesLogToFile(t *testing.T) {
	f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
	deps := f.deps(t)
	deps.listen = func(context.Context, *ghsource.Broker, ghsource.ListenOptions) error { return nil }
	p := githubRunTestParams(t)
	p.logFile = filepath.Join(t.TempDir(), "logs", "runner.log")
	var errOut runOutput
	if code := githubRun(context.Background(), p, deps, &errOut); code != exitOK {
		t.Fatalf("code = %d\n%s", code, errOut.String())
	}
	data, err := os.ReadFile(p.logFile)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); !strings.Contains(text, "开始从 GitHub 取任务") || !strings.Contains(text, "已停止") {
		t.Errorf("日志文件里没有运行记录：%s", text)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(p.logFile); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("日志文件的权限 = %v（%v），应该是 0600", info.Mode().Perm(), err)
		}
	}
	if text := errOut.String(); strings.Contains(text, "开始从 GitHub 取任务") {
		t.Errorf("指定了 --log-file 之后运行记录仍写到了标准错误：%s", text)
	}
}

// 日志文件建不出来（它要放的那个目录的位置上是一个文件）：退出码 4，说明原因，不去取任务。
func TestGithubRunRejectsBadLogFile(t *testing.T) {
	f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "blocker"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := githubRunTestParams(t)
	p.logFile = filepath.Join(dir, "blocker", "runner.log")
	var errOut runOutput
	if code := githubRun(context.Background(), p, f.deps(t), &errOut); code != exitConfig {
		t.Fatalf("code = %d\n%s", code, errOut.String())
	}
	if text := errOut.String(); !strings.Contains(text, "日志文件") || f.listenOpt.RunJob != nil {
		t.Errorf("没有说明日志文件的问题，或者仍然开始了取任务：%s", text)
	}
}

func TestGithubRunParsesOutputFlags(t *testing.T) {
	p, err := parseGithubRun([]string{"--events", "--log-file", "runner.log", "--log-keep", "5"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !p.events || p.logFile != "runner.log" || p.logKeep != 5 || p.logMaxBytes != config.DefaultLogMaxBytes {
		t.Errorf("解析结果：events=%v log-file=%q log-max-bytes=%d log-keep=%d", p.events, p.logFile, p.logMaxBytes, p.logKeep)
	}
}

// 根证书包不合法时 github run 不启动（退出码 4），在读登记之前就报出来。
func TestGithubRunCommandRejectsBadCABundle(t *testing.T) {
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, []byte("this is not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	var errOut strings.Builder
	args := []string{"--state-dir", filepath.Join(dir, "state"), "--work-root", filepath.Join(dir, "work"), "--ca-bundle", ca}
	if code := cmdGithubRun(args, &errOut); code != exitConfig {
		t.Fatalf("code = %d\n%s", code, errOut.String())
	}
	if text := errOut.String(); !strings.Contains(text, "ca.pem") || !strings.Contains(text, "PEM") {
		t.Errorf("没有说明是哪个文件、什么问题：%s", text)
	}
	if _, err := os.Stat(filepath.Join(dir, "state")); !os.IsNotExist(err) {
		t.Errorf("根证书包不对时也不该去动状态目录：%v", err)
	}
}

func TestGithubRunReportsWhyItStopped(t *testing.T) {
	cases := []struct {
		name string
		err  error
		hint string // 输出里应有的提示；空 = 不该有「重新登记」的提示
	}{
		{"runner 在 GitHub 上已被删除", ghsource.ErrRunnerNotFound, "github forget"},
		{"登记被吊销", fmt.Errorf("%w：why", ghsource.ErrRevoked), "github forget"},
		{"版本被拒", ghsource.ErrVersionTooOld, "github forget"},
		{"其它错误", errors.New("取消息连续出错 10 次"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{}, listenErr: c.err}
			var errOut runOutput
			if code := githubRun(context.Background(), githubRunTestParams(t), f.deps(t), &errOut); code != exitInfra {
				t.Fatalf("code = %d，取任务循环出错时应退出 3\n%s", code, errOut.String())
			}
			text := errOut.String()
			if !strings.Contains(text, c.err.Error()) {
				t.Errorf("输出里没有出错的原因：%s", text)
			}
			if got := strings.Contains(text, "github forget"); got != (c.hint != "") {
				t.Errorf("有没有「重新登记」的提示 = %v，输出：\n%s", got, text)
			}
		})
	}
}

// 取任务的循环已经返回、作业还没有结束：等不到时记一条提醒，stopped 事件带上原因（与控制面来源相同），
// 退出码仍按循环的结果。运行记录写进日志文件时，原因再往标准错误写一行。
func TestGithubRunWaitsWithoutEnd(t *testing.T) {
	for _, toFile := range []bool{false, true} {
		name := "运行记录写标准错误"
		if toFile {
			name = "运行记录写日志文件"
		}
		t.Run(name, func(t *testing.T) {
			f := &fakeGithubRun{reg: savedRegistration(), jobs: &fakeGithubJobs{waitErr: context.DeadlineExceeded}, listenErr: context.Canceled}
			deps := f.deps(t)
			var events runOutput
			deps.events = &events
			p := githubRunTestParams(t)
			p.events = true
			if toFile {
				p.logFile = filepath.Join(t.TempDir(), "logs", "runner.log")
			}
			var errOut runOutput
			if code := githubRun(context.Background(), p, deps, &errOut); code != exitOK {
				t.Fatalf("code = %d\n%s", code, errOut.String())
			}
			if f.jobs.waits != 1 {
				t.Errorf("等作业结束 %d 次", f.jobs.waits)
			}
			got := eventLines(t, events.String())
			if len(got) != 1 || got[0].Event != "stopped" || got[0].Error != "排空超时" || got[0].WorkerID != "old-1" {
				t.Errorf("事件 = %+v，stopped 应当带着排空超时\n输出：%s", got, events.String())
			}
			// 运行记录写标准错误时，那条提醒本来就在标准错误里；写日志文件时，另有一行带命令名前缀的说明写在标准错误里。
			if text := errOut.String(); strings.Contains(text, "ohpcd-runner github run：等待正在跑的作业结束没有等到") != toFile {
				t.Errorf("带命令名前缀的说明应当只在运行记录写日志文件时出现在标准错误里（写日志文件：%t）：\n%s", toFile, text)
			}
			if toFile {
				data, err := os.ReadFile(p.logFile)
				if err != nil {
					t.Fatal(err)
				}
				if text := string(data); !strings.Contains(text, "没有等到") {
					t.Errorf("日志文件里没有提醒作业还没有结束：%s", text)
				}
			}
		})
	}
}

/* ───────── 从 GitHub 取任务到上报结果的整条链路 ───────── */

// runFake 扮演 GitHub：换访问令牌、取消息、运行服务都在同一个假服务器上（做法同 ghsource、ghjob 两个包里的测试）。
type runFake struct {
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	order  []string            // 收到的请求（「方法 路径」），按先后
	bodies map[string][]byte   // 每个路径最近一次收到的请求体
	all    map[string][][]byte // 每个路径收到的全部请求体，按先后
}

func (f *runFake) route(method, path string, h http.HandlerFunc) {
	if f.routes == nil {
		f.routes = map[string]http.HandlerFunc{}
	}
	f.routes[method+" "+path] = h
}

func (f *runFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	// 记下请求体之后放回去：各个路径的处理函数还可以自己读它。
	r.Body = io.NopCloser(bytes.NewBuffer(body))
	f.mu.Lock()
	what := r.Method + " " + r.URL.Path
	f.order = append(f.order, what)
	h := f.routes[what]
	if f.bodies == nil {
		f.bodies = map[string][]byte{}
	}
	f.bodies[r.URL.Path] = body
	if f.all == nil {
		f.all = map[string][][]byte{}
	}
	f.all[r.URL.Path] = append(f.all[r.URL.Path], body)
	f.mu.Unlock()
	if h == nil {
		http.Error(w, "no route", http.StatusNotFound)
		return
	}
	h(w, r)
}

func (f *runFake) count(what string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int
	for _, got := range f.order {
		if got == what {
			n++
		}
	}
	return n
}

// before 说明 a 的第一次请求有没有排在 b 的第一次请求之前。
func (f *runFake) before(a, b string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	ia, ib := -1, -1
	for i, got := range f.order {
		if got == a && ia < 0 {
			ia = i
		}
		if got == b && ib < 0 {
			ib = i
		}
	}
	return ia >= 0 && ib >= 0 && ia < ib
}

func (f *runFake) body(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.bodies[path])
}

// bodiesOf 交回某个路径收到的全部请求体，按先后（同一个路径被请求多次时用）。
func (f *runFake) bodiesOf(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, b := range f.all[path] {
		out = append(out, string(b))
	}
	return out
}

func runJSON(status int, body any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}

// loopbackRunClient 给测试用的 HTTP 客户端加上一道限制：只允许访问本机回环地址——测试里只要有一处没有接到
// 假服务器上，请求就会在这里被拦下，不会发到 GitHub 上去。
func loopbackRunClient(base *http.Client) *http.Client {
	inner := base.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	c := *base
	c.Transport = runTransport(func(r *http.Request) (*http.Response, error) {
		if host := r.URL.Hostname(); host != "127.0.0.1" && host != "::1" {
			return nil, fmt.Errorf("测试不允许访问本机以外的地址（%s）", host)
		}
		return inner.RoundTrip(r)
	})
	return &c
}

type runTransport func(*http.Request) (*http.Response, error)

func (f runTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// skipWithoutShell：PATH 上要有可用的 bash（作业步骤靠它运行）。
func skipWithoutShell(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("PATH 上没有 bash")
	}
	out, err := exec.Command("bash", "-c", "uname -s").Output()
	if err != nil || (runtime.GOOS == "windows" && !strings.Contains(string(out), "MSYS") && !strings.Contains(string(out), "MINGW")) {
		t.Skip("PATH 上的 bash 不能用（Windows 上 WSL 入口不算）")
	}
}

// githubRunHarness 是整条链路测试共用的布置：假 GitHub（换访问令牌、取消息、运行服务都在同一个假服务器上）派出
// 一个作业，steps 是它的步骤；renew 是续租接口的应答；timings 里填了的等待时间会替换缺省值。github run 在后台运行。
type githubRunHarness struct {
	fake   *runFake
	cancel context.CancelFunc
	done   chan int
	errOut runOutput
}

func startGithubRun(t *testing.T, steps json.RawMessage, renew http.HandlerFunc, timings ghsource.ListenTimings) *githubRunHarness {
	t.Helper()
	return startGithubRunWith(t, steps, renew, timings, nil)
}

// startGithubRunWith 与 startGithubRun 相同，另外在 github run 启动之前把布置交给 tweak 调整：可以改假服务器的应答
// （base 是它的地址，job 是它派出第一个作业时用的内容），也可以改 github run 的参数。
func startGithubRunWith(t *testing.T, steps json.RawMessage, renew http.HandlerFunc, timings ghsource.ListenTimings,
	tweak func(fake *runFake, base string, job map[string]any, p *githubRunParams)) *githubRunHarness {
	t.Helper()
	skipWithoutShell(t)
	fake := &runFake{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	base := srv.URL
	fake.route("POST", "/token", runJSON(200, map[string]any{"access_token": "access-" + "token-0001", "expires_in": 3600, "token_type": "Bearer"}))
	fake.route("POST", "/broker/session", runJSON(200, map[string]any{"sessionId": "sess-0001"}))
	job := map[string]any{
		"messageType":    "RunnerJobRequest",
		"plan":           map[string]any{"scopeIdentifier": "proj-1", "planId": "plan-1", "planType": "Plan", "version": 8},
		"timeline":       map[string]any{"id": "tl-1", "changeId": 1},
		"jobId":          "job-1",
		"jobDisplayName": "build",
		"jobName":        "build",
		"requestId":      7,
		"jobOutputs":     map[string]string{"marker": "${{ steps.mark.outputs.v }}"},
		"resources": map[string]any{"endpoints": []any{
			map[string]any{"name": "github", "url": "https://github.com", "data": map[string]string{"workflow": "CI"}},
			map[string]any{"name": ghsource.EndpointNameSystem, "url": base + "/run/", "isShared": true, "isReady": true,
				"authorization": map[string]any{"scheme": "OAuth", "parameters": map[string]string{"AccessToken": "endpoint-auth-two"}}},
		}},
		"contextData": map[string]any{"github": map[string]any{"t": 2, "d": []any{
			map[string]any{"k": "repository", "v": "octo/hello"},
			map[string]any{"k": "ref", "v": "refs/heads/main"},
			map[string]any{"k": "sha", "v": "abc123"},
		}}},
		"variables": map[string]any{"system.github.token": map[string]any{"value": "job-auth-" + "11111111111111111111", "isSecret": true}},
		"steps":     steps,
	}
	fake.route("POST", "/run/acquirejob", runJSON(200, job))
	fake.route("POST", "/run/renewjob", renew)
	fake.route("POST", "/run/completejob", runJSON(200, map[string]any{"ok": true}))
	fake.route("POST", "/broker/acknowledge", func(http.ResponseWriter, *http.Request) {})
	fake.route("DELETE", "/broker/session", func(http.ResponseWriter, *http.Request) {})
	var delivered atomic.Bool
	fake.route("GET", "/broker/message", func(w http.ResponseWriter, r *http.Request) {
		if !delivered.CompareAndSwap(false, true) {
			// 作业派出去之后，像没有消息的长轮询那样等着，直到请求被取消。
			<-r.Context().Done()
			return
		}
		ref, _ := json.Marshal(map[string]any{"runner_request_id": "rr-1", "should_acknowledge": true, "run_service_url": base + "/run/"})
		runJSON(200, map[string]any{"messageId": 5, "messageType": ghsource.MessageJobRequest, "body": string(ref)})(w, r)
	})

	key, err := ghsource.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	reg := &ghsource.Registration{
		Endpoint: ghsource.Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: "https://api.github.com"},
		RunnerID: 42, Name: "e2e-1", Version: ghsource.CompatVersion,
		OSLabel: ghsource.DefaultOSLabel, ArchLabel: ghsource.DefaultArchLabel,
		Flow: ghsource.FlowV2, ServerURL: base + "/broker/", AuthURL: base + "/token", ClientID: "client-0001", UsePSS: true,
	}
	// 作业步骤的 PATH：类 Unix 用 Runner 的缺省值；Windows 上把 bash、sh 所在的目录放进去。
	var dirs []string
	if runtime.GOOS == "windows" {
		for _, name := range []string{"bash", "sh"} {
			if exe, err := exec.LookPath(name); err == nil {
				dirs = append(dirs, filepath.Dir(exe))
			}
		}
	}
	deps := githubRunDeps{
		load: func(string) (*ghsource.Registration, *ghsource.Key, error) { return reg, key, nil },
		backend: func(opt isolation.SelectOptions) (isolation.Backend, isolation.Assessment, error) {
			b, err := isolation.New(opt.WorkRoot, strings.Join(dirs, string(os.PathListSeparator)), "auto", isolation.Workspace)
			return b, isolation.Assessment{}, err
		},
		newBroker: func(reg *ghsource.Registration, key *ghsource.Key, opt ghsource.BrokerOptions) (*ghsource.Broker, error) {
			opt.Client = loopbackRunClient(srv.Client())
			return ghsource.NewBroker(reg, key, opt)
		},
		newJobs: func(opt ghjob.Options) (githubJobRunner, error) { return ghjob.New(opt) },
		listen: func(ctx context.Context, b *ghsource.Broker, opt ghsource.ListenOptions) error {
			if timings.RenewInterval > 0 {
				opt.Timings.RenewInterval, opt.Timings.FirstRenewWait = timings.RenewInterval, timings.FirstRenewWait
				opt.Timings.RenewWait, opt.Timings.LockGrace = timings.RenewWait, timings.LockGrace
			}
			return b.Listen(ctx, opt)
		},
	}

	p := githubRunTestParams(t)
	if tweak != nil {
		tweak(fake, base, job, &p)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &githubRunHarness{fake: fake, cancel: cancel, done: make(chan int, 1)}
	go func() { h.done <- githubRun(ctx, p, deps, &h.errOut) }()
	return h
}

// waitReported 等作业的结果报上去（最多等 90 秒）。
func (h *githubRunHarness) waitReported() { h.waitReports(1) }

// waitReports 等有 n 份作业结果报上去（最多等 90 秒）。
func (h *githubRunHarness) waitReports(n int) {
	deadline := time.Now().Add(90 * time.Second)
	for h.fake.count("POST /run/completejob") < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}

// stop 要求停止，等 github run 退出，交回退出码。
func (h *githubRunHarness) stop(t *testing.T) int {
	t.Helper()
	h.cancel()
	select {
	case code := <-h.done:
		return code
	case <-time.After(30 * time.Second):
		t.Fatal("github run 没有退出")
		return -1
	}
}

var renewOK = runJSON(200, map[string]any{"lockedUntil": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})

// 整个子命令走一遍：假 GitHub 派来一个作业，Runner 从取消息、取任务详情、执行作业到上报结果都由真实的部件完成，
// 只把网络换成假服务器。作业里的一步写到 $GITHUB_OUTPUT 的值随作业结果交回去，说明这一步确实运行了。
func TestGithubRunEndToEnd(t *testing.T) {
	h := startGithubRun(t, json.RawMessage(`[
		{"displayName":"Mark","type":"action","reference":{"type":"script"},"contextName":"mark",
		 "inputs":{"script":"echo \"v=ran\" >> \"$GITHUB_OUTPUT\"\necho hello-from-github-run","shell":"sh"}}
	]`), renewOK, ghsource.ListenTimings{})
	h.waitReported()
	if code := h.stop(t); code != exitOK {
		t.Fatalf("code = %d\n%s", code, h.errOut.String())
	}

	if got := h.fake.body("/run/completejob"); !strings.Contains(got, `"conclusion":"succeeded"`) || !strings.Contains(got, `"value":"ran"`) {
		t.Errorf("上报的作业结果里没有成功的结论或作业的输出：%s", got)
	}
	// 请求的先后：建会话 → 确认收到任务 → 取任务详情 → 续租 → 上报结果 → 结束会话。
	chain := []string{"POST /broker/session", "POST /broker/acknowledge", "POST /run/acquirejob", "POST /run/renewjob",
		"POST /run/completejob", "DELETE /broker/session"}
	for i := 1; i < len(chain); i++ {
		if !h.fake.before(chain[i-1], chain[i]) {
			t.Errorf("%s 应该排在 %s 之前；收到的请求：%v", chain[i-1], chain[i], h.fake.order)
		}
	}
	for _, text := range []string{"已连上 GitHub，等待任务", "开始跑作业 build", "已停止"} {
		if !strings.Contains(h.errOut.String(), text) {
			t.Errorf("运行记录里没有 %q：\n%s", text, h.errOut.String())
		}
	}
}

// 作业还在跑的时候 GitHub 那边已经没有这个作业了（续租回「找不到作业」）：Runner 终止它，结果按「放弃」上报（同官方客户端），
// 不按「取消」。
func TestGithubRunReportsAbandonedWhenLeaseIsLost(t *testing.T) {
	gone := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"source":"actions-run-service","statusCode":404,"errorMessage":"Job not found"}`)
	}
	var renews atomic.Int32
	h := startGithubRun(t, json.RawMessage(`[
		{"displayName":"Wait","type":"action","reference":{"type":"script"},"contextName":"wait",
		 "inputs":{"script":"sleep 30","shell":"sh"}}
	]`), func(w http.ResponseWriter, r *http.Request) {
		// 第一次续租成功，之后作业已经不在了。
		if renews.Add(1) == 1 {
			renewOK(w, r)
			return
		}
		gone(w, r)
	}, ghsource.ListenTimings{RenewInterval: 50 * time.Millisecond, FirstRenewWait: 5 * time.Millisecond,
		RenewWait: 5 * time.Millisecond, LockGrace: time.Second})
	h.waitReported()
	if code := h.stop(t); code != exitOK {
		t.Fatalf("code = %d\n%s", code, h.errOut.String())
	}
	if got := h.fake.body("/run/completejob"); !strings.Contains(got, `"conclusion":"abandoned"`) {
		t.Errorf("租期失效的作业应该按「放弃」上报：%s", got)
	}
	if text := h.errOut.String(); !strings.Contains(text, "租期已经失效，终止它") || !strings.Contains(text, "结果按放弃上报") {
		t.Errorf("运行记录里没有说明租期失效：\n%s", text)
	}
}

// stepPath 把本机路径写成步骤脚本里能用的样子（Windows 上用正斜杠）。
func stepPath(p string) string {
	if runtime.GOOS == "windows" {
		return filepath.ToSlash(p)
	}
	return p
}

// stepHostPath 把步骤里看到的路径换回本机写法：Windows 上 MSYS 的 bash 把 C:/… 写成 /c/…。
func stepHostPath(p string) string {
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == '/' {
		return strings.ToUpper(p[1:2]) + ":" + p[2:]
	}
	return p
}

// samePath 比较两个路径是不是同一个位置：Windows 上不区分大小写。
func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// mustJSON 把一段文字写成 JSON 的字符串（放进作业定义的步骤脚本里）。
func mustJSON(t *testing.T, text string) string {
	t.Helper()
	data, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// stepReport 读出步骤脚本写下的报告：每行一项「名字=值」。
func stepReport(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("步骤脚本没有写出报告：%v", err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			out[k] = v
		}
	}
	return out
}

// 给 github run 的工作目录写法里有空格和「..」，或者经过一个符号链接：任务目录仍然是化简过的绝对路径、直接放在给定的
// 工作目录之下，任务运行的位置在解析符号链接之后的工作目录之下；步骤脚本的路径带着同样的字符照样读得到，作业正常跑完。
func TestGithubRunWorkRootWithSpacesAndDotDot(t *testing.T) {
	cases := []struct {
		name string
		root func(t *testing.T, base string) string // 给 github run 的工作目录
	}{
		{"空格与两点", func(_ *testing.T, base string) string {
			return filepath.Join(base, "work dir with spaces", "sub", "..")
		}},
		{"符号链接", func(t *testing.T, base string) string {
			real := filepath.Join(base, "real work")
			if err := os.MkdirAll(real, 0o700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(base, "link to work")
			if err := os.Symlink(real, link); err != nil {
				t.Skipf("这里建不了符号链接：%v", err)
			}
			return filepath.Join(link, "sub", "..")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Clean(c.root(t, base))
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			realRoot, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			reportPath := filepath.Join(base, "report.txt")
			script := fmt.Sprintf(`report='%s'
{
	echo "workspace=$GITHUB_WORKSPACE"
	echo "physical=$(pwd -P)"
	echo "script=$0"
	if [ -f "$0" ] && [ -r "$0" ]; then echo "scriptReadable=yes"; else echo "scriptReadable=no"; fi
} > "$report"
`, stepPath(reportPath))
			h := startGithubRunWith(t, json.RawMessage(fmt.Sprintf(`[
				{"displayName":"Report","type":"action","reference":{"type":"script"},"contextName":"report",
				 "inputs":{"script":%s,"shell":"sh"}}
			]`, mustJSON(t, script))), renewOK, ghsource.ListenTimings{}, func(_ *runFake, _ string, _ map[string]any, p *githubRunParams) {
				p.workRoot = root
			})
			h.waitReported()
			if code := h.stop(t); code != exitOK {
				t.Fatalf("code = %d\n%s", code, h.errOut.String())
			}

			got := stepReport(t, reportPath)
			ws := stepHostPath(got["workspace"])
			if !filepath.IsAbs(ws) || ws != filepath.Clean(ws) || strings.Contains(ws, "..") {
				t.Errorf("任务目录应该是化简过的绝对路径，得到 %q", got["workspace"])
			}
			if !samePath(filepath.Dir(ws), root) {
				t.Errorf("任务目录应该直接放在给定的工作目录 %q 之下，得到 %q", root, got["workspace"])
			}
			// 步骤报告的是它实际所在的目录。Windows 上 MSYS 的 bash 把系统的临时目录挂成 /tmp，报告里的写法与本机不同，
			// 所以只比测试目录以下的那一段：步骤应该在「解析符号链接之后的工作目录」里的任务目录之中。
			realBase, _ := filepath.EvalSymlinks(base)
			want, err := filepath.Rel(realBase, filepath.Join(realRoot, filepath.Base(ws)))
			if err != nil {
				t.Fatal(err)
			}
			want = "/" + strings.Trim(filepath.ToSlash(want), "/") + "/"
			physical := "/" + strings.Trim(filepath.ToSlash(stepHostPath(got["physical"])), "/") + "/"
			if runtime.GOOS == "windows" {
				physical, want = strings.ToLower(physical), strings.ToLower(want)
			}
			if !strings.HasSuffix(physical, want) {
				t.Errorf("步骤应该运行在 %q 里的任务目录之中，实际运行的位置是 %q", realRoot, got["physical"])
			}
			if script := stepHostPath(got["script"]); !filepath.IsAbs(script) || got["scriptReadable"] != "yes" {
				t.Errorf("步骤脚本的路径应该是读得到的绝对路径，得到 %q（读得到：%q）", got["script"], got["scriptReadable"])
			}
			if body := h.fake.body("/run/completejob"); !strings.Contains(body, `"conclusion":"succeeded"`) {
				t.Errorf("作业应该成功：%s", body)
			}
		})
	}
}

// 一个作业还在运行的时候，GitHub 又送来一条任务引用：Runner 照样取任务详情、记下第二个作业；第二个作业排在第一个之后
// 运行（同一时间只跑一个），两个作业的结果各报各的。
func TestGithubRunRunsSecondJobAfterTheFirst(t *testing.T) {
	base := t.TempDir()
	recordPath, releasePath := filepath.Join(base, "record.txt"), filepath.Join(base, "release.txt")
	record := stepPath(recordPath)
	firstScript := fmt.Sprintf("echo '1 start' >> '%s'\nwhile [ ! -f '%s' ]; do sleep 0.05; done\necho '1 end' >> '%s'",
		record, stepPath(releasePath), record)
	secondScript := fmt.Sprintf("echo '2 start' >> '%s'\necho '2 end' >> '%s'", record, record)
	steps := func(name, script string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`[
			{"displayName":"%s","type":"action","reference":{"type":"script"},"contextName":"%s",
			 "inputs":{"script":%s,"shell":"sh"}}
		]`, name, name, mustJSON(t, script)))
	}
	var polls, acquires atomic.Int32
	h := startGithubRunWith(t, steps("first", firstScript), renewOK, ghsource.ListenTimings{},
		func(fake *runFake, srv string, job map[string]any, _ *githubRunParams) {
			// 第二个作业与第一个作业的定义相同，只换编号、名字和步骤。
			data, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			var job2 map[string]any
			if err := json.Unmarshal(data, &job2); err != nil {
				t.Fatal(err)
			}
			job2["jobId"], job2["jobDisplayName"], job2["jobName"], job2["requestId"] = "job-2", "second", "second", 8
			job2["steps"] = steps("second", secondScript)
			fake.route("GET", "/broker/message", func(w http.ResponseWriter, r *http.Request) {
				n := polls.Add(1)
				if n > 2 {
					// 两条任务引用都交出去之后，像没有消息的长轮询那样等着，直到请求被取消。
					<-r.Context().Done()
					return
				}
				ref, _ := json.Marshal(map[string]any{"runner_request_id": fmt.Sprintf("rr-%d", n), "should_acknowledge": true,
					"run_service_url": srv + "/run/"})
				runJSON(200, map[string]any{"messageId": 4 + n, "messageType": ghsource.MessageJobRequest, "body": string(ref)})(w, r)
			})
			fake.route("POST", "/run/acquirejob", func(w http.ResponseWriter, r *http.Request) {
				acquires.Add(1)
				var req struct {
					JobMessageID string `json:"jobMessageId"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.JobMessageID == "rr-2" {
					runJSON(200, job2)(w, r)
					return
				}
				runJSON(200, job)(w, r)
			})
			// 两个作业各占一条线去跑，谁先通过第一次续租谁先排到执行的位置，先后并不由到达的顺序决定。第二个作业的第一次续租
			// 等第一个作业的步骤跑起来（写下「1 start」）之后再成功：这里要验的是第一个作业在跑的时候，第二个作业只排队。
			fake.route("POST", "/run/renewjob", func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					JobID string `json:"jobId"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.JobID == "job-2" {
					deadline := time.Now().Add(60 * time.Second)
					for time.Now().Before(deadline) {
						if data, _ := os.ReadFile(recordPath); strings.Contains(string(data), "1 start") {
							break
						}
						select {
						case <-r.Context().Done():
							return
						case <-time.After(10 * time.Millisecond):
						}
					}
				}
				renewOK(w, r)
			})
		})

	// 等到第一个作业的步骤跑起来（它在等放行）并且 Runner 取过两次任务详情：第二个作业已经记下、第一次续租也已经成功，
	// 这时它在执行的位置上排队，不能已经开始。
	deadline := time.Now().Add(90 * time.Second)
	started := func() bool {
		data, _ := os.ReadFile(recordPath)
		return strings.Contains(string(data), "1 start")
	}
	for (acquires.Load() < 2 || !started()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := acquires.Load(); n != 2 {
		t.Fatalf("取任务详情的次数应该是 2，得到 %d\n%s", n, h.errOut.String())
	}
	if !started() {
		t.Fatalf("第一个作业的步骤没有跑起来：%s", h.errOut.String())
	}
	if data, _ := os.ReadFile(recordPath); strings.Contains(string(data), "2 start") {
		t.Fatalf("第一个作业还没有结束，第二个作业不应该开始：%s", data)
	}
	if err := os.WriteFile(releasePath, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitReports(2)
	if code := h.stop(t); code != exitOK {
		t.Fatalf("code = %d\n%s", code, h.errOut.String())
	}

	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(data)), "1 start\n1 end\n2 start\n2 end"; got != want {
		t.Errorf("两个作业应该一个结束之后另一个才开始，记录是：\n%s\n应该依次是：\n%s", data, want)
	}
	reports := h.fake.bodiesOf("/run/completejob")
	if len(reports) != 2 {
		t.Fatalf("应该上报两份作业结果，得到 %d 份：%q", len(reports), reports)
	}
	for i, want := range []string{`"jobId":"job-1"`, `"jobId":"job-2"`} {
		if !strings.Contains(reports[i], want) || !strings.Contains(reports[i], `"conclusion":"succeeded"`) {
			t.Errorf("第 %d 份作业结果应该是 %s 成功：%s", i+1, want, reports[i])
		}
	}
	if text := h.errOut.String(); !strings.Contains(text, "开始跑作业 build") || !strings.Contains(text, "开始跑作业 second") {
		t.Errorf("运行记录里应该有两个作业开始的记录：\n%s", text)
	}
}
