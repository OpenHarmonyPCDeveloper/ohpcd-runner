// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// ci.actions 执行器的测试（PROTOCOL §3.13）。
// 解析与预检是纯函数；执行对着真 shell 跑——bash 语法的用例在作业里写明 shell: bash -e {0}
//（与 Linux 的缺省写法一字不差），Windows 上装了 Git Bash 也能跑，PATH 上没有 bash 才跳过；
// Windows 缺省的 PowerShell 另有用例。表达式、缺省环境变量、文件命令（GITHUB_ENV / OUTPUT / PATH /
// STEP_SUMMARY）与失败后的步骤在 ciactions_expr_test.go。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

const actionsTestTaskID = "44444444-4444-4444-8444-444444444444"

var msysRe = regexp.MustCompile(`MSYS|MINGW|CYGWIN`)

// actionsJSON 走一遍 JSON：执行器看到的是解码后的形态（[]any / map[string]any / float64）。
func actionsJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("序列化载荷：%v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("解析载荷：%v", err)
	}
	return m
}

// actionsPayload 是控制面下发的 ci.actions 载荷（runs/workflow.py 的形状）：作业字段覆盖在 job 上。
func actionsPayload(steps []any, job map[string]any) map[string]any {
	j := map[string]any{"id": "build", "name": "build", "steps": steps}
	for k, v := range job {
		j[k] = v
	}
	return map[string]any{"type": actionsType, "job": j, "acceptance": map[string]any{
		"artifact":   map[string]any{"required": true},
		"assertions": []any{map[string]any{"path": "conclusion", "op": "exists"}, map[string]any{"path": "steps", "op": "exists"}},
	}}
}

// actionsBashJob：bash 语法步骤的作业——缺省 shell 写成 bash -e {0}；调用方给的 defaults.run.* 照样生效。
func actionsBashJob(job map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range job {
		out[k] = v
	}
	run := map[string]any{"shell": "bash -e {0}"}
	if d, ok := out["defaults"].(map[string]any); ok {
		if r, ok := d["run"].(map[string]any); ok {
			for k, v := range r {
				run[k] = v
			}
		}
	}
	out["defaults"] = map[string]any{"run": run}
	return out
}

func actionsBashPayload(steps []any, job map[string]any) map[string]any {
	return actionsPayload(steps, actionsBashJob(job))
}

func actionsParsed(t *testing.T, steps []any, job map[string]any) *actionsJob {
	t.Helper()
	parsed, err := parseActionsJob(actionsJSON(t, actionsPayload(steps, job)))
	if err != nil {
		t.Fatalf("parseActionsJob：%v", err)
	}
	return parsed
}

/* ───────── 纯函数 ───────── */

func TestShellTemplateFor(t *testing.T) {
	linuxDefault := shellTemplate{argv: []string{"bash", "-e", "{0}"}, ext: ".sh", fallback: "sh"}
	cases := []struct {
		shell string
		win   bool
		want  shellTemplate
		ok    bool
		what  string
	}{
		{"", false, linuxDefault, true, "Linux 缺省：bash -e，没有 bash 退回 sh"},
		{"  ", false, linuxDefault, true, "空白 = 没写"},
		{"", true, shellTemplate{argv: append([]string{"pwsh"}, psArgs...), ext: ".ps1", fallback: "powershell"}, true, "Windows 缺省 pwsh，退回 powershell"},
		{"bash", false, builtinShells["bash"], true, "显式 shell 不退回：工位上没有就是没有"},
		{"sh", false, shellTemplate{argv: []string{"sh", "-e", "{0}"}, ext: ".sh"}, true, ""},
		{"Python", false, shellTemplate{argv: []string{"python", "{0}"}, ext: ".py"}, true, "不区分大小写"},
		{"powershell", true, shellTemplate{argv: append([]string{"powershell"}, psArgs...), ext: ".ps1"}, true, ""},
		{"perl {0} -s", false, shellTemplate{argv: []string{"perl", "{0}", "-s"}, ext: ".sh"}, true, "自定义 shell 按空白拆分"},
		{"perl", false, shellTemplate{}, false, "自定义 shell 里没有 {0}：脚本根本不会被交给它"},
	}
	for _, c := range cases {
		got, ok := shellTemplateFor(c.shell, c.win)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("shellTemplateFor(%q, windows=%v) = %+v, %v；want %+v, %v（%s）", c.shell, c.win, got, ok, c.want, c.ok, c.what)
		}
	}
}

func TestParseActionsJobDefaults(t *testing.T) {
	job := actionsParsed(t, []any{
		map[string]any{"run": "  \n  make test\n  echo done", "timeout-minutes": 1.5, "if": false, "continue-on-error": true,
			"env": map[string]any{"N": 3, "B": true, "E": nil}},
		map[string]any{"uses": "actions/checkout@v4", "name": " checkout "},
	}, nil)
	if job.resultPath != actionsDefaultPath || job.timeout != actionsDefaultWait || job.name != "build" {
		t.Errorf("缺省值不对：path=%q timeout=%s name=%q", job.resultPath, job.timeout, job.name)
	}
	s1, s2 := job.steps[0], job.steps[1]
	if s1.number != 1 || s1.name != "" || s1.defaultName != "Run make test" || s1.id != "" || s1.uses != "" || s1.shell != "" || s1.workingDir != "" ||
		s1.condition != false || s1.continueOn != true || s1.timeout != 90*time.Second || s1.timeoutRaw != nil {
		t.Errorf("步骤 1 解析不对（没写 name = Run + 脚本第一个非空行；if / continue-on-error 留原值）：%+v", s1)
	}
	if !reflect.DeepEqual(s1.env, map[string]string{"N": "3", "B": "true", "E": ""}) {
		t.Errorf("env 标量应转字符串（null = 空）：%v", s1.env)
	}
	if s2.number != 2 || s2.name != "checkout" || s2.uses != "actions/checkout@v4" || s2.defaultName != "Run actions/checkout@v4" ||
		s2.where != "steps[2]" || s2.fileTag != "02" || len(s2.with) != 0 || s2.condition != nil || s2.continueOn != nil || s2.timeout != 0 || len(s2.env) != 0 {
		t.Errorf("步骤 2 解析不对（没写的 if / continue-on-error / timeout-minutes 都是空）：%+v", s2)
	}
	exprStep := actionsParsed(t, []any{map[string]any{"run": "x", "if": "github.event_name == 'push'", "continue-on-error": "${{ fromJSON(env.X) }}",
		"timeout-minutes": "${{ inputs.t }}", "name": " ${{ github.job }} "}}, nil).steps[0]
	if exprStep.condition != "github.event_name == 'push'" || exprStep.continueOn != "${{ fromJSON(env.X) }}" ||
		exprStep.timeout != 0 || exprStep.timeoutRaw != "${{ inputs.t }}" || exprStep.name != "${{ github.job }}" {
		t.Errorf("字符串形式的 if / continue-on-error / timeout-minutes 是表达式，原样留着运行时求：%+v", exprStep)
	}

	custom := actionsParsed(t,
		[]any{map[string]any{"run": "true", "shell": "python", "working-directory": "src", "id": "unit-tests_1"}},
		map[string]any{
			"artifact": map[string]any{"path": "./out/result.json"}, "timeout_sec": 60,
			"defaults": map[string]any{"run": map[string]any{"shell": "sh", "working-directory": "pkg"}},
			"env":      map[string]any{"A": 1}, "outputs": map[string]any{"ver": "1.2.3"},
		})
	if custom.resultPath != "out/result.json" || custom.timeout != time.Minute || custom.defaultShell != "sh" || custom.defaultWorkingDir != "pkg" {
		t.Errorf("作业级字段不对：path=%q timeout=%s shell=%q wd=%q", custom.resultPath, custom.timeout, custom.defaultShell, custom.defaultWorkingDir)
	}
	if custom.steps[0].shell != "python" || custom.steps[0].id != "unit-tests_1" {
		t.Errorf("步骤自己的 shell 优先于 defaults.run.shell：%+v", custom.steps[0])
	}
	if !reflect.DeepEqual(custom.env, map[string]string{"A": "1"}) || !reflect.DeepEqual(custom.outputs, map[string]string{"ver": "1.2.3"}) {
		t.Errorf("env / outputs 不对：%v %v", custom.env, custom.outputs)
	}
}

func TestParseActionsJobRejects(t *testing.T) {
	tooMany := make([]any, actionsMaxSteps+1)
	for i := range tooMany {
		tooMany[i] = map[string]any{"run": "true"}
	}
	cases := []struct {
		what    string
		payload map[string]any
		re      string
	}{
		{"类型不符", map[string]any{"type": "ci.job"}, `ci\.actions 执行器收到 ci\.job 任务`},
		{"没有 job", map[string]any{"type": actionsType}, `payload\.job 必须是对象`},
		{"空步骤", map[string]any{"type": actionsType, "job": map[string]any{"id": "a", "steps": []any{}}}, `job\.steps 必须是 1\.\.100 个步骤的数组`},
		{"没有作业 id", actionsPayload([]any{map[string]any{"run": "x"}}, map[string]any{"id": ""}), `job\.id 必须是 1\.\.200 字符的字符串`},
		{"步骤既没 run 也没 uses", actionsPayload([]any{map[string]any{}}, nil), `job\.steps\[0\] 必须有 run 或 uses 之一`},
		{"run 不是字符串", actionsPayload([]any{map[string]any{"run": 42}}, nil), `job\.steps\[0\]\.run 必须是字符串`},
		{"run 是 null", actionsPayload([]any{map[string]any{"run": nil, "uses": "a/b@v1"}}, nil), `job\.steps\[0\]\.run 必须是字符串`},
		{"步骤超时为 0", actionsPayload([]any{map[string]any{"run": "x", "timeout-minutes": 0}}, nil), `job\.steps\[0\]\.timeout-minutes 必须是正数（分钟）`},
		{"步骤超时是空字符串", actionsPayload([]any{map[string]any{"run": "x", "timeout-minutes": " "}}, nil), `job\.steps\[0\]\.timeout-minutes 必须是数字（分钟）或表达式`},
		{"if 是空字符串", actionsPayload([]any{map[string]any{"run": "x", "if": ""}}, nil), `job\.steps\[0\]\.if 必须是 true / false 或表达式`},
		{"if 是数字", actionsPayload([]any{map[string]any{"run": "x", "if": 1}}, nil), `job\.steps\[0\]\.if 必须是 true / false 或表达式`},
		{"env 的值是对象", actionsPayload([]any{map[string]any{"run": "x", "env": map[string]any{"A": map[string]any{"b": 1}}}}, nil), `job\.steps\[0\]\.env\.A 必须是标量`},
		{"作业超时为负", actionsPayload([]any{map[string]any{"run": "x"}}, map[string]any{"timeout_sec": -1}), `job\.timeout_sec 必须是正数`},
		{"结果文件越界", actionsPayload([]any{map[string]any{"run": "x"}}, map[string]any{"artifact": map[string]any{"path": "../etc/passwd"}}), `job\.artifact\.path 必须是工作目录内的相对文件路径`},
		// 边界：形状不对的输入要在预检里挡住，一步都不跑
		{"步骤不是对象", actionsPayload([]any{"make"}, nil), `job\.steps\[0\] 必须是对象`},
		{"步骤超了 100 个", actionsPayload(tooMany, nil), `job\.steps 必须是 1\.\.100 个步骤的数组`},
		{"uses 不是字符串", actionsPayload([]any{map[string]any{"uses": 1}}, nil), `job\.steps\[0\]\.uses 必须是字符串`},
		{"artifact 不是对象", actionsPayload([]any{map[string]any{"run": "x"}}, map[string]any{"artifact": "x"}), `job\.artifact 必须是对象`},
		{"artifact.path 不是标量", actionsPayload([]any{map[string]any{"run": "x"}}, map[string]any{"artifact": map[string]any{"path": map[string]any{"a": 1}}}), `job\.artifact\.path 必须是标量`},
		{"结果文件是工作目录本身", actionsPayload([]any{map[string]any{"run": "x"}}, map[string]any{"artifact": map[string]any{"path": "."}}), `job\.artifact\.path 必须是工作目录内的相对文件路径`},
	}
	for _, c := range cases {
		_, err := parseActionsJob(actionsJSON(t, c.payload))
		var f *Failure
		if !errors.As(err, &f) || f.IsInfra || !regexp.MustCompile(c.re).MatchString(err.Error()) {
			t.Errorf("%s：应当是任务级失败（非基础设施错误）且文案匹配 %s，实际 %v", c.what, c.re, err)
		}
	}
}

