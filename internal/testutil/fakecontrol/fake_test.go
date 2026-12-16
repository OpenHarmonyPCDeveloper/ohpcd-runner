// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package fakecontrol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 被门（TreeGate / HeartbeatGate / FailGate）拦住的请求，在假控制面关闭时要能放开：
// 否则 httptest.Server.Close 会一直等这些请求结束，测试的清理永远卡住。
func TestCloseReleasesGatedRequests(t *testing.T) {
	s := New(t)
	tree, hb := make(chan struct{}), make(chan struct{})
	s.Configure(func(s *Server) { s.TreeGate = tree; s.HeartbeatGate = hb })
	done := make(chan struct{}, 2)
	post := func(path string) {
		defer func() { done <- struct{}{} }()
		resp, err := http.Post(s.URL+path, "application/json", strings.NewReader("{}"))
		if err == nil {
			_ = resp.Body.Close()
		}
	}
	go post("/v1/runners/tasks/t1/ask")
	go post("/v1/runners/heartbeat")
	deadline := time.Now().Add(5 * time.Second)
	for s.HeartbeatWaiting() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.HeartbeatWaiting() != 1 {
		t.Fatalf("心跳应停在门前：%d", s.HeartbeatWaiting())
	}
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close 被拦住的请求卡住了")
	}
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("被门拦住的请求在关闭时没有放开")
		}
	}
	s.Close() // 重复关闭不出错（测试清理时还会再关一次）
}

// 长轮询等任务时被叫醒、而队列仍是空的（叫醒的那一下是这次请求开始等之前入队时留下的）：接着等到等满，不提前回空应答。
// 提前回的话，工位会把这一次当成「等满了」而另起一轮认领，认领的次数就随调度时序变化。
func TestLongPollIgnoresStaleWake(t *testing.T) {
	s := New(t)
	s.SetLongPoll(true)
	s.Enqueue(&protocol.ClaimedTask{TaskID: "t-old", Type: "stub", Payload: map[string]any{"type": "stub"}})
	post := func(waitMS int) (*protocol.ClaimResponse, time.Duration, error) {
		req, err := http.NewRequest(http.MethodPost, s.URL+"/v1/runners/claim", strings.NewReader(fmt.Sprintf(`{"wait_ms":%d}`, waitMS)))
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+s.WorkerToken())
		started := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		var env struct {
			OK   bool                   `json:"ok"`
			Data protocol.ClaimResponse `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			return nil, 0, err
		}
		return &env.Data, time.Since(started), nil
	}
	// 队列里有任务：这一次认领直接领走它，上面入队时留下的那一下叫醒没有人接
	first, _, err := post(0)
	if err != nil {
		t.Fatal(err)
	}
	if first.Task == nil || first.Task.TaskID != "t-old" {
		t.Fatalf("队列里有任务时应直接领走：%+v", first)
	}
	type answer struct {
		got  *protocol.ClaimResponse
		took time.Duration
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		got, took, err := post(300)
		done <- answer{got, took, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for s.ClaimsWaiting() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.ClaimsWaiting() != 1 {
		t.Fatalf("长轮询应在等任务：%d", s.ClaimsWaiting())
	}
	var a answer
	select {
	case a = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("长轮询没有返回")
	}
	if a.err != nil {
		t.Fatal(a.err)
	}
	// 等满了才回：那一下多余的叫醒没有让它提前返回（这里只卡下限，机器慢时只会回得更晚）
	if a.took < 200*time.Millisecond {
		t.Errorf("队列空着时长轮询应等到等满才回，实际 %v 就回了", a.took)
	}
	if a.got.Task != nil || a.got.ClaimWaitMS != 300 {
		t.Errorf("等满时应回不带任务的空应答并带上等待时长：%+v", a.got)
	}
	if s.ClaimsWaiting() != 0 {
		t.Errorf("请求结束之后不应再计入等待中的认领：%d", s.ClaimsWaiting())
	}
}
