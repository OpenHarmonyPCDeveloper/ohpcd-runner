// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package protocol

// 协议 1.1 的常量与类型（PROTOCOL.md §3.16–§3.22）。与 1.0 兼容：
// 1.0 的类型、字段名与取值都保留；1.1 的字段一律有才带（指针 + omitempty），只讲 1.0 的控制面照常工作。
//
// 这个包被控制面的 Go 模块复用，所以这里只加不减：已有的标识符一个都不动。

import "encoding/json"

/* ───────── 版本 ───────── */

// Version11 是协议 1.1 的版本号，写法同 Version（runner-protocol/<主>.<次>）。
// 协议版本进本地身份信息与注册指纹：协议版本变了，控制面那边的登记就过时了，启动时要重新注册。
// Version 的取值是 1.0——控制面那边按它理解只讲 1.0 的工位。
const Version11 = "runner-protocol/1.1"

// ProtocolVersion11 是注册请求里 protocol_version 字段的取值（PROTOCOL §3.1：讲 1.1 的工位发 "1.1"；不带按 1.0 理解）。
const ProtocolVersion11 = "1.1"

/* ───────── 任务树接口 ───────── */

// 任务树接口的四种请求（PROTOCOL §3.16–3.19）。认领应答的 task.protocol.task_api 里列的就是这些名字，
// 回环任务接口的请求种类也叫这个名字。
const (
	TreeAPIDelegate = "delegate"
	TreeAPIAsk      = "ask"
	TreeAPIReturn   = "return"
	// TreeAPIRequestApproval 是申请审批（§3.18）。它的应答有三种（open / not_required / auto_rejected），都是 200：
	// 调用方要读应答里的 state：open 与 auto_rejected 表示任务已经交还控制面，not_required 表示不需要批准。
	// state 是别的取值或者没有 state 时，Runner 一律按已交还处理（宁可停，不可放行）。
	TreeAPIRequestApproval = "request-approval"
)

// IsTreeAPIKind：name 是不是任务树接口的请求种类。
func IsTreeAPIKind(name string) bool {
	return name == TreeAPIDelegate || name == TreeAPIAsk || name == TreeAPIReturn || name == TreeAPIRequestApproval
}

// 任务树接口应答里 state 的取值（PROTOCOL §3.16–3.18）。
const (
	TreeStateOpen         = "open"          // 委派成功 / 需要人回答或批准：后两者从这一刻起租约不再属于工位
	TreeStateAutoRejected = "auto_rejected" // 文本疑似提示词注入，任务已终结
	TreeStateNotRequired  = "not_required"  // 申请审批：不需要批准，作业继续
)

/* ───────── 任务树相关的状态（PROTOCOL §3.22） ───────── */

// 三个状态都不持有租约、不占用工位。心跳应答的 task_status 出现它们，说明这次租约已经交还，
// 工位应当停止手头的作业。
const (
	StatusWaitingChildren = "waiting_children"
	StatusWaitingAnswer   = "waiting_answer"
	StatusReadyToResume   = "ready_to_resume"
)

// IsHandedBackStatus：task_status 是不是「租约已交还」的三个状态之一。
func IsHandedBackStatus(status string) bool {
	return status == StatusWaitingChildren || status == StatusWaitingAnswer || status == StatusReadyToResume
}

/* ───────── 认领应答里 1.1 的字段 ───────── */

// lenient 是 1.1 的可选字段共用的记法：解不动时不让整个认领应答解码失败，只把原因记下来（见各类型的 UnmarshalJSON）。
// 认领应答里 1.1 的字段写坏了，不该让工位连认领都做不成——那会把工位卡在退避里，别的任务也领不到。
type lenient struct{ bad error }

// Problem 返回这个字段解不开的原因；nil = 字段合法（或不是从 JSON 解出来的）。
func (l lenient) Problem() error { return l.bad }

// TaskTree 是任务在任务树里的位置（PROTOCOL §3.2，认领应答的 task.tree）。根任务的 depth 是 0、parent_task_id 是 null；
// 子任务的 depth 是父任务的 depth 加一。
type TaskTree struct {
	lenient
	TreeID       string  `json:"tree_id"`
	Depth        int     `json:"depth"`
	ParentTaskID *string `json:"parent_task_id"`
}

// UnmarshalJSON 解不动时把字段清成零值并记下原因，不返回错误：写坏的 tree 按没有处理（与不在任务树里的任务一样）。
func (t *TaskTree) UnmarshalJSON(b []byte) error {
	type plain TaskTree
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		*t = TaskTree{lenient: lenient{bad: err}}
		return nil
	}
	*t = TaskTree(p)
	return nil
}

// TaskProtocol 是任务对协议的要求（PROTOCOL §3.2，认领应答的 task.protocol）：任务要求 1.1 时才有。
// TaskAPI 列出这个任务允许经回环任务接口调用的种类，1.1 里固定为 delegate / ask / return / request-approval 四项。
type TaskProtocol struct {
	lenient
	MinVersion string   `json:"min_version"`
	TaskAPI    []string `json:"task_api"`
}

