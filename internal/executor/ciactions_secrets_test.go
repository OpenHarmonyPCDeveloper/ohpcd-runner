// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── 打码 ───────── */

func TestMaskerBasics(t *testing.T) {
	var m masker
	m.Add("")
	if len(m.values) != 0 {
		t.Errorf("空值不登记：%v", m.values)
	}
	m.Add("tok-123")
	m.Add("tok")
	m.Add("tok-123")
	if len(m.values) != 2 || m.values[0] != "tok-123" {
		t.Errorf("长的在前、重复只算一次：%v", m.values)
	}
	if got := string(m.mask([]byte("a tok-123 and tok b"))); got != "a *** and *** b" {
		t.Errorf("先换长的（一个值是另一个的开头时不剩半截）：%q", got)
	}
	if got := string(m.mask(nil)); got != "" {
		t.Errorf("空输入：%q", got)
	}
	var none *masker
	if got := string(none.mask([]byte("x"))); got != "x" {
		t.Errorf("没有打码器时原样：%q", got)
	}
	if out, held := none.filter(nil, []byte("x")); string(out) != "x" || held != nil {
		t.Errorf("没有打码器时到了就放：%q %q", out, held)
	}
}

// 输出一段一段到达，密钥被切在接缝上也换得掉；不是密钥开头的尾巴在下一段到了之后原样放出。
func TestMaskerFilterRandomChunking(t *testing.T) {
	text := "x 密码值 y tok-123 z tok w s3cr3t! 中文—尾巴"
	var m masker
	for _, s := range []string{"tok", "s3cr3t", "tok-123", "密码值"} {
		m.Add(s)
	}
	want := text
	for _, s := range m.values {
		want = strings.ReplaceAll(want, s, maskText)
	}
	if strings.Contains(want, "tok") || strings.Contains(want, "密码") {
		t.Fatalf("期望值算错：%q", want)
	}
	rng := rand.New(rand.NewSource(7))
	for round := 0; round < 300; round++ {
		var held, got []byte
		for i := 0; i < len(text); {
			n := 1 + rng.Intn(6)
			if i+n > len(text) {
				n = len(text) - i
			}
			var out []byte
			out, held = m.filter(held, []byte(text[i:i+n])) // 切点落在多字节字符中间也不要紧
			got = append(got, out...)
			i += n
		}
		got = append(got, m.release(held)...)
		if string(got) != want {
			t.Fatalf("第 %d 轮：\n got %q\nwant %q", round, got, want)
		}
	}
	// 没有登记任何密钥：压着的尾巴恒为空
	var empty masker
	if out, held := empty.filter([]byte("ab"), []byte("cd")); string(out) != "abcd" || held != nil {
		t.Errorf("没有密钥时不压尾巴：%q %v", out, held)
	}
}

// 作业日志：同一路输出的两段之间、两个流之间、一步的结尾，密钥都被换掉；其余字节一字不差。
func TestJobLogMasksSecrets(t *testing.T) {
	lg := newTestJobLog(t, 0)
	var m masker
	m.Add("hunter2-token")
	lg.setMasker(&m)
	lg.stepStart(1, "one", "")
	lg.WriteOutput(isolation.StreamOut, []byte("pw=hunter2"))
	lg.WriteOutput(isolation.StreamOut, []byte("-token ok\n"))
	lg.WriteOutput(isolation.StreamErr, []byte("err hunter2-token\n"))
	lg.WriteOutput(isolation.StreamOut, []byte("tail hunter2"))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	lg.stepStart(2, "two", "")
	lg.WriteOutput(isolation.StreamOut, []byte("nothing here\n"))
	lg.stepEnd(&stepResult{Number: 2, Outcome: "success", Conclusion: "success"})
	written, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := readJobLog(t, written)
	// 结尾的 hunter2 只是密钥的开头（这一步的输出到这里就完了）：不是完整的密钥值，不换
	if got := logDataOf(t, recs, 1, isolation.StreamOut); got != "pw=*** ok\ntail hunter2" {
		t.Errorf("stdout：%q", got)
	}
	if got := logDataOf(t, recs, 1, isolation.StreamErr); got != "err ***\n" {
		t.Errorf("stderr：%q", got)
	}
	if got := logDataOf(t, recs, 2, isolation.StreamOut); got != "nothing here\n" {
		t.Errorf("下一步的输出不受影响：%q", got)
	}
	// 没有配打码器的日志：原样记
	plain := newTestJobLog(t, 0)
	plain.stepStart(1, "one", "")
	plain.WriteOutput(isolation.StreamOut, []byte("pw=hunter2-token\n"))
	plain.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	recs, _ = readJobLog(t, func() *JobLog {
		l, err := plain.finish()
		if err != nil {
			t.Fatal(err)
		}
		return l
	}())
	if got := logDataOf(t, recs, 1, isolation.StreamOut); got != "pw=hunter2-token\n" {
		t.Errorf("没有密钥的作业不该打码：%q", got)
	}
}

