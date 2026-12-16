// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// 本地与远端动作（ci.actions 的 uses: ./<路径>、$/<路径>、<owner>/<repo>[/路径]@<ref>）。
//
// 动作清单 action.yml 的语义照 actions/runner 的 ActionManifestManager.cs 与 Handler.cs，出处标在各处：
//   - runs.using: composite —— 它的 steps 逐个在这里执行（CompositeActionHandler.cs）：子步骤拿到一个新的 steps 作用域、
//     这个动作的 inputs 上下文、github.action_path / github.action_status；全部跑完再求 outputs；
//   - runs.using: node / node12 / node16 / node20 / node24 —— 用宿主上的 node 跑 runs.main，输入经 INPUT_<名字> 传进去，
//     GITHUB_ACTION_PATH 指向动作目录，输出照旧走 GITHUB_OUTPUT 这些文件命令；
//   - runs.using: docker —— 不支持。
//
// 远端动作在宿主侧下载到任务目录里的 .ohpcd-ci/_actions/<owner>/<repo>/<ref>（同 actions/runner 的 _actions 布局），
// 同一个作业里同一个动作只下载一次。动作清单是别人写的东西：按不信任的输入对待（大小上限、路径不越出动作目录）。
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/miniyaml"
)

// maxActionDepth 是 uses 的嵌套层数上限（复合动作的步骤里再 uses 复合动作）：动作互相引用成环时靠它停下（自定）。
const maxActionDepth = 10

// defaultActionsBaseURL：payload.job.actions_base_url 没给时的动作站点。
const defaultActionsBaseURL = "https://github.com"

// lsRemoteTimeout / lsRemoteMaxBytes：git ls-remote 的用时与输出上限（只要它输出的几行提交号）。
const (
	lsRemoteTimeout  = 30 * time.Second
	lsRemoteMaxBytes = 8 << 20
)

/* ───────── 地址 ───────── */

// actionsBaseURLProblem：job.actions_base_url 必须是 https://host[/前缀]，不带查询串、片段、用户名。
func actionsBaseURLProblem(base string) string {
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "job.actions_base_url：必须是 https://主机[/前缀] 这样的地址（不带查询串、片段、用户名）：" + clipRunes(base, 200)
	}
	return ""
}

// actionArchiveURL 按 PROTOCOL §3.13 的规则拼动作包的地址。
// 站点是 github.com：https://codeload.github.com/<owner>/<repo>/tar.gz/<ref>（GitHub 自己下载仓库归档用的地址）；
// 其它站点（GitHub Enterprise Server 一类）：<站点>/api/v3/repos/<owner>/<repo>/tarball/<ref>
// （REST 的 Download a repository archive；非 GitHub 的站点是否兼容未核实）。base 已经过 actionsBaseURLProblem 校验。
func actionArchiveURL(base string, ref usesRef) string {
	u, err := url.Parse(base)
	if err == nil && strings.EqualFold(u.Hostname(), "github.com") {
		return fmt.Sprintf("https://codeload.github.com/%s/%s/tar.gz/%s", ref.owner, ref.repo, ref.ref)
	}
	return strings.TrimRight(u.String(), "/") + fmt.Sprintf("/api/v3/repos/%s/%s/tarball/%s", ref.owner, ref.repo, ref.ref)
}

// gitRepoURL 是动作仓库的 git 地址（git ls-remote 用）：github.com 是 https://github.com/<o>/<r>.git，
// 其它站点是 <站点>/<o>/<r>.git（未核实）。
func gitRepoURL(base string, ref usesRef) string {
	if u, err := url.Parse(base); err == nil && strings.EqualFold(u.Hostname(), "github.com") {
		return fmt.Sprintf("https://github.com/%s/%s.git", ref.owner, ref.repo)
	}
	return strings.TrimRight(base, "/") + fmt.Sprintf("/%s/%s.git", ref.owner, ref.repo)
}

/* ───────── 动作清单 ───────── */

type actionInput struct {
	name   string
	def    string // default 的字符串形态；没有 default 时为空
	hasDef bool
}

type actionOutput struct {
	name, value string
}

// actionManifest 是 action.yml 里用得着的部分。
type actionManifest struct {
	using   string // 归一成小写
	main    string
	env     map[string]string // runs.env（只有复合动作有）
	inputs  []actionInput     // 保持声明顺序
	outputs []actionOutput    // 保持声明顺序
	steps   []*actionsStep    // 复合动作的 steps
	prePost bool              // 声明了 pre / post / pre-entrypoint：不执行，提醒一句
}

// 动作清单的文件名，两个都认（同 actions/runner 的 ActionManifestManager）。
var actionManifestFiles = []string{"action.yml", "action.yaml"}

// loadActionManifest 读动作目录（任务目录里的相对路径 relDir）里的 action.yml。返回的 problem 是动作的错（这一步失败）。
// 经任务目录的根句柄读，打开之后确认是普通文件：清单位置上如果是作业放的指向任务目录之外的链接，不会读到宿主机上的文件。
func loadActionManifest(dir *isolation.TaskDir, relDir string) (*actionManifest, string) {
	var data []byte
	found := ""
	for _, name := range actionManifestFiles {
		f, err := dir.OpenFile(path.Join(relDir, name))
		if err != nil {
			var pe *isolation.TaskPathError
			switch {
			case errors.As(err, &pe):
				return nil, pe.Error() // 说明里是清单相对任务目录的路径，不带链接目标在宿主机上的路径
			case errors.Is(err, fs.ErrNotExist):
				continue
			}
			if errors.Is(err, isolation.ErrTaskDirMoved) || errors.Is(err, isolation.ErrTaskDirClosed) {
				return nil, taskDirHandleFault(err).Error()
			}
			return nil, name + " 读不出来：" + err.Error()
		}
		// 只读到上限之外一个字节：清单再大也不整份读进内存
		b, rerr := io.ReadAll(io.LimitReader(f, miniyaml.MaxBytes+1))
		_ = f.Close()
		if rerr != nil {
			return nil, name + " 读不出来：" + rerr.Error()
		}
		if len(b) > miniyaml.MaxBytes {
			return nil, fmt.Sprintf("%s 超过 %d KiB", name, miniyaml.MaxBytes/1024)
		}
		data, found = b, name
		break
	}
	if found == "" {
		return nil, "动作目录里没有 action.yml"
	}
	return parseActionManifest(data, found)
}

