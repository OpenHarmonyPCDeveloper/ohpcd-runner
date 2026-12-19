// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package task

// 任务结束后的清理（PROTOCOL §3.25）。
//
// 这里不靠「真的删不掉的目录」：把隔离后端包一层，让它前几次回答「没清干净」、目录原样留着——Runner 看到的与
// 真的删不掉时一样（之后对这个目录调用 isolation.Clean 就清得掉）。这样每个平台上结果都一样，也不依赖权限。

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// stuckBackend 包装真实后端：前 refuse 次 Cleanup 什么都不做、直接回答没清干净，之后才交给真实后端。
// 它嵌入的是 isolation.Backend 接口（不是 *WorkspaceBackend）：不会连带带上那个给出原因的 CleanupWithProblem。
type stuckBackend struct {
	isolation.Backend
	refuse int

	mu    sync.Mutex
	times []time.Time // 每次 Cleanup 被调用的时刻
}

func (b *stuckBackend) Cleanup(dir *isolation.TaskDir) bool {
	b.mu.Lock()
	n := len(b.times)
	b.times = append(b.times, time.Now())
	b.mu.Unlock()
	if n < b.refuse {
		return false
	}
	return b.Backend.Cleanup(dir)
}

// calls 是到此刻为止每次 Cleanup 被调用的时刻。
func (b *stuckBackend) calls() []time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]time.Time(nil), b.times...)
}

// stuckRecord 是 OnCleanupStuck 交出来的目录与原因（Runner 平时在这里把目录记进「清理未完成」的名单）。
type stuckRecord struct {
	mu       sync.Mutex
	dirs     []*isolation.TaskDir
	problems []string
}

func (s *stuckRecord) get() ([]*isolation.TaskDir, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*isolation.TaskDir(nil), s.dirs...), append([]string(nil), s.problems...)
}

const typeStub = "stub.ok"

// 清理用例里的重试参数：10 毫秒起、总共 70 毫秒——等 10、20、40 毫秒各再删一次，与缺省的（1 秒起、总共 8 秒，
// 等 1、2、4 秒）次数相同，用例跑得快。
const (
	stubRetryWait   = 10 * time.Millisecond
	stubRetryBudget = 70 * time.Millisecond
)

// newCleanupFixture 在 newFixture 之上把后端换成数得清次数的 stuckBackend（前 refuse 次回答没清干净），重试的等待改小，
// 并记下 OnCleanupStuck 交出来的目录。执行器是一个不起进程的探针（任务类型 typeStub 与 typeTree 共用它），run 为空时
// 交回一个成功的结果。
func newCleanupFixture(t *testing.T, refuse int, run func(c *executor.Context) (*executor.Outcome, error)) (*fixture, *stuckBackend, *stuckRecord) {
	t.Helper()
	f := newFixture(t)
	stuck := &stuckBackend{Backend: f.deps.Backend, refuse: refuse}
	f.deps.Backend = stuck
	f.deps.CleanupRetryWait, f.deps.CleanupRetryBudget = stubRetryWait, stubRetryBudget
	rec := &stuckRecord{}
	f.deps.OnCleanupStuck = func(dir *isolation.TaskDir, problem string) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.dirs = append(rec.dirs, dir)
		rec.problems = append(rec.problems, problem)
	}
	if run == nil {
		run = func(*executor.Context) (*executor.Outcome, error) { return okOutcome(), nil }
	}
	p := &probe{typ: typeStub, run: run}
	f.deps.Executors[typeStub], f.deps.Executors[typeTree] = p, p
	return f, stuck, rec
}

// stubTask 发出一个 typeStub 类型的任务（不带任务树、不要求更高的协议版本）。
func (f *fixture) stubTask(id string) *protocol.ClaimResponse {
	return f.fc.HandOut(&protocol.ClaimedTask{
		TaskID: id, Mode: "inline", Priority: 5, Type: typeStub, Payload: payloadOf(map[string]any{"type": typeStub}),
		IsolationRequirement: isolation.Degraded,
	})
}

