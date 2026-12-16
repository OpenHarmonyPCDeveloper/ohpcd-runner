// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// ci.actions 执行器：按顺序跑 Actions 作业的 run 步骤，把作业结论写进结果文件（PROTOCOL §3.13）。
// 命令行、求值顺序与错误句式逐条对齐 actions/runner；作业结果文件、进度上报的形状由协议钉死，测试逐字比对。
//
// 与 ci.job 的根本区别是「步骤失败不是任务失败」：某步 exit ≠ 0 → 结果文件 conclusion: failure，
// 照常上传 + /result，任务 completed，由 run 层把作业记成 failure。只有 Runner 自身跑不起来
// （脚本 / 结果文件写不出）才返回 Infra 走 /fail。
//
// 步骤循环照 actions/runner 的 StepsRunner.cs：步骤 env → if → 运行 → 文件命令 → 失败了才求
// continue-on-error。一步失败后循环不中断，后面每一步的 if 照常求值——没写状态函数的（包括没写 if 的）
// 记 skipped，if: failure() / always() 为真的才跑。
//
// 控制面请求取消（Context.Cancelled，PROTOCOL §3.4 的 cancel_requested）不是中止：正在跑的步骤被终止、记 cancelled，
// 循环照样不中断——后面每一步的 if 按取消后的状态求：没写状态函数的记 skipped，if: always() / cancelled() 为真的照跑；
// 作业结论是 cancelled，结果文件与作业日志照常产出。租约丢失 / 工位关停（c.Ctx 被取消）才是中止：立刻停、什么都不写。
//
// 步骤的 uses（复用动作，PROTOCOL §3.13「uses 步骤」）在 ciactions_uses.go / ciactions_action.go：
//   - actions/checkout@<ref> 是内置的：源码包由控制面经任务级接口给出（§3.15），Runner 在宿主侧取回、安全解包到任务目录；
//   - ./<路径> 是本地复合动作（action.yml 的 runs.using: composite），它的 steps 逐步在这里执行，可以嵌套 uses；
//   - <owner>/<repo>[/路径]@<ref> 是远端动作：宿主侧下载到 .ohpcd-ci/_actions/，composite 同上，JS 动作用宿主上的 node 跑。
//
// 仍然不执行的写法——不猜、不近似：Docker 动作（uses: docker://…、action.yml 的 runs.using: docker）、本地的 JS 动作、
// shell: cmd。预检时看得出来的（写死的 docker://、shell: cmd）整个作业一步都不跑：结论 failure，结果文件的 error 以
// "unsupported: " 开头并指出位置。
// 预检时看不出来的（with / uses 的值是表达式、远端动作的 action.yml）在用到它的那一步如实失败，不影响别的步骤。
//
// 作业容器与服务容器（jobs.<作业>.container / services，ciactions_container.go）同样是本阶段不执行的写法：作业用得上
// 容器而工位上没有容器运行时（或这一版还不能在容器里执行）的，在 Set up job 这一步失败，结果文件的 error 同样以
// "unsupported: " 开头。
//
// 作业环境（jobs.<作业>.environment，ciactions_environment.go）是执行的：保护规则与环境密钥在控制面，Runner 只把环境名
// 和作业结束时求出来的部署地址写进结果文件（environment / environment_url）。
//
// 表达式（上下文、函数、语法，PROTOCOL §3.13）、secrets 上下文、hashFiles() 都是执行的，不属于上面两类。表达式写错了
// （语法、不认识的函数、这个位置看不到的上下文、hashFiles() / 状态函数写在了不能用的位置）预检时判出来：同样一步不跑，
// 结果文件的 error 指出位置，不带 "unsupported: " 前缀（是写错，不是不支持）。
//
// 与 Actions 一致的细节（命令行逐条对齐 actions/runner 的 ScriptHandlerHelpers.cs）：
//   - run 的内容写进脚本文件再交给 shell（不是 -c 内联）：多行脚本、$0、报错行号的行为才一样；
//   - 没写 shell：Linux / macOS 用 bash -e {0}（PATH 里没有 bash 退回 sh -e {0}），Windows 用 pwsh
//     （没有 pwsh 退回 powershell）；显式 shell: bash 是 bash --noprofile --norc -e -o pipefail {0}——
//     比缺省多了 pipefail；
//   - outcome 是 continue-on-error 之前的结果，conclusion 是之后的结论；job.status 只看 conclusion；
//   - 步骤超时：该步 outcome: failure；作业超时：被杀的那步 cancelled，作业 timed_out。
//
// 作业的完整步骤日志另写一个文件（ciactions_log.go，PROTOCOL §3.14）：每一步的输出合并成一路按序记，结果文件里的
// stdout_tail / stderr_tail 照旧各留末尾 1 KiB。
package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

const (
	actionsMaxSteps    = 100
	actionsMaxScript   = 256 * 1024 // 单个步骤的 run 脚本上限，按 UTF-16 码元计
	actionsDefaultWait = 21600 * time.Second
	// actionsDefaultPath 是结果文件（= 产物）相对工作目录的缺省路径
	actionsDefaultPath = ".ohpcd-ci/job-result.json"
	// actionsRunnerDir 是 Runner 在工作目录里的目录（步骤脚本、结果文件、文件命令、事件文件、远端动作）。
	// 作业写得进这个目录（它就在任务目录里），所以 Runner 读回它的东西之前都要验一遍是不是自己放的那种普通文件 / 目录
	actionsRunnerDir = ".ohpcd-ci"
	actionsStepsDir  = actionsRunnerDir + "/steps"
	actionsFilesDir  = actionsRunnerDir + "/file-commands"
	actionsEventFile = actionsRunnerDir + "/event.json"
	actionsTempDir   = actionsRunnerDir + "/tmp"
	// actionsActionsDir 是远端动作的落点：<它>/<owner>/<repo>/<ref>[/路径]，同 actions/runner 的 _actions 布局
	actionsActionsDir = actionsRunnerDir + "/_actions"
	// 控制面只保留 64 KiB 以内的结果（超了只剩结论，页面看不到步骤）——留出余量
	actionsResultBudget = 56 * 1024
	actionsTailBytes    = 1024
	actionsMaxError     = 500
	actionsMaxNotes     = 4
	actionsNoteWidth    = 200
	// actionsMaxEnvironmentName：环境名进结果文件前的上限（同 GitHub：环境名不超过 255 个字符）
	actionsMaxEnvironmentName = 255
	// maxAnnotationsPerJob：一个作业最多记下这么多条注解，超出的丢弃、只计数（自定的上限）；结果文件整体超预算时文字先截到 maxAnnotationText
	maxAnnotationsPerJob = 50
	maxAnnotationText    = 512
	actionsExpr          = "${{"
	// actionsFileLimit：单步 GITHUB_OUTPUT 合计、下一步的进程环境合计、单份 GITHUB_STEP_SUMMARY 的上限（自定，避免把结果文件或进程环境撑爆）
	actionsFileLimit = 1024 * 1024
	// actionsSummaryLimit：作业摘要进结果文件前的上限
	actionsSummaryLimit = 32 * 1024

	actionsType = "ci.actions"
)

var windowsDriveRe = regexp.MustCompile(`^[A-Za-z]:`)

// CIActions 执行 ci.actions 任务（PROTOCOL §3.13）。零值按类 Unix 平台的缺省 shell 行事；要跟宿主平台走用 NewCIActions。
type CIActions struct {
	windows     bool
	logMaxBytes int64 // 作业日志文件的大小上限（含 JSON 包装与 base64）；0 = 缺省（PROTOCOL §3.14）
	// findRuntime：宿主上找容器运行时（docker / podman）的办法；nil = exec.LookPath。作业写了容器时才用到（ciactions_container.go）
	findRuntime func(string) (string, bool)
}

// NewCIActions 按宿主平台选缺省 shell（Windows 是 pwsh，其余是 bash）。
func NewCIActions() *CIActions { return &CIActions{windows: runtime.GOOS == "windows"} }

// SetJobLogMaxBytes 设作业日志文件的大小上限（整份文件的字节数）；<= 0 取缺省值。不设也能跑。
func (e *CIActions) SetJobLogMaxBytes(n int64) { e.logMaxBytes = n }

func (e *CIActions) Type() string { return actionsType }

/* ───────── shell ───────── */

type shellTemplate struct {
	argv     []string // "{0}" 是脚本路径的位置
	ext      string   // 脚本文件的扩展名（pwsh 点载入的脚本必须是 .ps1）
	fallback string   // 缺省 shell 在 PATH 上找不到时退回的可执行文件；空 = 不退
}

const psConsoleUTF8 = "[Console]::OutputEncoding=[Text.Encoding]::UTF8; "

var psArgs = []string{"-ExecutionPolicy", "Unrestricted", "-command", psConsoleUTF8 + ". '{0}'"}