/* ───────── secrets 上下文 ───────── */

// 能用 secrets 的位置预检不报；不能用的位置（if、uses）算写错。
func TestPreflightSecretsPositions(t *testing.T) {
	ok := actionsParsed(t, []any{
		map[string]any{"run": "echo ${{ secrets.A }}", "env": map[string]any{"T": "${{ secrets.A }}"}, "name": "n ${{ secrets.A }}"},
		map[string]any{"run": "echo ok", "continue-on-error": "${{ secrets.A != '' }}", "timeout-minutes": "${{ secrets.MINUTES }}"},
		map[string]any{"run": "echo ok", "working-directory": "${{ secrets.DIR }}", "shell": "${{ secrets.SHELL }}"},
		map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"ref": "${{ secrets.REF }}"}},
	}, map[string]any{
		"env":      map[string]any{"E": "${{ secrets.A }}"},
		"defaults": map[string]any{"run": map[string]any{"working-directory": "${{ secrets.DIR }}"}},
	})
	if problem := preflightProblem(ok); problem != "" {
		t.Errorf("这些位置都能用 secrets，不该报：%s", problem)
	}
	for _, tc := range []struct {
		name string
		step map[string]any
	}{
		{"if", map[string]any{"run": "echo ok", "if": "secrets.A != ''"}},
		{"uses", map[string]any{"uses": "actions/checkout@${{ secrets.V }}"}},
	} {
		problem := preflightProblem(actionsParsed(t, []any{tc.step}, nil))
		if !strings.Contains(problem, "steps[1]."+tc.name+"（此处不可用的上下文：secrets）") {
			t.Errorf("secrets 写在 %s 里应判写错：%s", tc.name, problem)
		}
		if strings.HasPrefix(problem, "unsupported") {
			t.Errorf("这是写错，不是不支持的写法：%s", problem)
		}
	}
}

// 仓库密钥进 secrets 上下文：取到的值能用，没有的密钥是空串；作业日志与结果文件里的输出尾段都不出现明文。
func TestActionsSecretsContextAndMasking(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token", "TOKEN2": "second-value"}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "env", "run": "echo \"env=$TOKEN $TOKEN2\"", "env": map[string]any{"TOKEN": "${{ secrets.TOKEN }}", "TOKEN2": "${{ secrets.TOKEN2 }}"}},
		map[string]any{"name": "direct", "run": "echo \"direct=${{ secrets.TOKEN }} len=${{ secrets.TOKEN != '' }}\""},
		map[string]any{"name": "missing", "run": "printf 'missing=[%s] same=%s\\n' \"${{ secrets.MISSING }}\" \"${{ secrets.MISSING == secrets.NOPE }}\""},
		map[string]any{"name": "job", "run": "echo \"job=$JOB_TOKEN\""},
	}, map[string]any{"env": map[string]any{"JOB_TOKEN": "${{ secrets.TOKEN }}"}}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	if got := actionsStr(actionsStepAt(t, doc, 0).StdoutTail); got != "env=*** ***\n" {
		t.Errorf("结果文件里的输出尾段打过码：%q", got)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); got != "env=*** ***\n" {
		t.Errorf("作业日志里两个密钥都打码：%q", got)
	}
	if got := logDataOf(t, recs, 2, streamOut); got != "direct=*** len=true\n" {
		t.Errorf("直接写进脚本里的密钥：值能用，日志里打码：%q", got)
	}
	if got := logDataOf(t, recs, 3, streamOut); got != "missing=[] same=true\n" {
		t.Errorf("没有的密钥是空串：%q", got)
	}
	if got := logDataOf(t, recs, 4, streamOut); got != "job=***\n" {
		t.Errorf("作业级 env 里的密钥照样打码：%q", got)
	}
	for i, s := range doc.Steps {
		for _, tail := range []string{actionsStr(s.StdoutTail), actionsStr(s.StderrTail)} {
			if strings.Contains(tail, "hunter2") || strings.Contains(tail, "second-value") {
				t.Errorf("第 %d 步的输出尾段里有密钥明文：%q", i+1, tail)
			}
		}
	}
}

