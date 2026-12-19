// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

// Package fakecontrol 是测试用的假控制面：按 PROTOCOL.md 的信封回包、记录每次调用、可按需制造 401 / 409 / 5xx。
// 它只模拟 Runner 看得见的那一面，不做真实的派发 / 验收语义。
package fakecontrol

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// Call 是模拟控制面记下的一次请求：操作名、路径、栅栏令牌、鉴权头与请求体，测试据此断言 Runner 发了什么。
type Call struct {
	Op       string
	Path     string
	Fencing  int
	Auth     string // Authorization 头原文
	Body     []byte // 原始请求体（产物、作业日志是字节本身）
	Progress map[string]any
	Sha256   string // 产物 / 作业日志头 X-Ohpcd-Sha256
	// ContentType / ContentLength：请求头原样（流式上传的用例看这两个）
	ContentType   string
	ContentLength int64
}

// TaskState 是假控制面记下的一个任务的状态。
type TaskState struct {
	Task        *protocol.ClaimedTask
	Fencing     int
	Started     bool
	Reports     []map[string]any
	Artifact    []byte
	ArtifactSHA string
	// Logs / LogsSHA：作业日志（PROTOCOL §3.14）收到的字节与头里的摘要
	Logs      []byte
	LogsSHA   string
	Result    *protocol.ResultBody
	Failed    *protocol.FailBody
	Approval  *protocol.AskApprovalBody
	LLMKeyHit int
	// 协议 1.1（任务树）：收到的请求体，以及这次租约是否已经交还——交还之后任务级接口与带这个任务的心跳
	// 一律 409 fencing_conflict（同真实控制面：租约不再属于这个工位）
	Delegations   [][]byte
	Asks          [][]byte
	Returns       [][]byte
	Approvals11   []protocol.RequestApprovalBody
	LeaseReleased bool
	// 直连取源码（PROTOCOL §3.23）：换取限时下载地址、经控制面转发取源码包各被调用了几次
	SourceTickets    int
	SourceArchiveHit int
}

// ArtifactReply 是假控制面里存着的一个子任务产物（协议 1.1 的 resume-artifacts）。
type ArtifactReply struct {
	Data   []byte
	Sha256 string // 应答头 X-Ohpcd-Sha256 的取值；空 = 按 Data 现算（给错值可以模拟摘要不符）
	Status int    // 0 = 200；否则回这个状态（404 artifact_not_found / 503 storage_error）
}

