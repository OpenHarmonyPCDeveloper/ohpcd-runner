// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/expr"
)

// sampleJob 是一份按线上写法拼出来的作业消息——小驼峰的字段名、带类型标记的 contextData 与模板记号（token.go）、
// 整数与字符串两种写法的枚举值。里面的令牌、端点凭据都是编出来的占位值。
const sampleJob = `{
  "messageType": "RunnerJobRequest",
  "plan": {"planId": "plan-1", "planType": "Plan", "version": 8},
  "timeline": {"id": "tl-1", "changeId": 1},
  "jobId": "job-1",
  "jobDisplayName": "build",
  "jobName": "build",
  "requestId": 7,
  "lockedUntil": "0001-01-01T00:00:00",
  "resources": {"endpoints": [
    {"name": "github", "url": "https://github.com", "authorization": {"scheme": "OAuth", "parameters": {"AccessToken": "endpoint-auth-one"}}, "data": {"workflow": "CI"}},
    {"name": "SystemVssConnection", "url": "https://pipelines.actions.githubusercontent.com/tenant",
     "authorization": {"scheme": "OAuth", "parameters": {"AccessToken": "endpoint-auth-two"}}, "isShared": true, "isReady": true}
  ]},
  "contextData": {
    "github": {"t": 2, "d": [
      {"k": "repository", "v": "octo/hello"},
      {"k": "ref", "v": "refs/heads/main"},
      {"k": "sha", "v": "abc123"},
      {"k": "ref_protected", "v": {"t": 3, "b": true}},
      {"k": "run_number", "v": {"t": 4, "n": 12}},
      {"k": "event", "v": {"t": 2, "d": [{"k": "action", "v": "opened"}]}},
      {"k": "legacy_form", "v": {"s": "old style"}}
    ]},
    "matrix": {"t": 2, "d": [{"k": "os", "v": {"t": 1, "a": [{"t": 0, "s": "linux"}, "linux"]}}]},
    "needs": {"t": 5, "d": [{"k": "build", "v": {"t": 2, "d": [{"k": "result", "v": "success"}]}}]},
    "inputs": {},
    "bare": "plain string"
  },
  "mask": [{"type": "regex", "value": "token [a-z]+"}, {"type": 1, "value": "ignored"}],
  "environmentVariables": [
    {"type": 2, "map": [{"Key": {"lit": "CI", "type": 0}, "Value": {"col": 9, "file": 0, "line": 4, "lit": "true", "type": 0}},
                        {"Key": "JOB_ENV", "Value": "one"}, {"Key": "flag", "Value": true},
                        {"Key": "n", "Value": {"type": 6, "num": 1.50}}, {"Key": "NONE", "Value": {"type": 7}}]},
    {"type": 2, "map": [{"Key": "Job_Env", "Value": "two"}]}
  ],
  "defaults": [
    {"type": 2, "map": [{"Key": "run", "Value": {"type": 2, "map": [{"Key": "shell", "Value": "bash"}]}}]},
    {"type": 2, "map": [{"Key": "run", "Value": {"type": 2, "map": [{"Key": "shell", "Value": "sh"}, {"Key": "working-directory", "Value": "src"}]}}]}
  ],
  "jobOutputs": {"type": 2, "map": [{"Key": "version", "Value": {"type": 3, "expr": "steps.x.outputs.v"}}, {"Key": "plain", "Value": "text"}]},
  "variables": {
    "system.github.token": {"value": "job-token-for-tests", "isSecret": true},
    "system.debug": {"value": "false"},
    "DEPLOY_KEY": {"value": "line one\nline two", "isSecret": true},
    "EMPTY_SECRET": {"value": "", "isSecret": true},
    "plain": {"value": "text"}
  },
  "steps": [
    {"displayName": "Run echo", "type": "action", "reference": {"type": "script"}, "contextName": "__run",
     "inputs": {"type": 2, "map": [{"Key": "script", "Value": "echo hi"}, {"Key": "shell", "Value": "sh"},
                                   {"Key": "workingDirectory", "Value": "sub"}]},
     "environment": {"type": 2, "map": [{"Key": "STEP_ENV", "Value": "a"}]}},
    {"displayName": "Run actions/checkout@v4", "type": 4,
     "reference": {"type": 1, "name": "actions/checkout", "ref": "v4", "repositoryType": "github"},
     "contextName": "checkout-step", "condition": "success()"},
    {"displayName": "Run local", "displayNameToken": {"col": 3, "file": 0, "line": 7, "lit": "Run ${{ inputs.who }}", "type": 0}, "type": "action",
     "reference": {"type": "repository", "repositoryType": "self", "path": "./.github/actions/x"},
     "contextName": "local", "inputs": {"type": 2, "map": [{"Key": "who", "Value": {"type": 3, "expr": "github.actor"}}]},
     "continueOnError": {"type": 3, "expr": "false"}, "timeoutInMinutes": {"type": 6, "num": 5}},
    {"displayName": "disabled", "enabled": false, "type": "action", "reference": {"type": "script"},
     "contextName": "__run_2", "inputs": {"type": 2, "map": [{"Key": "script", "Value": "true"}]}, "continueOnError": {"type": 5, "bool": false}},
    {"displayName": "docker", "type": "action", "reference": {"type": 2, "image": "alpine:3"}, "contextName": "__docker"},
    {"displayName": "subdir action", "type": "action",
     "reference": {"type": "repository", "name": "octo/tools", "path": "/setup/", "ref": "main", "repositoryType": "github"},
     "contextName": "__tools", "inputs": {"type": 2}},
    {"displayName": "same repo action", "type": "action",
     "reference": {"type": "repository", "repositoryType": "selfRepository", "path": "$/tools/setup"},
     "contextName": "__sametools", "inputs": null}
  ]
}`

