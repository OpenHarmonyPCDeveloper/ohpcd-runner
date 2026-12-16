// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// GitHub 任务来源的作业：作业令牌（Context.GitHubToken）、随作业消息下发的掩码提示（Context.Masks）与给步骤进程的
// 服务环境变量（Context.ActionServiceEnv / StepServiceEnv）。
// 这几个测试里的令牌、掩码值都是编出来的占位值。

const testJobToken = "job-token-for-tests"

// 作业令牌进 github.token；没有作业令牌的作业（控制面的任务）取到空串，同从前。
func TestActionsGitHubTokenInContext(t *testing.T) {
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	job := actionsParsed(t, []any{map[string]any{"run": "echo ok"}}, nil)
	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"有作业令牌", testJobToken},
		{"没有作业令牌", ""},
	} {
		tok := tc.tok
		c := &Context{
			Task: &protocol.ClaimedTask{TaskID: actionsTestTaskID, Type: actionsType, Payload: actionsJSON(t, actionsPayload(nil, nil)),
				IsolationRequirement: isolation.Strong},
			Dir: h.dir, Backend: h.backend, Log: logx.New(h.logs, logx.Debug, nil), Ctx: context.Background(), GitHubToken: tok,
		}
		r, problem, err := newActionsRun(c, job, h.windows)
		if err != nil || problem != "" {
			t.Fatalf("%s：newActionsRun：%v %s", tc.name, err, problem)
		}
		got, has := r.github["token"]
		if tc.tok == "" {
			if has && got != nil {
				t.Errorf("%s：github.token 应该取到空，得到 %#v", tc.name, got)
			}
		} else if got != any(tc.tok) {
			t.Errorf("%s：github.token 取到 %#v，want %q", tc.name, got, tc.tok)
		}
	}
}

// 内置 actions/checkout 的 token 与 github-server-url：没有作业令牌的作业里一律不支持；有作业令牌的作业里，
// token 写的就是本作业的令牌、站点是 github.com 才接受。
func TestCheckoutProblemWithJobToken(t *testing.T) {
	for _, tc := range []struct {
		name     string
		with     map[string]string
		jobToken string
		want     string // 问题里的位置；空 = 没有问题
	}{
		{"没有作业令牌时写了令牌", map[string]string{"token": testJobToken}, "", "steps[1].with.token"},
		{"没有作业令牌时写了站点", map[string]string{"github-server-url": "https://github.com"}, "", "steps[1].with.github-server-url"},
		{"令牌是本作业的", map[string]string{"token": testJobToken}, testJobToken, ""},
		{"令牌是别的值", map[string]string{"token": "another-value"}, testJobToken, "steps[1].with.token"},
		{"站点是 github.com", map[string]string{"github-server-url": "https://github.com"}, testJobToken, ""},
		{"站点是别的地址", map[string]string{"github-server-url": "https://example.com"}, testJobToken, "steps[1].with.github-server-url"},
	} {
		for _, static := range []bool{true, false} {
			problem, unsupported := checkoutProblem(tc.with, "steps[1]", static, tc.jobToken)
			if tc.want == "" && problem != "" {
				t.Errorf("%s（预检 %v）：不该有问题，得到 %q", tc.name, static, problem)
			}
			if tc.want != "" && (!unsupported || !strings.HasPrefix(problem, tc.want)) {
				t.Errorf("%s（预检 %v）：得到 %q、%v，want 以 %q 开头的「不支持」", tc.name, static, problem, unsupported, tc.want)
			}
		}
	}
	// 值里带表达式的输入在预检时判不了，运行时（求出来之后）再判
	if problem, _ := checkoutProblem(map[string]string{"token": "${{ github.token }}"}, "steps[1]", true, ""); problem != "" {
		t.Errorf("预检时不该判带表达式的输入：%q", problem)
	}
}

