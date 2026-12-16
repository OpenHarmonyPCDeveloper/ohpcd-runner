// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package ghjob 把 GitHub 下发的作业交给 Actions 执行器、在隔离后端里跑完，再把步骤状态、日志与结果报给 GitHub。
// 它是取任务循环（ghsource.Broker.Listen）里执行作业的那一方。
package ghjob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghsource"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

const (
	// defaultCancelGrace 是 GitHub 取消作业之后收尾步骤（if: always() 等）最长还能跑多久（官方客户端给作业至少 60 秒收尾）。
	defaultCancelGrace = time.Minute
	// finishTimeout 是作业结束后等剩下的步骤状态与日志传完的时间：等不及就先上报结果，剩下的上传在后台继续。
	finishTimeout = 2 * time.Minute
	// taskIDPrefix 是 GitHub 作业的任务目录的前缀（任务号 = 前缀 + 作业编号里的字母数字）。
	taskIDPrefix = "gh-"
)

// Options 是执行 GitHub 作业需要的输入。
type Options struct {
	// Backend 是隔离后端（isolation.Select 选定的那个）。
	Backend isolation.Backend
	// Log 收运行记录（runner.log）。
	Log *logx.Logger
	// RunnerName 是这个 runner 在 GitHub 上登记的名字：RUNNER_NAME 与 runner.name 取它；空 = 取主机名。
	RunnerName string
	// CancelGrace 是 GitHub 取消作业之后收尾步骤最长还能跑多久；<= 0 取 60 秒。到期作业还没结束就强制停止，按取消上报。
	CancelGrace time.Duration
	// JobLogMaxBytes 是本机作业日志文件的大小上限；<= 0 用执行器的缺省值。
	JobLogMaxBytes int64
	// OnStepUnsealed（可为空）：某个作业步骤没能带着系统调用过滤运行时调用一次，参数是任务编号、步骤名与原因。
	OnStepUnsealed func(taskID, step, reason string)
	// CABundle 是取源码包与动作包时信任的根证书（PEM）；空 = 系统里的根证书。与 github run 的 --ca-bundle 是同一份：
	// 系统没有可读的根证书时（鸿蒙工位）不给它，取任务连得上、取源码包却连不上。
	CABundle []byte
	// OnEvent（可为空）：作业开始、作业结束时各调用一次（见 Event）。宿主应用据此显示状态。
	OnEvent func(Event)
	// TranscriptDir（可为空）：宿主通道的记录目录（见 internal/transcript）。给出时每个作业在这里有一份实时记录——
	// 任务信息、每一步的开始与结束、输出、结束结果。空 = 不写记录，步骤事件照常交给 OnStep。
	TranscriptDir string
	// RepoURL 是仓库的地址（登记端点的 RepoURL）：给出时任务信息里的 RunURL 是这次运行在 GitHub 上的页面
	// （<RepoURL>/actions/runs/<运行编号>）。空 = 不给 RunURL。
	RepoURL string
	// OnStep（可为空）：一步开始、结束时各调用一次（参数是任务编号与这一步的事件），宿主应用据此显示步骤进度。
	OnStep func(taskID string, e transcript.StepEvent)
}

// Event 是执行一个 GitHub 作业的过程中交给调用方的一条通知：作业开始，或者作业结束。
type Event struct {
	// TaskID 是这个作业在本机的任务编号（作业目录是 work/task-<TaskID>/）；JobID 是 GitHub 的作业编号，JobName 是 GitHub 上显示的作业名。
	TaskID, JobID, JobName string
	// Finished 为 false 是作业开始。为 true 是作业结束：Conclusion 是作业的结论，Reported 说明结果有没有报上去 GitHub，
	// 没有报上去时 Err 是原因。
	Finished   bool
	Conclusion ghsource.JobConclusion
	Reported   bool
	Err        string
	// Info 是作业开始的通知里带上的任务信息（仓库、工作流、运行编号、步骤清单……见 transcript.Info）；作业消息这台 runner
	// 执行不了时只有来源与作业名。
	Info transcript.Info
}