func TestPreflightUnsupported(t *testing.T) {
	// 表达式本身不是问题：各位置能写的都该过（只有 if 里能用状态函数）
	if got := preflightProblem(actionsParsed(t, []any{
		map[string]any{"run": "echo $HOME", "if": true, "continue-on-error": false, "env": map[string]any{"V": "plain"}},
		map[string]any{"run": "echo ${{ github.sha }}", "env": map[string]any{"V": "${{ matrix.os }}"}, "working-directory": "${{ github.workspace }}/x"},
		map[string]any{"run": "echo ok", "if": "github.event_name == 'push'", "continue-on-error": "${{ fromJSON(env.X) }}"},
		map[string]any{"run": "echo ok", "shell": "${{ matrix.shell }}", "timeout-minutes": "${{ inputs.t }}", "name": "build ${{ matrix.os }}"},
		map[string]any{"run": "echo ok", "if": "failure() && always() || cancelled() || success()"},
	}, map[string]any{
		"env":      map[string]any{"E": "${{ needs.build.outputs.ver }}", "F": "${{ strategy.job-index }}-${{ matrix.os }}-${{ inputs.x }}-${{ vars.v }}-${{ github.ref }}"},
		"outputs":  map[string]any{"ver": "${{ steps.b.outputs.v }}", "plain": "1.2.3", "r": "${{ runner.os }}-${{ job.status }}"},
		"defaults": map[string]any{"run": map[string]any{"shell": "${{ matrix.shell }}", "working-directory": "${{ github.ref_name }}"}},
	})); got != "" {
		t.Errorf("能求值的写法不该有问题：%s", got)
	}

	job := actionsParsed(t, []any{
		map[string]any{"uses": "docker://alpine:3.8"},
		map[string]any{"run": "echo ok", "shell": "cmd"},
		map[string]any{"run": "echo ${{ secrets.TOKEN }}"},
		map[string]any{"run": "echo ok", "if": "secrets.DEBUG == '1'"},
		// 步骤的 run / if 里用 hashFiles、对象过滤、动态下标都是支持的写法：预检不报
		map[string]any{"run": "echo ${{ hashFiles('**/*.go') }}", "if": "hashFiles('**/*.go') != ''"},
		map[string]any{"run": "echo ${{ 1 + matrix.n }}"},
		map[string]any{"run": "echo ok", "if": "strategy.job-index + 1 == strategy.job-total"},
		map[string]any{"run": "echo ${{ github.event.commits.*.message }}"},
		map[string]any{"run": "echo ${{ matrix[matrix.os] }}"},
	}, map[string]any{"env": map[string]any{"E": "${{ secrets.A }}", "F": "${{ hashFiles('x') }}"}})
	problem := preflightProblem(job)
	if !strings.HasPrefix(problem, "unsupported: ") {
		t.Fatalf("error 应以 unsupported: 开头：%s", problem)
	}
	// secrets 在 run / env 里是能用的（PROTOCOL §3.13「secrets 上下文」），不算不支持的写法；
	// 写在 if 里是写错（GitHub：条件里不能直接引用密钥），列在写错的那一段。
	// hashFiles 写在作业 env 里也是写错（它是 Runner 上求值的函数，只能用在步骤级的字段里）；算术是普通的语法错误。
	for _, where := range []string{
		"steps[1].uses（Docker 动作 docker://alpine:3.8 需要 Docker，这台工位不支持）",
		"steps[2].shell（cmd shell 本阶段不支持）",
		`steps[6].run（写错的数字："+"`,
		`steps[7].if（写错的数字："+"`,
		"steps[4].if（此处不可用的上下文：secrets）",
	} {
		if !strings.Contains(problem, where) {
			t.Errorf("缺 %q：%s", where, problem)
		}
	}
	// 不支持的写法在前、写错的后列；作业 env 里的 hashFiles 是写错，要指出位置
	if !strings.HasPrefix(problem, "unsupported: steps[1].uses（") || !strings.Contains(problem, "；env.F（"+hashFilesWhere+"）") {
		t.Errorf("作业 env 里的 hashFiles 是写错、要指出位置：%s", problem)
	}
	if strings.Contains(problem, "env.E") || strings.Contains(problem, "steps[3].") || strings.Contains(problem, "steps[5].") ||
		strings.Contains(problem, "steps[8].") || strings.Contains(problem, "steps[9].") {
		t.Errorf("secrets 用在 run 里、步骤里用 hashFiles / 对象过滤 / 动态下标都没问题，不该报：%s", problem)
	}
	if strings.Contains(problem, "outputs.plain") || strings.Contains(problem, "outputs.r") {
		t.Errorf("常量 outputs 与能求值的 outputs 没问题，不该报：%s", problem)
	}
	// 写错的另列，不带 unsupported
	job = actionsParsed(t, []any{
		map[string]any{"run": "echo ${{ 1 + 1 }}"},
		map[string]any{"run": "echo ${{ github.sha"},
	}, nil)
	problem = preflightProblem(job)
	if problem != `steps[1].run（写错的数字："+"）；steps[2].run（${{ 没有对应的 }}）` {
		t.Errorf("算术与没有闭合的表达式都是写错：%s", problem)
	}
	// 只有写错、没有不支持的写法时，error 不带 unsupported 前缀
	for _, hashAt := range []struct {
		job  map[string]any
		want string
	}{
		{map[string]any{"env": map[string]any{"H": "${{ hashFiles('x') }}"}}, "env.H（hashFiles() 只能用在"},
		{map[string]any{"defaults": map[string]any{"run": map[string]any{"working-directory": "${{ hashFiles('x') }}"}}},
			"defaults.run.working-directory（hashFiles() 只能用在"},
		{map[string]any{"defaults": map[string]any{"run": map[string]any{"shell": "${{ hashFiles('x') }}"}}},
			"defaults.run.shell（hashFiles() 只能用在"},
		{map[string]any{"outputs": map[string]any{"h": "${{ hashFiles('x') }}"}}, "outputs.h（hashFiles() 只能用在"},
	} {
		if problem := preflightProblem(actionsParsed(t, []any{map[string]any{"run": "true"}}, hashAt.job)); strings.HasPrefix(problem, "unsupported") || !strings.Contains(problem, hashAt.want) {
			t.Errorf("hashFiles 写在不许用的位置应是写错并指出位置，期望含 %q：%s", hashAt.want, problem)
		}
	}
	job = actionsParsed(t, []any{map[string]any{"uses": "${{ 'actions/checkout' }}@v4 ${{ hashFiles('x') }}"}}, nil)
	if problem := preflightProblem(job); strings.HasPrefix(problem, "unsupported") || !strings.Contains(problem, "steps[1].uses（hashFiles() 只能用在") {
		t.Errorf("hashFiles 写在 uses 里应是写错并指出位置：%s", problem)
	}
}

func TestPreflightInvalid(t *testing.T) {
	problem := preflightProblem(actionsParsed(t, []any{
		map[string]any{"run": "true", "env": map[string]any{"OHPCD_TASK_ID": "x", "bad-key": "1"}, "working-directory": "../up"},
		map[string]any{"run": "true", "shell": "perl"},
		map[string]any{"run": "true", "working-directory": `C:\out`},
	}, map[string]any{
		"env":      map[string]any{"OHPCD_X": "1"},
		"defaults": map[string]any{"run": map[string]any{"working-directory": "/abs"}},
	}))
	if strings.HasPrefix(problem, "unsupported: ") {
		t.Errorf("写错的内容不带 unsupported 前缀（是不对，不是不支持）：%s", problem)
	}
	for _, where := range []string{
		"env.OHPCD_X：OHPCD_ 前缀是 Runner 保留的，不能覆盖",
		"defaults.run.working-directory：必须是工作目录内的相对路径（不越界、不用反斜杠）：/abs",
		"steps[1].env.OHPCD_TASK_ID：OHPCD_ 前缀是 Runner 保留的，不能覆盖",
		"steps[1].env.bad-key：环境变量名只能由字母、数字、下划线组成，且不以数字开头",
		"steps[1].working-directory：必须是工作目录内的相对路径（不越界、不用反斜杠）：../up",
		`steps[2].shell：自定义 shell 必须包含 {0}（脚本路径的位置）：perl`,
		`steps[3].working-directory：必须是工作目录内的相对路径（不越界、不用反斜杠）：C:\out`,
	} {
		if !strings.Contains(problem, where) {
			t.Errorf("缺 %q：%s", where, problem)
		}
	}
}

