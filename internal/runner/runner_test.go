// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// stubExec：不起进程的假执行器——主循环测试在 Windows 上也要能跑。
type stubExec struct {
	typ   string
	fn    func(*executor.Context) (*executor.Outcome, error)
	block <-chan struct{} // 非空时一直等它（或任务上下文取消）
}

func (s *stubExec) Type() string { return s.typ }

func (s *stubExec) Run(c *executor.Context) (*executor.Outcome, error) {
	if err := c.Report(c.Ctx, map[string]any{"phase": "working"}); err != nil {
		return nil, err
	}
	if s.block != nil {
		select {
		case <-s.block:
		case <-c.Ctx.Done():
			return nil, c.Ctx.Err()
		}
	}
	if s.fn != nil {
		return s.fn(c)
	}
	return &executor.Outcome{Result: map[string]any{"ok": true}, Cost: map[string]any{"token_in": 0}}, nil
}

// syncBuffer：测试里接 Runner 日志的缓冲。Runner 的主循环还在写的时候测试就要读（等某一条日志写出来），
// bytes.Buffer 不是并发安全的，读与写撞上会读到半截内容。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	fc      *fakecontrol.Server
	cfg     *config.Config
	store   *secrets.MemoryStore
	client  *protocol.Client
	backend isolation.Backend
	execs   map[string]executor.Executor
	logs    *syncBuffer
	events  chan Event
	r       *Runner
	// heartbeatEvery：主循环给宿主应用报心跳的间隔；0 取缺省的 30 秒。测心跳的用例改小。
	heartbeatEvery time.Duration
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fc := fakecontrol.New(t)
	client, err := protocol.New(fc.URL, protocol.Options{})
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	backend, err := isolation.New(filepath.Join(tmp, "work"), "", "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		BaseURL: fc.URL, Hostname: "host-test", OS: "linux", Capabilities: []string{"linux", "shell"}, MaxConcurrent: 1,
		StateDir: filepath.Join(tmp, "state"), WorkRoot: filepath.Join(tmp, "work"), PollInterval: 20 * time.Millisecond,
		Isolation: "auto", StepTimeout: time.Second, ExternalTimeout: time.Second, ArtifactMaxBytes: 1 << 20,
		LogLevel: "warn", BasePath: "/usr/bin",
		Executors: map[string]string{"stub.ok": "x", "stub.fail": "x", "stub.infra": "x", "stub.block": "x", "stub.jobfail": "x"},
	}
	f := &fixture{
		fc: fc, cfg: cfg, store: &secrets.MemoryStore{}, client: client, backend: backend,
		logs: &syncBuffer{}, events: make(chan Event, 256),
		execs: map[string]executor.Executor{
			"stub.ok": &stubExec{typ: "stub.ok"},
			"stub.fail": &stubExec{typ: "stub.fail", fn: func(*executor.Context) (*executor.Outcome, error) {
				return nil, executor.Fail("nope")
			}},
			"stub.infra": &stubExec{typ: "stub.infra", fn: func(*executor.Context) (*executor.Outcome, error) {
				return nil, executor.Infra("disk on fire")
			}},
			// 任务跑完了、作业没成功（Actions 作业的形状：结论随摘要上报，不走 /fail）
			"stub.jobfail": &stubExec{typ: "stub.jobfail", fn: func(*executor.Context) (*executor.Outcome, error) {
				return &executor.Outcome{Result: map[string]any{"conclusion": "failure"}, Conclusion: "failure"}, nil
			}},
		},
	}
	f.rebuild(fc.Ticket())
	return f
}

func (f *fixture) rebuild(ticket string) {
	f.r = f.build(func() (string, error) { return ticket, nil }, f.execs, f.client)
}

func (f *fixture) build(ticket func() (string, error), execs map[string]executor.Executor, client *protocol.Client) *Runner {
	r, err := New(Options{
		Cfg: f.cfg, Store: f.store, Backend: f.backend, Client: client, Executors: execs, Log: logx.New(f.logs, logx.Warn, nil),
		Ticket: ticket, OnEvent: func(e Event) { f.events <- e }, Drain: 2 * time.Second, HeartbeatEvery: f.heartbeatEvery,
	})
	if err != nil {
		panic(err)
	}
	return r
}

// runUntil 跑主循环直到看见指定事件，然后取消；返回 Run 的结论。
func (f *fixture) runUntil(t *testing.T, want string) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, want, 5*time.Second)
	cancel()
	select {
	case err := <-errc:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有在关停后返回")
		return nil
	}
}

func waitEvent(t *testing.T, events chan Event, want string, timeout time.Duration) Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case e := <-events:
			if e.Event == want {
				return e
			}
		case <-deadline:
			t.Fatalf("等不到事件 %s", want)
			return Event{}
		}
	}
}

