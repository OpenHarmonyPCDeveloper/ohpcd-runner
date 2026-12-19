// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package main

// `ohpcd-runner github run`：按状态目录里的登记连上 GitHub 的取消息服务取任务，把作业放进隔离后端执行并上报结果。
// 取任务的做法见 internal/ghsource（Broker.Listen），执行与上报见 internal/ghjob。
//
//	ohpcd-runner github run [--state-dir 目录] [--work-root 目录] [--isolation 级别] [--events] [--log-file 路径] [其它参数]
//
// 运行记录写 stderr（指定 --log-file 时改写文件）；--events 把状态变化逐行 JSON 写到 stdout，形状与 run 子命令相同
// （runner.Event），宿主应用据此显示状态。
// 收到 SIGINT / SIGTERM 时停止取任务：正在跑的作业按取消收场（收尾步骤跑完），结果报上去之后才退出。

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghjob"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghsource"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/runner"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/seal"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/task"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// githubRunParams 是 github run 解析完参数后的取值。
type githubRunParams struct {
	stateDir, workRoot, basePath, isolation, taskHome, caBundle, logLevel, logFile string
	memoryMax, cpuQuota                                                            string
	tasksMax, logKeep                                                              int
	jobLogMaxBytes, logMaxBytes                                                    int64
	cancelGrace                                                                    time.Duration
	events                                                                         bool
	// limits 是核对并补过缺省值的三项上限（validate 里填）。
	limits config.Limits
}

// githubDefaultIsolation 是没有指定 --isolation 时这个参数的取值：环境变量里设了且不是空白就用它，否则留空。留空表示没有指定：
// github run 只用工作目录后端（GitHub 的作业步骤通常要联网——取依赖、访问接口，bwrap 后端里没有网络），登记的级别是
// 工作目录后端在这个平台上如实达到的级别。要 bwrap 后端时显式指定 --isolation 或 OHPCD_RUNNER_ISOLATION。
// 环境变量设了却是空白（例如 OHPCD_RUNNER_ISOLATION=）与没有设一样：不当作指定了 auto。
func githubDefaultIsolation() string {
	v, set := os.LookupEnv(config.EnvPrefix + "ISOLATION")
	if !set || strings.TrimSpace(v) == "" {
		return ""
	}
	return strings.TrimSpace(v)
}

func parseGithubRun(args []string, stderr io.Writer) (*githubRunParams, error) {
	env := config.FromEnv()
	fs := flag.NewFlagSet("github run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	p := &githubRunParams{}
	fs.StringVar(&p.stateDir, "state-dir", env.StateDir, "状态目录：读它下面的 github.json（先执行 github register）")
	fs.StringVar(&p.workRoot, "work-root", env.WorkRoot, "作业工作目录的根目录（每个作业一个一次性目录）；空 = 状态目录下的 work")
	fs.StringVar(&p.isolation, "isolation", githubDefaultIsolation(), "auto|strong|workspace|degraded（没有指定时用工作目录后端：作业步骤要联网）")
	fs.StringVar(&p.basePath, "base-path", env.BasePath, "作业步骤的 PATH（宿主把自己的工具链带上）")
	fs.StringVar(&p.memoryMax, "memory-max", env.Limits.MemoryMax, "每个作业的内存上限")
	fs.StringVar(&p.cpuQuota, "cpu-quota", env.Limits.CPUQuota, "每个作业的 CPU 上限")
	fs.IntVar(&p.tasksMax, "tasks-max", env.Limits.TasksMax, "每个作业的进程数上限")
	fs.StringVar(&p.taskHome, "task-home", env.TaskHome, "作业步骤的 HOME（缺省：一次性目录里的 .home）")
	fs.Int64Var(&p.jobLogMaxBytes, "job-log-max-bytes", env.JobLogMaxBytes, "本机作业日志文件的大小上限")
	fs.DurationVar(&p.cancelGrace, "cancel-grace", time.Minute, "GitHub 取消作业之后收尾步骤最长还能跑多久")
	fs.StringVar(&p.caBundle, "ca-bundle", env.CABundlePath, "根证书 PEM 文件（系统没有可读的根证书时用）")
	fs.StringVar(&p.logLevel, "log-level", env.LogLevel, "日志级别 debug|info|warn|error")
	fs.BoolVar(&p.events, "events", false, "状态变化逐行 JSON 打到 stdout")
	fs.StringVar(&p.logFile, "log-file", "", "日志文件（缺省 stderr；按大小轮转）")
	fs.Int64Var(&p.logMaxBytes, "log-max-bytes", env.LogMaxBytes, "日志文件单个的上限（到了就轮转）")
	fs.IntVar(&p.logKeep, "log-keep", env.LogKeep, "日志轮转保留的旧文件个数")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("多余的参数：%s", strings.Join(fs.Args(), " "))
	}
	return p, nil
}