// 正则形式的掩码提示（GitHub 任务来源随作业消息下发）：步骤输出里匹配的部分在作业日志与结果文件里都换成 ***。
// 这个工位的正则不支持反向引用、环视：编不过的提示不生效，原因写进运行记录（不写提示的内容）。
func TestActionsRegexMasksAreApplied(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.regexMasks = []string{`key-[a-z]+-[0-9]{4}`, `(back\1)`, `(?<=x)y`}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "one", "run": `echo "auth=key-hunter-4242 plain=hunter2"`},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	if got := actionsStr(actionsStepAt(t, doc, 0).StdoutTail); got != "auth=*** plain=hunter2\n" {
		t.Errorf("结果文件里的输出尾段：%q", got)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); got != "auth=*** plain=hunter2\n" {
		t.Errorf("作业日志里与正则匹配的部分没有打码：%q", got)
	}
	if text := h.logs.String(); !strings.Contains(text, "有些正则形式的掩码提示没有生效") {
		t.Errorf("编不过的提示没有写进运行记录：%s", text)
	}
}

// 作业级的错误说明（结果文件里的 error）可能带着求值出来的值：这一步起不来的原因里有密钥时，同注解一样打码。
func TestActionsJobErrorIsMasked(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	// 密钥的值带反斜杠：拿它当 working-directory 不合规，这一步起不来，原因里带着求值出来的这个值
	h.secrets = map[string]string{"TOKEN": `a\hunter2-token`}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "bad-cwd", "run": "echo hi", "working-directory": "${{ secrets.TOKEN }}"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" || doc.Error == nil {
		t.Fatalf("这一步应该起不来：%s %v", out.Conclusion, doc.Error)
	}
	if got := *doc.Error; !strings.Contains(got, "***") || strings.Contains(got, "hunter2") {
		t.Errorf("作业级的错误说明没有打码：%q", got)
	}
	if got := stepError(t, doc, 0); strings.Contains(got, "hunter2") {
		t.Errorf("步骤的错误说明没有打码：%q", got)
	}
}

// 步骤开始记录里的 shell 字段是求值出来的（shell 可以引用密钥）：与同一条记录里的步骤名一样打码，作业日志里不出现明文。
func TestActionsStepStartShellIsMasked(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "s", "shell": "${{ secrets.TOKEN }}{0}", "run": "echo hi"},
	}, nil))
	recs, raw := readJobLog(t, out.JobLog)
	start, _ := logStepRecs(t, recs, 1)
	if got := start.str("shell"); !strings.Contains(got, "***") || strings.Contains(got, "hunter2") {
		t.Errorf("步骤开始记录里的 shell 没有打码：%q", got)
	}
	if strings.Contains(string(raw), "hunter2-token") {
		t.Errorf("作业日志里有密钥明文")
	}
	if text := h.logs.String(); strings.Contains(text, "hunter2-token") {
		t.Errorf("运行记录里有密钥明文：%s", text)
	}
}

