// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

// 协议次版本 1.2 新增的常量与类型（规格：protocol/PROTOCOL.md §3.23「源码直连」）。只增加不修改：
// 1.0 / 1.1 的类型、字段名与取值都不变；新字段一律有才带（指针 + omitempty），不讲 1.2 的控制面照常工作。
//
// 协议版本号常量（ProtocolVersion11，注册请求里的 "1.1"）在这里**没有改**：版本号要等控制面在登记时接受 1.2 的
// 同一次提交里再改成 "1.2"，免得出现「工位已经报 1.2、控制面还不认」的窗口。认领应答里没有 source 字段时，
// 这一版 Runner 的行为与 1.1 完全一样，所以带着 1.1 的版本号先发布是安全的。
//
// 这个包被控制面的 Go 模块复用，所以这里只加不减：已有的标识符一个都不动。

import "encoding/json"

/* ───────── 取值 ───────── */

const (
	// SourceMode：这个任务的源码怎么取（认领应答 source.mode 与结果上报 source.mode 共用）。
	SourceModeDirect = "direct" // 工位直接向代码托管平台取
	// SourceModeRelay：经控制面转发（与从前一样）。
	SourceModeRelay = "relay" // 经控制面转发（与从前一样）
)

const (
	// SourceMethod：取源码的办法。
	SourceMethodArchive = "archive" // 向平台要按提交号打的归档（tar.gz）
	// SourceMethodGit：用 git 按提交号浅取（没有归档接口的平台，只有公开仓库会用）。
	SourceMethodGit = "git" // 用 git 按提交号浅取（没有归档接口的平台，只有公开仓库会用）
	// SourceMethodControl 只出现在结果上报里：源码是经控制面转发来的。
	SourceMethodControl = "control"
)

const (
	// SourceFallback：直连取不到时能不能退回控制面转发。
	SourceFallbackRelay = "relay" // 允许退回
	// SourceFallbackNone：不退回，直连失败按基础设施错误处理。
	SourceFallbackNone = "none" // 不退回，按基础设施错误处理
)

// FallbackAllowed：fallback 这一取值允不允许直连失败后退回控制面转发。空值（没有写）按允许理解（PROTOCOL §3.23：
// 退回默认允许）；不认识的取值也按允许理解，同没有写。
func FallbackAllowed(fallback string) bool { return fallback != SourceFallbackNone }

/* ───────── 认领应答里的 source ───────── */

// Source 是认领应答顶层的 source（§3.23，可选，与 grants 并列）：控制面要工位直接向代码托管平台取源码时才有。
// URL 只在不需要凭据时出现（公开仓库）；私有仓库的限时下载地址到取源码那一步再经 SourceTicket 换取。
//
// 写坏了（不是对象、mode 不是字符串之类）不会让认领失败：按没有处理，照旧经控制面转发，原因见 Problem。
type Source struct {
	lenient
	// Mode 取 direct / relay；整个字段不出现时按 relay 理解。
	Mode string `json:"mode"`
	// Provider 是托管平台（github / atomgit ...），只作说明。
	Provider string `json:"provider,omitempty"`
	// Method 取 archive / git；只在 Mode 为 direct 时有意义。
	Method string `json:"method,omitempty"`
	// URL 是取源码的地址，只在不需要凭据时出现。它属于机密：不写任务目录、日志、产物，不进命令行参数。
	URL string `json:"url,omitempty"`
	// Fallback 取 relay / none；空 = 允许退回。
	Fallback string `json:"fallback,omitempty"`
}

// UnmarshalJSON 解不动时把字段清成零值并记下原因，不返回错误：写坏的 source 按没有处理（照旧经控制面转发）。
// 认领应答里的新字段写坏了，不该让工位连认领都做不成——那会把工位卡在退避里，别的任务也领不到。
func (s *Source) UnmarshalJSON(b []byte) error {
	type plain Source
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		*s = Source{lenient: lenient{bad: err}}
		return nil
	}
	*s = Source(p)
	return nil
}

// IsDirect：控制面是不是要这个任务直连取源码。s 为 nil（应答里没有这个字段）或写坏了都是 false。
func (s *Source) IsDirect() bool { return s != nil && s.bad == nil && s.Mode == SourceModeDirect }

/* ───────── 换取限时下载地址 ───────── */

// SourceTicket 是 POST /v1/runners/tasks/{task_id}/source-ticket 的应答 data（§3.23）。
//
// URL 里带着只对本任务、本仓库有效的限时凭据，属于机密：只留在 Runner 进程的内存里，不写任务目录、日志、产物，
// 不放进命令行参数；要进日志脱敏表。所以这个类型不给出含地址的文字表示（见 String）。
type SourceTicket struct {
	// Method 取 archive / git；空 = 沿用认领应答 source.method。
	Method string `json:"method"`
	URL    string `json:"url"`
	// ExpiresAt 是地址的有效期（ISO8601 UTC）。
	ExpiresAt string `json:"expires_at"`
	// Fallback 取 relay / none；空 = 沿用认领应答 source.fallback。
	Fallback string `json:"fallback"`
}

// String 不带地址：日志、报错信息里用 %v 打印这个值时，限时凭据不会跟着出来。
func (t *SourceTicket) String() string {
	if t == nil {
		return "<nil>"
	}
	return "SourceTicket{method: " + t.Method + ", expires_at: " + t.ExpiresAt + "}"
}

/* ───────── 结果上报里的 source ───────── */

// ResultSource 是 /result 请求体里可选的 source 对象（§3.23）：这个任务的源码实际上是怎么取的，
// 控制面用它审计退回、按接口统计流量。没有取过源码的任务不带。
type ResultSource struct {
	// Mode 取 direct / relay。
	Mode string `json:"mode"`
	// Method 取 archive / git / control（经控制面转发时记 control）。
	Method string `json:"method"`
	// ArchiveSha256 / ArchiveBytes 是 Runner 实际收到的归档的 sha256（十六进制）与字节数：
	// 直连取到归档时一定有；经控制面转发时，读完了整份才有摘要，字节数是实收的字节。git 方式不带。
	ArchiveSha256 string `json:"archive_sha256,omitempty"`
	ArchiveBytes  int64  `json:"archive_bytes,omitempty"`
	// Fallback：这个任务是否因为直连失败而退回过控制面转发。
	Fallback bool `json:"fallback"`
	// Error 是退回或失败原因的简短说明，不超过 200 个字符，不含地址、凭据或路径的查询串。
	Error string `json:"error,omitempty"`
}
