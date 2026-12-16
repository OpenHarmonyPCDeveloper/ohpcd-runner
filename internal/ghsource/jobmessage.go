// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 作业消息——GitHub 取到任务之后下发的作业内容。类型对应官方客户端的 AgentJobRequestMessage
// （src/Sdk/DTPipelines/Pipelines/AgentJobRequestMessage.cs）和它引用的几个类型；字段名与线上一致（小驼峰），
// 官方客户端读的时候不区分大小写，Go 的解码也一样。
//
// 线上写法里与这里有关的几处（都对照过官方源码）：
//   - 枚举值可以写成整数，也可以写成字符串（StepConverter、ActionStepDefinitionReferenceConverter 两种都收）；
//   - 作业级环境变量、缺省值、步骤的 with 与 env、作业的输出是「模板记号」（见 token.go）：值是标量，或者是带着 ${{ }}
//     的表达式，到执行的时候才求值；解码时统一收成文字；
//   - contextData 是带类型标记的结构（PipelineContextDataJsonConverter）——标量直接写，数组是 {"t":1,"a":[…]}，
//     对象是 {"t":2,"d":[{"k":…,"v":…}]}；解码时统一还原成普通的值；
//   - run 步骤也是动作步骤，reference.type 是 script，脚本正文在 inputs.script。

// ErrBadJobMessage：GitHub 下发的作业消息读不出来（不是这份协议约定的形状）。
var ErrBadJobMessage = errors.New("GitHub 下发的作业消息读不出来")

// JobMessage 是 GitHub 下发的作业消息。只列出取任务、执行与上报用得到的字段。
type JobMessage struct {
	MessageType          string            `json:"messageType"`
	Plan                 PlanReference     `json:"plan"`
	Timeline             TimelineReference `json:"timeline"`
	JobID                string            `json:"jobId"`
	JobDisplayName       string            `json:"jobDisplayName"`
	JobName              string            `json:"jobName"`
	JobContainer         json.RawMessage   `json:"jobContainer"`
	JobServiceContainers json.RawMessage   `json:"jobServiceContainers"`
	JobOutputs           mapping           `json:"jobOutputs"`
	RequestID            int64             `json:"requestId"`
	LockedUntil          string            `json:"lockedUntil"`
	Resources            JobResources      `json:"resources"`
	ContextData          map[string]any    `json:"contextData"`
	Workspace            WorkspaceOptions  `json:"workspace"`
	Mask                 []MaskHint        `json:"mask"`
	EnvironmentVariables []mapping         `json:"environmentVariables"`
	// Defaults 的每一层是 {run: {shell, working-directory}}，层与里面的值都是映射记号
	Defaults           []defaultsLayer     `json:"defaults"`
	ActionsEnvironment json.RawMessage     `json:"actionsEnvironment"`
	Variables          map[string]Variable `json:"variables"`
	Steps              []JobStep           `json:"steps"`
	FileTable          []string            `json:"fileTable"`
	BillingOwnerID     string              `json:"billingOwnerId"`
}

// PlanReference 是这次运行所属的计划：上报结果时按它找任务。
type PlanReference struct {
	ScopeIdentifier string `json:"scopeIdentifier"`
	PlanID          string `json:"planId"`
	PlanType        string `json:"planType"`
	Version         int    `json:"version"`
}

// TimelineReference 是这次运行的时间线：上报步骤状态时按它找时间线记录。
type TimelineReference struct {
	ID       string `json:"id"`
	ChangeID int    `json:"changeId"`
}

// WorkspaceOptions 是作业工作目录的清理方式（这一版不看它，由内置 checkout 的 clean 输入决定）。
type WorkspaceOptions struct {
	Clean string `json:"clean"`
}

// MaskHint 是一条掩码提示。Type 是 regex（整数写法 2）时 Value 是正则表达式，其余类型官方客户端也不用。
type MaskHint struct {
	Type  enumText `json:"type"`
	Value string   `json:"value"`
}

// Variable 是作业的一个变量。IsSecret 为真时它的值是密钥（进 secrets 上下文，不进环境变量）。
type Variable struct {
	Value    string `json:"value"`
	IsSecret bool   `json:"isSecret"`
}

// JobResources 是作业用得到的资源：服务端点、仓库与容器。
type JobResources struct {
	Endpoints    []JobEndpoint   `json:"endpoints"`
	Repositories json.RawMessage `json:"repositories"`
	Containers   json.RawMessage `json:"containers"`
}

// JobEndpoint 是一个服务端点。GitHub 现在下发的作业消息里只有 SystemVssConnection 一个端点：它的 url 是续租与上报结果
// 用的运行服务地址，authorization.parameters 里的 AccessToken 是访问它与结果服务用的凭据（作业自己的凭据）。
// 仓库与工作流信息不在端点里，在 contextData.github 里。
type JobEndpoint struct {
	Data          mapping `json:"data"`
	Name          string  `json:"name"`
	URL           string  `json:"url"`
	Authorization struct {
		Parameters mapping `json:"parameters"`
		Scheme     string  `json:"scheme"`
	} `json:"authorization"`
	IsShared bool `json:"isShared"`
	IsReady  bool `json:"isReady"`
}

