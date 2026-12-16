// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client 是控制面端点封装。不做自动重试——哪些调用可以重试、退避多久是 Runner 主循环的决定
// （协议总则：被拒的写操作绝不重试）。
//
// 只用标准库。连接复用（keep-alive）：工位的出站带宽很小，每个请求都新建一条加密连接的话，光握手就占掉
// 几 kbps（2026-12-10 实测：握手阶段工位要收约 5,700 字节、发约 1,600 字节）。控制面现在允许空闲连接保持
// 120 秒，所以这里复用连接，空闲连接 30 秒就由工位一侧先关（明显短于 120 秒，避免撞上控制面关连接的时刻），
// 连接池最多留 4 条。
//
// 复用旧连接时可能正好被对端关掉，分两种情况（由标准库处理，这里不做自己的重试）：
//   - 请求还没有写出去连接就断了：请求体是内存里的字节时，标准库自动换一条新连接重发，对端不会收到两次；
//   - 请求已经写出去、没有收到应答：POST 不是幂等请求，标准库不重发，这次请求按失败交回调用方
//     （TransportError），由主循环按现有的退避处理——下一次请求是一条全新的请求。
//
// 流式请求体（产物与作业日志的上传）本身读过了就不能再读，分不出「请求还没有写出去」这一种：
// 产物上传能重新打开文件，请求还没有写出去就断了的情况同样会换一条连接重发；作业日志给不出可重放的请求体，
// 两种情况都按失败交回调用方（它是尽力而为的上传）。
type Client struct {
	base     string
	hc       *http.Client
	timeout  time.Duration
	artifact time.Duration
}

// Options 是 New 的可选项：根证书与两个超时。零值可用，即用系统根证书与默认超时。
type Options struct {
	// CABundle：根证书 PEM。宿主没有可读的系统根证书时由宿主提供（鸿蒙沙箱里常见）。
	CABundle []byte
	// Timeout / ArtifactTimeout 为 0 时取默认值（15s / 120s）；后者管产物与作业日志这两样带大请求体的上传
	Timeout         time.Duration
	ArtifactTimeout time.Duration
}

// 连接复用的参数（见 Client 的说明）。
const (
	MaxIdleConns     = 4
	idleConnLifetime = 30 * time.Second
	dialTimeout      = 10 * time.Second
	handshakeTimeout = 10 * time.Second
	dialKeepAlive    = 30 * time.Second
)

// maxResponseBytes：信封响应不该很大；防住把一个 HTML 错误页整段读进内存。
const maxResponseBytes = 4 << 20

// New 按控制面根地址建一个客户端，不发起任何网络请求。地址不合法（原因由 URLProblem 给出）、
// 或者根证书包里没有可用的 PEM 证书时返回错误。
func New(baseURL string, opt Options) (*Client, error) {
	if problem := URLProblem(baseURL); problem != "" {
		return nil, fmt.Errorf("控制面地址不合法：%s", problem)
	}
	u, _ := url.Parse(strings.TrimSpace(baseURL))
	rt := &http.Transport{
		Proxy: nil, // 工位只直连控制面，不读环境里的代理设置（带令牌的请求不该经第三方转发）
		// 连接复用（见 Client 的说明）：池里最多留 4 条空闲连接，空闲 30 秒关闭，建连与握手各有超时
		MaxIdleConns:          MaxIdleConns,
		MaxIdleConnsPerHost:   MaxIdleConns,
		IdleConnTimeout:       idleConnLifetime,
		TLSHandshakeTimeout:   handshakeTimeout,
		ResponseHeaderTimeout: 0, // 长轮询的应答要等控制面最多 60 秒，这里不另设上限（由每次请求的超时管）
		DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: dialKeepAlive}).DialContext,
	}
	if len(opt.CABundle) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(opt.CABundle) {
			return nil, errors.New("根证书包里没有可用的 PEM 证书")
		}
		rt.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	c := &Client{
		base:     strings.TrimRight(u.String(), "/"),
		timeout:  15 * time.Second,
		artifact: 120 * time.Second,
		hc: &http.Client{
			Transport: rt,
			// 带令牌的请求不跟随跳转：令牌不该被送到第二个地址
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if opt.Timeout > 0 {
		c.timeout = opt.Timeout
	}
	if opt.ArtifactTimeout > 0 {
		c.artifact = opt.ArtifactTimeout
	}
	return c, nil
}

// BaseURL 返回规范化的控制面根地址。
func (c *Client) BaseURL() string { return c.base }

// HTTPClient 返回与控制面通话用的 HTTP 客户端：同一套根证书信任、不走代理、不跟随跳转。
// 执行器的 host 侧下载用它——宿主没有可读的系统根证书时（鸿蒙沙箱常见），只有这份信任能用。
func (c *Client) HTTPClient() *http.Client { return c.hc }

type reqOpts struct {
	token   string
	fencing *int // nil = 不带头；任务级写操作必须带
	body    any  // JSON 请求体
	raw     []byte
	// stream / size：流式请求体（与 raw 二选一）——大文件直接从盘上读着发，不在内存里整份拼出来；size 是它的字节数
	stream io.Reader
	size   int64
	// reopen（流式请求体用，可为空）：再给出一份从头读的流（例如重新打开同一个文件）。请求还没有写出去连接就断了的话，
	// 标准库要先重新拿到一份请求体才肯换一条连接重发；给不出就不重发
	reopen  func() (io.Reader, error)
	headers map[string]string
	timeout time.Duration
}

// AsFencing 返回指针；fencing < 0 表示不带头。
func AsFencing(f int) *int {
	if f < 0 {
		return nil
	}
	return &f
}

func cause(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "超时"
	}
	if errors.Is(err, context.Canceled) {
		return "已取消"
	}
	return err.Error()
}

