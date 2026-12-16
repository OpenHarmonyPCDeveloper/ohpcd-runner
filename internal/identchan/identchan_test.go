// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package identchan

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
)

const placeholderToken = "worker-token-PLACEHOLDER-0001"

func sample(t *testing.T) *secrets.Identity {
	t.Helper()
	return &secrets.Identity{
		WorkerID: "wk-1", TenantID: "t-1", WorkerToken: placeholderToken,
		ExpiresAt:            "2099-01-01T00:00:00Z",
		HeartbeatIntervalSec: 45, RenewBeforeSec: 3600, Hostname: "h", IsolationLevel: "degraded",
		Version: "runner-protocol/1.3", RegisteredAt: "now", RegFingerprint: "abc", ControlEndpoint: "https://control:443",
	}
}

// app 是测试里的假工位应用：在通道另一头按报文表应答，并记下收到的每个请求。
type app struct {
	mu       sync.Mutex
	id       *secrets.Identity
	ticket   *string
	loadErr  string
	got      []request
	raw      []string
	seen     chan request
	ticketed chan struct{}
}

func (a *app) handle(conn Wire, hook func(req request) (any, bool)) error {
	br := bufio.NewReader(conn)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			return fmt.Errorf("请求不是合法 JSON：%w", err)
		}
		a.mu.Lock()
		a.raw = append(a.raw, line)
		a.got = append(a.got, req)
		a.mu.Unlock()
		if a.seen != nil {
			a.seen <- req
		}
		if hook != nil {
			if out, handled := hook(req); handled {
				if out == nil {
					return nil // 对端故意不应答、关连接
				}
				if _, err := conn.Write(out.([]byte)); err != nil {
					return err
				}
				continue
			}
		}
		var resp response
		switch req.Op {
		case OpLoad:
			if a.loadErr != "" {
				resp = response{ID: req.ID, OK: false, Error: a.loadErr}
			} else {
				resp = response{ID: req.ID, OK: true, Identity: a.id}
			}
		case OpSave:
			a.id = req.Identity
			resp = response{ID: req.ID, OK: true}
		case OpClear:
			a.id = nil
			resp = response{ID: req.ID, OK: true}
		case OpTicket:
			if a.ticketed != nil {
				select {
				case <-a.ticketed:
				default:
					close(a.ticketed)
				}
			}
			resp = response{ID: req.ID, OK: true, Ticket: a.ticket}
		default:
			resp = response{ID: req.ID, OK: false, Error: "不认识的操作 " + req.Op}
		}
		b, _ := json.Marshal(resp)
		if _, err := conn.Write(append(b, '\n')); err != nil {
			return err
		}
	}
}

// startApp 在 b 这一端起一个假工位应用。
func startApp(t *testing.T, b Wire, hook func(req request) (any, bool)) *app {
	t.Helper()
	a := &app{}
	go func() { _ = a.handle(b, hook) }()
	t.Cleanup(func() { _ = b.Close() })
	return a
}