// parseActionManifest 解析并校验动作清单；问题都带文件名与行号。
func parseActionManifest(data []byte, file string) (*actionManifest, string) {
	root, err := miniyaml.Parse(data)
	if err != nil {
		var se *miniyaml.Error
		if errors.As(err, &se) {
			return nil, fmt.Sprintf("%s 第 %d 行：%s", file, se.Line, se.Msg)
		}
		return nil, fmt.Sprintf("%s：%v", file, err)
	}
	bad := func(format string, a ...any) (*actionManifest, string) {
		return nil, file + "：" + fmt.Sprintf(format, a...)
	}
	if root.Kind() != miniyaml.Mapping {
		return bad("内容必须是一个映射")
	}
	runs, ok := root.Get("runs")
	if !ok || runs.Kind() != miniyaml.Mapping {
		return bad("缺少 runs（动作要怎么跑）")
	}
	using, _ := runs.Get("using")
	if using == nil || strings.TrimSpace(using.Text()) == "" {
		return bad("runs.using 没有写")
	}
	m := &actionManifest{using: strings.ToLower(strings.TrimSpace(using.Text())), env: map[string]string{}}
	if n, ok := runs.Get("main"); ok && !n.IsNull() {
		m.main = n.Text()
	}
	for _, key := range []string{"pre", "post", "pre-entrypoint"} {
		if n, ok := runs.Get(key); ok && !n.IsNull() && n.Text() != "" {
			m.prePost = true
		}
	}
	if n, ok := root.Get("inputs"); ok && !n.IsNull() {
		if n.Kind() != miniyaml.Mapping {
			return bad("inputs 必须是映射")
		}
		for i := 0; i < n.Len(); i++ {
			in := actionInput{name: n.Key(i)}
			if !actionInputNameRe.MatchString(in.name) {
				return nil, fmt.Sprintf("%s 第 %d 行：输入名 %q 不合法（以字母或 _ 开头，只能用字母、数字、-、_）", file, n.At(i).Line(), in.name)
			}
			v := n.At(i)
			if v.Kind() == miniyaml.Mapping {
				if d, ok := v.Get("default"); ok && !d.IsNull() {
					in.def, in.hasDef = d.Text(), true
				}
			} else if v.Kind() != miniyaml.Scalar || !v.IsNull() {
				return nil, fmt.Sprintf("%s 第 %d 行：inputs.%s 必须是映射", file, v.Line(), in.name)
			}
			m.inputs = append(m.inputs, in)
		}
	}
	if n, ok := root.Get("outputs"); ok && !n.IsNull() {
		if n.Kind() != miniyaml.Mapping {
			return bad("outputs 必须是映射")
		}
		for i := 0; i < n.Len(); i++ {
			v := n.At(i)
			val, has := v.Get("value")
			if v.Kind() != miniyaml.Mapping || !has {
				return nil, fmt.Sprintf("%s 第 %d 行：outputs.%s 要写成 value: …", file, v.Line(), n.Key(i))
			}
			m.outputs = append(m.outputs, actionOutput{name: n.Key(i), value: val.Text()})
		}
	}
	if n, ok := runs.Get("env"); ok && !n.IsNull() {
		if n.Kind() != miniyaml.Mapping {
			return bad("runs.env 必须是映射")
		}
		for i := 0; i < n.Len(); i++ {
			if n.At(i).Kind() != miniyaml.Scalar {
				return bad("runs.env.%s 必须是标量", n.Key(i))
			}
			m.env[n.Key(i)] = n.At(i).Text()
		}
	}
	switch m.using {
	case "composite":
		if m.main != "" {
			return bad("复合动作不能写 runs.main")
		}
		steps, ok := runs.Get("steps")
		if !ok || steps.Kind() != miniyaml.Sequence || steps.Len() == 0 {
			return bad("复合动作的 runs.steps 必须是非空的数组")
		}
		if steps.Len() > actionsMaxSteps {
			return bad("复合动作的 steps 超过 %d 个", actionsMaxSteps)
		}
		for i := 0; i < steps.Len(); i++ {
			st, p := parseCompositeStep(steps.At(i), i, file)
			if p != "" {
				return nil, p
			}
			m.steps = append(m.steps, st)
		}
	case "node", "node12", "node16", "node20", "node24":
		if m.main == "" {
			return bad("JS 动作要写 runs.main（入口脚本）")
		}
		if !insideWorkspace(m.main) || strings.Contains(m.main, "..") {
			return bad("runs.main 必须是动作目录里的相对路径：%s", m.main)
		}
		m.main = path.Clean(m.main)
	case "docker":
	default:
		// 措辞照 actions/runner（ActionManifestManager.cs）
		return nil, fmt.Sprintf("%s：'using: %s' is not supported, use 'docker', 'node12', 'node16', 'node20' or 'node24' instead.", file, using.Text())
	}
	return m, ""
}

// compositeStepKeys 是复合动作的 steps 里允许的键（GitHub 文档「Metadata syntax for GitHub Actions」的 runs.steps）。
var compositeStepKeys = map[string]bool{
	"name": true, "id": true, "run": true, "uses": true, "shell": true, "working-directory": true,
	"env": true, "with": true, "if": true, "continue-on-error": true, "timeout-minutes": true,
}

