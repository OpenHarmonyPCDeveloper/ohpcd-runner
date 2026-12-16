// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// 把 GitHub 下发的作业消息换算成 ci.actions 执行器的任务载荷（PROTOCOL §3.13 的 payload）。
//
// 两侧的分工不同——控制面把工作流原样拆成作业交给执行器，表达式由执行器在工位上求值；GitHub 则在服务端把工作流
// 展开成「每一步引用什么、输入是什么、条件是什么」，到工位上才求值的只有表达式本身。所以这里的换算只是换一种写法：
//   - run 步骤（reference.type = script）——inputs.script 是脚本正文，inputs.shell、inputs.workingDirectory 是这一步的
//     shell 与工作目录；
//   - uses 步骤（reference.type = repository）——本仓库工作目录里的动作（repositoryType = self）写成 ./<路径>，
//     所在仓库同一版本里的动作（selfRepository）写成 $/<路径>，别的写成 <仓库>[/<路径>]@<版本>；输入原样交给 with，
//     表达式留到执行的时候求；
//   - 步骤的 contextName 就是工作流里这一步的 id（没有写 id 时 GitHub 生成一个以 __ 开头的名字，交给执行器按它的规矩起名）；
//   - 作业级环境变量、defaults.run、job.outputs 来自消息里同名的几项；
//   - 官方客户端给步骤进程设置的服务环境变量（ACTIONS_RUNTIME_URL 等）取自消息里的 SystemVssConnection 端点（见 serviceEnv）；
//   - github / needs / vars / inputs / strategy 这几个上下文根与 matrix 来自 contextData；GITHUB_* 缺省环境变量由执行器
//     按 github 上下文自己拼（取的字段与官方客户端一样）。
//
// 这一版的执行器做不了的写法不近似、不跳过，换算直接报错（ErrUnsupported）——在容器里运行的作业（作业容器、服务容器）、
// 后台步骤、不是动作步骤的步骤。

// ErrUnsupported：作业里有这一版的执行器不支持的写法，错误信息里写明是哪一种。
var ErrUnsupported = errors.New("作业用了这一版不支持的写法")

// typeCIActions 是 Actions 作业在执行器表里的任务类型。
const typeCIActions = "ci.actions"

// variableAccessToken 是旧名字的作业令牌变量（system.github.token 没有时看它）。
const variableAccessToken = "system.accessToken"

// 动作引用的仓库类型（官方客户端的 PipelineConstants）：self 是本仓库工作目录里的动作，selfRepository 是所在仓库
// 同一版本里的动作，GitHub 是别的仓库（或者同一仓库的别的版本）里的动作。
const (
	selfAlias            = "self"
	selfRepositoryAlias  = "selfRepository"
	repositoryTypeGitHub = "GitHub"
)

// JobPlan 是一个 GitHub 作业换算之后、交给执行器的东西。
type JobPlan struct {
	// Payload 是 ci.actions 的任务载荷（type 与 job）
	Payload map[string]any
	// Secrets 是 secrets 上下文——标记为密钥的变量，按变量名；作业令牌不在这里（它是 github.token）
	Secrets map[string]string
	// Token 是作业令牌（github.token 的取值）；空 = 消息里没有
	Token string
	// Masks 是要在日志里打码的值——作业令牌与它的 base64 编码、各端点的授权参数、密钥变量的整值与各行、正则掩码提示的原文
	Masks []string
	// Repo / Ref / SHA 是 github.repository、github.ref、github.sha——内置 actions/checkout 取源码包用
	Repo, Ref, SHA string
	// RegexMasks 是正则形式的掩码提示（随作业消息下发，按原样交给执行器）：日志里与它匹配的部分也打码
	RegexMasks []string
	// ActionServiceEnv / StepServiceEnv 是官方客户端给步骤进程设置的服务环境变量（取值见 serviceEnv）：上传构建产物、
	// 使用缓存、申请身份令牌的官方动作靠它们找到服务。交给执行器排进步骤进程的环境——ActionServiceEnv 只有 JS 动作
	// 步骤才有，StepServiceEnv 每一步都有（run 步骤与 JS 动作步骤）。消息里没有那个端点时两者为空。
	ActionServiceEnv map[string]string
	StepServiceEnv   map[string]string
}