// waitState 轮询直到条件成立。
func waitState(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等不到：%s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func hasType(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestRegistersOnceAndReusesIdentity(t *testing.T) {
	f := newFixture(t)
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.fc.Registers()); n != 1 {
		t.Fatalf("注册次数 = %d，want 1", n)
	}
	reg := f.fc.Registers()[0]
	if reg.Hostname != "host-test" || reg.OS != "linux" || reg.IsolationLevel != isolation.Workspace || reg.MaxConcurrentTask != 1 ||
		reg.Version != version.Version || reg.TicketSecret != f.fc.Ticket() {
		t.Errorf("登记参数不对：%+v", reg)
	}
	for _, want := range []string{config.CIJob, "stub.ok", "stub.fail"} {
		if !hasType(reg.TaskTypes, want) {
			t.Errorf("登记的任务类型缺 %s：%v", want, reg.TaskTypes)
		}
	}
	id, err := f.store.Load()
	if err != nil || id == nil || id.WorkerID != "wk-1" || id.RegFingerprint == "" || id.IsolationLevel != isolation.Workspace {
		t.Fatalf("身份没有保存好：%+v %v", id, err)
	}
	for _, c := range f.fc.Calls() {
		if c.Op != "register" && c.Auth != "Bearer "+id.WorkerToken {
			t.Errorf("%s 没带注册令牌：%q", c.Op, c.Auth)
		}
	}
	// 第二次启动：身份还有效，不再注册
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.fc.Registers()); n != 1 {
		t.Fatalf("身份有效时不该再注册，实际注册 %d 次", n)
	}
	if st := f.r.Status(); !st.Registered || st.WorkerID != "wk-1" || st.TokenTTL == "" {
		t.Errorf("Status 不对：%+v", st)
	}
}

func TestStartupHeartbeatIsAvailable(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	sawIdle := func() bool {
		for _, c := range f.fc.Calls() {
			body := string(c.Body)
			if c.Op == "heartbeat" && strings.Contains(body, `"available":true`) && strings.Contains(body, `"running_tasks":0`) &&
				strings.Contains(body, `"task_id":null`) {
				return true
			}
		}
		return false
	}
	// ready 事件发出后应当马上就有一次空闲心跳（不等下一个节拍）
	waitState(t, sawIdle, "启动后立刻报到的空闲心跳")
	if hbCalls := count(f.fc.Ops(), "heartbeat"); hbCalls != 1 {
		t.Errorf("启动后 1 秒内只该有一次启动报到（节拍 1s），实际 %d 次", hbCalls)
	}
}

func TestReregistersWhenConfigChanges(t *testing.T) {
	f := newFixture(t)
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	f.cfg.Capabilities = []string{"linux", "shell", "gpu"}
	if st := f.r.Status(); !st.NeedsRegister || !strings.Contains(st.Reason, "登记参数已变化") {
		t.Fatalf("配置变了，Status 应当提示需要重新注册：%+v", st)
	}
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.fc.Registers()); n != 2 {
		t.Fatalf("配置变化后应重新注册，实际 %d 次", n)
	}
}

func TestNoTicketReturnsNeedTicket(t *testing.T) {
	f := newFixture(t)
	f.rebuild("")
	err := f.runOnce(t)
	if !errors.Is(err, ErrNeedTicket) {
		t.Fatalf("err = %v，want ErrNeedTicket", err)
	}
	if n := len(f.fc.Registers()); n != 0 {
		t.Errorf("没票据不该发注册请求，实际 %d 次", n)
	}
	if st := f.r.Status(); st.Registered || !st.NeedsRegister {
		t.Errorf("Status 不对：%+v", st)
	}
}

func TestInvalidTicketIsNeedTicket(t *testing.T) {
	f := newFixture(t)
	f.rebuild("not-a-ticket")
	err := f.runOnce(t)
	if !errors.Is(err, ErrNeedTicket) || !strings.Contains(err.Error(), "票据被控制面拒绝") {
		t.Fatalf("err = %v，want ErrNeedTicket（票据被拒）", err)
	}
}

