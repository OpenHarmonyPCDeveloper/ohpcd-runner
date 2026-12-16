// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fastTimings 是包内测试用的等待时间：都缩到几毫秒。
func fastTimings() ListenTimings {
	return ListenTimings{
		SessionRetry: 20 * time.Millisecond, ConflictLimit: 150 * time.Millisecond, OAuthLimit: time.Second,
		PollErrorMin: 5 * time.Millisecond, PollErrorMax: 10 * time.Millisecond, MaxPollErrors: 4,
		RenewInterval: 50 * time.Millisecond, FirstRenewWait: 5 * time.Millisecond,
		RenewWait: 5 * time.Millisecond, LockGrace: time.Second, ShutdownWait: 2 * time.Second,
	}
}

// script 是取消息接口的应答脚本：按顺序给出前几条应答，用完之后像长轮询那样等着，直到请求被取消，
// 或者又有应答送进来。
type script struct {
	mu       sync.Mutex
	replies  []http.HandlerFunc
	statuses []string      // 每一次取消息带的状态
	pushed   chan struct{} // 有新的应答送进来时通知等着的取消息
}

func newScript() *script {
	return &script{pushed: make(chan struct{}, 1)}
}

// notify 告诉等着的取消息：又有应答了。
func (s *script) notify() {
	select {
	case s.pushed <- struct{}{}:
	default:
	}
}

func (s *script) push(reply http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies = append(s.replies, reply)
	s.notify()
}

// pushFront 把一条应答放到下一位。
func (s *script) pushFront(reply http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies = append([]http.HandlerFunc{reply}, s.replies...)
	s.notify()
}

func (s *script) handler(w http.ResponseWriter, r *http.Request) {
	for {
		s.mu.Lock()
		s.statuses = append(s.statuses, r.URL.Query().Get("status"))
		var reply http.HandlerFunc
		if len(s.replies) > 0 {
			reply, s.replies = s.replies[0], s.replies[1:]
		}
		s.mu.Unlock()
		if reply != nil {
			reply(w, r)
			return
		}
		select {
		case <-time.After(20 * time.Second):
			return
		case <-r.Context().Done():
			return
		case <-s.pushed:
		}
	}
}

// saw 说明到目前为止有没有带着这个状态取过消息。
func (s *script) saw(status string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, got := range s.statuses {
		if got == status {
			return true
		}
	}
	return false
}

func (s *script) polls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.statuses)
}

// backOnline 说明有没有在带着 Busy 取过消息之后、又带着 Online 取过（作业结束之后的第一次取消息）。
func (s *script) backOnline() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	busy := false
	for _, got := range s.statuses {
		if got == RunnerStatusBusy {
			busy = true
		} else if busy && got == RunnerStatusOnline {
			return true
		}
	}
	return false
}

// messageReply 给出一条取消息的应答。
func messageReply(id int, messageType, body string) http.HandlerFunc {
	return jsonHandler(200, map[string]any{"messageId": id, "messageType": messageType, "body": body})
}

func jobRequestReply(runServiceURL string) http.HandlerFunc {
	return jobRequestReplyID("rr-1", runServiceURL)
}

// jobRequestReplyID 给出一条任务引用的应答，编号由调用方给出（同一条任务引用被重复送来时编号相同）。
func jobRequestReplyID(requestID, runServiceURL string) http.HandlerFunc {
	body, _ := json.Marshal(map[string]any{"runner_request_id": requestID, "should_acknowledge": true, "run_service_url": runServiceURL})
	return messageReply(5, MessageJobRequest, string(body))
}

func brokerErrorReply(status int, kind string) http.HandlerFunc {
	return rawHandler(status, `{"source":"actions-broker-listener","errorKind":"`+kind+`","statusCode":`+
		strconv.Itoa(status)+`,"errorMessage":"why"}`)
}

type listenerFixture struct {
	srv    *httptest.Server
	f      *fakeGitHub
	b      *Broker
	msg    *script
	ctx    context.Context
	cancel context.CancelFunc
	errc   chan error

	mu    sync.Mutex
	lines []string
}

func newListenerFixture(t *testing.T) *listenerFixture {
	t.Helper()
	srv, f, b := newTestBroker(t)
	lx := &listenerFixture{srv: srv, f: f, b: b, msg: newScript(), errc: make(chan error, 1)}
	lx.ctx, lx.cancel = context.WithCancel(context.Background())
	t.Cleanup(lx.cancel)
	f.route("POST", "/broker/session", jsonHandler(200, map[string]any{"sessionId": "sess-0001"}))
	f.route("GET", "/broker/message", lx.msg.handler)
	f.route("POST", "/broker/acknowledge", emptyHandler)
	f.route("DELETE", "/broker/session", emptyHandler)
	f.route("POST", "/run/acquirejob", rawHandler(200, sampleJobAt(srv.URL+"/run/")))
	f.route("POST", "/run/renewjob", jsonHandler(200, map[string]any{"lockedUntil": "2026-12-12T09:05:00Z"}))
	f.route("POST", "/run/completejob", emptyHandler)
	return lx
}