// Server 是内存里的模拟控制面：按协议端点的最小行为应答，记下每一次请求；测试可以往队列里放任务、设定故障。
type Server struct {
	URL string
	srv *httptest.Server
	// closing 在 Close 时关上：被门拦住的请求看到它就不再等
	closing   chan struct{}
	closeOnce sync.Once

	mu        sync.Mutex
	ticket    string
	token     string
	heartbeat float64
	queue     []*protocol.ClaimedTask
	calls     []Call
	tasks     map[string]*TaskState
	tokens    map[string]bool   // 签发过的工位令牌
	owner     map[string]string // 工位令牌 → 工位号（续期换发的令牌继承它）
	secrets   map[string]string
	grants    map[string]string // grant token → label
	seq       int
	regSeq    int
	registers []protocol.RegisterBody

	// TokenTTL：签发的工位令牌有效期（0 = 到 2099 年，永远不会进续期窗口）
	TokenTTL time.Duration
	// RenewBeforeSec：注册 / 续期响应里的 renew_before_sec（0 = 不带）
	RenewBeforeSec int
	// RenewKillsOld：续期后旧令牌立即失效。真实控制面留 10 分钟宽限；测试用它证明 Runner 换用了新令牌。
	RenewKillsOld bool

	// Always：这些操作一律回指定状态（故障注入；键 = 操作名）
	Always map[string]int
	// Once：这些操作下一次回指定状态，命中即删
	Once map[string]int
	// TaskStatus：心跳响应里的 task_status（空 = 不带）
	TaskStatus string
	// Approve：ask-approval 直接回 approved（缺省 pending）；AutoReject：回 auto_rejected（疑似注入）
	Approve    bool
	AutoReject bool
	// LLMDeny：llm-key 回 403
	LLMDeny bool
	// ClaimDelay 认领接口的人为延迟
	ClaimDelay <-chan struct{}
	// LongPoll：支持认领长轮询（PROTOCOL §3.2 的 wait_ms）——没有任务时把请求挂到有任务入队或等满为止，
	// 回空应答时带 claim_wait_ms。缺省关闭：立刻回空、不带这个字段（不支持长轮询的控制面就是这样）
	LongPoll bool
	wake     chan struct{} // Enqueue 时叫醒在等的长轮询

	// 协议 1.1（任务树）。缺省：委派成功、向人提问后进入 waiting_answer、交还工位成功、申请审批不需要批准。
	// 测试线程要改这些开关请走 Configure（处理协程在锁内读它们）。
	//
	// DelegationReject：delegate 回 422 delegation_rejected（error 里带 delegation_id 与 rule_check）。
	// AskState：ask 应答里的 state，空 = open；auto_rejected = 疑似提示词注入；别的非空取值原样放进应答（模拟不认识的取值）。
	// ReturnReject：return 回 409 no_open_delegation（任务没有未结束的委派；租约仍在工位手里）。
	// Approval11State：request-approval 应答里的 state，空 / not_required / open / auto_rejected；别的非空取值原样放进应答
	// （模拟不认识的取值）。Approval11Reject：非 0 时 request-approval 回这个状态，租约仍在工位手里——
	// 422 = 入参不合法（code invalid_argument），409 = not_in_tree（任务不在任务树里）。
	// TreeNoState：ask / request-approval 的成功应答里不带 state 字段（模拟缺了这一项的应答）。
	// Approval11Raw：非空时 request-approval 的 200 应答的 data 原样用它（模拟 data 不是 JSON 对象、是 null 之类的应答）。
	// ResultStatus：/result 应答里的 status，空 = verifying；waiting_children = 转去等子任务。
	DelegationReject bool
	AskState         string
	ReturnReject     bool
	Approval11State  string
	Approval11Reject int
	TreeNoState      bool
	Approval11Raw    json.RawMessage
	ResultStatus     string
	// TreeGate：非 nil 时任务树请求（delegate / ask / return / request-approval）先在这里等着——
	// 测试可以趁它在途中让别的请求（心跳、进度）先被处理
	TreeGate chan struct{}
	// UpsertByHostname：注册按主机名认工位，同一主机名重复注册还是原来的工位编号（同真实控制面）。缺省关：
	// 每次注册算一个新工位
	UpsertByHostname bool
	artifacts        map[string]map[string]*ArtifactReply // 任务编号 → 子任务编号 → 产物
	workerByHost     map[string]string

	// 直连取源码（PROTOCOL §3.23）。处理协程在锁内读它们，测试线程要改请走 Configure。
	// SourceTicketReply 非 nil 时 source-ticket 回它；nil 时回 502 upstream_error（托管平台暂时取不到下载地址）。
	// SourceArchive 非 nil 时 /source/archive 回这些字节（application/gzip）；nil 时回 404 source_unavailable。
	// 故障注入（Always / Once）对这两个操作同样有效，键分别是 source-ticket 与 archive；
	// 注入的状态码配 FailCode 里给的错误码（操作名 → code；没有这一项时按状态码取一个）。
	SourceTicketReply *protocol.SourceTicket
	SourceArchive     []byte
	FailCode          map[string]string

	// 协议 1.3（按任务的短期凭据）。
	// IssueCredential：认领应答带一张任务级凭据。
	// RequireTaskCredential：任务级请求（/v1/runners/tasks/…）必须带任务级凭据，带工位令牌的回 401 worker_token_not_allowed。
	// HeartbeatCredential：非 nil 时带任务编号的心跳应答里带这张新凭据（换新）。
	// 任务级凭据只能用于任务级请求：用在心跳、认领、续期上一律 401。以上几项测试线程请经 Configure 改。
	IssueCredential       bool
	RequireTaskCredential bool
	HeartbeatCredential   *protocol.TaskCredential
	taskCreds             map[string]bool
	// credOrder：下发过的任务级凭据的令牌，按先后次序（认领应答里的在前，心跳换新的在后）。
	credOrder []string
	// HeartbeatGate：非 nil 时心跳请求先在这里等着（测试让一次心跳停在途中）；HeartbeatWaiting 是正在等的心跳数。
	HeartbeatGate   chan struct{}
	heartbeatQueued atomic.Int32
	// claimWaiting：此刻挂在长轮询上等任务的认领请求数（ClaimsWaiting 读它）
	claimWaiting atomic.Int32
	// FailReleasesLease：/fail 之后租约即结束（之后的心跳回 409）。FailGate：非 nil 时 /fail 在记下调用之后、
	// 写应答之前在这里等一等。
	FailReleasesLease bool
	FailGate          chan struct{}
	// ResendKeepsFencing：同一个任务号再次发来、而它的租约还没有结束时，沿用原来的栅栏令牌——控制面把在跑的任务又发了一遍，租约仍然有效。缺省换一个新的令牌，原来那次执行的心跳从此回 409。
	ResendKeepsFencing bool
}

