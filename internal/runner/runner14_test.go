// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package runner

// PROTOCOL §3.25：工位级心跳里的 runner_version / cleaning，与「清理未完成」——任务目录没能清掉时
// 工位不认领新任务，隔一段时间再清，清干净了就恢复认领；启动清扫没删掉的项同样进入这个状态。
// 再清几轮仍然删不掉的目录被改名挪到一边（cleanup_set_aside），工位据此恢复认领，不必等有人来删。
//
// 这里不靠「真的删不掉的目录」：把隔离后端包一层，让它对指定任务的 Cleanup 回答「没清干净」、目录原样留着。

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// setAsideAfterFor 把「挪到一边之前的再清轮数」改成 n，测试结束时改回去。
func setAsideAfterFor(t *testing.T, n int) {
	t.Helper()
	orig := setAsideAfter
	setAsideAfter = n
	t.Cleanup(func() { setAsideAfter = orig })
}

// gatingBackend 包装真实后端：名单上的任务，Cleanup 什么都不做、直接回答没清干净（目录原样留着），直到测试把它放开。
// 它嵌入的是 isolation.Backend 接口（不是 *WorkspaceBackend）：不会连带带上那个给出原因的 CleanupWithProblem。
type gatingBackend struct {
	isolation.Backend

	mu     sync.Mutex
	held   map[string]bool
	called int // Cleanup 被调用的次数
}

func (b *gatingBackend) hold(taskID string, on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == nil {
		b.held = map[string]bool{}
	}
	b.held[taskID] = on
}

func (b *gatingBackend) Cleanup(dir *isolation.TaskDir) bool {
	b.mu.Lock()
	held, called := b.held[dir.TaskID], b.called
	b.called = called + 1
	b.mu.Unlock()
	if held {
		return false
	}
	return b.Backend.Cleanup(dir)
}

func (b *gatingBackend) cleanups() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.called
}