// listen 在后台按缺省的等待时间开始取任务；runJob 为空时，收到作业就算测试失败。
func (l *listenerFixture) listen(t *testing.T, runJob func(context.Context, *JobRun)) {
	t.Helper()
	if runJob == nil {
		runJob = func(context.Context, *JobRun) { t.Error("no job was expected") }
	}
	go func() {
		l.errc <- l.b.Listen(l.ctx, ListenOptions{Timings: fastTimings(), Log: l.log, RunJob: runJob})
	}()
}

// listenWith 同上，但等待时间由调用方给出。
func (l *listenerFixture) listenWith(timings ListenTimings) {
	go func() {
		l.errc <- l.b.Listen(l.ctx, ListenOptions{Timings: timings, RunJob: func(context.Context, *JobRun) {}})
	}()
}

func (l *listenerFixture) log(msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, msg)
}

func (l *listenerFixture) logs() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// stop 结束循环并交回它的返回值。
func (l *listenerFixture) stop(t *testing.T) error {
	t.Helper()
	l.cancel()
	select {
	case err := <-l.errc:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Listen did not return")
		return nil
	}
}

// returned 等循环自己结束并交回返回值。
func (l *listenerFixture) returned(t *testing.T) error {
	t.Helper()
	select {
	case err := <-l.errc:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Listen did not return")
		return nil
	}
}

// wait 一直等到 cond 成立；超过时限就判测试失败。
func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// requests 给出按顺序收到的请求（不含换令牌与取消息），形如「方法 路径」。
func (l *listenerFixture) requests() []string {
	var out []string
	for _, r := range l.f.all() {
		if r.Path != "/token" && r.Path != "/broker/message" {
			out = append(out, r.Method+" "+r.Path)
		}
	}
	return out
}

func TestListenRunsJob(t *testing.T) {
	lx := newListenerFixture(t)
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	type result struct {
		ran, sawBusy bool
		jobCtxErr    error
		completeErr  error
	}
	var (
		res result
		mu  sync.Mutex
	)
	ended := make(chan struct{}) // 执行方记下结果之后关闭
	lx.listen(t, func(ctx context.Context, run *JobRun) {
		defer close(ended)
		// 作业运行期间取消息带的是 Busy：服务端据此不再往这台机器派第二个作业。
		deadline := time.Now().Add(5 * time.Second)
		for !lx.msg.saw(RunnerStatusBusy) && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		err := run.Complete(JobResult{Conclusion: ConclusionSucceeded})
		mu.Lock()
		res = result{ran: true, sawBusy: lx.msg.saw(RunnerStatusBusy), jobCtxErr: ctx.Err(), completeErr: err}
		mu.Unlock()
	})
	wait(t, "the job to finish", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	wait(t, "a poll with status Online after the job", func() bool { return lx.msg.backOnline() })
	// 等执行方把结果记下来再停：停下来会取消作业的上下文，在那之后读到的取值说明不了问题
	// （上报结果的请求一到测试就想停，而执行方要在上报返回之后才记下上下文的状态）。
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not return")
	}

	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if !res.ran || !res.sawBusy || res.jobCtxErr != nil || res.completeErr != nil {
		t.Fatalf("%+v", res)
	}
	want := []string{
		"POST /broker/session", "POST /broker/acknowledge", "POST /run/acquirejob", "POST /run/renewjob",
		"POST /run/completejob", "DELETE /broker/session",
	}
	if got := lx.requests(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests:\n got %v\nwant %v", got, want)
	}
	// 取任务详情带的是这台 runner 的会话凭据；续租与上报结果带的是作业自己的凭据（SystemVssConnection 端点的访问令牌）。
	if reqs := under(lx.f, "/run/acquirejob"); len(reqs) != 1 || reqs[0].Auth != "Bearer "+fakeToken(1) {
		t.Errorf("acquire requests = %d, auth = %v", len(reqs), authsOf(reqs))
	}
	for _, path := range []string{"/run/renewjob", "/run/completejob"} {
		if reqs := under(lx.f, path); len(reqs) == 0 {
			t.Errorf("no %s request", path)
		} else if got := authsOf(reqs); len(got) != 1 || got[0] != "Bearer endpoint-auth-two" {
			t.Errorf("%s auth = %v", path, got)
		}
	}
	if body := under(lx.f, "/run/completejob")[0].Body; !strings.Contains(string(body), `"conclusion":"succeeded"`) {
		t.Errorf("complete body = %s", body)
	}
	if logs := lx.logs(); !strings.Contains(logs, "已连上 GitHub，等待任务") || !strings.Contains(logs, "开始跑作业") {
		t.Errorf("logs:\n%s", logs)
	}
}

