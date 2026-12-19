// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

// Package protocol 是 runner-protocol/1.0 的类型与错误（正本：protocol/PROTOCOL.md）。
//
// 逐字段对齐协议正本：Runner 与控制面必须说同一种话，字段名不能漂。
package protocol

import (
	"encoding/json"
	"fmt"
)

// Version 是注册时上报的协议版本，也是二进制的身份之一。
const Version = "runner-protocol/1.0"

// Envelope 是统一响应信封：`{ok, data, error}`。
type Envelope struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error *ErrorBody      `json:"error"`
}

// ErrorBody 是失败信封里的 error 段。
type ErrorBody struct {
	Code         string `json:"code"`
	Message      string `json:"message"`
	FencingToken int    `json:"fencing_token"`
}

// ProtocolError：控制面明确拒绝（HTTP 非 2xx 或 ok=false）。
type ProtocolError struct {
	Status       int
	Code         string
	Message      string
	FencingToken int
}

func (e *ProtocolError) Error() string {
	return fmt.Sprintf("控制面拒绝：HTTP %d %s：%s", e.Status, e.Code, e.Message)
}

// IsFencingConflict：租约已被回收或换代——立刻停任务、丢本地状态，绝不重试原写操作。
func (e *ProtocolError) IsFencingConflict() bool {
	return e.Status == 409 && e.Code == "fencing_conflict"
}

// IsUnauthorized：工位令牌无效 / 过期 / 被吊销。
func (e *ProtocolError) IsUnauthorized() bool { return e.Status == 401 }

// IsAtCapacity：工位满载，视为忙。
func (e *ProtocolError) IsAtCapacity() bool { return e.Status == 429 }

// TransportError：请求根本没完成（网络错误 / 超时 / 响应不是信封 / 重定向）。
type TransportError struct {
	Msg string
	Err error
}

func (e *TransportError) Error() string { return e.Msg }
func (e *TransportError) Unwrap() error { return e.Err }

/* ───────── 请求 / 响应体 ───────── */

// RegisterBody 是注册请求（§3.1）：用一次性票据登记这台工位，换回工位令牌。
type RegisterBody struct {
	TicketSecret      string   `json:"ticket_secret"`
	Hostname          string   `json:"hostname"`
	OS                string   `json:"os"`
	Capabilities      []string `json:"capabilities"`
	MaxConcurrentTask int      `json:"max_concurrent_tasks"`
	Version           string   `json:"version"`
	IsolationLevel    string   `json:"isolation_level"`
	TaskTypes         []string `json:"task_types"`
	// ProtocolVersion 是这个工位讲的协议版本（可选，PROTOCOL §3.1）：本二进制发 "1.3"（ProtocolVersion13）；
	// 不带按 1.0 理解。Version 是二进制的版本号。
	ProtocolVersion string `json:"protocol_version,omitempty"`
}

// RegisteredWorker 是注册应答里的工位信息：工位 id、租户、工位令牌（只在这里出现一次）、令牌到期时间、
// 心跳间隔与续期提前量（§3.12）。
type RegisteredWorker struct {
	WorkerID             string  `json:"worker_id"`
	TenantID             string  `json:"tenant_id"`
	WorkerToken          string  `json:"worker_token"`
	ExpiresAt            string  `json:"expires_at"`
	HeartbeatIntervalSec float64 `json:"heartbeat_interval_sec"`
	// RenewBeforeSec（可选）：剩余有效期不足这么多秒就该续期（§3.12）；0 = 缺省 21600。
	RenewBeforeSec int `json:"renew_before_sec"`
}

// ClaimedTask 是认领到的任务（§3.2）。Payload 是任务载荷，内容由任务类型决定（`ci.job`、`ci.actions` 等）。
type ClaimedTask struct {
	TaskID               string         `json:"task_id"`
	Mode                 string         `json:"mode"`
	Priority             int            `json:"priority"`
	Type                 string         `json:"type"`
	CapabilitiesRequired []string       `json:"capabilities_required"`
	Payload              map[string]any `json:"payload"`
	CredentialsScope     []string       `json:"credentials_scope"`
	DeadlineAt           *string        `json:"deadline_at"`
	IsolationRequirement string         `json:"isolation_requirement"`
	// Tree / Protocol 是认领应答的可选字段（PROTOCOL §3.2）：不在任务树里 / 不要求 1.1 的任务没有。
	// 解不开时不会让整个认领失败，原因见各自的 Problem 方法。
	Tree     *TaskTree     `json:"tree,omitempty"`
	Protocol *TaskProtocol `json:"protocol,omitempty"`
}

// Lease 是认领时取得的租约：FencingToken 是之后每一次任务级写操作都要带的栅栏令牌，LeaseExpiresAt 与
// LeaseTTLSec 是到期时间与时长。租约到期前没有续上，控制面会收回任务，此后的写操作得到 409。
type Lease struct {
	FencingToken   int     `json:"fencing_token"`
	LeaseExpiresAt string  `json:"lease_expires_at"`
	LeaseTTLSec    float64 `json:"lease_ttl_sec"`
}

