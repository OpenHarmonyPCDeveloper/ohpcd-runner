// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

// 协议 1.1 新增的端点（PROTOCOL.md §3.16–3.21）。只增加不修改：1.0 的 call / responseError 与各端点方法原样不动。
//
// 任务树接口（委派、向人提问、申请审批、交还工位）的请求体与应答都带结构化的附加信息，而且以后还会加字段，
// 所以这里不把 data 定成结构体：请求体原样发出，应答的 data / error 原样带回，由调用方决定怎么用。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

/* ───────── 错误 ───────── */

// RejectedError：控制面明确拒绝了任务树接口（协议 1.1）的某次请求。
//
// 嵌入的 ProtocolError 让判别与 1.0 的接口一致：IsFencingConflict（409 fencing_conflict）、IsUnauthorized（401）
// 照常可用。Raw 是信封 error 段的原文——结构化的附加信息（delegation_rejected 的 delegation_id 与 rule_check）
// 都在里面，回环任务接口与 tasktool 把它原样带给作业。
type RejectedError struct {
	*ProtocolError
	Raw json.RawMessage
}

// Unwrap 让 errors.As(err, new(*ProtocolError)) 以及 IsFencingConflict 这类判别照常工作。
func (e *RejectedError) Unwrap() error { return e.ProtocolError }

// ErrorJSON 返回要原样带给作业的 error 对象：控制面按信封给了就用它的原文；控制面没按信封回
// （裸 JSON 的出错应答）时按 code / message 拼一个，至少让脚本能按 code 分支。
func (e *RejectedError) ErrorJSON() json.RawMessage {
	raw := bytes.TrimSpace(e.Raw)
	if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		return raw
	}
	if e.ProtocolError == nil {
		return json.RawMessage(`{}`)
	}
	b, _ := json.Marshal(map[string]string{"code": e.ProtocolError.Code, "message": e.ProtocolError.Message})
	return b
}

/* ───────── 发送 ───────── */

// treeCall 把请求体的 JSON 原文发给控制面的任务树接口，把信封里的 data / error 原样带回。
// 判错规则与 call 相同（非信封 → TransportError；非 2xx、ok=false 或带 error → 拒绝），只是拒绝时留住 error 的原文。
func treeCall(ctx context.Context, c *Client, method, path string, o reqOpts) (json.RawMessage, error) {
	timeout := c.timeout
	if o.timeout > 0 {
		timeout = o.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, c.base+"/v1"+path, bytes.NewReader(o.raw))
	if err != nil {
		return nil, &TransportError{Msg: "请求构造失败：" + err.Error(), Err: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if o.token != "" {
		req.Header.Set("Authorization", "Bearer "+o.token)
	}
	if o.fencing != nil {
		req.Header.Set("X-Ohpcd-Fencing-Token", strconv.Itoa(*o.fencing))
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("控制面不可达：%s %s：%s", method, path, cause(err)), Err: err}
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("控制面响应读取失败：%s %s：%s", method, path, cause(err)), Err: err}
	}
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(text, &env); err != nil {
		// 重定向（我们不跟随）与裸 500 错误页都落在这里：宁可当不可达，也不把 HTML 当成功
		return nil, &TransportError{Msg: fmt.Sprintf("控制面响应不是信封：%s %s → HTTP %d", method, path, resp.StatusCode), Err: err}
	}
	var shape map[string]json.RawMessage
	_ = json.Unmarshal(text, &shape)
	_, hasOK := shape["ok"]
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && !hasOK {
		// 2xx 但根本不是信封（门户页 / 代理 / 配错的反向代理回的 JSON）：当不可达
		return nil, &TransportError{Msg: fmt.Sprintf("控制面响应不是信封：%s %s → HTTP %d", method, path, resp.StatusCode)}
	}
	hasError := len(env.Error) > 0 && string(bytes.TrimSpace(env.Error)) != "null"
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !env.OK || hasError {
		var raw json.RawMessage
		if hasError {
			raw = env.Error
		}
		return nil, &RejectedError{ProtocolError: responseError(resp.StatusCode, text), Raw: raw}
	}
	return env.Data, nil
}

/* ───────── 端点（PROTOCOL.md §3.16–3.21） ───────── */

// Delegate：§3.16 委派（协议 1.1）。body 是请求体的 JSON 原文，原样发出；成功时返回信封 data 的原文
// （delegation_id、state、child_task_id、child_status、routing）。
// 被拒绝（422 delegation_rejected 等）时返回 *RejectedError：拒绝的原因与逐项校验结果在它的 Raw 里。
func (c *Client) Delegate(ctx context.Context, token, taskID string, fencing int, body json.RawMessage) (json.RawMessage, error) {
	return treeCall(ctx, c, http.MethodPost, taskPath(taskID, "/delegate"), reqOpts{
		token: token, fencing: AsFencing(fencing), raw: body,
	})
}

// Ask：§3.17 向人提问（协议 1.1）。应答 state 为 open 时租约从这一刻起不再属于本工位，
// state 为 auto_rejected 时任务已经终结——两种情况下调用方都要停止这个任务的作业。
func (c *Client) Ask(ctx context.Context, token, taskID string, fencing int, body json.RawMessage) (json.RawMessage, error) {
	return treeCall(ctx, c, http.MethodPost, taskPath(taskID, "/ask"), reqOpts{
		token: token, fencing: AsFencing(fencing), raw: body,
	})
}

// Return：§3.19 交还工位（协议 1.1）。成功即租约结束；任务没有未结束的委派时控制面回 409 no_open_delegation
// （这种任务应当走 1.0 的 /result），那是一次普通的拒绝，租约仍在手里。
func (c *Client) Return(ctx context.Context, token, taskID string, fencing int, body json.RawMessage) (json.RawMessage, error) {
	return treeCall(ctx, c, http.MethodPost, taskPath(taskID, "/return"), reqOpts{
		token: token, fencing: AsFencing(fencing), raw: body,
	})
}