// 内建 shell 的命令行，逐条对齐 actions/runner（ScriptHandlerHelpers.cs 的 _defaultArguments）。
//
// 与 runner 源码不同的三处，都只在自建机器上才有区别（GitHub 托管镜像的系统设置本来就避开了）：
//   - PowerShell 多一个进程级的 -ExecutionPolicy Unrestricted：机器的缺省执行策略会拦住点载入的脚本；
//   - 控制台输出编码设成 UTF-8：缺省是 OEM 代码页，中文系统上 PowerShell 自己的报错文本不是 UTF-8；
//   - 脚本文件带 BOM：Windows PowerShell 对没有 BOM 的文件按 ANSI 读，UTF-8 的中文字面量会被读坏。
var builtinShells = map[string]shellTemplate{
	"bash":       {argv: []string{"bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "{0}"}, ext: ".sh"},
	"sh":         {argv: []string{"sh", "-e", "{0}"}, ext: ".sh"},
	"pwsh":       {argv: append([]string{"pwsh"}, psArgs...), ext: ".ps1"},
	"powershell": {argv: append([]string{"powershell"}, psArgs...), ext: ".ps1"},
	"python":     {argv: []string{"python", "{0}"}, ext: ".py"},
}

// Actions 的 runner 给 PowerShell 脚本的包装（FixUpScriptContents）：出错即停，原生命令的退出码透传成步骤的退出码
const (
	psPrologue = "$ErrorActionPreference = 'stop'\n"
	psEpilogue = "if ((Test-Path -LiteralPath variable:\\LASTEXITCODE)) { exit $LASTEXITCODE }\n"
)

// shellTemplateFor：shell 写法 → 命令模板。ok=false = 自定义 shell 里没有 {0}（脚本根本不会被交给它）。
func shellTemplateFor(shell string, windows bool) (shellTemplate, bool) {
	shell = strings.TrimSpace(shell)
	if shell == "" {
		if windows {
			return shellTemplate{argv: builtinShells["pwsh"].argv, ext: ".ps1", fallback: "powershell"}, true
		}
		return shellTemplate{argv: []string{"bash", "-e", "{0}"}, ext: ".sh", fallback: "sh"}, true
	}
	if t, ok := builtinShells[strings.ToLower(shell)]; ok {
		return t, true
	}
	argv := strings.Fields(shell)
	for _, a := range argv {
		if strings.Contains(a, "{0}") {
			return shellTemplate{argv: argv, ext: ".sh"}, true
		}
	}
	return shellTemplate{}, false
}

// lookupExec 在任务子进程的 PATH 上（不是工位进程自己的）找可执行文件，返回可以直接 exec 的路径。
func lookupExec(name, searchPath string) (string, bool) {
	if name == "" {
		return "", false
	}
	names := []string{name}
	if runtime.GOOS == "windows" {
		names = []string{name + ".exe", name}
	}
	for _, dir := range filepath.SplitList(searchPath) {
		for _, n := range names {
			if p := filepath.Join(dir, filepath.FromSlash(n)); isExecutable(p) {
				if abs, err := filepath.Abs(p); err == nil {
					return abs, true
				}
				return p, true
			}
		}
	}
	return "", false
}

func isExecutable(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || st.Mode().Perm()&0o111 != 0
}

/* ───────── 解析 ───────── */

type actionsStep struct {
	number      int    // 从 1 起——结果文件 steps[].number、作业日志的步骤号、unsupported 位置里的序号（steps[2]）是同一个口径
	id          string // 空 = 没写
	name        string // 原文，可含 ${{ }}（展示名在运行时求）；空 = 没写
	defaultName string // 没写 name 时 Actions 页面显示的步骤名
	run         string
	uses        string            // 空 = 没写；可以含表达式（运行时先求值再解析）
	with        map[string]string // uses 的输入（原文，可含表达式；运行时先求值）
	where       string            // 报错里的位置：作业步骤是 steps[N]；复合动作里的子步骤再带上动作名
	fileTag     string            // 这一步的文件命令文件名里的那一段：作业步骤是两位序号，复合动作里的子步骤是 cNN-K
	shell       string            // 空 = 用 defaults.run.shell，再没有用平台缺省
	env         map[string]string
	workingDir  string        // 空 = 没写
	condition   any           // nil = 没写（等价 success()）；bool；字符串 = 表达式
	continueOn  any           // nil = 没写（false）；bool；字符串 = 表达式
	timeout     time.Duration // 写成了数字：步骤自己的上限；0 = 没写
	timeoutRaw  any           // 写成了表达式：每一步现求
}

type actionsJob struct {
	id, name          string
	env               map[string]string
	outputs           map[string]string // 作业声明的 outputs 原文（可含表达式）
	defaultShell      string
	defaultWorkingDir string
	timeout           time.Duration
	steps             []*actionsStep
	resultPath        string                   // 结果文件相对工作目录的路径
	matrix            map[string]any           // payload.job.matrix → matrix 上下文
	context           map[string]any           // payload.job.context → github / needs / vars / inputs / strategy
	source            *jobSource               // payload.job.source：内置 actions/checkout 的源码说明；nil = 控制面没有提供
	actionsBaseURL    string                   // payload.job.actions_base_url：远端动作从哪个站点下载（空 = github.com）
	container         *jobContainer            // payload.job.container：作业容器；nil = 作业直接跑在工位上（ciactions_container.go）
	services          map[string]*jobContainer // payload.job.services：服务容器，键是服务名
	environment       *jobEnvironment          // payload.job.environment：作业声明的环境；nil = 没有环境（ciactions_environment.go）
	secretAliases     map[string]secretAlias   // payload.job.secret_aliases：密钥别名（由作业级 uses 展开出来的作业才有）；nil = 没有（ciactions_alias.go）
	calledID          string                   // payload.job.called_job_id：上面的作业在被调用的工作流里的作业 id，github.job 取它；空 = 就是 job.id
	jobToken          string                   // 这个作业的作业令牌（Context.GitHubToken，GitHub 任务来源）；空 = 没有，内置 checkout 的 token 输入按不支持报告
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// clipRunes 截到 n 个字符（按 rune），超了留 n-1 个再加省略号。
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// jsNumber 按 JS 的 String(number) 写数字：整数不带小数点、不带指数。
func jsNumber(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// isPositiveNumber：JSON 解出来的数字（有限且 > 0）。
func isPositiveNumber(v any) (float64, bool) {
	f, ok := toFloat(v)
	return f, ok && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// secondsToDuration 把秒数换算成时长；超出 int64 纳秒的范围（约 292 年）按写错处理。
func secondsToDuration(f float64, at string) (time.Duration, error) {
	ns := f * float64(time.Second)
	if !(ns >= 0 && ns < math.MaxInt64) {
		return 0, Fail(at + " 太大")
	}
	return time.Duration(ns), nil
}

// coerceScalar 标量转字符串（null = 空）。
func coerceScalar(v any, at string) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	case bool:
		return strconv.FormatBool(x), nil
	case float64:
		return jsNumber(x), nil
	case int:
		return strconv.Itoa(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case json.Number:
		return x.String(), nil
	}
	return "", Fail(at + " 必须是标量（字符串 / 数字 / 布尔）")
}

// scalarMap 对象 → 字符串映射；键按字典序处理，多个值写错时报错稳定。
func scalarMap(value any, at string) (map[string]string, error) {
	if value == nil {
		return map[string]string{}, nil
	}
	m, ok := value.(map[string]any)
	if !ok {
		return nil, Fail(at + " 必须是对象")
	}
	out := make(map[string]string, len(m))
	for _, k := range sortedKeys(m) {
		s, err := coerceScalar(m[k], at+"."+k)
		if err != nil {
			return nil, err
		}
		out[k] = s
	}
	return out, nil
}

func optionalText(v any, at string) (string, error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", Fail(at + " 必须是字符串")
	}
	return s, nil
}

// objectOf：对象 → 原样；别的（没写 / 写错）→ 空对象。
func objectOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// parseCondition：if / continue-on-error 的取值——没写 → nil；true / false → 它本身；字符串 → 表达式（原样留着，运行时求）
func parseCondition(v any, at string) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case bool:
		return x, nil
	case string:
		if strings.TrimSpace(x) == "" {
			return nil, Fail(at + " 必须是 true / false 或表达式")
		}
		return x, nil
	}
	return nil, Fail(at + " 必须是 true / false 或表达式")
}

// defaultStepName：不写 name 时 Actions 页面显示的步骤名——Run + 脚本第一行
func defaultStepName(run string) string {
	first := ""
	for _, line := range strings.Split(run, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			first = t
			break
		}
	}
	return strings.TrimSpace("Run " + clipRunes(first, 70))
}

// insideWorkspace：工作目录内的相对路径——不越界、不用反斜杠；"." 允许
func insideWorkspace(value string) bool {
	if value == "" || strings.ContainsRune(value, 0) || strings.Contains(value, "\\") ||
		strings.HasPrefix(value, "/") || windowsDriveRe.MatchString(value) {
		return false
	}
	norm := path.Clean(value)
	return norm != ".." && !strings.HasPrefix(norm, "../") && !strings.HasPrefix(norm, "/")
}

// jobSource 是控制面给的源码说明（PROTOCOL §3.15 的 payload.job.source）：内置 actions/checkout 只认它。
type jobSource struct {
	available  bool
	repository string // owner/name
	ref, sha   string
}

// parseJobSource：没写 / 不是对象 = 控制面没有提供源码；写了但类型不对按没有处理（不猜）。
func parseJobSource(v any) *jobSource {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	s := &jobSource{}
	s.available, _ = m["available"].(bool)
	s.repository, _ = m["repository"].(string)
	s.ref, _ = m["ref"].(string)
	s.sha, _ = m["sha"].(string)
	return s
}

func parseActionsStep(s any, i int) (*actionsStep, error) {
	at := fmt.Sprintf("job.steps[%d]", i)
	m, ok := s.(map[string]any)
	if !ok {
		return nil, Fail(at + " 必须是对象")
	}
	return parseStepFields(m, at, fmt.Sprintf("steps[%d]", i+1), i+1, fmt.Sprintf("%02d", i+1))
}

