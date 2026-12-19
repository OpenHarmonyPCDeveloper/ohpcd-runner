// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/expr"
)

// 各位置能看到的上下文根（PROTOCOL §3.13「表达式」；同 GitHub 文档「上下文可用性」）。
// secrets 能用的位置：作业 env、defaults.run，以及步骤的 run / with / env / name / continue-on-error / timeout-minutes /
// shell / working-directory。不能用的位置：if（条件里不能直接引用密钥）、uses、复合动作内部（run.ctx 里按层数去掉）。
var (
	rootsJobEnv   = []string{"github", "needs", "strategy", "matrix", "vars", "inputs", "secrets"}
	rootsDefaults = append(append(make([]string, 0, 9), rootsJobEnv...), "env")
	rootsStep     = append(append(make([]string, 0, 12), rootsDefaults...), "job", "runner", "steps")
	// rootsCond 是 if 与 uses 能看到的根：步骤级的位置去掉 secrets
	rootsCond = withoutRoot(rootsStep, "secrets")

	// sensitiveEnvRoots：env 这个根下面第一层的键区分大小写（同 GitHub 在 Linux 工位上的行为；其余根、更深的层都不区分）
	sensitiveEnvRoots = []string{"env"}

	// hashFilesWhere 是 hashFiles() 能用的位置（PROTOCOL §3.13「表达式」）：都是 Runner 上求值的步骤级字段
	hashFilesWhere = "hashFiles() 只能用在步骤的 if / env / with / run / name / working-directory / continue-on-error / timeout-minutes 里"
)

// withoutRoot 返回 roots 去掉 root 之后的副本。
func withoutRoot(roots []string, root string) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		if r != root {
			out = append(out, r)
		}
	}
	return out
}

// exprCheck 是「某个位置的表达式」的静态校验：能引用哪些上下文根、能不能用状态函数、能不能用 hashFiles。
type exprCheck struct {
	roots    []string
	statusOK bool // if 里可以用 success() / failure() / cancelled() / always()
	// noHashFiles：这个位置不许用 hashFiles()（作业 env、defaults.run、作业 outputs、uses——同 GitHub 的上下文可用性）
	noHashFiles bool
}

// template 校验一段可以混排 ${{ }} 的文本；cond 校验一个条件（if / continue-on-error / timeout-minutes）。
// 返回写错的说明（空串 = 没问题）。
func (k exprCheck) template(text string) string {
	parts, err := expr.ParseTemplate(text)
	if err != nil {
		return err.Error()
	}
	var nodes []*expr.Node
	for _, p := range parts {
		if p.Node != nil {
			nodes = append(nodes, p.Node)
		}
	}
	return k.nodes(nodes)
}

func (k exprCheck) cond(raw any) string {
	n, err := expr.ParseCondition(raw)
	if err != nil {
		return err.Error()
	}
	return k.nodes([]*expr.Node{n})
}

// nodes 逐个交给引擎校验（语法在解析时已经查过）：先看这个位置不许用的东西（状态函数、hashFiles），再看引用了哪些
// 上下文根（根不在能看到的范围里 = 写错，同 GitHub 的「Unrecognized named-value」）和不认识的函数。
func (k exprCheck) nodes(nodes []*expr.Node) string {
	for _, n := range nodes {
		switch {
		case !k.statusOK && expr.UsesStatusFunction(n):
			return "状态函数只能用在 if 里"
		case k.noHashFiles && expr.Calls(n, "hashFiles"):
			return hashFilesWhere
		}
		if err := expr.Validate(n, k.roots); err != nil {
			return err.Error()
		}
	}
	return ""
}

/* ───────── 运行时 ───────── */

// nowhereHashFiles 是不在 Runner 上求值的位置拿到的 hashFiles「宿主能力」。预检已经把这些位置里的 hashFiles() 判成写错，
// 这里只是再兜一道：真求到了就是求值出错，不悄悄算成空串。
func nowhereHashFiles(position string) expr.HashFilesFunc {
	return func([]string, bool) (string, error) {
		return "", errors.New("hashFiles() 不能用在这个位置：" + position)
	}
}

// hashFilesHost 是 hashFiles 的宿主能力：在任务的工作目录里按模式找文件、算摘要（ciactions_hashfiles.go）。
func (r *actionsRun) hashFilesHost(patterns []string, follow bool) (string, error) {
	// 读文件一律经任务目录的根句柄：这个任务期间一直是同一个句柄，不受任务目录被换成符号链接的影响
	taskRoot, err := r.c.Dir.Root()
	if err != nil {
		return "", taskDirHandleFault(err)
	}
	return hashFilesRoot(r.stepContext(), r.workspaceHost(), taskRoot, patterns, follow)
}

