// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

// 协议 1.3：按任务的短期凭据。任务级请求用它，心跳用工位令牌，401 / 409 按用的是哪种令牌分开处理，
// 凭据只留在内存里（日志要遮掉、任务结束就移除、不交给作业步骤）。

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// credJob 是一个最简单的 ci.job：一步。artifact 非空时把它声明成产物（验收不强制要求有）。
func credJob(step, artifact string) map[string]any {
	job := map[string]any{"steps": []any{map[string]any{"name": "only", "run": step}}}
	if artifact != "" {
		job["artifact"] = map[string]any{"path": artifact}
	}
	return map[string]any{"type": "ci.job", "job": job, "acceptance": map[string]any{
		"tests": map[string]any{"required": false}, "artifact": map[string]any{"required": false},
	}}
}

// 控制面下发了任务级凭据：任务级请求（start、进度、产物、结果）全部改用它，带任务编号的心跳始终用工位令牌。
// 假控制面这边设成「任务级请求只认任务级凭据、任务级凭据不能用在心跳上」，哪一处用错令牌整条路都走不通。
// 作业步骤的环境变量里没有它；任务结束之后它从日志脱敏表里移除，日志里从头到尾没有它。
func TestTaskLevelRequestsUseTaskCredential(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) { s.IssueCredential = true; s.RequireTaskCredential = true })
	claim := f.fc.HandOut(ciTask("t-cred", credJob("env > env.txt", "env.txt")))
	cred := claim.TaskCredential
	if !cred.Usable() {
		t.Fatalf("假控制面没有下发任务级凭据：%+v", cred)
	}
	res := Run(f.deps, claim)
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if !res.RanSteps || res.CredentialRejected {
		t.Errorf("启动过作业步骤的普通任务：RanSteps 应为 true、CredentialRejected 应为 false：%+v", res)
	}
	worker, beats := "Bearer "+f.fc.WorkerToken(), 0
	for _, c := range f.fc.Calls() {
		if c.Op == "heartbeat" {
			beats++
			if c.Auth != worker {
				t.Errorf("带任务编号的心跳应带工位令牌，实际 %q", c.Auth)
			}
			continue
		}
		if c.Auth != "Bearer "+cred.Token {
			t.Errorf("%s 应带任务级凭据，实际 %q", c.Op, c.Auth)
		}
	}
	if beats == 0 {
		t.Error("任务期间应有带任务编号的心跳")
	}
	// 不交给作业步骤：环境变量里没有它
	if art := string(f.fc.State("t-cred").Artifact); strings.Contains(art, cred.Token) {
		t.Errorf("作业步骤的环境变量里出现了任务级凭据：\n%s", art)
	} else if !strings.Contains(art, "PATH=") {
		t.Errorf("产物里应当是环境变量：%q", art)
	}
	// 任务结束：内存里不再有它，脱敏表里也移除了
	if f.deps.Log.Redactor().Registered(cred.Token) {
		t.Error("任务结束后任务级凭据应从脱敏表移除")
	}
	if strings.Contains(f.logs.String(), cred.Token) {
		t.Errorf("日志里出现了任务级凭据：\n%s", f.logs.String())
	}
	if dirExists(t, f.workRoot, "t-cred") {
		t.Error("任务目录没有清理")
	}
}

// 控制面没有下发凭据（或者 1.3 之前的控制面）：一切照旧，全部请求都带工位令牌。
func TestWithoutTaskCredentialEverythingUsesWorkerToken(t *testing.T) {
	f := newFixture(t)
	claim := f.treeTask("t-nocred")
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		return okOutcome(), nil
	}}
	res := Run(f.deps, claim)
	if res.Outcome != Reported || res.CredentialRejected {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	// 替身执行器不启动作业步骤：没有执行过作业步骤
	if res.RanSteps {
		t.Errorf("没有启动过作业步骤的任务不该带 RanSteps：%+v", res)
	}
	worker := "Bearer " + f.fc.WorkerToken()
	for _, c := range f.fc.Calls() {
		if c.Auth != worker {
			t.Errorf("%s 应带工位令牌，实际 %q", c.Op, c.Auth)
		}
	}
}