// dockerRef 是样例消息里 Docker 动作那一步的引用；按情形换成别的写法来看换算怎么处理。
const dockerRef = `"type": "action", "reference": {"type": 2, "image": "alpine:3"},`

const sampleJobToken = "job-token-for-tests"

func decodeSample(t *testing.T) *JobMessage {
	t.Helper()
	return mustDecode(t, sampleJob)
}

func mustDecode(t *testing.T, raw string) *JobMessage {
	t.Helper()
	msg, err := DecodeJobMessage([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeJobMessage：%v", err)
	}
	return msg
}

// sameSet：两组值作为集合相同（打码的值不讲究顺序）。
func sameSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	a, b := append([]string(nil), got...), append([]string(nil), want...)
	sort.Strings(a)
	sort.Strings(b)
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func TestDecodeJobMessage(t *testing.T) {
	msg := decodeSample(t)
	if msg.JobID != "job-1" || msg.JobName != "build" || msg.Plan.PlanID != "plan-1" || msg.Timeline.ID != "tl-1" || msg.RequestID != 7 {
		t.Errorf("顶层字段读错：%+v", msg)
	}
	// contextData 还原成普通的值
	github := msg.ContextData["github"].(map[string]any)
	if github["repository"] != "octo/hello" || github["ref_protected"] != true || github["run_number"] != float64(12) {
		t.Errorf("github 上下文：%#v", github)
	}
	if event := github["event"].(map[string]any); event["action"] != "opened" {
		t.Errorf("嵌套的对象：%#v", github["event"])
	}
	if github["legacy_form"] != "old style" {
		t.Errorf("没有类型标记的对象按字符串读：%#v", github["legacy_form"])
	}
	if m := msg.ContextData["matrix"].(map[string]any); m["os"].([]any)[0] != "linux" || m["os"].([]any)[1] != "linux" {
		t.Errorf("数组：%#v", m)
	}
	if needs := msg.ContextData["needs"].(map[string]any); needs["build"].(map[string]any)["result"] != "success" {
		t.Errorf("区分大小写的对象：%#v", needs)
	}
	if msg.ContextData["bare"] != "plain string" {
		t.Errorf("标量：%#v", msg.ContextData["bare"])
	}
	// 枚举的两种写法、缺省值
	if !msg.Steps[0].IsAction() || !msg.Steps[0].Reference.IsScript() || msg.Steps[0].ContextName != "__run" {
		t.Errorf("字符串写法的枚举：%+v", msg.Steps[0])
	}
	if !msg.Steps[1].IsAction() || !msg.Steps[1].Reference.IsRepository() {
		t.Errorf("整数写法的枚举：%+v", msg.Steps[1])
	}
	if !msg.Steps[4].Reference.IsContainer() {
		t.Errorf("容器引用：%+v", msg.Steps[4].Reference)
	}
	for i := range msg.Steps {
		if want := i != 3; msg.Steps[i].IsEnabled() != want {
			t.Errorf("第 %d 步 IsEnabled = %v，want %v", i+1, msg.Steps[i].IsEnabled(), want)
		}
	}
	if !msg.Mask[0].Type.is(2, "regex") || !msg.Mask[1].Type.is(1, "variable") {
		t.Errorf("掩码提示的类型：%+v", msg.Mask)
	}
	// 模板记号里的非字符串标量收成文字；null 记号是空串；只要一个值的位置上是对象或数组记号才算读不出来
	env := msg.EnvironmentVariables[0]
	if env["CI"] != "true" || env["flag"] != "true" || env["n"] != "1.5" || env["NONE"] != "" {
		t.Errorf("作业级环境变量：%#v", env)
	}
	if _, err := DecodeJobMessage([]byte(`{"steps":[{"inputs":{"type":2,"map":[{"Key":"a","Value":{"b":1}}]}}]}`)); !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("嵌套的值应当读不出来，得到 %v", err)
	}
	if _, err := DecodeJobMessage([]byte(`{"jobId":"x"}`)); !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("缺 plan / timeline 应当报错，得到 %v", err)
	}
	if _, err := DecodeJobMessage([]byte(`{"contextData":{"a":{"t":9}}}`)); !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("不认识的类型标记应当报错，得到 %v", err)
	}
	if _, err := DecodeJobMessage([]byte(`{`)); !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("不是 JSON 应当报错，得到 %v", err)
	}
}