// parseCompositeStep 读复合动作的一个步骤。标量一律取原文交给 parseStepFields：if / continue-on-error / timeout-minutes
// 写成 true、5 这样的值，按表达式求出来与按字面读是一样的。
func parseCompositeStep(n *miniyaml.Node, i int, file string) (*actionsStep, string) {
	where := fmt.Sprintf("runs.steps[%d]", i)
	if n.Kind() != miniyaml.Mapping {
		return nil, fmt.Sprintf("%s 第 %d 行：%s 必须是映射", file, n.Line(), where)
	}
	m := map[string]any{}
	for i := 0; i < n.Len(); i++ {
		key, v := n.Key(i), n.At(i)
		if !compositeStepKeys[key] {
			return nil, fmt.Sprintf("%s 第 %d 行：复合动作的 steps 里没有 %q 这个键", file, v.Line(), key)
		}
		if key == "env" || key == "with" {
			if v.Kind() != miniyaml.Mapping {
				return nil, fmt.Sprintf("%s 第 %d 行：%s.%s 必须是映射", file, v.Line(), where, key)
			}
			pairs := map[string]any{}
			for j := 0; j < v.Len(); j++ {
				if v.At(j).Kind() != miniyaml.Scalar {
					return nil, fmt.Sprintf("%s 第 %d 行：%s.%s.%s 必须是标量", file, v.At(j).Line(), where, key, v.Key(j))
				}
				pairs[v.Key(j)] = v.At(j).Text()
			}
			m[key] = pairs
			continue
		}
		if v.Kind() != miniyaml.Scalar {
			return nil, fmt.Sprintf("%s 第 %d 行：%s.%s 必须是标量", file, v.Line(), where, key)
		}
		m[key] = v.Text()
	}
	st, err := parseStepFields(m, where, where, 0, "")
	if err != nil {
		return nil, fmt.Sprintf("%s 第 %d 行：%s", file, n.Line(), err.Error())
	}
	return st, ""
}

// mergeInputs：用户给的输入盖在声明的默认值上（ActionRunner.cs 的 Inputs 合并）；
// 用户给了动作没声明的输入 → 提醒（同 actions/runner 的 Unexpected input(s)，只是提醒，不影响运行）。
func mergeInputs(m *actionManifest, given map[string]string) (map[string]string, []string) {
	merged := map[string]string{}
	for _, in := range m.inputs {
		if v, ok := given[in.name]; ok {
			merged[in.name] = v
		} else if in.hasDef {
			merged[in.name] = in.def
		}
	}
	var notes []string
	var unexpected []string
	for _, k := range sortedKeys(given) {
		if _, declared := merged[k]; !declared {
			unexpected = append(unexpected, "'"+k+"'")
		}
	}
	if len(unexpected) > 0 {
		names := make([]string, 0, len(m.inputs))
		for _, in := range m.inputs {
			names = append(names, in.name)
		}
		notes = append(notes, "Unexpected input(s) "+strings.Join(unexpected, ", ")+", valid inputs are ["+strings.Join(names, ", ")+"]")
	}
	return merged, notes
}

/* ───────── 运行 ───────── */

// runAction 跑一个本地 / $/ / 远端动作。depth 是嵌套层数。
//
// 三种写法的目录怎么找，照 actions/runner 的 ActionManager.cs：
//   - ./<路径>：任务工作目录下的路径（SelfAlias 的动作目录是 github.workspace，嵌在哪个复合动作里都一样）；
//   - $/<路径>：所在仓库里的路径（ResolveSelfRepositoryReferences 把它解析成「所在仓库 / 路径 @ 版本」再下载）。
//     工作流里所在仓库就是触发本任务的仓库，这里用检出后的工作目录；复合动作里是它自己那个仓库的根。
//   - <owner>/<repo>[/路径]@<版本>：下载下来的仓库。
func (e *CIActions) runAction(c *Context, r *actionsRun, st *actionsStep, ref usesRef, inputs map[string]string, stepEnv map[string]string, files stepFiles, limit time.Duration, lg *jobLog, out stepRun, depth int) (stepRun, error) {
	if depth >= maxActionDepth {
		out.failReason = fmt.Sprintf("unsupported: %s.uses（动作的嵌套超过 %d 层：%s）", st.where, maxActionDepth, ref.raw)
		return out, nil
	}
	label := ref.raw // 日志的折叠组与失败说明里都写 uses 的写法（Run ./.github/actions/x、Run acme/act@v1）
	var (
		actionRel      string // 动作目录相对任务目录的路径
		guest, problem string
		repoRoot       string // 远端动作所在仓库的根（相对任务目录）：它里面的 $/ 从这里算
		selfRel        string // 这个动作所在仓库的根：本地 / $/ 动作是工作目录，远端动作是下载下来的仓库
		repo, version  string // github.action_repository / action_ref：仓库动作的仓库与版本；本地的 ./ 动作为空（null）
		err            error
	)
	switch ref.kind {
	case usesRemote:
		repo, version = ref.owner+"/"+ref.repo, ref.ref
		repoRoot, guest, problem, err = e.remoteAction(c, r, ref, limit, lg)
		selfRel, actionRel = repoRoot, path.Join(repoRoot, ref.sub)
	case usesSelf:
		repo, version = r.actionRepo, r.actionRef
		if repo == "" {
			repo, version = githubText(r, "repository"), githubText(r, "sha")
		}
		selfRel = r.actionRoot
		if selfRel == "" {
			selfRel = r.workspaceRel // 工作流里所在仓库就是触发本任务的仓库：用的是检出后的工作目录（含 checkout 的 path）
		}
	default:
		selfRel = r.workspaceRel
	}
	if ref.kind != usesRemote {
		actionRel = path.Join(selfRel, ref.path)
		if err = actionDir(c.Dir, actionRel); err == nil {
			guest, err = c.Dir.TaskPath(actionRel)
		}
	}
	if err != nil {
		if f, ok := AsFailure(err); ok && !f.IsInfra {
			out.failReason = fmt.Sprintf("动作 %s：%s", label, f.Msg)
			return out, nil
		}
		return out, err
	}
	if problem != "" {
		out.failReason = fmt.Sprintf("动作 %s：%s", label, problem)
		return out, nil
	}
	m, problem := loadActionManifest(c.Dir, actionRel)
	if problem != "" {
		out.failReason = fmt.Sprintf("动作 %s：%s", label, problem)
		return out, nil
	}
	merged, unexpected := mergeInputs(m, inputs)
	out.notes = append(out.notes, unexpected...)
	switch {
	case m.using == "docker":
		out.startError = fmt.Sprintf("unsupported: %s.uses（动作 %s 是 Docker 动作，需要 Docker，这台工位不支持）", st.where, ref.raw)
		return out, nil
	case m.using == "composite":
		return e.runComposite(c, r, st, m, selfRel, label, guest, repo, version, inputs, merged, stepEnv, limit, lg, out, depth)
	case ref.kind != usesRemote:
		// 本地的 JS 动作只支持 composite：本地的 JS 动作一般不带构建产物，要在工位上现构建
		out.startError = fmt.Sprintf("unsupported: %s.uses（本地的 JS 动作 %s 不支持：本地动作只支持 runs.using: composite）", st.where, ref.raw)
		return out, nil
	}
	if m.prePost {
		out.notes = append(out.notes, "动作声明的 pre / post 钩子不执行")
	}
	return e.runJS(c, r, st, m, label, guest, inputs, merged, stepEnv, files, limit, lg, out)
}