// actionsRun 是一个作业的运行时状态：表达式上下文、env 与 PATH 的累积、steps 上下文、作业状态、作业摘要。
type actionsRun struct {
	c       *Context
	job     *actionsJob
	windows bool

	github   map[string]any            // context.github + Runner 补的键（job / workspace / event_path / action / env / path / token）
	roots    map[string]map[string]any // needs / vars / inputs / strategy
	matrix   map[string]any            // matrix 上下文
	runner   map[string]any            // runner 上下文
	steps    map[string]any            // steps 上下文：id → {outputs, outcome, conclusion}
	secrets  *expr.Object              // secrets 上下文：密钥名 → 明文（取值不分大小写，引擎自己处理；这个作业拿到的仓库密钥，没有就是空表）
	mask     *masker                   // 这个作业的密钥打码：结果文件里的输出尾段、摘要与作业级输出，与作业日志用的是同一个（::add-mask:: 也登记在这里）
	action   string                    // 当前步骤的 GITHUB_ACTION / github.action
	commands *commandFilter            // 正在跑的这个进程的工作流命令处理（runAny 建、runAny 收）；没有进程在跑时为 nil
	matchers matcherSet                // 这个作业登记的问题匹配器（::add-matcher::）：后面的步骤继续生效
	// annotations 是这个作业记下的注解（PROTOCOL §3.13；步骤的命令处理器直接往里追加）；annotationsDropped 是超出上限没记下的条数。
	// stepNumber 是正在跑的顶层步骤的序号：注解记在它名下（复合动作的子步骤也记在调用它的那一步上）
	annotations        []annotation
	annotationsDropped int
	stepNumber         int

	jobEnv                                       map[string]string // 作业 env 求值之后（GITHUB_* / RUNNER_* 的赋值已忽略）
	actionEnv                                    map[string]string // 正在执行的复合动作带来的 env（这一步 uses 的 env + runs.env）；顶层步骤为空
	fetched                                      map[string]string // 这个作业里已经下载过的远端动作：uses 的写法 → 仓库根在任务目录里的相对路径
	fileEnv                                      map[string]string // GITHUB_ENV 累积（从下一步起可见）
	stepEnv                                      map[string]string // 当前步骤求出来的步骤 env（本步的 if / run 可见；求它本身时还看不到）
	paths                                        pathList          // GITHUB_PATH 累积的目录（见 pathList）
	failed                                       bool              // 有步骤硬失败（continue-on-error 之后的结论是 failure）→ job.status = failure
	cancelled                                    bool              // 控制面请求了取消（Context.Cancelled 已关上）：后面步骤的 if 按取消后的规则求
	stepCtx                                      context.Context   // 正在跑的这一步的上下文：从 c.Ctx 派生，取消通道关上时跟着取消；没有取消通道时为 nil（步骤直接用 c.Ctx）
	stepCancel                                   context.CancelFunc
	workspace                                    string // 任务工作目录（任务进程眼里的路径）
	workspaceRel                                 string // 工作目录相对任务目录的路径：检出到了子目录之后就不再是任务目录本身
	depth                                        int    // 正在执行的复合动作的层数（顶层步骤是 0）
	actionRoot                                   string // 正在执行的复合动作所在仓库的根（任务目录下的相对路径）：它里面的 $/ 从这里算；空 = 工作目录
	actionRepo, actionRef                        string // 正在执行的复合动作所在仓库与版本（github.action_repository / action_ref）；空 = 本任务的仓库
	eventPath                                    string // GITHUB_EVENT_PATH；空 = 上下文里没有 event
	defaultShell                                 string
	defaultWorkingDir                            string
	runnerOS, runnerArch, runnerName, runnerTemp string
	summary                                      strings.Builder
	anonRuns                                     int // 没写 id 的脚本步骤个数：GITHUB_ACTION 依次是 __run、__run_2 ……
}

// newActionsRun 做作业开始时要做的求值：作业 env → defaults.run → 事件文件 → RUNNER_TEMP。
// problem 非空 = 求值失败（一步不跑，同预检的形状）；err 非空 = Runner 自身的问题（基础设施错误）。
func newActionsRun(c *Context, job *actionsJob, windows bool) (r *actionsRun, problem string, err error) {
	r = &actionsRun{c: c, job: job, windows: windows, github: map[string]any{}, roots: map[string]map[string]any{},
		matrix: job.matrix, steps: map[string]any{}, jobEnv: map[string]string{}, fileEnv: map[string]string{},
		fetched: map[string]string{}}
	for k, v := range objectOf(job.context["github"]) {
		r.github[k] = v
	}
	for _, root := range []string{"needs", "vars", "inputs", "strategy"} {
		r.roots[root] = objectOf(job.context[root])
	}
	// 仓库密钥（任务层在作业开始前换齐的）：进 secrets 上下文；每个值都登记打码（打码器是 execute 给的，作业日志用的是同一个）。
	// 上下文不分大小写由引擎处理（同 GitHub：secrets.deploy_token 与 secrets.DEPLOY_TOKEN 是同一个密钥）。按名字排序写入，
	// 只差大小写的两个名字里后写入的（字节序大的那个）为准——结果是确定的。
	r.secrets = expr.NewObject()
	for _, name := range sortedKeys(c.Secrets) {
		r.secrets.Set(name, c.Secrets[name])
	}
	// 由作业级 uses 展开出来的作业带密钥别名：被调用的工作流里的密钥名换成调用方传过来的那个
	applySecretAliases(r.secrets, job.secretAliases)
	// github.job 是作业 id（GitHub：job_id of the current job），不是展示名。载荷里的 context.github.job 不算数，
	// 一律以 job.id 为准。由作业级 uses 展开出来的作业是它在被调用的工作流里的作业 id（job.called_job_id）
	r.github["job"] = job.id
	if job.calledID != "" {
		r.github["job"] = job.calledID
	}
	// github.token 是作业令牌（GitHub 任务来源的作业才有，见 Context.GitHubToken）；控制面的任务没有，取到空串
	if c.GitHubToken != "" {
		r.github["token"] = c.GitHubToken
	} else {
		r.github["token"] = nil
	}
	r.github["path"] = map[string]any{}
	r.workspace = c.Dir.Guest
	if r.workspace == "" {
		r.workspace = c.Dir.Host
	}
	r.github["workspace"] = r.workspace

	if ev, ok := r.github["event"]; ok && ev != nil {
		data, err := marshalJSON(ev, "")
		if err != nil {
			return nil, "", Infra("事件文件序列化失败：" + err.Error())
		}
		if err := writeTaskFile(c.Dir, actionsEventFile, data); err != nil {
			// 事件文件写不进任务目录多半是上一次运行留下的东西（作业放的符号链接）：作业的失败，不是基础设施错误
			return nil, "", taskFileFailure(c.Dir, err, fmt.Sprintf("事件文件写不出（%s）", actionsEventFile))
		}
		p, err := c.Dir.TaskPath(actionsEventFile)
		if err != nil {
			return nil, "", Infra(fmt.Sprintf("事件文件路径算不出（%s）：%v", actionsEventFile, err))
		}
		r.eventPath = p
		r.github["event_path"] = p
	}
	// 经任务目录的根句柄建：作业留下的指向任务目录之外的链接不跟
	if err := c.Dir.MkdirAll(actionsTempDir, 0o755); err != nil {
		if f := taskDirHandleFault(err); f != err {
			return nil, "", f
		}
		var pe *isolation.TaskPathError
		if errors.As(err, &pe) {
			// 上一次运行留下的链接指到了任务目录外面：作业的失败
			return nil, "", Fail(fmt.Sprintf("RUNNER_TEMP 建不出（%s）：%s", actionsTempDir, pe.Error()))
		}
		return nil, "", Infra(fmt.Sprintf("RUNNER_TEMP 建不出（%s）：%v", actionsTempDir, err))
	}
	if r.runnerTemp, err = c.Dir.TaskPath(actionsTempDir); err != nil {
		return nil, "", Infra(fmt.Sprintf("RUNNER_TEMP 路径算不出（%s）：%v", actionsTempDir, err))
	}
	r.runnerOS, r.runnerArch, r.runnerName = runnerOS(), runnerArch(), c.RunnerName
	if r.runnerName == "" {
		r.runnerName, _ = os.Hostname()
	}
	r.runner = map[string]any{"name": r.runnerName, "os": r.runnerOS, "arch": r.runnerArch,
		"temp": r.runnerTemp, "environment": "self-hosted"}

	// 作业 env、defaults.run 这两个位置不许用 hashFiles()（同 GitHub；写了的话预检已经判成写错）
	jobEnv := expr.EvalOptions{AllowedRoots: rootsJobEnv, CaseSensitiveRoots: r.sensitiveRoots(),
		HashFiles: nowhereHashFiles("作业的 env")}
	defaults := expr.EvalOptions{AllowedRoots: rootsDefaults, CaseSensitiveRoots: r.sensitiveRoots(),
		HashFiles: nowhereHashFiles("defaults.run")}
	for _, k := range sortedKeys(job.env) {
		if reservedEnv(k, false) != "" {
			continue // GitHub 对 GITHUB_* / RUNNER_* 的赋值是静默忽略的
		}
		v, err := expr.RenderTemplate(job.env[k], r.ctx(rootsJobEnv), jobEnv)
		if err != nil {
			return r, fmt.Sprintf("env.%s 求值失败：%v", k, err), nil
		}
		r.jobEnv[k] = v
	}
	r.refreshEnvContext()

	r.defaultShell = job.defaultShell
	if job.defaultShell != "" {
		v, err := expr.RenderTemplate(job.defaultShell, r.ctx(rootsDefaults), defaults)
		if err != nil {
			return r, "defaults.run.shell 求值失败：" + err.Error(), nil
		}
		r.defaultShell = v
	}
	if shell := strings.TrimSpace(r.defaultShell); shell != "" {
		if strings.EqualFold(shell, "cmd") {
			return r, "defaults.run.shell：执行器不支持 cmd shell", nil
		}
		if _, ok := shellTemplateFor(shell, windows); !ok {
			return r, fmt.Sprintf("defaults.run.shell：自定义 shell 必须包含 {0}（脚本路径的位置）：%s", shell), nil
		}
	}
	r.defaultWorkingDir = job.defaultWorkingDir
	if job.defaultWorkingDir != "" {
		v, err := expr.RenderTemplate(job.defaultWorkingDir, r.ctx(rootsDefaults), defaults)
		if err != nil {
			return r, "defaults.run.working-directory 求值失败：" + err.Error(), nil
		}
		r.defaultWorkingDir = v
		if v != "" && !insideWorkspace(v) {
			return r, fmt.Sprintf("defaults.run.working-directory：必须是工作目录内的相对路径（不越界、不用反斜杠）：%s", v), nil
		}
	}
	return r, "", nil
}