// 作业级 defaults.run.shell / working-directory 求值结果不合规时作业在预检阶段就失败：这段说明会原样进结果文件与
// 「preflight_failed」进度上报，里面带着求值出来的密钥，同样打码。
func TestActionsDefaultsRunErrorIsMasked(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	job := map[string]any{"defaults": map[string]any{"run": map[string]any{"shell": "${{ secrets.TOKEN }}"}}}
	out := h.mustRun(actionsPayload([]any{map[string]any{"name": "s", "run": "echo hi"}}, job))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" || doc.Error == nil {
		t.Fatalf("作业应该在预检阶段失败：%s %v", out.Conclusion, doc.Error)
	}
	if got := *doc.Error; !strings.Contains(got, "***") || strings.Contains(got, "hunter2") {
		t.Errorf("结果文件里的作业级错误说明没有打码：%q", got)
	}
	sawPreflight := false
	for _, p := range h.reports {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "preflight_failed") {
			sawPreflight = true
		}
		if strings.Contains(string(b), "hunter2-token") {
			t.Errorf("进度上报里有密钥明文：%s", clipRunes(string(b), 200))
		}
	}
	if !sawPreflight {
		t.Errorf("没有发出 preflight_failed 的进度上报")
	}
}

// 步骤脚本在一步结束后就删掉（求值后的 run 里可能带着密钥的明文），任务目录里不留。
func TestActionsStepScriptRemovedAfterStep(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "one", "run": "echo one", "shell": "bash"},
		map[string]any{"name": "two", "run": "exit 1", "shell": "bash"},
	}, nil))
	if out.Conclusion != "failure" {
		t.Fatalf("作业结论应是 failure（第二步失败）：%s", out.Conclusion)
	}
	ents, err := os.ReadDir(filepath.Join(h.dir.Host, filepath.FromSlash(actionsStepsDir)))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Errorf("步骤结束后脚本还在任务目录里：%d 个文件", len(ents))
	}
}

// 密钥名不分大小写（同 GitHub）：控制面放进授权范围的是大写的名字，工作流里写小写、混着写都取到同一个值——
// 点取值、下标取值、作业 env、经 with 传给复合动作都一样，打码照旧；各种写法都够不着的密钥仍是空串。
func TestActionsSecretsNameCaseInsensitive(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	// 控制面给的写法（大写）；另一个密钥的值不同，取错了立刻看得出来
	h.secrets = map[string]string{"DEPLOY_TOKEN": "hunter2-token", "SECOND_TOKEN": "second-value"}
	writeTree(t, h, map[string]string{".github/actions/echo/action.yml": echoManifest})
	// 每一步拿到的值放进 TOKEN，与普通变量 EXPECTED 比（密钥值不写进脚本）
	withToken := func(reference string) map[string]any {
		return map[string]any{"TOKEN": "${{ secrets." + reference + " }}", "EXPECTED": "hunter2-token"}
	}
	compare := `echo "got=$([ "$TOKEN" = "$EXPECTED" ] && echo same || echo different)"`
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "dot-lower", "run": compare, "env": withToken("deploy_token")},
		map[string]any{"name": "dot-mixed", "run": compare, "env": withToken("Deploy_Token")},
		map[string]any{"name": "index", "run": compare, "env": map[string]any{"TOKEN": `${{ secrets['deploy_token'] }}`, "EXPECTED": "hunter2-token"}},
		// 下标取值的另一种写法、另一个密钥：小写写法取到的是 SECOND_TOKEN 的值，不会被 DEPLOY_TOKEN 抢了去
		map[string]any{"name": "index-other", "run": compare, "env": map[string]any{"TOKEN": `${{ secrets["SECOND_token"] }}`, "EXPECTED": "second-value"}},
		map[string]any{"name": "contains", "run": `echo "contains=${{ contains(secrets, 'deploy_token') }} ${{ contains(secrets, 'DEPLOY_TOKEN') }} ${{ contains(secrets, 'no_such_secret') }}"`},
		map[string]any{"name": "missing", "run": `echo "missing=[${#MISSING}] contains=${{ contains(secrets, 'deploy_tokenx') }}"`,
			"env": map[string]any{"MISSING": "${{ secrets.no_such_secret }}"}},
		map[string]any{"name": "masked", "run": `echo "masked=$TOKEN job=$([ "$JOB_TOKEN" = "$JOB_EXPECTED" ] && echo same || echo different)"`,
			"env": map[string]any{"TOKEN": "${{ secrets.deploy_token }}"}},
		map[string]any{"name": "with", "uses": "./.github/actions/echo", "with": map[string]any{"text": "${{ secrets.deploy_token }}"}},
	}, map[string]any{"env": map[string]any{"JOB_TOKEN": "${{ secrets.deploy_token }}", "JOB_EXPECTED": "hunter2-token"}}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, raw := readJobLog(t, out.JobLog)
	for i, want := range []string{
		"got=same\n",                   // secrets.deploy_token → DEPLOY_TOKEN
		"got=same\n",                   // secrets.Deploy_Token → DEPLOY_TOKEN
		"got=same\n",                   // secrets['deploy_token'] → DEPLOY_TOKEN
		"got=same\n",                   // secrets["SECOND_token"] → SECOND_TOKEN
		"contains=false false false\n", // contains() 的第一个参数是对象时恒为假（同 GitHub，语料 contains.object）：拿它比不出密钥
		"missing=[0] contains=false\n", // 没有的密钥仍是空串
		"masked=*** job=same\n",        // 经小写写法取到的值照样打码；作业 env 里也一样
	} {
		if got := logDataOf(t, recs, i+1, streamOut); got != want {
			t.Errorf("第 %d 步：%q，期望 %q", i+1, got, want)
		}
	}
	// 经 with 传进复合动作的也是这个值（动作头与子步骤的输出都打码）
	if got := logDataOf(t, recs, 8, streamOut); !strings.HasSuffix(got, "passed=***\n") {
		t.Errorf("复合动作里拿到的值：%q", got)
	}
	for _, text := range []string{string(raw), actionsStr(actionsStepAt(t, doc, 6).StdoutTail)} {
		if strings.Contains(text, "hunter2-token") || strings.Contains(text, "second-value") {
			t.Errorf("作业日志或结果文件里有密钥明文：%q", text)
		}
	}
}