// 注册成功后才通知宿主收尾（宿主借此删掉用过的票据文件）；注册被拒不通知；通知时身份已经落盘。
func TestAfterRegisterNotifiedOnceIdentityIsSaved(t *testing.T) {
	f := newFixture(t)
	calls := 0
	build := func(ticket string) *Runner {
		r, err := New(Options{
			Cfg: f.cfg, Store: f.store, Backend: f.backend, Client: f.client, Executors: f.execs, Log: logx.New(f.logs, logx.Warn, nil),
			Ticket: func() (string, error) { return ticket, nil }, Drain: 2 * time.Second,
			AfterRegister: func() {
				calls++
				id, err := f.store.Load()
				if err != nil || id == nil || id.WorkerID == "" {
					t.Errorf("AfterRegister 时身份应已落盘：%v %v", id, err)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := build("not-a-ticket").Register(context.Background()); !errors.Is(err, ErrNeedTicket) {
		t.Fatalf("假票据应被拒：%v", err)
	}
	if calls != 0 {
		t.Fatalf("注册被拒不该调 AfterRegister（%d 次）", calls)
	}
	if err := build(f.fc.Ticket()).Register(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("注册成功应恰好调一次 AfterRegister（%d 次）", calls)
	}
}

// runOnce 跑到自然结束或超时。
func (f *fixture) runOnce(t *testing.T) error {
	t.Helper()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(context.Background()) }()
	select {
	case err := <-errc:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有返回")
		return nil
	}
}

func TestAuthLostReRegisters(t *testing.T) {
	f := newFixture(t)
	f.fc.SetOnce("claim", 401)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	lost := waitEvent(t, f.events, "auth_lost", 5*time.Second)
	if lost.Error != "claim" {
		t.Errorf("auth_lost 事件应说明在哪一步：%+v", lost)
	}
	reg := waitEvent(t, f.events, "registered", 5*time.Second)
	if reg.WorkerID != "wk-2" {
		t.Errorf("重新注册应拿到新工位号：%+v", reg)
	}
	waitEvent(t, f.events, "ready", 5*time.Second)
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if n := len(f.fc.Registers()); n != 2 {
		t.Fatalf("401 后应重新注册，实际注册 %d 次", n)
	}
}

func TestAuthLostWithoutTicketStops(t *testing.T) {
	f := newFixture(t)
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	f.fc.SetOnce("claim", 401)
	f.rebuild("")
	if err := f.runOnce(t); !errors.Is(err, ErrNeedTicket) {
		t.Fatalf("err = %v，want ErrNeedTicket", err)
	}
	if id, _ := f.store.Load(); id != nil {
		t.Error("令牌失效后身份文件应被清掉")
	}
}

/* ───────── 续期（PROTOCOL §3.12） ───────── */

// shortTokens 让假控制面签发会进续期窗口的短命令牌（2h 有效、6h 前续），且续期后旧令牌立即失效。
func (f *fixture) shortTokens() {
	f.fc.TokenTTL, f.fc.RenewBeforeSec, f.fc.RenewKillsOld = 2*time.Hour, 6*3600, true
}

// storedIdentity 造一份已登记、令牌还剩 ttl 的身份放进存储（不经过注册），renewBefore 0 = 服务端没给。
func (f *fixture) storedIdentity(t *testing.T, ttl time.Duration, renewBefore int) *secrets.Identity {
	t.Helper()
	id := &secrets.Identity{
		WorkerID: "wk-0", TenantID: "tenant-test", WorkerToken: f.fc.WorkerToken(),
		ExpiresAt: time.Now().UTC().Add(ttl).Format(time.RFC3339), HeartbeatIntervalSec: 1, RenewBeforeSec: renewBefore,
		Hostname: f.cfg.Hostname, IsolationLevel: isolation.Workspace, Version: protocol.Version13,
		RegisteredAt: time.Now().UTC().Format(time.RFC3339), RegFingerprint: f.r.fingerprint(),
		// 现在这个控制面签发的身份（协议 1.3 的身份记录带控制面地址；不带的旧记录按不一致处理，不会直接使用）
		ControlEndpoint: protocol.EndpointOf(f.cfg.BaseURL),
	}
	if err := f.store.Save(id); err != nil {
		t.Fatal(err)
	}
	return id
}

// runUntilRenewed 跑主循环直到看见一次 token_renewed，然后关停；返回关停结论与那个事件。
func (f *fixture) runUntilRenewed(t *testing.T) (error, Event) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	ev := waitEvent(t, f.events, "token_renewed", 5*time.Second)
	cancel()
	select {
	case err := <-errc:
		return err, ev
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有在关停后返回")
		return nil, ev
	}
}

func TestRenewsTokenBeforeExpiryAndSwitchesToIt(t *testing.T) {
	f := newFixture(t)
	f.shortTokens()
	err, ev := f.runUntilRenewed(t)
	if err != nil {
		t.Fatal(err)
	}
	calls := f.fc.Calls()
	// 注册拿到的令牌（第一个带令牌的请求用的就是它）才是被续期的「旧令牌」
	old := ""
	for _, c := range calls {
		if c.Op != "register" && c.Op != "healthz" {
			old = strings.TrimPrefix(c.Auth, "Bearer ")
			break
		}
	}
	id, _ := f.store.Load()
	if id == nil || old == "" || id.WorkerToken == "" || id.WorkerToken == old {
		t.Fatalf("身份文件里应是续期后的新令牌：%+v", id)
	}
	if id.WorkerID != "wk-1" || id.HeartbeatIntervalSec != 1 || id.RenewBeforeSec != 6*3600 || id.ExpiresAt != ev.ExpiresAt {
		t.Errorf("续期应保留工位号 / 心跳节拍、记下 renew_before_sec，事件带新到期时间：%+v / %+v", id, ev)
	}
	if n := len(f.fc.Registers()); n != 1 {
		t.Fatalf("续期不该走注册，实际注册 %d 次", n)
	}
	// 续期之后发出的每一个请求都必须带新令牌（旧令牌已失效，再用它会 401 → 重新注册）
	renewed, renewOK := false, 0
	for _, c := range calls {
		switch {
		case c.Op == "register":
		case c.Op == "renew":
			if !renewed && c.Auth != "Bearer "+old {
				t.Errorf("续期应出示旧令牌：%q", c.Auth)
			}
			renewed = true
			renewOK++
		case renewed && c.Auth != "Bearer "+id.WorkerToken:
			t.Errorf("续期后的 %s 仍用旧令牌：%q", c.Op, c.Auth)
		}
	}
	if renewOK != 1 {
		t.Errorf("启动时续期一次，实际 %d 次", renewOK)
	}
}

func TestRenewFailureRetriesNextTickWithoutReregistering(t *testing.T) {
	f := newFixture(t)
	f.shortTokens()
	f.fc.SetOnce("renew", 503)
	err, _ := f.runUntilRenewed(t)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(f.fc.Ops(), "renew"); n < 2 {
		t.Errorf("第一次续期失败后应在下个节拍再试，实际续期 %d 次", n)
	}
	if n := len(f.fc.Registers()); n != 1 {
		t.Errorf("续期失败不该走注册，实际注册 %d 次", n)
	}
	if id, _ := f.store.Load(); id == nil || id.WorkerToken == f.fc.WorkerToken() {
		t.Error("重试成功后身份文件里应是新令牌")
	}
}

func TestRenewUnauthorizedReRegisters(t *testing.T) {
	f := newFixture(t)
	f.shortTokens()
	f.fc.SetOnce("renew", 401)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	// 刚注册的令牌就在续期窗口里：启动时的第一次续期吃到注入的 401
	if lost := waitEvent(t, f.events, "auth_lost", 5*time.Second); lost.Error != "renew" {
		t.Errorf("auth_lost 事件应说明在哪一步：%+v", lost)
	}
	if reg := waitEvent(t, f.events, "registered", 5*time.Second); reg.WorkerID != "wk-2" {
		t.Errorf("重新注册应拿到新工位号：%+v", reg)
	}
	// 重新注册拿到的令牌仍在续期窗口里：下一拍续期成功
	waitEvent(t, f.events, "token_renewed", 5*time.Second)
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if n := len(f.fc.Registers()); n != 2 {
		t.Fatalf("续期吃 401 后应重新注册一次，实际注册 %d 次", n)
	}
}

func TestRenewUnauthorizedWithoutTicketStops(t *testing.T) {
	f := newFixture(t)
	f.storedIdentity(t, 2*time.Hour, 0)
	f.fc.SetOnce("renew", 401)
	f.rebuild("")
	err := f.runOnce(t)
	if !errors.Is(err, ErrNeedTicket) {
		t.Fatalf("err = %v，want ErrNeedTicket", err)
	}
	if n := len(f.fc.Registers()); n != 0 {
		t.Errorf("没票据不该发注册请求，实际 %d 次", n)
	}
	if id, _ := f.store.Load(); id != nil {
		t.Error("令牌失效后身份文件应被清掉")
	}
}

func TestStartupRenewsNearlyExpiredTokenWithoutTicket(t *testing.T) {
	f := newFixture(t)
	old := f.storedIdentity(t, 20*time.Second, 600)
	f.fc.TokenTTL, f.fc.RenewBeforeSec, f.fc.RenewKillsOld = time.Hour, 600, true
	f.rebuild("")
	if st := f.r.Status(); !st.NeedsRegister || !strings.Contains(st.Reason, "先续期") {
		t.Errorf("令牌只剩 20 秒时 Status 应提示先续期：%+v", st)
	}
	err, _ := f.runUntilRenewed(t)
	if err != nil {
		t.Fatalf("没过期就不该要票据：%v", err)
	}
	id, _ := f.store.Load()
	if id == nil || id.WorkerToken == old.WorkerToken || id.TTL() < 50*time.Minute {
		t.Fatalf("启动时应先续期再上岗：%+v", id)
	}
	if n := len(f.fc.Registers()); n != 0 {
		t.Errorf("续期能解决的事不该注册，实际注册 %d 次", n)
	}
	if n := count(f.fc.Ops(), "renew"); n != 1 {
		t.Errorf("续期一次就够，实际 %d 次", n)
	}
}

// 认领前也会看令牌：启动那次续期失败（503），紧接着的第一次认领先重试续期，再拿新令牌去认领——
// 领到手的任务靠这枚令牌跑完，不该拿一枚已知续不上的旧令牌开工。
func TestRenewRetriedBeforeFirstClaim(t *testing.T) {
	f := newFixture(t)
	f.shortTokens()
	f.fc.SetOnce("renew", 503)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "token_renewed", 5*time.Second)
	waitState(t, func() bool { return count(f.fc.Ops(), "claim") > 0 }, "续期后的第一次认领")
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	id, _ := f.store.Load()
	if id == nil {
		t.Fatal("身份文件应存在")
	}
	renews, claimed := 0, false
	for _, c := range f.fc.Calls() {
		switch c.Op {
		case "renew":
			renews++
		case "claim":
			claimed = true
			if c.Auth != "Bearer "+id.WorkerToken {
				t.Errorf("续期之后的认领应带新令牌：%q", c.Auth)
			}
		}
	}
	if !claimed || renews < 2 {
		t.Errorf("应为 续期（失败）→ 续期（成功）→ 认领，实际续期 %d 次、认领 %v", renews, claimed)
	}
}

// 满载时心跳照发（available=false）：工位活着这件事不只靠任务心跳。
func TestHeartbeatContinuesWhenAtCapacity(t *testing.T) {
	f := newFixture(t)
	never := make(chan struct{})
	defer close(never)
	execs := map[string]executor.Executor{"stub.block": &stubExec{typ: "stub.block", block: never}}
	f.r = f.build(func() (string, error) { return f.fc.Ticket(), nil }, execs, f.client)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-full", Type: "stub.block", Payload: map[string]any{"type": "stub.block"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "task_started", 5*time.Second)
	waitState(t, func() bool {
		// 认领之后出现的、不带任务号的心跳（task_id 为 null）就是满载时的工位级心跳
		claimed := false
		for _, c := range f.fc.Calls() {
			if c.Op == "claim" {
				claimed = true
			}
			if body := string(c.Body); claimed && c.Op == "heartbeat" && !strings.Contains(body, `"task_id":"`) {
				return strings.Contains(body, `"running_tasks":1`) && strings.Contains(body, `"available":false`)
			}
		}
		return false
	}, "满载时的工位级心跳")
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func TestTaskHeartbeatTakesLeaseTTLIntoAccount(t *testing.T) {
	cases := []struct {
		worker time.Duration
		lease  float64
		max    time.Duration // 配置的任务心跳上限（协议 1.1）；0 = 没有配置，按缺省的 10 秒
		want   time.Duration
	}{
		// 工位节拍、租约的三分之一、任务心跳上限（缺省 10 秒）三者取小
		{45 * time.Second, 300, 0, 10 * time.Second},            // 租约 5 分钟：按缺省的任务心跳上限走
		{45 * time.Second, 60, 0, 10 * time.Second},             // 租约缩到 60 秒：租约的三分之一是 20 秒，仍比上限长
		{45 * time.Second, 20, 0, 6666666666 * time.Nanosecond}, // 租约的三分之一（6.67 秒）更短：按租约
		{45 * time.Second, 0, 0, 10 * time.Second},              // 服务端没给租约时长：按上限
		{45 * time.Second, 2, 0, time.Second},                   // 租约短到不足一秒的节拍：下限 1 秒
		{45 * time.Second, 300, 10 * time.Second, 10 * time.Second},
		{45 * time.Second, 20, 10 * time.Second, 6666666666 * time.Nanosecond}, // 租约的三分之一（6.67 秒）更短：按租约
		{5 * time.Second, 300, 10 * time.Second, 5 * time.Second},              // 控制面给了更短的节拍：按控制面的
		{45 * time.Second, 300, 300 * time.Millisecond, time.Second},           // 上限低到不足 1 秒：下限 1 秒
		{45 * time.Second, 300, 45 * time.Second, 45 * time.Second},            // 上限放宽到 300 秒：按工位节拍
	}
	for _, c := range cases {
		if got := taskHeartbeat(c.worker, c.lease, c.max); got != c.want {
			t.Errorf("taskHeartbeat(%s, %v, %s) = %s，want %s", c.worker, c.lease, c.max, got, c.want)
		}
	}
}

func TestTaskLifecycle(t *testing.T) {
	f := newFixture(t)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-run-1", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	started := waitEvent(t, f.events, "task_started", 5*time.Second)
	if started.TaskID != "t-run-1" || started.TaskType != "stub.ok" {
		t.Fatalf("task_started 事件不对：%+v", started)
	}
	done := waitEvent(t, f.events, "task_finished", 5*time.Second)
	if done.Outcome != "reported" || done.TaskID != "t-run-1" || done.IsInfra {
		t.Fatalf("task_finished 事件不对：%+v", done)
	}
	st := f.fc.State("t-run-1")
	if !st.Started || st.Result == nil || st.Failed != nil {
		t.Fatalf("控制面侧状态不对：started=%v result=%v failed=%v", st.Started, st.Result, st.Failed)
	}
	if len(st.Reports) != 2 || st.Reports[0]["phase"] != "working" || st.Reports[1]["phase"] != "done" {
		t.Errorf("进度不对：%v", st.Reports)
	}
	// 任务结束 → 槽位空出 → 立刻有一次空闲心跳
	waitState(t, func() bool {
		calls := f.fc.Calls()
		for i := len(calls) - 1; i >= 0; i-- {
			if calls[i].Op == "result" {
				return false
			}
			if calls[i].Op == "heartbeat" {
				return strings.Contains(string(calls[i].Body), `"available":true`)
			}
		}
		return false
	}, "任务结束后立刻空闲心跳")
	var sawTaskHB bool
	for _, c := range f.fc.Calls() {
		if c.Op == "heartbeat" && strings.Contains(string(c.Body), `"task_id":"t-run-1"`) {
			sawTaskHB = true
			if !strings.Contains(string(c.Body), `"fencing_token":`+strconv.Itoa(st.Fencing)) {
				t.Errorf("任务级心跳体里应带 fencing_token=%d：%s", st.Fencing, c.Body)
			}
		}
	}
	if !sawTaskHB {
		t.Error("执行期间应有任务级心跳")
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	waitEvent(t, f.events, "stopped", 2*time.Second)
}

func TestOnceModes(t *testing.T) {
	cases := []struct {
		name       string
		typ        string
		want       error
		outcome    string // task_finished 事件的 outcome
		conclusion string // task_finished 事件里的作业结论（空 = 不带）
	}{
		{"成功", "stub.ok", nil, "reported", ""},
		{"任务失败", "stub.fail", ErrTaskFailed, "failed", ""},
		{"作业失败（任务已完成，作业结论不是 success）", "stub.jobfail", ErrTaskFailed, "reported", "failure"},
		{"基础设施失败", "stub.infra", ErrInfra, "failed", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.Once = true
			// 任务号只能有字母、数字、下划线和连字符（隔离后端准备任务目录之前会校验）：执行器类型名里的点换成连字符
			f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-once-" + strings.ReplaceAll(c.typ, ".", "-"), Type: c.typ, Payload: map[string]any{"type": c.typ}})
			err := f.runOnce(t)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v，want %v", err, c.want)
			}
			if n := count(f.fc.Ops(), "claim"); n != 1 {
				t.Errorf("--once 应只认领一次，实际 %d 次", n)
			}
			// 结果已经交给控制面的任务，不论作业成败，outcome 都是 reported：作业本身成没成功只能从 conclusion 看出来
			var outcome, conclusion string
			var seen bool
			for _, e := range drainEvents(f.events) {
				if e.Event == "task_finished" {
					outcome, conclusion, seen = e.Outcome, e.Conclusion, true
				}
			}
			if !seen {
				t.Fatal("没有看到 task_finished 事件")
			}
			if outcome != c.outcome || conclusion != c.conclusion {
				t.Errorf("task_finished 事件 outcome=%q conclusion=%q，want %q %q", outcome, conclusion, c.outcome, c.conclusion)
			}
		})
	}
}

func count(ops []string, op string) int {
	n := 0
	for _, o := range ops {
		if o == op {
			n++
		}
	}
	return n
}

func TestOnceWithoutTaskWaitsThenInfra(t *testing.T) {
	f := newFixture(t)
	f.cfg.Once = true
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	select {
	case err := <-errc:
		t.Fatalf("--once 没领到任务前不该退出：%v", err)
	case <-time.After(150 * time.Millisecond):
	}
	cancel() // 没有任务时一直等，直到被关停
	if err := <-errc; !errors.Is(err, ErrInfra) {
		t.Fatalf("没领到任务被关停的 --once 应返回 ErrInfra：%v", err)
	}
}

func TestControlUnreachable(t *testing.T) {
	dead := httptest.NewServer(nil)
	dead.Close()
	deadClient, err := protocol.New(dead.URL, protocol.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// 没身份 + 控制面不可达：注册失败 → ErrInfra（宿主按退出码 3 重启）
	f := newFixture(t)
	f.r = f.build(func() (string, error) { return f.fc.Ticket(), nil }, f.execs, deadClient)
	if err := f.runOnce(t); !errors.Is(err, ErrInfra) || !strings.Contains(err.Error(), "注册请求失败") {
		t.Fatalf("err = %v，want ErrInfra（注册请求失败）", err)
	}
	// 有身份 + 控制面不可达：认领失败只是退避，关停时正常退出
	f2 := newFixture(t)
	if err := f2.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	f2.r = f2.build(func() (string, error) { return "", nil }, f2.execs, deadClient)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f2.r.Run(ctx) }()
	time.Sleep(400 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("控制面不可达时关停应正常退出：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有返回")
	}
	if !strings.Contains(f2.logs.String(), "控制面不可达") {
		t.Errorf("日志应说明控制面不可达：\n%s", f2.logs.String())
	}
	if n := len(f2.fc.Registers()); n != 1 {
		t.Errorf("没票据时不该反复尝试注册，实际注册 %d 次", n)
	}
}

func TestBackoffOnClaimErrors(t *testing.T) {
	f := newFixture(t)
	f.fc.SetAlways("claim", 503)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	time.Sleep(1500 * time.Millisecond)
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	// 1.5 秒内：第 1 次立即、第 2 次约 1s 后、第 3 次约 3s 后——退避生效就不会刷屏
	if n := count(f.fc.Ops(), "claim"); n < 1 || n > 3 {
		t.Errorf("认领失败应退避：1.5 秒内实际认领 %d 次", n)
	}
}

func TestDrainAbortsRunningTaskAsInfra(t *testing.T) {
	f := newFixture(t)
	never := make(chan struct{})
	defer close(never)
	execs := map[string]executor.Executor{"stub.block": &stubExec{typ: "stub.block", block: never}}
	f.r = f.build(func() (string, error) { return f.fc.Ticket(), nil }, execs, f.client)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-block", Type: "stub.block", Payload: map[string]any{"type": "stub.block"}})
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "task_started", 5*time.Second)
	waitState(t, func() bool {
		st := f.fc.State("t-block")
		return st != nil && len(st.Reports) > 0
	}, "任务真正跑起来")
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("排空后应正常退出：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有在排空后返回")
	}
	done := waitEvent(t, f.events, "task_finished", 2*time.Second)
	if done.Outcome != "failed" || !done.IsInfra {
		t.Errorf("关停中断的任务应按基础设施失败退回：%+v", done)
	}
	st := f.fc.State("t-block")
	if st.Failed == nil || !st.Failed.IsInfraError || !strings.Contains(st.Failed.Error, "关停") {
		t.Errorf("控制面应收到基础设施失败：%+v", st.Failed)
	}
	last := st.Reports[len(st.Reports)-1]
	if last["phase"] != "failed" || last["cleaned"] != true {
		t.Errorf("最后一次进度不对：%v", last)
	}
}