// assertRetryGaps 核对每次重试之前等够了下限：第 i 次重试与上一次调用相隔至少 wait·2^i（等待只会更长，不设上限）。
func assertRetryGaps(t *testing.T, calls []time.Time, wait time.Duration) {
	t.Helper()
	for i := 1; i < len(calls); i++ {
		if gap, want := calls[i].Sub(calls[i-1]), wait<<(i-1); gap < want {
			t.Errorf("第 %d 次重试与上一次调用只相隔 %v，应至少 %v（全部时刻：%v）", i, gap, want, calls)
		}
	}
}

// lastReport 是控制面收到的最后一次进度。
func lastReport(t *testing.T, f *fixture, id string) map[string]any {
	t.Helper()
	reps := f.fc.State(id).Reports
	if len(reps) == 0 {
		t.Fatalf("控制面没有收到进度；日志：\n%s", f.logs.String())
	}
	return reps[len(reps)-1]
}

// 第一次没删掉：隔一小会儿再删，删掉了就与平常一样——结果照常上报，最后一次进度里 cleaned=true、不带原因，
// 目录不交给 Runner。
func TestCleanupRetriesThenSucceeds(t *testing.T) {
	f, stuck, rec := newCleanupFixture(t, 2, nil)
	id := "t-retry"
	res := Run(f.deps, f.stubTask(id))
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	calls := stuck.calls()
	if len(calls) != 3 {
		t.Fatalf("应删 3 次（第一次、两次重试），实际 %d 次", len(calls))
	}
	assertRetryGaps(t, calls, stubRetryWait)
	if count(f.fc.Ops(), "result") != 1 {
		t.Errorf("结果应照常上报：调用序列 = %v", f.fc.Ops())
	}
	last := lastReport(t, f, id)
	if last["phase"] != "done" || last["cleaned"] != true {
		t.Errorf("最后一次进度不对：%v", last)
	}
	if _, has := last["clean_error"]; has {
		t.Errorf("重试后清干净了，最后一次进度不该带 clean_error：%v", last)
	}
	if !res.Cleaned || res.CleanError != "" {
		t.Errorf("Result 应说明已清干净：%+v", res)
	}
	if dirs, _ := rec.get(); len(dirs) != 0 {
		t.Errorf("清干净了就不该把目录交给 Runner：%v", dirs)
	}
	if dirExists(t, f.workRoot, id) || auxExists(t, f.workRoot, id) {
		t.Error("重试之后任务目录与辅助目录都不该还在")
	}
}

