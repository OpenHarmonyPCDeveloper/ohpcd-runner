// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package runner

// 同一个任务号并发执行（审计报告「待确认」第 1 条）：控制面把一个本工位正在执行的任务又发了一遍（它那边的记录落后了，
// 或者上一次认领的应答没能送达）时，不开始第二个——两个执行体会写同一个任务目录、抢同一份结果。这一次记一条告警、
// 发一条 duplicate_task 事件、让出租位；任务等租约到期由控制面收回。

import (
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// waitLong：等一个事件的上限。这个用例里有几处要等 Runner 的主循环转一圈，全量测试并行跑、机器很忙时给足余量；
// 该发生的事不发生，等到什么时候都是失败。
const waitLong = 15 * time.Second

func TestDuplicateTaskIDIsNotStartedTwice(t *testing.T) {
	f := longPollFixture(t, 10*time.Second)
	// 控制面把在跑的任务又发了一遍时租约仍然有效：模拟控制面对再次发来的同一个任务沿用原来的栅栏令牌。
	// 缺省行为是换一个新令牌，原来那次执行约 1 秒后的心跳被拒、先停下来——那之后 Runner 再认领到它，开始执行是对的，但就不是这里要验证的情形了。
	f.fc.ResendKeepsFencing = true
	f.cfg.MaxConcurrent = 2
	for _, typ := range []string{"stub.block2", "stub.block3"} {
		f.cfg.Executors[typ] = "x"
	}
	blockA, blockB, blockC := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(blockB)
	defer close(blockC)
	execs := map[string]executor.Executor{
		"stub.block":  &stubExec{typ: "stub.block", block: blockA},
		"stub.block2": &stubExec{typ: "stub.block2", block: blockB},
		"stub.block3": &stubExec{typ: "stub.block3", block: blockC},
	}
	f.r = f.build(func() (string, error) { return f.fc.Ticket(), nil }, execs, f.client)
	enqueue := func(id, typ string) {
		f.fc.Enqueue(&protocol.ClaimedTask{TaskID: id, Type: typ, Payload: map[string]any{"type": typ}})
	}
	cancel, errc := f.runAsync(t)
	defer cancel()
	// 失败时把 Runner 的日志留下来：看得出第二次认领到了没有、第一次执行为什么结束
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Runner 日志：\n%s", f.logs.String())
		}
	})

	// t-dup 开始执行
	enqueue("t-dup", "stub.block")
	if ev := waitEvent(t, f.events, "task_started", waitLong); ev.TaskID != "t-dup" {
		t.Fatalf("先开始的任务不对：%+v", ev)
	}
	// 控制面又把 t-dup 发了一遍：不开始第二个，发一条 duplicate_task 事件、记一条告警。下一次认领什么时候发出由
	// Runner 的主循环决定，这里只等它发生
	enqueue("t-dup", "stub.block")
	ev := waitEvent(t, f.events, "duplicate_task", waitLong)
	if ev.TaskID != "t-dup" || ev.TaskType != "stub.block" || ev.Error == "" {
		t.Fatalf("duplicate_task 事件不对：%+v", ev)
	}
	if !strings.Contains(f.logs.String(), "任务已在运行，不重复执行") {
		t.Errorf("日志里应有一条告警：%s", f.logs.String())
	}
	// 第一次执行收场（控制面换了租约之后它自己会停，或者在这里放行后正常结束）
	close(blockA)
	if done := waitEvent(t, f.events, "task_finished", waitLong); done.TaskID != "t-dup" {
		t.Fatalf("结束的任务不对：%+v", done)
	}
	started, finished := 0, 0
	for _, e := range drainEvents(f.events) {
		switch {
		case e.Event == "task_started" && e.TaskID == "t-dup":
			started++
		case e.Event == "task_finished" && e.TaskID == "t-dup":
			finished++
		case e.Event == "task_started" || e.Event == "task_finished":
			t.Errorf("不该有别的任务开始或结束：%+v", e)
		}
	}
	if started != 0 || finished != 0 {
		t.Errorf("t-dup 不该再开始或结束：多开始 %d 次、多结束 %d 次", started, finished)
	}
	// 让出来的槽位没有丢：两个槽位都能接着跑别的任务
	enqueue("t-o1", "stub.block2")
	enqueue("t-o2", "stub.block3")
	deadline := time.After(waitLong)
	for !hasType(f.r.Status().Running, "t-o1") || !hasType(f.r.Status().Running, "t-o2") {
		select {
		case <-deadline:
			t.Fatalf("两个槽位应都能用，在跑的只有 %v", f.r.Status().Running)
		case <-time.After(10 * time.Millisecond):
		}
	}
	stopRunner(t, cancel, errc)
}