// parseStepFields 把一个步骤的字段读出来（作业里的步骤与复合动作里的子步骤共用）。
// at 是载荷里的位置（job.steps[0]），where 是报错里给用户看的位置（steps[1]），number 是它归属的结果文件步骤号，
// fileTag 见 actionsStep.fileTag。
func parseStepFields(m map[string]any, at, where string, number int, fileTag string) (*actionsStep, error) {
	uses, err := optionalText(m["uses"], at+".uses")
	if err != nil {
		return nil, err
	}
	run := ""
	if v, present := m["run"]; present {
		s, isStr := v.(string)
		if !isStr {
			return nil, Fail(at + ".run 必须是字符串")
		}
		run = s
	}
	if uses == "" && strings.TrimSpace(run) == "" {
		return nil, Fail(at + " 必须有 run 或 uses 之一")
	}
	if uses != "" && strings.TrimSpace(run) != "" {
		return nil, Fail(at + " 的 run 与 uses 只能写一个")
	}
	if utf16Len(run) > actionsMaxScript {
		return nil, Fail(fmt.Sprintf("%s.run 超过 %d 字符", at, actionsMaxScript))
	}
	with, err := scalarMap(m["with"], at+".with")
	if err != nil {
		return nil, err
	}
	if uses == "" && m["with"] != nil {
		return nil, Fail(at + ".with：只有 uses 的步骤才能写 with")
	}
	for k := range with {
		if !actionInputNameRe.MatchString(k) {
			return nil, Fail(fmt.Sprintf("%s.with.%s：输入名只能以字母或 _ 开头，由字母、数字、-、_ 组成", at, k))
		}
	}
	var timeout time.Duration
	var timeoutRaw any
	if tm, present := m["timeout-minutes"]; present && tm != nil {
		if s, isStr := tm.(string); isStr {
			if strings.TrimSpace(s) == "" {
				return nil, Fail(at + ".timeout-minutes 必须是数字（分钟）或表达式")
			}
			timeoutRaw = s
		} else {
			f, isNum := isPositiveNumber(tm)
			if !isNum {
				return nil, Fail(at + ".timeout-minutes 必须是正数（分钟）")
			}
			if timeout, err = secondsToDuration(f*60, at+".timeout-minutes"); err != nil {
				return nil, err
			}
		}
	}
	id, err := optionalText(m["id"], at+".id")
	if err != nil {
		return nil, err
	}
	shell, err := optionalText(m["shell"], at+".shell")
	if err != nil {
		return nil, err
	}
	env, err := scalarMap(m["env"], at+".env")
	if err != nil {
		return nil, err
	}
	wd, err := optionalText(m["working-directory"], at+".working-directory")
	if err != nil {
		return nil, err
	}
	cond, err := parseCondition(m["if"], at+".if")
	if err != nil {
		return nil, err
	}
	coe, err := parseCondition(m["continue-on-error"], at+".continue-on-error")
	if err != nil {
		return nil, err
	}
	name := ""
	if n, isStr := m["name"].(string); isStr {
		name = strings.TrimSpace(n)
	}
	// 不写 name：脚本步骤显示「Run + 脚本第一行」，uses 步骤显示「Run + uses 的写法」（同 Actions 页面）
	defaultName := defaultStepName(run)
	if uses != "" {
		defaultName = clipRunes("Run "+uses, 300)
	}
	return &actionsStep{number: number, id: id, name: name, defaultName: defaultName, run: run, uses: uses, with: with,
		where: where, fileTag: fileTag,
		shell: shell, env: env, workingDir: wd, condition: cond, continueOn: coe, timeout: timeout, timeoutRaw: timeoutRaw}, nil
}

// actionInputNameRe：with 的键 / 动作 inputs 的名字（GitHub 文档「Metadata syntax for GitHub Actions」：
// inputs.<input_id> 以字母或 _ 开头，只能含字母数字、-、_）。
var actionInputNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// parseActionsJob：载荷 → 作业。形状不对（控制面的 bug）返回任务级失败；内容里本阶段不执行的写法由 preflightProblem 判。
func parseActionsJob(payload map[string]any) (*actionsJob, error) {
	if typ, _ := payload["type"].(string); typ != actionsType {
		return nil, Fail(fmt.Sprintf("ci.actions 执行器收到 %v 任务", payload["type"]))
	}
	job, ok := payload["job"].(map[string]any)
	if !ok {
		return nil, Fail("payload.job 必须是对象")
	}
	id, ok := job["id"].(string)
	if !ok || id == "" || utf16Len(id) > 200 {
		return nil, Fail("job.id 必须是 1..200 字符的字符串")
	}
	rawSteps, ok := job["steps"].([]any)
	if !ok || len(rawSteps) == 0 || len(rawSteps) > actionsMaxSteps {
		return nil, Fail(fmt.Sprintf("job.steps 必须是 1..%d 个步骤的数组", actionsMaxSteps))
	}
	timeout := actionsDefaultWait
	if v, present := job["timeout_sec"]; present && v != nil {
		f, isNum := isPositiveNumber(v)
		if !isNum {
			return nil, Fail("job.timeout_sec 必须是正数")
		}
		var err error
		if timeout, err = secondsToDuration(f, "job.timeout_sec"); err != nil {
			return nil, err
		}
	}
	runDefaults := map[string]any{}
	if d, ok := job["defaults"].(map[string]any); ok {
		if r, ok := d["run"].(map[string]any); ok {
			runDefaults = r
		}
	}
	defaultShell, err := optionalText(runDefaults["shell"], "job.defaults.run.shell")
	if err != nil {
		return nil, err
	}
	defaultWD, err := optionalText(runDefaults["working-directory"], "job.defaults.run.working-directory")
	if err != nil {
		return nil, err
	}
	resultPath := actionsDefaultPath
	if art, present := job["artifact"]; present && art != nil {
		am, ok := art.(map[string]any)
		if !ok {
			return nil, Fail("job.artifact 必须是对象")
		}
		if v, present := am["path"]; present {
			if resultPath, err = coerceScalar(v, "job.artifact.path"); err != nil {
				return nil, err
			}
		}
	}
	if !insideWorkspace(resultPath) || path.Clean(resultPath) == "." {
		return nil, Fail("job.artifact.path 必须是工作目录内的相对文件路径：" + resultPath)
	}
	name := id
	if n, ok := job["name"].(string); ok && strings.TrimSpace(n) != "" {
		name = clipRunes(strings.TrimSpace(n), 300)
	}
	env, err := scalarMap(job["env"], "job.env")
	if err != nil {
		return nil, err
	}
	outputs, err := scalarMap(job["outputs"], "job.outputs")
	if err != nil {
		return nil, err
	}
	steps := make([]*actionsStep, 0, len(rawSteps))
	for i, s := range rawSteps {
		st, err := parseActionsStep(s, i)
		if err != nil {
			return nil, err
		}
		steps = append(steps, st)
	}
	baseURL, err := optionalText(job["actions_base_url"], "job.actions_base_url")
	if err != nil {
		return nil, err
	}
	container, err := parseJobContainer(job["container"], "job.container")
	if err != nil {
		return nil, err
	}
	services, err := parseJobServices(job["services"], "job.services")
	if err != nil {
		return nil, err
	}
	environment, err := parseJobEnvironment(job["environment"], "job.environment")
	if err != nil {
		return nil, err
	}
	aliases, err := parseSecretAliases(job["secret_aliases"])
	if err != nil {
		return nil, err
	}
	calledID, err := optionalText(job["called_job_id"], "job.called_job_id")
	if err != nil {
		return nil, err
	}
	if utf16Len(calledID) > 200 {
		return nil, Fail("job.called_job_id 必须是 1..200 字符的字符串")
	}
	return &actionsJob{id: id, name: name, env: env, outputs: outputs, defaultShell: defaultShell,
		defaultWorkingDir: defaultWD, timeout: timeout, steps: steps, resultPath: path.Clean(resultPath),
		matrix: objectOf(job["matrix"]), context: objectOf(job["context"]),
		source: parseJobSource(job["source"]), actionsBaseURL: strings.TrimSpace(baseURL),
		container: container, services: services, environment: environment, secretAliases: aliases,
		calledID: strings.TrimSpace(calledID)}, nil
}