func TestConvertJob(t *testing.T) {
	plan, err := ConvertJob(decodeSample(t))
	if err != nil {
		t.Fatalf("ConvertJob：%v", err)
	}
	if plan.Token != sampleJobToken || plan.Repo != "octo/hello" || plan.Ref != "refs/heads/main" || plan.SHA != "abc123" {
		t.Errorf("作业令牌 / 仓库 / 版本：%q %q %q %q", plan.Token, plan.Repo, plan.Ref, plan.SHA)
	}
	// 样例里的端点只有地址与凭据：JS 动作步骤拿到这两个，别的服务环境变量都不设
	if len(plan.ActionServiceEnv) != 2 || plan.ActionServiceEnv["ACTIONS_RUNTIME_URL"] != "https://pipelines.actions.githubusercontent.com/tenant" ||
		plan.ActionServiceEnv["ACTIONS_RUNTIME_TOKEN"] != "endpoint-auth-two" {
		t.Errorf("JS 动作步骤的服务环境变量：%#v", plan.ActionServiceEnv)
	}
	if len(plan.StepServiceEnv) != 0 {
		t.Errorf("端点上没有申请身份令牌的地址时，run 步骤没有服务环境变量：%#v", plan.StepServiceEnv)
	}
	// 作业令牌不进 secrets 上下文；空的密钥在上下文里取到空串，不登记打码
	if len(plan.Secrets) != 2 || plan.Secrets["DEPLOY_KEY"] != "line one\nline two" || plan.Secrets["EMPTY_SECRET"] != "" {
		t.Errorf("secrets 上下文：%#v", plan.Secrets)
	}
	wantMasks := []string{sampleJobToken, base64.StdEncoding.EncodeToString([]byte("x-access-token:" + sampleJobToken)),
		"line one\nline two", "line one", "line two", "endpoint-auth-one", "endpoint-auth-two", "token [a-z]+"}
	if !sameSet(plan.Masks, wantMasks) {
		t.Errorf("打码的值：%q，want %q", plan.Masks, wantMasks)
	}
	// 正则形式的掩码提示原样交给执行器（按行匹配），原文同时登记成要打码的值
	if !sameSet(plan.RegexMasks, []string{"token [a-z]+"}) {
		t.Errorf("正则形式的掩码提示：%q", plan.RegexMasks)
	}

	if plan.Payload["type"] != "ci.actions" {
		t.Errorf("任务类型：%v", plan.Payload["type"])
	}
	job := plan.Payload["job"].(map[string]any)
	if job["id"] != "build" || job["name"] != "build" {
		t.Errorf("作业 id / 名字：%v %v", job["id"], job["name"])
	}
	// 载荷里的对象都是 map[string]any（同 JSON 解出来的样子）：执行器按这个形状读，换成 map[string]string 它不认。
	if env := job["env"].(map[string]any); env["CI"] != "true" || env["flag"] != "true" || env["n"] != "1.5" ||
		len(env) != 5 || env["Job_Env"] != "two" || env["NONE"] != "" {
		t.Errorf("作业级环境变量（后面的层覆盖前面的，只差大小写算同一个）：%#v", job["env"])
	}
	if d := job["defaults"].(map[string]any)["run"].(map[string]any); d["shell"] != "sh" || d["working-directory"] != "src" {
		t.Errorf("defaults.run：%#v", job["defaults"])
	}
	if o := job["outputs"].(map[string]any); o["version"] != "${{ steps.x.outputs.v }}" {
		t.Errorf("作业输出：%#v", job["outputs"])
	}
	// with、步骤的 env 也一样（执行器读 with、env 时要求对象是 map[string]any，否则报「必须是对象」）。
	stepMaps := func(v any) map[string]any { return v.(map[string]any) }
	if stepMaps(job["steps"].([]any)[0])["env"].(map[string]any)["STEP_ENV"] != "a" {
		t.Errorf("步骤的环境变量：%#v", job["steps"].([]any)[0])
	}
	if with, ok := stepMaps(job["steps"].([]any)[1])["with"].(map[string]any); !ok || len(with) != 0 {
		t.Errorf("uses 步骤的 with：%#v，应该是空对象", job["steps"].([]any)[1])
	}
	context := job["context"].(map[string]any)
	if context["github"].(map[string]any)["repository"] != "octo/hello" || context["needs"] == nil || context["inputs"] == nil {
		t.Errorf("上下文根：%#v", context)
	}
	if _, has := context["vars"]; has {
		t.Errorf("消息里没有的上下文根不应该出现：%#v", context)
	}
	if m := job["matrix"].(map[string]any); m["os"].([]any)[0] != "linux" {
		t.Errorf("matrix 上下文：%#v", job["matrix"])
	}
	source := job["source"].(map[string]any)
	if source["available"] != true || source["repository"] != "octo/hello" || source["ref"] != "refs/heads/main" || source["sha"] != "abc123" {
		t.Errorf("源码说明：%#v", source)
	}

	steps := job["steps"].([]any)
	if len(steps) != 7 {
		t.Fatalf("步骤数：%d，want 7", len(steps))
	}
	want := []map[string]any{
		{"run": "echo hi", "shell": "sh", "working-directory": "sub", "env": map[string]string{"STEP_ENV": "a"}, "name": "Run echo"},
		{"uses": "actions/checkout@v4", "with": map[string]string{}, "id": "checkout-step", "name": "Run actions/checkout@v4", "if": "success()"},
		{"uses": "./.github/actions/x", "with": map[string]string{"who": "${{ github.actor }}"}, "id": "local", "name": "Run ${{ inputs.who }}",
			"continue-on-error": "false", "timeout-minutes": float64(5)},
		{"run": "true", "name": "disabled", "if": false},
		{"uses": "docker://alpine:3", "name": "docker"},
		{"uses": "octo/tools/setup@main", "with": map[string]string{}, "name": "subdir action"},
		{"uses": "$/tools/setup", "with": map[string]string{}, "name": "same repo action"},
	}
	for i, step := range steps {
		got, _ := json.Marshal(step)
		exp, _ := json.Marshal(want[i])
		if string(got) != string(exp) {
			t.Errorf("第 %d 步：\n got %s\nwant %s", i+1, got, exp)
		}
	}
}