func TestBackoffDurations(t *testing.T) {
	b := &backoff{}
	prev := time.Duration(0)
	for i := 0; i < 12; i++ {
		d := b.next()
		if d < 800*time.Millisecond || d > 61*time.Second {
			t.Fatalf("第 %d 次退避 %s 超出 [0.8s, 60s]", i+1, d)
		}
		if i < 6 && d < prev {
			t.Fatalf("退避应递增：第 %d 次 %s < 上一次 %s", i+1, d, prev)
		}
		prev = d
	}
	b.reset()
	if d := b.next(); d > 1500*time.Millisecond {
		t.Fatalf("reset 后应从头开始：%s", d)
	}
}

/* ───────── 认领长轮询（PROTOCOL §3.2 的 wait_ms） ───────── */

// longPollFixture：支持长轮询的假控制面，轮询间隔故意拉到 2 秒——靠定时轮询要 2 秒才领得到，长轮询应当立刻领到。
func longPollFixture(t *testing.T, wait time.Duration) *fixture {
	t.Helper()
	f := newFixture(t)
	f.fc.SetLongPoll(true)
	f.cfg.PollInterval, f.cfg.ClaimWait = 2*time.Second, wait
	f.rebuild(f.fc.Ticket())
	return f
}

func (f *fixture) runAsync(t *testing.T) (context.CancelFunc, chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	return cancel, errc
}