// 读、写、清除、票据四种操作都按报文表进行：请求的 op 与字段、应答带回的 id、取回的身份内容。
func TestChannelStoreRoundTrip(t *testing.T) {
	a, b := NewPipe()
	app := startApp(t, b, nil)
	s := Wrap(a)

	got, err := s.Load()
	if err != nil || got != nil {
		t.Fatalf("还没有身份时应返回 (nil, nil)：%v %v", got, err)
	}
	id := sample(t)
	if err := s.Save(id); err != nil {
		t.Fatalf("保存：%v", err)
	}
	got, err = s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkerToken != placeholderToken || got.WorkerID != "wk-1" || got.ControlEndpoint != "https://control:443" || got.RenewBeforeSec != 3600 {
		t.Errorf("取回的身份不对：%+v", got)
	}
	ticket := "ticket-PLACEHOLDER-0002"
	app.ticket = &ticket
	if tk, err := s.Ticket(); err != nil || tk != ticket {
		t.Errorf("取票据：%q %v", tk, err)
	}
	app.ticket = nil
	if tk, err := s.Ticket(); err != nil || tk != "" {
		t.Errorf("没有票据应返回空串：%q %v", tk, err)
	}
	if err := s.Clear(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load(); err != nil || got != nil {
		t.Errorf("清除后应没有身份：%v %v", got, err)
	}
	if s.Broken() {
		t.Error("正常的收发不该把通道判成断开")
	}
	// 线上的报文：操作依次是 load、save、load、ticket、ticket、clear、load；id 递增；应答带的是同一个 id
	app.mu.Lock()
	defer app.mu.Unlock()
	ops := make([]string, 0, len(app.got))
	for _, r := range app.got {
		ops = append(ops, r.Op)
	}
	if want := "load,save,load,ticket,ticket,clear,load"; strings.Join(ops, ",") != want {
		t.Errorf("操作次序不对：%v", ops)
	}
	for i, r := range app.got {
		if r.ID != i+1 {
			t.Errorf("第 %d 个请求的 id 应为 %d，实际 %d", i, i+1, r.ID)
		}
	}
	if raw := app.raw[1]; !strings.Contains(raw, `"op":"save"`) || !strings.Contains(raw, `"identity":{"worker_id":"wk-1"`) ||
		!strings.Contains(raw, `"worker_token":"`+placeholderToken+`"`) || !strings.Contains(raw, `"control_endpoint":"https://control:443"`) {
		t.Errorf("保存请求的写法不对：%s", raw)
	}
}

// 工位应用那边出的问题（ok:false）：算身份不可用，不算通道断开。
func TestChannelStoreAppErrorIsNotChannelFault(t *testing.T) {
	a, b := NewPipe()
	app := startApp(t, b, nil)
	app.loadErr = "密钥库被锁住了"
	s := Wrap(a)
	if _, err := s.Load(); !errors.Is(err, secrets.ErrUnusable) || !strings.Contains(err.Error(), "密钥库被锁住了") {
		t.Errorf("应报身份不可用并带原因：%v", err)
	}
	if s.Broken() {
		t.Error("应用层的错误不该把通道判成断开")
	}
}

// 对端不回应：到时限就按通道断开返回，不会卡死。
func TestChannelStorePeerDoesNotAnswer(t *testing.T) {
	deadline = 200 * time.Millisecond
	t.Cleanup(func() { deadline = DefaultDeadline })
	a, b := NewPipe()
	startApp(t, b, func(request) (any, bool) { return nil, true }) // 收下请求，不应答
	s := Wrap(a)
	begin := time.Now()
	_, err := s.Load()
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("应报通道断开：%v", err)
	}
	if time.Since(begin) > 3*time.Second {
		t.Errorf("不该一直等：%s", time.Since(begin))
	}
	if !s.Broken() {
		t.Error("超时之后通道应标记为断开")
	}
	// 断开之后再来请求立刻失败
	if err := s.Save(sample(t)); !errors.Is(err, ErrClosed) {
		t.Errorf("断开之后的请求应立刻失败：%v", err)
	}
}

// 对端提前关闭（读到文件结束）、写入失败：都算通道断开。
func TestChannelStorePeerClosesEarly(t *testing.T) {
	for _, name := range []string{"读取时对端关闭", "写入前对端关闭"} {
		t.Run(name, func(t *testing.T) {
			a, b := NewPipe()
			s := Wrap(a)
			switch name {
			case "读取时对端关闭":
				startApp(t, b, func(request) (any, bool) { _ = b.Close(); return nil, true }) // 读到请求就关
			case "写入前对端关闭":
				_ = b.Close()
			}
			_, err := s.Load()
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("应报通道断开：%v", err)
			}
			select {
			case <-s.Closed():
			case <-time.After(time.Second):
				t.Error("断开的信号没有发出")
			}
		})
	}
}

// 对端塞进超过长度上限的数据：按通道故障处理，不会卡死，也不会把内存吃光。
func TestChannelStoreOversizedLine(t *testing.T) {
	a, b := NewPipe()
	startApp(t, b, func(request) (any, bool) {
		return []byte(strings.Repeat("x", MaxLine+1024)), true // 没有换行、超过上限
	})
	s := Wrap(a)
	if _, err := s.Load(); !errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("超长数据应按通道断开处理并说明原因：%v", err)
	}
}

// 应答的编号对不上、应答不是合法 JSON：按通道故障处理。
func TestChannelStoreBadReplies(t *testing.T) {
	cases := map[string][]byte{
		"编号对不上":   []byte(fmt.Sprintf("{\"id\":99,\"ok\":true,\"identity\":null}\n")),
		"不是 JSON": []byte("not-json\n"),
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			a, b := NewPipe()
			startApp(t, b, func(request) (any, bool) { return reply, true })
			s := Wrap(a)
			if _, err := s.Load(); !errors.Is(err, ErrClosed) {
				t.Fatalf("应报通道断开：%v", err)
			}
		})
	}
}

// 没有请求的时候对端关掉通道：空闲监视能发现，断开的信号随后就发出。
func TestChannelStoreNoticesPeerClosingWhileIdle(t *testing.T) {
	a, b := NewPipe()
	s := Wrap(a)
	time.Sleep(50 * time.Millisecond)
	_ = b.Close()
	select {
	case <-s.Closed():
	case <-time.After(3 * time.Second):
		t.Fatal("空闲时对端关闭，Runner 这边没有发现")
	}
	if !s.Broken() {
		t.Error("应标记为断开")
	}
}