// Runner 执行 GitHub 的作业。一个 runner 一次只跑一个作业（同 GitHub 的 runner）：先后到的作业排队。
type Runner struct {
	opt   Options
	ex    *executor.CIActions
	grace time.Duration

	// src、dl 不为空时用它们取源码包与动作包（包内的测试换成不出网的）；平时用 ghsource 的取压缩包部件，
	// 它的连接设置是 tr（按 CABundle 建好，各个作业共用）。
	src executor.SourceFetcher
	dl  executor.ArchiveDownloader
	tr  http.RoundTripper

	// gate 里放一个记号说明有作业在执行（或者在排队）；Wait 靠它等作业结束。
	gate chan struct{}
	// hidden 是当前作业登记打码的值（作业令牌、密钥、掩码提示）。只在持有 gate 时读写；上报结果与「作业结束」的
	// 通知之后才注销，见 RunJob。
	hidden []string
	// live 是当前作业的实时记录（宿主通道）；没有记录目录、或者作业还没到能记的时候为空。只在持有 gate 时读写。
	live *transcript.Recorder
}

// New 造执行 GitHub 作业的一方。CABundle 不是合法的根证书包时返回错误。
func New(opt Options) (*Runner, error) {
	if opt.Backend == nil || opt.Log == nil {
		return nil, fmt.Errorf("%w：执行 GitHub 作业要有隔离后端和运行记录", ghsource.ErrInvalidInput)
	}
	tr, err := ghsource.NewArchiveTransport(opt.CABundle)
	if err != nil {
		return nil, fmt.Errorf("%w：取源码包与动作包用的根证书包—— %v", ghsource.ErrInvalidInput, err)
	}
	ex := executor.NewCIActions()
	if opt.JobLogMaxBytes > 0 {
		ex.SetJobLogMaxBytes(opt.JobLogMaxBytes)
	}
	grace := opt.CancelGrace
	if grace <= 0 {
		grace = defaultCancelGrace
	}
	return &Runner{opt: opt, ex: ex, grace: grace, tr: tr, gate: make(chan struct{}, 1)}, nil
}

// RunJob 跑一个作业并上报结果，是 ghsource.ListenOptions.RunJob 的实现。
//
// GitHub 取消这个作业（jobCtx 结束）时终止正在跑的步骤，收尾步骤跑完就结束，结果按「取消」上报；收尾超过 CancelGrace
// 还没结束就强制停止。作业的租期失效时（见 ghsource.JobRun.LeaseLost）同样终止它，结果按「放弃」上报（同官方客户端）。
// 作业执行不了（消息里有这台 runner 做不了的东西、任务目录建不出来）时按失败上报。
// 一个 runner 一次只跑一个作业（同 GitHub 的 runner）：有作业在跑时，后来的作业在这里排队。
func (r *Runner) RunJob(jobCtx context.Context, run *ghsource.JobRun) {
	if run == nil || run.Message == nil {
		return
	}
	r.gate <- struct{}{}
	defer func() { <-r.gate }()
	ev := Event{TaskID: taskID(run.Message.JobID), JobID: run.Message.JobID, JobName: run.Message.JobDisplayName}
	// 作业开始的通知带上任务开始时就知道的信息（仓库、工作流、运行编号、步骤清单）：宿主据此显示「在跑的是哪个工作流的哪一步」
	if plan, err := ghsource.ConvertJob(run.Message); err == nil {
		ev.Info = r.describe(plan)
	}
	r.emit(ev)
	res := r.execute(jobCtx, run)
	// 作业期间登记打码的值留到上报与「作业结束」的通知之后才注销：这两处的文字（上报出错的运行记录、通知里的原因）
	// 如果带着作业密钥，也要被打码。
	defer r.forgetHidden()
	completeErr := run.Complete(res)
	// 实时记录的结束结果在上报之后才写：结果报没报上去 GitHub 也是记录的一部分
	r.finishTranscript(completeErr == nil, res.Conclusion, completeErr)
	if completeErr != nil {
		r.log().Error("向 GitHub 上报作业结果没有成功", "job", run.Message.JobDisplayName, "error", completeErr.Error())
	}
	// 作业结束的通知在上报之后才发：结果报完（或者确定报不上去）之前，宿主那里一直显示这个作业还在进行
	ev.Finished, ev.Conclusion, ev.Reported = true, res.Conclusion, completeErr == nil
	if completeErr != nil {
		ev.Err = completeErr.Error()
	}
	r.emit(ev)
}

