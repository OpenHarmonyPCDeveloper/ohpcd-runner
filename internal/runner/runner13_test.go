// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package runner

// 协议 1.3 的主循环用例：身份通道（第二部分）、身份记录里的控制面地址（第三部分）、authLost 的并发与重新登记的原因、
// 任务结束后的续期（第五部分第 9 项）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/identchan"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

const (
	oldWorkerToken = "placeholder-old-worker-token-0001"
	oldControl     = "https://old-control.example"
)

// build13 用给定的身份存储、票据来源、标准错误出口与执行器组装 Runner（事件照旧收进 f.events）。
func build13(t *testing.T, f *fixture, store secrets.Store, ticket func() (string, error), stderr io.Writer, execs map[string]executor.Executor) *Runner {
	t.Helper()
	r, err := New(Options{
		Cfg: f.cfg, Store: store, Backend: f.backend, Client: f.client, Executors: execs,
		Log: logx.New(f.logs, logx.Warn, nil), Ticket: ticket, OnEvent: func(e Event) { f.events <- e },
		Drain: 2 * time.Second, Stderr: stderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// validIdentity 造一份身份：令牌还很久才过期、登记指纹与现在的配置一致；工位编号、令牌、控制面地址按参数来。
func (f *fixture) validIdentity(workerID, token, endpoint string) *secrets.Identity {
	return &secrets.Identity{
		WorkerID: workerID, TenantID: "tenant-test", WorkerToken: token,
		ExpiresAt: time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339), HeartbeatIntervalSec: 1,
		Hostname: f.cfg.Hostname, IsolationLevel: isolation.Workspace, Version: protocol.Version13,
		RegisteredAt: time.Now().UTC().Format(time.RFC3339), RegFingerprint: f.r.fingerprint(), ControlEndpoint: endpoint,
	}
}

// drainEvents 把缓冲里的事件都取出来。
func drainEvents(events chan Event) []Event {
	var out []Event
	for {
		select {
		case e := <-events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func countEvents(list []Event, name string) int {
	n := 0
	for _, e := range list {
		if e.Event == name {
			n++
		}
	}
	return n
}

// waitEventOrRun 等到指定的事件；Run 先返回了就带着它的结论报错。
func waitEventOrRun(t *testing.T, events chan Event, errc <-chan error, want string) Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-events:
			if e.Event == want {
				return e
			}
		case err := <-errc:
			t.Fatalf("Run 先返回了（%v），没有等到事件 %s", err, want)
		case <-deadline:
			t.Fatalf("等不到事件 %s", want)
		}
	}
}

// tokenOfOp：控制面第一次收到 op 这个操作时请求带的令牌（去掉「Bearer 」）；还没收到过返回空串。
func tokenOfOp(f *fixture, op string) string {
	for _, c := range f.fc.Calls() {
		if c.Op == op {
			return strings.TrimPrefix(c.Auth, "Bearer ")
		}
	}
	return ""
}

// waitTokenOfOp 等到控制面第一次收到 op 这个操作，返回它出示的令牌。
// 任务运行期间实际出示的令牌要从这里取：任务可能结束得很快，等测试去看的时候工位令牌也许已经换过了。
func waitTokenOfOp(t *testing.T, f *fixture, op string) string {
	t.Helper()
	var token string
	waitState(t, func() bool { token = tokenOfOp(f, op); return token != "" }, "控制面收到 "+op+" 调用")
	return token
}

// startRun 在后台跑主循环；返回的函数关停它并等它返回。
func (f *fixture) startRun(t *testing.T) func() error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	return func() error {
		cancel()
		select {
		case err := <-errc:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Run 没有在关停后返回")
			return nil
		}
	}
}

// filesUnder 列出目录下的全部文件（相对路径）。
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// fileContains：目录下的文件里有没有哪个含有 text。
func fileContains(t *testing.T, dir, text string) string {
	t.Helper()
	for _, p := range filesUnder(t, dir) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), text) {
			return p
		}
	}
	return ""
}

// tokenSeen：控制面收到的请求里有没有带着这枚令牌的（注册请求不带令牌，不算）。
func tokenSeen(f *fixture, token string) bool {
	for _, c := range f.fc.Calls() {
		if c.Op != "register" && c.Auth == "Bearer "+token {
			return true
		}
	}
	return false
}

/* ───────── 身份通道（Runner 这一头） ───────── */

// fakeApp 是测试里的假工位应用：在身份通道的另一头按报文表应答，并记下收到的每个操作。
type fakeApp struct {
	mu     sync.Mutex
	ops    []string
	id     *secrets.Identity // load 交出的身份（nil = 没有）
	ticket *string           // ticket 交出的票据（nil = 不给票据）
}

func newFakeApp(ticket string) *fakeApp { return &fakeApp{ticket: &ticket} }

// serve 在 b 这一头一直应答，直到对端关闭。
func (a *fakeApp) serve(b identchan.Wire) {
	go func() {
		br := bufio.NewReader(b)
		enc := json.NewEncoder(b)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			var req struct {
				ID       int               `json:"id"`
				Op       string            `json:"op"`
				Identity *secrets.Identity `json:"identity"`
			}
			if json.Unmarshal([]byte(line), &req) != nil {
				return
			}
			a.mu.Lock()
			a.ops = append(a.ops, req.Op)
			id, ticket := a.id, a.ticket
			a.mu.Unlock()
			resp := map[string]any{"id": req.ID, "ok": true}
			switch req.Op {
			case identchan.OpLoad:
				resp["identity"] = id
			case identchan.OpSave:
				a.mu.Lock()
				a.id = req.Identity
				a.mu.Unlock()
			case identchan.OpClear:
				a.mu.Lock()
				a.id = nil
				a.mu.Unlock()
			case identchan.OpTicket:
				resp["ticket"] = ticket
			default:
				resp["ok"], resp["error"] = false, "不认识的操作 "+req.Op
			}
			if err := enc.Encode(resp); err != nil {
				return
			}
		}
	}()
}