// 空闲监视与请求不会互相卡住：对端关闭与请求几乎同时发生时，请求要么成功要么报断开，不会卡死；
// 一连串请求（每次都要把空闲监视叫醒）都能正常完成。
func TestChannelStoreWatchYieldsToRequests(t *testing.T) {
	a, b := NewPipe()
	app := startApp(t, b, nil)
	s := Wrap(a)
	for i := 0; i < 200; i++ {
		if _, err := s.Load(); err != nil {
			t.Fatalf("第 %d 个请求：%v", i, err)
		}
	}
	app.mu.Lock()
	n := len(app.got)
	app.mu.Unlock()
	if n != 200 {
		t.Errorf("假工位应用收到 %d 个请求（应 200）", n)
	}
}

// 通道模式下没有任何含令牌的文件：状态目录里可以有 host-id，但不能有工位令牌。
func TestChannelModeStateDirHasNoTokenFile(t *testing.T) {
	dir := t.TempDir()
	a, b := NewPipe()
	startApp(t, b, nil)
	s := Wrap(a)
	id := sample(t)
	if err := s.Save(id); err != nil {
		t.Fatal(err)
	}
	// 通道模式下磁盘上还留着的只有 host-id
	if _, err := secrets.StableHostID(dir); err != nil {
		t.Fatal(err)
	}
	var files []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		files = append(files, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), placeholderToken) {
			t.Errorf("%s 里有工位令牌", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || filepath.Base(files[0]) != secrets.HostIDFile {
		t.Errorf("状态目录里应当只有 host-id：%v", files)
	}
}

// 通道空闲时（对端连着、什么都不发）Broken() 必须立刻返回：空闲监视此时正拿着通道的使用权阻塞在读上，
// 而主循环每次认领之前都要问一次「通道断了没有」。这里曾经会一直等下去——认领停住、领到的任务不开始。
func TestBrokenDoesNotBlockWhileIdle(t *testing.T) {
	a, b := NewPipe()
	app := startApp(t, b, nil)
	s := Wrap(a)
	ask := func(when string) {
		t.Helper()
		got := make(chan bool, 1)
		go func() { got <- s.Broken() }()
		select {
		case broken := <-got:
			if broken {
				t.Errorf("%s：通道没有断，Broken() 却返回了 true", when)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s：Broken() 被空闲监视挡住了，没有返回", when)
		}
	}
	time.Sleep(50 * time.Millisecond) // 让空闲监视确实进入阻塞的读取
	ask("刚包好通道、还没发过请求时")
	for i := 0; i < 3; i++ {
		if _, err := s.Load(); err != nil {
			t.Fatalf("第 %d 个请求：%v", i, err)
		}
		ask("请求刚返回、空闲监视重新开始读取时")
	}
	app.mu.Lock()
	n := len(app.got)
	app.mu.Unlock()
	if n != 3 {
		t.Errorf("假工位应用应收到 3 个请求，实际 %d 个（Broken() 不该占用通道）", n)
	}
	// 对端关闭之后照旧能看出来
	_ = b.Close()
	select {
	case <-s.Closed():
	case <-time.After(3 * time.Second):
		t.Fatal("对端关闭后没有标记为断开")
	}
	if !s.Broken() {
		t.Error("应标记为断开")
	}
}

// 通道使用权的交接不能把请求卡死。一次请求刚结束，空闲监视立刻接手通道（拿着使用权、阻塞在读上）；
// 如果恰好在这一刻又来了请求，请求方靠「把读的期限设到过去」叫醒它，这个叫醒不能丢：
// 丢了的话，请求方等使用权、空闲监视等对端发东西，谁也不动。2026-12-10 在 Linux 上见过一次——
// Runner 卡在启动时的第一个请求上，一直没有开始认领任务。
// 这里连续发很多个请求（每个请求都要经过一次交接），任何一个请求迟迟不返回都算失败。
func TestWatchHandoffNeverStallsRequests(t *testing.T) {
	a, b := NewPipe()
	startApp(t, b, nil)
	s := Wrap(a)
	const calls = 5000
	done := make(chan error, 1)
	go func() {
		for i := 0; i < calls; i++ {
			if _, err := s.Load(); err != nil {
				done <- fmt.Errorf("第 %d 个请求：%w", i, err)
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("%d 个请求里有请求一直没有返回：请求方在等通道的使用权，空闲监视没有让出来", calls)
	}
}

// 编译期确认：通道存储满足 Runner 要的接口。
var (
	_ secrets.Store              = (*Store)(nil)
	_ interface{ Broken() bool } = (*Store)(nil)
)