// syncCancel 把取消通道的状态同步到 cancelled：每个步骤开始前、结束后各看一次（取消随时可能到，循环里没有别的时机）。
// 没有取消通道（Context.Cancelled 为 nil）时 select 永远走 default，cancelled 恒假——作业不会被记成取消。
func (r *actionsRun) syncCancel() {
	select {
	case <-r.c.Cancelled:
		r.cancelled = true
	default:
	}
}

// beginStep 给这一步建 stepCtx，并盯住取消通道：通道一关上就取消 stepCtx——后端随即杀掉步骤进程，
// 宿主侧的准备（取源码包、下载动作包）也随之中断。盯着的协程在两个出口上都结束：取消通道关上，或者这一步跑完
// （endStep 取消 stepCtx），所以每一步的那条协程都会退出，不会越积越多。
// 取消只终止它到来时正在跑的那一步：取消之后才开始的步骤（always() 这类收尾步骤）不接取消通道，照常跑到结束。
// 没有取消通道时也不建 stepCtx：步骤直接用 c.Ctx。
func (r *actionsRun) beginStep() {
	if r.c.Cancelled == nil || r.cancelled {
		return
	}
	ctx, cancel := context.WithCancel(r.c.Ctx)
	r.stepCtx, r.stepCancel = ctx, cancel
	go func() {
		select {
		case <-r.c.Cancelled:
			cancel()
		case <-ctx.Done():
		}
	}()
}

// endStep 收掉这一步的 stepCtx：跑完就放掉，不让它挂到下一步上。
func (r *actionsRun) endStep() {
	if r.stepCancel == nil {
		return
	}
	r.stepCancel()
	r.stepCtx, r.stepCancel = nil, nil
}

// stepContext 是这一步里起进程、做宿主侧准备要用的上下文（跑一步的期间才有 stepCtx，其余时候就是 c.Ctx）。
func (r *actionsRun) stepContext() context.Context {
	if r.stepCtx != nil {
		return r.stepCtx
	}
	return r.c.Ctx
}

// stepCanceled：这一步是被取消通道终止的——stepCtx 已经取消，而任务上下文 c.Ctx 还没被取消（它被取消是租约丢失 /
// 工位关停，那叫中止，不记步骤、不写结果文件，不是这里的取消）。
func (r *actionsRun) stepCanceled() bool {
	return r.stepCtx != nil && r.stepCtx.Err() != nil && r.c.Ctx.Err() == nil
}

// status 是状态函数的取值：没有步骤硬失败、也没有被取消就是 success；有步骤硬失败 failure() 为真；
// 控制面请求了取消之后 cancelled() 为真，success() 为假——没写状态函数的 if 不再成立，同 actions/runner。
func (r *actionsRun) status() expr.Status {
	return expr.Status{Success: !r.failed && !r.cancelled, Failure: r.failed, Cancelled: r.cancelled}
}