// UnmarshalJSON 同 TaskTree：写坏的 protocol 按没有处理（不给步骤任务接口，与不带 task.protocol 的任务一样）。
func (t *TaskProtocol) UnmarshalJSON(b []byte) error {
	type plain TaskProtocol
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		*t = TaskProtocol{lenient: lenient{bad: err}}
		return nil
	}
	*t = TaskProtocol(p)
	return nil
}

// Resume 是续做的准备（PROTOCOL §3.20，认领应答顶层的 resume）：任务是续做时才有。
type Resume struct {
	lenient
	// Kind 取 children（等子任务）或 answer（等回答）。
	Kind string `json:"kind"`
	// OwnSummary 是上次交还时给的 summary（JSON 对象），原样带回。
	OwnSummary json.RawMessage `json:"own_summary,omitempty"`
	// OwnNotes 是上次交还时给的 notes。
	OwnNotes *string `json:"own_notes,omitempty"`
	// Children 是等子任务时的子任务（Kind 为 children 时才有）。
	Children []ResumeChild `json:"children,omitempty"`
	// Question / Answer 是等回答时的提问与回答（Kind 为 answer 时才有）。
	Question *ResumeQuestion `json:"question,omitempty"`
	Answer   *ResumeAnswer   `json:"answer,omitempty"`
	// Raw 是认领应答里 resume 的原文：任务目录里的 resume.json 用它写，控制面以后加了字段也原样带给作业。
	// 不是从 JSON 解出来的时候为空，那时按上面的字段序列化。
	Raw json.RawMessage `json:"-"`
}

// UnmarshalJSON 记下原文再解字段；解不动时清成零值并记下原因，不返回错误。
// 与 tree / protocol 不同，写坏的 resume 不能按「没有」处理——续做的任务从头再跑一遍会把子任务再委派一次，
// 所以调用方要按基础设施错误上报（见 Resume.Problem）。
func (r *Resume) UnmarshalJSON(b []byte) error {
	type plain Resume
	raw := append(r.Raw[:0], b...)
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		*r = Resume{lenient: lenient{bad: err}, Raw: raw}
		return nil
	}
	*r = Resume(p)
	r.Raw = raw
	return nil
}

// ResumeChild 是一次委派的结果（PROTOCOL §3.20「等子任务」）。
type ResumeChild struct {
	TaskID       string `json:"task_id"`
	DelegationID string `json:"delegation_id"`
	// State 取 completed / failed / cancelled。
	State string `json:"state"`
	// Summary 是子任务经 /result 交回的 result_summary，原样带回；超过 64 KiB 时被截断并带 Truncated。
	Summary   json.RawMessage `json:"summary,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	// Error 是子任务经 /fail 交回的错误说明或取消原因，仅失败与被取消的子任务有。
	Error string `json:"error,omitempty"`
	// Artifact 是子任务经产物接口上传的产物引用；子任务没有上传产物时没有这个字段。
	Artifact *ResumeArtifactRef `json:"artifact,omitempty"`
}

// ResumeArtifactRef 是子任务的产物引用（PROTOCOL §3.20）：Ref 是产物接口返回的 result_ref。
type ResumeArtifactRef struct {
	Ref    string `json:"ref"`
	Sha256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// ResumeQuestion 是续做时带回的提问（PROTOCOL §3.20「等回答」）。Kind 取 ask 或 approval。
type ResumeQuestion struct {
	QuestionID string   `json:"question_id"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Options    []string `json:"options"`
}

// ResumeAnswer 是提问得到的回答（PROTOCOL §3.20）。Status 取 answered / approved / timeout；
// timeout 时 Value 为 nil，由任务自己决定接下来怎么做。
type ResumeAnswer struct {
	Status string  `json:"status"`
	Value  *string `json:"value"`
	Note   string  `json:"note,omitempty"`
	By     string  `json:"by,omitempty"`
	At     string  `json:"at,omitempty"`
}

/* ───────── 申请审批（1.1） ───────── */

// RequestApprovalBody 是申请审批（PROTOCOL §3.18）的请求体。它与 §3.9 的 ask-approval 是两件事：
// ask-approval 让任务停在 waiting_human、工位不释放；这里的申请让人批准的同时释放工位，批准后任务重新排队、被认领后续做。
type RequestApprovalBody struct {
	Action RequestApprovalAction `json:"action"`
}

// RequestApprovalAction 是要申请批准的动作。
type RequestApprovalAction struct {
	// Category 取 publish_external / change_production_or_public_repo / install_system_software / other。
	Category string `json:"category"`
	Action   string `json:"action"`
	Target   string `json:"target,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// DeadlineAt 为空时缺省为当前时间加规则 approval.timeout_minutes。
	DeadlineAt *string `json:"deadline_at,omitempty"`
}

// RequestApprovalReply 是申请审批的应答：State 取 open / not_required / auto_rejected（见 TreeState*）。
type RequestApprovalReply struct {
	QuestionID *string `json:"question_id"`
	State      string  `json:"state"`
	TaskStatus string  `json:"task_status"`
	DeadlineAt *string `json:"deadline_at"`
}