// validate 核对参数并补缺省值。
func (p *githubRunParams) validate() error {
	invalid := func(format string, a ...any) error {
		return fmt.Errorf("%w：%s", config.ErrConfig, fmt.Sprintf(format, a...))
	}
	if p.stateDir == "" {
		return invalid("github run 的 --state-dir 不能为空")
	}
	if p.workRoot == "" {
		p.workRoot = p.stateDir + "/work"
	}
	switch p.isolation {
	case "", "auto", "strong", "workspace", "degraded": // 空 = 没有指定
	default:
		return invalid("github run 的 --isolation 只能是 auto/strong/workspace/degraded，收到：%q", p.isolation)
	}
	p.limits = config.Limits{MemoryMax: p.memoryMax, CPUQuota: p.cpuQuota, TasksMax: p.tasksMax}.WithDefaults()
	if err := config.ValidateLimits(p.limits); err != nil {
		return err
	}
	if p.cancelGrace < time.Second || p.cancelGrace > time.Hour {
		return invalid("github run 的 --cancel-grace 要在 1s..1h，收到：%s", p.cancelGrace)
	}
	if _, ok := logx.ParseLevel(p.logLevel); !ok {
		return invalid("github run 的 --log-level 只能是 debug/info/warn/error，收到：%q", p.logLevel)
	}
	if p.basePath == "" {
		p.basePath = config.DefaultBasePath
	}
	if p.jobLogMaxBytes <= 0 {
		p.jobLogMaxBytes = config.DefaultJobLogMaxBytes
	}
	if p.jobLogMaxBytes < config.MinJobLogMaxBytes || p.jobLogMaxBytes > config.MaxJobLogMaxBytes {
		return invalid("github run 的 --job-log-max-bytes 必须在 64KiB..64MiB，收到：%d", p.jobLogMaxBytes)
	}
	// 日志文件的轮转上限与保留个数（只在指定了 --log-file 时用到），取值范围与 run 子命令相同。
	if p.logMaxBytes <= 0 {
		p.logMaxBytes = config.DefaultLogMaxBytes
	}
	if p.logMaxBytes < config.MinLogMaxBytes || p.logMaxBytes > config.MaxLogMaxBytes {
		return invalid("github run 的 --log-max-bytes 必须在 64KiB..1GiB，收到：%d", p.logMaxBytes)
	}
	if p.logKeep <= 0 {
		p.logKeep = config.DefaultLogKeep
	}
	if p.logKeep > config.MaxLogKeep {
		return invalid("github run 的 --log-keep 必须在 1..%d，收到：%d", config.MaxLogKeep, p.logKeep)
	}
	return nil
}

// githubJobRunner 是执行 GitHub 作业的一方（ghjob.Runner）。
type githubJobRunner interface {
	RunJob(ctx context.Context, run *ghsource.JobRun)
	Wait(ctx context.Context) error
	ShutdownWait() time.Duration
}