// ctx 按位置组装上下文：只有该位置能看到的根（能引用哪些根另外由 EvalOptions.AllowedRoots 交给引擎校验）。
func (r *actionsRun) ctx(roots []string) map[string]any {
	m := make(map[string]any, len(roots))
	for _, root := range roots {
		switch root {
		case "github":
			m[root] = r.github
		case "matrix":
			m[root] = r.matrix
		case "job":
			status := "success"
			if r.failed {
				status = "failure"
			}
			if r.cancelled {
				status = "cancelled" // 取消之后 job.status 是 cancelled（与作业结论一致），failure() 照旧只看有没有步骤失败
			}
			m[root] = map[string]any{"status": status}
		case "runner":
			m[root] = r.runner
		case "steps":
			m[root] = r.steps
		case "secrets":
			if r.depth > 0 {
				continue // 复合动作内部看不到 secrets（同 GitHub：出于安全原因，密钥要由调用它的那一步经 with / env 传进来）
			}
			m[root] = r.secrets
		case "env":
			m[root] = r.envView()
		default:
			m[root] = r.roots[root]
		}
	}
	return m
}

// envView 是 env 上下文：作业 env ← GITHUB_ENV 累积 ← 复合动作的 env ← 当前步骤的 env（右边优先）。
func (r *actionsRun) envView() map[string]any {
	m := make(map[string]any, len(r.jobEnv)+len(r.fileEnv)+len(r.stepEnv))
	for k, v := range r.jobEnv {
		m[k] = v
	}
	for k, v := range r.fileEnv {
		m[k] = v
	}
	for k, v := range r.actionEnv {
		m[k] = v
	}
	for k, v := range r.stepEnv {
		m[k] = v
	}
	return m
}

func (r *actionsRun) refreshEnvContext() { r.github["env"] = r.envView() }

// sensitiveRoots：哪些上下文根下面第一层的键区分大小写——只有 env（同 GitHub：Linux / macOS 工位上区分，Windows 工位上
// 不区分，那里的环境变量名本来就不分大小写）。其余根、更深的层都不区分。
func (r *actionsRun) sensitiveRoots() []string {
	if r.windows {
		return nil
	}
	return sensitiveEnvRoots
}

// stepOptions 是在 Runner 上求值的步骤级位置的求值参数：hashFiles 有宿主能力（在任务的工作目录里找文件）。
func (r *actionsRun) stepOptions(roots []string) expr.EvalOptions {
	return expr.EvalOptions{Status: r.status(), AllowedRoots: roots, CaseSensitiveRoots: r.sensitiveRoots(),
		HashFiles: r.hashFilesHost}
}

// evalTemplate 在步骤级的位置上渲染一段文本（步骤能看到的全部上下文；hashFiles 可用）。
func (r *actionsRun) evalTemplate(text string) (string, error) {
	return expr.RenderTemplate(text, r.ctx(rootsStep), r.stepOptions(rootsStep))
}

// evalUses 求 uses 里的表达式：这个位置不能引用 secrets（if 也一样，见 rootsCond），也不许用 hashFiles。
func (r *actionsRun) evalUses(text string) (string, error) {
	opt := expr.EvalOptions{Status: r.status(), AllowedRoots: rootsCond, CaseSensitiveRoots: r.sensitiveRoots(),
		HashFiles: nowhereHashFiles("uses")}
	return expr.RenderTemplate(text, r.ctx(rootsCond), opt)
}

// evalStepEnv 求步骤 env：对着求之前的 env 上下文逐个求（步骤自己的 env 对它本身不可见）。
// 求值失败返回 problem（这一步失败，不受 continue-on-error 影响）。
func (r *actionsRun) evalStepEnv(st *actionsStep) (map[string]string, []string, string) {
	r.stepEnv = nil
	r.github["action"] = r.action
	r.refreshEnvContext()
	out := map[string]string{}
	var notes []string
	for _, k := range sortedKeys(st.env) {
		if why := reservedEnv(k, false); why != "" {
			notes = append(notes, "env."+why)
			continue
		}
		v, err := r.evalTemplate(st.env[k])
		if err != nil {
			return nil, notes, fmt.Sprintf("%s.env.%s 求值失败：%v", st.where, k, err)
		}
		out[k] = v
	}
	r.stepEnv = out
	r.refreshEnvContext()
	return out, notes, ""
}

// evalCondition 求这一步的 if：没写 = success()。求值失败返回 problem（这一步失败，不受 continue-on-error 影响）。
// if 的上下文不含 secrets（与预检一致，同 GitHub：条件里不能直接引用密钥——写了一步都跑不了）。
func (r *actionsRun) evalCondition(st *actionsStep) (bool, string) {
	if st.condition == nil {
		return r.status().Success, ""
	}
	run, err := expr.EvaluateCondition(st.condition, r.ctx(rootsCond), r.stepOptions(rootsCond))
	if err != nil {
		return false, fmt.Sprintf("%s.if 求值失败：%v", st.where, err)
	}
	return run, ""
}

// evalFlag 求一个布尔位（continue-on-error）：没写 = false；bool；字符串 = 表达式，按真值表取真假。
func (r *actionsRun) evalFlag(raw any) (bool, error) {
	switch x := raw.(type) {
	case nil:
		return false, nil
	case bool:
		return x, nil
	}
	n, err := expr.ParseCondition(raw)
	if err != nil {
		return false, err
	}
	v, err := expr.Evaluate(n, r.ctx(rootsStep), r.stepOptions(rootsStep))
	return expr.Truthy(v), err
}

// stepTimeout 是这一步自己的上限：写成了数字就用它；写成了表达式现求（求不出来不设上限，只提醒一句）。
func (r *actionsRun) stepTimeout(st *actionsStep) (time.Duration, string) {
	if st.timeoutRaw == nil {
		return st.timeout, ""
	}
	f, err := r.evalMinutes(st.timeoutRaw)
	if err != nil {
		return 0, "timeout-minutes 没生效（" + err.Error() + "）"
	}
	if !(f > 0) || f*float64(time.Minute) >= float64(math.MaxInt64) {
		return 0, "timeout-minutes 没生效（求值结果不是正数）"
	}
	return time.Duration(f * float64(time.Minute)), ""
}