// RequestApproval：§3.18 申请审批（协议 1.1）。与 AskApproval（3.9）是两件事：这里的申请一旦需要人批准，
// 任务就转入 waiting_answer、工位被释放，批准后任务重新排队、被认领后续做。
func (c *Client) RequestApproval(ctx context.Context, token, taskID string, fencing int, body RequestApprovalBody) (*RequestApprovalReply, error) {
	path := taskPath(taskID, "/request-approval")
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, &TransportError{Msg: "请求体序列化失败：" + err.Error(), Err: err}
	}
	data, err := treeCall(ctx, c, http.MethodPost, path, reqOpts{token: token, fencing: AsFencing(fencing), raw: raw})
	if err != nil {
		return nil, err
	}
	var reply RequestApprovalReply
	if len(data) > 0 && string(bytes.TrimSpace(data)) != "null" {
		if err := json.Unmarshal(data, &reply); err != nil {
			return nil, &TransportError{Msg: fmt.Sprintf("信封 data 解析失败：POST %s：%s", path, cause(err)), Err: err}
		}
	}
	return &reply, nil
}

// RequestApprovalRaw：同 RequestApproval（§3.18，协议 1.1），但请求体与应答都是 JSON 原文，原样收发——
// 回环任务接口与 tasktool 经它把作业的请求原样转给控制面。调用方自己读应答里的 state：
// open 与 auto_rejected 表示任务已经交还控制面，not_required 表示不需要批准、作业继续；
// 别的取值或没有 state 时 Runner 也按已交还处理（宁可停，不可放行）。
// 被控制面拒绝（422 入参不合法、409 not_in_tree 等）时返回 *RejectedError，租约仍在工位手里。
func (c *Client) RequestApprovalRaw(ctx context.Context, token, taskID string, fencing int, body json.RawMessage) (json.RawMessage, error) {
	return treeCall(ctx, c, http.MethodPost, taskPath(taskID, "/request-approval"), reqOpts{
		token: token, fencing: AsFencing(fencing), raw: body,
	})
}

/* ───────── 续做 ───────── */

// ResumeArtifact 是取回的子任务产物（§3.21）：Data 是原始字节；Sha256 是应答头 X-Ohpcd-Sha256 的原文
// （控制面没给时为空串）；Bytes 是应答头 Content-Length（没给时为 -1）。
// 摘要与认领应答里的 artifact.sha256 是否相符由调用方判断。
type ResumeArtifact struct {
	Data   []byte
	Sha256 string
	Bytes  int64
}

// FetchResumeArtifact：§3.21 取子任务的产物（协议 1.1）。
//
// GET /v1/runners/tasks/{task_id}/resume-artifacts/{child_task_id} —— 工位令牌 + fencing 头，应答不走信封：
// 正文是产物的原始字节，带 X-Ohpcd-Sha256 与 Content-Length。超过 maxBytes 的产物不读进内存
// （按 TransportError 返回：请求没有完成）。
//
// 控制面拒绝 → *ProtocolError：404 artifact_not_found（子任务没有产物）、503 storage_error（控制面存储故障，
// 调用方按基础设施错误重试）、409 fencing_conflict、401。没拿到应答 → *TransportError。
func (c *Client) FetchResumeArtifact(ctx context.Context, token, taskID string, fencing int, childTaskID string, maxBytes int64) (*ResumeArtifact, error) {
	path := taskPath(taskID, "/resume-artifacts/"+url.PathEscape(childTaskID))
	ctx, cancel := context.WithTimeout(ctx, c.artifact)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1"+path, nil)
	if err != nil {
		return nil, &TransportError{Msg: "请求构造失败：" + err.Error(), Err: err}
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Ohpcd-Fencing-Token", strconv.Itoa(fencing))
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("控制面不可达：GET %s：%s", path, cause(err)), Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return nil, responseError(resp.StatusCode, text)
	}
	if resp.ContentLength > maxBytes {
		return nil, &TransportError{Msg: fmt.Sprintf("子任务的产物超过大小上限（%d 字节 > %d）", resp.ContentLength, maxBytes)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("控制面响应读取失败：GET %s：%s", path, cause(err)), Err: err}
	}
	if int64(len(data)) > maxBytes {
		return nil, &TransportError{Msg: fmt.Sprintf("子任务的产物超过大小上限（%d 字节）", len(data))}
	}
	if resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength {
		return nil, &TransportError{Msg: fmt.Sprintf("子任务的产物没有传完（应答 %d 字节，实收 %d 字节）", resp.ContentLength, len(data))}
	}
	return &ResumeArtifact{Data: data, Sha256: resp.Header.Get("X-Ohpcd-Sha256"), Bytes: resp.ContentLength}, nil
}

/* ───────── 1.0 接口的补充 ───────── */

// ResultStatus 是 /result 应答里工位用得上的部分：Status 取 verifying（进入验收），或——协议 1.1 起——
// waiting_children（任务还有未结束的委派，转去等子任务，属于正常情况）。
type ResultStatus struct {
	Status string `json:"status"`
}

// ResultWithStatus 同 Result，另外把应答解出来：协议 1.1 起 status 可能是 waiting_children，调用方要据此打日志。
// Result 保持原样（仍然丢弃应答）。
func (c *Client) ResultWithStatus(ctx context.Context, token, taskID string, fencing int, body ResultBody) (*ResultStatus, error) {
	return call[ResultStatus](ctx, c, http.MethodPost, taskPath(taskID, "/result"), reqOpts{
		token: token, fencing: AsFencing(fencing), body: body,
	})
}