/* ───────── 复合动作 ───────── */

// compositeScope 是一个复合动作自己的作用域：子步骤的 steps 上下文、动作到目前为止的结果。
type compositeScope struct {
	inputs  map[string]string
	steps   map[string]any
	failed  bool
	anon    int    // 没写 id 的子步骤个数：GITHUB_ACTION 依次是 __run、__run_2 ……
	result  string // 这个动作到目前为止的结果：success / failure / timed_out
	why     string // 第一次失败的说明
	code    int    // 第一个失败的子步骤的退出码
	hasCode bool   // 那个子步骤是不是真的起过进程（没有的话结果文件里这一步不带退出码）
}

// enterComposite 把表达式上下文切进一个复合动作（同 actions/runner 的 CompositeActionHandler 给每个子步骤的上下文）：
// steps 换成新的作用域、inputs 换成这个动作的输入、github 多出 action_path / action_status / action_repository / action_ref、
// 状态函数看的是这个动作自己的结果、env 上下文与进程环境多出这个动作带来的 env。返回的函数把一切恢复成进来之前的样子。
// repo / version 是这个动作所在仓库与版本（github.action_repository / action_ref，ActionRunner.cs 的 PrepareExecution：
// 仓库动作才有，本地的 ./ 动作是 null）。
func (r *actionsRun) enterComposite(sc *compositeScope, actionEnv map[string]string, actionPath, repo, version string) func() {
	steps, inputsRoot, failed, actionEnv0, action, stepEnv0 := r.steps, r.roots["inputs"], r.failed, r.actionEnv, r.action, r.stepEnv
	path0, hadPath := r.github["action_path"]
	status0, hadStatus := r.github["action_status"]
	repo0, hadRepo := r.github["action_repository"]
	ref0, hadRef := r.github["action_ref"]
	r.steps, r.failed, r.actionEnv = sc.steps, false, actionEnv
	in := make(map[string]any, len(sc.inputs))
	for k, v := range sc.inputs {
		in[k] = v
	}
	r.roots["inputs"] = in
	r.github["action_path"] = actionPath
	r.github["action_status"] = "success"
	r.github["action_repository"], r.github["action_ref"] = nil, nil
	if repo != "" {
		r.github["action_repository"], r.github["action_ref"] = repo, version
	}
	r.refreshEnvContext()
	return func() {
		r.steps, r.failed, r.actionEnv, r.action = steps, failed, actionEnv0, action
		r.roots["inputs"] = inputsRoot
		if hadPath {
			r.github["action_path"] = path0
		} else {
			delete(r.github, "action_path")
		}
		if hadStatus {
			r.github["action_status"] = status0
		} else {
			delete(r.github, "action_status")
		}
		if hadRepo {
			r.github["action_repository"] = repo0
		} else {
			delete(r.github, "action_repository")
		}
		if hadRef {
			r.github["action_ref"] = ref0
		} else {
			delete(r.github, "action_ref")
		}
		r.stepEnv = stepEnv0
		r.refreshEnvContext()
	}
}