func (r *actionsRun) evalMinutes(raw any) (float64, error) {
	n, err := expr.ParseCondition(raw)
	if err != nil {
		return 0, err
	}
	v, err := expr.Evaluate(n, r.ctx(rootsStep), r.stepOptions(rootsStep))
	if err != nil {
		return 0, err
	}
	if f, ok := toFloat(v); ok {
		return f, nil
	}
	if s, ok := v.(string); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return f, nil
		}
	}
	return 0, errors.New("求值结果不是数字")
}

// displayName：没写 name 用缺省的；写了就现求（求失败不致命，用原文——同 actions/runner）。
// name 里可以引用密钥：求出来的展示名先打码再交出去——它要进结果文件、进度上报和作业日志（那里不再经打码器）。
func (r *actionsRun) displayName(st *actionsStep) string {
	if st.name == "" {
		if st.uses != "" {
			// 没写 name 的 uses 步骤叫「Run + uses 的写法」；uses 可以是表达式，要到跑这一步时才有定值
			if uses, err := r.evalUses(st.uses); err == nil {
				return clipRunes("Run "+strings.TrimSpace(uses), 300)
			}
		}
		return st.defaultName
	}
	s, err := r.evalTemplate(st.name)
	if err != nil {
		s = st.name // 求不出来的用原文：原文是表达式本身，里面没有密钥的值
	}
	return clipRunes(strings.TrimSpace(string(r.mask.mask([]byte(s)))), 300)
}

// nextActionName：GITHUB_ACTION / github.action——步骤有 id 用 id；没写 id 的脚本步骤依次是 __run、__run_2 ……
func (r *actionsRun) nextActionName(st *actionsStep) string {
	if st.id != "" {
		return st.id
	}
	r.anonRuns++
	if r.anonRuns == 1 {
		return "__run"
	}
	return fmt.Sprintf("__run_%d", r.anonRuns)
}

// recordStep 把一步的结果记进 steps 上下文（只有写了 id 的步骤才进）和作业状态。
func (r *actionsRun) recordStep(st *actionsStep, outputs map[string]string, outcome, conclusion string) {
	if conclusion == "failure" {
		r.failed = true
	}
	if st.id == "" {
		return
	}
	if outputs == nil {
		outputs = map[string]string{}
	}
	// 引擎只认 map[string]any：字符串映射要换一层，否则 steps.<id>.outputs.<k> 取不到
	outs := make(map[string]any, len(outputs))
	for k, v := range outputs {
		outs[k] = v
	}
	r.steps[st.id] = map[string]any{"outputs": outs, "outcome": outcome, "conclusion": conclusion}
}

// evaluateOutputs 在全部步骤之后求作业声明的 outputs；返回求值失败的说明（空 = 全部求出，每个失败的键各一条）。
// 作业的 outputs 这个位置不许用 hashFiles()（同 GitHub；写了的话预检已经判成写错）。
func (r *actionsRun) evaluateOutputs(doc *jobResult) string {
	r.stepEnv = nil
	r.refreshEnvContext()
	opt := expr.EvalOptions{Status: r.status(), AllowedRoots: rootsStep, CaseSensitiveRoots: r.sensitiveRoots(),
		HashFiles: nowhereHashFiles("作业的 outputs")}
	var problems []string
	for _, k := range sortedKeys(r.job.outputs) {
		v, err := expr.RenderTemplate(r.job.outputs[k], r.ctx(rootsStep), opt)
		if err != nil {
			problems = append(problems, fmt.Sprintf("outputs.%s 求值失败：%v", k, err))
			continue
		}
		// 作业级输出要进结果文件、交给控制面：里面出现密钥（仓库密钥，或 ::add-mask:: 登记过的值）就换成 ***（密钥的明文不进任何上传物）。
		// 同 GitHub：打了码的值不能再当输出传给别的作业。步骤级输出（steps.<id>.outputs）不经过这里，留在工位内存里，后面的步骤照常取用。
		doc.Outputs[k] = string(r.mask.mask([]byte(v)))
	}
	return strings.Join(problems, "；")
}

// outputSink 是子进程输出该交去的地方：先经当前这个进程的工作流命令处理，再到作业日志 lg。
func (r *actionsRun) outputSink(lg *jobLog) isolation.OutputSink {
	if r.commands != nil {
		return r.commands.sink()
	}
	return lg.sink()
}

// processEnv 是步骤进程的完整环境：后端基础环境 ← 缺省环境变量 ← 作业 env ← GITHUB_ENV 累积 ← Runner 自己的变量 ←
// 复合动作的 env ← 步骤 env ← 每一步都有的服务环境变量（右优先）；PATH 再把 GITHUB_PATH 累积的目录接在最前面。
// 服务环境变量排在最后：步骤自己写的同名变量盖不过它（同官方客户端）。
func (r *actionsRun) processEnv(stepEnv map[string]string, files stepFiles) []string {
	return prependPath(mergeEnv(r.c.Backend.BaseEnv(), r.defaultEnv(files), envList(r.jobEnv), envList(r.fileEnv),
		[]string{"OHPCD_TASK_ID=" + r.c.Task.TaskID, "OHPCD_TASK_TYPE=" + r.c.Task.Type}, envList(r.actionEnv), envList(stepEnv),
		envList(r.c.StepServiceEnv)), r.paths.front())
}

// defaultEnv 是 GitHub 约定的缺省环境变量（PROTOCOL §3.13「缺省环境变量」）：值来自 github 上下文与 Runner 自身，
// 上下文里没有的键不设。这些变量不进 env 上下文。
func (r *actionsRun) defaultEnv(files stepFiles) []string {
	out := []string{"CI=true", "GITHUB_ACTIONS=true", "GITHUB_ACTION=" + r.action,
		"GITHUB_ENV=" + files.env, "GITHUB_OUTPUT=" + files.output, "GITHUB_PATH=" + files.path,
		"GITHUB_STEP_SUMMARY=" + files.summary}
	if r.eventPath != "" {
		out = append(out, "GITHUB_EVENT_PATH="+r.eventPath)
	}
	for _, pair := range githubEnvVars {
		if v, ok := r.gh(pair[1]); ok {
			out = append(out, pair[0]+"="+v)
		}
	}
	return append(out, "GITHUB_WORKSPACE="+r.workspace, "RUNNER_OS="+r.runnerOS, "RUNNER_ARCH="+r.runnerArch,
		"RUNNER_NAME="+r.runnerName, "RUNNER_ENVIRONMENT=self-hosted", "RUNNER_TEMP="+r.runnerTemp)
}

