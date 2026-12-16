// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 回环任务接口：外部执行器（宿主应用挂进来的处理程序）经它上报进度 / 换明文 / 申请审批 / 取模型 key。
//
//	只听 127.0.0.1；每个任务一个一次性令牌（随机 32 字节），任务结束即关；
//	POST {url}/report|/secret|/approval|/llm-key，GET {url}/ctx；头 Authorization: Bearer <token>；
//	响应信封 {ok, data} / {ok:false, error:{code, message}}。
//
// `ohpcd-runner tasktool …` 子命令只是这个接口的命令行外壳。
//
// 协议 1.1 起另有两样：
//
//	POST {url}/delegate|/ask|/request-approval|/return   任务树请求：请求体原样转给控制面，应答原样带回（见 run.handleTree）
//	受限令牌（allowRestricted）          给 ci.job 的步骤用：只认 ctx、report 与 task_api 里列出的任务树请求
//
// 完整令牌的权限不变。被控制面拒绝的任务树请求按原样的状态码与 error 对象回应答，并带 X-Ohpcd-Relayed 头。
type taskAPI struct {
	URL   string
	Token string

	ln  net.Listener
	srv *http.Server
	mu  sync.Mutex
	hnd func(kind string, body []byte) (any, error)
	// restricted / allow（mu 保护）：受限令牌与它能调用的种类。没有发过受限令牌时 restricted 为空串。
	restricted string
	allow      map[string]bool
}

// apiMaxBody 是回环请求体的大小上限。任务树请求另算：委派的 requirement.payload 序列化后可以有 256 KiB，
// 加上文字说明会超过 256 KiB。
const (
	apiMaxBody     = 256 << 10
	apiMaxTreeBody = 1 << 20
)

func startTaskAPI() (*taskAPI, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		ln.Close()
		return nil, err
	}
	a := &taskAPI{URL: "http://" + ln.Addr().String(), Token: hex.EncodeToString(raw), ln: ln}
	a.srv = &http.Server{
		Handler:           a,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	go func() { _ = a.srv.Serve(ln) }()
	return a, nil
}

// allowRestricted 给这个任务发一枚受限令牌（协议 1.1）：只认 ctx、report 与 kinds 里列出的任务树请求种类。
// kinds 来自认领应答的 task.protocol.task_api；只放行认得下的种类，secret / approval / llm-key 永远不在表里。
// 随机数取不到时不发：作业拿不到回环接口（TaskAPIToken 为空），任务照常执行。
func (a *taskAPI) allowRestricted(kinds []string) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.restricted = hex.EncodeToString(raw)
	a.allow = map[string]bool{"ctx": true, "report": true}
	for _, k := range kinds {
		if protocol.IsTreeAPIKind(k) {
			a.allow[k] = true
		}
	}
}

// restrictedToken 返回这个任务的受限令牌；第二个返回值说明它是不是能调用 kind。
// 没有发过受限令牌时返回空串与 false。
func (a *taskAPI) restrictedToken(kind string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.restricted, a.restricted != "" && a.allow[kind]
}

func (a *taskAPI) setHandler(h func(kind string, body []byte) (any, error)) {
	a.mu.Lock()
	a.hnd = h
	a.mu.Unlock()
}

// Close 关掉监听；此后外部执行器的任何请求都连不上（任务已结束，通道作废）。
func (a *taskAPI) Close() { _ = a.srv.Close() }

func writeEnvelope(w http.ResponseWriter, status int, data any, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status >= 400 {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]any{"code": code, "message": msg}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
}