// ConvertJob 把作业消息换算成执行器的输入。
func ConvertJob(msg *JobMessage) (*JobPlan, error) {
	if msg == nil {
		return nil, errors.New("没有作业消息")
	}
	// 运行服务给出的作业消息与取消息服务里的任务引用是同一个类型名（RunnerJobRequest，见 MessageJobRequest）；旧版接口给出的
	// 作业消息类型是 PipelineAgentJobRequest（官方客户端的 JobRequestMessageTypes）。别的一律不是作业。
	if typ := msg.MessageType; typ != "" && !strings.EqualFold(typ, MessageJobRequest) && !strings.EqualFold(typ, jobMessageTypeLegacy) {
		return nil, fmt.Errorf("%w：消息类型 %s 不是作业", ErrUnsupported, typ)
	}
	if msg.HasContainer() {
		return nil, fmt.Errorf("%w：作业要求在容器里运行（作业容器或服务容器），这台工位不支持容器", ErrUnsupported)
	}
	if len(msg.Steps) == 0 {
		return nil, fmt.Errorf("%w：作业没有步骤", ErrUnsupported)
	}
	github, _ := msg.ContextData["github"].(map[string]any)
	if github == nil {
		return nil, fmt.Errorf("%w：消息里没有 github 上下文", ErrBadJobMessage)
	}
	plan := &JobPlan{Secrets: map[string]string{}, Payload: map[string]any{"type": typeCIActions}}
	plan.Repo, plan.Ref, plan.SHA = textOf(github["repository"]), textOf(github["ref"]), textOf(github["sha"])
	tok := msg.variable(VariableAccessToken)
	if tok == "" {
		tok = msg.variable(variableAccessToken)
	}
	plan.Token = tok
	plan.ActionServiceEnv, plan.StepServiceEnv = msg.serviceEnv()

	job := map[string]any{"id": jobID(msg.JobName), "name": clipText(strings.TrimSpace(msg.JobDisplayName), 300)}
	if env := mergeMappings(msg.EnvironmentVariables); len(env) > 0 {
		job["env"] = env
	}
	if run := jobRunDefaults(msg.Defaults); len(run) > 0 {
		job["defaults"] = map[string]any{"run": run}
	}
	if len(msg.JobOutputs) > 0 {
		job["outputs"] = map[string]string(msg.JobOutputs)
	}
	context := map[string]any{"github": github}
	for _, root := range []string{"needs", "vars", "inputs", "strategy"} {
		if v, ok := msg.ContextData[root]; ok {
			context[root] = v
		}
	}
	job["context"] = context
	if v, ok := msg.ContextData["matrix"]; ok {
		job["matrix"] = v
	}
	if plan.Repo != "" {
		job["source"] = map[string]any{"available": true, "repository": plan.Repo, "ref": plan.Ref, "sha": plan.SHA}
	}
	steps := make([]any, 0, len(msg.Steps))
	for i, st := range msg.Steps {
		step, err := convertStep(st, i+1)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	job["steps"] = steps
	plan.Payload["job"] = job

	for name, v := range msg.Variables {
		if !v.IsSecret || isTokenName(name) {
			continue
		}
		plan.Secrets[name] = v.Value
		plan.Masks = append(plan.Masks, maskLines(v.Value)...)
	}
	if plan.Token != "" {
		plan.Masks = append(plan.Masks, plan.Token, base64.StdEncoding.EncodeToString([]byte("x-access-token:"+plan.Token)))
	}
	for _, endpoint := range msg.Resources.Endpoints {
		for _, v := range endpoint.Authorization.Parameters {
			if v != "" {
				plan.Masks = append(plan.Masks, v)
			}
		}
	}
	for _, hint := range msg.Mask {
		if !hint.Type.is(2, "regex") || hint.Value == "" {
			continue
		}
		// 正则交给执行器按行匹配；提示的原文同时登记成要打码的值（同官方客户端的做法）
		plan.RegexMasks = append(plan.RegexMasks, hint.Value)
		plan.Masks = append(plan.Masks, hint.Value)
	}
	// 载荷过一遍 JSON：同从控制面收到的任务一个样子——里面的对象都是 map[string]any，执行器按这个形状读
	// （直接拿上面拼出来的 map[string]string 去读，执行器不认）。
	raw, err := json.Marshal(plan.Payload)
	if err != nil {
		return nil, fmt.Errorf("%w：作业的载荷写不成 JSON—— %v", ErrBadJobMessage, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("%w：作业的载荷读不回来—— %v", ErrBadJobMessage, err)
	}
	plan.Payload = payload
	return plan, nil
}

// convertStep 把一步换算成执行器的步骤写法；number 是它在作业里的序号（从 1 起，只在报错里用）。
func convertStep(st JobStep, number int) (map[string]any, error) {
	switch {
	case !st.IsAction():
		return nil, fmt.Errorf("%w：第 %d 步不是动作步骤（类型 %s）", ErrUnsupported, number, st.Type)
	case st.Background || st.ParallelGroupID != "":
		return nil, fmt.Errorf("%w：第 %d 步是后台步骤，这一版的执行器不支持", ErrUnsupported, number)
	}
	out := map[string]any{}
	switch {
	case st.Reference.IsScript():
		out["run"] = st.Inputs["script"]
		if v := strings.TrimSpace(st.Inputs["shell"]); v != "" {
			out["shell"] = v
		}
		if v := strings.TrimSpace(st.Inputs["workingDirectory"]); v != "" {
			out["working-directory"] = v
		}
	case st.Reference.IsRepository():
		uses, err := usesOf(st.Reference)
		if err != nil {
			return nil, fmt.Errorf("%w（第 %d 步）", err, number)
		}
		out["uses"] = uses
		inputs := map[string]string(st.Inputs) // 消息里没有 inputs 时也给一个空对象，不写 null
		if inputs == nil {
			inputs = map[string]string{}
		}
		out["with"] = inputs
	case st.Reference.IsContainer():
		out["uses"] = "docker://" + st.Reference.Image
	default:
		return nil, fmt.Errorf("%w：第 %d 步引用的东西不认识（类型 %s）", ErrUnsupported, number, st.Reference.Type)
	}
	if st.ContextName != "" && !strings.HasPrefix(st.ContextName, "__") {
		out["id"] = st.ContextName
	}
	if name := strings.TrimSpace(stepName(st)); name != "" {
		out["name"] = name
	}
	if len(st.Environment) > 0 {
		out["env"] = map[string]string(st.Environment)
	}
	if st.Condition != "" {
		out["if"] = st.Condition
	}
	if v := st.ContinueOnError.Value(); v != nil && v != false {
		out["continue-on-error"] = v
	}
	if v := st.TimeoutInMinutes.Value(); v != nil && v != float64(0) {
		out["timeout-minutes"] = v
	}
	if !st.IsEnabled() {
		out["if"] = false
	}
	return out, nil
}

// stepName 是这一步的展示名：带了模板记号就用记号（里面可以有表达式），否则用现成的展示名。
func stepName(st JobStep) string {
	if s, ok := st.DisplayNameToken.Value().(string); ok && s != "" {
		return s
	}
	return st.DisplayName
}

// usesOf 把动作引用写成 uses 的写法。本仓库工作目录里的动作（repositoryType = self）是 ./<路径>；所在仓库同一版本里的动作
// （repositoryType = selfRepository，工作流里写的是 $/<路径>）是 $/<路径>，由执行器按任务的仓库与提交号去取；其它是
// <仓库>[/<路径>]@<版本>。路径各段合不合法由执行器解析 uses 的时候判断（同控制面下发的任务），这里不替它做。
func usesOf(ref JobReference) (string, error) {
	p := strings.TrimSpace(ref.Path)
	switch {
	case strings.EqualFold(ref.RepositoryType, selfAlias):
		if p == "" {
			return "", fmt.Errorf("%w：本仓库动作没有说明路径", ErrBadJobMessage)
		}
		if !strings.HasPrefix(p, "./") {
			p = "./" + strings.TrimPrefix(p, "/")
		}
		return p, nil
	case strings.EqualFold(ref.RepositoryType, selfRepositoryAlias):
		if p = strings.TrimPrefix(strings.TrimPrefix(p, "$/"), "/"); p == "" {
			return "", fmt.Errorf("%w：所在仓库里的动作没有说明路径", ErrBadJobMessage)
		}
		return "$/" + p, nil
	case ref.RepositoryType == "" || strings.EqualFold(ref.RepositoryType, repositoryTypeGitHub):
		if ref.Name == "" || ref.Ref == "" {
			return "", fmt.Errorf("%w：动作步骤没有说明引用哪个动作", ErrBadJobMessage)
		}
		uses := ref.Name
		if sub := strings.Trim(ref.Path, "/"); sub != "" {
			uses += "/" + sub
		}
		return uses + "@" + ref.Ref, nil
	}
	return "", fmt.Errorf("%w：动作引用的仓库类型 %s 不认识", ErrUnsupported, ref.RepositoryType)
}

// 服务环境变量的名字（官方客户端的 NodeScriptActionHandler.cs 与 ScriptHandler.cs 设置的那几个）。
const (
	envActionsRuntimeURL      = "ACTIONS_RUNTIME_URL"
	envActionsRuntimeToken    = "ACTIONS_RUNTIME_TOKEN"
	envActionsCacheURL        = "ACTIONS_CACHE_URL"
	envActionsResultsURL      = "ACTIONS_RESULTS_URL"
	envActionsIDTokenURL      = "ACTIONS_ID_TOKEN_REQUEST_URL"
	envActionsIDTokenToken    = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
	envActionsCacheServiceV2  = "ACTIONS_CACHE_SERVICE_V2"
	envActionsCacheMode       = "ACTIONS_CACHE_MODE"
	envActionsOrchestrationID = "ACTIONS_ORCHESTRATION_ID"
)

// serviceEnv 按官方客户端的做法取出给步骤进程的服务环境变量（NodeScriptActionHandler.cs:54-92、ScriptHandler.cs:314-327）。
// 取值都在作业消息里名为 SystemVssConnection 的端点——端点的 url、data 里的几个地址、authorization.parameters 里的
// AccessToken——与作业变量里，这里原样交给执行器，不校验也不改写地址。返回两个映射：action 只有 JS 动作步骤才有
// （运行服务、结果服务、缓存服务的地址与访问它们的凭据），step 每一步都有（申请身份令牌的地址与凭据）。
// 消息里没有那个端点，或者端点上既没有地址也没有凭据时，两者为空。
func (m *JobMessage) serviceEnv() (action, step map[string]string) {
	ep := m.Resources.Endpoint(EndpointNameSystem)
	if ep == nil {
		return nil, nil
	}
	token := ep.Authorization.Parameters.value("AccessToken")
	if ep.URL == "" && token == "" {
		return nil, nil
	}
	action = map[string]string{envActionsRuntimeURL: ep.URL}
	action[envActionsRuntimeToken] = token
	if v := ep.Data.value("CacheServerUrl"); v != "" {
		action[envActionsCacheURL] = v
	}
	if v := ep.Data.value("PipelinesServiceUrl"); v != "" {
		action[envActionsRuntimeURL] = v // 端点给了运行服务的地址时，它优先于端点自己的 url
	}
	if v := ep.Data.value("ResultsServiceUrl"); v != "" {
		action[envActionsResultsURL] = v
	}
	// 变量是不是「真」：同官方客户端的 bool.TryParse——只认 true / false（不分大小写，首尾的空白不算）
	isTrue := func(name string) bool { return strings.EqualFold(strings.TrimSpace(m.variable(name)), "true") }
	if isTrue("actions_uses_cache_service_v2") {
		action[envActionsCacheServiceV2] = "True"
	}
	if v := m.variable("actions_cache_mode"); v != "" {
		action[envActionsCacheMode] = v
	}
	if v := ep.Data.value("GenerateIdTokenUrl"); v != "" {
		step = map[string]string{envActionsIDTokenURL: v}
		step[envActionsIDTokenToken] = token
		action[envActionsIDTokenURL], action[envActionsIDTokenToken] = v, token
	}
	// 这一项由服务端的特性开关决定给不给（变量 actions_set_orchestration_id_env_for_actions）
	if isTrue("actions_set_orchestration_id_env_for_actions") {
		if v := m.variable("system.orchestrationId"); v != "" {
			action[envActionsOrchestrationID] = v
			if step == nil {
				step = map[string]string{}
			}
			step[envActionsOrchestrationID] = v
		}
	}
	return action, step
}

// value 按名字取映射里的一项：先按原样找，找不到再不分大小写找；没有返回空串。
func (m mapping) value(name string) string {
	if v, ok := m[name]; ok {
		return v
	}
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// variable 按名字取变量（不分大小写）；没有返回空串。
func (m *JobMessage) variable(name string) string {
	for k, v := range m.Variables {
		if strings.EqualFold(k, name) {
			return v.Value
		}
	}
	return ""
}

// isTokenName：这个名字是不是作业令牌的两个变量名之一（它们不进 secrets 上下文）。
func isTokenName(name string) bool {
	return strings.EqualFold(name, VariableAccessToken) || strings.EqualFold(name, variableAccessToken)
}

// mergeMappings 把几层对象合成一层（后面的覆盖前面的；只差大小写的两个键算同一个，后面的为准）。
func mergeMappings(layers []mapping) map[string]string {
	out := map[string]string{}
	index := map[string]string{} // 小写键 → 输出里现在的键
	for _, layer := range layers {
		for k, v := range layer {
			lower := strings.ToLower(k)
			if prev, ok := index[lower]; ok {
				delete(out, prev)
			}
			index[lower], out[k] = k, v
		}
	}
	return out
}

// jobRunDefaults 取几层 defaults 里 run 下面的 shell 与 working-directory。同官方客户端：带 run 的后一层整个替换前一层
// （不是逐项合并），空值不设。
func jobRunDefaults(layers []defaultsLayer) map[string]string {
	out := map[string]string{}
	for _, layer := range layers {
		for key, run := range layer {
			if !strings.EqualFold(key, "run") {
				continue
			}
			out = map[string]string{}
			for k, v := range mergeMappings([]mapping{run}) {
				if v = strings.TrimSpace(v); v != "" {
					switch strings.ToLower(k) {
					case "shell":
						out["shell"] = v
					case "working-directory":
						out["working-directory"] = v
					}
				}
			}
		}
	}
	return out
}

// maskLines 是一个密钥值要登记打码的几种写法——整值（去掉首尾空白）与去掉首尾空白的每一行（同官方客户端：输出是按行
// 写出来的，多行的值只登记整值的话，单独打出来的某一行就漏了）。空值不登记。
func maskLines(value string) []string {
	whole := strings.TrimSpace(value)
	if whole == "" {
		return nil
	}
	out := []string{whole}
	for _, line := range strings.FieldsFunc(value, func(r rune) bool { return r == '\r' || r == '\n' }) {
		if line = strings.TrimSpace(line); line != "" && line != whole {
			out = append(out, line)
		}
	}
	return out
}

// textOf 取上下文里的一个字符串；不是字符串（或者没有）就是空串。
func textOf(v any) string {
	s, _ := v.(string)
	return s
}

// jobID 是执行器眼里这个作业的 id（github.job 取它）：消息里的作业名，缺省 job，最多 200 个字符。
func jobID(name string) string {
	if name = strings.TrimSpace(name); name == "" {
		return "job"
	}
	return clipText(name, 200)
}

// clipText 把字符串截到最多 n 个字符（不截开多字节字符）。
func clipText(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