// 运行服务给出的作业消息，类型是 RunnerJobRequest；旧版接口给出的作业消息类型是 PipelineAgentJobRequest。两种都是作业。
func TestConvertJobAcceptsBothJobMessageTypes(t *testing.T) {
	const anchor = `"messageType": "RunnerJobRequest",`
	if strings.Count(sampleJob, anchor) != 1 {
		t.Fatal("样例里找不到消息类型")
	}
	for _, typ := range []string{"RunnerJobRequest", "PipelineAgentJobRequest", "runnerjobrequest"} {
		msg := mustDecode(t, strings.Replace(sampleJob, anchor, `"messageType": "`+typ+`",`, 1))
		if _, err := ConvertJob(msg); err != nil {
			t.Errorf("消息类型 %s：%v", typ, err)
		}
	}
}

// 工作流里带 ${{ }} 的值，GitHub 在服务端处理成了记号：文字与表达式混排的值（run 步骤的脚本最常见）整个是一个表达式记号，
// 写法是 format('…{0}…', 各表达式)——格式串里的花括号写成两个，单引号写成两个（2026-12-13 实测）。换算后交给执行器的
// 是 ${{ 表达式 }}，执行器求值得到原来的值——与官方客户端在工位上把这个记号当表达式求值相同。
func TestConvertJobKeepsExpressionsAsTemplates(t *testing.T) {
	const script = "set -eu\nhold=\"{0}\"\ncase \"$hold\" in ''''|*[!0-9]*) hold=0 ;; esac\necho {{brace}}\n"
	raw, _ := json.Marshal(script) // 消息里格式串的 JSON 写法：换行写成 \n、双引号写成 \"
	quoted := string(raw)
	msg := mustDecode(t, `{"jobId":"job-1","plan":{"planId":"plan-1"},"timeline":{"id":"tl-1"},
	  "contextData":{"github":{"t":2,"d":[{"k":"repository","v":"octo/hello"}]},"inputs":{"t":2,"d":[{"k":"hold_seconds","v":"120"}]}},
	  "variables":{"system.github.token":{"value":"`+sampleJobToken+`","isSecret":true}},
	  "steps":[{"type":"action","reference":{"type":"script"},"contextName":"wait",
	    "displayNameToken":{"type":3,"expr":"format('Wait {0}s', inputs.hold_seconds)"},
	    "inputs":{"type":2,"map":[{"Key":"script","Value":{"type":3,"file":0,"line":7,"col":9,
	      "expr":"format('`+quoted[1:len(quoted)-1]+`', inputs.hold_seconds)"}},
	      {"Key":"shell","Value":"sh"}]},
	    "environment":{"type":2,"map":[{"Key":"WHO","Value":{"type":3,"expr":"github.actor"}}]}}]}`)
	plan, err := ConvertJob(msg)
	if err != nil {
		t.Fatalf("ConvertJob：%v", err)
	}
	step := plan.Payload["job"].(map[string]any)["steps"].([]any)[0].(map[string]any)
	wantRun := "${{ format('" + script + "', inputs.hold_seconds) }}"
	if step["run"] != wantRun {
		t.Errorf("run：\n got %q\nwant %q", step["run"], wantRun)
	}
	if env := step["env"].(map[string]any); env["WHO"] != "${{ github.actor }}" {
		t.Errorf("env：%#v", env)
	}
	if step["name"] != "${{ format('Wait {0}s', inputs.hold_seconds) }}" {
		t.Errorf("name：%#v", step["name"])
	}
	// 交给执行器之后：整个 run 是一个表达式，求值得到原来的脚本（占位换成值，两个花括号与两个单引号各还原成一个）
	ctx := map[string]any{"inputs": map[string]any{"hold_seconds": "120"}, "github": map[string]any{"actor": "octocat"}}
	opt := expr.EvalOptions{AllowedRoots: []string{"inputs", "github"}}
	rendered, err := expr.RenderTemplate(step["run"].(string), ctx, opt)
	if err != nil {
		t.Fatalf("执行器求值 run：%v", err)
	}
	// 工作流文件里这一步的脚本原文（表达式换成值之后应当与它逐字相同）
	const original = "set -eu\nhold=\"120\"\ncase \"$hold\" in ''|*[!0-9]*) hold=0 ;; esac\necho {brace}\n"
	if rendered != original {
		t.Errorf("求值结果：\n got %q\nwant %q", rendered, original)
	}
	rendered, err = expr.RenderTemplate(step["name"].(string), ctx, opt)
	if err != nil || rendered != "Wait 120s" {
		t.Errorf("展示名求值：%q，%v", rendered, err)
	}
}