// 心跳应答里带了新的任务级凭据：换用新的。第一拍心跳（认领后立刻发）之后就都换成新的，旧的一次都不再用。
func TestTaskCredentialRotatedFromHeartbeat(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	next := &protocol.TaskCredential{Token: "tcred-next-PLACEHOLDER-0002", ExpiresAt: "2099-01-02T00:00:00Z"}
	f.fc.Configure(func(s *fakecontrol.Server) {
		s.IssueCredential = true
		s.RequireTaskCredential = true
		s.HeartbeatCredential = next
	})
	claim := f.fc.HandOut(ciTask("t-rot", credJob("echo hi > env.txt", "env.txt")))
	res := Run(f.deps, claim)
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	calls := f.fc.Calls()
	if len(calls) < 2 || calls[0].Op != "heartbeat" {
		t.Fatalf("第一拍应是心跳：%v", f.fc.Ops())
	}
	for _, c := range calls[1:] {
		want := "Bearer " + f.fc.WorkerToken()
		if c.Op != "heartbeat" {
			want = "Bearer " + next.Token
		}
		if c.Auth != want {
			t.Errorf("%s 的令牌不对：%q（want %q）", c.Op, c.Auth, want)
		}
	}
	if strings.Contains(f.logs.String(), next.Token) || f.deps.Log.Redactor().Registered(next.Token) ||
		f.deps.Log.Redactor().Registered(claim.TaskCredential.Token) {
		t.Error("换新前后两张凭据都该在任务结束后从脱敏表移除，并且不进日志")
	}
}

// 用任务级凭据发出的请求被控制面拒绝（401 或 409）：停下这个任务、丢弃本地状态、不再重试。
// 结论是「没有上报 + 凭据被拒」，不是「工位令牌失效」，也不是「租约丢失」；之后不再向控制面发任何东西。
func TestTaskCredentialRejectedStopsTaskWithoutReporting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		op     string // 哪一个任务级请求被拒
		status int
	}{
		{"start 收到 401", "start", 401},
		{"start 收到 409", "start", 409},
		{"进度上报收到 401", "report", 401},
		{"进度上报收到 409", "report", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skipNoShell(t)
			f := newFixture(t)
			f.fc.Configure(func(s *fakecontrol.Server) { s.IssueCredential = true; s.RequireTaskCredential = true })
			f.fc.SetOnce(tc.op, tc.status)
			claim := f.fc.HandOut(ciTask("t-rejected", credJob("sleep 30", "")))
			cred := claim.TaskCredential
			res := Run(f.deps, claim)
			if res.Outcome != Unreported || !res.CredentialRejected || !res.IsInfra {
				t.Fatalf("结论不对：%+v；日志：\n%s", res, f.logs.String())
			}
			if res.Unauthorized {
				t.Error("任务级凭据被拒不是工位令牌失效：不该带 Unauthorized")
			}
			// 被拒的那一次之后不再向控制面发任何东西：没有 /fail、/result，也没有新的进度
			ops := f.fc.Ops()
			seen := false
			for _, op := range ops {
				if op == tc.op && !seen {
					seen = true // 被拒的那一次
					continue
				}
				if seen && op != "heartbeat" {
					t.Errorf("凭据被拒之后不该再发 %s：%v", op, ops)
					break
				}
			}
			if count(ops, "fail") != 0 || count(ops, "result") != 0 {
				t.Errorf("凭据被拒后不该上报：%v", ops)
			}
			logs := f.logs.String()
			if strings.Contains(logs, "租约丢失") || strings.Contains(logs, "工位令牌失效") {
				t.Errorf("不该记成租约丢失或工位令牌失效：\n%s", logs)
			}
			if !strings.Contains(logs, "任务级凭据被控制面拒绝") {
				t.Errorf("应记一条日志说明任务级凭据被拒：\n%s", logs)
			}
			if strings.Contains(logs, cred.Token) {
				t.Errorf("日志里出现了任务级凭据：\n%s", logs)
			}
			if dirExists(t, f.workRoot, "t-rejected") {
				t.Error("本地状态没有丢弃：任务目录还在")
			}
		})
	}
}