// preflightProblem：作业内容里本阶段不执行 / 不合法的写法——有就一步不跑。
// 返回结果文件里的 error（"unsupported: " 之后是本阶段不执行的写法；其余是写错的），没有问题返回空串。
// 表达式在这里按位置静态校验（语法、函数、这个位置能看到的上下文根、这个位置能不能用状态函数与 hashFiles）；求值之后
// 才知道的问题（求出来的 working-directory 越界、shell 是 cmd……）不在这里拦，算那一步的失败。
func preflightProblem(job *actionsJob) string {
	var unsupported, invalid []string
	// add 记下一个位置的表达式写错的地方（problem 空串 = 这个位置没问题）
	add := func(at, problem string) {
		if problem != "" {
			invalid = append(invalid, fmt.Sprintf("%s（%s）", at, problem))
		}
	}
	hasExpr := func(s string) bool { return strings.Contains(s, actionsExpr) }
	checkEnv := func(env map[string]string, at string, check exprCheck) {
		for _, k := range sortedKeys(env) {
			switch {
			case strings.HasPrefix(k, "OHPCD_"):
				invalid = append(invalid, fmt.Sprintf("%s.%s：OHPCD_ 前缀是 Runner 保留的，不能覆盖", at, k))
			case !envKeyRe.MatchString(k):
				invalid = append(invalid, fmt.Sprintf("%s.%s：环境变量名只能由字母、数字、下划线组成，且不以数字开头", at, k))
			default:
				add(at+"."+k, check.template(env[k]))
			}
		}
	}
	checkShell := func(shell, at string, check exprCheck) {
		if shell == "" {
			return
		}
		switch {
		case hasExpr(shell):
			add(at, check.template(shell))
		case strings.EqualFold(strings.TrimSpace(shell), "cmd"):
			unsupported = append(unsupported, at+"（cmd shell 本阶段不支持）")
		default:
			if _, ok := shellTemplateFor(shell, false); !ok {
				invalid = append(invalid, fmt.Sprintf("%s：自定义 shell 必须包含 {0}（脚本路径的位置）：%s", at, shell))
			}
		}
	}
	checkDir := func(dir, at string, check exprCheck) {
		if dir == "" {
			return
		}
		if hasExpr(dir) {
			add(at, check.template(dir))
		} else if !insideWorkspace(dir) {
			invalid = append(invalid, fmt.Sprintf("%s：必须是工作目录内的相对路径（不越界、不用反斜杠）：%s", at, dir))
		}
	}
	// 作业 env、defaults.run、作业 outputs、uses 这几个位置不许用 hashFiles()（同 GitHub 的上下文可用性；写了就是写错）
	jobEnv := exprCheck{roots: rootsJobEnv, noHashFiles: true}
	defaults := exprCheck{roots: rootsDefaults, noHashFiles: true}
	outputs := exprCheck{roots: rootsStep, noHashFiles: true}
	step, cond := exprCheck{roots: rootsStep}, exprCheck{roots: rootsCond, statusOK: true}
	uses := exprCheck{roots: rootsCond, noHashFiles: true}

	checkEnv(job.env, "env", jobEnv)
	for _, k := range sortedKeys(job.outputs) {
		add("outputs."+k, outputs.template(job.outputs[k]))
	}
	if p := actionsBaseURLProblem(job.actionsBaseURL); p != "" {
		invalid = append(invalid, p)
	}
	checkShell(job.defaultShell, "defaults.run.shell", defaults)
	checkDir(job.defaultWorkingDir, "defaults.run.working-directory", defaults)
	for _, s := range job.steps {
		at := fmt.Sprintf("steps[%d]", s.number)
		if s.uses != "" {
			// uses 的写法与内置 checkout 的字面量输入在这里判；其余（带表达式的值、动作自己的 action.yml）用到时再判
			u, inv := usesPreflight(s, at, job.jobToken)
			unsupported, invalid = append(unsupported, u...), append(invalid, inv...)
			if hasExpr(s.uses) {
				add(at+".uses", uses.template(s.uses)) // uses 里不能引用 secrets（if 也一样）
			}
		}
		for _, k := range sortedKeys(s.with) {
			add(at+".with."+k, step.template(s.with[k]))
		}
		if s.condition != nil {
			add(at+".if", cond.cond(s.condition))
		}
		if s.continueOn != nil {
			add(at+".continue-on-error", step.cond(s.continueOn))
		}
		if s.timeoutRaw != nil {
			add(at+".timeout-minutes", step.cond(s.timeoutRaw))
		}
		if s.name != "" {
			add(at+".name", step.template(s.name))
		}
		add(at+".run", step.template(s.run))
		checkShell(s.shell, at+".shell", step)
		checkEnv(s.env, at+".env", step)
		checkDir(s.workingDir, at+".working-directory", step)
	}
	// 作业容器必须写镜像；服务容器的 image 可以是空字符串（= 这个服务不启动），不算写错
	if job.container != nil && job.container.image == "" {
		invalid = append(invalid, "job.container.image：不能为空")
	}
	// 作业环境：名字必须有。环境名里能写表达式（控制面在派任务之前求它）；environment.url 是运行时求的，
	// 能看到的上下文同作业的 outputs（env / steps / job / runner……），两个位置都不能引用 secrets、不能用 hashFiles()
	if job.environment != nil {
		envName := exprCheck{roots: withoutRoot(rootsJobEnv, "secrets"), noHashFiles: true}
		if job.environment.name == "" {
			invalid = append(invalid, "job.environment：环境名不能为空")
		} else {
			add("job.environment", envName.template(job.environment.name))
		}
		if job.environment.url != "" {
			add("job.environment.url", exprCheck{roots: rootsCond, noHashFiles: true}.template(job.environment.url))
		}
	}
	parts := []string{}
	if len(unsupported) > 0 {
		parts = append(parts, "unsupported: "+strings.Join(unsupported, "；"))
	}
	if len(invalid) > 0 {
		parts = append(parts, strings.Join(invalid, "；"))
	}
	if len(parts) == 0 {
		return ""
	}
	return clipRunes(strings.Join(parts, "；"), actionsMaxError)
}

/* ───────── 结果文件 ───────── */

// jobResult 是结果文件（= 产物；/result 的 result_summary.result 是它的内容原样）。
// 字段顺序就是文件里的键顺序，不要调整（测试逐字比对整个文件）。
type jobResult struct {
	Conclusion string       `json:"conclusion"`
	Steps      []stepResult `json:"steps"`
	// Annotations 是这个作业的注解（没有就不出现这一项）；AnnotationsDropped 是超出上限（或结果文件的预算）没记下的条数
	Annotations        []annotation      `json:"annotations,omitempty"`
	AnnotationsDropped int               `json:"annotations_dropped,omitempty"`
	Outputs            map[string]string `json:"outputs"`
	Summary            *string           `json:"summary,omitempty"`
	Error              *string           `json:"error"`
	// 作业声明了环境（job.environment，PROTOCOL §3.13「作业环境」）时才有这两项：环境名；部署地址（写了 url 且求出来不是空串才有）
	Environment    string `json:"environment,omitempty"`
	EnvironmentURL string `json:"environment_url,omitempty"`
}

// annotation 是一条注解：工作流命令 ::error:: / ::warning:: / ::notice::，问题匹配器的一次命中，或者 Runner 自己在一步上记下的
// 说明（同 actions/runner 把这些都记成 Issue、挂在出现它的那一步上）。path / start_line / end_line / start_column /
// end_column / annotation_level / message / title 与 GitHub 检查结果里注解的字段一致，等级也是那边的取值
// （notice / warning / failure）；step / source / code 是另加的。
type annotation struct {
	Level       string `json:"annotation_level"`
	Message     string `json:"message"`
	Path        string `json:"path,omitempty"`
	StartLine   *int   `json:"start_line,omitempty"`
	EndLine     *int   `json:"end_line,omitempty"`
	StartColumn *int   `json:"start_column,omitempty"`
	EndColumn   *int   `json:"end_column,omitempty"`
	Title       string `json:"title,omitempty"`
	Code        string `json:"code,omitempty"`
	Step        int    `json:"step"`   // 出在哪一步（步骤序号）
	Source      string `json:"source"` // command：工作流命令；matcher：问题匹配器命中；runner：Runner 自己记的
}

type stepResult struct {
	Number      int      `json:"number"`
	Name        string   `json:"name"`
	ID          *string  `json:"id,omitempty"`
	Outcome     string   `json:"outcome"`    // 这一步本身的结果（continue-on-error 之前）
	Conclusion  string   `json:"conclusion"` // continue-on-error 之后的结论
	StartedAt   *string  `json:"started_at"`
	CompletedAt *string  `json:"completed_at"`
	ExitCode    *int     `json:"exit_code"`
	Error       string   `json:"error,omitempty"`
	DurationMs  *int64   `json:"duration_ms,omitempty"`
	StdoutTail  *string  `json:"stdout_tail,omitempty"`
	StderrTail  *string  `json:"stderr_tail,omitempty"`
	Notes       []string `json:"notes,omitempty"` // 不影响结论的提醒
}