// 执行器做不了的写法与读不懂的消息，换算时报错，不近似也不跳过。
func TestConvertJobRejects(t *testing.T) {
	// 换在消息顶层（requestId 后面）的几种情形
	for _, c := range []struct {
		name, patch, text string
	}{
		{"作业容器", `"jobContainer":{"image":"node:20"},`, "作业要求在容器里运行"},
		{"服务容器", `"jobServiceContainers":{"redis":{"image":"redis"}},`, "作业要求在容器里运行"},
		{"不是作业的消息", `"messageType":"PipelineAgentJobCancel",`, "不是作业"},
	} {
		anchor := `"requestId": 7,`
		if strings.Count(sampleJob, anchor) != 1 {
			t.Fatal("样例里找不到 requestId")
		}
		_, err := ConvertJob(mustDecode(t, strings.Replace(sampleJob, anchor, anchor+c.patch, 1)))
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s：得到 %v", c.name, err)
		}
	}
	// 换在某一步上的几种情形
	if strings.Count(sampleJob, dockerRef) != 1 {
		t.Fatal("样例里找不到 Docker 动作那一步的引用")
	}
	for _, c := range []struct {
		name, patch, text string
		want              error
	}{
		{"后台步骤", `"background":true,`, "后台步骤", ErrUnsupported},
		{"并行组里的步骤", `"parallelGroupId":"g1",`, "后台步骤", ErrUnsupported},
		{"不是动作步骤", `"type":5,`, "不是动作步骤", ErrUnsupported},
		{"不认识的引用类型", `"type":"action","reference":{"type":"other"},`, "不认识", ErrUnsupported},
		{"不认识的仓库类型", `"type":"action","reference":{"type":"repository","repositoryType":"TfsGit","name":"a/b","ref":"v1"},`, "不认识", ErrUnsupported},
		{"本仓库动作没有路径", `"type":"action","reference":{"type":"repository","repositoryType":"self"},`, "没有说明路径", ErrBadJobMessage},
		{"远端动作没有版本", `"type":"action","reference":{"type":"repository","repositoryType":"github","name":"a/b"},`, "没有说明引用哪个动作", ErrBadJobMessage},
	} {
		raw := strings.Replace(sampleJob, dockerRef, `"type": "action", `+c.patch, 1)
		_, err := ConvertJob(mustDecode(t, raw))
		if !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s：得到 %v", c.name, err)
		}
	}
	// jobContainer 写成 null（或者带着位置信息的 null 记号）不算要求容器
	if plan, err := ConvertJob(mustDecode(t, strings.Replace(sampleJob, `"requestId": 7,`, `"jobContainer":null,"requestId": 7,`, 1))); err != nil || plan == nil {
		t.Errorf("jobContainer 为 null 不应当报错：%v", err)
	}
	if plan, err := ConvertJob(mustDecode(t, strings.Replace(sampleJob, `"requestId": 7,`, `"jobServiceContainers":{"type":7,"file":1},"requestId": 7,`, 1))); err != nil || plan == nil {
		t.Errorf("null 记号不应当算要求容器：%v", err)
	}
	if _, err := ConvertJob(mustDecode(t, strings.Replace(sampleJob, `"github": {"t": 2, "d": [`, `"githubx": {"t": 2, "d": [`, 1))); !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("没有 github 上下文应当报错，得到 %v", err)
	}
	if _, err := ConvertJob(mustDecode(t, `{"jobId":"j","plan":{"planId":"p","scopeIdentifier":"s"},"timeline":{"id":"t"},"contextData":{"github":{"t":2,"d":[]}}}`)); !errors.Is(err, ErrUnsupported) {
		t.Errorf("没有步骤应当报不支持，得到 %v", err)
	}
	if _, err := ConvertJob(nil); err == nil {
		t.Error("没有消息应当报错")
	}
}