// 对照：没有任务级凭据时，工位令牌的 401 照旧是「工位令牌失效」——主循环据此清除身份、重新登记。
func TestWorkerToken401StillMeansUnauthorized(t *testing.T) {
	f := newFixture(t)
	f.fc.SetOnce("start", 401)
	res := Run(f.deps, f.treeTask("t-wt401"))
	if res.Outcome != Unreported || !res.Unauthorized || res.CredentialRejected {
		t.Fatalf("工位令牌的 401 应照旧报 Unauthorized：%+v", res)
	}
}

// 任务级凭据不写进作业进程读得到的文件：作业步骤运行期间，任务目录（连同旁边的辅助目录——工作目录后端没有内核边界，
// 那里作业进程同样读得到）里的每一个普通文件都在测试这一侧读一遍，里面找不到凭据。步骤先写下标记文件，等测试读完再结束。
func TestTaskCredentialNotInTaskDirectory(t *testing.T) {
	skipNoShell(t)
	f := newFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) { s.IssueCredential = true; s.RequireTaskCredential = true })
	id := "t-cred-dir"
	claim := f.fc.HandOut(ciTask(id, credJob("echo started > .scan-started; i=0; while [ ! -f .scan-go ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done", "")))
	cred := claim.TaskCredential
	if !cred.Usable() {
		t.Fatalf("假控制面没有下发任务级凭据：%+v", cred)
	}
	root := filepath.Join(f.workRoot, "task-"+id)
	roots := []string{root, root + ".etc"}
	type scanResult struct {
		files, unreadable int
		found             bool
	}
	scanned := make(chan scanResult, 1)
	go func() {
		var got scanResult
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			started := ""
			_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() && d.Name() == ".scan-started" {
					started = filepath.Dir(p)
				}
				return nil
			})
			if started == "" {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			for _, dir := range roots {
				_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return nil
					}
					if info, err := d.Info(); err != nil || !info.Mode().IsRegular() {
						return nil // 只读普通文件：管道、套接字读不得（会一直等）
					}
					b, err := os.ReadFile(p)
					switch {
					case err == nil:
						got.files++
						if bytes.Contains(b, []byte(cred.Token)) {
							got.found = true
						}
					case os.IsNotExist(err):
						// 列出来之后、读之前刚被删掉的文件：不算
					default:
						got.unreadable++
					}
					return nil
				})
			}
			_ = os.WriteFile(filepath.Join(started, ".scan-go"), nil, 0o600)
			break
		}
		scanned <- got
	}()
	res := Run(f.deps, claim)
	got := <-scanned
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if st := f.fc.State(id); st.Failed != nil {
		t.Errorf("作业步骤应当正常结束（它等测试读完才退出），实际失败：%+v", st.Failed)
	}
	if got.files == 0 {
		t.Fatal("没有读到任务目录里的任何文件（步骤可能没有启动，或者标记文件没有出现）")
	}
	if got.unreadable != 0 {
		t.Errorf("有 %d 个普通文件读不了，没能核对它们的内容", got.unreadable)
	}
	if got.found {
		t.Errorf("任务目录里出现了任务级凭据（读了 %d 个文件）", got.files)
	}
}

// 任务级凭据进日志脱敏表：任务期间哪怕有代码把它整行打进日志，写出来的也是 ***。
func TestTaskCredentialIsScrubbedWhileTaskRuns(t *testing.T) {
	f := newFixture(t)
	f.fc.Configure(func(s *fakecontrol.Server) { s.IssueCredential = true })
	claim := f.treeTask("t-scrub")
	var registered atomic.Bool
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		registered.Store(c.Log.Redactor().Registered(claim.TaskCredential.Token))
		c.Log.Error("测试故意把凭据写进日志：token=" + claim.TaskCredential.Token)
		return okOutcome(), nil
	}}
	res := Run(f.deps, claim)
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if !registered.Load() {
		t.Error("任务期间任务级凭据应在脱敏表里")
	}
	logs := f.logs.String()
	if strings.Contains(logs, claim.TaskCredential.Token) {
		t.Errorf("日志里出现了任务级凭据：\n%s", logs)
	}
	if !strings.Contains(logs, "token=***") {
		t.Errorf("日志里的凭据应被遮掉：\n%s", logs)
	}
}