// githubRunDeps 是 github run 用到的、测试里可以替换掉的部分。
type githubRunDeps struct {
	load      func(path string) (*ghsource.Registration, *ghsource.Key, error)
	backend   func(isolation.SelectOptions) (isolation.Backend, isolation.Assessment, error)
	newBroker func(reg *ghsource.Registration, key *ghsource.Key, opt ghsource.BrokerOptions) (*ghsource.Broker, error)
	newJobs   func(opt ghjob.Options) (githubJobRunner, error)
	listen    func(ctx context.Context, b *ghsource.Broker, opt ghsource.ListenOptions) error
	// hide 把进程设成不可转储。空 = 调用方明确让它保持可转储（OHPCD_RUNNER_DUMPABLE=1），或者这个平台不做。
	// 不为空而它失败时 github run 不启动。
	hide func() error
	// caBundle 是取源码包与动作包用的根证书包（--ca-bundle，与取任务用的是同一份）；空 = 系统里的根证书。
	caBundle []byte
	// events 收 --events 的事件（逐行 JSON）。空 = 标准输出。
	events io.Writer
}

func cmdGithubRun(args []string, stderr io.Writer) int {
	p, err := parseGithubRun(args, stderr)
	if err != nil {
		return exitUsage
	}
	ca, err := readCA(p.caBundle)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner github run：", err)
		return exitConfig
	}
	client, err := ghsource.NewClient(ca)
	if err != nil {
		fmt.Fprintf(stderr, "ohpcd-runner github run：根证书包 %s 不能用—— %v\n", p.caBundle, err)
		return exitConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := githubRunDeps{
		load:    ghsource.LoadRegistration,
		backend: isolation.Select,
		newBroker: func(reg *ghsource.Registration, key *ghsource.Key, opt ghsource.BrokerOptions) (*ghsource.Broker, error) {
			opt.Client = client
			return ghsource.NewBroker(reg, key, opt)
		},
		newJobs: func(opt ghjob.Options) (githubJobRunner, error) { return ghjob.New(opt) },
		listen: func(ctx context.Context, b *ghsource.Broker, opt ghsource.ListenOptions) error {
			return b.Listen(ctx, opt)
		},
		caBundle: ca,
	}
	// 登记的长期私钥在内存里：与 run 子命令一样，把进程设成不可转储（OHPCD_RUNNER_DUMPABLE=1 保持可转储）。
	// 要在登记（私钥）读进内存之前设好，所以它在 githubRun 里排在最前面。
	if runtime.GOOS == "linux" && !config.FromEnv().Dumpable {
		d.hide = seal.Hide
	}
	return githubRun(ctx, *p, d, stderr)
}