// Endpoint 按名字取端点（不分大小写）；没有返回 nil。
func (r *JobResources) Endpoint(name string) *JobEndpoint {
	for i := range r.Endpoints {
		if strings.EqualFold(r.Endpoints[i].Name, name) {
			return &r.Endpoints[i]
		}
	}
	return nil
}

// EndpointNameSystem 是作业消息里固定会有的那个端点。
const (
	EndpointNameSystem  = "SystemVssConnection"
	VariableAccessToken = "system.github.token"
)

// jobMessageTypeLegacy 是旧版接口给出的作业消息的类型；运行服务给出的作业消息类型是 RunnerJobRequest（见 MessageJobRequest）。
const jobMessageTypeLegacy = "PipelineAgentJobRequest"

// JobStep 是作业的一步（官方客户端的 ActionStep）。run 步骤的 Reference.Type 是 script，uses 步骤是 repository
// 或 containerRegistry。
type JobStep struct {
	// Enabled 缺省（没有下发）是 true；下发了 false 表示这一步被停用
	Enabled          *bool         `json:"enabled"`
	DisplayName      string        `json:"displayName"`
	DisplayNameToken templateValue `json:"displayNameToken"`
	Type             enumText      `json:"type"`
	Reference        JobReference  `json:"reference"`
	ContextName      string        `json:"contextName"`
	Environment      mapping       `json:"environment"`
	Inputs           mapping       `json:"inputs"`
	Condition        string        `json:"condition"`
	ContinueOnError  tokenValue    `json:"continueOnError"`
	TimeoutInMinutes tokenValue    `json:"timeoutInMinutes"`
	Background       bool          `json:"background"`
	ParallelGroupID  string        `json:"parallelGroupId"`
}

// IsEnabled：这一步没有被停用。
func (s JobStep) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// IsAction：这一步是不是动作步骤（整数写法 4）。
func (s JobStep) IsAction() bool { return s.Type.is(4, "action") }

// JobReference 是动作步骤引用的东西：脚本、仓库里的动作，或容器镜像。
type JobReference struct {
	Type           enumText `json:"type"`
	Image          string   `json:"image"`
	Name           string   `json:"name"`
	Ref            string   `json:"ref"`
	RepositoryType string   `json:"repositoryType"`
	Path           string   `json:"path"`
}

// IsScript / IsRepository / IsContainer：引用的类型（整数写法 3 / 1 / 2）。
func (r JobReference) IsScript() bool     { return r.Type.is(3, "script") }
func (r JobReference) IsRepository() bool { return r.Type.is(1, "repository") }
func (r JobReference) IsContainer() bool  { return r.Type.is(2, "containerRegistry") }

// enumText 是可以写成整数、也可以写成字符串的枚举值：解码后保留原样（整数写成十进制文字），比较时不分大小写。
type enumText string

func (e *enumText) UnmarshalJSON(b []byte) error {
	var n float64
	if err := json.Unmarshal(b, &n); err == nil {
		*e = enumText(strconv.FormatInt(int64(n), 10))
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("枚举值只能是整数或字符串")
	}
	*e = enumText(s)
	return nil
}

// is：值是不是这个整数写法，或者这个名称（不分大小写）。
func (e enumText) is(number int, name string) bool {
	return string(e) == strconv.Itoa(number) || strings.EqualFold(string(e), name)
}

// mapping 是模板记号里的对象（作业级环境变量、缺省值里面的 run、步骤的 with 与 env、作业的输出、端点的授权参数），
// 解码之后键是文字，值也一律收成文字（见 token.go）。数字与布尔写成文字（同 GitHub：true / false，数字不带多余的零），
// null 是空串。
type mapping map[string]string

func (m *mapping) UnmarshalJSON(b []byte) error {
	out, err := decodeMappingJSON(b)
	if err != nil {
		return err
	}
	*m = out
	return nil
}

// defaultsLayer 是缺省值的一层：键到值的映射，值本身也是一个映射记号（run 下面的 shell 与 working-directory），或者没有值。
type defaultsLayer map[string]mapping

func (l *defaultsLayer) UnmarshalJSON(b []byte) error {
	var raw any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if isNullToken(raw) {
		*l = defaultsLayer{}
		return nil
	}
	pairs, err := mappingPairs(raw)
	if err != nil {
		return err
	}
	out := make(defaultsLayer, len(pairs))
	for _, pair := range pairs {
		if isNullToken(pair.value) {
			out[pair.key] = mapping{}
			continue
		}
		value, err := decodeMapping(pair.value)
		if err != nil {
			return fmt.Errorf("键 %s 的值读不成映射—— %v", pair.key, err)
		}
		out[pair.key] = value
	}
	*l = out
	return nil
}