// build14 用这个夹具的组件组装一个 Runner：后端换成 backend，再清的间隔是 every，启动清扫留下的项是 stale。
func (f *fixture) build14(t *testing.T, backend isolation.Backend, every time.Duration, stale []isolation.SweepLeft) *Runner {
	t.Helper()
	r, err := New(Options{
		Cfg: f.cfg, Store: f.store, Backend: backend, Client: f.client, Executors: f.execs, Log: logx.New(f.logs, logx.Warn, nil),
		Ticket: func() (string, error) { return f.fc.Ticket(), nil }, OnEvent: func(e Event) { f.events <- e }, Drain: 2 * time.Second,
		CleanupRetryEvery: every, Stale: stale,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// idleHeartbeats 是控制面到此刻收到的工位级心跳（不带任务号），按收到先后。
func idleHeartbeats(f *fixture) []protocol.HeartbeatBody {
	var out []protocol.HeartbeatBody
	for _, c := range f.fc.Calls() {
		if c.Op != "heartbeat" {
			continue
		}
		var hb protocol.HeartbeatBody
		if json.Unmarshal(c.Body, &hb) == nil && hb.TaskID == nil {
			out = append(out, hb)
		}
	}
	return out
}

// present 说明路径上有没有东西（不跟随符号链接）。
func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// assertNoEvent：事件流里到现在为止没有这一类事件（事件队列非阻塞地看一眼，看完放回去）。
func assertNoEvent(t *testing.T, f *fixture, name string) {
	t.Helper()
	var back []Event
	defer func() {
		for _, e := range back {
			f.events <- e
		}
	}()
	for {
		select {
		case e := <-f.events:
			back = append(back, e)
			if e.Event == name {
				t.Errorf("这时不该已经有 %s 事件：%+v", name, e)
			}
		default:
			return
		}
	}
}

// assertPendingWire 核对 cleanup_pending 写到标准输出时的字段名（PROTOCOL §3.25）：原因在 clean_error 里，这个事件不带 error。
// 夹具交出来的是事件的结构体，所以要按序列化之后的样子看。
func assertPendingWire(t *testing.T, e Event) {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("事件序列化：%v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatalf("事件解析：%v", err)
	}
	if _, has := fields["error"]; has {
		t.Errorf("cleanup_pending 不该带 error 字段：%s", b)
	}
	if raw, has := fields["clean_error"]; !has || len(raw) < 3 {
		t.Errorf("cleanup_pending 应带原因 clean_error：%s", b)
	}
}

// 工位级心跳带 runner_version（本二进制的版本）；没有清理未完成时 cleaning 不出现（缺省 false）、available 照常。
func TestWorkerHeartbeatCarriesRunnerVersion(t *testing.T) {
	f := newFixture(t)
	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "ready", 5*time.Second)
	waitState(t, func() bool { return len(idleHeartbeats(f)) > 0 }, "启动报到的工位级心跳")
	for _, hb := range idleHeartbeats(f) {
		if hb.RunnerVersion != version.Version {
			t.Errorf("工位级心跳应带 runner_version=%s：%+v", version.Version, hb)
		}
		if hb.Cleaning || !hb.Available || hb.RunningTasks != 0 {
			t.Errorf("没有清理未完成时的心跳不对：%+v", hb)
		}
	}
	stopRunner(t, cancel, errc)
}

// 任务目录没能清掉：任务照常结束并上报，工位进入「清理未完成」（cleanup_pending）——心跳里 cleaning=true、available=false，
// 不再认领新任务，定时再清一直在试；目录能清掉之后它被清掉，工位退出这个状态（cleanup_finished）并恢复认领。
func TestStuckCleanupPausesClaimingUntilCleaned(t *testing.T) {
	f := newFixture(t)
	setAsideAfterFor(t, 1<<30) // 这个测试看的是「清掉之前一直停着、清掉之后恢复」，不让它挪到一边
	gate := &gatingBackend{Backend: f.backend}
	gate.hold("t-stuck", true)
	// 任务结束时快速重试用的是缺省节奏（等 1、2、4 秒）：这个任务要 7 秒左右才收场，等它的上限放到 20 秒
	f.r = f.build14(t, gate, 50*time.Millisecond, nil)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-stuck", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	cancel, errc := f.runAsync(t)
	defer cancel()

	finished := waitEvent(t, f.events, "task_finished", 20*time.Second)
	if finished.TaskID != "t-stuck" || finished.Outcome != "reported" {
		t.Fatalf("任务应照常结束并上报：%+v", finished)
	}
	if finished.Cleaned == nil || *finished.Cleaned || finished.CleanError == "" {
		t.Errorf("task_finished 应带 cleaned=false 与原因：%+v", finished)
	}
	pending := waitEvent(t, f.events, "cleanup_pending", 5*time.Second)
	if pending.TaskID != "t-stuck" || pending.Path != filepath.Join(f.cfg.WorkRoot, "task-t-stuck") || pending.CleanError == "" {
		t.Errorf("cleanup_pending 应带任务号、没清掉的目录与原因：%+v", pending)
	}
	assertPendingWire(t, pending)
	// 控制面那边：结果照常收到，没有失败
	if st := f.fc.State("t-stuck"); st.Result == nil || st.Failed != nil {
		t.Errorf("清理失败不是任务的失败：result=%+v failed=%+v", st.Result, st.Failed)
	}
	if !present(filepath.Join(f.cfg.WorkRoot, "task-t-stuck")) {
		t.Error("没清掉的任务目录应还在（之后定时再清要清它）")
	}

	// 工位处于清理未完成：心跳如实上报，入队的任务不被领走。等到控制面收到两拍 cleaning=true 的心跳为止——
	// 这期间轮询间隔只有 20 毫秒，照常认领的话早就领走几十次了
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-next", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	claimsBefore, cleanupsBefore := count(f.fc.Ops(), "claim"), gate.cleanups()
	waitState(t, func() bool {
		n := 0
		for _, hb := range idleHeartbeats(f) {
			if hb.Cleaning {
				n++
			}
		}
		return n >= 2
	}, "两拍 cleaning=true 的工位级心跳")
	for _, hb := range idleHeartbeats(f) {
		if hb.Cleaning && (hb.Available || hb.RunnerVersion != version.Version) {
			t.Errorf("清理未完成时的心跳应 cleaning=true、available=false，并照常带 runner_version：%+v", hb)
		}
	}
	if after := count(f.fc.Ops(), "claim"); after != claimsBefore {
		t.Errorf("清理未完成期间不该认领：之前 %d 次，之后 %d 次", claimsBefore, after)
	}
	assertNoTaskStarted(t, f, "t-next")
	// 定时再清（间隔 50 毫秒）这段时间里已经试过了
	if tried := gate.cleanups() - cleanupsBefore; tried < 2 {
		t.Errorf("清理未完成期间应隔一段时间再清一次，这段时间只试了 %d 次", tried)
	}

	// 目录能清掉了：定时再清把它清掉，工位退出清理未完成
	gate.hold("t-stuck", false)
	done := waitEvent(t, f.events, "cleanup_finished", 5*time.Second)
	if done.Event != "cleanup_finished" {
		t.Fatalf("应等到 cleanup_finished：%+v", done)
	}
	if present(filepath.Join(f.cfg.WorkRoot, "task-t-stuck")) {
		t.Error("放开之后没清掉的任务目录应已删掉")
	}
	if ev := waitEvent(t, f.events, "task_started", 5*time.Second); ev.TaskID != "t-next" {
		t.Fatalf("清干净之后应恢复认领：%+v", ev)
	}
	if ev := waitEvent(t, f.events, "task_finished", 5*time.Second); ev.TaskID != "t-next" || ev.Cleaned == nil || !*ev.Cleaned || ev.CleanError != "" {
		t.Errorf("正常结束的任务 task_finished 应带 cleaned=true、不带原因：%+v", ev)
	}
	// 退出之后的心跳：cleaning 不再为真，有空槽就是 available=true
	waitState(t, func() bool {
		sawCleaning := false
		for _, hb := range idleHeartbeats(f) {
			if hb.Cleaning {
				sawCleaning = true
			} else if sawCleaning && hb.Available {
				return true
			}
		}
		return false
	}, "退出清理未完成之后 available=true 的心跳")
	stopRunner(t, cancel, errc)
}

// 启动清扫删了却仍然在的项：工位就绪之后同样进入「清理未完成」，清掉之前不认领；清掉之后恢复。
func TestStaleSweepLeftoversPauseClaiming(t *testing.T) {
	f := newFixture(t)
	setAsideAfterFor(t, 1<<30) // 这个测试看的是「清掉之前一直停着、清掉之后恢复」，不让它挪到一边
	stalePath := filepath.Join(f.cfg.WorkRoot, "task-old")
	if err := os.MkdirAll(stalePath, 0o755); err != nil {
		t.Fatal(err)
	}
	// 再清启动遗留项用的函数换成受测试控制的：放开之前一直报删不掉，放开之后交回原来的函数
	var (
		mu       sync.Mutex
		released bool
		tries    int
	)
	orig := removeStale
	removeStale = func(path string) error {
		mu.Lock()
		defer mu.Unlock()
		if path != stalePath {
			return orig(path)
		}
		tries++
		if !released {
			return errors.New("删除之后仍然存在：测试")
		}
		return orig(path)
	}
	t.Cleanup(func() { removeStale = orig })
	f.r = f.build14(t, f.backend, 50*time.Millisecond, []isolation.SweepLeft{{Path: stalePath, Problem: "删除之后仍然存在：启动清扫"}})
	cancel, errc := f.runAsync(t)
	defer cancel()

	pending := waitEvent(t, f.events, "cleanup_pending", 5*time.Second)
	if pending.Path != stalePath || pending.CleanError == "" || pending.TaskID != "" {
		t.Errorf("启动遗留的项应让工位进入清理未完成：事件带路径与原因、不带任务号：%+v", pending)
	}
	assertPendingWire(t, pending)
	// 启动报到就应如实上报；这期间不认领
	waitState(t, func() bool {
		for _, hb := range idleHeartbeats(f) {
			if hb.Cleaning && !hb.Available {
				return true
			}
		}
		return false
	}, "启动后 cleaning=true 的心跳")
	if n := count(f.fc.Ops(), "claim"); n != 0 {
		t.Errorf("清理未完成期间不该认领，实际认领 %d 次", n)
	}

	// 定时再清一直在试：等到它试过至少一次再放开——之后清掉它的是定时再清
	waitState(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return tries >= 1
	}, "定时再清试过一次")
	mu.Lock()
	released = true
	mu.Unlock()
	waitEvent(t, f.events, "cleanup_finished", 5*time.Second)
	if present(stalePath) {
		t.Error("放开之后启动遗留的项应已删掉")
	}
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-after", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	if ev := waitEvent(t, f.events, "task_started", 5*time.Second); ev.TaskID != "t-after" {
		t.Fatalf("清干净之后应恢复认领：%+v", ev)
	}
	stopRunner(t, cancel, errc)
}