// emit 把一条通知交给调用方；没有要通知的一方时什么都不做。
func (r *Runner) emit(e Event) {
	if r.opt.OnEvent != nil {
		r.opt.OnEvent(e)
	}
}

// forgetHidden 注销当前作业登记打码的值。作业结束后调用（上报与结束的通知之后）；下一个作业登记它自己的。
func (r *Runner) forgetHidden() {
	if len(r.hidden) > 0 {
		r.log().Redactor().Forget(r.hidden...)
		r.hidden = nil
	}
}

// describe 取这个作业开始时就知道的信息（任务信息记录与作业开始的通知用它）：来源是 GitHub，运行地址按仓库地址与运行编号拼。
func (r *Runner) describe(plan *ghsource.JobPlan) transcript.Info {
	var payload map[string]any
	if plan != nil {
		payload = plan.Payload
	}
	info := executor.DescribeTask(transcript.SourceGitHub, config.CIActions, payload, "")
	info.JobName = strings.TrimSpace(info.JobName)
	if info.RunNumber > 0 && r.opt.RepoURL != "" {
		info.RunURL = strings.TrimSuffix(r.opt.RepoURL, "/") + "/actions/runs/" + strconv.Itoa(info.RunNumber)
	}
	return info
}

// startTranscript 建这个作业的实时记录（宿主通道）；没有记录目录时什么都不做。建不成只记一条运行记录，不影响作业。
func (r *Runner) startTranscript(taskID string, info transcript.Info) {
	if r.opt.TranscriptDir == "" {
		return
	}
	rec, err := transcript.Start(r.opt.TranscriptDir, taskID, info)
	if err != nil {
		r.log().Warn("作业的实时记录没有建成（不影响作业）", "task", taskID, "error", logx.Clip(err.Error(), 300))
		return
	}
	r.live = rec
}

// finishTranscript 写这个作业的结束记录并关掉实时记录（向 GitHub 上报之后调用）；这个作业没有记录时什么都不做。
// 说明文字与运行记录一样先脱敏。
func (r *Runner) finishTranscript(reported bool, conclusion ghsource.JobConclusion, err error) {
	if r.live == nil {
		return
	}
	outcome, why := "failed", ""
	if reported {
		outcome = "reported"
	}
	if err != nil {
		why = err.Error()
	}
	red := r.log().Redactor()
	r.live.Finish(outcome, red.Scrub(transcriptConclusion(conclusion)), false, logx.Clip(red.Scrub(why), 500))
	if cerr := r.live.Close(); cerr != nil {
		r.log().Warn("作业的实时记录没有写完（不影响作业）", "error", logx.Clip(cerr.Error(), 300))
	}
	r.live = nil
}

// transcriptConclusion 把 GitHub 的作业结论换成实时记录里统一的写法（success / failure / cancelled；skipped、abandoned 照旧）。
// 标准输出的 task_finished 事件不受影响：那里照旧用 GitHub 的写法。
func transcriptConclusion(c ghsource.JobConclusion) string {
	switch c {
	case ghsource.ConclusionSucceeded, ghsource.ConclusionSucceededWithIssues:
		return "success"
	case ghsource.ConclusionFailed:
		return "failure"
	case ghsource.ConclusionCanceled:
		return "cancelled"
	}
	return string(c)
}