// 消息里只有旧名字的作业令牌变量（system.accessToken）时同样认得，它也不进 secrets 上下文。
func TestConvertJobLegacyJobToken(t *testing.T) {
	raw := strings.Replace(sampleJob, `"system.github.token": {"value": "job-token-for-tests", "isSecret": true},`,
		`"SYSTEM.ACCESSTOKEN": {"value": "legacy-job-token", "isSecret": true}, "EXTRA_SECRET": {"value": "s", "isSecret": true},`, 1)
	plan, err := ConvertJob(mustDecode(t, raw))
	if err != nil {
		t.Fatalf("ConvertJob：%v", err)
	}
	if plan.Token != "legacy-job-token" {
		t.Errorf("作业令牌：%q", plan.Token)
	}
	if len(plan.Secrets) != 3 || plan.Secrets["EXTRA_SECRET"] != "s" || plan.Secrets["DEPLOY_KEY"] == "" {
		t.Errorf("secrets 上下文：%#v", plan.Secrets)
	}
	want := []string{"legacy-job-token", base64.StdEncoding.EncodeToString([]byte("x-access-token:" + "legacy-job-token")),
		"line one\nline two", "line one", "line two", "s", "endpoint-auth-one", "endpoint-auth-two", "token [a-z]+"}
	if !sameSet(plan.Masks, want) {
		t.Errorf("打码的值：%q，want %q", plan.Masks, want)
	}
	// 消息里没有作业名时，执行器眼里这个作业的 id 是 job
	plan, err = ConvertJob(mustDecode(t, strings.Replace(sampleJob, `"jobName": "build",`, `"jobName": " ",`, 1)))
	if err != nil {
		t.Fatalf("ConvertJob：%v", err)
	}
	if job := plan.Payload["job"].(map[string]any); job["id"] != "job" {
		t.Errorf("作业 id：%v", job["id"])
	}
}