// 快速重试之后仍然删不掉：结果照常上报（任务的结论由作业结果决定），最后一次进度如实写 cleaned=false 与原因，
// 目录交给 Runner。之后 Runner 对它调用 isolation.Clean 就清得掉。
func TestCleanupStuckReportsResultAndHandsDirToRunner(t *testing.T) {
	f, stuck, rec := newCleanupFixture(t, 1<<30, nil)
	id := "t-stuck"
	res := Run(f.deps, f.stubTask(id))
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported（清理失败不改变任务的结论）；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	calls := stuck.calls()
	if len(calls) != 4 {
		t.Fatalf("应删 4 次（第一次加 3 次重试，再等就超过总上限），实际 %d 次", len(calls))
	}
	assertRetryGaps(t, calls, stubRetryWait)
	if ops := f.fc.Ops(); count(ops, "result") != 1 || count(ops, "fail") != 0 {
		t.Errorf("清理失败不是任务的失败：调用序列 = %v", ops)
	}
	st := f.fc.State(id)
	if st.Result == nil || st.Failed != nil {
		t.Errorf("控制面应收到结果、收不到失败：result=%+v failed=%+v", st.Result, st.Failed)
	}
	host := filepath.Join(f.workRoot, "task-"+id)
	last := lastReport(t, f, id)
	if last["phase"] != "done" || last["cleaned"] != false {
		t.Errorf("最后一次进度应如实写没清干净：%v", last)
	}
	if why, _ := last["clean_error"].(string); !strings.Contains(why, host) {
		t.Errorf("最后一次进度的 clean_error 应写明还在的路径 %s：%v", host, last)
	}
	if res.Cleaned || !strings.Contains(res.CleanError, host) {
		t.Errorf("Result 应说明没清干净，并带原因：%+v", res)
	}
	dirs, problems := rec.get()
	if len(dirs) != 1 || dirs[0].TaskID != id {
		t.Fatalf("应把这一个任务的目录交给 Runner 恰好一次：%v", dirs)
	}
	if problems[0] == "" || problems[0] != res.CleanError {
		t.Errorf("交给 Runner 的原因应与 Result 里的一致：%q / %q", problems[0], res.CleanError)
	}
	// 日志里的字段是 JSON：路径里的反斜杠被转义了，所以只核对文件名那一段
	if logs := f.logs.String(); !strings.Contains(logs, "没能清干净") || !strings.Contains(logs, "task-"+id) {
		t.Errorf("日志应写明没能清干净，并带上是哪个目录：%s", logs)
	}
	// 目录其实只是「没让删」：Runner 之后对它调用 isolation.Clean（真实后端）就清掉了
	if !dirExists(t, f.workRoot, id) {
		t.Error("没清掉的任务目录应还在（Runner 之后要再清它）")
	}
	if out := isolation.Clean(stuck.Backend, dirs[0]); !out.Cleaned {
		t.Errorf("Runner 之后应能把它清掉：%+v", out)
	}
	if dirExists(t, f.workRoot, id) || auxExists(t, f.workRoot, id) {
		t.Error("清掉之后任务目录与辅助目录都不该还在")
	}
}

// 作业失败、清理也失败：失败照常上报（/fail），收尾进度 phase=failed、cleaned=false、带原因；目录同样交给 Runner。
func TestCleanupStuckOnFailureReportsReason(t *testing.T) {
	f, stuck, rec := newCleanupFixture(t, 1<<30, func(*executor.Context) (*executor.Outcome, error) {
		return nil, executor.Fail("作业自己失败了")
	})
	id := "t-stuck-fail"
	res := Run(f.deps, f.stubTask(id))
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("Outcome = %+v，want Failed（不是基础设施错误）；日志：\n%s", res, f.logs.String())
	}
	if len(stuck.calls()) != 4 {
		t.Errorf("应删 4 次，实际 %d 次", len(stuck.calls()))
	}
	ops := f.fc.Ops()
	if count(ops, "fail") != 1 || count(ops, "result") != 0 {
		t.Errorf("调用序列 = %v", ops)
	}
	last := lastReport(t, f, id)
	if last["phase"] != "failed" || last["cleaned"] != false {
		t.Errorf("收尾进度不对：%v", last)
	}
	if why, _ := last["clean_error"].(string); !strings.Contains(why, filepath.Join(f.workRoot, "task-"+id)) {
		t.Errorf("收尾进度的 clean_error 应写明还在的路径：%v", last)
	}
	if dirs, _ := rec.get(); len(dirs) != 1 || dirs[0].TaskID != id {
		t.Errorf("应把这一个任务的目录交给 Runner 恰好一次：%v", dirs)
	}
	if res.Cleaned || res.CleanError == "" {
		t.Errorf("Result 应说明没清干净，并带原因：%+v", res)
	}
}

