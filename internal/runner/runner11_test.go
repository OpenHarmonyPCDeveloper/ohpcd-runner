// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package runner

// 协议 1.1：注册请求带 protocol_version；存下来的身份是旧协议版本时重新注册（工位编号不变）；
// 任务运行期间带任务的心跳节拍不超过配置值，空闲心跳不受影响。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

func TestRegisterCarriesProtocolVersion(t *testing.T) {
	f := newFixture(t)
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	regs := f.fc.Registers()
	if len(regs) != 1 {
		t.Fatalf("注册次数 = %d，want 1", len(regs))
	}
	reg := regs[0]
	// protocol_version 是新字段：值是字符串 "1.3"（不是 "runner-protocol/1.3"）；version 仍是二进制版本，含义不变
	if reg.ProtocolVersion != protocol.ProtocolVersion13 {
		t.Errorf("注册请求应带 protocol_version=%s：%+v", protocol.ProtocolVersion13, reg)
	}
	if protocol.ProtocolVersion13 != "1.3" {
		t.Errorf("注册请求里的 protocol_version 应是纯版本号 1.3，实际常量是 %q", protocol.ProtocolVersion13)
	}
	if reg.Version != version.Version {
		t.Errorf("version 应仍是二进制版本 %s，实际 %q", version.Version, reg.Version)
	}
	id, err := f.store.Load()
	if err != nil || id == nil || id.Version != protocol.Version13 {
		t.Fatalf("保存的身份应记下协议版本 %s：%+v %v", protocol.Version13, id, err)
	}
	if id.RegFingerprint == "" {
		t.Error("登记参数的指纹应保存")
	}
	if st := f.r.Status(); st.Protocol != protocol.Version13 || !st.Registered {
		t.Errorf("Status 应报协议 %s：%+v", protocol.Version13, st)
	}
	// 身份有效：再次启动不重复注册
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.fc.Registers()); n != 1 {
		t.Errorf("身份有效时不该再注册，实际注册 %d 次", n)
	}
}

func TestReregistersWhenStoredProtocolIsOld(t *testing.T) {
	// 升级：状态目录里是 1.0 的 Runner 留下的身份（没有记协议版本，或记的是 1.0）
	for _, oldVersion := range []string{"", protocol.Version} {
		t.Run("旧身份的协议版本="+oldVersion, func(t *testing.T) {
			f := newFixture(t)
			f.fc.Configure(func(s *fakecontrol.Server) { s.UpsertByHostname = true }) // 同真实控制面：按主机名认工位
			if err := f.runUntil(t, "ready"); err != nil {
				t.Fatal(err)
			}
			first, _ := f.store.Load()
			old := *first
			old.Version = oldVersion
			if err := f.store.Save(&old); err != nil {
				t.Fatal(err)
			}
			st := f.r.Status()
			if !st.NeedsRegister || !strings.Contains(st.Reason, "协议版本") || !strings.Contains(st.Reason, protocol.Version13) {
				t.Fatalf("存下的身份是旧协议版本，Status 应提示重新注册：%+v", st)
			}
			if err := f.runUntil(t, "ready"); err != nil {
				t.Fatal(err)
			}
			if n := len(f.fc.Registers()); n != 2 {
				t.Fatalf("升级后应重新注册一次，实际共 %d 次", n)
			}
			again, _ := f.store.Load()
			if again == nil || again.Version != protocol.Version13 {
				t.Fatalf("重新注册后应记下新的协议版本：%+v", again)
			}
			if again.WorkerID != first.WorkerID {
				t.Errorf("重新注册后工位编号应不变：先是 %s，后来 %s", first.WorkerID, again.WorkerID)
			}
			if regs := f.fc.Registers(); regs[1].ProtocolVersion != protocol.ProtocolVersion13 {
				t.Errorf("重新注册的请求应带 protocol_version=1.3：%+v", regs[1])
			}
			// 之后的启动不再重复注册
			if err := f.runUntil(t, "ready"); err != nil {
				t.Fatal(err)
			}
			if n := len(f.fc.Registers()); n != 2 {
				t.Errorf("重新注册过一次之后不该再注册，实际共 %d 次", n)
			}
		})
	}
}

func TestReregisterAfterUpgradeNeedsTicket(t *testing.T) {
	// 升级后第一次启动，手里没有票据：要提示需要票据，不擅自发注册请求
	f := newFixture(t)
	if err := f.runUntil(t, "ready"); err != nil {
		t.Fatal(err)
	}
	id, _ := f.store.Load()
	old := *id
	old.Version = protocol.Version
	_ = f.store.Save(&old)
	f.rebuild("")
	err := f.runOnce(t)
	if !errors.Is(err, ErrNeedTicket) {
		t.Fatalf("err = %v，want ErrNeedTicket", err)
	}
	if n := len(f.fc.Registers()); n != 1 {
		t.Errorf("没有票据不该再发注册请求（仍是最初那一次），实际 %d 次", n)
	}
}

