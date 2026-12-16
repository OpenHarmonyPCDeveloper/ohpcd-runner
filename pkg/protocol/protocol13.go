// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

// 协议 1.3：按任务的短期凭据（task_credential）。
//
// 只增加不修改：Version11 / ProtocolVersion11 等已有的标识符一个都不动（控制面的 Go 模块复用这个包，
// 任务树的门槛等判断仍按 1.1）。Runner 这边登记、指纹、身份记录改用下面的 1.3 常量。

import "encoding/json"

const (
	// Version13 是本二进制现在讲的协议版本，写法同 Version（runner-protocol/<主>.<次>）。
	Version13 = "runner-protocol/1.3"
	// ProtocolVersion13 是注册请求里 protocol_version 字段的取值。控制面接受 1.0、1.1、1.2、1.3。
	ProtocolVersion13 = "1.3"
)

// 1.3 的出错码。
const (
	// CodeWorkerTokenNotAllowed：登记为 1.3 的工位用长期的工位令牌调了任务级接口（401）。
	CodeWorkerTokenNotAllowed = "worker_token_not_allowed"
	// CodeLineageExpired：续期链到了上限（401），只能凭票据重新登记。
	CodeLineageExpired = "auth_token_lineage_expired"
)

// TaskCredential 是按任务签发的短期凭据（协议 1.3 新增）。只对以 1.3 登记的工位下发，控制面也可以不下发。
//
// 它只存在于 Runner 进程的内存里：不写任务目录、日志、产物，不交给作业步骤；写进任何日志之前都要遮掉。
type TaskCredential struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// UnmarshalJSON 解不动、或者没有 token 时不报错，把字段清成零值：Runner 把零值当作「没有凭据」，照旧用工位令牌。
// 认领应答里的新字段写坏了，不该让工位连认领都做不成——那会把工位卡在退避里（做法同 Source）。
func (c *TaskCredential) UnmarshalJSON(b []byte) error {
	type plain TaskCredential
	var p plain
	if err := json.Unmarshal(b, &p); err != nil || p.Token == "" {
		*c = TaskCredential{}
		return nil
	}
	*c = TaskCredential(p)
	return nil
}

// Usable：这张凭据能不能用（认领应答里没有、写坏了、没有 token 都是 false）。
func (c *TaskCredential) Usable() bool { return c != nil && c.Token != "" }

// IsWorkerTokenNotAllowed：err 是 401 worker_token_not_allowed。
func (e *ProtocolError) IsWorkerTokenNotAllowed() bool {
	return e != nil && e.Status == 401 && e.Code == CodeWorkerTokenNotAllowed
}

// IsLineageExpired：err 是 401 auth_token_lineage_expired（续期链到了上限）。
func (e *ProtocolError) IsLineageExpired() bool {
	return e != nil && e.Status == 401 && e.Code == CodeLineageExpired
}