func stopRunner(t *testing.T, cancel context.CancelFunc, errc chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有在关停后返回")
	}
}

func TestClaimLongPollPicksUpTaskWithoutWaitingForPollInterval(t *testing.T) {
	f := longPollFixture(t, 10*time.Second)
	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "ready", 5*time.Second)
	waitState(t, func() bool { return count(f.fc.Ops(), "claim") >= 1 }, "第一次认领已发出")
	start := time.Now()
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-lp-1", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	ev := waitEvent(t, f.events, "task_started", 5*time.Second)
	if ev.TaskID != "t-lp-1" {
		t.Fatalf("领到的任务不对：%+v", ev)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("长轮询下任务入队后应立刻被领走，实际等了 %s（轮询间隔 %s）", d, f.cfg.PollInterval)
	}
	for _, c := range f.fc.Calls() {
		if c.Op == "claim" && !strings.Contains(string(c.Body), `"wait_ms":10000`) {
			t.Errorf("认领请求应带 wait_ms：%s", c.Body)
		}
	}
	stopRunner(t, cancel, errc)
}

// 长轮询把认领请求挂在控制面上：心跳节拍这些主循环的事不能被它挡住。
func TestClaimLongPollDoesNotBlockHeartbeat(t *testing.T) {
	f := longPollFixture(t, 10*time.Second)
	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "ready", 5*time.Second)
	waitState(t, func() bool { return count(f.fc.Ops(), "claim") >= 1 }, "第一次认领已发出")
	// 假控制面的心跳节拍是 1 秒：认领一直挂着，节拍心跳照发（启动报到 1 次 + 之后至少 1 次）
	waitState(t, func() bool {
		n := 0
		for _, c := range f.fc.Calls() {
			if c.Op == "heartbeat" && strings.Contains(string(c.Body), `"task_id":null`) {
				n++
			}
		}
		return n >= 2
	}, "长轮询期间的节拍心跳")
	if n := count(f.fc.Ops(), "claim"); n != 1 {
		t.Errorf("没有任务时应当只有一次挂着的认领，实际 %d 次", n)
	}
	stopRunner(t, cancel, errc)
}