// buildRequest 把一次调用拼成 HTTP 请求：请求体（JSON、内存里的字节或流）、Content-Length、鉴权与 fencing 头。
//
// 内存里的字节（JSON 请求体、raw）由标准库自动带上 GetBody，可以重放。流式请求体读过了就不能再读：
// 调用方给得出「从头再读一份」的办法（reopen，例如重新打开同一个文件）时这里补上 GetBody，给不出就不重放。
func buildRequest(c *Client, ctx context.Context, method, path string, o reqOpts) (*http.Request, error) {
	var reader io.Reader
	hdr := map[string]string{"Accept": "application/json"}
	length := int64(-1)
	switch {
	case o.stream != nil:
		reader, length = o.stream, o.size
		hdr["Content-Type"] = "application/octet-stream"
	case o.raw != nil:
		reader = bytes.NewReader(o.raw)
		hdr["Content-Type"] = "application/octet-stream"
	case o.body != nil:
		b, err := json.Marshal(o.body)
		if err != nil {
			return nil, &TransportError{Msg: "请求体序列化失败：" + err.Error(), Err: err}
		}
		reader = bytes.NewReader(b)
		hdr["Content-Type"] = "application/json"
	}
	if o.token != "" {
		hdr["Authorization"] = "Bearer " + o.token
	}
	if o.fencing != nil {
		hdr["X-Ohpcd-Fencing-Token"] = strconv.Itoa(*o.fencing)
	}
	for k, v := range o.headers {
		hdr[k] = v
	}

	req, err := http.NewRequestWithContext(ctx, method, c.base+"/v1"+path, reader)
	if err != nil {
		return nil, err
	}
	if length >= 0 {
		// 流式请求体的长度调用方知道：带上 Content-Length，别用分块传输（控制面要在读请求体之前就能按长度拦）
		req.ContentLength = length
	}
	if o.reopen != nil {
		// 标准库只在「请求还没有写出去连接就断了」时用 GetBody 重新取请求体、换一条连接重发；
		// 请求已经写出去而没有收到应答时不重发（见 Client 的说明）
		req.GetBody = func() (io.ReadCloser, error) {
			r, err := o.reopen()
			if err != nil {
				return nil, err
			}
			return io.NopCloser(r), nil
		}
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req, nil
}

func call[T any](ctx context.Context, c *Client, method, path string, o reqOpts) (*T, error) {
	timeout := c.timeout
	if o.timeout > 0 {
		timeout = o.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := buildRequest(c, ctx, method, path, o)
	if err != nil {
		var te *TransportError
		if errors.As(err, &te) {
			return nil, te
		}
		return nil, &TransportError{Msg: "请求构造失败：" + err.Error(), Err: err}
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// 连接是复用的：请求还没写出去就断了的，标准库已经换连接重发过一次；走到这里说明重发后又失败，
		// 或者请求已经写出去却没有收到应答（POST 不重发）。两种情况都按这次请求失败交回调用方。
		return nil, &TransportError{Msg: fmt.Sprintf("控制面不可达：%s %s：%s", method, path, cause(err)), Err: err}
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("控制面响应读取失败：%s %s：%s", method, path, cause(err)), Err: err}
	}

	var env Envelope
	if err := json.Unmarshal(text, &env); err != nil {
		// 重定向（我们不跟随）与裸 500 错误页都落在这里：宁可当不可达，也不把 HTML 当成功
		return nil, &TransportError{Msg: fmt.Sprintf("控制面响应不是信封：%s %s → HTTP %d", method, path, resp.StatusCode), Err: err}
	}
	var shape map[string]json.RawMessage
	_ = json.Unmarshal(text, &shape)
	_, hasOK := shape["ok"]
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && !hasOK {
		// 2xx 但根本不是信封（门户页 / 代理 / 配错的反向代理回的 JSON）：当不可达——
		// 别把「失败」往一个不是控制面的东西上报
		return nil, &TransportError{Msg: fmt.Sprintf("控制面响应不是信封：%s %s → HTTP %d", method, path, resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !env.OK || env.Error != nil {
		return nil, responseError(resp.StatusCode, text)
	}
	var out T
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &out); err != nil {
			return nil, &TransportError{Msg: fmt.Sprintf("信封 data 解析失败：%s %s：%s", method, path, cause(err)), Err: err}
		}
	}
	return &out, nil
}

// responseError 把控制面的出错应答变成 ProtocolError：信封里的 error.code / error.message 优先；
// 没有信封时（控制面出错可能回裸 JSON，FastAPI 的 {"detail": ...}）把 detail 提出来，别只给一个状态码。
func responseError(status int, text []byte) *ProtocolError {
	var env Envelope
	if err := json.Unmarshal(text, &env); err == nil && env.Error != nil {
		return &ProtocolError{Status: status, Code: env.Error.Code, Message: env.Error.Message}
	}
	code, msg := fmt.Sprintf("HTTP_%d", status), ""
	var d struct {
		Detail any `json:"detail"`
	}
	if json.Unmarshal(text, &d) == nil && d.Detail != nil {
		b, _ := json.Marshal(d.Detail)
		msg = string(b)
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return &ProtocolError{Status: status, Code: code, Message: msg}
}

/* ───────── 错误判别 ───────── */

func asProtocol(err error) *ProtocolError {
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}

// IsFencingConflict：err 是 409 fencing_conflict。
func IsFencingConflict(err error) bool {
	pe := asProtocol(err)
	return pe != nil && pe.IsFencingConflict()
}

// IsUnauthorized：err 是 401。
func IsUnauthorized(err error) bool {
	pe := asProtocol(err)
	return pe != nil && pe.IsUnauthorized()
}

// IsAtCapacity：err 是 429。
func IsAtCapacity(err error) bool {
	pe := asProtocol(err)
	return pe != nil && pe.IsAtCapacity()
}

// IsTransport：err 是「请求根本没完成」。
func IsTransport(err error) bool {
	var te *TransportError
	return errors.As(err, &te)
}

// ErrMessage 把任意错误变成一行文字。
func ErrMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Sha256Hex 是产物摘要的十六进制表示。
func Sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func taskPath(taskID, suffix string) string {
	return "/runners/tasks/" + url.PathEscape(taskID) + suffix
}

/* ───────── 端点（PROTOCOL.md §3） ───────── */

// Register：§3.1 注册 / 重新注册（鉴权：一次性票据）。worker_token 只在响应里出现一次。
func (c *Client) Register(ctx context.Context, body RegisterBody) (*RegisteredWorker, error) {
	return call[RegisteredWorker](ctx, c, http.MethodPost, "/runners/register", reqOpts{body: body})
}

// Renew：§3.12 续期——持一枚尚未过期、未吊销的工位令牌换一把新的，不需要票据。
// 响应形状与 Register 相同（少 heartbeat_interval_sec）。401 = 令牌已过期 / 已吊销 / 续期链已达上限，只能重新注册。
func (c *Client) Renew(ctx context.Context, token string) (*RegisteredWorker, error) {
	return call[RegisteredWorker](ctx, c, http.MethodPost, "/runners/renew", reqOpts{token: token})
}

// Claim：§3.2 认领。wait > 0 时请求体带 wait_ms（长轮询）：没有任务时请控制面最多等这么久再回空应答，
// 应答里的 claim_wait_ms 说明控制面确实等了（不带 = 控制面不支持，立刻回了空）。旧控制面会忽略这个字段。
// 请求超时相应放宽到「普通超时 + wait」。
func (c *Client) Claim(ctx context.Context, token, isolation string, capabilities []string, slots int, wait time.Duration) (*ClaimResponse, error) {
	body := map[string]any{
		"available_slots": slots,
		"isolation_level": isolation,
		"capabilities":    capabilities,
	}
	var timeout time.Duration
	if wait > 0 {
		body["wait_ms"] = wait.Milliseconds()
		timeout = wait
	}
	return call[ClaimResponse](ctx, c, http.MethodPost, "/runners/claim", reqOpts{token: token, body: body, timeout: c.timeout + timeout})
}

// Heartbeat：§3.4 心跳（空闲工位 task_id 为空也要发）。
func (c *Client) Heartbeat(ctx context.Context, token string, body HeartbeatBody) (*HeartbeatResponse, error) {
	return call[HeartbeatResponse](ctx, c, http.MethodPost, "/runners/heartbeat", reqOpts{token: token, body: body})
}

// Start：§3.3 开始执行（claimed → running）。
func (c *Client) Start(ctx context.Context, token, taskID string, fencing int) error {
	_, err := call[map[string]any](ctx, c, http.MethodPost, taskPath(taskID, "/start"), reqOpts{token: token, fencing: AsFencing(fencing)})
	return err
}

// Report：§3.5 进度 / 检查点。
func (c *Client) Report(ctx context.Context, token, taskID string, fencing int, progress map[string]any) error {
	_, err := call[map[string]any](ctx, c, http.MethodPost, taskPath(taskID, "/report"), reqOpts{
		token: token, fencing: AsFencing(fencing),
		body: map[string]any{"progress": progress, "checkpoint_ref": nil},
	})
	return err
}

// UploadArtifact：§3.6 产物（原始字节体 + X-Ohpcd-Sha256）。
//
// body 是产物文件从头读的流，size 与 sha256 是它的字节数与十六进制摘要——摘要要在请求头里先于正文发出，
// 所以调用方先把文件读一遍算出来。产物可能有几十 MiB，这里不整份读进内存，边读文件边发送（同作业日志的上传）。
// reopen 再给出一份从头读的流（重新打开同一个文件）：复用的连接在请求还没有写出去时断了，标准库要靠它换一条
// 连接重发；给 nil 就不重发。请求已经写出去而没有收到应答时标准库一律不重发，按失败交回调用方。
func (c *Client) UploadArtifact(ctx context.Context, token, taskID string, fencing int, body io.Reader, size int64, sha256 string, reopen func() (io.Reader, error)) (*ArtifactResponse, error) {
	return call[ArtifactResponse](ctx, c, http.MethodPut, taskPath(taskID, "/artifact"), reqOpts{
		token:   token,
		fencing: AsFencing(fencing),
		stream:  body,
		size:    size,
		reopen:  reopen,
		headers: map[string]string{"X-Ohpcd-Sha256": sha256},
		timeout: c.artifact,
	})
}

// UploadJobLog：§3.14 作业日志——鉴权与 fencing 头同产物上传，请求体是日志文件的原始字节
// （Content-Type: application/x-ndjson，X-Ohpcd-Sha256 是它的十六进制摘要），响应 {bytes, sha256}。
//
// body 是日志本身，直接流着发：日志有十几 MiB，调用方给一个从头读的流、它的字节数与摘要，这里不整份读进内存。
// 这是尽力而为的上传：被拒（413 log_too_large / 422 / 503 storage_error）原样作为 ProtocolError 返回，
// 调用方自己决定不拿它当基础设施错误。
func (c *Client) UploadJobLog(ctx context.Context, token, taskID string, fencing int, body io.Reader, size int64, sha256 string) (*JobLogResponse, error) {
	return call[JobLogResponse](ctx, c, http.MethodPut, taskPath(taskID, "/logs"), reqOpts{
		token:   token,
		fencing: AsFencing(fencing),
		stream:  body,
		size:    size,
		headers: map[string]string{"Content-Type": "application/x-ndjson", "X-Ohpcd-Sha256": sha256},
		timeout: c.artifact,
	})
}

// Result：§3.7 结果——任务进入 verifying，是否 completed 由独立验收器决定。
func (c *Client) Result(ctx context.Context, token, taskID string, fencing int, body ResultBody) error {
	_, err := call[map[string]any](ctx, c, http.MethodPost, taskPath(taskID, "/result"), reqOpts{token: token, fencing: AsFencing(fencing), body: body})
	return err
}

// Fail：§3.8 失败（is_infra_error=true 不计入 attempts，ADR-001）。
func (c *Client) Fail(ctx context.Context, token, taskID string, fencing int, body FailBody) error {
	_, err := call[map[string]any](ctx, c, http.MethodPost, taskPath(taskID, "/fail"), reqOpts{token: token, fencing: AsFencing(fencing), body: body})
	return err
}

// AskApproval：§3.9 申请人工审批。
func (c *Client) AskApproval(ctx context.Context, token, taskID string, fencing int, body AskApprovalBody) (*ApprovalRequest, error) {
	return call[ApprovalRequest](ctx, c, http.MethodPost, taskPath(taskID, "/ask-approval"), reqOpts{token: token, fencing: AsFencing(fencing), body: body})
}

// ResolveSecret：§3.10 换明文——鉴权是 scoped token，不是工位令牌；每次换取都入审计。
func (c *Client) ResolveSecret(ctx context.Context, scopedToken string) (*ResolvedSecret, error) {
	return call[ResolvedSecret](ctx, c, http.MethodPost, "/credentials/resolve", reqOpts{token: scopedToken, body: map[string]any{}})
}

// LLMKey：§3.11 取模型 key（只在任务确实要用模型时才调）。
func (c *Client) LLMKey(ctx context.Context, token, taskID string, fencing int) (*LLMKey, error) {
	return call[LLMKey](ctx, c, http.MethodPost, taskPath(taskID, "/llm-key"), reqOpts{token: token, fencing: AsFencing(fencing)})
}

// SourceTicket：§3.23 换取限时下载地址（协议次版本 1.2）。只在认领应答带 source.mode = direct、而里面没有给地址时才调
// （私有仓库的归档地址只有几分钟有效，所以到取源码那一步才换）。鉴权与 fencing 头同其它任务级接口，无请求体。
//
// 应答里的 url 带着只对本任务、本仓库有效的限时凭据，属于机密：调用方只把它留在内存里，不写任务目录、日志、产物。
// 拒绝 → *ProtocolError：409 fencing_conflict（任务不是由这台工位本代在运行）、409 source_mode_conflict
// （这个任务没有走直连）、502 upstream_error（控制面没能从平台换来地址）、401。没拿到应答 → *TransportError。
func (c *Client) SourceTicket(ctx context.Context, token, taskID string, fencing int) (*SourceTicket, error) {
	return call[SourceTicket](ctx, c, http.MethodPost, taskPath(taskID, "/source-ticket"), reqOpts{token: token, fencing: AsFencing(fencing)})
}

// OpenSourceArchive：§3.15 取任务的源码包（ci.actions 的内置 actions/checkout 用）。
//
// GET /v1/runners/tasks/{task_id}/source/archive?ref=&sha= —— 鉴权与 fencing 头同其它任务级接口，
// 控制面校验这个任务确实由该工位持有。应答不走信封：正文是流式的 tar.gz（Content-Type: application/gzip），
// 仓库根目录的内容在压缩包顶层、不带 .git。调用方负责关闭返回的流；长度 -1 = 控制面没给 Content-Length。
//
// 控制面拒绝（信封或裸 JSON 的出错应答）→ *ProtocolError；没拿到应答、应答不是 gzip（例如把登录页当 200 回了）
// → *TransportError。这里不设客户端超时：下载多久由调用方的 ctx 决定（执行器另有时长上限）。
func (c *Client) OpenSourceArchive(ctx context.Context, token, taskID string, fencing int, ref, sha string) (io.ReadCloser, int64, error) {
	path := taskPath(taskID, "/source/archive")
	q := url.Values{}
	if ref != "" {
		q.Set("ref", ref)
	}
	if sha != "" {
		q.Set("sha", sha)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1"+path, nil)
	if err != nil {
		return nil, -1, &TransportError{Msg: "请求构造失败：" + err.Error(), Err: err}
	}
	req.Header.Set("Accept", "application/gzip")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Ohpcd-Fencing-Token", strconv.Itoa(fencing))
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, -1, &TransportError{Msg: fmt.Sprintf("控制面不可达：GET %s：%s", taskPath(taskID, "/source/archive"), cause(err)), Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return nil, -1, responseError(resp.StatusCode, text)
	}
	// 少数网关把 .tgz 标成 application/octet-stream：也收，解包那一侧还会验 gzip 的魔数与校验
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	switch ct {
	case "application/gzip", "application/x-gzip", "application/octet-stream":
	default:
		resp.Body.Close()
		return nil, -1, &TransportError{Msg: fmt.Sprintf("控制面的源码包不是 gzip（Content-Type: %q）", resp.Header.Get("Content-Type"))}
	}
	return resp.Body, resp.ContentLength, nil
}