// githubEnvVars：GITHUB_* 变量 ← 同名的 github.* 上下文（托管方相关的几个接入了才有）。
// 键的取舍同官方客户端 GitHubContext 的环境变量清单里作业级会出现的那些（只取字符串与布尔值）。
var githubEnvVars = [][2]string{
	{"GITHUB_EVENT_NAME", "event_name"}, {"GITHUB_JOB", "job"}, {"GITHUB_REF", "ref"}, {"GITHUB_REF_NAME", "ref_name"},
	{"GITHUB_REF_TYPE", "ref_type"}, {"GITHUB_REF_PROTECTED", "ref_protected"}, {"GITHUB_SHA", "sha"},
	{"GITHUB_REPOSITORY", "repository"}, {"GITHUB_REPOSITORY_ID", "repository_id"},
	{"GITHUB_REPOSITORY_OWNER", "repository_owner"}, {"GITHUB_REPOSITORY_OWNER_ID", "repository_owner_id"},
	{"GITHUB_RUN_ID", "run_id"}, {"GITHUB_RUN_NUMBER", "run_number"}, {"GITHUB_RUN_ATTEMPT", "run_attempt"},
	{"GITHUB_WORKFLOW", "workflow"}, {"GITHUB_WORKFLOW_REF", "workflow_ref"}, {"GITHUB_WORKFLOW_SHA", "workflow_sha"},
	{"GITHUB_ACTOR", "actor"}, {"GITHUB_ACTOR_ID", "actor_id"}, {"GITHUB_TRIGGERING_ACTOR", "triggering_actor"},
	{"GITHUB_HEAD_REF", "head_ref"}, {"GITHUB_BASE_REF", "base_ref"},
	{"GITHUB_API_URL", "api_url"}, {"GITHUB_SERVER_URL", "server_url"}, {"GITHUB_GRAPHQL_URL", "graphql_url"},
	{"GITHUB_ACTION_PATH", "action_path"}, {"GITHUB_ACTION_REF", "action_ref"}, {"GITHUB_ACTION_REPOSITORY", "action_repository"},
	{"GITHUB_RETENTION_DAYS", "retention_days"},
}

// gh 取 github 上下文里的一个标量：没有 / null → 不设；值是 {login: …} 这样的对象时（actor 可能这样给），取 login。
func (r *actionsRun) gh(key string) (string, bool) {
	v, ok := r.github[key]
	if !ok || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return x, true
	case map[string]any:
		login, ok := x["login"].(string)
		return login, ok
	}
	return expr.ToText(v), true
}

// runnerOS / runnerArch 按 runner 上下文的取值写。鸿蒙电脑的构建（ohos 标记）如实报 HarmonyOS：
// 它的内核与工具链是 Linux 的，但工位是鸿蒙工位，不借用 Linux 的名字。
func runnerOS() string {
	if version.HarmonyOSBuild {
		return "HarmonyOS"
	}
	switch runtime.GOOS {
	case "windows":
		return "Windows"
	case "darwin":
		return "macOS"
	}
	return "Linux"
}

func runnerArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "X64"
	case "386":
		return "X86"
	case "arm64":
		return "ARM64"
	case "arm":
		return "ARM"
	}
	return strings.ToUpper(runtime.GOARCH)
}

/* ───────── 文件命令 ───────── */

// stepFiles 是一步的四个文件命令文件（每步新建、空文件）：任务进程眼里的路径 + 相对工作目录的路径。
type stepFiles struct {
	env, output, path, summary             string
	envRel, outputRel, pathRel, summaryRel string
}

// taskDirMovedMsg：任务目录在任务进行中被移走或者换成了符号链接（作业与 Runner 是同一个系统用户，做得到）时的说明。
// 这是作业自己的操作造成的，按作业失败处理：记成基础设施错误的话，控制面会把这个任务反复重排到期限为止。
const taskDirMovedMsg = "任务目录在任务进行中被移走或替换成了符号链接，Runner 不再经它读写"

// taskDirMoved：任务目录还是不是 Runner 建的那个普通目录——不在了、不是目录、成了符号链接，都算被移走。
// 只看路径的最后一段，不管更早的符号链接（工作目录本身可以经符号链接给出）。
//
// 它的状态一时读不到、又不是因为它不在了（比如上一级目录突然不让读）时判断不了，按没有被移走处理，
// 之后的读写出错再按出错的原因归类（见 taskFileFailure）。
//
// 识别不出来的情况：作业把任务目录整个换成另一个真实目录。作业与 Runner 是同一个系统用户，做得到；
// 这里只看它还是不是一个普通目录，不比对目录的身份。
func taskDirMoved(dir *isolation.TaskDir) bool {
	fi, err := os.Lstat(dir.Host)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return !fi.IsDir()
}

const taskDirClosedMsg = "任务目录的根句柄已经关掉（任务在收尾），Runner 不再经它读写"

// taskDirHandleFault：isolation.TaskDir 的读写方法报「任务目录被移走、或者换成了符号链接」「根句柄已经关掉」时，
// 给出对应的作业失败（都不记成基础设施错误：记成基础设施错误的话，控制面会把这个任务反复重排到期限为止）；
// 与这两种无关的错误原样交回，由调用方自己归类。
func taskDirHandleFault(err error) error {
	switch {
	case errors.Is(err, isolation.ErrTaskDirMoved):
		return Fail(taskDirMovedMsg)
	case errors.Is(err, isolation.ErrTaskDirClosed):
		return Fail(taskDirClosedMsg)
	}
	return err
}