// assertNoTaskStarted：事件流里到现在为止没有这个任务的 task_started（事件队列非阻塞地看一眼，看完放回去）。
func assertNoTaskStarted(t *testing.T, f *fixture, taskID string) {
	t.Helper()
	var back []Event
	defer func() {
		for _, e := range back {
			f.events <- e
		}
	}()
	for {
		select {
		case e := <-f.events:
			back = append(back, e)
			if e.Event == "task_started" && e.TaskID == taskID {
				t.Errorf("清理未完成期间不该开始任务 %s", taskID)
			}
		default:
			return
		}
	}
}

// 再清了两轮仍然删不掉的任务目录被改名挪到一边：发 cleanup_set_aside（原来的路径、新路径、原因），工位随即退出「清理未完成」
// （cleanup_finished）并恢复认领。挪到一边的目录还在盘上，只是不再占任务目录的名字。
func TestStuckCleanupIsSetAsideAfterRetries(t *testing.T) {
	f := newFixture(t)
	setAsideAfterFor(t, 2)
	gate := &gatingBackend{Backend: f.backend}
	gate.hold("t-stuck", true)
	// 任务结束时快速重试用的是缺省节奏（等 1、2、4 秒）：这个任务要 7 秒左右才收场，等它的上限放到 20 秒
	f.r = f.build14(t, gate, 50*time.Millisecond, nil)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-stuck", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	cancel, errc := f.runAsync(t)
	defer cancel()

	waitEvent(t, f.events, "task_finished", 20*time.Second)
	if pending := waitEvent(t, f.events, "cleanup_pending", 5*time.Second); !pending.Always {
		t.Errorf("cleanup_pending 不带 --events 也要写，应带 Always：%+v", pending)
	}
	orig := filepath.Join(f.cfg.WorkRoot, "task-t-stuck")
	if !present(orig) {
		t.Fatal("没清掉的任务目录应还在（之后要把它挪到一边）")
	}
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-next", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})

	moved := waitEvent(t, f.events, "cleanup_set_aside", 5*time.Second)
	if moved.TaskID != "t-stuck" || moved.Path != orig || moved.CleanError == "" || !moved.Always {
		t.Errorf("cleanup_set_aside 应带任务号、原来的路径、原因与 Always：%+v", moved)
	}
	if filepath.Dir(moved.MovedTo) != f.cfg.WorkRoot || !strings.HasPrefix(filepath.Base(moved.MovedTo), isolation.SetAsidePrefix) {
		t.Errorf("新路径应是工作目录里以 %s 开头的名字：%q", isolation.SetAsidePrefix, moved.MovedTo)
	}
	b, _ := json.Marshal(moved)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(b, &fields)
	if _, has := fields["error"]; has {
		t.Errorf("cleanup_set_aside 不该带 error 字段：%s", b)
	}
	if _, has := fields["moved_to"]; !has {
		t.Errorf("cleanup_set_aside 写到标准输出时应带 moved_to：%s", b)
	}
	if present(orig) {
		t.Error("挪到一边之后原来的路径不该还在")
	}
	if !present(moved.MovedTo) {
		t.Errorf("挪到一边的目录应还在盘上：%s", moved.MovedTo)
	}
	if done := waitEvent(t, f.events, "cleanup_finished", 5*time.Second); !done.Always {
		t.Errorf("cleanup_finished 不带 --events 也要写，应带 Always：%+v", done)
	}
	if ev := waitEvent(t, f.events, "task_started", 5*time.Second); ev.TaskID != "t-next" {
		t.Fatalf("挪到一边之后应恢复认领：%+v", ev)
	}
	stopRunner(t, cancel, errc)
}