func TestPreflightInvalidExpressions(t *testing.T) {
	job := actionsParsed(t, []any{
		map[string]any{"run": "echo ${{ github.sha", "id": "a"},
		map[string]any{"run": "echo ok", "if": "github.sha }} && ${{ true }}", "id": "b"},
		map[string]any{"run": "echo ${{ steps.a.outcome }}", "id": "c"},
		map[string]any{"run": "echo ${{ alwayes() }}", "id": "d"},
		map[string]any{"run": "echo ${{ success() }}", "id": "e"},
		map[string]any{"run": "echo ${{ toJSON() }}", "id": "f"},
		map[string]any{"run": "echo ok", "if": "job.status == 'success' && runner.os == 'Linux'", "id": "g"},
		map[string]any{"run": "echo ok", "continue-on-error": "${{ failure() }}", "id": "h"},
	}, map[string]any{
		"env":      map[string]any{"A": "${{ env.X }}", "B": "${{ github.sha }}", "C": "${{ steps.a }}", "D": "${{ job.status }}"},
		"defaults": map[string]any{"run": map[string]any{"shell": "${{ runner.os }}"}},
		"outputs":  map[string]any{"o": "${{ runner.os }}-${{ steps.g.outcome }}"},
	})
	problem := preflightProblem(job)
	if strings.HasPrefix(problem, "unsupported: ") {
		t.Errorf("写错的内容不带 unsupported 前缀（是不对，不是不支持）：%s", problem)
	}
	for _, where := range []string{
		"env.A（此处不可用的上下文：env）", // 作业 env 看不到 env 上下文
		"env.C（此处不可用的上下文：steps）",
		"env.D（此处不可用的上下文：job）",
		"defaults.run.shell（此处不可用的上下文：runner）",
		`steps[1].run（${{ 没有对应的 }}）`,
		"steps[2].if（if 里混排了 ${{ }} 插值",
		"steps[4].run（不支持的函数：alwayes()）", // 函数名写错：在 GitHub 上也是错，不算「这里做不了」
		"steps[5].run（状态函数只能用在 if 里）",
		"steps[6].run（toJSON() 的参数个数不对（得到 0 个））", // 参数个数在解析时就查
		"steps[8].continue-on-error（状态函数只能用在 if 里）",
	} {
		if !strings.Contains(problem, where) {
			t.Errorf("缺 %q：%s", where, problem)
		}
	}
	for _, notWant := range []string{"env.B", "steps[3].run", "steps[7].if", "outputs.o"} {
		if strings.Contains(problem, notWant) {
			t.Errorf("%s 能求值，不该报：%s", notWant, problem)
		}
	}
}

func TestDescribeDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{time.Hour, "1 小时"},
		{3 * time.Hour, "3 小时"},
		{90 * time.Minute, "90 分钟"},
		{90 * time.Second, "90 秒"},
		{1800 * time.Millisecond, "2 秒"},
		{2400 * time.Millisecond, "2 秒"},
		{3500 * time.Millisecond, "4 秒"},
		{0, "0 小时"}, // 0 对任何数取余都是 0（超时都是正数，走不到这里）
	}
	for _, c := range cases {
		if got := describeDuration(c.d); got != c.want {
			t.Errorf("describeDuration(%s) = %q，want %q", c.d, got, c.want)
		}
	}
}

func TestMergeEnv(t *testing.T) {
	got := mergeEnv([]string{"A=1", "B=2", "PATH=x"}, []string{"B=3", "C=4"}, []string{"C=5"})
	if want := []string{"A=1", "B=3", "PATH=x", "C=5"}; !reflect.DeepEqual(got, want) {
		t.Errorf("后面的层覆盖前面的同名项，位置保持首次出现：%v，want %v", got, want)
	}
	if got := envList(map[string]string{"B": "2", "A": "1"}); !reflect.DeepEqual(got, []string{"A=1", "B=2"}) {
		t.Errorf("envList 应按键排序：%v", got)
	}
	if getEnv(got, "PATH") != "x" || getEnv(got, "NOPE") != "" {
		t.Error("getEnv 不对")
	}
}

func TestInsideWorkspace(t *testing.T) {
	for _, ok := range []string{"a/b", "./x", "a/../b", "."} {
		if !insideWorkspace(ok) {
			t.Errorf("%q 是工作目录内的相对路径", ok)
		}
	}
	for _, bad := range []string{"", "/abs", "../up", "a/../../b", `a\b`, `C:\out`, "a\x00b"} {
		if insideWorkspace(bad) {
			t.Errorf("%q 应当被拒", bad)
		}
	}
}

func TestClipRunesAndDefaultStepName(t *testing.T) {
	if clipRunes("abc", 5) != "abc" || clipRunes("abcdef", 3) != "ab…" || clipRunes("中文中文", 3) != "中文…" {
		t.Error("clipRunes：截到 n 个字符（按 rune），超了留 n-1 个再加省略号")
	}
	if got := defaultStepName("  \n  make test\n  echo done"); got != "Run make test" {
		t.Errorf("defaultStepName = %q", got)
	}
	if got := defaultStepName(strings.Repeat("x", 100)); len([]rune(got)) != len("Run ")+70 {
		t.Errorf("脚本第一个非空行截到 70 字符：%q（%d）", got, len([]rune(got)))
	}
}

func TestFitResult(t *testing.T) {
	tail := strings.Repeat("x", actionsTailBytes)
	doc := &jobResult{Conclusion: "success", Outputs: map[string]string{}}
	for i := 1; i <= 30; i++ {
		so, se := tail, tail
		doc.Steps = append(doc.Steps, stepResult{Number: i, Name: "n", Conclusion: "success", ExitCode: intPtrOf(0), StdoutTail: &so, StderrTail: &se})
	}
	if compactSize(doc) <= actionsResultBudget {
		t.Fatal("构造的文档应当超预算")
	}
	fitResult(doc)
	if compactSize(doc) > actionsResultBudget {
		t.Errorf("过预算：丢掉 stdout 尾巴后应回到预算内（%d 字节）", compactSize(doc))
	}
	for i, s := range doc.Steps {
		if s.StdoutTail != nil {
			t.Errorf("过预算：步骤 %d 的 stdout 尾巴先丢", i+1)
		}
		if s.StderrTail == nil {
			t.Errorf("丢掉 stdout 尾巴就够了：步骤 %d 的 stderr 尾巴还在", i+1)
		}
		if s.Conclusion != "success" || s.ExitCode == nil || *s.ExitCode != 0 {
			t.Errorf("步骤结论与退出码永远保留：%+v", s)
		}
	}
	// 名字就很长（每个 1200 字节）：丢了 stdout 还超 → stderr 尾巴也丢
	for i := range doc.Steps {
		doc.Steps[i].Name = strings.Repeat("长", 400)
	}
	fitResult(doc)
	if compactSize(doc) > actionsResultBudget {
		t.Errorf("两样尾巴都丢了还超预算（%d 字节）", compactSize(doc))
	}
	for i, s := range doc.Steps {
		if s.StderrTail != nil {
			t.Errorf("步骤 %d 的 stderr 尾巴也该丢", i+1)
		}
	}
	// 不超预算：原样不动
	small := &jobResult{Conclusion: "success", Outputs: map[string]string{}, Steps: []stepResult{{Number: 1, Conclusion: "success", StdoutTail: &tail, StderrTail: &tail}}}
	fitResult(small)
	if small.Steps[0].StdoutTail == nil || small.Steps[0].StderrTail == nil {
		t.Error("不超预算不该动")
	}
}

func TestMarshalJSONShape(t *testing.T) {
	// 键顺序固定；null 与「没写」要分得清；HTML 字符不转义；结尾一个换行
	doc := &jobResult{Conclusion: "success", Outputs: map[string]string{}, Steps: []stepResult{{Number: 1, Name: "s", Outcome: "skipped", Conclusion: "skipped"}}}
	b, err := marshalJSON(doc, "  ")
	want := "{\n  \"conclusion\": \"success\",\n  \"steps\": [\n    {\n      \"number\": 1,\n      \"name\": \"s\",\n      \"outcome\": \"skipped\",\n" +
		"      \"conclusion\": \"skipped\",\n      \"started_at\": null,\n      \"completed_at\": null,\n      \"exit_code\": null\n    }\n  ],\n  \"outputs\": {},\n  \"error\": null\n}\n"
	if err != nil || string(b) != want {
		t.Errorf("结果文件形状不对：\n%s\nwant：\n%s（%v）", b, want, err)
	}
	so := "a<b>&c"
	st, ct := "2026-12-03T00:00:00.000Z", "2026-12-03T00:00:01.000Z"
	dur := int64(12)
	id := "ver"
	code := 3
	doc = &jobResult{Conclusion: "failure", Outputs: map[string]string{"k": "v"}, Error: strPtr("boom"), Steps: []stepResult{{
		Number: 2, Name: "n", ID: &id, Outcome: "failure", Conclusion: "success", StartedAt: &st, CompletedAt: &ct, ExitCode: &code,
		Error: "e", DurationMs: &dur, StdoutTail: &so, StderrTail: &so,
	}}}
	b, err = marshalJSON(doc, "")
	want = `{"conclusion":"failure","steps":[{"number":2,"name":"n","id":"ver","outcome":"failure","conclusion":"success","started_at":"2026-12-03T00:00:00.000Z",` +
		`"completed_at":"2026-12-03T00:00:01.000Z","exit_code":3,"error":"e","duration_ms":12,"stdout_tail":"a<b>&c","stderr_tail":"a<b>&c"}],` +
		`"outputs":{"k":"v"},"error":"boom"}` + "\n"
	if err != nil || string(b) != want {
		t.Errorf("紧凑形态不对：\n%s\nwant：\n%s（%v）", b, want, err)
	}
}

func TestTailText(t *testing.T) {
	if got := tailText([]byte("short")); got != "short" {
		t.Errorf("短输出原样：%q", got)
	}
	got := []rune(tailText(bytes.Repeat([]byte("中"), 1000))) // 3000 字节，尾部 1024 字节把一个字切成两半
	if len(got) != 342 || got[0] != '\uFFFD' {
		t.Errorf("尾部按字节截、坏 UTF-8 按解码器的规矩替换：%d 个字符，首字符 %U", len(got), got[0])
	}
}

func TestLookupExec(t *testing.T) {
	dir, dir2 := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tool"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plain"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "later"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if p, ok := lookupExec("tool", dir); !ok || !strings.HasPrefix(p, dir) {
		t.Errorf("应找到并返回绝对路径：%q %v", p, ok)
	}
	if _, ok := lookupExec("", dir); ok {
		t.Error("空名字找不到")
	}
	if _, ok := lookupExec("later", dir); ok {
		t.Error("只查给定的 PATH 目录")
	}
	if p, ok := lookupExec("later", dir+string(os.PathListSeparator)+dir2); !ok || !strings.HasPrefix(p, dir2) {
		t.Errorf("多段 PATH 逐段找：%q %v", p, ok)
	}
	if runtime.GOOS != "windows" {
		if _, ok := lookupExec("plain", dir); ok {
			t.Error("没有执行位的不算可执行文件")
		}
	}
}

func TestCIActionsTypeMatchesConfig(t *testing.T) {
	if NewCIActions().Type() != config.CIActions {
		t.Errorf("执行器登记的类型（%s）与内置常量（%s）不一致——领到任务也执行不了", NewCIActions().Type(), config.CIActions)
	}
}

/* ───────── 执行 ───────── */