// 控制面不支持长轮询（空应答不带 claim_wait_ms）：退回按轮询间隔认领，不会贴着控制面连发。
func TestClaimLongPollFallsBackToPollIntervalOnOldControlPlane(t *testing.T) {
	f := newFixture(t)
	f.cfg.PollInterval, f.cfg.ClaimWait = 300*time.Millisecond, 10*time.Second
	f.rebuild(f.fc.Ticket())
	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "ready", 5*time.Second)
	time.Sleep(time.Second)
	if n := count(f.fc.Ops(), "claim"); n > 6 {
		t.Errorf("旧控制面下应按轮询间隔（300ms）认领，1 秒内实际 %d 次", n)
	}
	stopRunner(t, cancel, errc)
}

// 长轮询等满了仍然没有任务：隔一小会儿就再发一次，不退回轮询间隔。
func TestClaimLongPollReissuesAfterFullWait(t *testing.T) {
	f := longPollFixture(t, 200*time.Millisecond)
	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "ready", 5*time.Second)
	time.Sleep(time.Second)
	if n := count(f.fc.Ops(), "claim"); n < 3 {
		t.Errorf("等满 200ms 后应接着再发，1 秒内实际 %d 次", n)
	}
	stopRunner(t, cancel, errc)
}

// 认领挂着的时候任务结束、槽位空出：在途的认领不打断（它可能刚好领到了任务，掐断会让那个任务白白等到租约过期），
// 入队的新任务就由它领走。
func TestSlotFreedWhileClaimInFlightKeepsClaim(t *testing.T) {
	f := longPollFixture(t, 10*time.Second)
	f.cfg.MaxConcurrent, f.cfg.Executors["stub.block2"] = 2, "x"
	blockA, blockB := make(chan struct{}), make(chan struct{})
	defer close(blockB)
	execs := map[string]executor.Executor{
		"stub.block":  &stubExec{typ: "stub.block", block: blockA},
		"stub.block2": &stubExec{typ: "stub.block2", block: blockB},
	}
	f.r = f.build(func() (string, error) { return f.fc.Ticket(), nil }, execs, f.client)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-a", Type: "stub.block", Payload: map[string]any{"type": "stub.block"}})
	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "task_started", 5*time.Second)
	waitState(t, func() bool { return count(f.fc.Ops(), "claim") >= 2 }, "第二个空槽的认领已挂起")
	// 此刻共两次认领：一次领走了 t-a，另一次挂着等任务（t-a 占着一个槽）
	before := count(f.fc.Ops(), "claim")
	close(blockA) // t-a 结束 → 槽位空出；此刻认领还挂在控制面上
	if done := waitEvent(t, f.events, "task_finished", 5*time.Second); done.TaskID != "t-a" {
		t.Fatalf("结束的任务不对：%+v", done)
	}
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-b", Type: "stub.block2", Payload: map[string]any{"type": "stub.block2"}})
	if ev := waitEvent(t, f.events, "task_started", 5*time.Second); ev.TaskID != "t-b" {
		t.Fatalf("新任务没被领走：%+v", ev)
	}
	// 这一轮领到 t-b 后接着为剩下的那个空槽再发一次认领。等那一次也挂上了再数（t-b 占一个槽，剩下的空槽上恰好挂着
	// 一次认领）：总共只比上面多一次——空出的槽位那一次。原来挂着的认领没有被掐断重发，掐断重发的话这里会多出一次
	waitState(t, func() bool { return f.fc.ClaimsWaiting() == 1 }, "剩下那个空槽的认领已挂起")
	if after := count(f.fc.Ops(), "claim"); after != before+1 {
		t.Errorf("新任务应由原来挂着的那次认领领走：之前 %d 次、之后 %d 次", before, after)
	}
	stopRunner(t, cancel, errc)
}