// 启动清扫留下的项再清一轮仍然删不掉：同样被挪到一边（事件不带任务号），工位恢复认领。
func TestStaleLeftoverIsSetAsideAfterRetries(t *testing.T) {
	f := newFixture(t)
	setAsideAfterFor(t, 1)
	stalePath := filepath.Join(f.cfg.WorkRoot, "task-old")
	if err := os.MkdirAll(stalePath, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := removeStale
	removeStale = func(string) error { return errors.New("删除之后仍然存在：测试") }
	t.Cleanup(func() { removeStale = orig })

	f.r = f.build14(t, f.backend, 50*time.Millisecond, []isolation.SweepLeft{{Path: stalePath, Problem: "删除之后仍然存在：启动清扫"}})
	cancel, errc := f.runAsync(t)
	defer cancel()

	waitEvent(t, f.events, "cleanup_pending", 5*time.Second)
	moved := waitEvent(t, f.events, "cleanup_set_aside", 5*time.Second)
	if moved.TaskID != "" || moved.Path != stalePath || moved.CleanError == "" || !moved.Always {
		t.Errorf("启动遗留的项被挪到一边时事件不带任务号、带原来的路径与原因：%+v", moved)
	}
	if filepath.Dir(moved.MovedTo) != f.cfg.WorkRoot || !strings.HasPrefix(filepath.Base(moved.MovedTo), isolation.SetAsidePrefix) {
		t.Errorf("新路径应是工作目录里以 %s 开头的名字：%q", isolation.SetAsidePrefix, moved.MovedTo)
	}
	if present(stalePath) || !present(moved.MovedTo) {
		t.Errorf("原来的路径不该还在、新路径应在：%q", moved.MovedTo)
	}
	waitEvent(t, f.events, "cleanup_finished", 5*time.Second)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-after", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	if ev := waitEvent(t, f.events, "task_started", 5*time.Second); ev.TaskID != "t-after" {
		t.Fatalf("挪到一边之后应恢复认领：%+v", ev)
	}
	stopRunner(t, cancel, errc)
}