func TestListenSkipsJobItCannotAcquire(t *testing.T) {
	lx := newListenerFixture(t)
	acquired := 0
	lx.f.route("POST", "/run/acquirejob", func(w http.ResponseWriter, _ *http.Request) {
		acquired++
		if acquired == 1 {
			rawHandler(http.StatusConflict, `{"source":"actions-run-service","statusCode":409,"errorMessage":"Job message already acquired"}`)(w, nil)
			return
		}
		_, _ = w.Write([]byte(sampleJobAt(lx.srv.URL + "/run/")))
	})
	// 第二条是另一个任务引用（编号不同）：第一条取不到任务详情，第二条照常处理。
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lx.msg.push(jobRequestReplyID("rr-2", lx.srv.URL+"/run/"))
	lx.listen(t, func(_ context.Context, run *JobRun) {
		_ = run.Complete(JobResult{Conclusion: ConclusionSucceeded})
	})
	wait(t, "the second job to finish", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if len(under(lx.f, "/run/acquirejob")) != 2 || len(under(lx.f, "/run/completejob")) != 1 {
		t.Errorf("acquire = %d, complete = %d", len(under(lx.f, "/run/acquirejob")), len(under(lx.f, "/run/completejob")))
	}
	if !strings.Contains(lx.logs(), "跳过这条任务引用") {
		t.Errorf("logs:\n%s", lx.logs())
	}
}

func TestListenAbandonsJobWhenFirstRenewFails(t *testing.T) {
	lx := newListenerFixture(t)
	lx.f.route("POST", "/run/renewjob", rawHandler(http.StatusServiceUnavailable, `upstream`))
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	ran := false
	lx.listen(t, func(context.Context, *JobRun) { ran = true })
	// 第一次续租一共试 6 次（1 次加 5 次重试），都不成功之后不再试，作业也不跑。
	wait(t, "the first renewal to be given up", func() bool { return len(under(lx.f, "/run/renewjob")) >= 6 })
	time.Sleep(150 * time.Millisecond)
	if n := len(under(lx.f, "/run/renewjob")); n != 6 {
		t.Errorf("renew requests = %d", n)
	}
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if ran || len(under(lx.f, "/run/completejob")) != 0 {
		t.Fatalf("ran=%v, complete=%d", ran, len(under(lx.f, "/run/completejob")))
	}
	if !strings.Contains(lx.logs(), "第一次续租没有成功，作业") {
		t.Errorf("logs:\n%s", lx.logs())
	}
}

// lostJobFixture 让第一次续租成功、之后的续租都失败（notFound 为真时按「作业已经不在了」应答，否则按服务端出错应答）。
func lostJobFixture(t *testing.T, notFound bool) (*listenerFixture, *bool) {
	t.Helper()
	lx := newListenerFixture(t)
	fail := rawHandler(http.StatusServiceUnavailable, `upstream`)
	if notFound {
		fail = rawHandler(http.StatusNotFound, `{"source":"actions-run-service","statusCode":404,"errorMessage":"Job not found"}`)
	}
	ok := jsonHandler(200, map[string]any{"lockedUntil": time.Now().Add(-2 * time.Second).UTC().Format(time.RFC3339)})
	lx.f.route("POST", "/run/renewjob", func(w http.ResponseWriter, _ *http.Request) {
		if len(under(lx.f, "/run/renewjob")) == 1 { // 第一次成功，之后都不成功
			ok(w, nil)
			return
		}
		fail(w, nil)
	})
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lost := new(bool)
	lx.listen(t, func(ctx context.Context, run *JobRun) {
		// 作业还在跑：续租停下来之后它被取消（同官方客户端——租期失效的作业不再归这台机器，不让它跑完）。
		<-ctx.Done()
		*lost = run.LeaseLost()
		_ = run.Complete(JobResult{Conclusion: ConclusionCanceled})
	})
	return lx, lost
}

// 作业运行期间续租发现作业已经不在了：终止这个作业，并记下「租期失效」（执行作业的一方据此按放弃上报）。
func TestListenStopsJobThatIsGone(t *testing.T) {
	lx, lost := lostJobFixture(t, true)
	wait(t, "the job to be canceled", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if n := len(under(lx.f, "/run/renewjob")); n != 2 || !strings.Contains(lx.logs(), "已经不在了，不再续租") {
		t.Errorf("renew requests = %d, logs:\n%s", n, lx.logs())
	}
	if !*lost || !strings.Contains(lx.logs(), "租期已经失效，终止它") {
		t.Errorf("lease lost = %v, logs:\n%s", *lost, lx.logs())
	}
}

// 作业运行期间续租一直不成功、租期过了宽限期：同上。
func TestListenStopsJobWhenLeaseExpires(t *testing.T) {
	lx, lost := lostJobFixture(t, false)
	wait(t, "the job to be canceled", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if !strings.Contains(lx.logs(), "租期已经过了，不再续租") || !*lost {
		t.Errorf("lease lost = %v, logs:\n%s", *lost, lx.logs())
	}
}

// 作业正常跑完（续租没有停）时不记「租期失效」。
func TestListenDoesNotMarkFinishedJobAsLost(t *testing.T) {
	lx := newListenerFixture(t)
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lost := true
	lx.listen(t, func(_ context.Context, run *JobRun) {
		lost = run.LeaseLost()
		_ = run.Complete(JobResult{Conclusion: ConclusionSucceeded})
	})
	wait(t, "the job to finish", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if lost || strings.Contains(lx.logs(), "租期已经失效") {
		t.Errorf("lease lost = %v, logs:\n%s", lost, lx.logs())
	}
}

// 同一个作业编号又被派发一次时，先结束的那一条不能把后一条的登记删掉（之后发来的取消消息要找得到后一条）。
func TestRemoveJobKeepsLaterRegistration(t *testing.T) {
	b := &Broker{}
	first := b.addJob("job-1", func() {})
	second := b.addJob("job-1", func() {})
	b.removeJob("job-1", first)
	if _, ok := b.jobs["job-1"]; !ok {
		t.Fatal("the later registration was removed")
	}
	b.removeJob("job-1", second)
	if _, ok := b.jobs["job-1"]; ok {
		t.Fatal("the later registration was not removed")
	}
}

func TestListenCancelJob(t *testing.T) {
	lx := newListenerFixture(t)
	jobID := decodeSample(t).JobID
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	// 取消消息在作业开始跑之后才到：应答等到执行方开始跑（runningNow 关闭）才出。
	runningNow := make(chan struct{})
	var cancelWhenRunning http.HandlerFunc
	cancelWhenRunning = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-runningNow:
		case <-r.Context().Done():
			// 这次取消息被打断了：把应答放回去，下一次取消息再出。
			lx.msg.pushFront(cancelWhenRunning)
			return
		}
		messageReply(6, MessageJobCancel, `{"JobId":"`+jobID+`","Timeout":"0:05:00"}`)(w, r)
	}
	lx.msg.push(cancelWhenRunning)
	var (
		jobCtxErr error
		mu        sync.Mutex
	)
	lx.listen(t, func(ctx context.Context, run *JobRun) {
		close(runningNow)
		<-ctx.Done()
		mu.Lock()
		jobCtxErr = ctx.Err()
		mu.Unlock()
		_ = run.Complete(JobResult{Conclusion: ConclusionCanceled})
	})
	wait(t, "the job to finish", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if !errors.Is(jobCtxErr, context.Canceled) {
		t.Fatalf("job context error = %v", jobCtxErr)
	}
	if body := under(lx.f, "/run/completejob")[0].Body; !strings.Contains(string(body), `"conclusion":"canceled"`) {
		t.Errorf("complete body = %s", body)
	}
	if !strings.Contains(lx.logs(), "GitHub 取消了作业") {
		t.Errorf("logs:\n%s", lx.logs())
	}
}

// 作业在第一次续租成功之前被 GitHub 取消：不跑，按「取消」上报（与官方客户端相同）。
func TestListenReportsJobCanceledBeforeItRuns(t *testing.T) {
	lx := newListenerFixture(t)
	lx.f.route("POST", "/run/renewjob", func(w http.ResponseWriter, _ *http.Request) {
		<-time.After(200 * time.Millisecond) // 续租的应答比取消消息晚到
		jsonHandler(200, map[string]any{"lockedUntil": "2026-12-12T09:05:00Z"})(w, nil)
	})
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lx.msg.push(messageReply(6, MessageJobCancel, `{"JobId":"`+decodeSample(t).JobID+`","Timeout":"0:05:00"}`))
	var ran atomic.Bool
	lx.listen(t, func(context.Context, *JobRun) { ran.Store(true) })
	wait(t, "the job to be reported", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	time.Sleep(250 * time.Millisecond) // 等那次续租的应答回来，确认作业没有被跑起来
	if ran.Load() {
		t.Error("the job ran although it was canceled before the first renewal")
	}
	if body := under(lx.f, "/run/completejob")[0].Body; !strings.Contains(string(body), `"conclusion":"canceled"`) {
		t.Errorf("complete body = %s", body)
	}
	if !strings.Contains(lx.logs(), "在第一次续租成功之前被取消") {
		t.Errorf("logs:\n%s", lx.logs())
	}
}

func TestListenRecreatesSession(t *testing.T) {
	lx := newListenerFixture(t)
	lx.msg.push(brokerErrorReply(http.StatusUnauthorized, "RunnerSessionInvalid"))
	lx.listen(t, nil)
	// 等第二个会话建好（循环记下「已连上」）再停：只看到建会话的请求就停的话，会话可能还没建完，停下时就没有会话要结束。
	wait(t, "the session to be recreated", func() bool { return strings.Count(lx.logs(), "已连上 GitHub，等待任务") >= 2 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if n := len(under(lx.f, "/broker/session")); n != 3 { // 两次建立，一次结束
		t.Errorf("session requests = %d", n)
	}
	if !strings.Contains(lx.logs(), "会话已经失效，重新建会话") {
		t.Errorf("logs:\n%s", lx.logs())
	}
}

func TestListenStopsOnFatalPollError(t *testing.T) {
	for _, c := range []struct {
		name string
		kind string
		want error
	}{
		{"runner not found", "RunnerNotFound", ErrRunnerNotFound},
		{"version too old", "RunnerVersionTooOld", ErrVersionTooOld},
	} {
		t.Run(c.name, func(t *testing.T) {
			lx := newListenerFixture(t)
			lx.msg.push(brokerErrorReply(http.StatusForbidden, c.kind))
			lx.listen(t, nil)
			if err := lx.returned(t); !errors.Is(err, c.want) {
				t.Fatalf("Listen returned %v", err)
			}
			// 停下之前先结束会话。
			if got := lx.requests(); len(got) != 2 || got[1] != "DELETE /broker/session" {
				t.Errorf("requests = %v", got)
			}
		})
	}
}

func TestListenRetriesTransientPollErrors(t *testing.T) {
	lx := newListenerFixture(t)
	for i := 0; i < 3; i++ {
		lx.msg.push(rawHandler(http.StatusServiceUnavailable, `upstream`))
	}
	lx.listen(t, nil)
	// 重试之前会换一枚新的访问令牌，所以换令牌的接口被再次调用。
	wait(t, "three retries and a refreshed token", func() bool {
		return len(under(lx.f, "/token")) >= 2 && strings.Contains(lx.logs(), "取消息出错（连续第 3 次）")
	})
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if !strings.Contains(lx.logs(), "取消息出错（连续第 3 次）") {
		t.Errorf("logs:\n%s", lx.logs())
	}
}

// 与 GitHub 连不连得上要告诉宿主（ListenOptions 的 OnReady / OnUnreachable / OnReachable）：建会话失败两次之后连上
// （先说恢复、再说就绪，就绪只说一次），取消息出错两次之后恢复。每出一次错说一次，带着到那一刻连续出错的次数；
// 恢复时说出错期间一共错了几次。
func TestListenNotifiesHostAboutGitHub(t *testing.T) {
	lx := newListenerFixture(t)
	var sessions atomic.Int32
	lx.f.route("POST", "/broker/session", func(w http.ResponseWriter, _ *http.Request) {
		if sessions.Add(1) < 3 {
			rawHandler(http.StatusServiceUnavailable, `upstream`)(w, nil)
			return
		}
		jsonHandler(200, map[string]any{"sessionId": "sess-0001"})(w, nil)
	})
	lx.msg.push(rawHandler(http.StatusServiceUnavailable, `upstream`))
	lx.msg.push(rawHandler(http.StatusServiceUnavailable, `upstream`))
	lx.msg.push(rawHandler(http.StatusOK, `{}`))

	type notice struct {
		kind, what, err string
		attempts        int
		ok              bool // 恢复的通知里：连不上的时长不小于 0
	}
	var mu sync.Mutex
	var got []notice
	go func() {
		lx.errc <- lx.b.Listen(lx.ctx, ListenOptions{Timings: fastTimings(), Log: lx.log, RunJob: func(context.Context, *JobRun) {},
			OnReady: func() { mu.Lock(); got = append(got, notice{kind: "ready"}); mu.Unlock() },
			OnUnreachable: func(what string, err error, attempts int) {
				mu.Lock()
				got = append(got, notice{kind: "down", what: what, attempts: attempts, err: err.Error()})
				mu.Unlock()
			},
			OnReachable: func(attempts int, failedFor time.Duration) {
				mu.Lock()
				got = append(got, notice{kind: "up", attempts: attempts, ok: failedFor >= 0})
				mu.Unlock()
			},
		})
	}()
	wait(t, "seven notices", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 7
	})
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []notice{
		{kind: "down", what: "建会话", attempts: 1}, {kind: "down", what: "建会话", attempts: 2},
		{kind: "up", attempts: 2, ok: true}, {kind: "ready"},
		{kind: "down", what: "取消息", attempts: 1}, {kind: "down", what: "取消息", attempts: 2},
		{kind: "up", attempts: 2, ok: true},
	}
	if len(got) != len(want) {
		t.Fatalf("notices = %+v, want %+v", got, want)
	}
	for i := range want {
		g := got[i]
		g.err = "" // 出错的原文各不相同，下面单独看
		if g != want[i] {
			t.Fatalf("notice %d = %+v, want %+v (all: %+v)", i, got[i], want[i], got)
		}
		if strings.HasPrefix(got[i].kind, "down") && !strings.Contains(got[i].err, "upstream") {
			t.Errorf("notice %d = %+v，出错的说明里应该带服务端给的原因", i, got[i])
		}
	}
}

func TestListenGivesUpAfterTooManyPollErrors(t *testing.T) {
	lx := newListenerFixture(t)
	timings := fastTimings()
	timings.MaxPollErrors = 3
	for i := 0; i < 3; i++ {
		lx.msg.push(rawHandler(http.StatusServiceUnavailable, `upstream`))
	}
	lx.listenWith(timings)
	err := lx.returned(t)
	if !IsStatus(err, 503) || !strings.Contains(err.Error(), "连续出错 3 次") {
		t.Fatalf("Listen returned %v", err)
	}
}

func TestListenSessionCreation(t *testing.T) {
	// 失败两次之后建会话成功：接着取消息。
	t.Run("retries", func(t *testing.T) {
		lx := newListenerFixture(t)
		calls := 0
		lx.f.route("POST", "/broker/session", func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls < 3 {
				rawHandler(http.StatusServiceUnavailable, `upstream`)(w, nil)
				return
			}
			jsonHandler(200, map[string]any{"sessionId": "sess-0001"})(w, nil)
		})
		lx.listen(t, nil)
		wait(t, "the first poll", func() bool { return lx.msg.polls() >= 1 })
		if err := lx.stop(t); !errors.Is(err, context.Canceled) {
			t.Fatalf("Listen returned %v", err)
		}
		if calls != 3 || !strings.Contains(lx.logs(), "建会话没有成功") {
			t.Errorf("calls = %d, logs:\n%s", calls, lx.logs())
		}
	})
	// GitHub 拒绝：不重试。会话一直冲突：试满一段时间之后停下。两者都没有取过消息。
	for _, c := range []struct {
		name   string
		status int
		want   error
	}{
		{"denied", http.StatusForbidden, ErrSessionDenied},
		{"conflict", http.StatusConflict, ErrSessionConflict},
	} {
		t.Run(c.name, func(t *testing.T) {
			lx := newListenerFixture(t)
			lx.f.route("POST", "/broker/session", rawHandler(c.status, `{"message":"no"}`))
			lx.listenWith(fastTimings())
			if err := lx.returned(t); !errors.Is(err, c.want) {
				t.Fatalf("Listen returned %v", err)
			}
			if lx.msg.polls() != 0 {
				t.Errorf("polled %d times without a session", lx.msg.polls())
			}
		})
	}
}

func TestListenIgnoresOtherMessages(t *testing.T) {
	lx := newListenerFixture(t)
	lx.msg.push(messageReply(7, "SomethingNew", `{}`))
	lx.msg.push(messageReply(8, MessageJobRequest, `not json`))
	lx.msg.push(messageReply(9, MessageJobCancel, `{"JobId":"job-not-running","Timeout":"0:05:00"}`))
	lx.msg.push(messageReply(10, MessageForceTokenRefresh, `null`))
	lx.listen(t, nil)
	wait(t, "the token to be refreshed", func() bool { return len(under(lx.f, "/token")) >= 2 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if len(under(lx.f, "/run/acquirejob")) != 0 || len(under(lx.f, "/run/completejob")) != 0 {
		t.Errorf("acquire = %d, complete = %d", len(under(lx.f, "/run/acquirejob")), len(under(lx.f, "/run/completejob")))
	}
	for _, want := range []string{"不认识的消息类型", "任务引用读不出来", "没有在运行，忽略"} {
		if !strings.Contains(lx.logs(), want) {
			t.Errorf("logs have no %q:\n%s", want, lx.logs())
		}
	}
}

func TestListenRequiresRunJob(t *testing.T) {
	_, _, b := newTestBroker(t)
	if err := b.Listen(context.Background(), ListenOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
}

func TestListenReportsFailureWhenJobDoesNot(t *testing.T) {
	lx := newListenerFixture(t)
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lx.listen(t, func(context.Context, *JobRun) {})
	wait(t, "the job to be reported", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	body := under(lx.f, "/run/completejob")[0].Body
	if !strings.Contains(string(body), `"conclusion":"failed"`) || !strings.Contains(string(body), "without reporting a result") {
		t.Errorf("complete body = %s", body)
	}
}

func TestJobRunCompleteOnce(t *testing.T) {
	f, s := newTestRunService(t)
	giveJobCredentials(t, s)
	f.route("POST", "/run/completejob", emptyHandler)
	msg := decodeSample(t)
	run := &JobRun{Service: s, Message: msg}
	if err := run.Complete(JobResult{Conclusion: ConclusionSucceeded}); err != nil || !run.Completed() {
		t.Fatalf("err = %v, completed = %v", err, run.Completed())
	}
	if err := run.Complete(JobResult{Conclusion: ConclusionFailed}); err != nil {
		t.Fatal(err)
	}
	reqs := under(f, "/run/completejob")
	if len(reqs) != 1 {
		t.Fatalf("complete requests = %d", len(reqs))
	}
	var body map[string]any
	if err := json.Unmarshal(reqs[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["planId"] != msg.Plan.PlanID || body["jobId"] != msg.JobID || body["conclusion"] != "succeeded" {
		t.Errorf("body = %v", body)
	}
}

func TestCompleteJobRetry(t *testing.T) {
	f, s := newTestRunService(t)
	giveJobCredentials(t, s)
	req := CompleteJobRequest{PlanID: "plan-1", JobID: "job-1", Conclusion: ConclusionSucceeded}
	// 服务端出错、限流之后成功：一共三次。
	calls := 0
	f.route("POST", "/run/completejob", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		switch calls {
		case 1:
			rawHandler(http.StatusServiceUnavailable, `upstream`)(w, nil)
		case 2:
			rawHandler(http.StatusTooManyRequests, `slow down`)(w, nil)
		default:
			emptyHandler(w, nil)
		}
	})
	if err := s.CompleteJobRetry(req); err != nil || calls != 3 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
	// 不该重试的失败只试一次。
	notFound := rawHandler(http.StatusNotFound, `{"source":"actions-run-service","statusCode":404,"errorMessage":"Job not found"}`)
	f.route("POST", "/run/completejob", notFound)
	calls = 0
	f.route("POST", "/run/completejob", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		notFound(w, nil)
	})
	if err := s.CompleteJobRetry(req); !errors.Is(err, ErrJobNotFound) || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

// 同一条任务引用对应的作业还没有结束时又被送来（服务端与这台机器的状态不一致时才会这样）：不再处理，作业只跑一次。
func TestListenIgnoresRepeatedJobRequest(t *testing.T) {
	lx := newListenerFixture(t)
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	release := make(chan struct{})
	var ran atomic.Int32
	lx.listen(t, func(_ context.Context, run *JobRun) {
		ran.Add(1)
		<-release
		_ = run.Complete(JobResult{Conclusion: ConclusionSucceeded})
	})
	wait(t, "the job to start", func() bool { return ran.Load() == 1 })

	// 作业在跑的时候又送来两次同一条任务引用；每送来一次，等它被处理（之后有一次新的取消息）。
	for i := 0; i < 2; i++ {
		delivered := make(chan struct{}, 1)
		lx.msg.push(func(w http.ResponseWriter, r *http.Request) {
			delivered <- struct{}{}
			jobRequestReply(lx.srv.URL+"/run/")(w, r)
		})
		select {
		case <-delivered:
		case <-time.After(5 * time.Second):
			t.Fatal("the repeated request was not delivered")
		}
		base := lx.msg.polls()
		wait(t, "the poll after the repeat", func() bool { return lx.msg.polls() > base })
	}
	close(release)
	wait(t, "the job to finish", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if ran.Load() != 1 || len(under(lx.f, "/run/acquirejob")) != 1 || len(under(lx.f, "/run/completejob")) != 1 {
		t.Errorf("ran = %d, acquire = %d, complete = %d", ran.Load(),
			len(under(lx.f, "/run/acquirejob")), len(under(lx.f, "/run/completejob")))
	}
}

// 取任务详情的这段时间里不取消息（与官方客户端相同）：GitHub 这时送来的取消消息会留到下一次取消息。
// 作业记下之后、跑完之前，取消息带的状态是 Busy。
func TestListenDoesNotPollWhileAcquiring(t *testing.T) {
	lx := newListenerFixture(t)
	acquired, release := make(chan struct{}), make(chan struct{})
	lx.f.route("POST", "/run/acquirejob", func(w http.ResponseWriter, _ *http.Request) {
		close(acquired)
		<-release
		_, _ = w.Write([]byte(sampleJobAt(lx.srv.URL + "/run/")))
	})
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lx.listen(t, func(_ context.Context, run *JobRun) {
		deadline := time.Now().Add(5 * time.Second)
		for !lx.msg.saw(RunnerStatusBusy) && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		_ = run.Complete(JobResult{Conclusion: ConclusionSucceeded})
	})
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("the job was not acquired")
	}
	if n := lx.msg.polls(); n != 1 {
		t.Errorf("polled %d times while the job was being acquired", n)
	}
	close(release)
	wait(t, "the job to finish", func() bool { return len(under(lx.f, "/run/completejob")) == 1 })
	// 作业结束之后循环还会带着 Online 再取一次消息：等到它来了再停，否则停得早了就看不到这一次。
	wait(t, "a poll with status Online after the job", func() bool { return lx.msg.backOnline() })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if !lx.msg.saw(RunnerStatusBusy) || !lx.msg.backOnline() {
		t.Error("the job did not run with status Busy, or polling did not resume with Online")
	}
}

// 连续跳过任务引用之后等多久：第一次不等，之后是 1 秒、1 秒加一个 0.8 到 1.2 秒、1 秒加三个……最多 60 秒；清零之后从头来。
func TestSkipBackoff(t *testing.T) {
	var s skipBackoff
	if got := s.next(); got != 0 {
		t.Errorf("the first skip waits %v", got)
	}
	if got := s.next(); got != time.Second {
		t.Errorf("the second skip waits %v, want 1s", got)
	}
	if got := s.next(); got < 1799*time.Millisecond || got > 2201*time.Millisecond {
		t.Errorf("the third skip waits %v, want 1.8s to 2.2s", got)
	}
	if got := s.next(); got < 3399*time.Millisecond || got > 4601*time.Millisecond {
		t.Errorf("the fourth skip waits %v, want 3.4s to 4.6s", got)
	}
	var last time.Duration
	for i := 0; i < 20; i++ {
		last = s.next()
	}
	if last != time.Minute {
		t.Errorf("after many skips waits %v, want 1m", last)
	}
	s.reset()
	first, second := s.next(), s.next()
	if first != 0 || second != time.Second {
		t.Errorf("after a reset: %v, %v", first, second)
	}
}

// 任务消息里没有 SystemVssConnection 端点（续租与上报结果要用的地址与凭据）：不跑这个作业。
func TestListenDoesNotRunJobWithoutJobCredentials(t *testing.T) {
	lx := newListenerFixture(t)
	lx.f.route("POST", "/run/acquirejob", rawHandler(200, `{"jobId":"job-1","plan":{"planId":"plan-1"},"timeline":{"id":"tl-1"},"steps":[]}`))
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lx.listen(t, nil)
	wait(t, "the message to be handled", func() bool { return strings.Contains(lx.logs(), "不跑这个作业") })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if n := len(under(lx.f, "/run/acquirejob")); n != 1 {
		t.Errorf("acquire requests = %d", n)
	}
	for _, path := range []string{"/run/renewjob", "/run/completejob"} {
		if n := len(under(lx.f, path)); n != 0 {
			t.Errorf("%s requests = %d", path, n)
		}
	}
}

// 任务消息读不出来（与约定的写法不同）：不跑这个作业，也不上报——作业留在服务端等超时。这一点与官方客户端相同
// （actions/runner 2.339.0 的 Runner.cs 对取任务详情时的其余错误只记录，不按失败上报）；运行记录里写明原因与消息的形状。
func TestListenLeavesJobWhenMessageIsUnreadable(t *testing.T) {
	lx := newListenerFixture(t)
	lx.f.route("POST", "/run/acquirejob", rawHandler(200, `{"jobId":"job-1","plan":{"planId":"plan-1"},"timeline":{"id":"tl-1"},
	  "steps":[{"type":"action","inputs":{"type":2,"map":[{"Key":"script","Value":{"type":9}}]}}]}`))
	lx.msg.push(jobRequestReply(lx.srv.URL + "/run/"))
	lx.listen(t, nil)
	wait(t, "the message to be handled", func() bool { return strings.Contains(lx.logs(), "取任务详情没有成功") })
	if err := lx.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen returned %v", err)
	}
	if logs := lx.logs(); !strings.Contains(logs, "读不出来") || !strings.Contains(logs, "消息的形状") {
		t.Errorf("运行记录里没有写明消息读不出来与它的形状：%s", logs)
	}
	for _, path := range []string{"/run/renewjob", "/run/completejob"} {
		if n := len(under(lx.f, path)); n != 0 {
			t.Errorf("%s requests = %d", path, n)
		}
	}
}

func TestParseServiceTime(t *testing.T) {
	want := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	for _, text := range []string{"2026-12-12T09:00:00Z", "2026-12-12T09:00:00", "2026-12-12T17:00:00+08:00", "2026-12-12T09:00:00.0000000Z"} {
		got, err := parseServiceTime(text)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseServiceTime(%q) = %v, %v", text, got, err)
		}
	}
	if _, err := parseServiceTime("later"); err == nil {
		t.Error("expected an error")
	}
}
