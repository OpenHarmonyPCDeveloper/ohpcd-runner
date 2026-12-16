// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// ci.actions 的作业环境（jobs.<作业>.environment，PROTOCOL §3.13「作业环境」）。
//
// 环境的保护规则（必需的审查者、等待计时器、部署分支与标签）和环境密钥、环境变量是控制面的事：规则都通过之后，
// 作业才会派到工位上。Runner 这边只有两件事——把环境名记进结果文件；作业结束时求 environment.url（它是运行时
// 才知道的值，能引用 env / steps / job / runner），也记进结果文件。
package executor

import (
	"fmt"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/expr"
)

// jobEnvironment 是 payload.job.environment 现在认的部分：环境名与部署地址。
type jobEnvironment struct {
	name string // 环境名；可以含表达式（控制面一般已经求好了——它要按名字查保护规则）
	url  string // 部署地址的原文，可以含 ${{ }}；空 = 没写
}

// parseJobEnvironment：没写 / null → nil；环境名字符串，或带 name（必填）与 url（可选）的对象；其余形状是控制面的 bug，任务级失败。
func parseJobEnvironment(v any, at string) (*jobEnvironment, error) {
	switch e := v.(type) {
	case nil:
		return nil, nil
	case string:
		return &jobEnvironment{name: strings.TrimSpace(e)}, nil
	case map[string]any:
		env := &jobEnvironment{}
		if nv, present := e["name"]; present && nv != nil {
			s, ok := nv.(string)
			if !ok {
				return nil, Fail(at + ".name 必须是字符串")
			}
			env.name = strings.TrimSpace(s)
		}
		if uv, present := e["url"]; present && uv != nil {
			s, ok := uv.(string)
			if !ok {
				return nil, Fail(at + ".url 必须是字符串")
			}
			env.url = s
		}
		for k := range e {
			if k != "name" && k != "url" {
				return nil, Fail(at + " 只认识 name 与 url，不认识的键：" + k)
			}
		}
		return env, nil
	}
	return nil, Fail(at + " 必须是环境名或带 name 的对象")
}

// evaluateEnvironment 在全部步骤之后求环境名与 environment.url，写进结果文件；返回求值失败的说明（空 = 没问题）。
// 两个位置都不能引用 secrets、不能用 hashFiles()（同 GitHub 的上下文可用性；写了的话预检已经判成写错）。
// environment.url 是运行时才知道的值：上下文同作业的 outputs（env / steps / job / runner 都看得到）。
// 写进结果文件的文字与作业级 outputs 一样先打码——密钥的明文不进任何上传物。
func (r *actionsRun) evaluateEnvironment(doc *jobResult) string {
	env := r.job.environment
	if env == nil {
		return ""
	}
	opt := expr.EvalOptions{Status: r.status(), AllowedRoots: rootsCond, CaseSensitiveRoots: r.sensitiveRoots(),
		HashFiles: nowhereHashFiles("environment.url")}
	name, err := expr.RenderTemplate(env.name, r.ctx(rootsCond), opt)
	if err != nil {
		return fmt.Sprintf("environment 求值失败：%v", err)
	}
	doc.Environment = clipRunes(name, actionsMaxEnvironmentName)
	if env.url == "" {
		return ""
	}
	url, err := expr.RenderTemplate(env.url, r.ctx(rootsCond), opt)
	if err != nil {
		return fmt.Sprintf("environment.url 求值失败：%v", err)
	}
	if url != "" {
		doc.EnvironmentURL = clipRunes(string(r.mask.mask([]byte(url))), 2048)
	}
	return ""
}
