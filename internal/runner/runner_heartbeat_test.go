// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
)

// 宿主心跳由主循环自己报：循环在转的时候按节拍报；循环被一次没有应答的心跳请求挡住时一条也不报；请求放行之后接着报。
func TestHostHeartbeatComesFromTheMainLoop(t *testing.T) {
	f := newFixture(t)
	f.heartbeatEvery = 20 * time.Millisecond
	f.rebuild(f.fc.Ticket())
	// 假控制面把心跳请求先拦在门口：主循环发出 ready 之后紧接着的那一次心跳得不到应答，主循环就停在发出它的那一行上
	gate := make(chan struct{})
	f.fc.Configure(func(s *fakecontrol.Server) { s.HeartbeatGate = gate })
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()

	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "ready", 5*time.Second)
	first := waitEvent(t, f.events, "heartbeat", 5*time.Second)
	if first.IntervalMS != 20 {
		t.Fatalf("心跳事件里的间隔 = %d 毫秒，应为 20", first.IntervalMS)
	}
	waitState(t, func() bool { return f.fc.HeartbeatWaiting() == 1 }, "启动后的那一次心跳停在半路")
	// 节拍是 20 毫秒：主循环要是还在转，这 400 毫秒里早就报出十几条了
	select {
	case e := <-f.events:
		t.Fatalf("主循环停着的时候不该报心跳，实际收到 %+v", e)
	case <-time.After(400 * time.Millisecond):
	}
	release()
	for i := 0; i < 3; i++ {
		if e := waitEvent(t, f.events, "heartbeat", 5*time.Second); e.IntervalMS != 20 {
			t.Fatalf("放行之后的第 %d 条心跳里的间隔 = %d 毫秒，应为 20", i+1, e.IntervalMS)
		}
	}
	stopRunner(t, cancel, errc)
}

// heartbeat 事件写出去只带 event、at、worker_id 与 interval_ms；别的事件不带 interval_ms。
func TestEventHeartbeatJSON(t *testing.T) {
	if HostHeartbeatInterval != 30*time.Second {
		t.Errorf("宿主心跳的缺省间隔 = %s，应为 30 秒", HostHeartbeatInterval)
	}
	b, err := json.Marshal(Event{Event: "heartbeat", WorkerID: "wk-1", IntervalMS: HostHeartbeatInterval.Milliseconds()})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got["event"] != "heartbeat" || got["worker_id"] != "wk-1" || got["interval_ms"] != float64(30000) {
		t.Errorf("heartbeat 事件应只带 event、at、worker_id、interval_ms：%s", b)
	}
	if _, ok := got["at"]; !ok {
		t.Errorf("heartbeat 事件应带时间：%s", b)
	}
	b, _ = json.Marshal(Event{Event: "ready"})
	if strings.Contains(string(b), "interval_ms") {
		t.Errorf("别的事件不应带 interval_ms：%s", b)
	}
}