// actionsBasePath 给测试用的任务子进程 PATH：类 Unix 用 Runner 的缺省值；Windows 上把指定可执行文件
// 所在的目录放进去（缺省值是 POSIX 路径，在这台机器上什么都找不到）。
func actionsBasePath(t *testing.T, names ...string) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return ""
	}
	var dirs []string
	for _, name := range names {
		if exe, err := exec.LookPath(name); err == nil {
			dirs = append(dirs, filepath.Dir(exe))
		}
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// skipWithoutBash：PATH 上要有可用的 bash。Windows 上 PATH 里的 bash 也可能先解析到 WSL 的入口
// （文件系统视图不一样）：看 uname 只认 MSYS / MINGW / Cygwin。
func skipWithoutBash(t *testing.T) {
	t.Helper()
	out, err := exec.Command("bash", "-c", "uname -s").Output()
	if err != nil || (runtime.GOOS == "windows" && !msysRe.Match(out)) {
		t.Skip("PATH 上没有可用的 bash（Windows 上 WSL 入口不算）")
	}
}

type actionsHarness struct {
	t       *testing.T
	backend isolation.Backend
	dir     *isolation.TaskDir // 任务工作目录（主机侧）
	reports []map[string]any
	logs    *bytes.Buffer // Runner 自己的日志（作业日志建不出来 / 没写成时在这里记一条）
	logMax  int64         // 作业日志文件的大小上限（0 = 缺省）
	windows bool          // 执行器按哪个平台的缺省 shell 行事（缺省跟宿主走，与 NewCIActions 一致）

	source     SourceFetcher     // 内置 actions/checkout 的取源码通道；nil = 这台工位没有接通
	download   ArchiveDownloader // 远端动作的下载通道；nil = 不支持远端动作
	secrets    map[string]string // 仓库密钥（ci.actions 的 secrets 上下文）；nil = 没有
	jobToken   string            // GitHub 任务来源的作业令牌（Context.GitHubToken）；空 = 没有
	masks      []string          // GitHub 任务来源的掩码提示（Context.Masks）；nil = 没有
	regexMasks []string          // GitHub 任务来源的正则形式的掩码提示（Context.RegexMasks）；nil = 没有
	// GitHub 任务来源的服务环境变量（Context.ActionServiceEnv / StepServiceEnv）；nil = 没有
	actionServiceEnv map[string]string
	stepServiceEnv   map[string]string
	runtime          func(string) (string, bool) // 宿主上找容器运行时的办法；nil = 真去找（exec.LookPath）

	cancelled <-chan struct{}      // 控制面请求取消的通道（Context.Cancelled）；nil = 没有取消通道，行为与从前一致
	onReport  func(map[string]any) // 每次进度上报之后调一下（测试挑时机：比如等某一步跑起来再关上取消通道）
	observer  StepObserver         // 步骤观察者（Context.Steps）；nil = 没有
	live      transcript.Sink      // 宿主通道（Context.Live）；nil = 没有
}

func newActionsHarness(t *testing.T, basePath string) *actionsHarness {
	t.Helper()
	backend, err := isolation.New(filepath.Join(t.TempDir(), "work"), basePath, "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	h := useActionsHarness(t, backend)
	h.windows = runtime.GOOS == "windows"
	return h
}

// useActionsHarness 换一个后端时用（比如会抛错的那种）。
func useActionsHarness(t *testing.T, backend isolation.Backend) *actionsHarness {
	t.Helper()
	dir, err := backend.Prepare(actionsTestTaskID)
	if err != nil {
		t.Fatal(err)
	}
	// 任务目录的根句柄用完要关：Windows 上握着它，测试结束时临时目录删不掉（任务层在清理任务目录之前同样先关它）
	t.Cleanup(dir.CloseRoot)
	return &actionsHarness{t: t, backend: backend, dir: dir, logs: &bytes.Buffer{}}
}

func (h *actionsHarness) run(ctx context.Context, payload map[string]any) (*Outcome, error) {
	tok, masks := h.jobToken, h.masks
	c := &Context{
		Task: &protocol.ClaimedTask{TaskID: actionsTestTaskID, Type: actionsType, Payload: actionsJSON(h.t, payload), IsolationRequirement: isolation.Strong},
		Dir:  h.dir, Backend: h.backend, Log: logx.New(h.logs, logx.Debug, nil), Ctx: ctx, Cancelled: h.cancelled,
		Report: func(_ context.Context, progress map[string]any) error {
			h.reports = append(h.reports, progress)
			if h.onReport != nil {
				h.onReport(progress)
			}
			return nil
		},
		Source: h.source, DownloadArchive: h.download, Secrets: h.secrets, GitHubToken: tok, Masks: masks,
		RegexMasks: h.regexMasks, ActionServiceEnv: h.actionServiceEnv, StepServiceEnv: h.stepServiceEnv,
		Steps: h.observer, Live: h.live,
	}
	return (&CIActions{windows: h.windows, logMaxBytes: h.logMax, findRuntime: h.runtime}).Run(c)
}

func (h *actionsHarness) mustRun(payload map[string]any) *Outcome {
	h.t.Helper()
	out, err := h.run(context.Background(), payload)
	if err != nil {
		h.t.Fatalf("run：%v", err)
	}
	return out
}

func (h *actionsHarness) hostPath(rel string) string {
	return filepath.Join(h.dir.Host, filepath.FromSlash(rel))
}

func (h *actionsHarness) file(rel string) []byte {
	h.t.Helper()
	b, err := os.ReadFile(h.hostPath(rel))
	if err != nil {
		h.t.Fatalf("读 %s：%v", rel, err)
	}
	return b
}

func (h *actionsHarness) exists(rel string) bool {
	_, err := os.Stat(h.hostPath(rel))
	return err == nil
}

// actionsDocOf：outcome.Result（结果文件的内容原样）按结构体读
func actionsDocOf(t *testing.T, out *Outcome) jobResult {
	t.Helper()
	b, err := json.Marshal(out.Result)
	if err != nil {
		t.Fatalf("序列化 result：%v", err)
	}
	var doc jobResult
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("result 的形状不是作业结果文件：%v", err)
	}
	return doc
}

// actionsStepAt 取结果文件里第 i 个步骤（越界直接判测试失败）
func actionsStepAt(t *testing.T, doc jobResult, i int) stepResult {
	t.Helper()
	if i >= len(doc.Steps) {
		t.Fatalf("结果文件只有 %d 个步骤，没有第 %d 个：%+v", len(doc.Steps), i+1, doc)
	}
	return doc.Steps[i]
}

func actionsStr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// actionsStates：进度上报序列，每项是 "步骤:状态"
func actionsStates(reports []map[string]any) []string {
	out := make([]string, 0, len(reports))
	for _, r := range reports {
		out = append(out, fmt.Sprintf("%v:%v", r["step"], r["state"]))
	}
	return out
}

func intPtrOf(n int) *int { return &n }

func TestActionsRunHappyPath(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "hello", "run": "echo one\necho two"},
		map[string]any{"id": "ver", "name": "version", "run": "printf '1.2.3' > ver.txt; cat ver.txt"},
	}, map[string]any{"outputs": map[string]any{"ver": "1.2.3"}, "env": map[string]any{"JOB": "yes"}}))
	if out.Conclusion != "success" || out.Tests != nil || out.ArtifactPath != actionsDefaultPath {
		t.Fatalf("outcome 不对（Actions 作业没有测试摘要）：conclusion=%q tests=%v artifact=%q", out.Conclusion, out.Tests, out.ArtifactPath)
	}
	if !reflect.DeepEqual(out.Cost, map[string]any{"token_in": 0, "token_out": 0, "money": 0}) {
		t.Errorf("cost 不对：%v", out.Cost)
	}
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "success" || doc.Error != nil || !reflect.DeepEqual(doc.Outputs, map[string]string{"ver": "1.2.3"}) {
		t.Errorf("结果文件不对：conclusion=%q error=%v outputs=%v", doc.Conclusion, doc.Error, doc.Outputs)
	}
	var got [][4]any
	for _, s := range doc.Steps {
		var code any = "<nil>"
		if s.ExitCode != nil {
			code = *s.ExitCode
		}
		got = append(got, [4]any{s.Number, s.Name, s.Conclusion, code})
	}
	if want := [][4]any{{1, "hello", "success", 0}, {2, "version", "success", 0}}; !reflect.DeepEqual(got, want) {
		t.Errorf("steps 不对：%v，want %v", got, want)
	}
	if actionsStepAt(t, doc, 1).ID == nil || *actionsStepAt(t, doc, 1).ID != "ver" {
		t.Errorf("写了 id 就带：%+v", actionsStepAt(t, doc, 1))
	}
	if actionsStepAt(t, doc, 0).ID != nil {
		t.Error("没写 id 就不带")
	}
	if s := actionsStepAt(t, doc, 0); s.StdoutTail == nil || *s.StdoutTail != "one\ntwo\n" {
		t.Errorf("stdout 尾巴原样（不裁空白）：%+v", s)
	}
	for i, s := range doc.Steps {
		started, err1 := time.Parse(time.RFC3339, actionsStr(s.StartedAt))
		completed, err2 := time.Parse(time.RFC3339, actionsStr(s.CompletedAt))
		if err1 != nil || err2 != nil || started.After(completed) {
			t.Errorf("步骤 %d 的时间应是 ISO8601 且单调：%+v", i+1, s)
		}
		if s.DurationMs == nil || *s.DurationMs < 0 || s.Error != "" {
			t.Errorf("成功的步骤：带 duration_ms、不带 error：%+v", s)
		}
	}

	// 产物 = 结果文件：工作目录里的文件与 result 一字不差（键顺序固定）
	onDisk := h.file(actionsDefaultPath)
	var parsed map[string]any
	if err := json.Unmarshal(onDisk, &parsed); err != nil || !reflect.DeepEqual(parsed, out.Result) {
		t.Errorf("工作目录里的结果文件与 result 不是一份内容：%v", err)
	}
	for _, want := range []string{
		"{\n  \"conclusion\": \"success\",\n  \"steps\": [\n    {\n      \"number\": 1,\n      \"name\": \"hello\",\n      \"outcome\": \"success\",\n      \"conclusion\": \"success\",\n      \"started_at\": \"",
		"      \"name\": \"version\",\n      \"id\": \"ver\",\n",
		"\n  \"outputs\": {\n    \"ver\": \"1.2.3\"\n  },\n  \"error\": null\n}\n",
	} {
		if !strings.Contains(string(onDisk), want) {
			t.Errorf("结果文件缺 %q：\n%s", want, onDisk)
		}
	}
	if want := []string{"1:running", "1:done", "2:running", "2:done"}; !reflect.DeepEqual(actionsStates(h.reports), want) {
		t.Errorf("每步上报进度：%v，want %v", actionsStates(h.reports), want)
	}
	for _, r := range h.reports {
		if r["steps_total"] != 2 || r["step_name"] == "" {
			t.Errorf("进度应带 steps_total 与 step_name：%v", r)
		}
		if r["state"] == "done" && r["duration_ms"] == nil {
			t.Errorf("跑完的进度带 duration_ms：%v", r)
		}
	}
}