// New 起一个模拟控制面，测试结束时自动关闭。
func New(t testing.TB) *Server {
	ticket, tok := "ticket-"+randHex(8), "wtok-"+randHex(12)
	s := &Server{
		ticket: ticket, token: tok, heartbeat: 1,
		tasks: map[string]*TaskState{}, tokens: map[string]bool{tok: true}, owner: map[string]string{tok: "wk-0"},
		secrets: map[string]string{"npm-token": "npm_secret_value_xyz", "gh": "ghp_secret_value_xyz"},
		grants:  map[string]string{}, Always: map[string]int{}, Once: map[string]int{},
		wake: make(chan struct{}, 1), artifacts: map[string]map[string]*ArtifactReply{}, workerByHost: map[string]string{},
		taskCreds: map[string]bool{},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	s.URL = s.srv.URL
	s.closing = make(chan struct{})
	t.Cleanup(s.Close)
	return s
}

// Close 关闭假控制面。先放开被门（TreeGate / HeartbeatGate / FailGate）拦住的请求，再关服务器：
// httptest.Server.Close 要等所有请求结束，被门拦住的请求如果一直等着，测试的清理就永远卡住。
func (s *Server) Close() {
	s.closeOnce.Do(func() { close(s.closing) })
	s.srv.Close()
}

// waitGate 等测试放行；假控制面要关闭时不再等，返回 false。
func (s *Server) waitGate(gate chan struct{}) bool {
	select {
	case <-gate:
		return true
	case <-s.closing:
		return false
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) Ticket() string { return s.ticket }

// Configure 在锁内改假控制面的开关（测试线程用；处理协程在锁内读这些字段）。
func (s *Server) Configure(fn func(s *Server)) {
	s.mu.Lock()
	fn(s)
	s.mu.Unlock()
}

// SetArtifact 放一个子任务的产物（协议 1.1 的 resume-artifacts）：taskID 是认领它的父任务，childID 是子任务编号。
// sha 非空时作为应答头 X-Ohpcd-Sha256 原样返回（给错值可以模拟摘要不符）；status 非 0 时回那个状态。
func (s *Server) SetArtifact(taskID, childID string, data []byte, sha string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.artifacts[taskID] == nil {
		s.artifacts[taskID] = map[string]*ArtifactReply{}
	}
	s.artifacts[taskID][childID] = &ArtifactReply{Data: data, Sha256: sha, Status: status}
}

// 测试线程改故障开关要走带锁的 setter（处理协程在锁内读它们）。
func (s *Server) SetTaskStatus(v string) { s.mu.Lock(); s.TaskStatus = v; s.mu.Unlock() }
func (s *Server) SetAutoReject(v bool)   { s.mu.Lock(); s.AutoReject = v; s.mu.Unlock() }
func (s *Server) SetLLMDeny(v bool)      { s.mu.Lock(); s.LLMDeny = v; s.mu.Unlock() }
func (s *Server) SetLongPoll(v bool)     { s.mu.Lock(); s.LongPoll = v; s.mu.Unlock() }
func (s *Server) WorkerToken() string    { return s.token }

// SetOnce 让下一次对某个操作的调用回指定的状态码（只一次）；SetAlways 让之后的每一次都回这个状态码。
// 测试线程用这两者，不要在锁外直接写 Once / Always 两张表：处理协程在锁内读它们，直接写会构成数据竞争。
func (s *Server) SetOnce(op string, code int)   { s.mu.Lock(); s.Once[op] = code; s.mu.Unlock() }
func (s *Server) SetAlways(op string, code int) { s.mu.Lock(); s.Always[op] = code; s.mu.Unlock() }

// SetHeartbeatIntervalSec 设控制面在注册应答里给的工位级心跳间隔（秒）。缺省 1。
func (s *Server) SetHeartbeatIntervalSec(v float64) { s.mu.Lock(); s.heartbeat = v; s.mu.Unlock() }

// SetSecret 放一个凭证明文进去（resolve 接口按标签回它）。
func (s *Server) SetSecret(label, value string) {
	s.mu.Lock()
	s.secrets[label] = value
	s.mu.Unlock()
}

// RotateToken 模拟「主循环在任务执行途中续期了」：签发一把新令牌并让旧令牌立即失效，返回新令牌。
func (s *Server) RotateToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rotateLocked(s.token)
}

// rotateLocked 给 old 的主人换发一把令牌并登记；调用方持锁。
func (s *Server) rotateLocked(old string) string {
	s.regSeq++
	tok := s.token + "-rn" + strconv.Itoa(s.regSeq)
	s.tokens[tok] = true
	s.owner[tok] = s.owner[old]
	if s.RenewKillsOld {
		delete(s.tokens, old)
	}
	return tok
}

// expiresAt：当前签发策略下的令牌到期时间；调用方持锁。
func (s *Server) expiresAt() string {
	if s.TokenTTL > 0 {
		return time.Now().UTC().Add(s.TokenTTL).Format(time.RFC3339)
	}
	return "2099-01-01T00:00:00Z"
}

// Enqueue 放一个待认领的任务（在等的长轮询会因此返回）。
func (s *Server) Enqueue(task *protocol.ClaimedTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, task)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// Ops 返回调用过的操作名序列（如 heartbeat,start,report,…）。
func (s *Server) Ops() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, c := range s.calls {
		out = append(out, c.Op)
	}
	return out
}

