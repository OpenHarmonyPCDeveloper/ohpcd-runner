// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 取任务的循环按节拍给宿主应用报心跳，长轮询在等的时候照常报；循环结束之后不再报。
func TestListenReportsHeartbeatWhileLongPollWaits(t *testing.T) {
	lx := newListenerFixture(t)
	beats := make(chan time.Duration, 64)
	timings := fastTimings()
	timings.Heartbeat = 20 * time.Millisecond
	go func() {
		lx.errc <- lx.b.Listen(lx.ctx, ListenOptions{Timings: timings, Log: lx.log, RunJob: func(context.Context, *JobRun) {},
			OnHeartbeat: func(interval time.Duration) { beats <- interval }})
	}()
	// 开始取任务之前先报一次
	if interval := <-beats; interval != 20*time.Millisecond {
		t.Fatalf("第一条心跳的间隔 = %s，应为 20 毫秒", interval)
	}
	wait(t, "第一次长轮询在等", func() bool { return lx.msg.polls() >= 1 })
	for i := 0; i < 5; i++ {
		select {
		case interval := <-beats:
			if interval != 20*time.Millisecond {
				t.Fatalf("长轮询在等时报出的心跳（第 %d 条）的间隔 = %s，应为 20 毫秒", i+2, interval)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("长轮询在等的时候没有接着报心跳（等不到第 %d 条）", i+2)
		}
	}
	if err := lx.stop(t); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// 结束前已经报出的那几条先取走：之后循环已经退出，不该再有
	for {
		select {
		case <-beats:
			continue
		default:
		}
		break
	}
	select {
	case interval := <-beats:
		t.Errorf("循环结束之后又报了一次心跳（间隔 %s）", interval)
	case <-time.After(150 * time.Millisecond):
	}
}

// 建会话失败之后循环在重试：重试的间隙循环是活着的，照样报心跳（宿主应用不该把这段时间当成卡死）。
func TestListenReportsHeartbeatWhileRetryingSession(t *testing.T) {
	lx := newListenerFixture(t)
	var sessions atomic.Int32
	lx.f.route("POST", "/broker/session", func(w http.ResponseWriter, _ *http.Request) {
		if sessions.Add(1) <= 4 {
			rawHandler(http.StatusServiceUnavailable, `upstream`)(w, nil)
			return
		}
		jsonHandler(200, map[string]any{"sessionId": "sess-0001"})(w, nil)
	})
	timings := fastTimings()
	timings.SessionRetry, timings.Heartbeat = 80*time.Millisecond, 20*time.Millisecond
	var mu sync.Mutex
	var beats, beatsAtReady int
	var ready bool
	go func() {
		lx.errc <- lx.b.Listen(lx.ctx, ListenOptions{Timings: timings, Log: lx.log, RunJob: func(context.Context, *JobRun) {},
			OnReady:     func() { mu.Lock(); ready, beatsAtReady = true, beats; mu.Unlock() },
			OnHeartbeat: func(time.Duration) { mu.Lock(); beats++; mu.Unlock() }})
	}()
	wait(t, "建会话成功", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return ready
	})
	mu.Lock()
	got := beatsAtReady
	mu.Unlock()
	// 四次失败之间等了四次，每次 80 毫秒：这期间至少报三次心跳
	if got < 3 {
		t.Errorf("重试建会话的这段时间里一共只报了 %d 次心跳（含开始时那一次），应不少于 3 次", got)
	}
	if err := lx.stop(t); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// 一次长轮询等满了上限就重新取：不算出错，宿主应用不会收到连不上的通知。
func TestListenRestartsLongPollAtItsLimit(t *testing.T) {
	lx := newListenerFixture(t)
	timings := fastTimings()
	timings.LongPollLimit = 60 * time.Millisecond
	var mu sync.Mutex
	var unreachable []string
	go func() {
		lx.errc <- lx.b.Listen(lx.ctx, ListenOptions{Timings: timings, Log: lx.log, RunJob: func(context.Context, *JobRun) {},
			OnUnreachable: func(what string, err error, attempts int) {
				mu.Lock()
				unreachable = append(unreachable, what)
				mu.Unlock()
			}})
	}()
	wait(t, "三次长轮询", func() bool { return lx.msg.polls() >= 3 })
	if strings.Contains(lx.logs(), "取消息出错") {
		t.Errorf("长轮询等满上限不算出错，运行记录里却有出错：%s", lx.logs())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(unreachable) != 0 {
		t.Errorf("长轮询等满上限不该通知宿主应用连不上，实际通知了 %d 次：%v", len(unreachable), unreachable)
	}
	if err := lx.stop(t); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// 宿主应用没有要心跳（没有回调）时不设计拍：节拍通道是空的，放在 select 里一直等着。
func TestHostHeartbeatWithoutCallback(t *testing.T) {
	h := newHostHeartbeat(20*time.Millisecond, nil)
	defer h.stop()
	if h.tick() != nil {
		t.Error("没有回调时节拍通道应当是空的")
	}
	h.now()
	h.due()
}
