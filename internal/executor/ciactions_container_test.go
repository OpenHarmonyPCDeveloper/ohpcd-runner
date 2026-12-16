// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// 作业容器与服务容器的解析（ciactions_container.go）
func TestParseJobContainers(t *testing.T) {
	// 没写、null：没有作业容器
	for _, v := range []any{nil} {
		if c, err := parseJobContainer(v, "job.container"); err != nil || c != nil {
			t.Errorf("parseJobContainer(%v) = %v, %v；want nil, nil", v, c, err)
		}
	}
	// 只写镜像名
	c, err := parseJobContainer(" node:18 ", "job.container")
	if err != nil || c == nil || c.image != "node:18" {
		t.Errorf("镜像名字符串：%+v %v", c, err)
	}
	// 对象：只取 image，其余键（credentials、env、ports、volumes、options）这一版不读
	c, err = parseJobContainer(map[string]any{"image": "node:18", "env": map[string]any{"A": "1"}, "ports": []any{"8080:80"}}, "job.container")
	if err != nil || c == nil || c.image != "node:18" {
		t.Errorf("对象：%+v %v", c, err)
	}
	// 形状不对：任务级失败
	bad := []struct {
		what, re string
		v        any
	}{
		{"数字", `job\.container 必须是镜像名或带 image 的对象`, 18.0},
		{"数组", `job\.container 必须是镜像名或带 image 的对象`, []any{}},
		{"image 不是字符串", `job\.container\.image 必须是字符串`, map[string]any{"image": 1}},
	}
	for _, b := range bad {
		_, err := parseJobContainer(b.v, "job.container")
		var f *Failure
		if !errors.As(err, &f) || f.IsInfra || !regexp.MustCompile(b.re).MatchString(err.Error()) {
			t.Errorf("%s：应当是任务级失败且文案匹配 %s，实际 %v", b.what, b.re, err)
		}
	}

	// 服务：没写 → nil；image 是空字符串的服务留着（不启动，但名字要知道）
	if s, err := parseJobServices(nil, "job.services"); err != nil || s != nil {
		t.Errorf("没写 services：%v %v", s, err)
	}
	s, err := parseJobServices(map[string]any{
		"redis": map[string]any{"image": " redis:7 ", "ports": []any{"6379/tcp"}},
		"nginx": map[string]any{"image": ""},
	}, "job.services")
	if err != nil || len(s) != 2 || s["redis"] == nil || s["redis"].image != "redis:7" || s["nginx"] == nil || s["nginx"].image != "" {
		t.Errorf("服务：%v %v", s, err)
	}
	badServices := []struct {
		what, re string
		v        any
	}{
		{"数组", `job\.services 必须是对象`, []any{}},
		{"服务不是对象", `job\.services\.redis 必须是带 image 的对象`, map[string]any{"redis": "redis:7"}},
		{"没有 image", `job\.services\.redis\.image 缺失`, map[string]any{"redis": map[string]any{"ports": []any{}}}},
		{"image 不是字符串", `job\.services\.redis\.image 必须是字符串`, map[string]any{"redis": map[string]any{"image": 7}}},
	}
	for _, b := range badServices {
		_, err := parseJobServices(b.v, "job.services")
		var f *Failure
		if !errors.As(err, &f) || f.IsInfra || !regexp.MustCompile(b.re).MatchString(err.Error()) {
			t.Errorf("服务 %s：应当是任务级失败且文案匹配 %s，实际 %v", b.what, b.re, err)
		}
	}

	// 经 parseActionsJob：两个键都进作业；没写的保持空
	step := []any{map[string]any{"run": "true"}}
	job := actionsParsed(t, step, map[string]any{
		"container": "node:18",
		"services":  map[string]any{"redis": map[string]any{"image": "redis"}},
	})
	if job.container == nil || job.container.image != "node:18" || job.services["redis"] == nil || job.services["redis"].image != "redis" {
		t.Errorf("parseActionsJob 应当带上 container / services：%+v %+v", job.container, job.services)
	}
	job = actionsParsed(t, step, nil)
	if job.container != nil || job.services != nil || job.needsContainerRuntime() {
		t.Errorf("没写容器的作业：container=%v services=%v", job.container, job.services)
	}
}

// 作业容器没写镜像是写错（预检里判）；服务容器的 image 为空不算
func TestPreflightContainerImage(t *testing.T) {
	step := []any{map[string]any{"run": "true"}}
	job := actionsParsed(t, step, map[string]any{"container": map[string]any{"image": ""}})
	if p := preflightProblem(job); p != "job.container.image：不能为空" {
		t.Errorf("作业容器没有镜像：%q", p)
	}
	job = actionsParsed(t, step, map[string]any{"services": map[string]any{"nginx": map[string]any{"image": ""}}})
	if p := preflightProblem(job); p != "" || job.needsContainerRuntime() {
		t.Errorf("image 为空的服务不启动，不算写错也不需要容器运行时：%q", p)
	}
}