// decodeMappingJSON 读出一个映射记号；没有内容（null）读成空对象。
func decodeMappingJSON(b []byte) (mapping, error) {
	var raw any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	if isNullToken(raw) {
		return mapping{}, nil
	}
	return decodeMapping(raw)
}

// decodeMapping 把一个映射记号（或者直接写键值的对象）读成键到文字的映射。
func decodeMapping(v any) (mapping, error) {
	pairs, err := mappingPairs(v)
	if err != nil {
		return nil, err
	}
	out := make(mapping, len(pairs))
	for _, pair := range pairs {
		text, err := tokenText(pair.value)
		if err != nil {
			return nil, fmt.Errorf("键 %s 的值读不成文字—— %v", pair.key, err)
		}
		out[pair.key] = text
	}
	return out, nil
}

// scalarText 把一个 JSON 标量写成文字。
func scalarText(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	case bool:
		return strconv.FormatBool(x), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	}
	return "", errors.New("不是标量")
}

// DecodeJobMessage 解码作业消息。contextData 在这里就从带类型标记的写法还原成普通的值。
func DecodeJobMessage(data []byte) (*JobMessage, error) {
	var raw struct {
		JobMessage
		RawContext map[string]json.RawMessage `json:"contextData"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%w：%v", ErrBadJobMessage, err)
	}
	msg := raw.JobMessage
	msg.ContextData = make(map[string]any, len(raw.RawContext))
	for k, v := range raw.RawContext {
		value, err := decodeContext(v)
		if err != nil {
			return nil, fmt.Errorf("%w：contextData.%s %v", ErrBadJobMessage, k, err)
		}
		msg.ContextData[k] = value
	}
	// plan.scopeIdentifier 只在旧版的接口里有（官方客户端也原样交给那些接口），GitHub 现在下发的消息里没有它，所以不要求
	if msg.JobID == "" || msg.Plan.PlanID == "" || msg.Timeline.ID == "" {
		return nil, fmt.Errorf("%w：缺少 jobId、planId 或 timeline", ErrBadJobMessage)
	}
	return &msg, nil
}

// HasContainer：这个作业要求跑在容器里（作业容器或服务容器）。这一版的执行器不支持。
func (m *JobMessage) HasContainer() bool {
	return notNull(m.JobContainer) || notNull(m.JobServiceContainers)
}

// notNull：这个字段有没有内容。模板记号里的 null 记号（{"type":7}，带着位置信息时不写成 null）也算没有内容。
func notNull(raw json.RawMessage) bool {
	if strings.TrimSpace(string(raw)) == "" {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return true
	}
	return !isNullToken(v)
}

// contextDataType 是 contextData 里的类型标记（官方客户端的 PipelineContextDataType）。
const (
	ctxString     = 0
	ctxArray      = 1
	ctxDictionary = 2
	ctxBoolean    = 3
	ctxNumber     = 4
	ctxCaseDict   = 5
)

// decodeContext 把 contextData 的一个值还原成普通的值：字符串、布尔、数字、数组、对象（对象统一收成 map，键保持原样）。
// 没有类型标记的对象按官方读取器的做法当成字符串（取 s）。
func decodeContext(data []byte) (any, error) {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	return contextValue(v)
}

func contextValue(v any) (any, error) {
	scalar, isScalar := v.(string)
	if isScalar {
		return scalar, nil
	}
	switch v.(type) {
	case bool, float64, nil:
		return v, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("不是标量，也不是带类型标记的结构")
	}
	marker, marked := obj["t"]
	if !marked {
		s, _ := obj["s"].(string)
		return s, nil
	}
	kind, ok := marker.(float64)
	if !ok || kind != float64(int64(kind)) {
		return nil, errors.New("类型标记不是整数")
	}
	switch int(kind) {
	case ctxString:
		s, _ := obj["s"].(string)
		return s, nil
	case ctxBoolean:
		b, _ := obj["b"].(bool)
		return b, nil
	case ctxNumber:
		n, _ := obj["n"].(float64)
		return n, nil
	case ctxArray:
		items, _ := obj["a"].([]any)
		out := make([]any, 0, len(items))
		for _, item := range items {
			value, err := contextValue(item)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		return out, nil
	case ctxDictionary, ctxCaseDict:
		pairs, _ := obj["d"].([]any)
		out := make(map[string]any, len(pairs))
		for _, item := range pairs {
			pair, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("对象里的键值对不是对象")
			}
			key, _ := pair["k"].(string)
			value, err := contextValue(pair["v"])
			if err != nil {
				return nil, err
			}
			out[key] = value
		}
		return out, nil
	}
	return nil, fmt.Errorf("不认识的类型标记 %d", int(kind))
}