// Grant 是认领时随任务下发的一枚任务级授权：按标签（任务的 credentials_scope 之一）签发，
// 在 ExpiresAt 之前可以拿它换明文（§3.10）。
type Grant struct {
	Label     string `json:"label"`
	GrantID   string `json:"grant_id"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// ClaimResponse 是认领应答（§3.2）：没有任务时 Task 与 Lease 为 nil、Grants 为空。
type ClaimResponse struct {
	Task   *ClaimedTask `json:"task"`
	Lease  *Lease       `json:"lease"`
	Grants []Grant      `json:"grants"`
	// ClaimWaitMS 只出现在没有任务的应答里（PROTOCOL §3.2 长轮询）：控制面这一次最多等了多少毫秒才回的空。
	// 请求里没带 wait_ms、或者控制面不支持长轮询时没有这个字段——工位据此退回自己的定时轮询。
	ClaimWaitMS int `json:"claim_wait_ms,omitempty"`
	// Resume 是续做的准备（可选，PROTOCOL §3.20）：任务是续做时才有。
	Resume *Resume `json:"resume,omitempty"`
	// Source 说明这个任务的源码怎么取（协议 1.2，可选，PROTOCOL §3.23）：控制面要工位直接向代码托管平台
	// 取源码时才有。没有这个字段，或者写坏了，都按经控制面转发处理。
	Source *Source `json:"source,omitempty"`
	// TaskCredential 是这个任务的短期凭据（协议 1.3，可选）：只对以 1.3 登记的工位下发，控制面也可以不下发
	// （没有这个字段时任务级请求用工位令牌）。只在内存里保存，不落盘、不进日志。
	TaskCredential *TaskCredential `json:"task_credential,omitempty"`
}

// HeartbeatBody 是心跳请求（§3.4）：不带任务号的是工位级心跳；带任务号的除了心跳，还给这个任务续租。
type HeartbeatBody struct {
	TaskID       *string `json:"task_id"`
	FencingToken *int    `json:"fencing_token"`
	RunningTasks int     `json:"running_tasks"`
	Available    bool    `json:"available"`
	// RunnerVersion / Cleaning 是协议 1.4 的两个可选字段（PROTOCOL §3.25），只属于**不带任务号**的工位级心跳：
	// 带任务号的心跳里填了它们也不会发出去（见 protocol14.go 的 MarshalJSON）。它们有才带，不讲 1.4 的控制面照常工作。
	RunnerVersion string `json:"runner_version,omitempty"`
	Cleaning      bool   `json:"cleaning,omitempty"`
}

// HeartbeatResponse 是心跳应答（§3.4）：续租的结果、任务此刻的状态，以及换新的任务级凭据（协议 1.3）。
type HeartbeatResponse struct {
	LeaseExpiresAt *string `json:"lease_expires_at"`
	Renewed        bool    `json:"renewed"`
	TaskStatus     *string `json:"task_status"`
	// TaskCredential：带任务编号的心跳应答里可能带一张新的任务级凭据（协议 1.3，可选；剩余有效期不足三分之一时换新）。
	// 旧的那张到它自己的到期时间之前仍然有效。不带任务编号的心跳应答里没有这个字段。
	TaskCredential *TaskCredential `json:"task_credential,omitempty"`
}

// ArtifactResponse 是产物上传（§3.6）的应答：这份产物的引用名、控制面自己算的摘要与收下的字节数。
type ArtifactResponse struct {
	ResultRef string `json:"result_ref"`
	Sha256    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
}

// JobLogResponse 是作业日志上传（§3.14）的响应：控制面收下的字节数与它自己算的摘要。
type JobLogResponse struct {
	Bytes  int64  `json:"bytes"`
	Sha256 string `json:"sha256"`
}

// FailBody 是失败上报（§3.8）。IsInfraError 为 true 表示失败出在基础设施上，控制面不把它计入重试次数。
type FailBody struct {
	Error        string `json:"error"`
	IsInfraError bool   `json:"is_infra_error"`
}

// ResultBody 是结果上报（§3.7）：ResultSummary 是自报的摘要，任务是否完成由控制面的验收决定；
// ResultRef 是产物上传返回的引用名；Cost 记录这次任务的用量。
type ResultBody struct {
	ResultSummary map[string]any `json:"result_summary"`
	ResultRef     *string        `json:"result_ref"`
	Cost          map[string]any `json:"cost"`
	// Source 记录这个任务的源码实际上是怎么取的（协议 1.2，可选，PROTOCOL §3.23）：
	// 取过源码的任务才带；不带时序列化出来没有这个键，只讲 1.0 / 1.1 的控制面照常工作。
	Source *ResultSource `json:"source,omitempty"`
}

// AskApprovalBody 是申请审批的请求（§3.9）：作业要做的一件事、作用的对象与理由。
// 发出之后任务停下来等人工裁决，批准后用同一个栅栏令牌继续。
type AskApprovalBody struct {
	Action string  `json:"action"`
	Target *string `json:"target"`
	Reason *string `json:"reason"`
}

// ApprovalRequest 是申请审批的应答（§3.9）。Status 是 pending 或 auto_rejected：后者表示请求已被自动拒绝，
// 任务到此终结，调用方不得继续执行。
type ApprovalRequest struct {
	RequestID        string `json:"request_id"`
	Status           string `json:"status"`
	TaskStatus       string `json:"task_status"`
	InjectionSignals any    `json:"injection_signals"`
}

// ResolvedSecret 是换明文（§3.10）的应答：标签与它的明文。明文只在内存里使用，不落盘、不进日志。
type ResolvedSecret struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// LLMKey 是取模型 key（§3.11）的应答：key 与它的编号。
type LLMKey struct {
	Key   string `json:"key"`
	KeyID string `json:"key_id"`
}