// Wait 等到没有作业在执行（排队的也一起等完），或者 ctx 结束。取任务的循环退出之后、进程结束之前调它：
// 正在跑的作业会按取消收场并把结果报上去，等它报完再退出，GitHub 那边才不会留下一个没有结果的作业。
func (r *Runner) Wait(ctx context.Context) error {
	select {
	case r.gate <- struct{}{}:
		<-r.gate
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ShutdownWait 是取任务的循环退出时等正在跑的作业结束的时间：GitHub 取消之后的收尾宽限期，加上等步骤状态与日志传完的时间。
// 官方客户端在服务停止时也是等正在跑的作业结束之后才结束会话；循环退出时作业按取消收场（见 RunJob）。
func (r *Runner) ShutdownWait() time.Duration { return r.grace + finishTimeout }

// execute 跑一个作业；执行过程中出错（崩溃）也算作业失败，不带崩整个 runner。
// 作业是因为租期失效才被终止的，结果按「放弃」上报：这个作业已经不归这台机器（GitHub 可能已经把它派给了别的 runner）。
func (r *Runner) execute(jobCtx context.Context, run *ghsource.JobRun) (res ghsource.JobResult) {
	name := run.Message.JobDisplayName
	defer func() {
		if p := recover(); p != nil {
			r.log().Error("执行 GitHub 作业时出错", "job", name,
				"panic", logx.Clip(fmt.Sprint(p), 300), "stack", logx.Clip(string(debug.Stack()), 2000))
			res = failedJob(jobCtx.Err() != nil, "The runner encountered an internal error while running this job.")
		}
		if run.LeaseLost() && res.Conclusion == ghsource.ConclusionCanceled {
			res.Conclusion = ghsource.ConclusionAbandoned
		}
	}()
	return r.run(jobCtx, run)
}

func (r *Runner) run(jobCtx context.Context, run *ghsource.JobRun) (res ghsource.JobResult) {
	msg := run.Message
	name := msg.JobDisplayName
	// 结果服务：作业消息里给了地址才有。步骤状态与日志经它报给 GitHub；没有它时 GitHub 页面上只有作业的结论。
	var rep *ghsource.StepReporter
	var observer executor.StepObserver // 交给执行器的；没有结果服务时是空接口（包着空指针的接口不行，执行器会直接调用它）
	if svc, err := run.Results(); err != nil {
		r.log().Warn("结果服务的地址不合法，这个作业不上报步骤状态与日志", "job", name, "error", err.Error())
	} else if svc != nil {
		rep = ghsource.NewStepReporter(svc, func(line string) { r.log().Warn(line, "job", name) })
		observer = rep
	}
	// 作业结束：把剩下的步骤状态与日志传完（等不及就先上报），每一步的结果随作业结论一起交上去。
	defer func() {
		if rep == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), finishTimeout)
		defer cancel()
		if err := rep.Finish(ctx); err != nil {
			r.log().Warn("等不到剩下的步骤状态与日志传完，先上报作业结果", "job", name, "error", err.Error())
		}
		res.StepResults = rep.StepResults()
	}()

	plan, err := ghsource.ConvertJob(msg)
	if err != nil {
		// 作业消息里有这台 runner 执行不了的东西（要求在容器里运行、后台步骤……）：作业失败，原因记在 Set up job 这一步。
		r.log().Warn("GitHub 下发的作业这台 runner 执行不了", "job", name, "error", err.Error())
		setupFailed(rep, err.Error())
		return failedJob(jobCtx.Err() != nil, err.Error())
	}
	// 宿主通道：这个作业的实时记录（任务信息、步骤、输出、结束结果），步骤的开始与结束另外交给调用方
	r.startTranscript(taskID(msg.JobID), r.describe(plan))
	var onStep func(transcript.StepEvent)
	if r.opt.OnStep != nil {
		id := taskID(msg.JobID)
		onStep = func(e transcript.StepEvent) { r.opt.OnStep(id, e) }
	}
	dir, err := r.opt.Backend.Prepare(taskID(msg.JobID))
	if err != nil {
		why := "任务目录创建失败：" + err.Error()
		setupFailed(rep, why)
		return failedJob(jobCtx.Err() != nil, why)
	}
	defer func() {
		dir.CloseRoot()
		if !r.opt.Backend.Cleanup(dir) {
			r.log().Warn("GitHub 作业的任务目录没有清干净", "job", name)
		}
	}()
	if _, err := dir.Root(); err != nil {
		why := "任务目录在宿主侧打不开：" + err.Error()
		if errors.Is(err, isolation.ErrTaskDirMoved) {
			why = "任务目录不是真实目录（被移走，或者被换成了符号链接）"
		}
		setupFailed(rep, why)
		return failedJob(jobCtx.Err() != nil, why)
	}

	// 密钥、作业令牌与随消息下发的掩码提示：作业期间都登记打码（运行记录里也不出现），作业结束（上报与结束的通知之后）才注销。
	hidden := append([]string{plan.Token}, plan.Masks...)
	for _, v := range plan.Secrets {
		hidden = append(hidden, v)
	}
	r.log().Redactor().Add(hidden...)
	r.hidden = hidden
	// 正则形式的掩码提示：只记条数，不记内容（提示的原文自己也是要打码的值）。没有生效的由执行器记进运行记录。
	if n := len(plan.RegexMasks); n > 0 {
		r.log().Info("作业带有正则形式的掩码提示", "job", name, "count", n)
	}

	// 取包器的作业令牌每个作业换一次（取上一个作业令牌的闭包不能留给下一个作业用）；连接设置各个作业共用。
	fetcher := ghsource.NewArchiveFetcher(func() string { return plan.Token })
	fetcher.SetTransport(r.tr)
	src, dl := executor.SourceFetcher(fetcher), executor.ArchiveDownloader(fetcher.Download)
	if r.src != nil {
		src, dl = r.src, r.dl
	}
	// GitHub 取消作业（jobCtx 结束）时不直接取消执行器的上下文：那样收尾步骤也跑不了。这里只关上取消通道，
	// 正在跑的步骤被终止、收尾步骤照常跑；收尾超过了宽限期才取消执行器的上下文（见下面的监视）。
	ctx, cancel := context.WithCancel(context.WithoutCancel(jobCtx))
	defer cancel()
	cancelled, returned, watched := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var forced atomic.Bool
	tok := plan.Token
	// 通知宿主「某一步没有装上系统调用过滤」时带上任务编号：宿主同时看着几个作业时才知道是哪一个。
	var unsealed func(step, reason string)
	if r.opt.OnStepUnsealed != nil {
		id := taskID(msg.JobID)
		unsealed = func(step, reason string) { r.opt.OnStepUnsealed(id, step, reason) }
	}
	// 把作业交给执行器，并等取消的监视收工。执行器出错（崩溃）时同样先让监视收工，再把错误交回去：
	// 不然监视会一直等到作业的上下文结束，泄漏一个协程。stopped 说明作业是因为收尾超过了宽限期才停下的。
	outcome, err, stopped := func() (outcome *executor.Outcome, err error, stopped bool) {
		go func() {
			defer close(watched)
			select {
			case <-jobCtx.Done():
			case <-returned:
				return
			}
			// GitHub 取消了这个作业、它的租期失效了，或者取任务的循环正在结束：终止正在跑的步骤，收尾步骤跑完就结束。
			close(cancelled)
			if run.LeaseLost() {
				r.log().Warn("作业的租期已经失效：终止正在运行的步骤，收尾步骤执行完即结束，结果按放弃上报", "job", name, "cancel_grace", r.grace.String())
			} else {
				r.log().Info("GitHub 作业被取消：终止正在运行的步骤，收尾步骤执行完即结束", "job", name, "cancel_grace", r.grace.String())
			}
			select {
			case <-returned:
			case <-time.After(r.grace):
				if forced.CompareAndSwap(false, true) {
					r.log().Warn("GitHub 作业收尾的宽限期已到，还没有结束：强制停止", "job", name)
					cancel()
				}
			}
		}()
		defer func() {
			close(returned)
			<-watched
			stopped = forced.Load()
		}()
		outcome, err = r.ex.Run(&executor.Context{
			Task: &protocol.ClaimedTask{TaskID: taskID(msg.JobID), Type: config.CIActions, Payload: plan.Payload},
			Dir:  dir, Backend: r.opt.Backend, Log: r.log(), Ctx: ctx, Cancelled: cancelled,
			Report:          func(context.Context, map[string]any) error { return nil },
			Source:          src,
			DownloadArchive: dl,
			Secrets:         plan.Secrets,
			GitHubToken:     tok,
			Masks:           plan.Masks,
			RegexMasks:      plan.RegexMasks,
			// 官方客户端给步骤进程的服务环境变量（上传构建产物、使用缓存、申请身份令牌的官方动作靠它们找到服务）
			ActionServiceEnv: plan.ActionServiceEnv,
			StepServiceEnv:   plan.StepServiceEnv,
			RunnerName:       r.opt.RunnerName,
			Unsealed:         unsealed,
			Steps:            observer,
			// 宿主通道：输出再过一遍运行记录的脱敏（作业令牌、密钥、掩码提示在作业期间都登记在那里）
			Live: transcript.NewSink(r.live, onStep, r.log().Redactor().Scrub),
		})
		return
	}()
	if stopped {
		// 宽限期到了才停下的：执行器交回的结果不作数，按取消上报。
		res.Conclusion = ghsource.ConclusionCanceled
		res.Annotations = []ghsource.Annotation{{Level: ghsource.AnnotationFailure,
			Message: "The runner canceled the job: the cleanup steps did not finish within the cancel grace period."}}
		return res
	}
	if err != nil {
		why := "The runner failed to execute the job."
		var fault *executor.Failure
		if errors.As(err, &fault) && fault.Msg != "" {
			why += " " + fault.Msg
		}
		r.log().Warn("GitHub 作业没有执行完", "job", name, "error", err.Error())
		return failedJob(jobCtx.Err() != nil, why)
	}
	if outcome == nil {
		r.log().Error("执行器没有交回 GitHub 作业的结果", "job", name)
		return failedJob(jobCtx.Err() != nil, "The runner failed to execute the job: the executor returned no result.")
	}
	r.log().Info("GitHub 作业执行结束", "job", name, "conclusion", outcome.Conclusion)
	return resultOf(outcome, jobCtx.Err() != nil)
}