// environmentFault：读写任务目录里的文件出了错，是不是运行环境的问题（而不是作业改动任务目录里的内容造成的）。
// 只有磁盘和存储这一类的错误才算：读写失败、空间满、配额满、文件系统只读、网络存储上的文件句柄失效、读写超时、
// 内存不够、打开的文件太多。Windows 上的错误码与这些不同，只认得出路径本身的问题（见 isCwdFault），其余都按运行环境的问题处理。
func environmentFault(err error) bool {
	if runtime.GOOS == "windows" {
		return !isCwdFault(err)
	}
	for _, code := range []error{syscall.EIO, syscall.ENOSPC, syscall.EDQUOT, syscall.EROFS, syscall.ESTALE, syscall.ETIMEDOUT,
		syscall.ENOMEM, syscall.EMFILE, syscall.ENFILE} {
		if errors.Is(err, code) {
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// taskFileFailure：读写任务目录里 Runner 自己建的文件（步骤脚本、文件命令、结果文件）失败之后，决定算谁的。
//
//   - 任务目录已经不是 Runner 建的那个普通目录：按作业失败（见 taskDirMovedMsg）；
//   - 任务目录里的路径经符号链接指向了任务目录之外、或者不是普通文件（isolation.TaskPathError，作业放了链接或者改了
//     Runner 刚建的文件）：按作业失败，说明是哪个路径；
//   - 任务目录还在，出错的是运行环境（见 environmentFault）：基础设施错误，控制面会重排这个任务；
//   - 其余：Runner 与作业是同一个系统用户，这些文件和它们所在的目录是 Runner 刚建的，读不出、写不进多半是作业改动了
//     任务目录里的内容（改了权限、把文件换成了目录、留下成环的符号链接、删了 Runner 的目录）——按作业失败。
//     记成基础设施错误的话，控制面会把这个任务反复重排到期限为止。
//
// what 写明是哪一份文件（如「结果文件写不出（…）」），出错原因接在后面。
func taskFileFailure(dir *isolation.TaskDir, err error, what string) error {
	if taskDirMoved(dir) || errors.Is(err, isolation.ErrTaskDirMoved) {
		return Fail(taskDirMovedMsg)
	}
	if errors.Is(err, isolation.ErrTaskDirClosed) {
		return Fail(what + "：" + taskDirClosedMsg)
	}
	var pe *isolation.TaskPathError
	if errors.As(err, &pe) {
		return Fail(what + "：" + pe.Error())
	}
	if environmentFault(err) {
		return Infra(what + "：" + err.Error())
	}
	return Fail(what + "（任务目录还在；这些文件是 Runner 刚建的，读写出错多半是作业改动了任务目录里的内容）：" + err.Error())
}

func (r *actionsRun) prepareFiles(tag string) (stepFiles, error) {
	if taskDirMoved(r.c.Dir) {
		return stepFiles{}, Fail(taskDirMovedMsg)
	}
	nn := tag
	mk := func(rel string) (string, error) {
		if err := writeTaskFile(r.c.Dir, rel, nil); err != nil {
			return "", taskFileFailure(r.c.Dir, err, fmt.Sprintf("文件命令建不出（%s）", rel))
		}
		p, err := r.c.Dir.TaskPath(rel)
		if err != nil {
			return "", Infra(fmt.Sprintf("文件命令路径算不出（%s）：%v", rel, err))
		}
		return p, nil
	}
	var f stepFiles
	var err error
	for _, slot := range []struct {
		name string
		rel  *string
		p    *string
	}{
		{"set_env", &f.envRel, &f.env}, {"set_output", &f.outputRel, &f.output},
		{"add_path", &f.pathRel, &f.path}, {"step_summary", &f.summaryRel, &f.summary},
	} {
		*slot.rel = path.Join(actionsFilesDir, slot.name+"_"+nn)
		if *slot.p, err = mk(*slot.rel); err != nil {
			return f, err
		}
	}
	return f, nil
}

// applyFiles 在一步结束后处理它的四个文件命令（同 actions/runner 的 FileCommandManager）：
//   - GITHUB_ENV：从下一步起进环境和 env 上下文；格式错 = 这一步失败，整份不生效；
//   - GITHUB_OUTPUT：成为 steps.<id>.outputs；
//   - GITHUB_PATH：从下一步起接到 PATH 最前面；
//   - GITHUB_STEP_SUMMARY：追加到作业摘要。
//
// 文件不在了（作业把它删了）按没有要处理的内容对待，同 actions/runner；任务目录被移走时按作业失败处理（见 taskDirMovedMsg）——
// 每读一份之前都先看一眼：作业可以把任务目录换成指向别处的符号链接，那里可以有同名的文件，不能顺着链接去读。
// 读的时候经任务目录的根句柄：作业把文件换成了指向任务目录之外的链接，或者换成了目录，这一步失败（作业的失败）。
// 四个文件都先看大小（readTaskFileLimited）：文件本身超过 actionsFileLimit 的内容不读——GITHUB_ENV、GITHUB_PATH 是写它的
// 这一步失败；GITHUB_OUTPUT 按合计超限处理；GITHUB_STEP_SUMMARY 是这一份不收录。
func (r *actionsRun) applyFiles(st *actionsStep, f stepFiles) (outputs map[string]string, problem string, notes []string, err error) {
	outputs = map[string]string{}
	// read 读一份文件命令：missing = 文件不在了、按没有内容对待；toobig = 文件超过 actionsFileLimit，内容不读
	read := func(rel, what string) (data []byte, missing, toobig bool, err error) {
		if taskDirMoved(r.c.Dir) {
			return nil, false, false, Fail(taskDirMovedMsg)
		}
		data, err = readTaskFileLimited(r.c.Dir, rel, actionsFileLimit)
		if err == nil {
			return data, false, false, nil
		}
		if errors.Is(err, errTaskFileTooBig) {
			return nil, false, true, nil
		}
		if errors.Is(err, fs.ErrNotExist) && !taskDirMoved(r.c.Dir) {
			return nil, true, false, nil
		}
		return nil, false, false, taskFileFailure(r.c.Dir, err, what+" 读不出")
	}
	data, missing, toobig, err := read(f.envRel, "GITHUB_ENV")
	if err != nil {
		return outputs, "", notes, err
	}
	if missing {
		notes = append(notes, "GITHUB_ENV 的文件不在了：按没有要处理的内容对待")
	}
	if toobig {
		problem = fmt.Sprintf("GITHUB_ENV 超过 %d KiB（文件命令的上限）：这一份不生效", actionsFileLimit/1024)
		data = nil
	}
	if pairs, perr := envFilePairs(data, r.windows); perr != "" {
		problem = firstProblem(problem, "GITHUB_ENV "+perr)
	} else {
		for _, k := range sortedKeys(pairs) {
			if why := reservedEnv(k, true); why != "" {
				notes = append(notes, "GITHUB_ENV 里的 "+why)
				continue
			}
			r.fileEnv[k] = pairs[k]
		}
	}
	if data, missing, toobig, err = read(f.outputRel, "GITHUB_OUTPUT"); err != nil {
		return outputs, "", notes, err
	}
	if missing {
		notes = append(notes, "GITHUB_OUTPUT 的文件不在了：按没有要处理的内容对待")
	}
	if toobig {
		// 文件本身已经超过合计的上限：按合计超限处理
		problem = firstProblem(problem, fmt.Sprintf("GITHUB_OUTPUT 合计超过 %d KiB", actionsFileLimit/1024))
		data = nil
	}
	if pairs, perr := envFilePairs(data, r.windows); perr != "" {
		problem = firstProblem(problem, "GITHUB_OUTPUT "+perr)
	} else {
		total := 0
		for k, v := range pairs {
			total += len(k) + len(v)
		}
		if total > actionsFileLimit {
			problem = firstProblem(problem, fmt.Sprintf("GITHUB_OUTPUT 合计超过 %d KiB", actionsFileLimit/1024))
		} else {
			outputs = pairs
		}
	}
	if data, missing, toobig, err = read(f.pathRel, "GITHUB_PATH"); err != nil {
		return outputs, "", notes, err
	}
	if missing {
		notes = append(notes, "GITHUB_PATH 的文件不在了：按没有要处理的内容对待")
	}
	if toobig {
		problem = firstProblem(problem, fmt.Sprintf("GITHUB_PATH 超过 %d KiB（文件命令的上限）：这一份不生效", actionsFileLimit/1024))
		data = nil
	}
	// 整份先试后收：收下之后这个作业累计的目录会超过 actionsPathMaxEntries 时，这一份一条也不收，这一步失败
	trial := r.paths.clone()
	for _, line := range fileLines(string(data), r.windows) {
		if line == "" {
			continue
		}
		if !trial.add(line, r.windows) {
			problem = firstProblem(problem, fmt.Sprintf("GITHUB_PATH 超过 %d 条目录（整个作业累计，文件命令的上限）：这一份不生效", actionsPathMaxEntries))
			trial = r.paths
			break
		}
	}
	r.paths = trial
	if data, missing, toobig, err = read(f.summaryRel, "GITHUB_STEP_SUMMARY"); err != nil {
		return outputs, "", notes, err
	}
	if missing {
		notes = append(notes, "GITHUB_STEP_SUMMARY 的文件不在了：按没有要处理的内容对待")
	}
	if toobig {
		notes = append(notes, fmt.Sprintf("GITHUB_STEP_SUMMARY 超过 %d KiB：这一份没有收录", actionsFileLimit/1024))
		data = nil
	}
	switch {
	case len(data) == 0:
	case len(data) > actionsFileLimit:
		notes = append(notes, fmt.Sprintf("GITHUB_STEP_SUMMARY 超过 %d KiB：这一份没有收录", actionsFileLimit/1024))
	case r.summary.Len()+len(data) > actionsSummaryLimit:
		notes = append(notes, fmt.Sprintf("作业摘要超过 %d KiB：这一份没有收录", actionsSummaryLimit/1024))
	default:
		r.summary.Write(r.mask.mask(data))
		if data[len(data)-1] != '\n' {
			r.summary.WriteByte('\n')
		}
	}
	r.stepEnv = nil
	r.refreshEnvContext()
	return outputs, problem, notes, nil
}

func firstProblem(current, next string) string {
	if current == "" {
		return next
	}
	return current + "；" + next
}

// fileLines 照 actions/runner 的 ReadLine 切行：按 \n 切，末尾没有换行的最后一行也算一行，空行保留；
// Windows 上 \r\n 是一个换行（别的平台上的 \r 属于行内容）。
func fileLines(text string, windows bool) []string {
	if windows {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	lines := strings.Split(text, "\n")
	if n := len(lines); lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// envFilePairs 解析 GITHUB_ENV / GITHUB_OUTPUT（同 actions/runner 的 EnvFileKeyValuePairs）：
// 空行跳过；每行 `名字=值`，或 `名字<<分隔符` 起多行、到一行恰好是分隔符为止（值 = 中间各行以 \n 相连，末尾不带换行）；
// 名字为空、分隔符为空、分隔符找不到、既没有 = 也没有 << 的行都是格式错，返回带行号的说明。
// 同名后写的盖先写的。
func envFilePairs(data []byte, windows bool) (map[string]string, string) {
	pairs := map[string]string{}
	lines := fileLines(string(data), windows)
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if line == "" {
			continue
		}
		if strings.ContainsRune(line, 0) {
			return nil, fmt.Sprintf("第 %d 行含 NUL 字符", i+1)
		}
		eq, heredoc := strings.Index(line, "="), strings.Index(line, "<<")
		switch {
		case eq >= 0 && (heredoc < 0 || eq < heredoc):
			if eq == 0 {
				return nil, fmt.Sprintf("第 %d 行格式不对（名字为空）", i+1)
			}
			pairs[line[:eq]] = line[eq+1:]
		case heredoc >= 0:
			key, delim := line[:heredoc], line[heredoc+2:]
			if key == "" || delim == "" {
				return nil, fmt.Sprintf("第 %d 行格式不对（要 名字<<分隔符）", i+1)
			}
			var vals []string
			j := i + 1
			for ; j < len(lines) && lines[j] != delim; j++ {
				if strings.ContainsRune(lines[j], 0) {
					return nil, fmt.Sprintf("第 %d 行含 NUL 字符", j+1)
				}
				vals = append(vals, lines[j])
			}
			if j >= len(lines) {
				return nil, fmt.Sprintf("第 %d 行的多行值找不到分隔符 %s", i+1, delim)
			}
			pairs[key] = strings.Join(vals, "\n")
			i = j
		default:
			return nil, fmt.Sprintf("第 %d 行格式不对（要 名字=值 或 名字<<分隔符）", i+1)
		}
	}
	return pairs, ""
}
