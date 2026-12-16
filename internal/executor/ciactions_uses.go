// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// ci.actions 的 uses 步骤（PROTOCOL §3.13「uses 步骤」）：写法的解析与预检、内置的 actions/checkout。
// 本地 / 远端动作（action.yml、复合动作、JS 动作）在 ciactions_action.go。下载都在 Runner 宿主侧做——沙箱里没有网络，
// 取回来的东西经任务目录交给沙箱；解包一律走 ciactions_archive.go 的安全解包。
package executor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── 写法 ───────── */

// usesKind 是 uses 的几类写法（GitHub 文档「Workflow syntax」的 jobs.<job_id>.steps[*].uses）。
type usesKind uint8

const (
	usesInvalid  usesKind = iota
	usesCheckout          // actions/checkout@<ref>：内置
	usesLocal             // ./<路径>：任务工作目录（github.workspace）里的本地动作，同 actions/runner 的 SelfAlias
	usesSelf              // $/<路径>：所在仓库里的动作，同 actions/runner 的 SelfRepositoryAlias（ActionManager.cs 的 ResolveSelfRepositoryReferences）
	usesRemote            // <owner>/<repo>[/路径]@<ref>
	usesDocker            // docker://<镜像>：不支持
)

// usesRef 是解析之后的 uses。
type usesRef struct {
	kind usesKind
	raw  string
	path string // 本地 / $/ 动作的目录：相对各自的根（./ 是工作目录，$/ 是所在仓库的根），不带开头的 ./ 或 $/
	// 远端动作的各段；ref 是写的原样（提交号、分支或标签）
	owner, repo, sub, ref string
}

// 各段允许的字符收得很紧：它们要拼进下载地址和任务目录里的路径，不能出现 / . .. ? # % @ 这类会改变含义的东西。
// owner 按 GitHub 用户名 / 组织名的规则（字母数字与连字符，不以连字符开头或结尾，至多 39 个字符）。
var (
	usesOwnerRe   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	usesRepoRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	usesSegRe     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)
	usesRefNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	commitSHARe   = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
)