// resultOf 把执行器交回的结果换算成上报给 GitHub 的作业结果。
func resultOf(outcome *executor.Outcome, cancelled bool) ghsource.JobResult {
	res := ghsource.JobResult{Conclusion: ghsource.ConclusionFailed}
	switch outcome.Conclusion {
	case "success":
		res.Conclusion = ghsource.ConclusionSucceeded
	case "cancelled", "timed_out":
		// 作业超时结束与被取消是同一种收场（正在跑的步骤被终止）：GitHub 的作业结论里没有「超时」，按取消上报，
		// 另附一条说明。
		res.Conclusion = ghsource.ConclusionCanceled
		if outcome.Conclusion == "timed_out" {
			res.Annotations = append(res.Annotations, ghsource.Annotation{Level: ghsource.AnnotationFailure,
				Message: "The job has exceeded the maximum execution time."})
		}
	}
	if cancelled && outcome.Conclusion != "success" {
		res.Conclusion = ghsource.ConclusionCanceled
	}
	doc := outcome.Result
	if outs, ok := doc["outputs"].(map[string]any); ok && len(outs) > 0 {
		res.Outputs = make(map[string]ghsource.Variable, len(outs))
		for k, v := range outs {
			if s, ok := v.(string); ok {
				res.Outputs[k] = ghsource.Variable{Value: s}
			}
		}
	}
	if list, ok := doc["annotations"].([]any); ok {
		for _, item := range list {
			if a, ok := item.(map[string]any); ok {
				if note, ok := annotationOf(a); ok {
					res.Annotations = append(res.Annotations, note)
				}
			}
		}
	}
	if why, ok := doc["error"].(string); ok && why != "" {
		if note, noted := jobErrorNote(why, res.Annotations); !noted {
			res.Annotations = append(res.Annotations, note)
		}
	}
	if u, ok := doc["environment_url"].(string); ok {
		res.EnvironmentURL = u
	}
	return res
}