func TestActionsStepFailureIsNotTaskFailure(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out, err := h.run(context.Background(), actionsBashPayload([]any{
		map[string]any{"name": "boom", "run": "echo 'fatal: bad thing' >&2; exit 3"},
		map[string]any{"name": "never", "run": "touch never.txt"},
	}, nil))
	if err != nil {
		t.Fatalf("步骤失败不是任务失败，不该返回错误（任务照常 completed，由 run 层记作业失败）：%v", err)
	}
	if out.Conclusion != "failure" {
		t.Errorf("conclusion = %q，want failure", out.Conclusion)
	}
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "failure" || actionsStr(doc.Error) != "步骤 1（boom）以退出码 3 失败" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	if s := actionsStepAt(t, doc, 0); len(doc.Steps) != 2 || s.Conclusion != "failure" || s.Outcome != "failure" || s.ExitCode == nil || *s.ExitCode != 3 {
		t.Errorf("失败的步骤照记；失败之后没写 if 的步骤记 skipped：%+v", doc.Steps)
	}
	if s := actionsStepAt(t, doc, 1); s.Name != "never" || s.Conclusion != "skipped" || s.Outcome != "skipped" || s.ExitCode != nil {
		t.Errorf("失败之后隐含的 success() 不成立 → skipped（没起进程）：%+v", s)
	}
	if s := actionsStepAt(t, doc, 0); s.Error != "" {
		t.Errorf("退出码非 0 的失败：error 只在作业级，步骤自己的 error 字段留给超时 / 起不来：%+v", s)
	}
	if s := actionsStepAt(t, doc, 0); s.StderrTail == nil || !strings.Contains(*s.StderrTail, "fatal: bad thing") {
		t.Errorf("stderr 尾巴应带出错文本：%+v", s)
	}
	if h.exists("never.txt") {
		t.Error("后续步骤没有执行")
	}
	if want := []string{"1:running", "1:failure", "2:skipped"}; !reflect.DeepEqual(actionsStates(h.reports), want) {
		t.Errorf("进度：%v，want %v", actionsStates(h.reports), want)
	}
}

func TestActionsRunWritesScriptFile(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	// 第一行把正在运行的这个脚本拷一份出来：步骤一结束脚本就删掉了（见 TestActionsStepScriptRemovedAfterStep），事后读不到。
	run := "cat \"$0\" > script-copy.txt\necho a\necho b\nnosuchcmd-ohpcd\necho c"
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"run": run}}, nil))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if step.Name != "Run cat \"$0\" > script-copy.txt" || step.Conclusion != "failure" || step.ExitCode == nil || *step.ExitCode != 127 {
		t.Errorf("步骤不对（报错带行号，-e 在出错的那行停下）：%+v", step)
	}
	if step.StdoutTail == nil || strings.TrimSpace(*step.StdoutTail) != "a\nb" {
		t.Errorf("出错行之后的不执行：%q", actionsStr(step.StdoutTail))
	}
	if step.StderrTail == nil || !regexp.MustCompile(`01\.sh: line 4: nosuchcmd-ohpcd: command not found`).MatchString(*step.StderrTail) {
		t.Errorf("stderr 应带脚本文件名与行号：%q", actionsStr(step.StderrTail))
	}
	if got := string(h.file("script-copy.txt")); got != run+"\n" {
		t.Errorf("脚本 = run 原文 + 末尾换行（bash 不加包装）：%q", got)
	}
}

func TestActionsContinueOnError(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "flaky", "run": "exit 7", "continue-on-error": true},
		map[string]any{"name": "after", "run": "echo still-here"},
	}, nil))
	if out.Conclusion != "success" {
		t.Errorf("continue-on-error: true 的步骤失败，作业继续并成功：%q", out.Conclusion)
	}
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "success" || doc.Error != nil {
		t.Errorf("结果文件不对：%+v", doc)
	}
	var got []string
	for _, s := range doc.Steps {
		code := "<nil>"
		if s.ExitCode != nil {
			code = fmt.Sprint(*s.ExitCode)
		}
		got = append(got, fmt.Sprintf("%s/%s/%s/%s", s.Name, s.Outcome, s.Conclusion, code))
	}
	// outcome 是 continue-on-error 之前的结果，conclusion 是之后的
	if want := []string{"flaky/failure/success/7", "after/success/success/0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("outcome 照记 failure、conclusion 记 success（与 Actions 一致）：%v，want %v", got, want)
	}
}

func TestActionsConditionSkipsStep(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "nope", "run": "touch nope.txt", "if": false},
		map[string]any{"name": "yep", "run": "echo yes", "if": true},
	}, nil))
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s", doc.Conclusion, actionsStr(doc.Error))
	}
	nope := actionsStepAt(t, doc, 0)
	if nope.Conclusion != "skipped" || nope.Outcome != "skipped" || nope.StartedAt != nil || nope.CompletedAt != nil || nope.ExitCode != nil || nope.DurationMs != nil {
		t.Errorf("没起进程：起止时间、退出码、耗时都不写：%+v", nope)
	}
	// null 与「没写」要分得清：skipped 的步骤 started_at / completed_at / exit_code 是显式的 null
	rawFile := map[string]json.RawMessage{}
	if err := json.Unmarshal(h.file(actionsDefaultPath), &rawFile); err != nil {
		t.Fatal(err)
	}
	rawSteps := []map[string]json.RawMessage{}
	if err := json.Unmarshal(rawFile["steps"], &rawSteps); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"started_at", "completed_at", "exit_code"} {
		if v, has := rawSteps[0][key]; !has || string(v) != "null" {
			t.Errorf("skipped 步骤的 %s 应是显式的 null：%s（有=%v）", key, v, has)
		}
	}
	for _, key := range []string{"id", "error", "duration_ms", "stdout_tail", "stderr_tail"} {
		if _, has := rawSteps[0][key]; has {
			t.Errorf("skipped 步骤不该带 %s", key)
		}
	}
	if _, has := rawSteps[1]["id"]; has {
		t.Error("没写 id 的步骤不带 id 键")
	}
	if h.exists("nope.txt") {
		t.Error("if: false 的步骤不执行")
	}
	if want := []string{"1:skipped", "2:running", "2:done"}; !reflect.DeepEqual(actionsStates(h.reports), want) {
		t.Errorf("进度：%v，want %v", actionsStates(h.reports), want)
	}
}

func TestActionsEnv(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	t.Setenv("OHPCD_RUNNER_LEAK_PROBE_ACTIONS", "leaked")
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{
			"run": `printf '%s|%s|%s|%s|%s|%s|%s' "$JOB" "$STEP_ONLY" "$JOB_DEFAULT" "${OHPCD_RUNNER_LEAK_PROBE_ACTIONS:-unset}" "$CI" "$OHPCD_TASK_TYPE" "$OHPCD_TASK_ID"`,
			"env": map[string]any{"JOB": "step-wins", "STEP_ONLY": "s"},
		},
	}, map[string]any{"env": map[string]any{"JOB": "job-level", "JOB_DEFAULT": "jd"}}))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if step.Conclusion != "success" {
		t.Fatalf("步骤失败：%s", actionsStr(step.StderrTail))
	}
	if want := "step-wins|s|jd|unset|true|" + actionsType + "|" + actionsTestTaskID; strings.TrimSpace(*step.StdoutTail) != want {
		t.Errorf("env 不对：\n got %q\nwant %q", *step.StdoutTail, want)
	}
}

func TestActionsShellSemantics(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	pipe := map[string]any{"name": "pipe", "run": "false | true"}
	if doc := actionsDocOf(t, h.mustRun(actionsPayload([]any{map[string]any{"name": "pipe", "run": "false | true", "shell": "bash -e {0}"}}, nil))); doc.Conclusion != "success" {
		t.Errorf("bash -e：管道的退出码看最后一段：%s", actionsStr(doc.Error))
	}
	explicit := actionsDocOf(t, h.mustRun(actionsPayload([]any{map[string]any{"name": "pipe", "run": "false | true", "shell": "bash"}}, nil)))
	if explicit.Conclusion != "failure" || explicit.Steps[0].ExitCode == nil || *explicit.Steps[0].ExitCode != 1 ||
		actionsStr(explicit.Error) != "步骤 1（pipe）以退出码 1 失败" {
		t.Errorf("显式 shell: bash 有 pipefail——管道里任何一段失败都算失败：%+v", explicit)
	}
	if doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{pipe}, map[string]any{"defaults": map[string]any{"run": map[string]any{"shell": "bash"}}}))); doc.Conclusion != "failure" {
		t.Errorf("作业级缺省 shell 对所有步骤生效：%+v", doc)
	}
}

func TestActionsDefaultShellRunsScriptFile(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.windows = false // 按 Linux / macOS 的缺省 shell 行事（宿主是 Windows 时缺省是 pwsh，另有用例）
	out := h.mustRun(actionsPayload([]any{map[string]any{"run": "echo $0"}}, nil))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if step.Conclusion != "success" {
		t.Fatalf("步骤失败：%s", actionsStr(step.StderrTail))
	}
	if !strings.HasSuffix(strings.TrimSpace(*step.StdoutTail), "01.sh") {
		t.Errorf("$0 是脚本文件的路径：%q", *step.StdoutTail)
	}
}

func TestActionsDefaultShellFallsBackToSh(t *testing.T) {
	skipWithoutBash(t)
	if runtime.GOOS == "windows" {
		t.Skip("靠符号链接摆一个只有 sh 的 PATH，Windows 上不跑")
	}
	shExe, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("PATH 上没有 sh")
	}
	onlySh := t.TempDir()
	if err := os.Symlink(shExe, filepath.Join(onlySh, "sh")); err != nil {
		t.Skipf("建不了符号链接：%v", err)
	}
	h := newActionsHarness(t, onlySh) // 任务 PATH 上只有 sh：缺省的 bash 找不到
	h.windows = false
	out := h.mustRun(actionsPayload([]any{map[string]any{"run": "echo $0; echo fallback-ran"}}, nil))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if step.Conclusion != "success" {
		t.Fatalf("退回 sh 后步骤应成功：%+v", step)
	}
	if !strings.HasSuffix(strings.TrimSpace(strings.SplitN(*step.StdoutTail, "\n", 2)[0]), "01.sh") {
		t.Errorf("脚本交给了 sh：%q", *step.StdoutTail)
	}
}

func TestActionsWorkingDirectory(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": `echo "$PWD" > where.txt`},
		map[string]any{"run": "touch marker.txt", "working-directory": "a/b"},
		map[string]any{"run": "test -f a/b/marker.txt && echo seen"},
	}, nil)))
	if doc.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s", doc.Conclusion, actionsStr(doc.Error))
	}
	if got := pathBase(string(h.file("where.txt"))); got != "task-"+actionsTestTaskID {
		t.Errorf("缺省是任务工作目录：%q", got)
	}
	if s := actionsStepAt(t, doc, 2); strings.TrimSpace(*s.StdoutTail) != "seen" {
		t.Errorf("写了相对路径就先建出来再进去：%q", *s.StdoutTail)
	}
	defaulted := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{map[string]any{"run": `echo "$PWD" > where.txt`}},
		map[string]any{"defaults": map[string]any{"run": map[string]any{"working-directory": "pkg"}}})))
	if defaulted.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s", defaulted.Conclusion, actionsStr(defaulted.Error))
	}
	if got := pathBase(string(h.file("pkg/where.txt"))); got != "pkg" {
		t.Errorf("作业级 defaults.run.working-directory 生效（目录自动建出）：%q", got)
	}
}