func (a *fakeApp) count(op string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, o := range a.ops {
		if o == op {
			n++
		}
	}
	return n
}

func (a *fakeApp) identity() *secrets.Identity {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.id
}

// channelFixture 把夹具接上身份通道：Runner 这一头的存储实现 secrets.Store，票据也经通道向工位应用要。
// 返回工位应用那一端——测试把它关掉就是「工位应用退出、通道断开」。
func channelFixture(t *testing.T, f *fixture, app *fakeApp, execs map[string]executor.Executor) (*identchan.Store, identchan.Wire) {
	t.Helper()
	runnerSide, appSide := identchan.NewPipe()
	store := identchan.Wrap(runnerSide)
	app.serve(appSide)
	f.r = build13(t, f, store, store.Ticket, nil, execs)
	t.Cleanup(func() { _ = appSide.Close() })
	return store, appSide
}

// 身份通道断开、手上没有任务：不再认领新任务（断开之后到达的任务不会被开始），以「身份通道断开」退出（退出码 6）。
func TestChannelBrokenStopsClaimingAndExits(t *testing.T) {
	f := newFixture(t)
	store, peer := channelFixture(t, f, newFakeApp(f.fc.Ticket()), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	_ = peer.Close() // 工位应用退出
	waitState(t, store.Broken, "Runner 发现身份通道已断开")
	// 这一类事件不带 --events 也写（Always）：宿主应用的状态接口读得到
	if e := waitEvent(t, f.events, "identity_channel_closed", 5*time.Second); !e.Always {
		t.Error("identity_channel_closed 要带 Always")
	}
	// 断开之后到达控制面的任务：认领到了也不开始（它会在租约到期后由控制面收回）
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-after-break", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	select {
	case err := <-errc:
		if !errors.Is(err, ErrIdentityChannel) {
			t.Fatalf("应以「身份通道断开」退出，实际 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("通道断开、手上没有任务时 Run 应当退出")
	}
	for _, e := range drainEvents(f.events) {
		if e.Event == "task_started" {
			t.Errorf("通道断开之后不该开始任务：%+v", e)
		}
	}
	if count(f.fc.Ops(), "start") != 0 {
		t.Errorf("通道断开之后不该向控制面开始任何任务，实际：%v", f.fc.Ops())
	}
	if !strings.Contains(f.logs.String(), "身份通道已断开") {
		t.Errorf("日志里应有说明：%s", f.logs.String())
	}
}

// diagOnFailure：这个用例失败时把排查要用的东西记下来——控制面收到的操作、收到的事件、Runner 的日志。
// 任务迟迟不开始时分不清是「通道没答」「控制面没给任务」还是「别的卡住了」，有这些才看得出是哪一种。
func (f *fixture) diagOnFailure(t *testing.T) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		var names []string
		for _, e := range drainEvents(f.events) {
			names = append(names, e.Event)
		}
		t.Logf("失败时的诊断：控制面收到的操作：%v", f.fc.Ops())
		t.Logf("失败时的诊断：收到的事件：%v", names)
		t.Logf("失败时的诊断：Runner 的日志：\n%s", f.logs.String())
	})
}