// 任务级心跳如实报工位还有没有空槽：并发 2、在跑 1 个 → available=true（控制面认领前先看这个标志）；
// 并发 1 → false；不知道槽数（只跑这一个任务的调用方）→ false。
func TestTaskHeartbeatReportsFreeSlots(t *testing.T) {
	cases := []struct {
		slots int
		want  string
	}{{2, `"available":true`}, {1, `"available":false`}}
	for _, c := range cases {
		t.Run(fmt.Sprint(c.slots), func(t *testing.T) {
			f := newFixture(t)
			f.cfg.MaxConcurrent = c.slots
			never := make(chan struct{})
			defer close(never)
			execs := map[string]executor.Executor{"stub.block": &stubExec{typ: "stub.block", block: never}}
			f.r = f.build(func() (string, error) { return f.fc.Ticket(), nil }, execs, f.client)
			f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-slots", Type: "stub.block", Payload: map[string]any{"type": "stub.block"}})
			cancel, errc := f.runAsync(t)
			defer cancel()
			waitEvent(t, f.events, "task_started", 5*time.Second)
			waitState(t, func() bool {
				for _, call := range f.fc.Calls() {
					if call.Op == "heartbeat" && strings.Contains(string(call.Body), `"task_id":"t-slots"`) {
						return strings.Contains(string(call.Body), c.want)
					}
				}
				return false
			}, "任务级心跳带 "+c.want)
			stopRunner(t, cancel, errc)
		})
	}
}