// parseUses 解析 uses 的写法；problem 非空 = 写错了（这一步的失败）。
func parseUses(raw string) (usesRef, string) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return usesRef{}, "uses 是空的"
	}
	if strings.ContainsAny(u, "\x00\r\n") {
		return usesRef{}, "uses 里有换行或 NUL"
	}
	ref := usesRef{kind: usesInvalid, raw: u}
	switch {
	case strings.HasPrefix(u, "docker://"):
		ref.kind = usesDocker
		return ref, ""
	case strings.HasPrefix(u, `.\`):
		return ref, "本地动作要写成 ./<路径>（路径用 / 分隔）：" + u
	case strings.HasPrefix(u, "./"):
		ref.kind = usesLocal
	case strings.HasPrefix(u, "$/"):
		ref.kind = usesSelf
	}
	if ref.kind == usesLocal || ref.kind == usesSelf {
		p := strings.TrimPrefix(strings.TrimPrefix(u, "./"), "$/")
		for _, seg := range strings.Split(p, "/") {
			if !usesSegRe.MatchString(seg) || seg == "." || seg == ".." { // . 与 .. 也不能用：路径不能在仓库根里来回走
				ref.kind = usesInvalid
				return ref, "动作路径要指向仓库里的一个目录，各段只能用字母、数字、. _ -，不能用 . 或 ..：" + u
			}
		}
		ref.path = path.Clean(p)
		return ref, ""
	}
	// 远端动作：<owner>/<repo>[/路径]@<ref>
	at := strings.LastIndexByte(u, '@')
	if at < 0 {
		return ref, "远端动作要写成 owner/repo[/路径]@ref（@ 后面是版本）：" + u
	}
	name, version := u[:at], u[at+1:]
	if version == "" {
		return ref, "uses 的 @ 后面要写版本（分支 / 标签 / 提交号）：" + u
	}
	segs := strings.Split(name, "/")
	// 仓名也不能是 . 或 ..：它要拼进下载地址和任务目录里的路径
	if len(segs) < 2 || !usesOwnerRe.MatchString(segs[0]) || segs[1] == "." || segs[1] == ".." || !usesRepoRe.MatchString(segs[1]) {
		return ref, "远端动作要写成 owner/repo[/路径]@ref：" + u
	}
	for _, seg := range segs[2:] {
		if !usesSegRe.MatchString(seg) || seg == "." || seg == ".." {
			return ref, "远端动作的路径里只能用字母、数字、. _ -，不能用 . 或 ..：" + u
		}
	}
	if !usesRefNameRe.MatchString(version) || strings.Contains(version, "..") || strings.Contains(version, "//") {
		return ref, "uses 的版本里有不能用的字符：" + u
	}
	if commitSHARe.MatchString(version) {
		version = strings.ToLower(version) // 提交号不分大小写：归一之后同一个动作只下载一次
	}
	ref.kind, ref.owner, ref.repo, ref.sub, ref.ref = usesRemote, segs[0], segs[1], strings.Join(segs[2:], "/"), version
	// actions/checkout 由 Runner 自己执行（owner / repo 不分大小写，同 GitHub）
	if len(segs) == 2 && strings.EqualFold(segs[0], "actions") && strings.EqualFold(segs[1], "checkout") {
		ref.kind = usesCheckout
	}
	return ref, ""
}

// usesPreflight 是预检里对 uses 步骤的静态检查。返回的 unsupported 并入结果文件的 "unsupported: " 段，invalid 是写错的。
// uses 或 with 的值里带表达式时预检只校验表达式；求出来之后才知道的问题（跨仓库检出、fetch-depth 不是 1……）
// 由用到它的那一步如实报告，不在这里让整个作业失败。jobToken 见 checkoutProblem。
func usesPreflight(s *actionsStep, at, jobToken string) (unsupported, invalid []string) {
	if strings.Contains(s.uses, actionsExpr) {
		return nil, nil
	}
	ref, problem := parseUses(s.uses)
	switch {
	case problem != "":
		invalid = append(invalid, fmt.Sprintf("%s.uses：%s", at, problem))
	case ref.kind == usesDocker:
		unsupported = append(unsupported, dockerUnsupported(at, s.uses))
	case ref.kind == usesCheckout:
		if p, isUnsupported := checkoutProblem(s.with, at, true, jobToken); p != "" {
			if isUnsupported {
				unsupported = append(unsupported, p)
			} else {
				invalid = append(invalid, p)
			}
		}
	}
	return unsupported, invalid
}

func dockerUnsupported(at, uses string) string {
	return fmt.Sprintf("%s.uses（Docker 动作 %s 需要 Docker，这台工位不支持）", at, uses)
}

/* ───────── 内置 actions/checkout 的输入 ───────── */

// checkoutInputs 是 actions/checkout 的全部输入名（取自它的 action.yml）：不在这个表里的键是写错了。
// 各个输入怎么处理见 checkoutProblem。「只能取本任务的仓库」是工位的能力边界：源码由控制面经任务级接口给出
// （PROTOCOL §3.15），工位不持有令牌、也没有 git——所以凡是要求别的东西的输入，给了就按本阶段不执行报告。
var checkoutInputs = map[string]bool{
	"repository": true, "ref": true, "path": true, "clean": true, "show-progress": true, "ssh-strict": true,
	"fetch-depth": true, "fetch-tags": true, "filter": true, "sparse-checkout": true, "sparse-checkout-cone-mode": true,
	"lfs": true, "submodules": true, "ssh-key": true, "ssh-known-hosts": true, "ssh-user": true, "token": true,
	"persist-credentials": true, "set-safe-directory": true, "github-server-url": true, "allow-unsafe-pr-checkout": true,
}

// checkoutProblem 检查 uses: actions/checkout 的输入。at 是 steps[N] 这样的位置；static = 预检（值里带表达式的输入这时判不了）。
// jobToken 是这个作业的作业令牌（Context.GitHubToken），空 = 没有。返回问题与它是不是「不支持」（写错的键、不认识的键不是）。
// 不支持的那些在预检里进结果文件的 unsupported 段，在运行时由这一步如实报告（unsupported: steps[N].with.<键>）。
func checkoutProblem(with map[string]string, at string, static bool, jobToken string) (string, bool) {
	keys := make([]string, 0, len(with))
	for k := range with {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, known := checkoutInputs[k]; !known {
			return fmt.Sprintf("%s.with.%s：actions/checkout 没有这个输入", at, k), false
		}
		v := strings.TrimSpace(with[k])
		if v == "" || (static && strings.Contains(v, actionsExpr)) {
			continue // 空值等于没写；带表达式的值求出来之后再判
		}
		atKey := fmt.Sprintf("%s.with.%s", at, k)
		lower := strings.ToLower(v)
		switch k {
		// 原样接受：repository / ref / path / clean 由 runCheckout 处理；show-progress / ssh-strict 只管日志与 SSH 主机密钥，
		// 这里的源码包不走网络取，写什么值都没有区别（它们的默认值本来也是不产生效果的值）
		case "repository", "ref", "path", "clean", "show-progress", "ssh-strict":
		case "fetch-depth":
			if v != "1" {
				return atKey + "（源码是控制面给的快照，没有提交历史：fetch-depth 只接受 1 或不写）", true
			}
		case "fetch-tags", "lfs", "submodules", "allow-unsafe-pr-checkout":
			// 写成 false 与默认值一样，等于没要求
			if lower != "false" {
				return fmt.Sprintf("%s（源码包里没有%s，这个输入不生效）", atKey, checkoutMissing[k]), true
			}
		case "sparse-checkout-cone-mode":
			if lower != "true" {
				return atKey + "（不做稀疏检出，这个输入不生效）", true
			}
		case "ssh-user":
			if v != "git" {
				return atKey + "（源码由控制面取，不走 SSH，这个输入不生效）", true
			}
		case "persist-credentials":
			if lower == "true" {
				return atKey + "（源码包不带 .git，没有凭据可保存）", true
			}
		case "token":
			if jobToken == "" {
				return atKey + "（" + checkoutWhy[k] + "）", true
			}
			// 有作业令牌的作业（GitHub 任务来源）——源码包只按本作业的令牌取，换成别的令牌取不到
			if v != jobToken {
				return atKey + "（源码包只按本作业的令牌取，不支持换用别的令牌）", true
			}
		case "github-server-url":
			if jobToken != "" && v == githubServerURL {
				continue // 这个作业就在这个站点上，写的就是缺省值
			}
			return atKey + "（" + checkoutWhy[k] + "）", true
		case "filter", "sparse-checkout", "ssh-key", "ssh-known-hosts", "set-safe-directory":
			return atKey + "（" + checkoutWhy[k] + "）", true
		}
	}
	return "", false
}

// githubServerURL 是 GitHub 的站点地址（github.server_url 的取值）。
const githubServerURL = "https://github.com"

// 不生效的输入在报错里的解释
var (
	checkoutMissing = map[string]string{
		"fetch-tags": "标签", "lfs": "LFS 对象", "submodules": "子模块",
		"allow-unsafe-pr-checkout": "第三方仓库的代码（只能检出本任务的仓库）",
	}
	checkoutWhy = map[string]string{
		"filter":             "源码是控制面给的完整快照，不能按过滤器取一部分",
		"sparse-checkout":    "源码是控制面给的完整快照，不做稀疏检出",
		"ssh-key":            "源码由控制面取，不走 SSH",
		"ssh-known-hosts":    "源码由控制面取，不走 SSH",
		"token":              "源码由控制面取，工位不持有访问令牌",
		"set-safe-directory": "源码包不带 .git，这个输入不生效",
		"github-server-url":  "从哪个站点取源码由控制面决定（payload.job.source）",
	}
)

/* ───────── 步骤分发 ───────── */

// stepRun 是一步跑完后的东西：res 为 nil = 没起进程（startError 说明原因）；failReason 是动作自己判定的失败
// （进程可能起过）；outputs 是动作交回的输出（内置 checkout 的 ref / commit、复合动作 outputs 里求出来的），
// 与这一步用 GITHUB_OUTPUT 写的合并之后才是 steps.<id>.outputs；notes 是不影响结论的提醒。
type stepRun struct {
	res        *isolation.RunResult
	exitKnown  bool // res.Code 是不是一个真正起过的进程的退出码（内置 checkout、没起进程就失败的动作不是）
	startError string
	failReason string
	outputs    map[string]string
	notes      []string
	// commandError：这一步的输出里有处理不了的工作流命令（同 actions/runner 的 CommandResult = Failed）：退出码是 0 这一步也失败
	commandError string
	// commandOutputs：::set-output:: 写的输出（同名的以 GITHUB_OUTPUT 写的为准）
	commandOutputs map[string]string
}

// runAny 跑一步：脚本步骤走 runStep，uses 步骤走 runUses。
// 这一步里起的进程，输出都先经过一个工作流命令处理器（::set-output:: 写的输出并进 outputs，::add-mask:: 登记的值进这个作业的打码器）。
func (e *CIActions) runAny(c *Context, r *actionsRun, st *actionsStep, stepEnv map[string]string, files stepFiles, limit time.Duration, lg *jobLog, shellResolved func(string)) (stepRun, error) {
	commands := newCommandFilter(r, lg, stepEnv, files)
	outer := r.commands // 复合动作的子步骤：外层那一步的处理器先放一边，这一步跑完换回去
	r.commands = commands
	var out stepRun
	var err error
	if st.uses == "" {
		var res *isolation.RunResult
		var startError string
		res, startError, err = e.runStep(c, r, st, stepEnv, files, limit, lg, shellResolved)
		out = stepRun{res: res, exitKnown: res != nil, startError: startError}
	} else {
		out, err = e.runUses(c, r, st, stepEnv, files, limit, lg, shellResolved)
	}
	commands.finish()
	r.commands = outer
	// Runner 自己的提醒（这一步没装上系统调用过滤、以 126 结束）：写在这一步名下，后面的步骤还没开始占位
	stepNotices(c, r, st, &out, lg)
	// ::set-output:: 写的输出单独放：同名的以这一步后处理的文件命令（GITHUB_OUTPUT）为准，同 actions/runner
	out.commandOutputs = commands.outputs
	out.commandError = commands.problem
	return out, err
}

// runUses 跑一个 uses 步骤：先求 uses 与 with（步骤上下文，env 里已经有这一步的 env），再按写法分发。
func (e *CIActions) runUses(c *Context, r *actionsRun, st *actionsStep, stepEnv map[string]string, files stepFiles, limit time.Duration, lg *jobLog, started func(string)) (stepRun, error) {
	started("") // 这一步从确定要跑开始在作业日志里占位；它的输出（包括 Runner 自己写的说明）都记在它名下
	out := stepRun{outputs: map[string]string{}}
	uses, err := r.evalUses(st.uses)
	if err != nil {
		out.startError = st.where + ".uses 求值失败：" + err.Error()
		return out, nil
	}
	inputs := map[string]string{}
	for _, k := range sortedKeys(st.with) {
		v, err := r.evalTemplate(st.with[k])
		if err != nil {
			out.startError = fmt.Sprintf("%s.with.%s 求值失败：%v", st.where, k, err)
			return out, nil
		}
		inputs[k] = v
	}
	ref, problem := parseUses(uses)
	switch {
	case problem != "":
		out.startError = st.where + ".uses：" + problem
		return out, nil
	case ref.kind == usesDocker:
		out.startError = "unsupported: " + dockerUnsupported(st.where, uses)
		return out, nil
	case ref.kind == usesCheckout:
		return r.runCheckout(c, st, ref, inputs, stepEnv, limit, lg, out)
	}
	return e.runAction(c, r, st, ref, inputs, stepEnv, files, limit, lg, out, r.depth)
}

// 内置 actions/checkout 的几个自定上限：取包 + 解包合计不超过 step 的时间上限与解包器自己的用时上限中较小的那个；
// 解包的大小 / 条目数上限见 sourceArchiveLimits。
func (r *actionsRun) runCheckout(c *Context, st *actionsStep, ref usesRef, inputs, stepEnv map[string]string, limit time.Duration, lg *jobLog, out stepRun) (stepRun, error) {
	started := time.Now()
	if p, isUnsupported := checkoutProblem(inputs, st.where, false, r.job.jobToken); p != "" {
		out.startError = p
		if isUnsupported {
			out.startError = "unsupported: " + p
		}
		return out, nil
	}
	// 日志的开头同 actions/runner 给动作打的那一段（Handler.cs 的 PrintActionDetails）：折叠组是「Run + uses 的写法」，
	// 下面列用户给的输入（空值不列）与这一步的 env（值一律遮掉）
	printActionHeader(lg, ref.raw, inputs, stepEnv)
	src := r.job.source
	if src == nil || !src.available {
		out.startError = "控制面没有提供源码（payload.job.source 没有给出 available: true）：内置 actions/checkout 取不到仓库"
		return out, nil
	}
	if c.Source == nil {
		out.startError = "这台工位没有接通取源码的通道：内置 actions/checkout 取不到仓库（Runner 没有注入 Source）"
		return out, nil
	}

	repository := strings.TrimSpace(inputs["repository"])
	if repository == "" {
		repository = src.repository
	}
	if src.repository != "" && repository != "" && !strings.EqualFold(repository, src.repository) {
		out.startError = fmt.Sprintf("unsupported: %s.with.repository（只能检出触发本任务的仓库 %s；别的仓库工位访问不到）",
			st.where, src.repository)
		return out, nil
	}
	checkoutRef := strings.TrimSpace(inputs["ref"])
	if checkoutRef == "" {
		checkoutRef = src.ref
	}
	target := strings.TrimSpace(inputs["path"])
	if p := checkoutPathProblem(target); p != "" {
		out.startError = fmt.Sprintf("%s.with.path：%s", st.where, p)
		return out, nil
	}

	sayf(lg, "Syncing repository: %s", repository)
	if target == "" {
		say(lg, "  PATH: ./")
	} else {
		sayf(lg, "  PATH: %s", target)
	}
	if checkoutRef != "" {
		sayf(lg, "  REF: %s", checkoutRef)
	}
	if src.sha != "" {
		sayf(lg, "  REF SHA: %s", src.sha)
	}
	say(lg, "Checking out the ref")

	_, guest, p := checkoutDir(c, r.workspace, target, inputs["clean"] == "" || !isOff(inputs["clean"]))
	if p != "" {
		out.startError = fmt.Sprintf("%s.with.path：%s", st.where, p)
		return out, nil
	}
	budget := limit
	if budget <= 0 || budget > sourceArchiveLimits.time {
		budget = sourceArchiveLimits.time
	}
	// 取包与解包跑在这一步的 stepCtx 里：控制面请求取消时随之中断
	ctx, cancel := context.WithTimeout(r.stepContext(), budget)
	defer cancel()
	body, _, err := c.Source.Open(ctx, c.Task.TaskID, SourceSpec{Repository: repository, Ref: checkoutRef, Sha: src.sha})
	if err != nil {
		if f, ok := AsFailure(err); ok {
			if f.IsInfra {
				return out, err // 控制面不可达 / 出错：基础设施问题，任务走 /fail
			}
			out.failReason = f.Msg // 控制面拒绝：这一步失败
			return out, nil
		}
		return out, err // 取消：租约丢失、工位关停，或者到了这一步的时间上限
	}
	defer body.Close()
	var problem string
	spec := archiveSpec{limits: sourceArchiveLimits, protect: []string{actionsRunnerDir}, log: func(line string) { say(lg, line) }}
	if nested, ok := c.Source.(SourceArchiveNested); ok && nested.NestedArchive() {
		// 取源码的通道说明了压缩包外面带一层包装目录（GitHub 的仓库压缩包）：剥掉它，同官方客户端的做法。
		spec.stripTop = true
	}
	_, problem, err = extractTarGzIn(ctx, body, c.Dir, target, spec)
	if err != nil {
		if c.Ctx.Err() != nil {
			return out, c.Ctx.Err() // 租约丢失 / 工位关停：中止原样往上抛
		}
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && c.Ctx.Err() == nil {
			if limit <= sourceArchiveLimits.time {
				// 到了这一步 / 作业的时间上限：与脚本步骤被杀同义
				out.res = &isolation.RunResult{TimedOut: true, Duration: time.Since(started)}
			} else {
				// 这一步的上限比解包器自己的用时上限长：到的是后者，算这一步失败并说明
				out.res = &isolation.RunResult{Duration: time.Since(started)}
				out.failReason = "取源码包加解包用完了 " + describeDuration(budget) + " 的上限"
			}
			return out, nil
		}
		if f, ok := AsFailure(err); ok && !f.IsInfra {
			out.failReason = "源码包没有解出来：" + f.Msg
			return out, nil
		}
		return out, err
	}
	if problem != "" {
		out.failReason = "控制面给的源码包有问题：" + problem
		return out, nil
	}
	if target != "" {
		// 检出到了子目录：之后的步骤看到的工作目录是它（GITHUB_WORKSPACE / github.workspace），本地动作的 ./ 也从这里算
		r.workspace, r.workspaceRel, r.github["workspace"] = guest, path.Clean(target), guest
	}
	out.outputs = map[string]string{"ref": checkoutRef, "commit": src.sha, "sha": src.sha}
	out.res = &isolation.RunResult{Duration: time.Since(started)}
	sayf(lg, "Working directory is now '%s'", guest)
	return out, nil
}

// checkoutPathProblem：with.path 必须是任务目录内的相对路径，不能落在 Runner 自己的目录里。空 = 检出到任务目录本身。
func checkoutPathProblem(p string) string {
	if p == "" {
		return ""
	}
	if !insideWorkspace(p) {
		return fmt.Sprintf("必须是任务目录内的相对路径（不越界、不用反斜杠）：%s", p)
	}
	if clean := path.Clean(p); clean == "." {
		return ""
	}
	if runnerOwns(path.Clean(p)) {
		return fmt.Sprintf("不能检出到 Runner 的目录里：%s", p)
	}
	return ""
}

// runnerOwns：这个（已归一化的）相对路径是不是 Runner 自己的目录 .ohpcd-ci 或它里面的东西。不分大小写：
// 任务目录在大小写不敏感的文件系统上时，.OHPCD-CI 与它是同一个目录。
func runnerOwns(clean string) bool {
	lower := strings.ToLower(clean)
	return lower == actionsRunnerDir || strings.HasPrefix(lower, actionsRunnerDir+"/")
}

// keptInTaskDir：清空任务目录本身时留下的顶层目录名（小写）——Runner 自己的 .ohpcd-ci，以及作业进程的主目录与
// 临时目录（isolation.TaskOwnNames）。只在任务目录本身有这些目录。
func keptInTaskDir() map[string]bool {
	kept := map[string]bool{actionsRunnerDir: true}
	for _, name := range isolation.TaskOwnNames() {
		kept[name] = true
	}
	return kept
}

// checkoutDir 是源码包的落点：path 没写就是任务目录。clean（默认 true）时先把落点里原有的东西清掉——
// 同 actions/checkout 的 git clean -ffdx；Runner 自己的目录不清，解包时也不许盖掉它。
func checkoutDir(c *Context, workspace, target string, clean bool) (host, guest, problem string) {
	host, guest = c.Dir.Host, workspace
	if target != "" {
		var err error
		if host, err = taskSubdir(c.Dir, target); err != nil {
			return "", "", faultText(err, "目录建不出")
		}
		if guest, err = c.Dir.TaskPath(target); err != nil {
			return "", "", "路径算不出：" + err.Error()
		}
	}
	if !clean {
		return host, guest, ""
	}
	// 清空任务目录本身时，Runner 自己的目录和作业进程的主目录、临时目录不动（见 cleanDir）
	if p := cleanDir(c.Dir, target); p != "" {
		return "", "", p
	}
	return host, guest, ""
}

// cleanDir 清空任务目录里的目录 rel（空 = 任务目录本身）。列目录、删东西都经任务目录的根句柄：作业之前建的符号链接
// 只删链接本身；rel 的路径被换成指向任务目录之外的链接时 os.Root 自己就不跟过去，按出错交回。
// 任务目录本身清空时，Runner 自己的目录（.ohpcd-ci）和作业进程的主目录、临时目录（.home、tmp）不动：
// 作业的 HOME 与 TMPDIR 指向后两个，删掉之后要用临时文件的程序（编译器等）在检出之后就建不出临时文件。
// 返回的说明非空 = 没清成（「目录读不了：…」或「目录里原有的东西清不掉：…」）。
func cleanDir(dir *isolation.TaskDir, rel string) string {
	root, err := dir.Root()
	if err != nil {
		return "目录读不了：" + taskDirHandleFault(err).Error()
	}
	// io/fs 的名字一律用 / 分隔（Windows 上也是）：base 是相对任务目录的路径，"." = 任务目录本身
	base := path.Clean(rel)
	entries, err := fs.ReadDir(root.FS(), base)
	if err != nil {
		return "目录读不了：" + isolation.PathFault(base, err).Error()
	}
	kept := keptInTaskDir()
	for _, ent := range entries {
		if base == "." && kept[strings.ToLower(ent.Name())] {
			continue
		}
		if err := root.RemoveAll(filepath.FromSlash(path.Join(base, ent.Name()))); err != nil {
			return "目录里原有的东西清不掉：" + isolation.PathFault(path.Join(base, ent.Name()), err).Error()
		}
	}
	return ""
}

// faultText 把执行器错误变成一句说明（作业的错 / 基础设施的错都如实说）。
func faultText(err error, what string) string {
	var f *Failure
	if errors.As(err, &f) {
		return f.Msg
	}
	return what + "：" + err.Error()
}

// isOff：布尔输入的假值（空 / false / 0）。
func isOff(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0":
		return true
	}
	return false
}

// say 往作业日志里写一行 Runner 自己的说明（记在当前步骤名下，同 actions/runner 的 Output()）；没有日志就不写。
func say(lg *jobLog, line string) {
	if lg == nil {
		return
	}
	lg.WriteOutput(isolation.StreamOut, []byte(line+"\n"))
}

func sayf(lg *jobLog, format string, a ...any) { say(lg, fmt.Sprintf(format, a...)) }

// actionDir 确认本地 / $/ 动作的目录（rel：相对任务目录）可以用：目录必须本来就在，且路径上每一段都是普通目录
// （见 checkRealDirs）。返回的 *Failure 是动作的错，不是基础设施错误。读它的 action.yml 走任务目录的根句柄，不经宿主路径。
func actionDir(dir *isolation.TaskDir, rel string) error {
	if _, err := hostPath(dir, rel); err != nil {
		return err
	}
	st, serr := dir.Lstat(rel)
	var pe *isolation.TaskPathError
	switch {
	case serr != nil && errors.As(serr, &pe) && pe.Why != "":
		// 作业改了动作目录或它上级的权限：查不了，是作业的错
		return Fail("动作目录 " + clipRunes(rel, 200) + " 查不了：" + pe.Error())
	case serr != nil && errors.As(serr, &pe):
		return Fail("动作目录 " + clipRunes(rel, 200) + " 不是目录：本地动作要放在一个目录里，带上 action.yml")
	case serr != nil && errors.Is(serr, fs.ErrNotExist):
		return Fail("动作目录 " + clipRunes(rel, 200) + " 不存在：本地动作要在仓库里带上 action.yml")
	case serr != nil && (errors.Is(serr, isolation.ErrTaskDirMoved) || errors.Is(serr, isolation.ErrTaskDirClosed)):
		return taskDirHandleFault(serr)
	case serr != nil:
		return Infra("动作目录 " + clipRunes(rel, 200) + " 查不了：" + serr.Error())
	case !st.IsDir():
		return Fail("动作目录 " + clipRunes(rel, 200) + " 不是目录：本地动作要放在一个目录里，带上 action.yml")
	}
	if err := checkRealDirs(dir, path.Clean(rel), false); err != nil {
		if f, ok := AsFailure(err); ok && f.IsInfra {
			return Infra("动作目录 " + clipRunes(rel, 200) + " 查不了：" + f.Msg)
		}
		return err
	}
	return nil
}

// taskSubdir 把任务目录下的一个相对路径解析成宿主路径，缺的目录建出来。路径上已有的每一段都必须是普通目录：
// 作业能在任务目录里建符号链接，不能借 Runner 的手去读 / 写任务目录之外的东西（比如把 link 指到 / 再写 link/x）。
// 得到的宿主路径只交给还要按路径用它的地方（解包器）；读文件请经任务目录的根句柄。
func taskSubdir(dir *isolation.TaskDir, rel string) (string, error) {
	abs, err := hostPath(dir, rel)
	if err != nil {
		return "", err
	}
	if err := checkRealDirs(dir, path.Clean(rel), true); err != nil {
		return "", err
	}
	return abs, nil
}

// checkRealDirs：任务目录里的 rel（相对任务目录）已有的每一段都是普通目录（不是符号链接、不是文件）；缺的建出来
// （create = false 时不建，算不存在）。每一步都经任务目录的根句柄：查看与建目录之间没有「先看后用」的时间差可钻，
// 指向任务目录之外的链接 os.Root 自己就不跟。已有的那一段有问题是作业的错（*Failure）；查不了 / 建不出时，是运行环境的
// 问题才是基础设施的错，否则（作业改了任务目录里的权限之类）也是作业的错（见 environmentFault）。
func checkRealDirs(dir *isolation.TaskDir, rel string, create bool) error {
	if _, err := dir.Root(); err != nil {
		return rootFault(err)
	}
	cur := ""
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = path.Join(cur, seg)
		st, err := dir.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) && create {
			// 没有：建出来。恰好被别人先建出来了（已存在）就再看一眼，是普通目录就接着用
			if err := dir.Mkdir(cur, 0o755); err != nil {
				if st, e2 := dir.Lstat(cur); e2 == nil && st.IsDir() {
					continue
				}
				if isCwdFault(err) || !environmentFault(err) {
					return Fail("目录建不出：" + clipRunes(rel, 200) + "：" + err.Error())
				}
				return Infra("目录建不出：" + err.Error())
			}
			continue
		}
		var pe *isolation.TaskPathError
		switch {
		case err == nil && st.Mode()&os.ModeSymlink != 0:
			return Fail("路径里有符号链接（不是 Runner 建的），不用它：" + clipRunes(rel, 200))
		case err == nil && !st.IsDir():
			return Fail("路径里有一段不是目录：" + clipRunes(rel, 200))
		case errors.As(err, &pe) && pe.Why != "":
			// 这一段查不了（作业改了它或它上级的权限）：作业的错，说明里写明原因
			return Fail("路径查不了：" + pe.Error())
		case errors.As(err, &pe):
			return Fail("路径里有符号链接（指向任务目录之外），不用它：" + clipRunes(rel, 200))
		case errors.Is(err, isolation.ErrTaskDirMoved) || errors.Is(err, isolation.ErrTaskDirClosed):
			return taskDirHandleFault(err)
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			// 这一段在不在判断不了：是运行环境的问题才算基础设施错误（Windows 上「不存在」之外都分不出来，保持按基础设施错误处理）
			if environmentFault(err) {
				return Infra("路径查不了：" + err.Error())
			}
			return Fail("路径查不了：" + err.Error())
		case err != nil:
			return fs.ErrNotExist
		}
	}
	return nil
}

// rootFault：任务目录的根句柄拿不到时的说法。任务目录已被移走或换成了符号链接是作业造成的（见 taskDirMovedMsg），
// 其余（打不开目录）是基础设施错误。
func rootFault(err error) error {
	if f := taskDirHandleFault(err); f != err {
		return f
	}
	return Infra("任务目录的根句柄打不开：" + err.Error())
}