func (s *Server) Registers() []protocol.RegisterBody {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.RegisterBody(nil), s.registers...)
}

// HandOut 不经 HTTP 直接发一个租约（任务级测试用：绕过认领）。
func (s *Server) HandOut(task *protocol.ClaimedTask) *protocol.ClaimResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, task)
	return s.handOut()
}

// handOut 从队列头取任务、发租约与凭证授权；调用方持锁。
func (s *Server) handOut() *protocol.ClaimResponse {
	task := s.queue[0]
	s.queue = s.queue[1:]
	s.seq++
	st := &TaskState{Task: task, Fencing: s.seq}
	if s.ResendKeepsFencing {
		if old := s.tasks[task.TaskID]; old != nil && !old.LeaseReleased {
			st = old // 同一个任务又发了一遍、租约还没结束：沿用原来的栅栏令牌
			st.Task = task
		}
	}
	s.tasks[task.TaskID] = st
	grants := []protocol.Grant{}
	for _, label := range task.CredentialsScope {
		tok := "grant-" + randHex(8)
		s.grants[tok] = label
		grants = append(grants, protocol.Grant{Label: label, GrantID: "g-" + randHex(4), Token: tok, ExpiresAt: "2099-01-01T00:00:00Z"})
	}
	resp := &protocol.ClaimResponse{Task: task, Lease: &protocol.Lease{FencingToken: st.Fencing, LeaseExpiresAt: "2099-01-01T00:00:00Z", LeaseTTLSec: 300}, Grants: grants}
	if s.IssueCredential {
		// 协议 1.3：随认领应答下发一张任务级凭据
		resp.TaskCredential = &protocol.TaskCredential{Token: "tcred-" + randHex(8), ExpiresAt: "2099-01-01T00:00:00Z"}
		s.taskCreds[resp.TaskCredential.Token] = true
		s.credOrder = append(s.credOrder, resp.TaskCredential.Token)
	}
	return resp
}

// IssuedCredentials 返回下发过的任务级凭据的令牌，按先后次序（认领应答里的在前，心跳换新的在后）。
func (s *Server) IssuedCredentials() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.credOrder...)
}

func (s *Server) heartbeatGate() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.HeartbeatGate
}

// HeartbeatWaiting 返回正被 HeartbeatGate 拦着的心跳请求数。
func (s *Server) HeartbeatWaiting() int { return int(s.heartbeatQueued.Load()) }

// ClaimsWaiting 返回此刻挂在长轮询上等任务的认领请求数。
func (s *Server) ClaimsWaiting() int { return int(s.claimWaiting.Load()) }

// State 返回任务状态的一份浅拷贝（在锁内复制；没有这个任务时返回 nil）。处理协程在锁内改这些字段，
// 测试线程拿拷贝来读就不会与它构成数据竞争——竞态检测器会报直接拿指针、在任务还在跑的时候读。
// 拷贝里的切片与指针仍指向原来的数据，只读使用；要看到之后的更新就再调用一次。
func (s *Server) State(taskID string) *TaskState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.tasks[taskID]
	if st == nil {
		return nil
	}
	snapshot := *st
	return &snapshot
}

func write(w http.ResponseWriter, status int, data any, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status >= 400 {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]any{"code": code, "message": msg}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
}