// 模型 key 取到时进脱敏表，任务结束时移除（否则脱敏表随着任务数不断变大）。
func TestModelKeyRemovedFromRedactorAfterTask(t *testing.T) {
	f := newFixture(t)
	var key string
	var during bool
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		k, err := c.LLMKey(c.Ctx)
		if err != nil {
			return nil, err
		}
		key = k.Key
		during = f.deps.Log.Redactor().Registered(k.Key)
		return okOutcome(), nil
	}}
	res := Run(f.deps, f.treeTask("t-llm"))
	if res.Outcome != Reported {
		t.Fatalf("Outcome = %s（%s），want Reported；日志：\n%s", res.Outcome, res.Err, f.logs.String())
	}
	if key == "" || !during {
		t.Fatalf("任务期间模型 key 应在脱敏表里：key=%q during=%v", key, during)
	}
	if f.deps.Log.Redactor().Registered(key) {
		t.Error("任务结束后模型 key 应从脱敏表移除")
	}
}

// 并发的两个任务拿到同一个模型 key：一个任务结束时不能让另一个任务的日志遮不住。
func TestSharedModelKeyStaysRedactedWhileAnotherTaskRuns(t *testing.T) {
	red := logx.NewRedactor()
	const key = "sk-PLACEHOLDER-shared-0001"
	red.Add(key)
	red.Add(key)
	red.Forget(key) // 第一个任务结束
	if got := red.Scrub("key=" + key); got != "key=***" {
		t.Errorf("另一个任务还在用这个 key，应继续遮：%q", got)
	}
	red.Forget(key) // 第二个任务也结束
	if got := red.Scrub("key=" + key); got != "key="+key {
		t.Errorf("都没有人用了之后不再遮：%q", got)
	}
}