// githubRun 取任务并执行作业，直到 ctx 结束或者出现不该再重试的错误。
// 退出码：0 已停止（收到 SIGINT / SIGTERM）· 3 GitHub 那边不能再取任务，或本地出错 · 4 输入或本地环境不对。
func githubRun(ctx context.Context, p githubRunParams, d githubRunDeps, stderr io.Writer) int {
	const cmd = "ohpcd-runner github run："
	if err := p.validate(); err != nil {
		fmt.Fprintln(stderr, cmd, err)
		return exitConfig
	}
	// 登记里的长期私钥等于这台机器在仓库里的身份：同一个用户的其他进程（包括作业进程）读得到 Runner 的内存就拿得走它。
	// 所以先设成不可转储，设不成就不启动；明确可以接受时由 OHPCD_RUNNER_DUMPABLE=1 放行。
	if d.hide != nil {
		if err := d.hide(); err != nil {
			fmt.Fprintf(stderr, "%s无法把 Runner 进程设成不可转储（%v），不启动：登记里的长期私钥会被同一个用户的其他进程读得到。\n"+
				"  确认可以接受时，设置 OHPCD_RUNNER_DUMPABLE=1 之后再运行\n", cmd, err)
			return exitConfig
		}
	}
	reg, key, err := d.load(filepath.Join(p.stateDir, ghsource.CredentialFileName))
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		return exitConfig
	}
	if reg == nil {
		fmt.Fprintf(stderr, "%s状态目录里没有 GitHub 登记（%s）：先执行 ohpcd-runner github register\n", cmd, p.stateDir)
		return exitConfig
	}
	level, _ := logx.ParseLevel(p.logLevel)
	// 运行记录缺省写 stderr；指定了 --log-file 时改写文件，按大小轮转（与 run 子命令相同）。退出前的原因仍写一行到 stderr。
	var w io.Writer = stderr
	if p.logFile != "" {
		rw, err := logx.NewRotatingWriter(p.logFile, p.logMaxBytes, p.logKeep)
		if err != nil {
			fmt.Fprintf(stderr, "%s日志文件打不开—— %v\n", cmd, err)
			return exitConfig
		}
		defer rw.Close()
		w = rw
	}
	dw := logx.NewDropWriter(w, 1024)
	defer dw.Close()
	red := logx.NewRedactor()
	log := logx.New(dw, level, red)
	// 状态输出（--events）走标准输出的排队写入器，事件形状与 run 子命令相同（runner.Event）。个别事件不带 --events 也写
	// （Always），例如某个作业步骤没能装上系统调用过滤。事件里的说明文字与运行记录一样先脱敏。
	out := d.events
	if out == nil {
		out = os.Stdout
	}
	edw := logx.NewDropWriter(out, 256)
	defer edw.Close()
	emit := func(e runner.Event) {
		if !p.events && !e.Always {
			return
		}
		e.At = time.Now().UTC()
		e.WorkerID = reg.Name
		// 说明文字、任务信息与步骤名都先脱敏（与 run 子命令相同）
		runner.ScrubEvent(red, &e)
		b, _ := json.Marshal(e)
		_, _ = edw.Write(append(b, '\n'))
	}
	// 运行记录里写的工作目录：隔离后端把它换成了绝对路径（基准是进程的当前目录），这里写同一个值。
	workRoot := p.workRoot
	if abs, err := filepath.Abs(p.workRoot); err == nil {
		workRoot = abs
	}

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		return exitConfig
	}
	// 隔离后端与 run 子命令的选法相同（见 main.go 的 assemble）；没有指定隔离级别时只用工作目录后端，不试 bwrap 后端
	// （作业步骤要联网）。工作目录后端启动的每个作业步骤经 seal 装系统调用过滤。
	backend, assessment, err := d.backend(isolation.SelectOptions{
		WorkRoot: p.workRoot, BasePath: p.basePath, Isolation: p.isolation, PlatformLevel: config.DefaultIsolation, Limits: p.limits,
		WorkspaceOnly: p.isolation == "",
		SealProgram:   self, NoSeal: config.FromEnv().NoSeal,
	})
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		return exitFor(err)
	}
	for _, note := range assessment.Notes {
		log.Warn("隔离后端自评", "note", note)
	}
	log.Info("隔离后端已选定", "backend", backend.Kind(), "level", backend.Level(), "max_level", backend.MaxLevel())
	if _, ok := backend.(*isolation.WorkspaceBackend); ok {
		// 已知限制：工作目录后端下作业进程与 Runner 是同一个系统用户，挡不住作业进程读本机的 GitHub 登记。
		log.Warn("工作目录后端：作业进程与 Runner 是同一个系统用户，作业进程读得到本机的 GitHub 登记（等于能以这台机器的身份" +
			"从仓库取任务）；仓库里有写权限的人都按能使用这台机器的身份对待。要隔开作业进程时指定 --isolation strong")
		log.Warn("工作目录后端不实施 --memory-max、--cpu-quota、--tasks-max：作业步骤可以占用本机全部的内存与 CPU")
	}
	backend.SetTaskHome(p.taskHome)
	// 工作目录后端：Runner 当子收割者，启动时把上一次运行留下的作业目录与作业进程清一遍（同 run 子命令）。
	if _, ok := backend.(*isolation.WorkspaceBackend); ok && runtime.GOOS == "linux" {
		if err := isolation.BecomeSubreaper(); err != nil {
			log.Warn("无法把 Runner 设成子收割者：作业结束时只能按工作目录清理残留进程", "error", err.Error())
		}
	}
	if sw, ok := backend.(interface{ SweepStale() isolation.SweepResult }); ok && runtime.GOOS == "linux" {
		sr := sw.SweepStale()
		if sr.Directories > 0 || sr.Processes > 0 {
			log.Info("已清理上一次运行留下的作业", "directories", sr.Directories, "processes", sr.Processes)
		}
		if sr.Skipped > 0 {
			log.Warn("工作目录里有以 task- 开头、看不出是本 Runner 建的项，没有清理：确认不是本 Runner 的东西之后可以手动删除",
				"work_root", workRoot, "entries", sr.Skipped)
		}
	}
	jobs, err := d.newJobs(ghjob.Options{
		Backend: backend, Log: log, RunnerName: reg.Name, CancelGrace: p.cancelGrace, JobLogMaxBytes: p.jobLogMaxBytes,
		CABundle: d.caBundle,
		// 宿主通道：每个作业的实时记录（状态目录的 jobs/ 下）与步骤事件（标准输出的 step_started / step_finished）
		TranscriptDir: transcript.Dir(p.stateDir), RepoURL: reg.Endpoint.RepoURL,
		OnStepUnsealed: func(taskID, step, reason string) {
			log.Warn("作业步骤没有装上系统调用过滤", "task", taskID, "step", step, "reason", reason)
			emit(runner.Event{Event: "seal_unavailable", TaskID: taskID, Step: step, Reason: reason, Always: true})
		},
		OnStep: func(taskID string, e transcript.StepEvent) {
			index := e.Index
			ev := runner.Event{Event: "step_started", TaskID: taskID, TaskType: config.CIActions, Step: e.Name, StepIndex: &index}
			if e.Finished {
				ev.Event, ev.Conclusion, ev.DurationMS = "step_finished", e.Conclusion, e.Duration.Milliseconds()
			}
			emit(ev)
		},
		OnEvent: func(e ghjob.Event) {
			// 作业的开始与结束：形状与控制面来源的 task_started / task_finished 相同（任务类型 ci.actions）。
			// 作业结论取 GitHub 的写法。作业级只有 succeeded / failed / canceled / abandoned 四种；
			// succeededWithIssues 与 skipped 只出现在步骤结果的换算里（见 executor）。
			ev := runner.Event{Event: "task_started", TaskID: e.TaskID, TaskType: config.CIActions, JobName: e.JobName}
			if e.Finished {
				ev.Event, ev.Conclusion, ev.Outcome = "task_finished", string(e.Conclusion), string(task.Reported)
				if !e.Reported {
					ev.Outcome, ev.Error = string(task.Unreported), e.Err
				}
			} else {
				// 任务开始时就知道的信息（仓库、工作流、运行编号与次数、触发事件、分支、提交、运行地址、步骤总数）
				i := e.Info
				ev.Source, ev.Repository, ev.Workflow = i.Source, i.Repository, i.Workflow
				ev.RunID, ev.RunNumber, ev.RunAttempt, ev.EventName = i.RunID, i.RunNumber, i.RunAttempt, i.EventName
				ev.Ref, ev.SHA, ev.RunURL, ev.StepsTotal = i.Ref, i.SHA, i.RunURL, len(i.Steps)
			}
			emit(ev)
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		if errors.Is(err, ghsource.ErrInvalidInput) {
			return exitConfig
		}
		return exitFor(err)
	}
	// 启动时清理过期的作业实时记录（只留最近若干个作业、若干天，见 internal/transcript）
	if n := transcript.Sweep(transcript.Dir(p.stateDir), 0, 0); n > 0 {
		log.Info("清理了过期的作业实时记录", "removed", n)
	}
	b, err := d.newBroker(reg, key, ghsource.BrokerOptions{UserAgent: githubUserAgent()})
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		return exitConfig
	}
	log.Info("开始从 GitHub 取任务", "runner", reg.Name, "repo", reg.Endpoint.Owner+"/"+reg.Endpoint.Repo,
		"labels", strings.Join(reg.LabelNames(), ","), "work_root", workRoot)
	err = d.listen(ctx, b, ghsource.ListenOptions{
		// 循环退出时等正在跑的作业按取消收场、把结果报完，再结束会话（官方客户端也是等作业结束后才结束会话）。
		// 给宿主应用报心跳的间隔与 run 子命令相同。
		Timings: ghsource.ListenTimings{ShutdownWait: jobs.ShutdownWait(), Heartbeat: runner.HostHeartbeatInterval},
		Log:     func(msg string) { log.Info(msg) },
		RunJob:  jobs.RunJob,
		// 宿主心跳：取任务的循环每过一个节拍写一条（循环自己卡住时不会写），宿主应用据此判断 Runner 有没有卡死。
		OnHeartbeat: func(interval time.Duration) {
			emit(runner.Event{Event: "heartbeat", IntervalMS: interval.Milliseconds()})
		},
		// 与 GitHub 连不连得上：建会话没有成功、取消息出错时每出一次错发一次 github_unreachable（Attempts 是连续出错的次数），
		// 恢复时发一次 github_reachable。控制面来源是连续失败满一段时间才发一次，这里每出一次错都发：取消息出错的间隔
		// 本来就不短，宿主要能如实显示重试了几次。
		OnReady: func() { emit(runner.Event{Event: "ready"}) },
		OnUnreachable: func(what string, err error, attempts int) {
			// 先打码再截断：先截断的话，密钥恰好横跨截断位置时前半段对不上登记的值，不会被遮住。
			emit(runner.Event{Event: "github_unreachable", Error: logx.Clip(red.Scrub(what+"："+err.Error()), 400), Attempts: attempts})
		},
		OnReachable: func(attempts int, failedFor time.Duration) {
			emit(runner.Event{Event: "github_reachable", Attempts: attempts, FailedFor: failedFor.Truncate(time.Second).String()})
		},
	})
	// 循环已经返回而作业还没有结束（等的时间到了）：再等一会儿。结果报不上去，GitHub 上会留下一个没有结果的作业。
	wctx, cancel := context.WithTimeout(context.Background(), jobs.ShutdownWait())
	defer cancel()
	stopped := runner.Event{Event: "stopped"}
	if werr := jobs.Wait(wctx); werr != nil {
		// 等不到时 stopped 事件带上原因（与控制面来源相同），宿主看得出有一个作业的结果可能没有报上去。
		const why = "等待正在跑的作业结束没有等到：它的结果可能没有报上去"
		log.Warn(why, "error", werr.Error())
		stopped.Error = "排空超时"
		if p.logFile != "" {
			// 运行记录只写进了日志文件：原因再往标准错误写一行。
			fmt.Fprintf(stderr, "%s%s（%v）\n", cmd, why, werr)
		}
	}
	emit(stopped)
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		log.Info("已停止")
		return exitOK
	case errors.Is(err, ghsource.ErrInvalidInput):
		fmt.Fprintln(stderr, cmd, err)
		return exitConfig
	case errors.Is(err, ghsource.ErrRunnerNotFound), errors.Is(err, ghsource.ErrRevoked), errors.Is(err, ghsource.ErrVersionTooOld):
		// 这几种情况要换一份登记才能继续：说明怎么办。
		fmt.Fprintf(stderr, "%s%v\n  GitHub 上不再认这个 runner 的登记时：执行 ohpcd-runner github forget 清掉本机的登记，重新登记后再运行\n", cmd, err)
		return exitInfra
	}
	fmt.Fprintln(stderr, cmd, err)
	return exitInfra
}