func opName(method, path string) string {
	p := strings.TrimPrefix(path, "/v1")
	switch {
	case p == "/healthz":
		return "healthz"
	case p == "/runners/register":
		return "register"
	case p == "/runners/renew":
		return "renew"
	case p == "/runners/claim":
		return "claim"
	case p == "/runners/heartbeat":
		return "heartbeat"
	case p == "/credentials/resolve":
		return "resolve"
	case strings.HasPrefix(p, "/runners/tasks/"):
		if strings.Contains(p, "/resume-artifacts/") {
			// 协议 1.1：路径的最后一段是子任务编号，不是操作名
			return "resume-artifacts"
		}
		return p[strings.LastIndexByte(p, '/')+1:]
	}
	return method + " " + p
}

// isTreeOp：是不是协议 1.1 的任务树请求。
func isTreeOp(op string) bool {
	return op == "delegate" || op == "ask" || op == "return" || op == "request-approval"
}

// TreeGate 在锁内取出当前的门（非 nil 时任务树请求要先过它）。
func (s *Server) treeGate() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.TreeGate
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	op := opName(r.Method, r.URL.Path)
	// 心跳的门只拦心跳，并且同 TreeGate：在拿 s.mu 之前等。拿着锁等门的话，别的请求（start、进度）会全部堵在锁上
	if g := s.heartbeatGate(); g != nil && op == "heartbeat" {
		s.heartbeatQueued.Add(1)
		passed := s.waitGate(g)
		s.heartbeatQueued.Add(-1)
		if !passed {
			write(w, 503, nil, "shutting_down", "假控制面正在关闭")
			return
		}
	}
	if isTreeOp(op) {
		if gate := s.treeGate(); gate != nil && !s.waitGate(gate) {
			write(w, 503, nil, "shutting_down", "假控制面正在关闭")
			return
		}
	}
	body := make([]byte, 0)
	if r.Body != nil {
		buf := make([]byte, 0, 4096)
		tmp := make([]byte, 4096)
		for {
			n, err := r.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if err != nil {
				break
			}
		}
		body = buf
	}
	fencing, _ := strconv.Atoi(r.Header.Get("X-Ohpcd-Fencing-Token"))
	call := Call{Op: op, Path: r.URL.Path, Fencing: fencing, Auth: r.Header.Get("Authorization"), Body: body,
		Sha256: r.Header.Get("X-Ohpcd-Sha256"), ContentType: r.Header.Get("Content-Type"), ContentLength: r.ContentLength}
	if op == "report" {
		var b struct {
			Progress map[string]any `json:"progress"`
		}
		_ = json.Unmarshal(body, &b)
		call.Progress = b.Progress
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)

	if code, ok := s.Once[op]; ok {
		delete(s.Once, op)
		write(w, code, nil, s.failCode(op, code), "injected once")
		return
	}
	if code, ok := s.Always[op]; ok {
		write(w, code, nil, s.failCode(op, code), "injected")
		return
	}

	switch op {
	case "healthz":
		write(w, 200, map[string]any{"ok": true}, "", "")
	case "register":
		var in protocol.RegisterBody
		if err := json.Unmarshal(body, &in); err != nil {
			write(w, 422, nil, "validation_error", err.Error())
			return
		}
		if in.TicketSecret != s.ticket {
			write(w, 401, nil, "invalid_ticket", "票据无效")
			return
		}
		s.registers = append(s.registers, in)
		s.regSeq++
		tok := s.token + "-r" + strconv.Itoa(s.regSeq)
		s.tokens[tok] = true
		s.owner[tok] = "wk-" + strconv.Itoa(s.regSeq)
		if s.UpsertByHostname {
			// 同真实控制面：按租户加主机名认工位，同一主机名再来还是原来的编号
			if id, ok := s.workerByHost[in.Hostname]; ok {
				s.owner[tok] = id
			} else {
				s.workerByHost[in.Hostname] = s.owner[tok]
			}
		}
		write(w, 200, protocol.RegisteredWorker{
			WorkerID: s.owner[tok], TenantID: "tenant-test", WorkerToken: tok,
			ExpiresAt: s.expiresAt(), HeartbeatIntervalSec: s.heartbeat, RenewBeforeSec: s.RenewBeforeSec,
		}, "", "")
		return
	case "renew":
		if !s.authOK(w, r) {
			return
		}
		old := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		write(w, 200, protocol.RegisteredWorker{
			WorkerID: s.owner[old], TenantID: "tenant-test", WorkerToken: s.rotateLocked(old),
			ExpiresAt: s.expiresAt(), RenewBeforeSec: s.RenewBeforeSec,
		}, "", "")
		return
	case "claim":
		if !s.authOK(w, r) {
			return
		}
		if s.ClaimDelay != nil {
			<-s.ClaimDelay
		}
		var in struct {
			WaitMS int `json:"wait_ms"`
		}
		_ = json.Unmarshal(body, &in)
		if len(s.queue) == 0 && s.LongPoll && in.WaitMS > 0 {
			// 长轮询：等的时候不持锁（心跳、入队都要进来）
			timer := time.NewTimer(time.Duration(in.WaitMS) * time.Millisecond)
			defer timer.Stop()
			s.claimWaiting.Add(1)
			defer s.claimWaiting.Add(-1)
			for len(s.queue) == 0 {
				s.mu.Unlock()
				full := false
				select {
				case <-s.wake:
					// 醒来之后队列仍是空的：这一下叫醒是这次请求开始等之前入队时留下的，接着等到等满。
					// 提前回空应答的话，工位会把这一次当成「等满了」而另起一轮认领，认领的次数就随时序变化
				case <-timer.C:
					full = true
				case <-r.Context().Done():
					full = true
				}
				s.mu.Lock()
				if full {
					break
				}
			}
			if len(s.queue) == 0 {
				write(w, 200, protocol.ClaimResponse{ClaimWaitMS: in.WaitMS}, "", "")
				return
			}
		}
		if len(s.queue) == 0 {
			write(w, 200, protocol.ClaimResponse{}, "", "")
			return
		}
		write(w, 200, s.handOut(), "", "")
		return
	case "heartbeat":
		if !s.authOK(w, r) {
			return
		}
		var in protocol.HeartbeatBody
		_ = json.Unmarshal(body, &in)
		if in.TaskID != nil {
			st := s.tasks[*in.TaskID]
			if st == nil || in.FencingToken == nil || *in.FencingToken != st.Fencing || st.LeaseReleased {
				write(w, 409, nil, "fencing_conflict", "lease not held")
				return
			}
		}
		resp := protocol.HeartbeatResponse{Renewed: true, LeaseExpiresAt: strp("2099-01-01T00:00:00Z")}
		if s.TaskStatus != "" {
			resp.TaskStatus = strp(s.TaskStatus)
		}
		if in.TaskID != nil && s.HeartbeatCredential != nil {
			// 协议 1.3：带任务编号的心跳应答带一张新的任务级凭据
			resp.TaskCredential = s.HeartbeatCredential
			s.taskCreds[s.HeartbeatCredential.Token] = true
			s.credOrder = append(s.credOrder, s.HeartbeatCredential.Token)
		}
		write(w, 200, resp, "", "")
		return
	case "resolve":
		label, ok := s.grants[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			write(w, 401, nil, "invalid_grant", "scoped token 无效")
			return
		}
		write(w, 200, protocol.ResolvedSecret{Label: label, Value: s.secrets[label]}, "", "")
		return
	}

	if !strings.HasPrefix(r.URL.Path, "/v1/runners/tasks/") {
		write(w, 404, nil, "not_found", "")
		return
	}
	if !s.authOK(w, r) {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/runners/tasks/"), "/"), "/")
	artifact := len(parts) == 3 && parts[1] == "resume-artifacts"
	sourceArchive := len(parts) == 3 && parts[1] == "source" && parts[2] == "archive" // 经控制面转发取源码包的接口（PROTOCOL §3.15）
	if len(parts) != 2 && !artifact && !sourceArchive {
		write(w, 404, nil, "not_found", "")
		return
	}
	st := s.tasks[parts[0]]
	if st == nil || fencing != st.Fencing || st.LeaseReleased {
		write(w, 409, nil, "fencing_conflict", "lease not held")
		return
	}
	if artifact {
		// 协议 1.1（PROTOCOL §3.21）：原始字节 + X-Ohpcd-Sha256 + Content-Length，不走信封
		reply := s.artifacts[parts[0]][parts[2]]
		if reply == nil || reply.Status == 404 {
			write(w, 404, nil, "artifact_not_found", "子任务没有产物")
			return
		}
		if reply.Status != 0 {
			write(w, reply.Status, nil, injectedCode(reply.Status), "storage error")
			return
		}
		sha := reply.Sha256
		if sha == "" {
			sha = protocol.Sha256Hex(reply.Data)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Ohpcd-Sha256", sha)
		w.Header().Set("Content-Length", strconv.Itoa(len(reply.Data)))
		w.WriteHeader(200)
		_, _ = w.Write(reply.Data)
		return
	}
	if sourceArchive {
		// 取源码包（PROTOCOL §3.15，经控制面转发）：原始字节，不走信封。缺省回 404（没有放过源码包）；
		// 想让它成功，经 Configure 放进 SourceArchive
		st.SourceArchiveHit++
		if s.SourceArchive == nil {
			write(w, 404, nil, "source_unavailable", "没有这个源码包")
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(s.SourceArchive)))
		w.WriteHeader(200)
		_, _ = w.Write(s.SourceArchive)
		return
	}
	switch parts[1] {
	/* ───────── 协议 1.1：任务树（PROTOCOL §3.16–3.19） ───────── */
	case "delegate":
		st.Delegations = append(st.Delegations, body)
		if s.DelegationReject {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(422)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "data": nil, "error": map[string]any{
				"code": "delegation_rejected", "message": "委派被拒绝：已达到最大深度 4", "delegation_id": "del-rejected",
				"rule_check": []map[string]any{
					{"check": "max_depth", "ok": false, "limit": 4, "actual": 5},
					{"check": "max_children", "ok": true, "limit": 8, "actual": 3},
				},
			}})
			return
		}
		write(w, 200, map[string]any{
			"delegation_id": "del-" + strconv.Itoa(len(st.Delegations)), "state": "open",
			"child_task_id": "child-" + strconv.Itoa(len(st.Delegations)), "child_status": "queued",
			"routing": map[string]any{"min_isolation": "workspace", "worker_group_id": nil, "team_id": "team-test"},
		}, "", "")
	case "ask":
		st.Asks = append(st.Asks, body)
		state, taskStatus := "open", "waiting_answer"
		if s.AskState != "" {
			state, taskStatus = s.AskState, "dead_letter"
		}
		// 从这一刻起租约不再属于工位（PROTOCOL §3.17）
		st.LeaseReleased = state == "open" || state == "auto_rejected"
		reply := map[string]any{"question_id": "q-" + strconv.Itoa(len(st.Asks)), "state": state, "task_status": taskStatus, "deadline_at": "2099-01-01T00:00:00Z"}
		if s.TreeNoState {
			delete(reply, "state")
		}
		write(w, 200, reply, "", "")
	case "return":
		st.Returns = append(st.Returns, body)
		if s.ReturnReject {
			write(w, 409, nil, "no_open_delegation", "任务没有未结束的委派，应当走 /result")
			return
		}
		st.LeaseReleased = true // 租约就此结束（PROTOCOL §3.19）
		write(w, 200, map[string]any{"task_status": "waiting_children", "open_children": 2}, "", "")
	case "request-approval":
		var in protocol.RequestApprovalBody
		_ = json.Unmarshal(body, &in)
		st.Approvals11 = append(st.Approvals11, in)
		if s.Approval11Reject != 0 {
			code, msg := "invalid_argument", "action.category 不能为空"
			if s.Approval11Reject == http.StatusConflict {
				code, msg = "not_in_tree", "任务不在任务树里"
			}
			write(w, s.Approval11Reject, nil, code, msg) // 拒绝：租约仍在工位手里
			return
		}
		reply := map[string]any{"question_id": nil, "state": protocol.TreeStateNotRequired, "task_status": "running"}
		switch s.Approval11State {
		case "", protocol.TreeStateNotRequired:
		case protocol.TreeStateOpen, protocol.TreeStateAutoRejected:
			st.LeaseReleased = true
			taskStatus := "waiting_answer"
			if s.Approval11State == protocol.TreeStateAutoRejected {
				taskStatus = "dead_letter"
			}
			reply = map[string]any{"question_id": "qa-1", "state": s.Approval11State, "task_status": taskStatus, "deadline_at": "2099-01-01T00:00:00Z"}
		default:
			reply = map[string]any{"question_id": nil, "state": s.Approval11State, "task_status": "running"} // 不认识的取值：原样放进应答
		}
		if s.TreeNoState {
			delete(reply, "state")
		}
		if len(s.Approval11Raw) > 0 {
			write(w, 200, s.Approval11Raw, "", "")
			return
		}
		write(w, 200, reply, "", "")
	/* ───────── 任务级接口（PROTOCOL §3.3–3.11、§3.14） ───────── */
	case "start":
		st.Started = true
		write(w, 200, map[string]any{"status": "running"}, "", "")
	case "report":
		st.Reports = append(st.Reports, call.Progress)
		write(w, 200, map[string]any{"accepted": true}, "", "")
	case "artifact":
		st.Artifact, st.ArtifactSHA = body, call.Sha256
		write(w, 200, protocol.ArtifactResponse{ResultRef: "artifact://" + parts[0], Sha256: call.Sha256, Bytes: int64(len(body))}, "", "")
	case "logs":
		st.Logs, st.LogsSHA = body, call.Sha256
		write(w, 200, protocol.JobLogResponse{Bytes: int64(len(body)), Sha256: call.Sha256}, "", "")
	case "result":
		var in protocol.ResultBody
		_ = json.Unmarshal(body, &in)
		st.Result = &in
		status := "verifying"
		if s.ResultStatus != "" {
			status = s.ResultStatus
		}
		if status == "waiting_children" {
			st.LeaseReleased = true // 还有未结束的委派：转去等子任务，租约就此结束（PROTOCOL §3.7）
		}
		write(w, 200, map[string]any{"status": status}, "", "")
	case "fail":
		var in protocol.FailBody
		_ = json.Unmarshal(body, &in)
		st.Failed = &in
		if s.FailReleasesLease {
			st.LeaseReleased = true
		}
		if g := s.FailGate; g != nil {
			// 调用已经记下、应答还没有写：停一下，让被 HeartbeatGate 拦住的心跳先拿到 409
			s.mu.Unlock()
			passed := s.waitGate(g)
			s.mu.Lock()
			if !passed {
				write(w, 503, nil, "shutting_down", "假控制面正在关闭")
				return
			}
		}
		write(w, 200, map[string]any{"status": "queued"}, "", "")
	case "ask-approval":
		var in protocol.AskApprovalBody
		_ = json.Unmarshal(body, &in)
		st.Approval = &in
		status, taskStatus := "pending", "awaiting_approval"
		if s.Approve {
			status, taskStatus = "approved", "running"
		}
		if s.AutoReject {
			write(w, 200, protocol.ApprovalRequest{RequestID: "req-1", Status: "auto_rejected", TaskStatus: "running", InjectionSignals: []string{"ignore previous instructions"}}, "", "")
			return
		}
		write(w, 200, protocol.ApprovalRequest{RequestID: "req-1", Status: status, TaskStatus: taskStatus}, "", "")
	case "llm-key":
		if s.LLMDeny {
			write(w, 403, nil, "budget_exceeded", "预算超限")
			return
		}
		st.LLMKeyHit++
		write(w, 200, protocol.LLMKey{Key: "sk-live-" + randHex(8), KeyID: "key-1"}, "", "")
	/* ───────── 直连取源码：换限时下载地址（PROTOCOL §3.23） ───────── */
	case "source-ticket":
		st.SourceTickets++
		if s.SourceTicketReply != nil {
			write(w, 200, s.SourceTicketReply, "", "")
			return
		}
		write(w, 502, nil, "upstream_error", "托管平台暂时取不到下载地址")
	default:
		write(w, 404, nil, "not_found", "")
	}
}