// 身份通道断开时手上有任务：不再认领新任务，手上的任务照常跑完并上报，然后才退出。
func TestChannelBrokenFinishesRunningTaskBeforeExit(t *testing.T) {
	f := newFixture(t)
	f.diagOnFailure(t)
	block := make(chan struct{})
	execs := map[string]executor.Executor{"stub.block": &stubExec{typ: "stub.block", block: block}}
	store, peer := channelFixture(t, f, newFakeApp(f.fc.Ticket()), execs)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-inhand", Type: "stub.block", Payload: map[string]any{"type": "stub.block"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEventOrRun(t, f.events, errc, "task_started")
	_ = peer.Close()
	waitState(t, store.Broken, "Runner 发现身份通道已断开")
	waitEvent(t, f.events, "identity_channel_closed", 5*time.Second)
	select {
	case err := <-errc:
		t.Fatalf("手上的任务还没结束就退出了：%v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(block) // 手上的任务继续
	if done := waitEvent(t, f.events, "task_finished", 5*time.Second); done.Outcome != "reported" {
		t.Errorf("手上的任务应照常上报，实际 %+v", done)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrIdentityChannel) {
			t.Fatalf("任务上报之后应以「身份通道断开」退出，实际 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("任务上报之后 Run 应当退出")
	}
	if st := f.fc.State("t-inhand"); st == nil || st.Result == nil {
		t.Errorf("控制面应收到这个任务的结果：%+v", st)
	}
}

// 通道模式不读状态目录里旧的身份文件（那是从前文件模式留下的）：经通道要票据重新登记；
// 旧文件原样不动（也不改名留底），状态目录里没有任何文件含有现在的工位令牌。
func TestChannelModeIgnoresWorkerFileAndWritesNoToken(t *testing.T) {
	f := newFixture(t)
	state := filepath.Join(t.TempDir(), "state")
	f.cfg.StateDir = state
	oldPath := filepath.Join(state, "worker.json")
	oldFile := &secrets.FileStore{Path: oldPath}
	if err := oldFile.Save(f.validIdentity("wk-old", oldWorkerToken, protocol.EndpointOf(f.cfg.BaseURL))); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	app := newFakeApp(f.fc.Ticket())
	channelFixture(t, f, app, nil)
	stop := f.startRun(t)
	waitEvent(t, f.events, "ready", 5*time.Second)
	if n := len(f.fc.Registers()); n != 1 {
		t.Errorf("通道模式下不该用旧文件里的身份，应经通道要票据登记一次，实际登记 %d 次", n)
	}
	if app.count(identchan.OpTicket) != 1 {
		t.Errorf("应向工位应用要过一次票据，实际 %d 次", app.count(identchan.OpTicket))
	}
	if tokenSeen(f, oldWorkerToken) {
		t.Error("旧身份文件里的令牌不该被发给控制面")
	}
	if after, err := os.ReadFile(oldPath); err != nil || string(after) != string(before) {
		t.Errorf("通道模式下 Runner 不该动状态目录里的旧身份文件（内容变了或读不出来），err=%v", err)
	}
	if _, err := os.Stat(oldPath + secrets.PrevSuffix); !os.IsNotExist(err) {
		t.Error("通道模式不该把旧文件改名留底（Runner 不动状态目录里的身份文件）")
	}
	if saved := app.identity(); saved == nil || saved.WorkerToken == "" {
		t.Fatalf("新身份应经通道保存在工位应用那一头，实际 %+v", saved)
	} else if p := fileContains(t, state, saved.WorkerToken); p != "" {
		t.Errorf("通道模式下工位令牌不该写到盘上，%s 里有它", p)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

/* ───────── 身份记录里的控制面地址 ───────── */

// 文件模式，控制面地址变了：保存的身份不加载（旧令牌不发给新的控制面），身份文件改名留底，用票据重新登记，
// 新身份里记着现在的地址；原因写进日志与标准错误。
func TestEndpointChangeReregistersAndSetsOldIdentityAside(t *testing.T) {
	f := newFixture(t)
	state := filepath.Join(t.TempDir(), "state")
	fs := &secrets.FileStore{Path: filepath.Join(state, "worker.json")}
	if err := fs.Save(f.validIdentity("wk-old", oldWorkerToken, oldControl)); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	f.r = build13(t, f, fs, func() (string, error) { return f.fc.Ticket(), nil }, &stderr, f.execs)
	stop := f.startRun(t)
	waitEvent(t, f.events, "ready", 5*time.Second)
	if n := len(f.fc.Registers()); n != 1 {
		t.Errorf("控制面地址变了应重新登记一次，实际 %d 次", n)
	}
	cur, err := fs.Load()
	if err != nil || cur == nil || cur.WorkerID == "wk-old" || cur.ControlEndpoint != protocol.EndpointOf(f.cfg.BaseURL) {
		t.Errorf("身份文件里应是新控制面登记的身份并记下它的地址，实际 %+v %v", cur, err)
	}
	prev, err := (&secrets.FileStore{Path: fs.Path + secrets.PrevSuffix}).Load()
	if err != nil || prev == nil || prev.WorkerID != "wk-old" || prev.WorkerToken != oldWorkerToken {
		t.Errorf("旧身份应改名留底在 worker.json.prev，实际 %+v %v", prev, err)
	}
	if tokenSeen(f, oldWorkerToken) {
		t.Error("原来那个控制面签发的令牌不该被发给新的控制面")
	}
	for _, text := range []string{f.logs.String(), stderr.String()} {
		if !strings.Contains(text, "需要重新登记工位") || !strings.Contains(text, "控制面地址变了") || !strings.Contains(text, oldControl) {
			t.Errorf("应写明重新登记的原因（控制面地址变了，原来是 %s），实际：%q", oldControl, text)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 地址比较要宽松：只差大小写、只差末尾斜杠、只差缺省端口，都是同一个地址，保存的身份照常使用、不重新登记；
// 主机或端口确实不同才是地址变了。
func TestControlAddressComparedLoosely(t *testing.T) {
	f := newFixture(t)
	u, err := url.Parse(f.cfg.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		stored  string // 身份记录里登记时的控制面地址
		now     string // 现在配置的控制面地址
		changed bool
	}{
		{"只差大小写", "HTTP://" + strings.ToUpper(u.Host) + "/", f.cfg.BaseURL, false},
		{"只差末尾斜杠", f.cfg.BaseURL, f.cfg.BaseURL + "/", false},
		{"只差缺省端口", "http://127.0.0.1:80/", "http://127.0.0.1", false},
		{"主机确实不同", "http://127.0.0.2:80/", "http://127.0.0.1", true},
		{"端口确实不同", "http://127.0.0.1:81/", "http://127.0.0.1:80", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f.cfg.BaseURL = c.now
			f.store.Save(f.validIdentity("wk-0", f.fc.WorkerToken(), c.stored))
			ok, reason := f.r.NeedsRegister()
			if ok != c.changed {
				t.Fatalf("地址%s应判为%s（需要重新登记 = %v），实际 NeedRegister=%v（%s）", c.stored+" → "+c.now,
					map[bool]string{true: "变了", false: "没变"}[c.changed], c.changed, ok, reason)
			}
			if c.changed != strings.Contains(reason, "控制面地址") {
				t.Errorf("地址变了时原因应点明是控制面地址，实际 %q", reason)
			}
			if c.changed {
				return
			}
			// 没变：直接使用保存的身份，不登记、不要票据
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := f.r.ensureIdentity(ctx); err != nil || f.r.token() != f.fc.WorkerToken() {
				t.Errorf("同一个地址应直接使用保存的身份，实际 err=%v", err)
			}
		})
	}
}

// 端到端：身份记录里的地址与现在的只差写法（大小写、末尾斜杠）时，启动后不重新登记，照常用保存的令牌。
func TestSameControlAddressDifferentSpellingIsReused(t *testing.T) {
	f := newFixture(t)
	same := f.cfg.BaseURL + "/"
	f.store.Save(f.validIdentity("wk-0", f.fc.WorkerToken(), "HTTP"+strings.TrimPrefix(same, "http")))
	stop := f.startRun(t)
	waitEvent(t, f.events, "ready", 5*time.Second)
	if n := len(f.fc.Registers()); n != 0 {
		t.Errorf("只是写法不同的同一个地址不该重新登记，实际登记 %d 次", n)
	}
	token := f.fc.WorkerToken()
	// ready 先于启动报到现在发出，带令牌的报到请求要稍后才到控制面
	waitState(t, func() bool { return tokenSeen(f, token) }, "启动报到带着保存的令牌")
	if n := len(f.fc.Registers()); n != 0 {
		t.Errorf("只是写法不同的同一个地址不该重新登记，实际登记 %d 次", n)
	}
	if strings.Contains(f.logs.String(), "需要重新登记工位") {
		t.Errorf("不该写重新登记的原因：%s", f.logs.String())
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 端到端：控制面的端口变了——保存的身份不再使用，用票据重新登记；旧令牌一次都不发给新的控制面。
func TestControlPortChangeReregisters(t *testing.T) {
	f := newFixture(t)
	changed, err := url.Parse(f.cfg.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	changed.Host = "127.0.0.1:1" // 与现在的地址只差端口
	f.store.Save(f.validIdentity("wk-0", oldWorkerToken, protocol.EndpointOf(changed.String())))
	stop := f.startRun(t)
	waitEvent(t, f.events, "ready", 5*time.Second)
	if n := len(f.fc.Registers()); n != 1 {
		t.Errorf("端口变了应重新登记一次，实际 %d 次", n)
	}
	if tokenSeen(f, oldWorkerToken) {
		t.Error("原来那个地址的控制面签发的令牌不该被发出去")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 旧的身份记录没有控制面地址这一项：按「不一致」处理——有票据就重新登记（新记录带上地址，原因写进日志与标准错误），
// 没有票据就要求票据，不去使用那份旧身份。
func TestOldRecordWithoutControlAddressReregisters(t *testing.T) {
	f := newFixture(t)
	f.store.Save(f.validIdentity("wk-0", oldWorkerToken, ""))
	if ok, reason := f.r.NeedsRegister(); !ok || !strings.Contains(reason, "没有记录") {
		t.Fatalf("没有控制面地址的旧记录应判为需要重新登记并说明「没有记录」，实际 %v %q", ok, reason)
	}
	var stderr bytes.Buffer
	f.r = build13(t, f, f.store, func() (string, error) { return f.fc.Ticket(), nil }, &stderr, f.execs)
	stop := f.startRun(t)
	waitEvent(t, f.events, "ready", 5*time.Second)
	if n := len(f.fc.Registers()); n != 1 {
		t.Errorf("有票据时应重新登记一次，实际 %d 次", n)
	}
	if cur, _ := f.store.Load(); cur == nil || cur.WorkerToken == oldWorkerToken || cur.ControlEndpoint != protocol.EndpointOf(f.cfg.BaseURL) {
		t.Errorf("新身份应带现在的控制面地址，实际 %+v", cur)
	}
	for _, text := range []string{f.logs.String(), stderr.String()} {
		if !strings.Contains(text, "需要重新登记工位") || !strings.Contains(text, "没有记录") {
			t.Errorf("应写明重新登记的原因（旧记录没有控制面地址），实际：%q", text)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if tokenSeen(f, oldWorkerToken) {
		t.Error("没有控制面地址的旧身份不该被使用")
	}

	// 没有票据：需要票据（退出码 5）
	f2 := newFixture(t)
	f2.store.Save(f2.validIdentity("wk-0", oldWorkerToken, ""))
	f2.rebuild("")
	if err := f2.runOnce(t); !errors.Is(err, ErrNeedTicket) {
		t.Fatalf("没有票据时应是 ErrNeedTicket，实际 %v", err)
	}
	if tokenSeen(f2, oldWorkerToken) {
		t.Error("没有票据时也不该使用没有控制面地址的旧身份")
	}
}

// 通道模式下控制面地址变了：不使用通道里取出的身份，也不调用 clear（那是原来那个控制面的身份，留在工位应用里不动），
// 向工位应用要票据重新登记，新身份经通道保存。工位应用不给票据时要求票据，同样不调用 clear。
func TestChannelModeEndpointChangeRequestsTicketWithoutClear(t *testing.T) {
	for _, ticketed := range []bool{true, false} {
		name := "没有票据"
		if ticketed {
			name = "有票据"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ticket := ""
			if ticketed {
				ticket = f.fc.Ticket()
			}
			app := newFakeApp(ticket)
			app.id = f.validIdentity("wk-old", oldWorkerToken, oldControl)
			var stderr bytes.Buffer
			runnerSide, appSide := identchan.NewPipe()
			store := identchan.Wrap(runnerSide)
			app.serve(appSide)
			f.r = build13(t, f, store, store.Ticket, &stderr, f.execs)
			t.Cleanup(func() { _ = appSide.Close() })
			if ticketed {
				stop := f.startRun(t)
				waitEvent(t, f.events, "ready", 5*time.Second)
				if n := len(f.fc.Registers()); n != 1 {
					t.Errorf("应经通道要票据重新登记一次，实际 %d 次", n)
				}
				if saved := app.identity(); saved == nil || saved.WorkerToken == oldWorkerToken || saved.ControlEndpoint != protocol.EndpointOf(f.cfg.BaseURL) {
					t.Errorf("新身份应经通道保存并带现在的控制面地址，实际 %+v", saved)
				}
				if err := stop(); err != nil {
					t.Fatal(err)
				}
			} else if err := f.runOnce(t); !errors.Is(err, ErrNeedTicket) {
				t.Fatalf("工位应用不给票据时应是 ErrNeedTicket，实际 %v", err)
			}
			if app.count(identchan.OpClear) != 0 {
				t.Error("通道模式下控制面地址变了也不该调用 clear")
			}
			if app.count(identchan.OpTicket) != 1 {
				t.Errorf("应向工位应用要过一次票据，实际 %d 次", app.count(identchan.OpTicket))
			}
			if !ticketed && (app.identity() == nil || app.identity().WorkerToken != oldWorkerToken) {
				t.Error("原来那个控制面的身份应留在工位应用里不动")
			}
			for _, text := range []string{f.logs.String(), stderr.String()} {
				if !strings.Contains(text, "控制面地址变了") {
					t.Errorf("应写明原因（控制面地址变了），实际：%q", text)
				}
			}
			if tokenSeen(f, oldWorkerToken) {
				t.Error("原来那个控制面签发的令牌不该被发给新的控制面")
			}
		})
	}
}

/* ───────── authLost：并发与原因 ───────── */

// 多处同时收到同一枚令牌的 401（心跳、认领、续期各一处）：只重新登记一次；后到的 401 不会把新登记的身份清掉；
// 之后新令牌再被拒绝时照常处理。
func TestAuthLostConcurrent401sRegisterOnce(t *testing.T) {
	f := newFixture(t)
	stop := f.startRun(t)
	waitEvent(t, f.events, "ready", 5*time.Second)
	old := f.r.token()
	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if !f.r.authLost(context.Background(), "heartbeat", "模拟：控制面拒绝了工位令牌（401，heartbeat）", old) {
				t.Error("这次 401 应被处理")
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := len(f.fc.Registers()); got != 2 {
		t.Errorf("并发的 %d 个 401 应只重新登记一次（共 2 次登记），实际 %d 次", n, got)
	}
	cur, _ := f.store.Load()
	if cur == nil || cur.WorkerToken == old || cur.WorkerToken != f.r.token() || cur.WorkerToken == "" {
		t.Errorf("重新登记得到的新身份应还在（没有被后到的 401 清掉），实际存储里 %+v", cur)
	}
	if n := countEvents(drainEvents(f.events), "auth_lost"); n != 1 {
		t.Errorf("auth_lost 事件应只发一次，实际 %d 次", n)
	}
	// 新令牌又被拒绝：照常再处理一次
	if !f.r.authLost(context.Background(), "claim", "模拟：新令牌也被拒绝", cur.WorkerToken) {
		t.Error("新令牌的 401 应被处理")
	}
	if got := len(f.fc.Registers()); got != 3 {
		t.Errorf("新令牌被拒绝应再登记一次（共 3 次），实际 %d 次", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 重新登记进行到一半时身份是空的，这时发出去的请求不带令牌。它收到的 401 等到前一次登记完成之后再处理时，
// 不能把刚登记好的新身份当成丢失再清掉、再登记一次：一次性票据已经被前一次用掉，再登记只会因为没有票据而退出。
// 做法是拿到锁之后先看现在的身份——已经不是「没有身份」了，就不动它。
func TestAuthLostWithoutTokenWhileReregisteringKeepsNewIdentity(t *testing.T) {
	f := newFixture(t)
	stop := f.startRun(t)
	waitEvent(t, f.events, "ready", 5*time.Second)
	regs := len(f.fc.Registers())
	old := f.r.token()

	// 模拟一次进行中的重新登记：它持有 reregMu，并且已经把身份清掉
	f.r.reregMu.Lock()
	f.r.setIdentity(nil)
	handled := make(chan bool, 1)
	go func() {
		handled <- f.r.authLost(context.Background(), "heartbeat", "模拟：不带令牌的请求收到 401", "")
	}()
	// 上面那个调用在等锁；这次重新登记这时完成（登记本身不经过 reregMu）
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.r.register(ctx); err != nil {
		f.r.reregMu.Unlock()
		t.Fatal(err)
	}
	fresh := f.r.token()
	f.r.reregMu.Unlock()
	if fresh == "" || fresh == old {
		t.Fatalf("重新登记应换一枚新的工位令牌")
	}
	if !<-handled {
		t.Error("不带令牌的请求收到的 401 也算已处理")
	}
	time.Sleep(100 * time.Millisecond) // 主循环里可能也有一个同样在等锁的调用，给它时间走完
	if got := f.r.token(); got != fresh {
		state := "是另一枚令牌"
		if got == "" {
			state = "被清掉了"
		}
		t.Errorf("新登记的身份应保留（手里的令牌应是刚登记的那一枚），实际%s", state)
	}
	if got := len(f.fc.Registers()); got != regs+1 {
		t.Errorf("不应再登记一次（共 %d 次），实际 %d 次", regs+1, got)
	}
	if n := countEvents(drainEvents(f.events), "auth_lost"); n != 0 {
		t.Errorf("这一轮不应发出 auth_lost 事件，实际 %d 次", n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 任何重新登记都把原因写进日志与标准错误：401（清身份重新登记）、续期链到了上限、没有票据而停止。
func TestReregisterReasonGoesToLogAndStderr(t *testing.T) {
	f := newFixture(t)
	var stderr bytes.Buffer
	f.r = build13(t, f, f.store, func() (string, error) { return f.fc.Ticket(), nil }, &stderr, f.execs)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	f.fc.SetOnce("claim", 401)
	waitEvent(t, f.events, "registered", 5*time.Second)
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{f.logs.String(), stderr.String()} {
		if !strings.Contains(text, "需要重新登记工位") || !strings.Contains(text, "控制面拒绝了工位令牌") || !strings.Contains(text, "claim") {
			t.Errorf("应写明重新登记的原因（控制面在 claim 这一步拒绝了工位令牌），实际：%q", text)
		}
	}

	// 续期链到了上限：原因点明是它
	f2 := newFixture(t)
	f2.shortTokens()
	var stderr2 bytes.Buffer
	f2.fc.Configure(func(s *fakecontrol.Server) {
		s.FailCode = map[string]string{"renew": protocol.CodeLineageExpired}
		s.Once["renew"] = 401
	})
	f2.storedIdentity(t, 2*time.Hour, 6*3600)
	f2.r = build13(t, f2, f2.store, func() (string, error) { return f2.fc.Ticket(), nil }, &stderr2, f2.execs)
	stop := f2.startRun(t)
	waitEvent(t, f2.events, "registered", 5*time.Second)
	for _, text := range []string{f2.logs.String(), stderr2.String()} {
		if !strings.Contains(text, "需要重新登记工位") || !strings.Contains(text, "续期链到了上限") {
			t.Errorf("续期链到上限时应写明这个原因，实际：%q", text)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// r.fatal 的读写都在锁里：读取与「重新登记失败时写入」并发时不出现数据竞争（用 -race 运行时能查出来）。
func TestFatalReadWhileItIsWritten(t *testing.T) {
	f := newFixture(t)
	// 启动后票据用完、令牌又被拒：重新登记失败，Run 在锁里写下致命错误并退出
	f.r = build13(t, f, f.store, func() (string, error) { return "", nil }, nil, f.execs)
	f.store.Save(f.validIdentity("wk-0", f.fc.WorkerToken(), protocol.EndpointOf(f.cfg.BaseURL)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	f.fc.SetOnce("claim", 401)
	stopReaders := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				_ = f.r.fatalErr()
			}
		}()
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrNeedTicket) {
			t.Errorf("应是 ErrNeedTicket，实际 %v", err)
		}
		if f.r.fatalErr() == nil {
			t.Error("致命错误应能读到")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有退出")
	}
	close(stopReaders)
	wg.Wait()
}

/* ───────── 任务结束后的续期 ───────── */

// stepExec 是「启动过作业步骤」的替身执行器：经任务层交给它的后端启动一个不存在的程序（起不来也算启动过——
// 任务层在调用后端时就记下了），然后照常交回成功的结果。
func stepExec() *stubExec {
	return &stubExec{typ: "stub.step", fn: func(c *executor.Context) (*executor.Outcome, error) {
		_, _ = c.Backend.Run(c.Ctx, c.Dir, isolation.RunSpec{Command: []string{"/nonexistent/ohpcd-not-a-program"}, Cwd: c.Dir.Host, Timeout: time.Second})
		return &executor.Outcome{Result: map[string]any{"ok": true}}, nil
	}}
}

func stepFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.cfg.Executors["stub.step"] = "x"
	f.r = build13(t, f, f.store, func() (string, error) { return f.fc.Ticket(), nil }, nil, map[string]executor.Executor{"stub.step": stepExec()})
	return f
}

func enqueueStep(f *fixture, id string) {
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: id, Type: "stub.step", Payload: map[string]any{"type": "stub.step"}})
}

// 执行过作业步骤的任务结束之后续期一次：用旧令牌换到新令牌并保存，之后切换到新令牌。
func TestRenewAfterTaskThatRanSteps(t *testing.T) {
	f := stepFixture(t)
	enqueueStep(f, "t-renew-1")
	stop := f.startRun(t)
	waitEvent(t, f.events, "task_started", 5*time.Second)
	// 任务运行期间实际出示的令牌：控制面收到 start 这一次调用时用的那枚
	old := waitTokenOfOp(t, f, "start")
	waitEvent(t, f.events, "task_finished", 5*time.Second)
	// 续期事件在保存身份、切换令牌之后才发出，替身控制面记下续期请求在先：等到事件再断言。
	// 请求刚记下就去看，机器负载高时 Runner 还没处理完应答，会把正确的续期误判成没有续期
	if renewed := waitEvent(t, f.events, "token_renewed", 5*time.Second); renewed.ExpiresAt == "" {
		t.Errorf("token_renewed 事件应带新的到期时间，实际 %+v", renewed)
	}
	if n := count(f.fc.Ops(), "renew"); n != 1 {
		t.Errorf("任务结束后应续期一次，实际 %d 次", n)
	}
	for _, c := range f.fc.Calls() {
		if c.Op == "renew" && c.Auth != "Bearer "+old {
			t.Errorf("续期应出示任务运行期间用的那枚令牌，实际 %q", c.Auth)
		}
	}
	id, _ := f.store.Load()
	if id == nil || id.WorkerToken == old || id.WorkerToken != f.r.token() {
		t.Errorf("保存的身份应换成新令牌并已切换，实际存储里的令牌是否仍是旧的 = %v", id != nil && id.WorkerToken == old)
	}
	// 结果在续期之前就已经交给控制面
	if st := f.fc.State("t-renew-1"); st == nil || st.Result == nil {
		t.Errorf("任务结果应已上报：%+v", st)
	}
	time.Sleep(150 * time.Millisecond)
	if n := count(f.fc.Ops(), "renew"); n != 1 {
		t.Errorf("一个任务结束只续期一次，实际 %d 次", n)
	}
	if n := countEvents(drainEvents(f.events), "token_renewed"); n != 0 {
		t.Errorf("一个任务结束只发一次 token_renewed 事件，实际又发了 %d 次", n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 没有执行过作业步骤的任务（替身执行器直接交回结果）结束之后不续期。
func TestNoRenewAfterTaskWithoutSteps(t *testing.T) {
	f := newFixture(t)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-plain", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	stop := f.startRun(t)
	waitEvent(t, f.events, "task_finished", 5*time.Second)
	time.Sleep(200 * time.Millisecond)
	if n := count(f.fc.Ops(), "renew"); n != 0 {
		t.Errorf("没有执行过作业步骤的任务不该续期，实际 %d 次", n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 续期失败不影响已经上报的结果，身份保持原样；同一个工位一分钟内最多续一次（第二个任务结束不再请求）。
func TestRenewAfterTaskFailureKeepsResultAndRateLimits(t *testing.T) {
	f := stepFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) { s.Always["renew"] = 500 })
	enqueueStep(f, "t-renew-a")
	stop := f.startRun(t)
	waitEvent(t, f.events, "task_started", 5*time.Second)
	old := waitTokenOfOp(t, f, "start")
	waitEvent(t, f.events, "task_finished", 5*time.Second)
	waitState(t, func() bool { return count(f.fc.Ops(), "renew") == 1 }, "任务结束后的续期")
	if st := f.fc.State("t-renew-a"); st == nil || st.Result == nil {
		t.Errorf("续期失败不该影响已经上报的结果：%+v", st)
	}
	if id, _ := f.store.Load(); id == nil || id.WorkerToken != old {
		t.Errorf("续期失败时身份应保持原样，实际换了令牌 = %v", id != nil && id.WorkerToken != old)
	}
	// 替身控制面记下续期请求在先，Runner 收到应答、写下日志在后：要等日志写出来再断言
	waitState(t, func() bool {
		text := f.logs.String()
		return strings.Contains(text, "控制面调用失败") && strings.Contains(text, "任务结束后的续期")
	}, "续期失败的日志")
	enqueueStep(f, "t-renew-b")
	done := waitEvent(t, f.events, "task_finished", 5*time.Second)
	if done.TaskID != "t-renew-b" {
		t.Fatalf("第二个任务应照常执行并上报，实际 %+v", done)
	}
	time.Sleep(200 * time.Millisecond)
	if n := count(f.fc.Ops(), "renew"); n != 1 {
		t.Errorf("一分钟内的第二个任务结束后不该再续期，实际共 %d 次", n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 任务结束后的续期碰上「续期链到了上限」（401）：凭票据重新登记，原因写进日志与标准错误；任务结果不受影响。
func TestRenewAfterTaskLineageExpiredReregisters(t *testing.T) {
	f := stepFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) {
		s.FailCode = map[string]string{"renew": protocol.CodeLineageExpired}
		s.Once["renew"] = 401
	})
	var stderr bytes.Buffer
	f.r = build13(t, f, f.store, func() (string, error) { return f.fc.Ticket(), nil }, &stderr, map[string]executor.Executor{"stub.step": stepExec()})
	enqueueStep(f, "t-lineage")
	stop := f.startRun(t)
	waitEvent(t, f.events, "task_finished", 5*time.Second)
	waitEvent(t, f.events, "registered", 5*time.Second)
	// 先关停并等主循环返回，再读日志缓冲：主循环还在跑的时候读，与它写日志构成数据竞争
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := len(f.fc.Registers()); n != 2 {
		t.Errorf("续期链到了上限应重新登记一次（共 2 次），实际 %d 次", n)
	}
	for _, text := range []string{f.logs.String(), stderr.String()} {
		if !strings.Contains(text, "需要重新登记工位") || !strings.Contains(text, "续期链到了上限") {
			t.Errorf("应写明原因（续期链到了上限），实际：%q", text)
		}
	}
	if st := f.fc.State("t-lineage"); st == nil || st.Result == nil {
		t.Errorf("任务结果应已上报：%+v", st)
	}
}

/* ───────── 日志脱敏表要覆盖的三类值：长期的工位令牌、任务级凭据、登记票据 ───────── */

// redactProbe：一进任务就通知测试，然后等测试放行（任务停在这里时测试去看脱敏表）。
type redactProbe struct{ entered, release chan struct{} }

func (p *redactProbe) Type() string { return "stub.redact" }

func (p *redactProbe) Run(c *executor.Context) (*executor.Outcome, error) {
	close(p.entered)
	select {
	case <-p.release:
	case <-c.Ctx.Done():
		return nil, c.Ctx.Err()
	}
	return &executor.Outcome{Result: map[string]any{"ok": true}}, nil
}

// 日志脱敏表覆盖三类值：长期的工位令牌、任务级凭据（认领应答里的、心跳换新得到的）、登记票据。
// 任务运行期间它们都登记在表里，原样写进日志也会被遮掉；任务结束后它的任务级凭据从表里移除，工位令牌与票据仍留着。
func TestRedactorCoversWorkerTokenTaskCredentialAndTicket(t *testing.T) {
	f := newFixture(t)
	rotated := &protocol.TaskCredential{Token: "placeholder-rotated-credential-0002", ExpiresAt: "2099-01-01T00:00:00Z"}
	f.fc.Configure(func(s *fakecontrol.Server) { s.IssueCredential = true; s.HeartbeatCredential = rotated })
	ticket := f.fc.Ticket()
	probe := &redactProbe{entered: make(chan struct{}), release: make(chan struct{})}
	f.execs["stub.redact"] = probe
	f.rebuild(ticket)
	red := f.r.log.Redactor()

	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-redact", Type: "stub.redact", Payload: map[string]any{"type": "stub.redact"}})
	stop := f.startRun(t)
	waitEvent(t, f.events, "task_started", 5*time.Second)
	// 长期的工位令牌：登记应答里下发的、Runner 现在手里那一枚
	worker := f.r.token()
	if worker == "" {
		t.Fatal("Runner 登记之后应持有工位令牌")
	}
	select {
	case <-probe.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("任务没有开始执行")
	}
	// 下发的第一张就是认领应答里的任务级凭据（心跳换新的排在后面；这里不去数张数，免得受心跳时序影响）
	issued := f.fc.IssuedCredentials()
	if len(issued) == 0 {
		t.Fatal("认领应答应带一张任务级凭据，实际一张也没有下发")
	}
	cred := issued[0]

	// 三类值都在表里
	for name, v := range map[string]string{"工位令牌": worker, "登记票据": ticket, "任务级凭据": cred} {
		if !red.Registered(v) {
			t.Errorf("%s应登记进日志脱敏表", name)
		}
	}
	// 认领应答里的凭据登记着两份：Runner 在应答一回来时登记的那一份，和任务开始后 task 包登记的那一份。
	// 只放下一份，另一份还在——两处登记各自独立，任何一处漏了这里都能看出来
	red.Forget(cred)
	still := red.Registered(cred)
	red.Add(cred)
	if !still {
		t.Errorf("Runner 应在认领应答一回来时就登记任务级凭据（不等任务开始）")
	}
	// 原样写进日志的三个值都被遮掉
	f.r.log.Warn("脱敏检查", "worker", worker, "ticket", ticket, "cred", cred)
	for name, v := range map[string]string{"工位令牌": worker, "登记票据": ticket, "任务级凭据": cred} {
		if strings.Contains(f.logs.String(), v) {
			t.Errorf("日志里出现了没有遮掉的%s", name)
		}
	}

	// 心跳换新得到的凭据同样登记进表里，写进日志同样被遮掉
	waitState(t, func() bool { return len(f.fc.IssuedCredentials()) >= 2 }, "心跳换新任务级凭据")
	if !red.Registered(rotated.Token) {
		t.Errorf("心跳换新得到的任务级凭据应登记进日志脱敏表")
	}
	f.r.log.Warn("脱敏检查", "cred", rotated.Token)
	if strings.Contains(f.logs.String(), rotated.Token) {
		t.Errorf("日志里出现了没有遮掉的心跳换新得到的任务级凭据")
	}
	close(probe.release)
	waitEvent(t, f.events, "task_finished", 5*time.Second)

	// 任务结束了：它的任务级凭据（两代的）从表里移除；工位令牌与票据还在
	for name, v := range map[string]string{"认领时的任务级凭据": cred, "换新后的任务级凭据": rotated.Token} {
		if red.Registered(v) {
			t.Errorf("任务结束后%s应从日志脱敏表里移除", name)
		}
	}
	for name, v := range map[string]string{"工位令牌": worker, "登记票据": ticket} {
		if !red.Registered(v) {
			t.Errorf("任务结束后%s应仍登记在日志脱敏表里", name)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// 标准输出上的事件（宿主应用读得到）里的说明文字与日志一样过脱敏。
func TestEventsAreScrubbed(t *testing.T) {
	const secret = "placeholder-secret-in-event-0003"
	var logs bytes.Buffer
	log := logx.New(&logs, logx.Warn, nil)
	log.Redactor().Add(secret)
	var got []Event
	r := &Runner{log: log, opt: Options{OnEvent: func(e Event) { got = append(got, e) }}}
	r.emit(Event{Event: "task_finished", TaskID: "t-1", Error: "出错了：" + secret, Reason: secret})
	r.emit(Event{Event: "ready"})
	if len(got) != 2 {
		t.Fatalf("应发出两个事件，实际 %d 个", len(got))
	}
	if strings.Contains(got[0].Error+got[0].Reason, secret) || !strings.Contains(got[0].Error, "***") || got[0].Reason != "***" {
		t.Errorf("事件里的说明文字应被遮掉，实际 error=%q reason=%q", got[0].Error, got[0].Reason)
	}
	if got[0].TaskID != "t-1" || got[1].Error != "" || got[1].Reason != "" {
		t.Errorf("别的字段不该被改动，实际 %+v %+v", got[0], got[1])
	}
}
