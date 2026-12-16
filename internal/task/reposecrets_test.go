// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"fmt"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

// 仓库密钥（标签 repo:<仓库 id>:<名字>）：ci.actions 的作业开始前一次换齐，只换任务授权里的那几张
// （授权里有、作业没用到的普通标签不换）；明文只进表达式上下文，日志、进度、结果里都是打过码的。
func TestRepoSecretsLoadedBeforeActionsJob(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	const label = "repo:11111111-1111-4111-8111-111111111111:TOKEN"
	f.fc.SetSecret(label, "repo_secret_value_abc")
	task := ciTask("t-reposecret", actionsPayload(
		map[string]any{"name": "use", "run": `echo "token=${{ secrets.TOKEN }}"; echo "tail repo_secret_value_ab"`},
	), label, "npm-token")
	task.Type = config.CIActions
	claim := f.fc.HandOut(task)
	res := Run(f.deps, claim)
	if res.Outcome != Reported || res.Conclusion != "success" {
		t.Fatalf("Result = %+v（%s），want Reported + success；日志：\n%s", res, res.Err, f.logs.String())
	}
	// 授权时点：作业开始之前（不是等到哪一步用到了才换）
	ops := withoutHeartbeats(f.fc.Ops())
	if ops[1] != "resolve" {
		t.Errorf("认领之后第一件事应是换仓库密钥，实际调用序列 = %v", ops)
	}
	if n := count(ops, "resolve"); n != 1 {
		t.Errorf("只换仓库密钥那一张（作业没用到 npm-token），实际换了 %d 次", n)
	}
	for _, c := range f.fc.Calls() {
		if c.Op == "resolve" && strings.HasPrefix(c.Auth, "Bearer "+f.fc.WorkerToken()) {
			t.Errorf("换明文必须用 scoped token，不能用工位令牌：%q", c.Auth)
		}
	}
	st := f.fc.State("t-reposecret")
	result, _ := st.Result.ResultSummary["result"].(map[string]any)
	steps, _ := result["steps"].([]any)
	if len(steps) != 1 {
		t.Fatalf("结果里应只有一步：%v", result)
	}
	step, _ := steps[0].(map[string]any)
	if got, _ := step["stdout_tail"].(string); got != "token=***\ntail repo_secret_value_ab\n" {
		t.Errorf("结果文件里的输出尾段：完整的密钥值打码、只是开头的尾巴不动，实际 %q", got)
	}
	for name, text := range map[string]string{
		"日志": f.logs.String(),
		"进度": fmt.Sprint(st.Reports),
		"结果": fmt.Sprint(st.Result),
	} {
		if strings.Contains(text, "repo_secret_value_abc") {
			t.Errorf("仓库密钥明文泄漏到%s", name)
		}
	}

	// 换不到明文：作业没有可用的密钥，按基础设施错误上报（不是作业失败，也不是带着空密钥继续跑）
	f = newFixture(t)
	f.fc.SetSecret(label, "repo_secret_value_abc")
	f.fc.SetAlways("resolve", 500)
	task = ciTask("t-reposecret-2", actionsPayload(
		map[string]any{"name": "use", "run": `echo "token=${{ secrets.TOKEN }}"`},
	), label)
	task.Type = config.CIActions
	res = Run(f.deps, f.fc.HandOut(task))
	if res.Outcome != Failed || !res.IsInfra || !strings.Contains(res.Err, "换凭证明文失败") {
		t.Errorf("换不到仓库密钥应按基础设施错误上报：%+v", res)
	}
	if strings.Contains(f.logs.String(), "repo_secret_value_abc") {
		t.Error("明文泄漏到日志")
	}
}

// 不是 ci.actions 的任务不碰仓库密钥与环境密钥（哪怕授权里带着这种标签）。
func TestRepoSecretsIgnoredForOtherTaskTypes(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	label := "repo:11111111-1111-4111-8111-111111111111:TOKEN"
	f.fc.SetSecret(label, "repo_secret_value_abc")
	payload := map[string]any{"type": "ci.job", "job": map[string]any{
		"steps": []any{map[string]any{"run": "true"}},
	}, "acceptance": map[string]any{"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false}}}
	res := Run(f.deps, f.fc.HandOut(ciTask("t-other", payload, label, "env:22222222-2222-4222-8222-222222222222:TOKEN")))
	if res.Outcome != Reported {
		t.Fatalf("Result = %+v（%s），want Reported；日志：\n%s", res, res.Err, f.logs.String())
	}
	if n := count(f.fc.Ops(), "resolve"); n != 0 {
		t.Errorf("ci.job 的步骤没有用到这些标签，不该去换明文，实际 %d 次", n)
	}
}

// 环境密钥（标签 env:<环境 id>:<名字>）同仓库密钥一样在作业开始前换齐；与仓库密钥同名时以环境密钥为准，
// 不管授权范围里谁排在前面。两个明文都只进表达式上下文。
func TestEnvironmentSecretsOverrideRepoSecretsOfTheSameName(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	const repo = "repo:11111111-1111-4111-8111-111111111111:TOKEN"
	const env = "env:22222222-2222-4222-8222-222222222222:TOKEN"
	f.fc.SetSecret(repo, "repo_secret_value_abc")
	f.fc.SetSecret(env, "env_secret_value_xyz")
	task := ciTask("t-envsecret", actionsPayload(
		map[string]any{"name": "use", "run": `echo "which=${{ contains(secrets.TOKEN, 'env_') }}"`},
	), env, repo)
	task.Type = config.CIActions
	claim := f.fc.HandOut(task)
	res := Run(f.deps, claim)
	if res.Outcome != Reported || res.Conclusion != "success" {
		t.Fatalf("Result = %+v（%s），want Reported + success；日志：\n%s", res, res.Err, f.logs.String())
	}
	var order []string
	for _, c := range f.fc.Calls() {
		if c.Op != "resolve" {
			continue
		}
		for _, g := range claim.Grants {
			if c.Auth == "Bearer "+g.Token {
				order = append(order, g.Label)
			}
		}
	}
	if got, want := strings.Join(order, ","), repo+","+env; got != want {
		t.Errorf("换明文的先后 = %q，want %q（仓库密钥先换、环境密钥后换）", got, want)
	}
	st := f.fc.State("t-envsecret")
	result, _ := st.Result.ResultSummary["result"].(map[string]any)
	steps, _ := result["steps"].([]any)
	step, _ := steps[0].(map[string]any)
	if got, _ := step["stdout_tail"].(string); got != "which=true\n" {
		t.Errorf("同名时应当取到环境密钥，实际输出 %q", got)
	}
	for name, text := range map[string]string{
		"日志": f.logs.String(), "进度": fmt.Sprint(st.Reports), "结果": fmt.Sprint(st.Result),
	} {
		if strings.Contains(text, "repo_secret_value_abc") || strings.Contains(text, "env_secret_value_xyz") {
			t.Errorf("密钥明文泄漏到%s", name)
		}
	}
}