// marshalJSON 不转义 HTML 字符（与 JSON.stringify 一致）；indent 非空时缩进；结尾带一个换行（正好是结果文件要的）。
func marshalJSON(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent != "" {
		enc.SetIndent("", indent)
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// compactSize 是结果文件的紧凑字节数——控制面入库存的是紧凑形态，预算按它算。
func compactSize(doc *jobResult) int {
	b, err := marshalJSON(doc, "")
	if err != nil {
		return 0
	}
	return len(bytes.TrimSuffix(b, []byte("\n")))
}

// fitResult：结果文件整体不超过预算——先丢 stdout 尾巴，再丢 stderr 尾巴，再丢作业摘要和提醒，再把注解的文字截短、
// 从最后一条往前丢；步骤结论与退出码永远保留。
func fitResult(doc *jobResult) {
	if compactSize(doc) <= actionsResultBudget {
		return
	}
	for i := range doc.Steps {
		doc.Steps[i].StdoutTail = nil
	}
	if compactSize(doc) <= actionsResultBudget {
		return
	}
	for i := range doc.Steps {
		doc.Steps[i].StderrTail = nil
	}
	if compactSize(doc) <= actionsResultBudget {
		return
	}
	doc.Summary = nil
	for i := range doc.Steps {
		doc.Steps[i].Notes = nil
	}
	if compactSize(doc) <= actionsResultBudget {
		return
	}
	for i := range doc.Annotations {
		a := &doc.Annotations[i]
		a.Message, a.Title, a.Path, a.Code = clipRunes(a.Message, maxAnnotationText), clipRunes(a.Title, maxAnnotationText),
			clipRunes(a.Path, maxAnnotationText), clipRunes(a.Code, maxAnnotationText)
	}
	for compactSize(doc) > actionsResultBudget && len(doc.Annotations) > 0 {
		doc.Annotations = doc.Annotations[:len(doc.Annotations)-1] // 丢最后一条
		doc.AnnotationsDropped++
	}
	if compactSize(doc) <= actionsResultBudget {
		return
	}
	// 还超（只有 outputs 特别大才会到这一步）：值截短，键保留
	for k, v := range doc.Outputs {
		doc.Outputs[k] = clipRunes(v, 512)
	}
}

// tailText 取字节的尾部当文本（步骤输出只保留末尾若干字节）；坏 UTF-8 按解码器的规矩替换。
func tailText(b []byte) string {
	if len(b) > actionsTailBytes {
		b = b[len(b)-actionsTailBytes:]
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

// nowISO 与 JS 的 Date.toISOString() 同形：UTC、毫秒精度。
func nowISO() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func strPtr(s string) *string { return &s }

// describeDuration：整小时 / 整分钟写成「N 小时 / N 分钟」，否则「N 秒」。
func describeDuration(d time.Duration) string {
	ms := float64(d) / float64(time.Millisecond)
	switch {
	case math.Mod(ms, 3_600_000) == 0:
		return jsNumber(ms/3_600_000) + " 小时"
	case math.Mod(ms, 60_000) == 0:
		return jsNumber(ms/60_000) + " 分钟"
	}
	return jsNumber(math.Round(ms/1000)) + " 秒"
}

// clipNotes：每条截短，至多 actionsMaxNotes 条。
func clipNotes(notes []string) []string {
	if len(notes) == 0 {
		return nil
	}
	if len(notes) > actionsMaxNotes {
		notes = notes[:actionsMaxNotes]
	}
	out := make([]string, len(notes))
	for i, n := range notes {
		out[i] = clipRunes(n, actionsNoteWidth)
	}
	return out
}

// maskedNotes：每条先打码再截短（求值出来的值可能出现在提醒里；密钥正好跨在截断点上时会留下半截），至多 actionsMaxNotes 条。
// 步骤都跑完之后收尾处还会整体打码一次：后面步骤里 ::add-mask:: 登记的值也要挡住前面步骤的提醒。
func (r *actionsRun) maskedNotes(notes []string) []string {
	if len(notes) == 0 {
		return nil
	}
	masked := make([]string, len(notes))
	for i, n := range notes {
		masked[i] = string(r.mask.mask([]byte(n)))
	}
	return clipNotes(masked)
}

/* ───────── 环境变量 ───────── */

// mergeEnv 把几层 "K=V" 合成一份：后面的层覆盖前面的同名项（右优先）。
func mergeEnv(layers ...[]string) []string {
	var out []string
	index := map[string]int{}
	for _, layer := range layers {
		for _, kv := range layer {
			k, _, _ := strings.Cut(kv, "=")
			if i, ok := index[k]; ok {
				out[i] = kv
			} else {
				index[k] = len(out)
				out = append(out, kv)
			}
		}
	}
	return out
}

func envList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, k := range sortedKeys(m) {
		out = append(out, k+"="+m[k])
	}
	return out
}

func getEnv(list []string, key string) string {
	v := ""
	for _, kv := range list {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

// envSize 是进程环境的字节合计（名字 + 值）；exec 的参数区有上限，超了进程起不来。
func envSize(list []string) int {
	n := 0
	for _, kv := range list {
		n += len(kv) + 1
	}
	return n
}

// prependPath 把 GITHUB_PATH 累积的目录接到 PATH 最前面：后加的更靠前（同 actions/runner 的 Handler.AddPrependPathToEnvironment）。
// adds 就是拼进 PATH 的顺序（pathList.front：最后收下的在最前，作废的位置去掉）。
func prependPath(env []string, adds []string) []string {
	if len(adds) == 0 {
		return env
	}
	sep := string(os.PathListSeparator)
	return mergeEnv(env, []string{"PATH=" + strings.Join(adds, sep) + sep + getEnv(env, "PATH")})
}

// actionsPathMaxEntries：整个作业经 GITHUB_PATH（和不安全的 ::add-path:: 命令）累计收下的目录至多这么多条（自定的上限，
// 与 GITHUB_PATH 的 1 MiB 文件上限一起，免得 PATH 无限长）。
const actionsPathMaxEntries = 1000

// pathList 是 GITHUB_PATH 累积的目录。规则同 actions/runner 的 PrependPath：同一个目录只算一次（Windows 上不分大小写）、
// 以最后一次为准，拼 PATH 时最后收下的排在最前。
//
// 每一条都是常数代价：旧的那一次只是作废（位置上留空串），不挪动别的条目，也不逐个比较——早先的做法是每收一条都把已收下的
// 从头比一遍，一份 1 MiB 的 GITHUB_PATH 就要让 Runner 花上几分钟。作废的位置攒得比在用的还多时才整理一次（compact）。
// 整个作业至多 actionsPathMaxEntries 条（在用的算，作废的不算）。
type pathList struct {
	dirs  []string       // 按收下的先后；作废的位置是空串
	index map[string]int // 目录（不分大小写时按小写记）→ 在 dirs 里的位置
	holes int            // dirs 里作废的位置数
}

// add 记下一个目录（fold：比较时不分大小写，Windows 上用）。目录已经在册的总是可以：旧的那一次作废，新的排在最后。
// 新目录让在用的条数超过上限时不收，返回 false。
func (p *pathList) add(dir string, fold bool) bool {
	key := pathKey(dir, fold)
	if p.index == nil {
		p.index = map[string]int{}
	}
	if i, ok := p.index[key]; ok {
		p.dirs[i] = ""
		p.holes++
	} else if len(p.index) >= actionsPathMaxEntries {
		return false
	}
	p.index[key] = len(p.dirs)
	p.dirs = append(p.dirs, dir)
	if p.holes > len(p.index) {
		p.compact(fold)
	}
	return true
}

// fullFor：dir 还不在册、在册的条数已经到了上限（再收它就超限）。
func (p *pathList) fullFor(dir string, fold bool) bool {
	_, live := p.index[pathKey(dir, fold)]
	return !live && len(p.index) >= actionsPathMaxEntries
}

// front 是拼进 PATH 的顺序：最后收下的在最前，作废的位置去掉。
func (p *pathList) front() []string {
	out := make([]string, 0, len(p.index))
	for i := len(p.dirs) - 1; i >= 0; i-- {
		if p.dirs[i] != "" {
			out = append(out, p.dirs[i])
		}
	}
	return out
}

// clone 复制一份：applyFiles 先在复制品上把一份 GITHUB_PATH 试收一遍，超限时原样丢弃。
func (p *pathList) clone() pathList {
	c := pathList{dirs: append([]string(nil), p.dirs...), index: make(map[string]int, len(p.index)), holes: p.holes}
	for k, v := range p.index {
		c.index[k] = v
	}
	return c
}

// compact 去掉作废的位置（位置的编号变了，索引重建）。只在作废的比在用的多时做，摊下来每一条仍是常数代价。
func (p *pathList) compact(fold bool) {
	keep := p.dirs[:0]
	for _, dir := range p.dirs {
		if dir == "" {
			continue
		}
		p.index[pathKey(dir, fold)] = len(keep)
		keep = append(keep, dir)
	}
	p.dirs, p.holes = keep, 0
}

func pathKey(dir string, fold bool) string {
	if fold {
		return strings.ToLower(dir)
	}
	return dir
}

// reservedEnv：GITHUB_* / RUNNER_* 不能覆盖（GitHub 的赋值被忽略）；nodeOptions 只对 GITHUB_ENV 生效。
// 返回被忽略的原因（空 = 不忽略）。
func reservedEnv(key string, nodeOptions bool) string {
	upper := strings.ToUpper(key)
	switch {
	case strings.HasPrefix(upper, "GITHUB_") || strings.HasPrefix(upper, "RUNNER_"):
		return key + " 被忽略：GITHUB_* / RUNNER_* 不能覆盖"
	case nodeOptions && upper == "NODE_OPTIONS":
		return key + " 被忽略：NODE_OPTIONS 不能经 GITHUB_ENV 设置"
	}
	return ""
}

/* ───────── 执行 ───────── */

func (e *CIActions) Run(c *Context) (*Outcome, error) {
	job, err := parseActionsJob(c.Task.Payload)
	if err != nil {
		return nil, err
	}
	tok := c.GitHubToken // 作业令牌（GitHub 任务来源才有，见 Context.GitHubToken）；没有就是空串
	job.jobToken = tok
	// 仓库密钥（PROTOCOL §3.13「secrets 上下文」）：每个值都登记打码。作业日志里的输出到了就打码，
	// 结果文件里的输出尾段与摘要在写进去之前打码（execute 里另有一份登记的是同一批值）。
	mask := &masker{}
	for _, v := range c.Secrets {
		mask.Add(v)
	}
	// 作业令牌与随作业消息下发的掩码提示（GitHub 任务来源）同样登记
	for _, v := range append([]string{c.GitHubToken}, c.Masks...) {
		mask.Add(v)
	}
	// 正则形式的掩码提示：编不过（反向引用、环视这些写法）或者到了条数、长度上限的不生效——写进运行记录，不悄悄放过
	if len(c.RegexMasks) > 0 {
		missed := 0
		for _, pattern := range c.RegexMasks {
			if !mask.AddRegex(pattern) {
				missed++
			}
		}
		if missed > 0 {
			c.Log.Warn("有些正则形式的掩码提示没有生效：匹配不到的内容不会在日志里打码。这个工位的正则不支持反向引用与环视，"+
				"条数与长度也有上限", "total", len(c.RegexMasks), "not_applied", missed)
		}
	}
	// 作业日志（PROTOCOL §3.14）尽力而为：建不出来、写不进去都不影响作业的结论——只是没有日志，
	// 原因随 Outcome.JobLog 带给任务层，由它写进收尾进度
	// 建不出来时 lg 也不是空的：它不写文件，只把步骤事件转给步骤观察者（Context.Steps）
	lg, logErr := newJobLog(c.Dir, c.Task.TaskID, job.name, len(job.steps), e.logMaxBytes, c.Steps)
	if logErr != nil {
		c.Log.Warn("作业日志建不出来，这个作业不带日志", "task_id", c.Task.TaskID, "error", logErr.Error())
	}
	// 宿主通道（Context.Live）：步骤的开始、结束与输出到了就交给它，不随作业日志的成败与攒批走。
	// 建日志时 Set up job 已经开始，它的开始事件由 setLive 补交
	lg.setLive(c.Live)
	lg.setMasker(mask)
	defer lg.discard() // 没走到收尾就返回（出错、被中止）：把文件放掉
	doc := &jobResult{Conclusion: "success", Steps: []stepResult{}, Outputs: map[string]string{}}
	problem := preflightProblem(job)
	if problem == "" {
		// 作业容器 / 服务容器（ciactions_container.go）：这台工位执行不了的，同样败在 Set up job 这一步
		problem = containerRuntimeProblem(job, e.runtimeLookup())
	}
	if problem != "" {
		doc.Conclusion, doc.Error = "failure", &problem
		// 预检就是 Set up job 这一段：它失败了，步骤一个不跑
		lg.setupFailed()
		lg.setupEnd()
		lg.completeStart()
		if err := c.Report(c.Ctx, map[string]any{"job": job.id, "state": "preflight_failed", "error": problem}); err != nil {
			return nil, err
		}
	} else if err := e.execute(c, job, doc, lg, mask); err != nil {
		return nil, err
	}
	var jobLog *JobLog
	if logErr == nil {
		if jobLog, logErr = lg.finish(); logErr != nil {
			c.Log.Warn("作业日志没写成，这个作业不带日志", "task_id", c.Task.TaskID, "error", logErr.Error())
		}
	}
	if logErr != nil {
		jobLog = &JobLog{WriteError: "作业日志没写成：" + logErr.Error()}
	}
	file, err := marshalJSON(doc, "  ")
	if err != nil {
		return nil, Infra("结果文件序列化失败：" + err.Error())
	}
	if taskDirMoved(c.Dir) {
		// 作业把任务目录移走了（被取消、超时结束的那一步之后没有再经它读写的机会发现）：结果文件与作业日志都放不回原处，
		// 不顺着链接往别处写，也不记成基础设施错误（会被反复重排）
		return nil, Fail(taskDirMovedMsg)
	}
	if err := writeTaskFile(c.Dir, job.resultPath, file); err != nil {
		return nil, taskFileFailure(c.Dir, err, fmt.Sprintf("结果文件写不出（%s）", job.resultPath))
	}
	// result_summary.result 是结果文件的内容原样：从文件字节解析回来，不另抄一份
	result := map[string]any{}
	if err := json.Unmarshal(file, &result); err != nil {
		return nil, Infra("结果文件解析失败：" + err.Error())
	}
	return &Outcome{Result: result, ArtifactPath: job.resultPath, Conclusion: doc.Conclusion, JobLog: jobLog,
		Cost: map[string]any{"token_in": 0, "token_out": 0, "money": 0}}, nil
}

// setJobError 记作业级说明：只记第一个硬失败的原因。
const (
	// JobErrorCancelled 是作业被取消时结果文件里的 error。
	JobErrorCancelled = "操作已被取消"

	// NoteCancelled 是被取消终止的那一步，Runner 自己在日志里留的一句（同 actions/runner 的写法）；它同时是一条说明。
	NoteCancelled = "The operation was canceled."

	// NoteExitCode 是进程以非零的退出码结束的那一步，Runner 自己在日志里留的一句的写法（同 actions/runner）；它同时是一条说明。
	NoteExitCode = "Process completed with exit code %d."

	// NoteStepTimeout 是这一步自己的 timeout-minutes 到了的时候，Runner 在这一步的日志里留的一句的写法（同 actions/runner 的
	// StepsRunner）；它同时是一条说明。第二个占位是上限的分钟数，写成不带多余的零的小数。
	NoteStepTimeout = "The action '%s' has timed out after %s minutes."
)

// stepTimeoutNote 是这一步自己的上限到了时留的那一句（NoteStepTimeout）。
func stepTimeoutNote(display string, limit time.Duration) string {
	return fmt.Sprintf(NoteStepTimeout, display, minutesNumber(float64(limit)/float64(time.Minute)))
}

// minutesNumber 把分钟数写成文字：不留多余的零，小数点后最多九位（再往后的差别只是时长按纳秒截断带来的）。
func minutesNumber(f float64) string {
	return strconv.FormatFloat(math.Round(f*1e9)/1e9, 'f', -1, 64)
}

func setJobError(doc *jobResult, msg string) {
	if doc.Error == nil {
		doc.Error = strPtr(clipRunes(msg, actionsMaxError))
	}
}

// JobErrorStepExitCode：作业级的 error 是不是「步骤 N（…）以退出码 X 失败」（setJobError 在进程以非零的退出码结束时的写法）。
// 是的话给出 X。这种失败那一步的日志里已经有 NoteExitCode 那一句，按 GitHub 的习惯作业级不再另记一条。
func JobErrorStepExitCode(why string) (int, bool) {
	const head, sep, tail = "步骤 ", "以退出码 ", " 失败"
	if !strings.HasPrefix(why, head) || !strings.HasSuffix(why, tail) {
		return 0, false
	}
	i := strings.LastIndex(why, sep)
	if i < 0 || i+len(sep) > len(why)-len(tail) { // 「以退出码」与「失败」之间没有东西（两个词共用一个空格）
		return 0, false
	}
	code, err := strconv.Atoi(why[i+len(sep) : len(why)-len(tail)])
	if err != nil {
		return 0, false
	}
	return code, true
}

// JobErrorStepTimeout：作业级的 error 是不是「步骤 N（…）超时（上限 …）」（setJobError 在这一步自己的 timeout-minutes 到了时的写法）。
// 是的话给出这一步的展示名与上限的分钟数（写成文字，同 NoteStepTimeout 的写法）。这种失败那一步的日志里已经有 NoteStepTimeout
// 那一句，按 GitHub 的习惯作业级不再另记一条。
func JobErrorStepTimeout(why string) (name, minutes string, ok bool) {
	const head, open, sep, tail = "步骤 ", "（", "）超时（上限 ", "）"
	if !strings.HasPrefix(why, head) || !strings.HasSuffix(why, tail) {
		return "", "", false
	}
	i := strings.LastIndex(why, sep)
	if i < 0 {
		return "", "", false
	}
	rest := why[len(head):i] // 「序号（展示名」
	j := strings.Index(rest, open)
	if j < 0 {
		return "", "", false
	}
	if _, err := strconv.Atoi(rest[:j]); err != nil {
		return "", "", false
	}
	if minutes, ok = minutesText(why[i+len(sep) : len(why)-len(tail)]); !ok {
		return "", "", false
	}
	return rest[j+len(open):], minutes, true
}

// minutesText 把 describeDuration 的写法（「N 小时」「N 分钟」「N 秒」）换成分钟数，写成不带多余的零的小数。
func minutesText(d string) (string, bool) {
	number, unit, found := strings.Cut(d, " ")
	f, err := strconv.ParseFloat(number, 64)
	if !found || err != nil {
		return "", false
	}
	switch unit {
	case "小时":
		f *= 60
	case "分钟":
	case "秒":
		f /= 60
	default:
		return "", false
	}
	return minutesNumber(f), true
}

// IsStepTimeoutNote：这条说明是不是「某一步自己的 timeout-minutes 到了」的那一句（NoteStepTimeout 的写法）。
func IsStepTimeoutNote(message string) bool {
	return strings.HasPrefix(message, "The action '") && strings.HasSuffix(message, " minutes.") &&
		strings.Contains(message, "' has timed out after ")
}

// execute 跑作业：初始化（作业 env、defaults.run、事件文件）→ 逐步 → outputs。
// 初始化阶段求值失败不是基础设施错误：同预检的形状（conclusion failure、steps 空、上报 preflight_failed），返回 nil。
// lg 是这个作业的日志（nil = 没有，见 PROTOCOL §3.14）：这里只管往里记，收尾（lg.finish）由 Run 做。
// mask 是这个作业的打码器（Run 建的，作业日志用的也是它）：结果文件里的输出尾段、摘要与作业级输出都经它，::add-mask:: 登记的值也在里面。
func (e *CIActions) execute(c *Context, job *actionsJob, doc *jobResult, lg *jobLog, mask *masker) error {
	r, problem, err := newActionsRun(c, job, e.windows)
	if err != nil {
		return err
	}
	r.mask = mask
	if problem != "" {
		// defaults.run.shell / working-directory 里可以引用密钥，求值出来的值会出现在这段说明里：先打码再截短
		// （这条返回路径不经过函数末尾那段打码），说明会原样进结果文件与进度上报
		problem = clipRunes(string(mask.mask([]byte(problem))), actionsMaxError)
		doc.Conclusion, doc.Error = "failure", &problem
		lg.setupFailed() // 作业败在 Set up job 这一步上
		lg.setupEnd()
		lg.completeStart()
		return c.Report(c.Ctx, map[string]any{"job": job.id, "state": "preflight_failed", "error": problem})
	}
	lg.setupEnd() // 初始化做完了：Set up job 这一段结束，步骤观察者要收到它的结束
	deadline := time.Now().Add(job.timeout)
	// 控制面请求取消（Context.Cancelled 关上）随时可能到——心跳在别的协程里收——所以每个步骤开始前、结束后各看一次取消通道。
	// 取消一到，作业的结论就以取消为准：不论此前有没有步骤失败，也不论取消到来的那一刻有没有步骤在跑
	markCancelled := func() {
		r.syncCancel()
		if r.cancelled {
			doc.Conclusion = "cancelled"
			setJobError(doc, JobErrorCancelled)
		}
	}
	for _, st := range job.steps {
		if c.Ctx.Err() != nil {
			return c.Ctx.Err()
		}
		markCancelled()
		// 没写 name 的步骤名是缺省的；写了的在真要跑的时候现求（跳过的步骤用原文，同 actions/runner）
		display := clipRunes(st.name, 300)
		if display == "" {
			display = st.defaultName
		}
		r.action = r.nextActionName(st) // GITHUB_ACTION / github.action：求步骤 env 之前就定下来（同 actions/runner）
		r.stepNumber = st.number        // 这一步的输出里出现的注解记在这一步名下（复合动作的子步骤也是）
		progress := func(state string) map[string]any {
			return map[string]any{"step": st.number, "steps_total": len(job.steps), "step_name": display, "state": state}
		}

		// 求值顺序同 actions/runner：先步骤 env，再 if。这两个求值失败是这一步的失败，而且不受 continue-on-error
		// 影响（那一步失败之后才求它，而这里连"那一步"都还没开始）。
		stepEnv, notes, problem := r.evalStepEnv(st)
		run := false
		if problem == "" {
			run, problem = r.evalCondition(st)
		}
		record := stepResult{Number: st.number, Name: display}
		if st.id != "" {
			record.ID = &st.id
		}
		if problem != "" {
			now := nowISO()
			record.Outcome, record.Conclusion, record.Error = "failure", "failure", problem
			record.StartedAt, record.CompletedAt, record.Notes = &now, &now, r.maskedNotes(notes)
			doc.Steps = append(doc.Steps, record)
			doc.Conclusion = "failure"
			r.recordStep(st, nil, "failure", "failure")
			lg.stepStart(st.number, display, "")
			lg.stepEnd(&record)
			if err := c.Report(c.Ctx, progress("failure")); err != nil {
				return err
			}
			setJobError(doc, fmt.Sprintf("步骤 %d（%s）：%s", st.number, display, string(mask.mask([]byte(problem)))))
			continue
		}
		if !run {
			// 没起进程：起止时间与退出码都是 null
			record.Outcome, record.Conclusion, record.Notes = "skipped", "skipped", r.maskedNotes(notes)
			doc.Steps = append(doc.Steps, record)
			r.recordStep(st, nil, "skipped", "skipped")
			lg.stepStart(st.number, display, "")
			lg.stepEnd(&record)
			if err := c.Report(c.Ctx, progress("skipped")); err != nil {
				return err
			}
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			doc.Conclusion = "timed_out"
			setJobError(doc, "作业超时（上限 "+describeDuration(job.timeout)+"）：没有步骤在跑，后续步骤不再执行")
			break
		}
		display = r.displayName(st)
		progress = func(state string) map[string]any {
			return map[string]any{"step": st.number, "steps_total": len(job.steps), "step_name": display, "state": state}
		}
		record.Name = display
		files, err := r.prepareFiles(st.fileTag)
		if err != nil {
			return err
		}
		// 作业超时是硬上限：步骤自己的 timeout-minutes 再长也越不过它
		limit := remaining
		if d, note := r.stepTimeout(st); note != "" {
			notes = append(notes, note)
		} else if d > 0 && d < limit {
			limit = d
		}
		if err := c.Report(c.Ctx, progress("running")); err != nil {
			return err
		}
		startedAt := nowISO()
		// 日志里这一步从 shell 定下来那一刻开始记（runStep 回调）；没走到那儿就失败的，下面补上 start
		logOpen := false
		// 这一步的子进程与宿主侧准备都跑在 stepCtx 里：取消通道关上时它被取消，后端杀进程 / 下载中断
		r.beginStep()
		stepStart := time.Now()
		ran, err := e.runAny(c, r, st, stepEnv, files, limit, lg, func(shell string) {
			logOpen = true
			// shell 是求值出来的（可以引用密钥）：写进日志之前打码，与同一条记录里的步骤名一样
			lg.stepStart(st.number, display, string(r.mask.mask([]byte(stepShell(st, shell, e.windows)))))
		})
		// 先看这一步是不是被取消终止的（进程被杀，或者还没起进程就赶上了取消），再收掉 stepCtx；
		// 这一步因取消而报出来的错误不往上抛——取消不是中止，步骤照记、结果文件照写
		stepCancelled := r.stepCanceled() && (err != nil || ran.res == nil || ran.res.Aborted)
		r.endStep()
		markCancelled()
		res, startError := ran.res, ran.startError
		if err != nil && !stepCancelled {
			return err
		}
		if stepCancelled && res == nil {
			// 没起进程就被取消：按「被杀」记，耗时从这一步开始算
			res = &isolation.RunResult{Aborted: true, Code: -1, Duration: time.Since(stepStart)}
		}
		if res != nil && res.Aborted {
			// 租约丢失 / 工位关停：在跑的步骤被杀，中止原样往上抛——不记步骤、不报进度、不写结果文件（旧主不得回写）
			if err := c.Ctx.Err(); err != nil {
				return err
			}
			// 取消通道关上导致的被杀是「取消」：下面按取消记这一步，作业继续走后面的收尾步骤
			if !stepCancelled {
				return context.Canceled
			}
		}
		if !logOpen {
			lg.stepStart(st.number, display, "")
		}
		completedAt := nowISO()
		record.StartedAt, record.CompletedAt = &startedAt, &completedAt

		var (
			conclusion  string
			exitCode    *int
			stepErr     string // 空 = 没有
			jobTimedOut bool
		)
		switch {
		case stepCancelled: // 被取消终止：进程被杀，或者还没起进程就赶上了取消（宿主侧的准备被中断）
			conclusion, stepErr = "cancelled", "cancelled"
		case startError != "": // 没起进程：求值出来的 shell / working-directory / run 不合规、声明的 shell 找不到、工作目录建不出
			conclusion, stepErr = "failure", startError
		case res == nil: // 动作自己判定失败、没有起进程（取不到源码、源码包有问题、action.yml 不合规……）
			conclusion, stepErr = "failure", ran.failReason
			if stepErr == "" {
				stepErr = "动作没有给出失败原因"
			}
		case res.TimedOut:
			// 两个上限谁先到：作业的先到（或步骤没有自己的上限）= 作业超时；否则是这一步的 timeout-minutes
			jobTimedOut = limit == remaining
			if jobTimedOut {
				conclusion = "cancelled"
			} else {
				conclusion, stepErr = "failure", "timed_out"
			}
		case ran.failReason != "": // 动作自己判定失败（取不到源码、源码包有问题、action.yml 不合规……）；进程可能起过
			conclusion, stepErr = "failure", ran.failReason
			if ran.exitKnown { // 复合动作：记下失败的那个子步骤的退出码
				code := res.Code
				exitCode = &code
			}
		default:
			code := res.Code
			exitCode = &code
			if code == 0 {
				conclusion = "success"
			} else {
				conclusion = "failure"
				if code < 0 { // 被信号杀死：没有退出码
					exitCode = nil
					signal := res.Signal
					if signal == "" {
						signal = "unknown"
					}
					stepErr = "被信号 " + signal + " 终止"
				}
			}
		}
		// 文件命令：进程起过了就处理（作业超时被杀的那次、被取消终止的那次不算）。格式错 = 这一步失败，同 actions/runner。
		var outputs map[string]string
		if res != nil && !jobTimedOut && !stepCancelled {
			var more []string
			outputs, problem, more, err = r.applyFiles(st, files)
			if err != nil {
				return err
			}
			notes = append(notes, more...)
			if problem != "" {
				if conclusion == "success" {
					conclusion, stepErr = "failure", problem
				} else {
					notes = append(notes, problem)
				}
			}
			// 工作流命令处理出错（::set-output:: 没写名字、用了禁用的 ::set-env::……）：同样让这一步失败，退出码是 0 也一样
			if ran.commandError != "" {
				if conclusion == "success" {
					conclusion, stepErr = "failure", ran.commandError
				} else {
					notes = append(notes, ran.commandError)
				}
			}
			// uses 步骤：动作交回的输出（内置 checkout 的 ref / commit、复合动作的 outputs）与 GITHUB_OUTPUT 合并
			for k, v := range ran.outputs {
				if outputs == nil {
					outputs = map[string]string{}
				}
				outputs[k] = v
			}
			// ::set-output:: 写的输出：写了同名输出的话以 GITHUB_OUTPUT 为准（文件命令是进程结束后才处理的，晚于它）
			for k, v := range ran.commandOutputs {
				if outputs == nil {
					outputs = map[string]string{}
				}
				if _, ok := outputs[k]; !ok {
					outputs[k] = v
				}
			}
		}
		notes = append(notes, ran.notes...)
		// 失败了才求 continue-on-error；求不出来按 false
		outcome := conclusion
		if conclusion == "failure" {
			coe, err := r.evalFlag(st.continueOn)
			switch {
			case err != nil:
				notes = append(notes, "continue-on-error 没生效（"+err.Error()+"）：按 false 处理")
			case coe:
				conclusion = "success"
			}
		}
		record.Outcome, record.Conclusion, record.ExitCode = outcome, conclusion, exitCode
		if stepErr != "" {
			record.Error = stepErr
		}
		if res != nil {
			// 输出尾段进结果文件：先打码（密钥的明文不进任何上传物）
			duration, so, se := res.Duration.Milliseconds(), tailText(r.mask.mask(res.Stdout)), tailText(r.mask.mask(res.Stderr))
			record.DurationMs, record.StdoutTail, record.StderrTail = &duration, &so, &se
		}
		record.Notes = r.maskedNotes(notes)
		doc.Steps = append(doc.Steps, record)
		if stepCancelled {
			say(lg, "##[error]"+NoteCancelled) // 被取消终止的那一步，日志里留这一句（同 actions/runner）
			r.note(annotation{Level: "failure", Message: NoteCancelled, Source: "runner"})
		} else if outcome == "failure" && stepErr == "timed_out" {
			// 这一步自己的 timeout-minutes 到了：同 actions/runner（StepsRunner），这一步的日志里留这一句（它同时是一条说明）
			ended := stepTimeoutNote(display, limit)
			say(lg, "##[error]"+ended)
			r.note(annotation{Level: "failure", Message: ended, Source: "runner"})
		} else if outcome == "failure" && stepErr == "" && exitCode != nil && *exitCode != 0 {
			// 进程以非零的退出码结束：同 actions/runner（ScriptHandler），这一步的日志末尾留这一句（它同时是一条说明）
			ended := fmt.Sprintf(NoteExitCode, *exitCode)
			say(lg, "##[error]"+ended)
			r.note(annotation{Level: "failure", Message: ended, Source: "runner"})
		}
		lg.stepEnd(&record)
		r.recordStep(st, outputs, outcome, conclusion)
		done := progress(conclusion)
		if conclusion == "success" {
			done["state"] = "done"
		}
		if res != nil {
			done["duration_ms"] = res.Duration.Milliseconds()
		}
		if err := c.Report(c.Ctx, done); err != nil {
			return err
		}

		if conclusion != "failure" && conclusion != "cancelled" {
			continue
		}
		label := fmt.Sprintf("步骤 %d（%s）", st.number, display)
		doc.Conclusion = "failure"
		switch {
		case stepCancelled:
			doc.Conclusion = "cancelled"
			setJobError(doc, JobErrorCancelled)
		case jobTimedOut:
			doc.Conclusion = "timed_out"
			setJobError(doc, "作业超时（上限 "+describeDuration(job.timeout)+"）："+label+"被终止")
		case stepErr == "timed_out":
			setJobError(doc, fmt.Sprintf("%s超时（上限 %s）", label, describeDuration(limit)))
		case stepErr != "":
			// 没起进程，或者进程正常退出但文件命令格式错：原因在 stepErr 里（求值出来的值先打码再拼进作业级的说明）
			setJobError(doc, label+"："+string(mask.mask([]byte(stepErr))))
		case exitCode == nil:
			setJobError(doc, label+"：没有退出码")
		default:
			setJobError(doc, fmt.Sprintf("%s以退出码 %d 失败", label, *exitCode))
		}
		if jobTimedOut {
			break
		}
	}
	// 取消之后结论以取消为准：后面的步骤失败、超时，或者撞上作业的总时限，都不改写它（它们各自的说明照记）
	markCancelled()
	// 步骤都结束了：剩下的 outputs 求值与收尾属于 Complete job
	lg.completeStart()
	if doc.Conclusion != "timed_out" {
		// 作业级 outputs；作业声明了环境时另有环境名与 environment.url（都是步骤都跑完之后才求的）
		problem := r.evaluateOutputs(doc)
		if p := r.evaluateEnvironment(doc); p != "" {
			if problem != "" {
				problem += "；"
			}
			problem += p
		}
		if problem != "" {
			lg.completeFailed() // 作业败在 Complete job 这一步上（它的结论才是 failure，同 GitHub）
			if doc.Conclusion == "success" {
				doc.Conclusion = "failure"
			}
			if doc.Error == nil {
				doc.Error = strPtr(problem)
			} else {
				// 两段都先打码再合并截短：密钥正好跨在截断点上时会留下半截
				joined := clipRunes(string(mask.mask([]byte(*doc.Error)))+"；"+string(mask.mask([]byte(problem))), actionsMaxError)
				doc.Error = &joined
			}
		}
	}
	if s := r.summary.String(); s != "" {
		doc.Summary = &s
	}
	// 注解（PROTOCOL §3.13）：文字、文件名、标题与代码走同一套打码——后面步骤里 ::add-mask:: 登记的值也要挡住前面步骤的注解，
	// 所以到这里（步骤都跑完了）才打码。每一步的错误说明、提醒和作业级的错误说明可能带着求值出来的值（例如拿密钥当
	// working-directory 时这一步起不来的原因），同样打码
	for i := range r.annotations {
		a := &r.annotations[i]
		a.Message, a.Path, a.Title, a.Code = string(mask.mask([]byte(a.Message))), string(mask.mask([]byte(a.Path))),
			string(mask.mask([]byte(a.Title))), string(mask.mask([]byte(a.Code)))
	}
	for i := range doc.Steps {
		s := &doc.Steps[i]
		s.Error = string(mask.mask([]byte(s.Error)))
		for j, n := range s.Notes {
			s.Notes[j] = string(mask.mask([]byte(n)))
		}
	}
	if doc.Error != nil {
		masked := string(mask.mask([]byte(*doc.Error)))
		doc.Error = &masked
	}
	doc.Annotations, doc.AnnotationsDropped = r.annotations, r.annotationsDropped
	fitResult(doc)
	return nil
}

// runStep 跑一步。没起进程（shell / working-directory / run 求值失败或不合规、声明的 shell 找不到、工作目录建不出）时
// res 为 nil、startError 说明原因。lg 是作业日志（nil = 没有）：这一步的输出顺路交一份给它。
// shellResolved 在这一步用的 shell 定下来之后、真正起进程之前被调用一次（最多一次）：作业日志从这里开始记这一步。
func (e *CIActions) runStep(c *Context, r *actionsRun, st *actionsStep, stepEnv map[string]string, files stepFiles, limit time.Duration, lg *jobLog, shellResolved func(shell string)) (*isolation.RunResult, string, error) {
	notStarted := func(msg string) (*isolation.RunResult, string, error) { return nil, msg, nil }
	env := r.processEnv(stepEnv, files) // 步骤进程的完整环境：后端基础环境 ← 缺省环境变量 ← 作业 env ← GITHUB_ENV ← 步骤 env
	shell := r.defaultShell
	if st.shell != "" {
		s, err := r.evalTemplate(st.shell)
		if err != nil {
			return notStarted("shell 求值失败：" + err.Error())
		}
		shell = s
	}
	shellResolved(shell)
	if strings.EqualFold(strings.TrimSpace(shell), "cmd") {
		return notStarted("cmd shell 本阶段不支持")
	}
	tpl, ok := shellTemplateFor(shell, e.windows)
	if !ok {
		return notStarted(fmt.Sprintf("自定义 shell 必须包含 {0}（脚本路径的位置）：%s", shell))
	}
	exe, found := lookupExec(tpl.argv[0], getEnv(env, "PATH"))
	if !found {
		if tpl.fallback == "" {
			return notStarted("找不到 shell 可执行文件：" + tpl.argv[0] + "（这台工位的 PATH 上没有）")
		}
		if exe, found = lookupExec(tpl.fallback, getEnv(env, "PATH")); !found {
			return notStarted("找不到 shell 可执行文件：" + tpl.argv[0] + "（这台工位的 PATH 上没有）")
		}
		// 退回的是内建 shell：用它自己的完整写法（powershell 要带执行策略参数），不是只换可执行文件名
		tpl = builtinShells[tpl.fallback]
	}
	cwd := r.defaultWorkingDir
	if st.workingDir != "" {
		s, err := r.evalTemplate(st.workingDir)
		if err != nil {
			return notStarted("working-directory 求值失败：" + err.Error())
		}
		cwd = s
	}
	if cwd != "" {
		if !insideWorkspace(cwd) {
			return notStarted(fmt.Sprintf("working-directory 必须是工作目录内的相对路径（不越界、不用反斜杠）：%s", cwd))
		}
		// 经任务目录的根句柄建：作业留下的指向任务目录之外的链接不跟
		if err := c.Dir.MkdirAll(cwd, 0o755); err != nil {
			if taskDirMoved(c.Dir) {
				return notStarted("工作目录建不出（" + cwd + "）：" + taskDirMovedMsg)
			}
			var pe *isolation.TaskPathError
			if errors.As(err, &pe) {
				return notStarted("工作目录建不出（" + cwd + "）：" + pe.Error())
			}
			if environmentFault(err) {
				return nil, "", Infra(fmt.Sprintf("步骤 %d（%s）的工作目录建不出：%v", st.number, rawStepName(st), err))
			}
			// 路径本身的问题（位置被文件占了、路径段不是目录、名字太长），或者作业改了任务目录里的权限与内容：作业造成的
			return notStarted(fmt.Sprintf("工作目录建不出（%s）：%v", cwd, err))
		}
	}
	scriptText, err := r.evalTemplate(st.run)
	if err != nil {
		return notStarted("run 求值失败：" + err.Error())
	}
	if utf16Len(scriptText) > actionsMaxScript {
		return notStarted(fmt.Sprintf("run 求值后超过 %d 字符", actionsMaxScript))
	}
	script, err := e.writeScript(c.Dir, st, tpl.ext, scriptText)
	if err != nil {
		return nil, "", err
	}
	// 这一步一结束就删掉脚本：求值后的 run 里可能带着密钥的明文，不在任务目录里留着
	defer func() { _ = c.Dir.Remove(path.Join(actionsStepsDir, st.fileTag+tpl.ext)) }()
	command := make([]string, 0, len(tpl.argv))
	for i, a := range tpl.argv {
		if i == 0 {
			// 按任务自己的 PATH 解析好的绝对路径：不依赖工位进程的 PATH
			command = append(command, exe)
			continue
		}
		command = append(command, strings.ReplaceAll(a, "{0}", script))
	}
	if envSize(env) > actionsFileLimit {
		return notStarted(fmt.Sprintf("环境变量合计超过 %d KiB，进程起不来", actionsFileLimit/1024))
	}
	// 三路事情各管各的：两路输出照旧各留尾巴；再交一份给作业日志（没有日志就不接，后端的行为与从前一字不差），中间过一遍工作流命令；
	// 上下文是这一步的 stepCtx：控制面请求取消时它被取消，后端杀掉进程并交回 Aborted（没有取消通道时它就是 c.Ctx）
	res, err := c.Backend.Run(r.stepContext(), c.Dir, isolation.RunSpec{Command: command, Cwd: cwd, Env: env, Timeout: limit, Output: r.outputSink(lg)})
	if err != nil {
		return nil, "", Infra(fmt.Sprintf("步骤 %d（%s）执行器错误：%v", st.number, rawStepName(st), err))
	}
	return res, "", nil
}

// stepShell 是 start 记录里写的 shell：run 步骤写它用的 shell（没写就是缺省的那个）；uses 步骤不一定经 shell
// （内置 checkout 根本不起进程，复合动作的各个子步骤各有各的 shell），不带。
func stepShell(st *actionsStep, shell string, windows bool) string {
	if st.uses != "" {
		return ""
	}
	return logShell(shell, windows)
}

// rawStepName 是说明文字里用的步骤名：name 的原文，没写就是缺省名（不求表达式——这里的 name 只是标注）。
func rawStepName(st *actionsStep) string {
	if st.name != "" {
		return clipRunes(st.name, 300)
	}
	return st.defaultName
}

// isCwdFault：路径本身的问题（位置被文件占了 / 路径段不是目录 / 名字太长）——作业写错了，是这一步的失败，不是基础设施错误
func isCwdFault(err error) bool {
	return errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENAMETOOLONG)
}

// writeScript 把 run（求值后）写进工作目录里的 Runner 目录，返回交给 shell 的脚本路径。
// 脚本是任务进程去读的：返回的是任务进程眼里的路径（沙箱里任务目录不在宿主路径上）。
func (e *CIActions) writeScript(dir *isolation.TaskDir, st *actionsStep, ext, scriptText string) (string, error) {
	rel := path.Join(actionsStepsDir, st.fileTag+ext)
	body := scriptText
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	if ext == ".ps1" {
		body = "\uFEFF" + psPrologue + body + psEpilogue
	}
	script, err := dir.TaskPath(rel)
	if err != nil {
		return "", Infra(fmt.Sprintf("步骤 %d（%s）的脚本路径算不出：%v", st.number, st.name, err))
	}
	if err := writeTaskFile(dir, rel, []byte(body)); err != nil {
		return "", taskFileFailure(dir, err, fmt.Sprintf("步骤 %d（%s）的脚本写不出", st.number, st.name))
	}
	return script, nil
}

// writeTaskFile 把内容写进任务目录里的相对路径：经任务目录的根句柄（见 isolation.TaskDir.WriteFile）——
// 同名项先删掉再新建，作业留下的符号链接不会被跟随到任务目录之外。步骤脚本、事件文件、默认结果文件、文件命令都走这里。
// 权限是只有本用户可读写：步骤脚本与事件文件的内容可能有密钥的明文。
func writeTaskFile(dir *isolation.TaskDir, rel string, data []byte) error {
	return dir.WriteFile(rel, data, 0o600)
}

var _ Executor = (*CIActions)(nil)