// pathBase 取路径最后一段（/ 与 \ 都认）
func pathBase(p string) string {
	p = strings.TrimSpace(p)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func TestActionsWorkingDirectoryNotCreatable(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out, err := h.run(context.Background(), actionsBashPayload([]any{
		map[string]any{"run": "touch block"},
		map[string]any{"name": "into-file", "run": "true", "working-directory": "block"},
	}, nil))
	if err != nil {
		t.Fatalf("位置被文件占了是作业写错，不是基础设施错误，不该返回错误：%v", err)
	}
	doc := actionsDocOf(t, out)
	step := actionsStepAt(t, doc, 1)
	if out.Conclusion != "failure" || doc.Conclusion != "failure" || step.Conclusion != "failure" || step.ExitCode != nil ||
		!strings.HasPrefix(step.Error, "工作目录建不出（block）：") {
		t.Errorf("工作目录建不出 → 这一步 failure 并写明原因：conclusion=%q step=%+v", out.Conclusion, step)
	}
	if want := "步骤 2（into-file）："; !strings.HasPrefix(actionsStr(doc.Error), want) || !strings.Contains(actionsStr(doc.Error), "工作目录建不出（block）：") {
		t.Errorf("作业级 error = %q", actionsStr(doc.Error))
	}
}

func TestActionsShellMissing(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsPayload([]any{
		map[string]any{"name": "py", "run": "print(1)", "shell": "no-such-shell-ohpcd {0}"},
		map[string]any{"run": "echo never"},
	}, nil))
	if out.Conclusion != "failure" {
		t.Errorf("conclusion = %q，want failure", out.Conclusion)
	}
	doc := actionsDocOf(t, out)
	reason := "找不到 shell 可执行文件：no-such-shell-ohpcd（这台工位的 PATH 上没有）"
	if len(doc.Steps) != 2 {
		t.Fatalf("失败之后没写 if 的步骤记 skipped（不执行）：%+v", doc.Steps)
	}
	if s := actionsStepAt(t, doc, 1); s.Name != "Run echo never" || s.Conclusion != "skipped" {
		t.Errorf("后续步骤 skipped：%+v", s)
	}
	step := actionsStepAt(t, doc, 0)
	if step.Name != "py" || step.Conclusion != "failure" || step.ExitCode != nil || step.Error != reason || step.DurationMs != nil {
		t.Errorf("声明的 shell 找不到 → 这一步 failure、写明原因：%+v", step)
	}
	if actionsStr(doc.Error) != "步骤 1（py）："+reason {
		t.Errorf("作业级 error = %q", actionsStr(doc.Error))
	}
}

func TestActionsStepTimeout(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "hang", "run": "echo started; sleep 3; echo finished", "timeout-minutes": 0.03},
		map[string]any{"run": "echo never"},
	}, nil))
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "failure" || actionsStr(doc.Error) != "步骤 1（hang）超时（上限 2 秒）" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	if len(doc.Steps) != 2 {
		t.Fatalf("失败之后没写 if 的步骤记 skipped（不执行）：%+v", doc.Steps)
	}
	if s := actionsStepAt(t, doc, 1); s.Conclusion != "skipped" {
		t.Errorf("后续步骤 skipped：%+v", s)
	}
	step := actionsStepAt(t, doc, 0)
	if step.Conclusion != "failure" || step.ExitCode != nil || step.Error != "timed_out" {
		t.Errorf("该步 failure（error: timed_out）：%+v", step)
	}
	if step.StdoutTail == nil || !strings.Contains(*step.StdoutTail, "started") || strings.Contains(*step.StdoutTail, "finished") {
		t.Errorf("超时前的输出还在：%q", actionsStr(step.StdoutTail))
	}
	// 同 actions/runner（StepsRunner）：这一步的日志里留一句，并记一条说明；分钟数是这一步自己的上限
	// （作业级的说明照旧是给控制面的那一句）
	want := "The action 'hang' has timed out after 0.03 minutes."
	if len(doc.Annotations) != 1 || doc.Annotations[0].Level != "failure" || doc.Annotations[0].Source != "runner" ||
		doc.Annotations[0].Message != want {
		t.Errorf("说明：%+v，want 一条 %q", doc.Annotations, want)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, "##[error]"+want+"\n") {
		t.Errorf("这一步的日志里应该留这一句：%q", got)
	}
}

func TestActionsJobTimeout(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "sleep 3", "timeout-minutes": 10},
	}, map[string]any{"timeout_sec": 1})))
	if doc.Conclusion != "timed_out" || actionsStr(doc.Error) != "作业超时（上限 1 秒）：步骤 1（Run sleep 3）被终止" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	step := actionsStepAt(t, doc, 0)
	if step.Conclusion != "cancelled" || step.ExitCode != nil || step.Error != "" {
		t.Errorf("被杀的那步记 cancelled（步骤自己的上限再长也越不过作业上限）：%+v", step)
	}
}

func TestActionsPreflightFails(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "touch ran.txt"},
		map[string]any{"uses": "docker://alpine:3.8"},
	}, nil))
	if out.Conclusion != "failure" {
		t.Errorf("conclusion = %q，want failure", out.Conclusion)
	}
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "failure" || len(doc.Steps) != 0 || len(doc.Outputs) != 0 ||
		actionsStr(doc.Error) != "unsupported: steps[2].uses（Docker 动作 docker://alpine:3.8 需要 Docker，这台工位不支持）" {
		t.Errorf("结果文件不对：%+v", doc)
	}
	if h.exists("ran.txt") {
		t.Error("预检不通过：一步都不跑")
	}
	// 结果文件照常产出（控制面的验收断言能看到结论）
	if len(h.file(actionsDefaultPath)) == 0 || len(h.file(actionsDefaultPath)) > actionsResultBudget {
		t.Error("结果文件应照常写出且在预算内")
	}
	if len(h.reports) != 1 || h.reports[0]["job"] != "build" || h.reports[0]["state"] != "preflight_failed" || h.reports[0]["error"] != actionsStr(doc.Error) {
		t.Errorf("只上报一次 preflight_failed：%v", h.reports)
	}
}

func TestActionsResultPathFollowsArtifact(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"run": "true"}}, map[string]any{"artifact": map[string]any{"path": "out/nested/result.json"}}))
	if out.ArtifactPath != "out/nested/result.json" {
		t.Errorf("产物路径 = %q", out.ArtifactPath)
	}
	var parsed map[string]any
	if err := json.Unmarshal(h.file("out/nested/result.json"), &parsed); err != nil || !reflect.DeepEqual(parsed, out.Result) {
		t.Errorf("嵌套目录先建出来，结果文件落在 artifact.path：%v", err)
	}
	if h.exists(actionsDefaultPath) {
		t.Error("缺省位置不该有文件")
	}
}

func TestActionsResultBudget(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	noisy := "line=$(printf 'x%.0s' {1..1200}); echo \"$line\"; echo \"$line\" >&2"
	steps := make([]any, 0, 30)
	for i := 1; i <= 30; i++ {
		steps = append(steps, map[string]any{"name": fmt.Sprintf("n%d", i), "run": noisy})
	}
	out := h.mustRun(actionsBashPayload(steps, nil))
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s", doc.Conclusion, actionsStr(doc.Error))
	}
	if n := len(h.file(actionsDefaultPath)); n > actionsResultBudget {
		t.Errorf("结果文件 %d 字节，超过预算 %d", n, actionsResultBudget)
	}
	if len(doc.Steps) != 30 {
		t.Fatalf("步骤数 = %d，want 30", len(doc.Steps))
	}
	for i, s := range doc.Steps {
		if s.StdoutTail != nil {
			t.Errorf("过预算：步骤 %d 的 stdout 尾巴先丢", i+1)
		}
		if s.StderrTail == nil {
			t.Errorf("丢掉 stdout 尾巴就够了：步骤 %d 的 stderr 尾巴还在", i+1)
		}
		if s.Number != i+1 || s.Conclusion != "success" || s.ExitCode == nil || *s.ExitCode != 0 {
			t.Errorf("步骤结论永远保留：%+v", s)
		}
	}
}

// brokenBackend：Runner 自身跑不起来的那种后端
type brokenBackend struct{ isolation.Backend }

func (b *brokenBackend) Run(context.Context, *isolation.TaskDir, isolation.RunSpec) (*isolation.RunResult, error) {
	return nil, errors.New("bug in backend")
}