// runComposite 跑一个复合动作（CompositeActionHandler.cs 的 RunAsync）：子步骤逐个求 env → if → 跑 → 文件命令，
// 某一步失败不中断后面的步骤（它们的 if 照常求，github.action_status 从此是 failure）；全部结束后求 outputs。
// 子步骤的输出记在这个动作自己的 steps 作用域里；动作的结果与 outputs 交回给调用它的那一步。
// selfRel 是这个动作所在仓库的根（相对任务目录），repo / version 是它的仓库与版本，actionPath 是动作目录（任务进程眼里的路径）。
// given 是用户在 with 里给的输入（日志头里列的就是它），inputs 是合并了默认值之后的（子步骤的 inputs 上下文）。
func (e *CIActions) runComposite(c *Context, r *actionsRun, st *actionsStep, m *actionManifest, selfRel, label, actionPath, repo, version string, given, inputs map[string]string, stepEnv map[string]string, limit time.Duration, lg *jobLog, out stepRun, depth int) (stepRun, error) {
	started := time.Now()
	// runs.env 在调用它的那一步的上下文里求值；这一步自己的 env 优先（步骤 env 的优先级高于 runs.env）
	actionEnv := map[string]string{}
	for _, k := range sortedKeys(m.env) {
		if why := reservedEnv(k, false); why != "" {
			out.notes = append(out.notes, "runs.env."+why)
			continue
		}
		v, err := r.evalTemplate(m.env[k])
		if err != nil {
			out.startError = fmt.Sprintf("动作 %s：runs.env.%s 求值失败：%v", label, k, err)
			return out, nil
		}
		actionEnv[k] = v
	}
	for _, k := range sortedKeys(stepEnv) {
		actionEnv[k] = stepEnv[k]
	}
	// GITHUB_ACTION_PATH：这个动作的目录（任务进程眼里的路径）。actions/runner 给每个动作步骤都设
	// （Handler.cs 的 PrepareExecution），复合动作的子步骤与 JS 动作都有
	actionEnv["GITHUB_ACTION_PATH"] = actionPath
	printActionHeader(lg, label, given, stepEnv) // env: 只列这一步自己写的 env，runs.env 不在这里（同 Handler.cs 的 this.Environment）

	sc := &compositeScope{inputs: inputs, steps: map[string]any{}, result: "success"}
	done := r.enterComposite(sc, actionEnv, actionPath, repo, version)
	defer done()
	r.depth++ // 从这里起它里面的 uses 步骤算下一层
	defer func() { r.depth-- }()
	root0, repo0, ref0 := r.actionRoot, r.actionRepo, r.actionRef
	r.actionRoot, r.actionRepo, r.actionRef = selfRel, repo, version // 它里面的 $/ 相对这个动作所在仓库的根
	defer func() { r.actionRoot, r.actionRepo, r.actionRef = root0, repo0, ref0 }()
	deadline := time.Now().Add(limit)
stepLoop:
	for i, inner := range m.steps {
		if c.Ctx.Err() != nil {
			return out, c.Ctx.Err()
		}
		inner.number, inner.fileTag = st.number, fmt.Sprintf("c%s-%d", st.fileTag, i+1)
		// 位置说明按顶层步骤写（steps[1]（./act 的 steps[0]）），嵌套再深也不会一层层变长
		inner.where = fmt.Sprintf("steps[%d]（%s 的 steps[%d]）", st.number, clipRunes(label, 80), i)
		remaining := time.Until(deadline)
		if remaining <= 0 {
			sc.result = "timed_out"
			break
		}
		r.action = innerActionName(sc, inner)
		r.github["action_status"] = sc.result
		innerEnv, notes, problem := r.evalStepEnv(inner)
		run := false
		if problem == "" {
			run, problem = r.evalCondition(inner)
		}
		v := innerVerdict{outcome: "failure", conclusion: "failure", reason: problem, notes: notes}
		switch {
		case problem == "" && !run:
			v.outcome, v.conclusion, v.reason = "skipped", "skipped", ""
		case problem != "":
			// env / if 求值出错：这个子步骤记为失败，后面的子步骤不再执行
			// （同 actions/runner 的 CompositeActionHandler：条件求值出错就跳出循环）
			sc.why = innerFailure(label, i, r.displayName(inner), problem)
		default:
			var err error
			if v, err = e.runInner(c, r, inner, innerEnv, remaining, lg, sc); err != nil {
				return out, err
			}
		}
		r.recordStep(inner, v.outputs, v.outcome, v.conclusion)
		if v.conclusion == "failure" && sc.why == "" {
			sc.why = innerFailure(label, i, r.displayName(inner), v.reason) // continue-on-error 接住的失败不算这个动作的失败
		}
		if v.conclusion == "failure" && sc.result == "success" {
			sc.result = "failure"
		}
		if problem != "" || sc.result == "timed_out" {
			break stepLoop
		}
	}
	// outputs 在全部步骤之后求，不管步骤的结果如何（CompositeActionHandler.cs 的 ProcessOutputs）
	r.stepEnv = nil
	r.refreshEnvContext()
	for _, o := range m.outputs {
		v, err := r.evalTemplate(o.value)
		if err != nil {
			msg := fmt.Sprintf("动作 %s：outputs.%s 求值失败：%v", label, o.name, err)
			if sc.why != "" {
				msg = sc.why + "；" + msg
			}
			sc.why, sc.result = msg, "failure"
			break
		}
		out.outputs[o.name] = v
	}
	out.res = &isolation.RunResult{Duration: time.Since(started)}
	if sc.result != "success" {
		out.failReason = sc.why
		out.res.Code, out.exitKnown = sc.code, sc.hasCode
		if sc.result == "timed_out" {
			out.res.TimedOut = true
		}
	}
	return out, nil
}

// innerVerdict 是复合动作一个子步骤的结果：outcome / conclusion 的含义与结果文件里的同名字段一样，
// reason 是失败的说明，outputs 是它的输出（GITHUB_OUTPUT 与它交回的输出），notes 是提醒。
type innerVerdict struct {
	outcome, conclusion, reason string
	outputs                     map[string]string
	notes                       []string
}