// 已交还控制面的任务（协议 1.1）只做本地清理：清理失败时同样把目录交给 Runner。不发进度，原因只进日志。
func TestCleanupStuckOnHandBack(t *testing.T) {
	f, stuck, rec := newCleanupFixture(t, 1<<30, func(c *executor.Context) (*executor.Outcome, error) {
		code, _, m := apiCall(t, c, http.MethodPost, "/return", `{"intent":"wait_children","summary":{"note":"已委派两件事"}}`)
		if code != 200 || !executor.HandedBack(c) {
			t.Fatalf("return：%d %v（应已交还）", code, m)
		}
		return okOutcome(), nil
	})
	id := "t-stuck-return"
	res := Run(f.deps, f.treeTask(id, protocol.TreeAPIReturn))
	if res.Outcome != HandedBack || res.HandBack != "return:waiting_children" {
		t.Fatalf("结论 = %s（%q），want handed_back；日志：\n%s", res.Outcome, res.HandBack, f.logs.String())
	}
	if len(stuck.calls()) != 4 {
		t.Errorf("应删 4 次，实际 %d 次", len(stuck.calls()))
	}
	if ops := f.fc.Ops(); count(ops, "result") != 0 || count(ops, "fail") != 0 {
		t.Errorf("交还之后不该再回写：调用序列 = %v", ops)
	}
	if reps := f.fc.State(id).Reports; len(reps) != 0 {
		t.Errorf("这个探针不发进度，交还之后更不该有收尾进度：%v", reps)
	}
	if dirs, _ := rec.get(); len(dirs) != 1 || dirs[0].TaskID != id {
		t.Errorf("应把这一个任务的目录交给 Runner 恰好一次：%v", dirs)
	}
	if res.Cleaned || res.CleanError == "" {
		t.Errorf("Result 应说明没清干净，并带原因：%+v", res)
	}
	if !strings.Contains(f.logs.String(), "没能清干净") {
		t.Errorf("日志应写明没能清干净：\n%s", f.logs.String())
	}
}

// 工位关停（任务上下文已取消）时删不掉：不在这里等、不重试——只删一次就把目录交给 Runner，失败照常报得出去。
func TestCleanupDoesNotRetryWhenWorkerIsStopping(t *testing.T) {
	f, stuck, rec := newCleanupFixture(t, 1<<30, nil)
	signal, stop := context.WithCancel(context.Background())
	f.deps.Signal = signal
	f.deps.Executors[typeStub] = &probe{typ: typeStub, run: func(c *executor.Context) (*executor.Outcome, error) {
		stop()
		<-c.Ctx.Done() // 等任务上下文随着关停信号取消
		return nil, executor.Infra("工位关停，作业中断")
	}}
	id := "t-stopping"
	res := Run(f.deps, f.stubTask(id))
	if res.Outcome != Failed || !res.IsInfra {
		t.Fatalf("Outcome = %+v，want Failed（基础设施错误）；日志：\n%s", res, f.logs.String())
	}
	if n := len(stuck.calls()); n != 1 {
		t.Errorf("任务上下文已取消时不该重试，应只删 1 次，实际 %d 次", n)
	}
	if count(f.fc.Ops(), "fail") != 1 {
		t.Errorf("关停时的失败应照常上报：%v", f.fc.Ops())
	}
	if last := lastReport(t, f, id); last["cleaned"] != false {
		t.Errorf("收尾进度应如实写没清干净：%v", last)
	}
	if dirs, _ := rec.get(); len(dirs) != 1 || dirs[0].TaskID != id {
		t.Errorf("应把这一个任务的目录交给 Runner 恰好一次：%v", dirs)
	}
	if res.Cleaned || res.CleanError == "" {
		t.Errorf("Result 应说明没清干净，并带原因：%+v", res)
	}
}

// 租约丢失（409）：任务不回写任何东西，本地照常清理；这条路的清理是 Run 收尾时做的，删不掉时同样只删一次、把目录交给 Runner。
func TestCleanupDoesNotRetryWhenLeaseIsLost(t *testing.T) {
	f, stuck, rec := newCleanupFixture(t, 1<<30, func(c *executor.Context) (*executor.Outcome, error) {
		if err := c.Report(c.Ctx, map[string]any{"x": 1}); err == nil {
			t.Fatal("假控制面应对进度回 409")
		}
		return nil, executor.Fail("进度报不上去")
	})
	f.fc.SetAlways("report", 409)
	id := "t-stuck-lost"
	res := Run(f.deps, f.stubTask(id))
	if res.Outcome != LeaseLost {
		t.Fatalf("Outcome = %+v，want LeaseLost；日志：\n%s", res, f.logs.String())
	}
	if n := len(stuck.calls()); n != 1 {
		t.Errorf("租约丢失后不该重试，应只删 1 次，实际 %d 次", n)
	}
	if ops := f.fc.Ops(); count(ops, "fail")+count(ops, "result") != 0 {
		t.Errorf("租约丢失后不该有任何任务级回写：%v", ops)
	}
	if dirs, _ := rec.get(); len(dirs) != 1 || dirs[0].TaskID != id {
		t.Errorf("应把这一个任务的目录交给 Runner 恰好一次：%v", dirs)
	}
	if res.Cleaned || res.CleanError == "" {
		t.Errorf("Result 应说明没清干净，并带原因：%+v", res)
	}
}