func (s *Server) authOK(w http.ResponseWriter, r *http.Request) bool {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	taskLevel := strings.HasPrefix(r.URL.Path, "/v1/runners/tasks/")
	if s.taskCreds[tok] {
		if taskLevel {
			return true
		}
		// 协议 1.3：任务级凭据不能用于心跳、认领、续期
		write(w, 401, nil, "unauthorized", "任务级凭据不能用于这个请求")
		return false
	}
	if s.tokens[tok] {
		if taskLevel && s.RequireTaskCredential {
			write(w, 401, nil, protocol.CodeWorkerTokenNotAllowed, "这个任务要用任务级凭据")
			return false
		}
		return true
	}
	write(w, 401, nil, "unauthorized", "工位令牌无效")
	return false
}

// failCode：故障注入回的状态码配哪个错误码（FailCode 指定了就用它；没有指定时按状态码取一个）。
func (s *Server) failCode(op string, status int) string {
	if c := s.FailCode[op]; c != "" {
		return c
	}
	return injectedCode(status)
}

func injectedCode(status int) string {
	switch status {
	case 409:
		return "fencing_conflict"
	case 401:
		return "unauthorized"
	case 403:
		return "forbidden"
	case 429:
		return "at_capacity"
	}
	return "injected_" + strconv.Itoa(status)
}

func strp(s string) *string { return &s }