// runInner 跑复合动作的一个子步骤：准备文件命令、打日志头、执行、处理文件命令与 continue-on-error。
// 子步骤用完了动作整体的时间上限时把 sc.result 记成 timed_out（后面的子步骤不再执行）。
// 它的 err 是要中止任务的那一类（基础设施 / 租约丢失 / 工位关停）。
func (e *CIActions) runInner(c *Context, r *actionsRun, inner *actionsStep, innerEnv map[string]string, remaining time.Duration, lg *jobLog, sc *compositeScope) (innerVerdict, error) {
	v := innerVerdict{outcome: "failure", conclusion: "failure", outputs: map[string]string{}}
	innerLimit := remaining
	if d, note := r.stepTimeout(inner); note != "" {
		v.notes = append(v.notes, note)
	} else if d > 0 && d < innerLimit {
		innerLimit = d
	}
	files, err := r.prepareFiles(inner.fileTag)
	if err != nil {
		return v, err
	}
	if inner.uses == "" {
		shell := inner.shell
		if shell != "" {
			if v, err := r.evalTemplate(shell); err == nil {
				shell = v
			}
		}
		printScriptHeader(lg, r.displayName(inner), shell, innerEnv, e.windows)
	}
	run, err := e.runAny(c, r, inner, innerEnv, files, innerLimit, lg, func(string) {})
	if err != nil {
		return v, err
	}
	if run.res == nil {
		if v.reason = run.startError; v.reason == "" {
			v.reason = run.failReason
		}
	} else if run.res.Aborted {
		if err := c.Ctx.Err(); err != nil {
			return v, err
		}
		return v, context.Canceled
	} else if run.res.TimedOut && innerLimit == remaining {
		sc.result, v.reason = "timed_out", "timed_out" // 用完了动作整体的时间上限
		return v, nil
	} else {
		switch {
		case run.startError != "":
			v.reason = run.startError
		case run.res.TimedOut:
			v.reason = "timed_out"
		case run.failReason != "":
			v.reason = run.failReason
		case run.res.Code < 0:
			v.reason = "被信号 " + signalName(run.res.Signal) + " 终止"
		case run.res.Code != 0:
			v.reason = fmt.Sprintf("以退出码 %d 失败", run.res.Code)
		default:
			v.outcome, v.conclusion, v.reason = "success", "success", ""
		}
	}
	// 文件命令：格式错 = 这一步失败，同 actions/runner
	var problem string
	if v.outputs, problem, v.notes, err = r.applyFiles(inner, files); err != nil {
		return v, err
	}
	if problem != "" {
		if v.conclusion == "success" {
			v.outcome, v.conclusion, v.reason = "failure", "failure", problem
		} else {
			v.notes = append(v.notes, problem)
		}
	}
	// 工作流命令处理出错：同样让这个子步骤失败，退出码是 0 也一样
	if run.commandError != "" {
		if v.conclusion == "success" {
			v.outcome, v.conclusion, v.reason = "failure", "failure", run.commandError
		} else {
			v.notes = append(v.notes, run.commandError)
		}
	}
	for k, val := range run.outputs {
		v.outputs[k] = val
	}
	for k, val := range run.commandOutputs { // ::set-output::：写了同名输出的话以 GITHUB_OUTPUT 为准
		if _, ok := v.outputs[k]; !ok {
			v.outputs[k] = val
		}
	}
	v.notes = append(v.notes, run.notes...)
	// 失败了才求 continue-on-error（求不出来按 false）
	if v.outcome == "failure" {
		coe, err := r.evalFlag(inner.continueOn)
		switch {
		case err != nil:
			v.notes = append(v.notes, "continue-on-error 没生效（"+err.Error()+"）：按 false 处理")
		case coe:
			v.conclusion = "success"
		}
	}
	if v.conclusion == "failure" && run.exitKnown && run.res.Code >= 0 {
		sc.code, sc.hasCode = run.res.Code, true // 记到调用它的那一步上：真正起过的那个进程的退出码
	}
	return v, nil
}

// innerFailure：复合动作的子步骤失败时写进这一步的说明——动作（uses 的写法）、第几个子步骤、它的名字、原因。
func innerFailure(label string, i int, display, reason string) string {
	return fmt.Sprintf("动作 %s 的子步骤 %d（%s）：%s", label, i+1, display, reason)
}

// githubText 取 github 上下文里一个字符串键的值；没有或是别的类型就是空串。
func githubText(r *actionsRun, key string) string {
	s, _ := r.github[key].(string)
	return s
}