// jobErrorNote 把执行器记在作业级的 error 换成上报给 GitHub 的一条说明。有三种不必另记——那一步的日志里 Runner 已经留了
// 同一件事（同 actions/runner，步骤以非零的退出码结束只有 Process completed with exit code N. 一条，被取消终止的只有
// The operation was canceled. 一条，自己的 timeout-minutes 到了只有 The action 'X' has timed out after N minutes. 一条）；
// 这时 noted 是真。作业在任何一个步骤被终止之前就被取消时没有那一句，照记一条（用同一句英文）。其余的作业级错误
// （没有起进程、文件命令出错、作业超时……）照执行器写的文字记。
func jobErrorNote(why string, notes []ghsource.Annotation) (note ghsource.Annotation, noted bool) {
	note = ghsource.Annotation{Level: ghsource.AnnotationFailure, Message: why}
	switch {
	case why == executor.JobErrorCancelled:
		note.Message = executor.NoteCancelled
	default:
		if name, minutes, isTimeout := executor.JobErrorStepTimeout(why); isTimeout {
			note.Message = fmt.Sprintf(executor.NoteStepTimeout, name, minutes)
			// 那一步留的那一句按句子认：作业级的说明只记了取整之后的上限，从这里换算出的分钟数可能与它差一点
			for _, n := range notes {
				if executor.IsStepTimeoutNote(n.Message) {
					return n, true
				}
			}
		} else if code, ok := executor.JobErrorStepExitCode(why); ok {
			note.Message = fmt.Sprintf(executor.NoteExitCode, code)
		} else {
			return note, false
		}
	}
	for _, n := range notes {
		if n.Message == note.Message {
			return note, true
		}
	}
	return note, false
}

