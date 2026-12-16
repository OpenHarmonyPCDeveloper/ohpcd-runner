// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
)

// 控制面调用连续失败满 controlDownAfter：发一次 control_unreachable（带上说明与失败次数），之后继续失败也不再发；
// 恢复后发 control_reachable，带上这一轮连续失败的次数与持续的时间。
func TestControlOutageIsAnnouncedOnceAndRecoveryReported(t *testing.T) {
	old := controlDownAfter
	controlDownAfter = 300 * time.Millisecond
	defer func() { controlDownAfter = old }()

	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)

	f.fc.SetAlways("claim", 503)
	f.fc.SetAlways("heartbeat", 503)
	down := waitEvent(t, f.events, "control_unreachable", 5*time.Second)
	if down.Attempts < 2 {
		t.Errorf("control_unreachable 应在连续失败之后才发，带上失败次数：%+v", down)
	}
	if !strings.Contains(down.Error, "claim：") && !strings.Contains(down.Error, "heartbeat：") {
		t.Errorf("control_unreachable 应说明是哪一种调用失败：%q", down.Error)
	}
	// 失败还在继续：隔了几个阈值的时间也不该再发
	time.Sleep(3 * controlDownAfter)
	if n := countEvents(drainEvents(f.events), "control_unreachable"); n != 0 {
		t.Errorf("持续失败期间不应重复发 control_unreachable，多发了 %d 次", n)
	}

	f.fc.Configure(func(s *fakecontrol.Server) { s.Always = map[string]int{} })
	up := waitEvent(t, f.events, "control_reachable", 5*time.Second)
	if up.Attempts < down.Attempts || up.FailedFor == "" {
		t.Errorf("control_reachable 应带上这一轮失败的次数与持续时间：%+v", up)
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("控制面恢复后关停应正常退出：%v", err)
	}
	all := append([]Event{down, up}, drainEvents(f.events)...)
	if n := countEvents(all, "control_unreachable"); n != 1 {
		t.Errorf("一次断连只应发一条 control_unreachable，实际 %d 条", n)
	}
	if n := countEvents(all, "control_reachable"); n != 1 {
		t.Errorf("恢复只应发一条 control_reachable，实际 %d 条", n)
	}
}

// 偶发的失败（下一次就成功）不算断连：两种事件都不发。
func TestControlBlipIsNotAnnounced(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)

	f.fc.SetOnce("claim", 503)
	f.fc.SetOnce("claim", 503)
	time.Sleep(500 * time.Millisecond) // 轮询间隔 20ms：之后认领早已恢复
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	for _, e := range drainEvents(f.events) {
		if e.Event == "control_unreachable" || e.Event == "control_reachable" {
			t.Errorf("偶发失败不应发断连事件，实际发了 %+v", e)
		}
	}
}

// 两种事件的 JSON 形状：只带用到的两项。
func TestEventControlJSON(t *testing.T) {
	b, err := json.Marshal(Event{Event: "control_reachable", FailedFor: "12m30s", Attempts: 15})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, `"failed_for":"12m30s"`) || !strings.Contains(s, `"attempts":15`) {
		t.Errorf("control_reachable 应写出 failed_for 与 attempts：%s", s)
	}
	b, err = json.Marshal(Event{Event: "control_unreachable", Error: "claim：控制面不可达", Attempts: 6})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, `"attempts":6`) || strings.Contains(s, "failed_for") {
		t.Errorf("control_unreachable 只应写出 attempts：%s", s)
	}
	b, _ = json.Marshal(Event{Event: "ready"})
	if strings.Contains(string(b), "attempts") || strings.Contains(string(b), "failed_for") {
		t.Errorf("别的事件不应带这两项：%s", b)
	}
}