func TestActionsBackendErrorIsInfra(t *testing.T) {
	skipWithoutBash(t)
	real, err := isolation.New(filepath.Join(t.TempDir(), "work"), actionsBasePath(t, "bash"), "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	h := useActionsHarness(t, &brokenBackend{Backend: real})
	_, err = h.run(context.Background(), actionsBashPayload([]any{map[string]any{"run": "true"}}, nil))
	var f *Failure
	if !errors.As(err, &f) || !f.IsInfra || !regexp.MustCompile(`步骤 1（Run true）执行器错误：bug in backend`).MatchString(err.Error()) {
		t.Fatalf("后端抛错 → 基础设施失败往上抛（由 task 层走 /fail，不烧任务的重试次数），实际 %v", err)
	}
	if h.exists(actionsDefaultPath) {
		t.Error("没有结果文件：这条路径不上报 /result")
	}
}

func TestActionsAbortWritesNoResultFile(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(300*time.Millisecond, cancel)
	defer timer.Stop()
	start := time.Now()
	_, err := h.run(ctx, actionsBashPayload([]any{map[string]any{"run": "sleep 4"}}, nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("中止应原样往上抛，实际 %v", err)
	}
	// Windows 上没有进程组：只杀得掉 bash 本身，攥着管道的 sleep 要等 WaitDelay（3 秒）收尾
	prompt := 3 * time.Second
	if runtime.GOOS == "windows" {
		prompt = 6 * time.Second
	}
	if elapsed := time.Since(start); elapsed > prompt {
		t.Errorf("中止后在跑的步骤应被杀、立刻返回（用了 %s）", elapsed)
	}
	if want := []string{"1:running"}; !reflect.DeepEqual(actionsStates(h.reports), want) {
		t.Errorf("中止后不记步骤结论、不报进度：%v，want %v", actionsStates(h.reports), want)
	}
	if h.exists(actionsDefaultPath) {
		t.Error("不写结果文件（旧主不得回写）")
	}
}

// cancelOnRunning 让第 1 步跑起来（上报 running）之后过 delay 取消通道关上，模拟控制面在它运行途中请求取消。
func cancelOnRunning(h *actionsHarness, delay time.Duration) {
	cancelled := make(chan struct{})
	h.cancelled = cancelled
	request := sync.OnceFunc(func() { close(cancelled) })
	h.onReport = func(p map[string]any) {
		if p["step"] == 1 && p["state"] == "running" {
			time.AfterFunc(delay, request)
		}
	}
}

// stepsLine 把结果文件里的步骤排成「名字/outcome/conclusion/error/退出码」一行一个，退出码没有就是 <nil>。
func stepsLine(doc jobResult) []string {
	var out []string
	for _, s := range doc.Steps {
		code := "<nil>"
		if s.ExitCode != nil {
			code = fmt.Sprint(*s.ExitCode)
		}
		out = append(out, fmt.Sprintf("%s/%s/%s/%s/%s", s.Name, s.Outcome, s.Conclusion, s.Error, code))
	}
	return out
}

// 控制面请求取消（Context.Cancelled 关上，PROTOCOL §3.4 的 cancel_requested）不是中止：正在跑的步骤被终止、记 cancelled
// （error: cancelled、没有退出码、不处理文件命令），循环不中断——后面的步骤按取消后的状态判 if：没写的与
// if: failure()（没有步骤失败）记 skipped，if: always() / cancelled() 的照跑；作业结论是 cancelled，结果文件与作业日志照常产出。
//
// 没写状态函数的 `if: job.status == 'cancelled'` 与 GitHub 一样不成立（它前面隐含 success()，取消之后为假），
// 所以记 skipped；要靠 job.status 判断得自己带上 always()。
func TestActionsCancelRunsAlwaysSteps(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	cancelOnRunning(h, 300*time.Millisecond) // 等它打出 started 再取消：终止之前的输出应该还在
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "long", "name": "long", "run": "echo started; sleep 20 >/dev/null 2>&1; echo finished"},
		map[string]any{"name": "plain", "run": "echo plain > plain.txt"},
		map[string]any{"id": "fin", "name": "always", "if": "${{ always() }}",
			"run": "echo always >> markers.txt; echo 'ran=yes' >> \"$GITHUB_OUTPUT\""},
		map[string]any{"name": "cancelled", "if": "${{ cancelled() }}", "run": "echo cancelled >> markers.txt"},
		map[string]any{"name": "on-failure", "if": "${{ failure() }}", "run": "echo failure >> markers.txt"},
		map[string]any{"name": "job-status", "if": "${{ job.status == 'cancelled' }}", "run": "echo job-status >> markers.txt"},
		map[string]any{"name": "after", "if": "${{ always() }}",
			"run": "echo \"${{ steps.long.outcome }}/${{ steps.long.conclusion }}/${{ steps.fin.outputs.ran }}/${{ job.status }}\" >> markers.txt"},
	}, nil))
	if out.Conclusion != "cancelled" {
		t.Fatalf("conclusion = %q，want cancelled", out.Conclusion)
	}
	doc := actionsDocOf(t, out)
	if doc.Conclusion != "cancelled" || actionsStr(doc.Error) != "操作已被取消" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	want := []string{
		"long/cancelled/cancelled/cancelled/<nil>",
		"plain/skipped/skipped//<nil>",
		"always/success/success//0",
		"cancelled/success/success//0",
		"on-failure/skipped/skipped//<nil>",
		"job-status/skipped/skipped//<nil>",
		"after/success/success//0",
	}
	if got := stepsLine(doc); !reflect.DeepEqual(got, want) {
		t.Errorf("步骤不对：\n got %v\nwant %v", got, want)
	}
	if step := actionsStepAt(t, doc, 0); step.StdoutTail == nil || !strings.Contains(*step.StdoutTail, "started") || strings.Contains(*step.StdoutTail, "finished") ||
		step.DurationMs == nil || *step.DurationMs < 0 {
		t.Errorf("被取消终止的步骤：终止前的输出还在、带耗时：%+v", step)
	}
	// steps.<id>.outcome / conclusion 取这一步的结论；执行了的收尾步骤拿得到前面步骤的输出与 job.status
	if got := string(h.file("markers.txt")); got != "always\ncancelled\ncancelled/cancelled/yes/cancelled\n" {
		t.Errorf("收尾步骤的输出不对：%q", got)
	}
	if h.exists("plain.txt") {
		t.Error("取消之后没写 if 的步骤不执行")
	}
	// 结果文件照常产出
	var parsed map[string]any
	if err := json.Unmarshal(h.file(actionsDefaultPath), &parsed); err != nil || !reflect.DeepEqual(parsed, out.Result) {
		t.Errorf("结果文件应照常写出、与 result 是一份内容：%v", err)
	}
	// 进度：被取消的那一步报 cancelled；后面的 skipped / running / done 照旧
	wantProgress := []string{"1:running", "1:cancelled", "2:skipped", "3:running", "3:done", "4:running", "4:done", "5:skipped", "6:skipped", "7:running", "7:done"}
	if got := actionsStates(h.reports); !reflect.DeepEqual(got, wantProgress) {
		t.Errorf("进度：%v，want %v", got, wantProgress)
	}
	// 作业日志：这一步的输出末尾补一行取消说明；两个虚拟步骤自己没出错，都是 success（同 GitHub，不取作业结论 cancelled）
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); !strings.Contains(got, "started") || !strings.HasSuffix(got, "##[error]The operation was canceled.\n") {
		t.Errorf("被取消终止的那一步，输出末尾应补一行取消说明：%q", got)
	}
	// 这一句同时是一条注解（同 actions/runner 的 context.Error），记在被取消终止的那一步名下
	if want := []annotation{{Level: "failure", Message: "The operation was canceled.", Step: 1, Source: "runner"}}; !reflect.DeepEqual(doc.Annotations, want) {
		t.Errorf("取消的注解：\n got %+v\nwant %+v", doc.Annotations, want)
	}
	if _, end := logStepRecs(t, recs, 1); end.str("outcome") != "cancelled" || end.str("conclusion") != "cancelled" || !end.isNull("exit_code") {
		t.Errorf("日志里这一步应记 cancelled、没有退出码：%v", end.fields)
	}
	assertVirtualStep(t, recs, 0, "Set up job", "success")
	assertVirtualStep(t, recs, 8, "Complete job", "success")
}

// 取消之后的规则：收尾步骤失败（failure() 随之为真）、超时，作业结论仍是 cancelled；步骤自己的 timeout-minutes 照常生效；
// 作业的总时限到点照样终止在跑的步骤，但不再把结论改写成 timed_out。
// 被杀的步骤里 sleep 的输出都改到别处：Windows 上没有进程组，只杀得掉 bash，攥着管道的 sleep 要等 WaitDelay 才收尾。
func TestActionsCancelKeepsConclusion(t *testing.T) {
	skipWithoutBash(t)
	cases := []struct {
		name         string
		steps        []any
		job          map[string]any
		want         []string
		wantProgress []string
	}{
		{"收尾步骤失败：failure() 随之为真，作业结论仍是 cancelled", []any{
			map[string]any{"name": "long", "run": "echo started; sleep 20 >/dev/null 2>&1"},
			map[string]any{"name": "cleanup", "if": "${{ always() }}", "run": "echo cleanup; exit 1"},
			map[string]any{"name": "on-failure", "if": "${{ failure() }}", "run": "echo on-failure > on-failure.txt"},
			map[string]any{"name": "never", "run": "echo never"},
		}, nil,
			[]string{"long/cancelled/cancelled/cancelled/<nil>", "cleanup/failure/failure//1", "on-failure/success/success//0", "never/skipped/skipped//<nil>"},
			[]string{"1:running", "1:cancelled", "2:running", "2:failure", "3:running", "3:done", "4:skipped"}},
		{"收尾步骤自己的 timeout-minutes 照常生效", []any{
			map[string]any{"name": "long", "run": "echo started; sleep 20 >/dev/null 2>&1"},
			map[string]any{"name": "slow", "if": "${{ always() }}", "run": "sleep 3 >/dev/null 2>&1", "timeout-minutes": 0.03},
		}, nil,
			[]string{"long/cancelled/cancelled/cancelled/<nil>", "slow/failure/failure/timed_out/<nil>"},
			[]string{"1:running", "1:cancelled", "2:running", "2:failure"}},
		{"作业的总时限到点：终止在跑的收尾步骤，结论仍是 cancelled", []any{
			map[string]any{"name": "long", "run": "echo started; sleep 20 >/dev/null 2>&1"},
			map[string]any{"name": "slow", "if": "${{ always() }}", "run": "sleep 5 >/dev/null 2>&1", "timeout-minutes": 10},
			map[string]any{"name": "after", "if": "${{ always() }}", "run": "echo after"},
		}, map[string]any{"timeout_sec": 2},
			[]string{"long/cancelled/cancelled/cancelled/<nil>", "slow/cancelled/cancelled//<nil>"},
			[]string{"1:running", "1:cancelled", "2:running", "2:cancelled"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			cancelOnRunning(h, 300*time.Millisecond)
			out, err := h.run(context.Background(), actionsBashPayload(c.steps, c.job))
			if err != nil {
				t.Fatalf("取消不是中止，不该返回错误：%v", err)
			}
			doc := actionsDocOf(t, out)
			if out.Conclusion != "cancelled" || doc.Conclusion != "cancelled" || actionsStr(doc.Error) != "操作已被取消" {
				t.Errorf("取消之后作业结论以取消为准：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
			}
			if got := stepsLine(doc); !reflect.DeepEqual(got, c.want) {
				t.Errorf("步骤不对：\n got %v\nwant %v", got, c.want)
			}
			if got := actionsStates(h.reports); !reflect.DeepEqual(got, c.wantProgress) {
				t.Errorf("进度：%v，want %v", got, c.wantProgress)
			}
		})
	}
}

// 复合动作的子步骤在跑的时候取消到来：整个 uses 步骤记 cancelled（它后面的子步骤不再执行），后面的收尾步骤照跑。
func TestActionsCancelInsideCompositeAction(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{"act/action.yml": `name: Slow
runs:
  using: composite
  steps:
    - run: echo first > first.txt
      shell: bash
    - run: echo started; sleep 20 >/dev/null 2>&1
      shell: bash
    - run: echo third > third.txt
      shell: bash
`})
	cancelOnRunning(h, 300*time.Millisecond)
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./act", "id": "act"},
		map[string]any{"name": "after", "if": "${{ always() }}", "run": "echo \"${{ steps.act.outcome }}/${{ steps.act.conclusion }}\" > after.txt"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "cancelled" || doc.Conclusion != "cancelled" || actionsStr(doc.Error) != "操作已被取消" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	step, after := actionsStepAt(t, doc, 0), actionsStepAt(t, doc, 1)
	if len(doc.Steps) != 2 || step.Outcome != "cancelled" || step.Conclusion != "cancelled" || step.Error != "cancelled" || step.ExitCode != nil {
		t.Errorf("被取消的复合动作整体记 cancelled：%+v", doc.Steps)
	}
	if after.Outcome != "success" || after.Conclusion != "success" {
		t.Errorf("后面的收尾步骤照跑：%+v", after)
	}
	if string(h.file("after.txt")) != "cancelled/cancelled\n" {
		t.Errorf("steps.<id>.outcome / conclusion 应是 cancelled：%q", h.file("after.txt"))
	}
	if !h.exists("first.txt") || h.exists("third.txt") {
		t.Error("被取消的子步骤之后的子步骤不再执行")
	}
}

// 宿主侧的准备（内置 checkout 取源码包）进行到一半时取消到来：准备随之中断，这一步照记 cancelled——不是基础设施错误，
// 后面的收尾步骤照跑。
func TestActionsCancelDuringHostPreparation(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.source = SourceFetcherFunc(func(ctx context.Context, _ string, _ SourceSpec) (io.ReadCloser, int64, error) {
		<-ctx.Done() // 取包一直等着，直到这一步的上下文被取消；被中断时报出来的形状同任务层
		return nil, -1, Infra("控制面不可达，取不到源码：" + ctx.Err().Error())
	})
	cancelOnRunning(h, 0)
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "pull", "uses": "actions/checkout@v4"},
		map[string]any{"name": "after", "if": "${{ always() }}", "run": "echo after > after.txt"},
	}, map[string]any{"source": availableSource}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "cancelled" || doc.Conclusion != "cancelled" || actionsStr(doc.Error) != "操作已被取消" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	if want := []string{"pull/cancelled/cancelled/cancelled/<nil>", "after/success/success//0"}; !reflect.DeepEqual(stepsLine(doc), want) {
		t.Errorf("步骤不对：\n got %v\nwant %v", stepsLine(doc), want)
	}
	if !h.exists("after.txt") {
		t.Error("后面的收尾步骤应照跑")
	}
}