// 有作业令牌的作业：脚本里取到的 github.token 是本作业的令牌，作业日志与结果文件里都是打码后的值；随消息下发的掩码提示
// 同样不出现；内置 checkout 写上令牌（本作业的）与站点（github.com）被接受，照常检出。
func TestActionsGitHubJobTokenAndMasks(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	tok := testJobToken
	h.jobToken = tok
	h.masks = []string{"mask-hint-value"}
	h.source = &fakeSource{data: buildTarGz(t, tgzEntry{name: "README.md", body: "hello\n"})}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "actions/checkout@v4", "id": "co",
			"with": map[string]any{"token": "${{ github.token }}", "github-server-url": "${{ github.server_url }}"}},
		map[string]any{"name": "token", "run": "printf 'seen=%s same=%s\\n' \"${{ github.token != '' }}\" \"${{ github.token == github.token }}\""},
		map[string]any{"name": "direct", "run": "printf '%s\\n' \"${{ github.token }}\" mask-hint-value"},
	}, withSource(nil, availableSource)))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	if !h.exists("README.md") {
		t.Error("内置 checkout 没有检出源码")
	}
	recs, raw := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 2, streamOut); got != "seen=true same=true\n" {
		t.Errorf("github.token 取到的值：%q", got)
	}
	// printf 的格式对两个参数各用一遍：作业令牌与掩码提示各占一行
	if got := logDataOf(t, recs, 3, streamOut); got != "***\n***\n" {
		t.Errorf("作业令牌与掩码提示的值都应该打码：%q", got)
	}
	if tail := actionsStr(actionsStepAt(t, doc, 2).StdoutTail); tail != "***\n***\n" {
		t.Errorf("结果文件里的输出尾段：%q", tail)
	}
	result, err := json.Marshal(out.Result)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"作业日志": string(raw), "结果文件": string(result)} {
		for _, plain := range []string{testJobToken, "mask-hint-value"} {
			if strings.Contains(text, plain) {
				t.Errorf("%s里有没打码的值 %q", name, plain)
			}
		}
	}
}

// 没有作业令牌的作业（控制面的任务）：内置 checkout 写上别的令牌——写的是字面值时预检就拦下整个作业；
// 写的是表达式时由这一步如实报告，后面的步骤不跑。
func TestActionsCheckoutOtherTokenWithoutJobToken(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.source = &fakeSource{data: buildTarGz(t, tgzEntry{name: "README.md", body: "hello\n"})}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"token": "some-other-credential"}},
	}, withSource(nil, availableSource)))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" || doc.Error == nil || !strings.Contains(*doc.Error, "unsupported: steps[1].with.token") {
		t.Fatalf("预检应当拦下这个作业：%s %+v", out.Conclusion, doc)
	}

	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	h.source = &fakeSource{data: buildTarGz(t, tgzEntry{name: "README.md", body: "hello\n"})}
	out = h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"token": "${{ 'some-other-credential' }}"}},
		map[string]any{"run": "touch ran.txt"},
	}, withSource(nil, availableSource)))
	doc = actionsDocOf(t, out)
	if out.Conclusion != "failure" || doc.Conclusion != "failure" {
		t.Fatalf("应当是作业失败：%s %+v", out.Conclusion, doc)
	}
	if got := stepError(t, doc, 0); !strings.Contains(got, "unsupported: steps[1].with.token") {
		t.Errorf("失败说明：%q", got)
	}
	if s := actionsStepAt(t, doc, 1); s.Conclusion != "skipped" || h.exists("ran.txt") {
		t.Errorf("检出失败后后面的步骤不跑：%+v", s)
	}
}

// GitHub 任务来源的作业里，引用写的是分支 / 标签的远端动作不去连 github.com 解析版本（工位多半连不上，
// 连不上时要等到超时）：按写的版本交给下载通道，由 GitHub 的接口在取压缩包时解析。
func TestActionsGitHubSourceSkipsGitLookup(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	tok := testJobToken
	h.jobToken = tok
	dl := &fakeDownload{serve: func(rawURL string) ([]byte, error) {
		if strings.HasSuffix(rawURL, "/acme/act/tar.gz/v1") {
			return repoArchive(t, "act-v1", map[string]string{
				"action.yml": "runs:\n  using: composite\n  steps:\n    - run: echo hi\n      shell: bash\n"}), nil
		}
		return nil, Fail("找不到这个动作（HTTP 404）：" + rawURL)
	}}
	h.download = dl.fetch
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "acme/act@v1"}}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc)
	}
	if len(dl.urls) != 1 || dl.urls[0] != "https://codeload.github.com/acme/act/tar.gz/v1" {
		t.Fatalf("交给下载通道的地址不对：%q", dl.urls)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); !strings.Contains(got, "Download action repository 'acme/act@v1' (SHA is resolved by GitHub)") {
		t.Errorf("作业日志里应当写明版本由 GitHub 解析：%q", got)
	}
}

// 服务环境变量的两份（Context.ActionServiceEnv / StepServiceEnv，同官方客户端给步骤进程设置的那几个）。
const (
	testServiceAction = "https://pipelines.example.test/"
	testServiceStep   = "https://tokens.example.test/"
)