func (a *taskAPI) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	kind := strings.TrimPrefix(req.URL.Path, "/")
	if kind == "ctx" {
		if req.Method != http.MethodGet {
			writeEnvelope(w, http.StatusMethodNotAllowed, nil, "method_not_allowed", "/ctx 只接受 GET")
			return
		}
	} else if req.Method != http.MethodPost {
		writeEnvelope(w, http.StatusMethodNotAllowed, nil, "method_not_allowed", "只接受 POST（GET /ctx 除外）")
		return
	}
	got := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	a.mu.Lock()
	full := subtle.ConstantTimeCompare([]byte(got), []byte(a.Token)) == 1
	restricted := a.restricted != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.restricted)) == 1
	allowed := a.allow[kind]
	h := a.hnd
	a.mu.Unlock()
	if !full && !restricted {
		writeEnvelope(w, http.StatusUnauthorized, nil, "unauthorized", "任务令牌无效")
		return
	}
	if restricted && !allowed {
		// 受限令牌（协议 1.1，给 ci.job 的步骤用）：只认 ctx、report 与 task_api 里列出的任务树请求。
		// secret / approval / llm-key 不在表里，一律拒绝——作业里的脚本换不到明文
		writeEnvelope(w, http.StatusForbidden, nil, "forbidden", "这枚令牌不能调用 "+logx.Clip(kind, 32))
		return
	}
	if h == nil {
		writeEnvelope(w, http.StatusServiceUnavailable, nil, "not_ready", "任务接口尚未就绪")
		return
	}
	var body []byte
	if req.Method == http.MethodPost {
		limit := int64(apiMaxBody)
		if protocol.IsTreeAPIKind(kind) {
			limit = apiMaxTreeBody
		}
		b, err := io.ReadAll(http.MaxBytesReader(w, req.Body, limit))
		if err != nil {
			writeEnvelope(w, http.StatusRequestEntityTooLarge, nil, "body_too_large", "请求体超过上限或读取失败")
			return
		}
		body = b
	}
	data, err := h(kind, body)
	if err != nil {
		var relay *relayedError
		if errors.As(err, &relay) {
			// 控制面拒绝了这次任务树请求（协议 1.1）：状态码与 error 对象都是控制面的，原样带回，不改写。
			// 另带一个头，让命令行外壳分得清「控制面拒绝了这次请求」与「回环接口自己出错」
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Ohpcd-Relayed", "control-plane")
			w.WriteHeader(relay.status)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "data": nil, "error": relay.raw})
			return
		}
		status, code := http.StatusServiceUnavailable, "internal_error"
		if f, ok := executor.AsFailure(err); ok {
			status, code = http.StatusBadRequest, "task_failed"
			if f.IsInfra {
				status, code = http.StatusServiceUnavailable, "infra_error"
			}
		}
		switch {
		case errors.Is(err, errLeaseLost):
			status, code = http.StatusConflict, "lease_lost"
		case errors.Is(err, errHandedBack):
			// 任务已经交还控制面（协议 1.1）：不是租约丢失，也不再回写
			status, code = http.StatusConflict, "handed_back"
		case errors.Is(err, errUnauthorized):
			status, code = http.StatusUnauthorized, "unauthorized"
		}
		writeEnvelope(w, status, nil, code, logx.Clip(err.Error(), 500))
		return
	}
	writeEnvelope(w, http.StatusOK, data, "", "")
}

// handleAPI 是回环任务接口的后端。
func (r *run) handleAPI(kind string, body []byte) (any, error) {
	switch kind {
	case "ctx":
		labels := make([]map[string]string, 0, len(r.claim.Grants))
		for _, g := range r.claim.Grants {
			labels = append(labels, map[string]string{"label": g.Label})
		}
		// 协议版本是本二进制现在讲的版本（协议 1.3）：外部执行器据此判断有哪些接口可用
		return map[string]any{"task": r.task, "lease": r.lease, "grants": labels, "protocol": protocol.Version13}, nil

	case protocol.TreeAPIDelegate, protocol.TreeAPIAsk, protocol.TreeAPIRequestApproval, protocol.TreeAPIReturn:
		// 任务树请求（协议 1.1）：请求体与应答原样透传控制面；向人提问 / 交还工位成功后任务即已交还，
		// 申请审批则看应答的 state（open、auto_rejected 已交还，not_required 作业继续）——判定在 handleTree 里
		return r.handleTree(kind, body)

	case "report":
		var in struct {
			Progress map[string]any `json:"progress"`
		}
		if err := json.Unmarshal(body, &in); err != nil || in.Progress == nil {
			return nil, executor.Fail(`report 的请求体应为 {"progress": {...}}`)
		}
		if err := r.report(in.Progress); err != nil {
			return nil, err
		}
		return map[string]any{"accepted": true}, nil

	case "secret":
		var in struct {
			Label string `json:"label"`
		}
		if err := json.Unmarshal(body, &in); err != nil || in.Label == "" {
			return nil, executor.Fail(`secret 的请求体应为 {"label": "..."}`)
		}
		v, err := r.secret(in.Label)
		if err != nil {
			return nil, err
		}
		return map[string]any{"label": in.Label, "value": v}, nil

	case "approval":
		var in protocol.AskApprovalBody
		if err := json.Unmarshal(body, &in); err != nil || in.Action == "" {
			return nil, executor.Fail(`approval 的请求体应为 {"action": "...", "target": "...", "reason": "..."}`)
		}
		if err := r.askApproval(in); err != nil {
			return nil, err
		}
		return map[string]any{"approved": true}, nil

	case "llm-key":
		k, err := r.llmKey()
		if err != nil {
			return nil, err
		}
		return map[string]any{"key": k.Key, "key_id": k.KeyID}, nil
	}
	return nil, executor.Fail("未知的任务接口：" + logx.Clip(kind, 64))
}