// 没有建过任务目录的任务（认领应答里的任务号不合规）：也算清干净了，不把任何东西交给 Runner。
func TestResultIsCleanWhenNoDirectoryWasMade(t *testing.T) {
	f, _, rec := newCleanupFixture(t, 1<<30, nil)
	res := Run(f.deps, f.stubTask("../outside"))
	if !res.Cleaned || res.CleanError != "" {
		t.Errorf("没有建过目录的任务算清干净了，也不带原因：Result = %+v", res)
	}
	if dirs, _ := rec.get(); len(dirs) != 0 {
		t.Errorf("没有建过目录就不该把任何东西交给 Runner：%v", dirs)
	}
}

// 工位不接新任务时（清理未完成，Deps.Accepting），任务级心跳如实上报 available=false，即使有空槽；
// 工位恢复接任务之后，下一拍心跳就报 available=true。
func TestTaskHeartbeatAvailableFollowsAccepting(t *testing.T) {
	f := newFixture(t)
	var accepting atomic.Bool
	f.deps.SlotsFree = func() int { return 1 }
	f.deps.Accepting = accepting.Load
	release := make(chan struct{})
	f.deps.Executors[typeStub] = &probe{typ: typeStub, run: func(*executor.Context) (*executor.Outcome, error) {
		<-release
		return okOutcome(), nil
	}}
	id := "t-accepting"
	done := make(chan *Result, 1)
	go func() { done <- Run(f.deps, f.stubTask(id)) }()

	waitTaskHeartbeatAvailable(t, f, id, false)
	accepting.Store(true)
	waitTaskHeartbeatAvailable(t, f, id, true)
	close(release)
	if res := <-done; res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
}

// 没有 Accepting（只跑这一个任务的调用方）时只看空槽：有空槽就报 available=true。
func TestTaskHeartbeatAvailableWithoutAccepting(t *testing.T) {
	f := newFixture(t)
	f.deps.SlotsFree = func() int { return 1 }
	release := make(chan struct{})
	f.deps.Executors[typeStub] = &probe{typ: typeStub, run: func(*executor.Context) (*executor.Outcome, error) {
		<-release
		return okOutcome(), nil
	}}
	id := "t-no-accepting"
	done := make(chan *Result, 1)
	go func() { done <- Run(f.deps, f.stubTask(id)) }()

	waitTaskHeartbeatAvailable(t, f, id, true)
	close(release)
	if res := <-done; res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
}

// waitTaskHeartbeatAvailable 等到控制面收到一拍带这个任务号、available 为 want 的心跳（等到为止，不按时长计数）。
func waitTaskHeartbeatAvailable(t *testing.T, f *fixture, id string, want bool) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		for _, c := range f.fc.Calls() {
			if c.Op != "heartbeat" {
				continue
			}
			var hb protocol.HeartbeatBody
			if json.Unmarshal(c.Body, &hb) != nil || hb.TaskID == nil || *hb.TaskID != id {
				continue
			}
			if hb.Available == want {
				return
			}
		}
		select {
		case <-deadline:
			t.Fatalf("没有等到 available=%v 的任务级心跳；日志：\n%s", want, f.logs.String())
		case <-time.After(5 * time.Millisecond):
		}
	}
}
