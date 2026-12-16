// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"strings"
	"testing"
)

// 密钥别名（作业级 uses 展开出来的作业）：写法是 {secret: 名字} 或 {value: 值}，二选一；没写就是没有。
func TestSecretAliasesParse(t *testing.T) {
	step := []any{map[string]any{"run": "echo ok"}}
	none := actionsParsed(t, step, nil)
	if none.secretAliases != nil {
		t.Errorf("没写 secret_aliases：%+v", none.secretAliases)
	}
	parsed := actionsParsed(t, step, map[string]any{
		"secret_aliases": map[string]any{
			"token": map[string]any{"secret": "DEPLOY_TOKEN"},
			"extra": map[string]any{"value": "fixed"},
		},
	})
	if a := parsed.secretAliases["token"]; a.secret != "DEPLOY_TOKEN" || a.isValue {
		t.Errorf("secret 别名：%+v", a)
	}
	if a := parsed.secretAliases["extra"]; !a.isValue || a.value != "fixed" || a.secret != "" {
		t.Errorf("value 别名：%+v", a)
	}
	shape := "job.secret_aliases.a 必须是 {secret: 名字} 或 {value: 值}"
	for _, tc := range []struct {
		name string
		raw  any
		want string
	}{
		{"不是对象", []any{}, "job.secret_aliases 必须是对象"},
		{"名字不合法", map[string]any{"1bad": map[string]any{"value": "x"}}, "job.secret_aliases.1bad：密钥名只能由"},
		{"不是 {secret} / {value}", map[string]any{"a": "x"}, shape},
		{"两个都写", map[string]any{"a": map[string]any{"secret": "X", "value": "y"}}, shape},
		{"都不写", map[string]any{"a": map[string]any{}}, shape},
		{"指到的名字不合法", map[string]any{"a": map[string]any{"secret": "1x"}}, "job.secret_aliases.a.secret：仓库密钥的名字"},
	} {
		_, err := parseActionsJob(actionsJSON(t, actionsPayload(step, map[string]any{"secret_aliases": tc.raw})))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s：应报 %q，实际 %v", tc.name, tc.want, err)
		}
	}
	// called_job_id：可选项；写了必须是字符串
	job := map[string]any{"id": "a/b", "called_job_id": 3}
	_, err := parseActionsJob(actionsJSON(t, actionsPayload(step, job)))
	if err == nil || !strings.Contains(err.Error(), "job.called_job_id 必须是字符串") {
		t.Errorf("called_job_id 写成数字：应报错，实际 %v", err)
	}
	job["called_job_id"] = strings.Repeat("长", 201)
	_, err = parseActionsJob(actionsJSON(t, actionsPayload(step, job)))
	if err == nil || !strings.Contains(err.Error(), "job.called_job_id 必须是 1..200 字符的字符串") {
		t.Errorf("called_job_id 太长：应报错，实际 %v", err)
	}
}

// 被调用的工作流里的密钥名按别名取值：改名映射取到的是仓库密钥的值（日志里照样打码）；定值原样可用、
// 不打码；指到的仓库密钥这个作业没拿到时是空串——哪怕仓库里正好有一个同名的密钥。github.job 是它在
// 被调用的工作流里的作业 id。
func TestSecretAliasesApply(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"DEPLOY_TOKEN": "hunter2-token", "EXTRA": "repo-extra-value"}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "renamed", "run": "echo \"token=[${{ secrets.token }}]\""},
		map[string]any{"name": "renamed-ci", "run": "echo \"ci=[${{ secrets.TOKEN }}]\""},
		map[string]any{"name": "value", "run": "echo \"extra=[${{ secrets.extra }}]\""},
		map[string]any{"name": "absent", "run": "printf 'absent=[%s]\\n' \"${{ secrets.ABSENT }}\""},
		map[string]any{"name": "job", "run": "echo \"job=${{ github.job }}\""},
	}, map[string]any{
		"id":            "deploy/build",
		"context":       map[string]any{"github": map[string]any{"job": "wrong-name"}}, // 不算数（同其余作业）
		"called_job_id": "build",
		"secret_aliases": map[string]any{
			"token":  map[string]any{"secret": "deploy_token"}, // 指到的名字不分大小写
			"extra":  map[string]any{"value": "fixed"},
			"absent": map[string]any{"secret": "NOT_THERE"},
		},
	}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	for i, want := range []string{
		"token=[***]\n",
		"ci=[***]\n",
		"extra=[fixed]\n", // 定值不保密：不打码（仓库里同名的 EXTRA 是另一个值）
		"absent=[]\n",
		"job=build\n",
	} {
		if got := logDataOf(t, recs, i+1, streamOut); got != want {
			t.Errorf("第 %d 步：%q，应为 %q", i+1, got, want)
		}
	}
}