// 开始收尾上报之后，还没有返回的心跳收到 409：这是正常收尾（租约随后就不在工位手里），不记成租约丢失。
// 收尾开始之前的 409 仍然是租约丢失。
func TestHeartbeatConflictAfterFinalizingIsNotLeaseLost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"fencing_conflict","message":"lease not held"}}`))
	}))
	defer srv.Close()
	for _, finalizing := range []bool{false, true} {
		client, err := protocol.New(srv.URL, protocol.Options{})
		if err != nil {
			t.Fatal(err)
		}
		logs := &lockedBuffer{}
		deps := &Deps{Client: client, Token: func() string { return "wtok-PLACEHOLDER-0001" }, Log: logx.New(logs, logx.Debug, nil), HeartbeatInterval: time.Second}
		abort, cancel := context.WithCancel(context.Background())
		r := &run{deps: deps, task: &protocol.ClaimedTask{TaskID: "t-hb409"}, lease: &protocol.Lease{FencingToken: 1}, log: deps.Log,
			abort: abort, cancel: cancel, hbStop: make(chan struct{}), cancelled: make(chan struct{}), handed: make(chan struct{})}
		r.finalizing.Store(finalizing)
		r.heartbeatOnce()
		if finalizing {
			if r.leaseLost.Load() || abort.Err() != nil {
				t.Errorf("收尾期间心跳的 409 不该记成租约丢失：leaseLost=%v ctx=%v", r.leaseLost.Load(), abort.Err())
			}
			if !strings.Contains(logs.String(), "收尾期间的心跳得到 409") {
				t.Errorf("应记一条日志说明这是正常收尾：%s", logs.String())
			}
		} else if !r.leaseLost.Load() || abort.Err() == nil {
			t.Errorf("收尾开始之前的 409 仍应按租约丢失处理：leaseLost=%v ctx=%v", r.leaseLost.Load(), abort.Err())
		}
		cancel()
	}
}

// 整条路上的同一种情况：作业失败，收尾的 /fail 已经被控制面处理（租约已结束），此前停在途中的心跳这时才拿到 409。
// 失败上报的结论不能因此变成「租约丢失」。
func TestInFlightHeartbeat409DuringFailureReportKeepsFailedOutcome(t *testing.T) {
	f := newFixture(t)
	hbGate, failGate := make(chan struct{}), make(chan struct{})
	f.deps.Executors[typeTree] = &probe{typ: typeTree, run: func(c *executor.Context) (*executor.Outcome, error) {
		time.Sleep(150 * time.Millisecond) // 让心跳节拍转起来
		return nil, executor.Fail("这一步失败了")
	}}
	resc := make(chan *Result, 1)
	go func() { resc <- Run(f.deps, f.treeTask("t-fin409")) }()
	waitFor(t, "任务开始", func() bool { return count(f.fc.Ops(), "start") == 1 })
	// 之后的心跳停在假控制面门口；/fail 处理之后租约即结束
	f.fc.Configure(func(s *fakecontrol.Server) {
		s.HeartbeatGate = hbGate
		s.FailReleasesLease = true
		s.FailGate = failGate
	})
	waitFor(t, "有心跳停在途中", func() bool { return f.fc.HeartbeatWaiting() >= 1 })
	ok := false
	for i := 0; i < 500 && !ok; i++ {
		ok = count(f.fc.Ops(), "fail") == 1
		time.Sleep(10 * time.Millisecond)
	}
	if !ok {
		t.Fatalf("失败上报没有到达控制面：%v；日志：\n%s", f.fc.Ops(), f.logs.String())
	}
	close(hbGate) // /fail 已被处理：这些心跳拿到的是 409，而 /fail 的应答还没有回来
	waitFor(t, "Runner 处理了这些 409", func() bool { return strings.Contains(f.logs.String(), "收尾期间的心跳得到 409") })
	close(failGate)
	res := <-resc
	if res.Outcome != Failed || res.IsInfra {
		t.Fatalf("失败上报不应被途中的 409 改写成别的结论：%+v；日志：\n%s", res, f.logs.String())
	}
	if strings.Contains(f.logs.String(), "租约丢失") {
		t.Errorf("收尾期间心跳的 409 不该记成租约丢失：\n%s", f.logs.String())
	}
	if count(f.fc.Ops(), "fail") != 1 {
		t.Errorf("失败只该上报一次：%v", f.fc.Ops())
	}
}

// 交还窗口：向人提问的应答说「租约已交还」，几乎同时，在途的心跳拿到 409。
// 应答回来到标记交还之间，不能让那个 409 看起来像「没有请求在途、也没有交还」而被记成租约丢失。
// 每一轮两个应答几乎同时到达，重复多轮。
func TestTreeReplyHandBackIsMarkedBeforeInFlightCountDrops(t *testing.T) {
	asker := func(c *executor.Context) (*executor.Outcome, error) {
		code, _, _ := apiCall(t, c, http.MethodPost, "/ask", `{"question":{"title":"窗口"}}`)
		if code != 200 {
			return nil, errors.New("提问没有成功")
		}
		return okOutcome(), nil
	}
	const rounds = 150
	for i := 0; i < rounds; i++ {
		fc := newFixture(t)
		f := fc
		r, cleanup := newRun(f.deps, f.treeTask("t-window", "ask"))
		f.deps.Executors[typeTree] = &probe{typ: typeTree, run: asker}
		treeGate, hbGate := make(chan struct{}), make(chan struct{})
		f.fc.Configure(func(s *fakecontrol.Server) { s.TreeGate = treeGate })
		resc := make(chan *Result, 1)
		go func() { resc <- r.execute() }()
		waitFor(t, "提问请求在途", func() bool { return r.handPending.Load() == 1 })
		// 周期心跳先停掉；接下来那一拍由测试自己发，让它也停在假控制面门口。
		// 然后同时放行：控制面先处理提问（租约就此交还），这拍心跳拿到 409，两个应答几乎同时回到 Runner
		r.stopHeartbeats()
		f.fc.Configure(func(s *fakecontrol.Server) { s.HeartbeatGate = hbGate })
		hbDone := make(chan struct{})
		go func() { r.heartbeatOnce(); close(hbDone) }()
		waitFor(t, "心跳停在途中", func() bool { return f.fc.HeartbeatWaiting() >= 1 })
		close(treeGate)
		close(hbGate)
		res := <-resc
		<-hbDone
		if r.leaseLost.Load() || res.Outcome != HandedBack {
			cleanup()
			t.Fatalf("第 %d 轮：提问成功即交还，途中心跳的 409 不是租约丢失：leaseLost=%v res=%+v；日志：\n%s",
				i+1, r.leaseLost.Load(), res, f.logs.String())
		}
		cleanup()
	}
}