func signalName(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// innerActionName：子步骤的 GITHUB_ACTION——有 id 用 id，没写 id 的依次是 __run、__run_2 ……
func innerActionName(sc *compositeScope, inner *actionsStep) string {
	if inner.id != "" {
		return inner.id
	}
	sc.anon++
	if sc.anon == 1 {
		return "__run"
	}
	return fmt.Sprintf("__run_%d", sc.anon)
}

// printActionHeader 打动作头的日志，同 actions/runner 的 Handler.PrintActionDetails：##[group]Run <名字>、with:（各个输入）、
// env:（这一步的 env）、##[endgroup]。
// 值在日志里能遮的都遮成 ***：名字像密钥的输入、全部 env 值由这里遮；仓库密钥的值另由作业日志按值打码
// （PROTOCOL §3.13「secrets 上下文」），经 with 传进动作的密钥在日志里同样是 ***。
func printActionHeader(lg *jobLog, name string, inputs map[string]string, env map[string]string) {
	sayf(lg, "##[group]Run %s", name)
	if len(inputs) > 0 {
		say(lg, "with:")
		for _, k := range sortedKeys(inputs) {
			if inputs[k] != "" {
				sayf(lg, "  %s: %s", k, maskInput(k, inputs[k]))
			}
		}
	}
	if len(env) > 0 {
		say(lg, "env:")
		for _, k := range sortedKeys(env) {
			sayf(lg, "  %s: ***", k)
		}
	}
	say(lg, "##[endgroup]")
}

// printScriptHeader 是脚本步骤的日志头，同 actions/runner 的 ScriptHandler.PrintActionDetails：折叠组是
// 「Run + 这一步的名字」，下面是 shell（shell 的名字加参数写法，例：bash -e {0}）与这一步的 env（值遮成 ***）。
// actions/runner 在 shell 那一行写 shell 的绝对路径加参数写法（这里没有解析可执行文件，只写名字），
// 并且会把脚本内容逐行打进折叠组（这里的作业日志不重复脚本内容）。
func printScriptHeader(lg *jobLog, display, shell string, env map[string]string, windows bool) {
	shown := shell
	if tpl, ok := shellTemplateFor(shell, windows); ok {
		shown = strings.Join(tpl.argv, " ")
	}
	sayf(lg, "##[group]Run %s", display)
	sayf(lg, "shell: %s", shown)
	if len(env) > 0 {
		say(lg, "env:")
		for _, k := range sortedKeys(env) {
			sayf(lg, "  %s: ***", k)
		}
	}
	say(lg, "##[endgroup]")
}

// maskInput：名字像密钥的输入（token / password / secret / key / credential），值在日志里写成 ***。
func maskInput(name, value string) string {
	lower := strings.ToLower(name)
	for _, word := range []string{"token", "password", "secret", "key", "credential"} {
		if strings.Contains(lower, word) {
			return "***"
		}
	}
	return value
}

/* ───────── JS 动作 ───────── */

// runJS 跑一个 JS 动作：node <动作目录>/<runs.main>。
// 与 GitHub 不同的两点：node 用的是宿主 PATH 上的那一个（GitHub 的 runner 自带 node20 / node24）；
// 类 Unix 平台上经 sh 转一道手，让 node 由沙箱里的 PATH 去找——强隔离的沙箱只挂了系统目录，宿主上装在别处的 node
// 在沙箱里看不到，这时如实报「找不到 node」，不绕过沙箱。找不到时 sh 的退出码是 127。
func (e *CIActions) runJS(c *Context, r *actionsRun, st *actionsStep, m *actionManifest, label, actionPath string, given, inputs map[string]string, stepEnv map[string]string, files stepFiles, limit time.Duration, lg *jobLog, out stepRun) (stepRun, error) {
	env := r.processEnv(stepEnv, files)
	// 输入经 INPUT_<名字> 传进去（名字里的空格换成 _、转成大写，同 actions/runner 的 AddInputsToEnvironment）
	for _, k := range sortedKeys(inputs) {
		env = mergeEnv(env, []string{"INPUT_" + inputEnvName(k) + "=" + inputs[k]})
	}
	env = mergeEnv(env, []string{"GITHUB_ACTION_PATH=" + actionPath})
	// JS 动作步骤另有运行服务、结果服务、缓存服务的地址与凭据（同官方客户端的 NodeScriptActionHandler），排在最后
	env = mergeEnv(env, envList(r.c.ActionServiceEnv))
	printActionHeader(lg, label, given, stepEnv) // with: 只列用户给的输入（同 actions/runner），不带默认值
	if envSize(env) > actionsFileLimit {
		out.startError = fmt.Sprintf("环境变量合计超过 %d KiB，进程起不来", actionsFileLimit/1024)
		return out, nil
	}
	script := path.Join(actionPath, m.main)
	var command []string
	if runtime.GOOS == "windows" {
		node, found := lookupExec("node", getEnv(env, "PATH"))
		if !found {
			out.startError = jsNoNode(m)
			return out, nil
		}
		command = []string{node, script}
	} else {
		sh, found := lookupExec("sh", getEnv(env, "PATH"))
		if !found {
			out.startError = "找不到 shell 可执行文件：sh（这台工位的 PATH 上没有）——JS 动作要经它去起 node"
			return out, nil
		}
		command = []string{sh, "-c", `exec node "$@"`, "node", script}
	}
	// 这一步的 stepCtx：控制面请求取消时它被取消，后端杀掉进程并交回 Aborted（没有取消通道时它就是 c.Ctx）
	res, err := c.Backend.Run(r.stepContext(), c.Dir, isolation.RunSpec{Command: command, Env: env, Timeout: limit, Output: r.outputSink(lg)})
	if err != nil {
		return out, Infra(fmt.Sprintf("步骤 %d（%s）执行器错误：%v", st.number, rawStepName(st), err))
	}
	if res.Code == 127 && !res.TimedOut {
		out.failReason = jsNoNode(m) + "（沙箱里的 PATH 上也找不到）"
	}
	out.res, out.exitKnown = res, true
	return out, nil
}

func jsNoNode(m *actionManifest) string {
	return fmt.Sprintf("找不到 node：JS 动作（using: %s）要用 node 运行，这台工位的 PATH 上没有", m.using)
}

// inputEnvName：INPUT_ 后面的写法——空格换成下划线、转大写（Handler.cs 的 AddInputsToEnvironment）。
func inputEnvName(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, " ", "_"))
}

/* ───────── 远端动作 ───────── */

// remoteAction 把远端动作取到任务目录里，返回动作所在目录（仓库根之下的 sub 路径；没有 sub 就是仓库根）
// 在任务进程眼里的路径。同一个作业里同一个 <owner>/<repo>@<ref> 只下载一次；再用到它时直接指向已经取回来的目录。
func (e *CIActions) remoteAction(c *Context, r *actionsRun, ref usesRef, limit time.Duration, lg *jobLog) (repoRoot, guest, problem string, err error) {
	key := strings.ToLower(ref.owner+"/"+ref.repo) + "@" + ref.ref
	repoRoot = path.Join(actionsActionsDir, strings.ToLower(ref.owner), strings.ToLower(ref.repo), ref.ref)
	if _, seen := r.fetched[key]; !seen {
		if problem, err = downloadAction(c, r, ref, repoRoot, limit, lg); err != nil || problem != "" {
			return "", "", problem, err
		}
		r.fetched[key] = repoRoot
	}
	rel := repoRoot
	if ref.sub != "" {
		// 仓库里的子目录：必须是动作包里本来就有的一层普通目录
		rel = path.Join(repoRoot, ref.sub)
		if st, serr := c.Dir.Lstat(rel); serr != nil || !st.IsDir() {
			return "", "", fmt.Sprintf("动作仓库里没有目录 %s", ref.sub), nil
		}
	}
	if guest, err = c.Dir.TaskPath(rel); err != nil {
		return "", "", "动作目录的路径算不出：" + err.Error(), nil
	}
	return repoRoot, guest, "", nil
}

