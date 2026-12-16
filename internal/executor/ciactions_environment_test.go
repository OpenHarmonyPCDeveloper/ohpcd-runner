// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"errors"
	"regexp"
	"strings"
	"testing"
)

// 作业环境的解析与预检（ciactions_environment.go）
func TestParseJobEnvironment(t *testing.T) {
	step := []any{map[string]any{"run": "true"}}
	// 没写、null：没有环境
	if e, err := parseJobEnvironment(nil, "job.environment"); err != nil || e != nil {
		t.Errorf("没写 environment：%v %v", e, err)
	}
	// 只写名字
	e, err := parseJobEnvironment(" production ", "job.environment")
	if err != nil || e == nil || e.name != "production" || e.url != "" {
		t.Errorf("环境名字符串：%+v %v", e, err)
	}
	// 名字 + 部署地址（原文保留，运行时才求）
	e, err = parseJobEnvironment(map[string]any{"name": "production", "url": "https://${{ steps.d.outputs.host }}/"}, "job.environment")
	if err != nil || e == nil || e.name != "production" || e.url != "https://${{ steps.d.outputs.host }}/" {
		t.Errorf("对象：%+v %v", e, err)
	}
	bad := []struct {
		what, re string
		v        any
	}{
		{"数字", `job\.environment 必须是环境名或带 name 的对象`, 1.0},
		{"数组", `job\.environment 必须是环境名或带 name 的对象`, []any{}},
		{"name 不是字符串", `job\.environment\.name 必须是字符串`, map[string]any{"name": 3}},
		{"url 不是字符串", `job\.environment\.url 必须是字符串`, map[string]any{"name": "a", "url": 3}},
		{"不认识的键", `job\.environment 只认识 name 与 url，不认识的键：rules`, map[string]any{"name": "a", "rules": []any{}}},
	}
	for _, b := range bad {
		_, err := parseJobEnvironment(b.v, "job.environment")
		var f *Failure
		if !errors.As(err, &f) || f.IsInfra || !regexp.MustCompile(b.re).MatchString(err.Error()) {
			t.Errorf("%s：应当是任务级失败且文案匹配 %s，实际 %v", b.what, b.re, err)
		}
	}
	// 经 parseActionsJob
	job := actionsParsed(t, step, map[string]any{"environment": map[string]any{"name": "staging", "url": "https://s.example/"}})
	if job.environment == nil || job.environment.name != "staging" || job.environment.url != "https://s.example/" {
		t.Errorf("parseActionsJob 应当带上 environment：%+v", job.environment)
	}
	if job := actionsParsed(t, step, nil); job.environment != nil {
		t.Errorf("没写 environment：%+v", job.environment)
	}
}

func TestPreflightEnvironment(t *testing.T) {
	step := []any{map[string]any{"run": "true"}}
	// 没有名字是写错
	job := actionsParsed(t, step, map[string]any{"environment": map[string]any{"url": "https://x.example/"}})
	if p := preflightProblem(job); p != "job.environment：环境名不能为空" {
		t.Errorf("没有环境名：%q", p)
	}
	job = actionsParsed(t, step, map[string]any{"environment": " "})
	if p := preflightProblem(job); p != "job.environment：环境名不能为空" {
		t.Errorf("环境名是空白：%q", p)
	}
	// 环境名：能引用 github / vars / inputs，不能引用 secrets、env、steps
	ok := actionsParsed(t, step, map[string]any{"environment": "${{ github.ref_name }}-${{ vars.region }}"})
	if p := preflightProblem(ok); p != "" {
		t.Errorf("环境名里引用 github / vars 是可以的：%q", p)
	}
	for _, name := range []string{"${{ secrets.ENV }}", "${{ env.E }}", "${{ steps.a.outputs.b }}"} {
		job := actionsParsed(t, step, map[string]any{"environment": name})
		if p := preflightProblem(job); !strings.HasPrefix(p, "job.environment（") {
			t.Errorf("环境名里引用 %s 应当在预检里判出来：%q", name, p)
		}
	}
	// environment.url：能引用 env / steps / job / runner，不能引用 secrets、不能用 hashFiles()
	job = actionsParsed(t, step, map[string]any{"environment": map[string]any{
		"name": "prod", "url": "${{ steps.a.outputs.host }}/${{ env.ENV }}/${{ job.status }}/${{ runner.os }}",
	}})
	if p := preflightProblem(job); p != "" {
		t.Errorf("environment.url 里引用 steps / env / job / runner 是可以的：%q", p)
	}
	for _, url := range []string{"${{ secrets.TOKEN }}", "${{ hashFiles('**') }}"} {
		job := actionsParsed(t, step, map[string]any{"environment": map[string]any{"name": "prod", "url": url}})
		if p := preflightProblem(job); !regexp.MustCompile(`^job\.environment\.url（`).MatchString(p) {
			t.Errorf("environment.url 写了 %s 应当在预检里判出来：%q", url, p)
		}
	}
}