func TestContainerRuntimeProblem(t *testing.T) {
	none := func(string) (string, bool) { return "", false }
	docker := func(name string) (string, bool) {
		if name == "docker" {
			return "/usr/bin/docker", true
		}
		return "", false
	}
	step := []any{map[string]any{"run": "true"}}

	if p := containerRuntimeProblem(actionsParsed(t, step, nil), none); p != "" {
		t.Errorf("没有容器声明的作业不该有问题：%q", p)
	}
	job := actionsParsed(t, step, map[string]any{
		"container": "node:18",
		"services":  map[string]any{"nginx": map[string]any{"image": "nginx"}, "redis": map[string]any{"image": "redis"}},
	})
	want := "unsupported: job.container、job.services（nginx、redis）（作业容器与服务容器需要 Docker，这台工位上没有找到 docker 或 podman；" +
		"GitHub Actions 的规则相同：自托管 Runner 必须是装有 Docker 的 Linux 机器）"
	if p := containerRuntimeProblem(job, none); p != want {
		t.Errorf("没有容器运行时：\n got %q\nwant %q", p, want)
	}
	want = "unsupported: job.container、job.services（nginx、redis）（这台工位上有 docker，但这一版 Runner 还不能在容器里执行作业）"
	if p := containerRuntimeProblem(job, docker); p != want {
		t.Errorf("有容器运行时：\n got %q\nwant %q", p, want)
	}
	// 只有服务容器
	job = actionsParsed(t, step, map[string]any{"services": map[string]any{"redis": map[string]any{"image": "redis"}}})
	if p := containerRuntimeProblem(job, none); !strings.HasPrefix(p, "unsupported: job.services（redis）（") {
		t.Errorf("只有服务容器：%q", p)
	}
	// 文案里不带镜像名（镜像可以是由密钥求出来的）
	job = actionsParsed(t, step, map[string]any{"container": "registry.example/private:token-lookalike"})
	if p := containerRuntimeProblem(job, none); strings.Contains(p, "token-lookalike") {
		t.Errorf("文案不该带镜像名：%q", p)
	}
	// 服务很多时文案超长：截到上限，不撑破结果文件
	many := map[string]any{}
	for i := 0; i < 120; i++ {
		many[fmt.Sprintf("svc%03d", i)] = map[string]any{"image": "img"}
	}
	job = actionsParsed(t, step, map[string]any{"services": many})
	if p := containerRuntimeProblem(job, none); utf8.RuneCountInString(p) > actionsMaxError || !strings.HasSuffix(p, "…") {
		t.Errorf("超长文案应截到 %d：长度 %d", actionsMaxError, utf8.RuneCountInString(p))
	}
}

// 写了容器的作业在没有容器运行时的工位上：Set up job 失败，结论 failure，一步不跑，结果文件照常产出
func TestActionsContainerWithoutRuntime(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.runtime = func(string) (string, bool) { return "", false }
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"run": "touch ran.txt"}}, map[string]any{"container": "node:18"}))
	if out.Conclusion != "failure" {
		t.Errorf("conclusion = %q，want failure", out.Conclusion)
	}
	doc := actionsDocOf(t, out)
	want := "unsupported: job.container（作业容器与服务容器需要 Docker，这台工位上没有找到 docker 或 podman；" +
		"GitHub Actions 的规则相同：自托管 Runner 必须是装有 Docker 的 Linux 机器）"
	if doc.Conclusion != "failure" || len(doc.Steps) != 0 || len(doc.Outputs) != 0 || actionsStr(doc.Error) != want {
		t.Errorf("结果文件不对：%+v", doc)
	}
	if h.exists("ran.txt") {
		t.Error("容器跑不了：一步都不跑")
	}
	if len(h.file(actionsDefaultPath)) == 0 || len(h.file(actionsDefaultPath)) > actionsResultBudget {
		t.Error("结果文件应照常写出且在预算内")
	}
	if len(h.reports) != 1 || h.reports[0]["job"] != "build" || h.reports[0]["state"] != "preflight_failed" || h.reports[0]["error"] != want {
		t.Errorf("只上报一次 preflight_failed：%v", h.reports)
	}
	// 没写容器的作业不查容器运行时：查的函数被调到就报错
	h2 := newActionsHarness(t, actionsBasePath(t, "bash"))
	h2.runtime = func(name string) (string, bool) {
		h2.t.Errorf("没有容器声明的作业不该去找 %s", name)
		return "", false
	}
	if out := h2.mustRun(actionsBashPayload([]any{map[string]any{"run": "touch ok.txt"}}, nil)); out.Conclusion != "success" || !h2.exists("ok.txt") {
		t.Errorf("没有容器的作业照常执行：conclusion=%q", out.Conclusion)
	}
}

// 工位上有容器运行时、但这一版 Runner 还不能在容器里执行：同样是 Set up job 失败
func TestActionsContainerRuntimePresent(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.runtime = func(name string) (string, bool) {
		if name == "docker" {
			return "/usr/bin/docker", true
		}
		return "", false
	}
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"run": "touch ran.txt"}},
		map[string]any{"services": map[string]any{"redis": map[string]any{"image": "redis"}}}))
	doc := actionsDocOf(t, out)
	want := "unsupported: job.services（redis）（这台工位上有 docker，但这一版 Runner 还不能在容器里执行作业）"
	if out.Conclusion != "failure" || doc.Conclusion != "failure" || len(doc.Steps) != 0 || actionsStr(doc.Error) != want {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	if h.exists("ran.txt") {
		t.Error("一步都不跑")
	}
}