// annotationOf 把执行器记的一条说明（`::warning::` 一类命令产生的）换成上报给 GitHub 的一条。
func annotationOf(a map[string]any) (ghsource.Annotation, bool) {
	msg, _ := a["message"].(string)
	if msg == "" {
		return ghsource.Annotation{}, false
	}
	note := ghsource.Annotation{Level: ghsource.AnnotationNotice, Message: msg}
	switch level, _ := a["annotation_level"].(string); level {
	case "failure", "error":
		note.Level = ghsource.AnnotationFailure
	case "warning":
		note.Level = ghsource.AnnotationWarning
	}
	if title, ok := a["title"].(string); ok {
		note.Title = title
	}
	if path, ok := a["path"].(string); ok {
		note.Path = path
	}
	if n, ok := a["step"].(float64); ok && n == float64(int(n)) {
		line := int(n)
		note.StepNumber = &line
	}
	return note, true
}

// failedJob 是作业没有跑起来时的结果：GitHub 已经取消了这个作业时按取消，否则按失败；原因是一条作业级的说明。
func failedJob(cancelled bool, message string) ghsource.JobResult {
	res := ghsource.JobResult{Conclusion: ghsource.ConclusionFailed,
		Annotations: []ghsource.Annotation{{Level: ghsource.AnnotationFailure, Message: message}}}
	if cancelled {
		res.Conclusion = ghsource.ConclusionCanceled
	}
	return res
}

// setupFailed 是作业还没交给执行器就失败时在 GitHub 页面上留下的记录（同官方客户端在初始化阶段出错时的样子）：
// Set up job 这一步失败并带一行原因，之后是 Complete job。
func setupFailed(rep *ghsource.StepReporter, message string) {
	if rep == nil {
		return
	}
	at := time.Now()
	rep.StepStart(0, "Set up job", at)
	rep.StepOutput(0, []byte("##[error]"+message+"\n"))
	rep.StepEnd(0, "failure", at)
	rep.StepStart(1, "Complete job", at)
	rep.StepEnd(1, "success", at)
}

// taskID 给 GitHub 作业的任务目录起任务号：前缀加作业编号里的字母、数字、下划线与连字符（同 isolation.ValidTaskID 的规矩）。
// 作业编号里一个这样的字符都没有时用它的摘要。
func taskID(jobID string) string {
	var b strings.Builder
	b.WriteString(taskIDPrefix)
	for i := 0; i < len(jobID) && b.Len() < 64; i++ {
		if c := jobID[i]; c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	if b.Len() == len(taskIDPrefix) {
		sum := sha256.Sum256([]byte(jobID))
		b.WriteString(hex.EncodeToString(sum[:8]))
	}
	return b.String()
}

func (r *Runner) log() *logx.Logger { return r.opt.Log }