// heartbeatCounts 数一数心跳：带这个任务编号的（任务运行期间）与不带任务的（工位空闲）各多少次。
func heartbeatCounts(fc *fakecontrol.Server, taskID string) (withTask, idle int) {
	for _, c := range fc.Calls() {
		if c.Op != "heartbeat" {
			continue
		}
		body := string(c.Body)
		switch {
		case strings.Contains(body, `"task_id":"`+taskID+`"`):
			withTask++
		case strings.Contains(body, `"task_id":null`):
			idle++
		}
	}
	return withTask, idle
}

// runBlockedTask 让一个不会自己结束的任务跑起来，等到带任务的心跳达到 want 次为止（最多等 deadline），停掉工位，返回这段时间里的心跳次数。
// 等到就停，不按固定时长数：机器负载高的时候定时器会晚，按固定时长数会把正确的节拍误判成太慢。
func runBlockedTask(t *testing.T, f *fixture, workerHeartbeatSec float64, want int, deadline time.Duration) (withTask, idle int) {
	t.Helper()
	f.fc.SetHeartbeatIntervalSec(workerHeartbeatSec)
	never := make(chan struct{})
	defer close(never)
	execs := map[string]executor.Executor{"stub.block": &stubExec{typ: "stub.block", block: never}}
	f.r = f.build(func() (string, error) { return f.fc.Ticket(), nil }, execs, f.client)
	f.fc.Enqueue(&protocol.ClaimedTask{TaskID: "t-hb", Type: "stub.block", Payload: map[string]any{"type": "stub.block"}})
	cancel, errc := f.runAsync(t)
	defer cancel()
	waitEvent(t, f.events, "task_started", 5*time.Second)
	for end := time.Now().Add(deadline); ; time.Sleep(20 * time.Millisecond) {
		withTask, _ = heartbeatCounts(f.fc, "t-hb")
		if withTask >= want || time.Now().After(end) {
			break
		}
	}
	stopRunner(t, cancel, errc)
	return heartbeatCounts(f.fc, "t-hb")
}

func TestTaskHeartbeatIsCappedByConfig(t *testing.T) {
	// 控制面给的工位级节拍是 5 秒，配置的任务心跳上限是 1 秒：任务运行期间带任务的心跳按 1 秒走
	//（认领后立刻一拍，之后每秒一拍）。上限不起作用的话，第二拍要等到第 5 秒，3 秒内等不到
	f := newFixture(t)
	f.cfg.TaskHeartbeat = time.Second
	withTask, _ := runBlockedTask(t, f, 5, 2, 3*time.Second)
	if withTask < 2 {
		t.Errorf("任务心跳的上限是 1 秒：3 秒里带任务的心跳应不止开头一拍，实际 %d 次", withTask)
	}
}

func TestTaskHeartbeatFollowsShorterControlPlaneInterval(t *testing.T) {
	// 控制面给的节拍（1 秒）比配置的上限（这里是直接构造的配置、没有设上限 → 取缺省的 10 秒）短：按控制面的来。
	// 按上限走的话，第二拍要等到第 10 秒，5 秒内等不到
	f := newFixture(t)
	withTask, _ := runBlockedTask(t, f, 1, 2, 5*time.Second)
	if withTask < 2 {
		t.Errorf("控制面的节拍更短：5 秒里带任务的心跳应不止开头一拍，实际 %d 次", withTask)
	}
}

func TestTaskHeartbeatConfigDoesNotChangeIdleHeartbeat(t *testing.T) {
	// 任务心跳的上限设得很短（1 秒）：工位空闲时的心跳仍按控制面给的节拍（这里 5 秒）走，不受这个配置影响
	f := newFixture(t)
	f.cfg.TaskHeartbeat = time.Second
	f.fc.SetHeartbeatIntervalSec(5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- f.r.Run(ctx) }()
	waitEvent(t, f.events, "ready", 5*time.Second)
	time.Sleep(1500 * time.Millisecond)
	cancel()
	select {
	case <-errc:
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有在关停后返回")
	}
	_, idle := heartbeatCounts(f.fc, "none")
	if idle != 1 {
		t.Errorf("启动后报到的空闲心跳应是 1 次（之后按控制面的 5 秒节拍），实际 %d 次", idle)
	}
}