// 声明了环境的作业：结果文件带环境名与求出来的部署地址；部署地址里出现密钥时打码
func TestActionsEnvironmentResult(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "s3cr3t-token-value"}
	out := h.mustRun(actionsBashPayload([]any{
		// 密钥不能直接写进 environment.url（预检会拦）；经步骤的输出带进去，写进结果文件时要打码
		map[string]any{"run": "echo host=app.example >> \"$GITHUB_OUTPUT\"; echo \"t=${{ secrets.TOKEN }}\" >> \"$GITHUB_OUTPUT\"", "id": "d"},
	}, map[string]any{"environment": map[string]any{
		"name": "production",
		"url":  "https://${{ steps.d.outputs.host }}/?t=${{ steps.d.outputs.t }}",
	}}))
	if out.Conclusion != "success" {
		t.Fatalf("conclusion = %q，want success", out.Conclusion)
	}
	doc := actionsDocOf(t, out)
	if doc.Environment != "production" || doc.EnvironmentURL != "https://app.example/?t=***" {
		t.Errorf("结果文件里的环境不对：environment=%q environment_url=%q", doc.Environment, doc.EnvironmentURL)
	}
	// 只写名字：只有 environment，没有 environment_url
	h2 := newActionsHarness(t, actionsBasePath(t, "bash"))
	out = h2.mustRun(actionsBashPayload([]any{map[string]any{"run": "true"}}, map[string]any{"environment": "staging"}))
	doc = actionsDocOf(t, out)
	if doc.Environment != "staging" || doc.EnvironmentURL != "" {
		t.Errorf("只写名字：%q %q", doc.Environment, doc.EnvironmentURL)
	}
	if _, has := out.Result["environment_url"]; has {
		t.Error("没有部署地址时结果文件里不该有 environment_url 这一项")
	}
	// 没写环境的作业：结果文件里没有这两项（字段顺序与从前逐字节一致）
	h3 := newActionsHarness(t, actionsBasePath(t, "bash"))
	out = h3.mustRun(actionsBashPayload([]any{map[string]any{"run": "true"}}, nil))
	if m := out.Result; m["environment"] != nil || m["environment_url"] != nil {
		t.Errorf("没写环境的作业不该有 environment / environment_url：%v", m)
	}
	// 步骤失败、环境名照样记下（部署记录要能对上是哪个环境）
	h4 := newActionsHarness(t, actionsBasePath(t, "bash"))
	out = h4.mustRun(actionsBashPayload([]any{map[string]any{"run": "exit 3"}}, map[string]any{"environment": "production"}))
	doc = actionsDocOf(t, out)
	if doc.Conclusion != "failure" || doc.Environment != "production" {
		t.Errorf("步骤失败时也记环境名：%+v", doc.Conclusion)
	}
}

// environment.url 求出来的不是字符串（对象）：败在 Complete job，说明里指出位置
func TestActionsEnvironmentURLInvalid(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"run": "true"}}, map[string]any{"environment": map[string]any{
		"name": "prod", "url": "${{ fromJSON('{\"a\":1}') }}",
	}}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" || doc.Conclusion != "failure" || doc.EnvironmentURL != "" {
		t.Errorf("求不出部署地址应当是作业失败：conclusion=%q url=%q", doc.Conclusion, doc.EnvironmentURL)
	}
	if e := actionsStr(doc.Error); !strings.HasPrefix(e, "environment.url 求值失败") {
		t.Errorf("error 应当指出位置：%q", e)
	}
}