// calmBackend 不理会上下文的取消：模拟「取消到来时，正在跑的步骤恰好自己正常跑完了」（进程在取消之前就退出）。
type calmBackend struct{ isolation.Backend }

func (b calmBackend) Run(ctx context.Context, dir *isolation.TaskDir, spec isolation.RunSpec) (*isolation.RunResult, error) {
	return b.Backend.Run(context.WithoutCancel(ctx), dir, spec)
}

// 取消到来时在跑的步骤正常跑完：这一步照记 success，作业结论仍是 cancelled，后面的步骤按取消后的规则判。
func TestActionsCancelWhileStepFinishes(t *testing.T) {
	skipWithoutBash(t)
	real, err := isolation.New(filepath.Join(t.TempDir(), "work"), actionsBasePath(t, "bash"), "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	h := useActionsHarness(t, calmBackend{Backend: real})
	h.windows = runtime.GOOS == "windows"
	cancelOnRunning(h, 0)
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "first", "name": "first", "run": "sleep 1; echo first > first.txt"},
		map[string]any{"name": "plain", "run": "echo plain > plain.txt"},
		map[string]any{"name": "after", "if": "${{ always() }}", "run": "echo \"${{ steps.first.outcome }}/${{ job.status }}\" > after.txt"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "cancelled" || doc.Conclusion != "cancelled" || actionsStr(doc.Error) != "操作已被取消" {
		t.Errorf("取消到来时步骤正常跑完，作业结论仍应是 cancelled：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	if want := []string{"first/success/success//0", "plain/skipped/skipped//<nil>", "after/success/success//0"}; !reflect.DeepEqual(stepsLine(doc), want) {
		t.Errorf("步骤不对：%v，want %v", stepsLine(doc), want)
	}
	if !h.exists("first.txt") || h.exists("plain.txt") {
		t.Error("在跑的步骤应正常跑完，没写 if 的后续步骤应跳过")
	}
	if got := string(h.file("after.txt")); got != "success/cancelled\n" {
		t.Errorf("取消后的收尾步骤看到的前一步结论与 job.status 不对：%q", got)
	}
	if want := []string{"1:running", "1:done", "2:skipped", "3:running", "3:done"}; !reflect.DeepEqual(actionsStates(h.reports), want) {
		t.Errorf("进度：%v，want %v", actionsStates(h.reports), want)
	}
}

// 没有取消通道（Context.Cancelled 为 nil）：行为与从前完全一致——长步骤不会被杀，cancelled() 恒假，
// 有步骤失败时作业结论是 failure（不是 cancelled）。
func TestActionsWithoutCancelChannel(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "slow", "run": "sleep 0.4; echo done"},
		map[string]any{"name": "on-cancel", "if": "${{ cancelled() }}", "run": "echo cancelled > cancelled.txt"},
		map[string]any{"name": "boom", "run": "exit 1"},
		map[string]any{"name": "after", "if": "${{ always() }}", "run": "echo \"job.status=${{ job.status }}\" > after.txt"},
		map[string]any{"name": "never", "run": "echo never"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" || doc.Conclusion != "failure" || actionsStr(doc.Error) != "步骤 3（boom）以退出码 1 失败" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	want := []string{"slow/success/success//0", "on-cancel/skipped/skipped//<nil>", "boom/failure/failure//1", "after/success/success//0", "never/skipped/skipped//<nil>"}
	if got := stepsLine(doc); !reflect.DeepEqual(got, want) {
		t.Errorf("步骤不对：\n got %v\nwant %v", got, want)
	}
	if got := string(h.file("after.txt")); got != "job.status=failure\n" {
		t.Errorf("没有取消通道时 job.status 只看步骤成败：%q", got)
	}
	if h.exists("cancelled.txt") {
		t.Error("cancelled() 为假的步骤不执行")
	}
}

func TestActionsWindowsDefaultShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 Windows PowerShell")
	}
	basePath := actionsBasePath(t, "pwsh", "powershell")
	if basePath == "" {
		t.Skip("PATH 上没有 powershell")
	}
	h := newActionsHarness(t, basePath)
	// 第一行把正在运行的这个脚本拷一份出来：步骤一结束脚本就删掉了，事后读不到。
	out := h.mustRun(actionsPayload([]any{map[string]any{"name": "ps", "run": "Copy-Item -Path .ohpcd-ci/steps/01.ps1 -Destination ps-copy.txt\nWrite-Output \"ps-$env:FOO 中文\""}},
		map[string]any{"env": map[string]any{"FOO": "bar"}}))
	doc := actionsDocOf(t, out)
	step := actionsStepAt(t, doc, 0)
	if doc.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s / %s", doc.Conclusion, actionsStr(doc.Error), actionsStr(step.StderrTail))
	}
	if strings.TrimSpace(*step.StdoutTail) != "ps-bar 中文" {
		t.Errorf("中文输出不乱码、env 照样传：%q", *step.StdoutTail)
	}
	script := string(h.file("ps-copy.txt"))
	if !strings.HasPrefix(script, "\uFEFF"+psPrologue) || !strings.HasSuffix(script, psEpilogue) {
		t.Errorf("脚本应带 BOM + 出错即停的包装，末尾透传退出码：%q", script)
	}
}

func TestActionsWindowsPowerShellSemantics(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 Windows PowerShell")
	}
	basePath := actionsBasePath(t, "pwsh", "powershell", "cmd") // cmd /c 是原生命令，要在任务的 PATH 上
	if basePath == "" {
		t.Skip("PATH 上没有 powershell")
	}
	h := newActionsHarness(t, basePath)
	cmdlet := actionsDocOf(t, h.mustRun(actionsPayload([]any{map[string]any{"name": "missing", "run": "Get-Item missing-item-ohpcd\nWrite-Output after"}}, nil)))
	step := actionsStepAt(t, cmdlet, 0)
	if cmdlet.Conclusion != "failure" || step.ExitCode == nil || *step.ExitCode != 1 {
		t.Errorf("cmdlet 报错即失败并停下：%+v", step)
	}
	if strings.Contains(actionsStr(step.StdoutTail), "after") || !strings.Contains(actionsStr(step.StderrTail), "missing-item-ohpcd") {
		t.Errorf("出错即停：后面的命令没有执行；报错文本可读：%q / %q", actionsStr(step.StdoutTail), actionsStr(step.StderrTail))
	}

	// 任务的环境是从零开始的，里面没有 PATHEXT——Windows PowerShell 没有它就认不出 PATH 上的原生命令
	//（cmd / git / npm 都一样）。GitHub 的 Windows runner 是从机器环境带进来的；这里由作业 env 带上
	jobEnv := map[string]any{"env": map[string]any{"PATHEXT": ".COM;.EXE;.BAT;.CMD"}}
	native := actionsDocOf(t, h.mustRun(actionsPayload([]any{
		map[string]any{"name": "native", "run": "cmd /c exit 3\nWrite-Output done\nWrite-Output $PSVersionTable.PSVersion.Major"},
	}, jobEnv)))
	step = actionsStepAt(t, native, 0)
	if native.Conclusion != "failure" {
		t.Fatalf("最后一个原生命令失败了，后面写没写命令都一样：%+v", native)
	}
	// 原生命令失败不中断脚本：后面的命令照常执行过（输出不是空的才算真的跑了这一段）
	if out := actionsStr(step.StdoutTail); !strings.HasPrefix(out, "done") {
		t.Fatalf("原生命令失败后脚本应继续：%q / %q", out, actionsStr(step.StderrTail))
	}
	major := powershellMajor(t)
	// 点载入的脚本里写 exit N（结尾那句 exit $LASTEXITCODE 也一样），进程以 1 退出，不是 N；PowerShell 7 与
	// Windows PowerShell 5.1 都这样。GitHub 托管的 Windows 机器上，shell: pwsh 与 shell: powershell 的步骤
	// 报的退出码同样是 1（2026-12-17 实测，PowerShell 7.6 与 5.1），所以照原样记 1，不另做补丁。
	// 用 -File 启动脚本能透传退出码，但 GitHub 的 runner 用的是点载入，这里与它保持一致。
	want := 1
	gotCode := "<nil>"
	if step.ExitCode != nil {
		gotCode = strconv.Itoa(*step.ExitCode)
	}
	if step.ExitCode == nil || *step.ExitCode != want {
		t.Errorf("PowerShell %d：exit_code = %s，want %d", major, gotCode, want)
	}
	if actionsStr(native.Error) != fmt.Sprintf("步骤 1（native）以退出码 %d 失败", want) {
		t.Errorf("作业级 error = %q", actionsStr(native.Error))
	}
}

// powershellMajor 是这台机器上任务的缺省 shell（有 pwsh 用 pwsh，没有退回 powershell）的主版本号：
// 直接探，不经过任务的极简环境。
func powershellMajor(t *testing.T) int {
	t.Helper()
	name := "powershell"
	if _, err := exec.LookPath("pwsh"); err == nil {
		name = "pwsh"
	}
	out, err := exec.Command(name, "-NoProfile", "-Command", "$PSVersionTable.PSVersion.Major").Output()
	major, convErr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || convErr != nil {
		t.Skipf("探不到 %s 的版本号（%q，%v / %v）", name, out, err, convErr)
	}
	return major
}