// 复合动作内部看不到 secrets（同 GitHub）：直接引用是求值失败；由调用它的那一步经 with 传进去就可以。
func TestActionsSecretsNotInsideComposite(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	writeTree(t, h, map[string]string{
		".github/actions/leak/action.yml": "name: Leak\nruns:\n  using: composite\n  steps:\n    - run: echo \"inner=${{ secrets.TOKEN }}\"\n      shell: bash\n",
	})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./.github/actions/leak"},
		map[string]any{"uses": "./.github/actions/echo", "with": map[string]any{"text": "${{ secrets.TOKEN }}"}},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" {
		t.Fatalf("第一步失败了，作业结论应是 failure：%s", out.Conclusion)
	}
	if got := stepError(t, doc, 0); !strings.Contains(got, "secrets") {
		t.Errorf("复合动作里直接引用 secrets 应失败并说明原因：%q", got)
	}
	if echo := actionsStepAt(t, doc, 1); echo.Conclusion != "skipped" {
		// 第一步失败之后，没写 if 的步骤记 skipped：换一个顺序验证「经 with 传进去就能用」
		t.Errorf("没写 if 的步骤在失败之后记 skipped：%+v", echo)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); strings.Contains(got, "hunter2") {
		t.Errorf("失败的子步骤的日志里也不该有密钥明文：%q", got)
	}

	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	writeTree(t, h, map[string]string{".github/actions/echo/action.yml": echoManifest})
	out = h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./.github/actions/echo", "with": map[string]any{"text": "${{ secrets.TOKEN }}"}},
	}, nil))
	if echo := actionsStepAt(t, actionsDocOf(t, out), 0); out.Conclusion != "success" || echo.Conclusion != "success" {
		t.Fatalf("经 with 传进去的值能用：%s %+v", out.Conclusion, echo)
	}
	recs, _ = readJobLog(t, out.JobLog)
	got := logDataOf(t, recs, 1, streamOut)
	if !strings.HasSuffix(got, "passed=***\n") || strings.Contains(got, "hunter2") {
		t.Errorf("传进动作里的密钥：动作头的 with 与子步骤的输出都打码：%q", got)
	}
}

const echoManifest = "name: Echo\ninputs:\n  text:\n    required: true\nruns:\n  using: composite\n  steps:\n    - run: echo \"passed=$TEXT\"\n      shell: bash\n      env:\n        TEXT: ${{ inputs.text }}\n"