// downloadAction 下载并解包一个动作仓库到 .ohpcd-ci/_actions/<owner>/<repo>/<ref>。
// 动作包的大小 / 条目数 / 用时上限见 actionArchiveLimits。
func downloadAction(c *Context, r *actionsRun, ref usesRef, repoRel string, limit time.Duration, lg *jobLog) (string, error) {
	if c.DownloadArchive == nil {
		return "这台工位没有接通下载动作的通道（Runner 没有注入 DownloadArchive），用不了远端动作", nil
	}
	base := r.job.actionsBaseURL
	if base == "" {
		base = defaultActionsBaseURL
	}
	if p := actionsBaseURLProblem(base); p != "" {
		return p, nil
	}
	// 引用是提交号：已经钉死；是分支 / 标签：宿主上有 git 就解析成提交号再下载，内容不会随时间变
	version, why, pinned := "", "", true
	if commitSHARe.MatchString(ref.ref) {
		version = strings.ToLower(ref.ref)
	} else if tok := c.GitHubToken; tok != "" {
		// GitHub 任务来源：版本由 GitHub 的接口在取压缩包时解析，不去连 github.com（工位多半连不上，
		// 连不上时要等到 ls-remote 超时才往下走）
		version, pinned = ref.ref, false
		sayf(lg, "Download action repository '%s/%s@%s' (SHA is resolved by GitHub)", ref.owner, ref.repo, ref.ref)
	} else if version, why = resolveActionRef(c, ref, base); version == "" {
		// 解析不了不是错误：按写的原样下载，但下载到的内容可能随时间变——写进日志
		pinned = false
		sayf(lg, "Download action repository '%s/%s@%s' (Commit:unknown; %s, downloading the ref as written)",
			ref.owner, ref.repo, ref.ref, why)
		version = ref.ref
	}
	if pinned { // 句式同 ActionManager.cs：Download action repository '<owner>/<repo>@<ref>' (SHA:<提交号>)
		sayf(lg, "Download action repository '%s/%s@%s' (SHA:%s)", ref.owner, ref.repo, ref.ref, version)
	}
	if _, err := taskSubdir(c.Dir, repoRel); err != nil {
		if f, ok := AsFailure(err); ok && !f.IsInfra {
			return f.Msg, nil
		}
		return "", err
	}
	// 目录里已经有东西：不是这个作业取回来的（取回来的都记在 r.fetched 里）。清掉重下，不解到别人放的东西上
	if p := cleanDir(c.Dir, repoRel); p != "" {
		if taskDirMoved(c.Dir) {
			return "", Fail(taskDirMovedMsg) // 任务目录被移走是作业造成的，不记成基础设施错误
		}
		return "", Infra("动作" + p)
	}
	rawURL := actionArchiveURL(base, usesRef{owner: ref.owner, repo: ref.repo, ref: version})
	budget := limit
	if budget <= 0 || budget > actionArchiveLimits.time {
		budget = actionArchiveLimits.time
	}
	// 下载与解包跑在这一步的 stepCtx 里：控制面请求取消时随之中断
	ctx, cancel := context.WithTimeout(r.stepContext(), budget)
	defer cancel()
	body, _, err := c.DownloadArchive(ctx, rawURL)
	if err != nil {
		if f, ok := AsFailure(err); ok {
			if f.IsInfra {
				return "", err
			}
			return f.Msg, nil
		}
		return "", err
	}
	defer body.Close()
	_, problem, err := extractTarGzIn(ctx, body, c.Dir, repoRel, archiveSpec{limits: actionArchiveLimits, stripTop: true,
		protect: []string{actionsRunnerDir}, log: func(line string) { say(lg, line) }})
	if err != nil {
		if c.Ctx.Err() != nil {
			return "", err // 租约丢失 / 工位关停
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "下载动作超时（上限 " + describeDuration(budget) + "）：" + clipRunes(rawURL, 200), nil
		}
		return "", err
	}
	return problem, nil
}

// resolveActionRef 把分支 / 标签名解析成提交号：宿主上有 git 就问一次 ls-remote（不带任何凭据）。
// 解析不了不算错（调用方按原样下载，并把原因写进日志）。
func resolveActionRef(c *Context, ref usesRef, base string) (sha, why string) {
	git, err := exec.LookPath("git")
	if err != nil {
		return "", "宿主上没有 git"
	}
	home := c.Dir.AuxDir()
	_ = os.MkdirAll(home, 0o755)
	ctx, cancel := context.WithTimeout(c.Ctx, lsRemoteTimeout)
	defer cancel()
	// 不读宿主的 git 配置（系统级 / 用户级）、不提示输入：这次只认地址本身，不用宿主用户的凭据
	cmd := exec.CommandContext(ctx, git, "ls-remote", "--", gitRepoURL(base, ref))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "LC_ALL=C"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "git 起不来"
	}
	if err := cmd.Start(); err != nil {
		return "", "git 起不来"
	}
	out, readErr := io.ReadAll(io.LimitReader(stdout, lsRemoteMaxBytes))
	waitErr := cmd.Wait()
	if readErr != nil || waitErr != nil {
		return "", "git ls-remote 没有返回结果"
	}
	if sha = pickResolvedRef(string(out), ref.ref); sha == "" {
		return "", "远端没有这个分支 / 标签"
	}
	return sha, ""
}

// pickResolvedRef 从 git ls-remote 的输出里找 ref 对应的提交号：附注标签指向的提交（^{}）优先，其次分支，再次标签本身。
func pickResolvedRef(out, ref string) string {
	heads, tags, peeled := "", "", ""
	for _, line := range strings.Split(out, "\n") {
		sha, name, ok := strings.Cut(line, "\t")
		if !ok || !commitSHARe.MatchString(sha) {
			continue
		}
		switch name {
		case "refs/heads/" + ref:
			heads = sha
		case "refs/tags/" + ref:
			tags = sha
		case "refs/tags/" + ref + "^{}":
			peeled = sha
		}
	}
	for _, s := range []string{peeled, heads, tags} {
		if s != "" {
			return strings.ToLower(s)
		}
	}
	return ""
}