// 改名挪到一边也做不了：这一项留在名单上，工位继续不接任务，不发 cleanup_set_aside 与 cleanup_finished；
// 目录能删掉之后照常退出「清理未完成」。
func TestStuckCleanupStaysWhenSetAsideFails(t *testing.T) {
	f := newFixture(t)
	setAsideAfterFor(t, 1)
	origSetAside := setAside
	setAside = func(string) (string, error) { return "", errors.New("测试：改名做不了") }
	t.Cleanup(func() { setAside = origSetAside })
	gate := &gatingBackend{Backend: f.backend}
	gate.hold("t-stuck", true)
	f.r = f.build14(t, gate, 50*time.Millisecond, nil)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-stuck", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	cancel, errc := f.runAsync(t)
	defer cancel()

	waitEvent(t, f.events, "task_finished", 20*time.Second)
	waitEvent(t, f.events, "cleanup_pending", 5*time.Second)
	claimsBefore := count(f.fc.Ops(), "claim")
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-next", Type: "stub.ok", Payload: map[string]any{"type": "stub.ok"}})
	// 再清（连同改名）试过三次以上：期间工位一直停着
	waitState(t, func() bool { return gate.cleanups() >= 4 }, "再清试过三次以上")
	assertNoEvent(t, f, "cleanup_set_aside")
	assertNoEvent(t, f, "cleanup_finished")
	assertNoTaskStarted(t, f, "t-next")
	if n := count(f.fc.Ops(), "claim") - claimsBefore; n != 0 {
		t.Errorf("清理未完成期间不该认领，实际认领 %d 次", n)
	}

	gate.hold("t-stuck", false)
	waitEvent(t, f.events, "cleanup_finished", 5*time.Second)
	if ev := waitEvent(t, f.events, "task_started", 5*time.Second); ev.TaskID != "t-next" {
		t.Fatalf("清干净之后应恢复认领：%+v", ev)
	}
	stopRunner(t, cancel, errc)
}