// 服务环境变量进了步骤进程的环境：run 步骤（包括复合动作里面的）只有每一步都有的那几个，JS 动作步骤才另有运行服务与
// 结果服务的地址；步骤自己写的同名变量盖不过它们（同官方客户端：它们在步骤的 env 合并之后才设）；它们不进 env 上下文。
// 下面的地址都是编出来的。
func TestActionsServiceEnv(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.actionServiceEnv = map[string]string{"ACTIONS_RUNTIME_URL": testServiceAction, "ACTIONS_RESULTS_URL": "https://results.example.test/"}
	h.stepServiceEnv = map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": testServiceStep}
	dl := &fakeDownload{serve: func(string) ([]byte, error) {
		return repoArchive(t, "act", map[string]string{"action.yml": "runs:\n  using: composite\n  steps:\n" +
			"    - run: printf 'inner=%s %s\\n' \"$ACTIONS_ID_TOKEN_REQUEST_URL\" \"${ACTIONS_RUNTIME_URL:-unset}\" > inner.txt\n      shell: bash\n"}), nil
	}}
	h.download = dl.fetch
	out := h.mustRun(actionsBashPayload([]any{
		// run 步骤的 env 里写了申请身份令牌的地址：盖不过服务环境变量；写了运行服务的地址：run 步骤本来没有这个变量，照它写的设
		map[string]any{"name": "env", "env": map[string]any{"ACTIONS_ID_TOKEN_REQUEST_URL": "written-by-the-step", "ACTIONS_RUNTIME_URL": "written-by-the-step"},
			"run": `printf 'url=%s results=%s id=%s\n' "$ACTIONS_RUNTIME_URL" "${ACTIONS_RESULTS_URL:-unset}" "$ACTIONS_ID_TOKEN_REQUEST_URL" > env.txt`},
		map[string]any{"name": "context", "run": `printf 'ctx=%s\n' "${{ env.ACTIONS_ID_TOKEN_REQUEST_URL || 'not-in-context' }}" >> env.txt`},
		map[string]any{"uses": "acme/act@" + usesTestSHA},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	want := "url=written-by-the-step results=unset id=" + testServiceStep + "\nctx=not-in-context\n"
	if got := string(h.file("env.txt")); got != want {
		t.Errorf("run 步骤看到的环境变量：\n got %q\nwant %q", got, want)
	}
	if got := string(h.file("inner.txt")); got != "inner="+testServiceStep+" unset\n" {
		t.Errorf("复合动作里面的 run 步骤看到的环境变量：%q", got)
	}
	// 没有给服务环境变量的作业（控制面的任务）：这些变量都不设
	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	out = h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": `printf 'url=%s id=%s\n' "${ACTIONS_RUNTIME_URL:-unset}" "${ACTIONS_ID_TOKEN_REQUEST_URL:-unset}" > env.txt`},
	}, nil))
	if got := string(h.file("env.txt")); out.Conclusion != "success" || got != "url=unset id=unset\n" {
		t.Errorf("没有服务环境变量的作业：%s %q", out.Conclusion, got)
	}
}

// JS 动作步骤另有运行服务与结果服务的地址（同官方客户端的 NodeScriptActionHandler）。
func TestJSActionServiceEnv(t *testing.T) {
	skipWithoutBash(t)
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("PATH 上没有 node")
	}
	h := newActionsHarness(t, actionsBasePath(t, "bash", "node"))
	h.actionServiceEnv = map[string]string{"ACTIONS_RUNTIME_URL": testServiceAction, "ACTIONS_RESULTS_URL": "https://results.example.test/"}
	h.stepServiceEnv = map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": testServiceStep}
	dl := &fakeDownload{serve: func(string) ([]byte, error) {
		return repoArchive(t, "act", map[string]string{"action.yml": jsManifest, "index.js": "console.log('runtime=' + process.env.ACTIONS_RUNTIME_URL + ' results=' + process.env.ACTIONS_RESULTS_URL + ' id=' + process.env.ACTIONS_ID_TOKEN_REQUEST_URL + ' path=' + (process.env.GITHUB_ACTION_PATH ? 'set' : 'unset'));\n"}), nil
	}}
	h.download = dl.fetch
	// 这一步的 env 里也写了运行服务的地址：盖不过服务环境变量
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "acme/js-act@" + usesTestSHA, "with": map[string]any{"who": "ci"},
		"env": map[string]any{"ACTIONS_RUNTIME_URL": "written-by-the-step"}}}, nil))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if out.Conclusion != "success" || step.Conclusion != "success" {
		t.Fatalf("JS 动作没跑成：%s %+v", out.Conclusion, step)
	}
	want := "runtime=" + testServiceAction + " results=https://results.example.test/ id=" + testServiceStep + " path=set\n"
	if got := actionsStr(step.StdoutTail); !strings.HasSuffix(got, want) {
		t.Errorf("JS 动作看到的环境变量：\n got %q\nwant 以 %q 结尾", got, want)
	}
}