// defaults.run 的几层：带 run 的后一层整个替换前一层（同官方客户端），空值不设。
func TestJobRunDefaults(t *testing.T) {
	layers := []defaultsLayer{
		{"run": {"shell": "bash"}},
		{"run": {"working-directory": "src"}},
	}
	if got := jobRunDefaults(layers); got["shell"] != "" || got["working-directory"] != "src" {
		t.Errorf("后一层整个替换前一层：%#v", got)
	}
	layers = append(layers, defaultsLayer{"Run": {"shell": " ", "working-directory": " build "}})
	if got := jobRunDefaults(layers); len(got) != 1 || got["working-directory"] != "build" {
		t.Errorf("空值不设、去掉首尾空白：%#v", got)
	}
	if got := jobRunDefaults([]defaultsLayer{{"steps": {"run": "x"}}}); len(got) != 0 {
		t.Errorf("run 以外的段不看：%#v", got)
	}
}

// uses 的三种写法：工作目录里的本地动作、所在仓库同一版本里的动作、别的仓库里的动作。
func TestUsesOf(t *testing.T) {
	for _, tc := range []struct {
		ref  JobReference
		want string
	}{
		{JobReference{RepositoryType: "self", Path: "./.github/actions/x"}, "./.github/actions/x"},
		{JobReference{RepositoryType: "SELF", Path: ".github/actions/x"}, "./.github/actions/x"},
		{JobReference{RepositoryType: "self", Path: " /.github/actions/x "}, "./.github/actions/x"},
		{JobReference{RepositoryType: "selfRepository", Path: "$/tools/setup"}, "$/tools/setup"},
		{JobReference{RepositoryType: "selfrepository", Path: "/tools/setup"}, "$/tools/setup"},
		{JobReference{RepositoryType: "GitHub", Name: "actions/checkout", Ref: "v4"}, "actions/checkout@v4"},
		{JobReference{RepositoryType: "github", Name: "octo/tools", Path: "/setup/", Ref: "main"}, "octo/tools/setup@main"},
		{JobReference{Name: "octo/tools", Ref: "main"}, "octo/tools@main"},
	} {
		if got, err := usesOf(tc.ref); err != nil || got != tc.want {
			t.Errorf("%+v：得到 %q、%v，want %q", tc.ref, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		ref  JobReference
		want error
	}{
		{"本仓库动作没有路径", JobReference{RepositoryType: "self"}, ErrBadJobMessage},
		{"所在仓库里的动作没有路径", JobReference{RepositoryType: "selfRepository", Path: " "}, ErrBadJobMessage},
		{"远端动作没有版本", JobReference{RepositoryType: "github", Name: "octo/tools"}, ErrBadJobMessage},
		{"远端动作没有仓名", JobReference{RepositoryType: "github", Ref: "main"}, ErrBadJobMessage},
		{"不认识的仓库类型", JobReference{RepositoryType: "TfsGit", Name: "a/b", Ref: "v1"}, ErrUnsupported},
	} {
		if _, err := usesOf(tc.ref); !errors.Is(err, tc.want) {
			t.Errorf("%s：得到 %v", tc.name, err)
		}
	}
}

func TestJobResourcesEndpoint(t *testing.T) {
	msg := decodeSample(t)
	if ep := msg.Resources.Endpoint("systemvssconnection"); ep == nil || ep.URL == "" || ep.Authorization.Parameters["AccessToken"] != "endpoint-auth-two" {
		t.Errorf("按名字取端点（不分大小写）：%+v", ep)
	}
	if ep := msg.Resources.Endpoint("nope"); ep != nil {
		t.Errorf("没有的端点应当返回 nil：%+v", ep)
	}
}

// 给步骤进程的服务环境变量：取法同官方客户端（NodeScriptActionHandler.cs、ScriptHandler.cs）——地址与凭据在
// SystemVssConnection 端点上，缓存与编排编号的两项在作业变量里；run 步骤只拿到申请身份令牌的两项与编排编号。
func TestServiceEnv(t *testing.T) {
	const (
		endpoint = `{"name": "SystemVssConnection", "url": "https://pipelines.actions.githubusercontent.com/tenant",
     "authorization": {"scheme": "OAuth", "parameters": {"AccessToken": "endpoint-auth-two"}}, "isShared": true, "isReady": true}`
		plainVars = `"plain": {"value": "text"}`
	)
	if strings.Count(sampleJob, endpoint) != 1 || strings.Count(sampleJob, plainVars) != 1 {
		t.Fatal("样例里找不到端点或变量")
	}
	withData := strings.Replace(endpoint, `"isReady": true}`, `"isReady": true,
     "data": {"PipelinesServiceUrl": "https://pipelines.example.test/", "CacheServerUrl": "https://cache.example.test/",
              "ResultsServiceUrl": "https://results.example.test/", "GenerateIdTokenUrl": "https://tokens.example.test/"}}`, 1)
	withVars := plainVars + `,
    "actions_uses_cache_service_v2": {"value": " True "}, "actions_cache_mode": {"value": "fast"},
    "actions_set_orchestration_id_env_for_actions": {"value": "TRUE"}, "system.orchestrationId": {"value": "orch-7"}`
	msg := mustDecode(t, strings.Replace(strings.Replace(sampleJob, endpoint, withData, 1), plainVars, withVars, 1))
	action, step := msg.serviceEnv()
	wantAction := map[string]string{
		"ACTIONS_RUNTIME_URL":   "https://pipelines.example.test/", // 端点给了运行服务的地址时，它优先于端点自己的 url
		"ACTIONS_RUNTIME_TOKEN": "endpoint-auth-two", "ACTIONS_CACHE_URL": "https://cache.example.test/",
		"ACTIONS_RESULTS_URL": "https://results.example.test/", "ACTIONS_ID_TOKEN_REQUEST_URL": "https://tokens.example.test/",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "endpoint-auth-two", "ACTIONS_CACHE_SERVICE_V2": "True", "ACTIONS_CACHE_MODE": "fast",
		"ACTIONS_ORCHESTRATION_ID": "orch-7",
	}
	wantStep := map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": "https://tokens.example.test/",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "endpoint-auth-two", "ACTIONS_ORCHESTRATION_ID": "orch-7"}
	if !reflect.DeepEqual(action, wantAction) {
		t.Errorf("JS 动作步骤的服务环境变量：\n got %#v\nwant %#v", action, wantAction)
	}
	if !reflect.DeepEqual(step, wantStep) {
		t.Errorf("run 步骤的服务环境变量：\n got %#v\nwant %#v", step, wantStep)
	}
	// 换算之后原样交给执行器；端点的凭据本来就在打码的值里
	plan, err := ConvertJob(msg)
	if err != nil {
		t.Fatalf("ConvertJob：%v", err)
	}
	if !reflect.DeepEqual(plan.ActionServiceEnv, wantAction) || !reflect.DeepEqual(plan.StepServiceEnv, wantStep) {
		t.Errorf("换算结果里的服务环境变量：%#v %#v", plan.ActionServiceEnv, plan.StepServiceEnv)
	}

	// 特性开关没有打开：没有编排编号
	off := strings.Replace(strings.Replace(sampleJob, endpoint, withData, 1), plainVars,
		strings.Replace(withVars, `"TRUE"`, `"false"`, 1), 1)
	action, step = mustDecode(t, off).serviceEnv()
	if _, has := action["ACTIONS_ORCHESTRATION_ID"]; has || len(step) != 2 {
		t.Errorf("特性开关关闭时不应有编排编号：%#v %#v", action, step)
	}
	// 缓存服务第二版与缓存模式的变量：值不是 true、不是非空文字时都不设
	bare := strings.Replace(sampleJob, endpoint, withData, 1)
	if action, step = mustDecode(t, bare).serviceEnv(); len(action) != 6 || len(step) != 2 {
		t.Errorf("只给了端点上的地址与凭据：%#v %#v", action, step)
	}
	// 名字不分大小写：端点的名字、凭据参数的名字、变量的名字
	folded := strings.Replace(strings.Replace(sampleJob, `"name": "SystemVssConnection", "url"`, `"name": "systemvssconnection", "url"`, 1),
		`"parameters": {"AccessToken": "endpoint-auth-two"}}, "isShared"`, `"parameters": {"accesstoken": "endpoint-auth-two"}}, "isShared"`, 1)
	if action, _ = mustDecode(t, folded).serviceEnv(); action["ACTIONS_RUNTIME_TOKEN"] != "endpoint-auth-two" {
		t.Errorf("按名字取端点与凭据参数应当不分大小写：%#v", action)
	}

	// 消息里没有那个端点，或者端点上既没有地址也没有凭据：没有服务环境变量
	none := strings.Replace(sampleJob, endpoint, `{"name": "github", "url": "https://github.com"}`, 1)
	if action, step = mustDecode(t, none).serviceEnv(); action != nil || step != nil {
		t.Errorf("没有端点时应当都是空的：%#v %#v", action, step)
	}
	empty := strings.Replace(sampleJob, endpoint, `{"name": "SystemVssConnection", "url": "", "data": {"ResultsServiceUrl": "https://results.example.test/"}}`, 1)
	if action, step = mustDecode(t, empty).serviceEnv(); action != nil || step != nil {
		t.Errorf("端点上没有地址也没有凭据时应当都是空的：%#v %#v", action, step)
	}
}
