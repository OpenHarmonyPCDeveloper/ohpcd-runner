// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// fakeResults 是一个记住全部请求的假结果服务：接口请求都答应，日志块都收下；登记了的失败照给。
type fakeResults struct {
	mu        sync.Mutex
	reqs      []recordedRequest
	fail      map[string]int  // 「方法 路径」→ 接下来的几次回 503
	failSteps map[string]bool // 这些步骤取不到日志的上传地址
	base      string
	holdPut   chan struct{} // 不为空时，上传日志块的请求都等到它关上（模仿上传很慢）
	held      int           // 正在等着关上的上传请求数
}

func newFakeResults(t *testing.T) *fakeResults {
	f := &fakeResults{fail: map[string]int{}, failSteps: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.base = srv.URL
	return f
}

func (f *fakeResults) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	key := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization"),
		Header: r.Header.Clone(), Body: body})
	n := f.fail[key]
	if n > 0 {
		f.fail[key] = n - 1
	}
	hold := f.holdPut
	if r.Method == http.MethodPut && hold != nil {
		f.held++
	}
	f.mu.Unlock()
	if r.Method == http.MethodPut && hold != nil {
		<-hold
	}
	if n > 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch {
	case r.Method == http.MethodPut:
		w.WriteHeader(http.StatusOK)
	case strings.HasSuffix(r.URL.Path, pathStepLogURL):
		var req signedURLRequest
		_ = json.Unmarshal(body, &req)
		f.mu.Lock()
		broken := f.failSteps[req.StepBackendID]
		f.mu.Unlock()
		if broken {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"logs_url": f.base + "/blob/" + req.StepBackendID + "?sig=s", "blob_storage_type": "BLOB_STORAGE_TYPE_UNSPECIFIED"})
	case strings.HasSuffix(r.URL.Path, pathJobLogURL):
		_ = json.NewEncoder(w).Encode(map[string]string{
			"logs_url": f.base + "/blob/job?sig=s", "blob_storage_type": "BLOB_STORAGE_TYPE_UNSPECIFIED"})
	default: // 步骤状态与日志登记：都答应
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

// all 给出到目前为止收到的全部请求。
func (f *fakeResults) all() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.reqs...)
}

// of 给出某个方法、路径以 suffix 结尾的请求。
func (f *fakeResults) of(method, suffix string) []recordedRequest {
	var out []recordedRequest
	for _, r := range f.all() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

// putsTo 给出上传到某个路径的日志块；puts 给出全部上传。
func (f *fakeResults) putsTo(path string) []recordedRequest {
	var out []recordedRequest
	for _, r := range f.all() {
		if r.Method == http.MethodPut && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeResults) puts() []recordedRequest {
	var out []recordedRequest
	for _, r := range f.all() {
		if r.Method == http.MethodPut {
			out = append(out, r)
		}
	}
	return out
}

// newReporter 在假结果服务上造一个步骤上报器，并收下它写的运行记录。
func newReporter(t *testing.T, f *fakeResults) (*StepReporter, *[]string) {
	t.Helper()
	base, err := serviceURL(f.base + "/results/")
	if err != nil {
		t.Fatal(err)
	}
	res := &Results{api: &api{client: &http.Client{}, red: logx.NewRedactor(), maxBody: 1 << 20}, base: base, plan: "plan-1", jobID: "job-1"}
	res.auth = "job-credential"
	var logs []string
	return NewStepReporter(res, func(msg string) { logs = append(logs, msg) }), &logs
}

// fastReporter 把块的大小缩到 block 字节、各种重试的等待缩到最短（内存里能攒下的上限跟着缩到 block 的两倍）。
func fastReporter(t *testing.T, block int) {
	t.Helper()
	shortRetries(t)
	oldBlock, oldStatus, oldPending := logBlockSize, statusRetryWait, logPendingLimit
	logBlockSize, statusRetryWait, logPendingLimit = block, time.Millisecond, 2*block
	t.Cleanup(func() { logBlockSize, statusRetryWait, logPendingLimit = oldBlock, oldStatus, oldPending })
}

// finish 结束上报，并等上传的协程收工。
func finish(t *testing.T, rep *StepReporter) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := rep.Finish(ctx); err != nil {
		t.Fatal(err)
	}
}

// waitFor 等到条件成立；等太久按失败处理。
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("等得太久")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func decodeUpdates(t *testing.T, reqs []recordedRequest) []stepsUpdateRequest {
	t.Helper()
	out := make([]stepsUpdateRequest, 0, len(reqs))
	for _, r := range reqs {
		var req stepsUpdateRequest
		if err := json.Unmarshal(r.Body, &req); err != nil {
			t.Fatal(err)
		}
		out = append(out, req)
	}
	return out
}

// running：步骤状态上报里有没有把某一步报成进行中。
func running(updates []stepsUpdateRequest, number int) bool {
	for _, u := range updates {
		for _, s := range u.Steps {
			if s.Number == number && s.Status == resultStatusInProgress {
				return true
			}
		}
	}
	return false
}

func TestReporterReportsJob(t *testing.T) {
	f := newFakeResults(t)
	rep, _ := newReporter(t, f)
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	rep.StepStart(0, "Set up job", base)
	rep.StepEnd(0, "success", base.Add(time.Second))
	rep.StepStart(1, "Run build", base.Add(2*time.Second))
	rep.StepOutput(1, []byte("hello\nwor"))
	// 这一步还在跑：GitHub 那边已经能看到它在进行中，日志要等这一步结束（或者攒够一块）才传。
	waitFor(t, func() bool { return running(decodeUpdates(t, f.of("POST", pathStepsUpdate)), 2) })
	if got := len(f.puts()); got != 0 {
		t.Errorf("log blocks sent while the step is running: %d", got)
	}
	rep.StepOutput(1, []byte("ld\n"))
	rep.StepEnd(1, "failure", base.Add(5*time.Second))
	rep.StepStart(2, "Complete job", base.Add(6*time.Second))
	rep.StepEnd(2, "success", base.Add(7*time.Second))
	finish(t, rep)

	results := rep.StepResults()
	ids := []string{results[0].ExternalID, results[1].ExternalID, results[2].ExternalID}

	// 步骤状态：每次上报带截至当时的全部步骤，序号从 1 起每次加一；最后一次是三步的终态。
	updates := decodeUpdates(t, f.of("POST", pathStepsUpdate))
	for i, u := range updates {
		if u.ChangeOrder != i+1 || u.WorkflowRunBackendID != "plan-1" || u.WorkflowJobRunBackendID != "job-1" {
			t.Errorf("update %d: %+v", i, u)
		}
	}
	last := updates[len(updates)-1]
	last.ChangeOrder = 0
	want := stepsUpdateRequest{WorkflowRunBackendID: "plan-1", WorkflowJobRunBackendID: "job-1", Steps: []ResultStep{
		{ExternalID: ids[0], Number: 1, Name: "Set up job", Status: resultStatusCompleted,
			StartedAt: "2026-12-12T09:00:00.000Z", CompletedAt: "2026-12-12T09:00:01.000Z", Conclusion: resultConclusionSuccess},
		{ExternalID: ids[1], Number: 2, Name: "Run build", Status: resultStatusCompleted,
			StartedAt: "2026-12-12T09:00:02.000Z", CompletedAt: "2026-12-12T09:00:05.000Z", Conclusion: resultConclusionFailure},
		{ExternalID: ids[2], Number: 3, Name: "Complete job", Status: resultStatusCompleted,
			StartedAt: "2026-12-12T09:00:06.000Z", CompletedAt: "2026-12-12T09:00:07.000Z", Conclusion: resultConclusionSuccess},
	}}
	if !reflect.DeepEqual(last, want) {
		t.Errorf("last update:\n got %+v\nwant %+v", last, want)
	}
	// 发到结果服务的请求带的是作业的凭据。
	for _, r := range f.all() {
		if r.Method == "POST" && r.Auth != "Bearer job-credential" {
			t.Errorf("%s %s: auth = %q", r.Method, r.Path, r.Auth)
		}
	}

	// 第二步的日志：一行一条，每行前面是这一行到达的时刻；上传地址不带凭据。
	puts := f.putsTo("/blob/" + ids[1])
	if len(puts) != 1 || puts[0].Query != "sig=s" || puts[0].Auth != "" {
		t.Fatalf("step log blocks: %+v", puts)
	}
	lines := splitLog(t, puts[0].Body)
	if len(lines) != 2 || !strings.HasSuffix(lines[0], " hello") || !strings.HasSuffix(lines[1], " world") {
		t.Errorf("step log = %q", lines)
	}
	metas := f.of("POST", pathStepLogDone)
	if len(metas) != 1 || string(metas[0].Body) == "" {
		t.Fatalf("step log metadata: %d", len(metas))
	}
	assertMetadata(t, metas[0].Body, map[string]any{
		"workflow_run_backend_id": "plan-1", "workflow_job_run_backend_id": "job-1", "step_backend_id": ids[1], "line_count": float64(2)})
	// 没有输出的两步不取上传地址，也不上传。
	if got := len(f.of("POST", pathStepLogURL)); got != 1 {
		t.Errorf("signed step log URLs requested: %d, want 1", got)
	}

	// 整个作业的日志是各步输出接起来的一份，另有一份登记。
	job := f.putsTo("/blob/job")
	if len(job) != 1 {
		t.Fatalf("job log blocks: %d", len(job))
	}
	if lines := splitLog(t, job[0].Body); len(lines) != 2 || !strings.HasSuffix(lines[1], " world") {
		t.Errorf("job log = %q", lines)
	}
	assertMetadata(t, f.of("POST", pathJobLogDone)[0].Body, map[string]any{
		"workflow_run_backend_id": "plan-1", "workflow_job_run_backend_id": "job-1", "line_count": float64(2)})

	// 随作业结果交上去的每一步结果：编号、名字、结论与时刻。
	n := 1
	first := StepResult{ExternalID: ids[0], Number: &n, Name: "Set up job", Status: StepCompleted, Conclusion: ConclusionSucceeded,
		StartedAt: "2026-12-12T09:00:00.0000000Z", CompletedAt: "2026-12-12T09:00:01.0000000Z"}
	if got := results[0]; !reflect.DeepEqual(got, first) {
		t.Errorf("step result 1 = %+v", got)
	}
	if results[1].Conclusion != ConclusionFailed || *results[1].Number != 2 || results[2].Conclusion != ConclusionSucceeded {
		t.Errorf("step results = %+v", results)
	}
}

// splitLog 把一份上传的日志按行拆开，并核对每行开头是结果服务的时刻（24 个字符）加一个空格。
func splitLog(t *testing.T, body []byte) []string {
	t.Helper()
	text := strings.TrimSuffix(string(body), "\n")
	if text == "" && len(body) > 0 {
		t.Fatalf("log does not end with a newline: %q", body)
	}
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		if len(line) < 26 || line[24] != ' ' || !metadataTime.MatchString(line[:24]) {
			t.Fatalf("log line without a timestamp: %q", line)
		}
	}
	return lines
}

func TestReporterSplitsLongLogs(t *testing.T) {
	f := newFakeResults(t)
	// 一行是 24 个字符的时刻、一个空格、9 个字符的文字和一个换行，共 35 字节；十行算一块。
	fastReporter(t, 340)
	rep, _ := newReporter(t, f)
	rep.StepStart(1, "Run build", time.Now())
	id := func() string {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		return rep.steps[1].id
	}()
	// 攒够一块就传，不等这一步结束。分块上传时第一块之前要先建一个空的追加块存储，所以头两块各多一次上传。
	for i := 1; i <= 20; i++ {
		rep.StepOutput(1, []byte(fmt.Sprintf("line-%04d\n", i)))
		if i%10 == 0 {
			n := i/10 + 1
			waitFor(t, func() bool { return len(f.putsTo("/blob/"+id)) == n })
		}
	}
	for i := 21; i <= 25; i++ {
		rep.StepOutput(1, []byte(fmt.Sprintf("line-%04d\n", i)))
	}
	rep.StepEnd(1, "success", time.Now())
	finish(t, rep)

	puts := f.putsTo("/blob/" + id)
	if len(puts) != 4 {
		t.Fatalf("log blocks = %d, want 4", len(puts))
	}
	if puts[0].Query != "sig=s" || len(puts[0].Body) != 0 || puts[0].Header.Get("Content-Type") != "text/plain" {
		t.Errorf("the first block should create the append blob first: %+v", puts[0])
	}
	for i, want := range []struct {
		query string
		lines int
	}{
		{"sig=s&comp=appendblock", 10},
		{"sig=s&comp=appendblock", 10},
		{"sig=s&comp=appendblock&seal=true", 5}, // 最后一块追加之后封口
	} {
		p := puts[i+1]
		if p.Query != want.query {
			t.Errorf("block %d: query = %q, want %q", i, p.Query, want.query)
		}
		if lines := splitLog(t, p.Body); len(lines) != want.lines {
			t.Errorf("block %d: %d lines, want %d", i, len(lines), want.lines)
		}
	}
	assertMetadata(t, f.of("POST", pathStepLogDone)[0].Body, map[string]any{
		"workflow_run_backend_id": "plan-1", "workflow_job_run_backend_id": "job-1", "step_backend_id": id, "line_count": float64(25)})
}

func TestReporterGivesUpOnBrokenLogs(t *testing.T) {
	shortRetries(t)
	f := newFakeResults(t)
	rep, logs := newReporter(t, f)
	now := time.Now()
	rep.StepStart(1, "Run build", now)
	rep.StepOutput(1, []byte("hello\n"))
	rep.StepEnd(1, "success", now)
	rep.StepStart(2, "Run test", now)
	rep.StepOutput(2, []byte("bye\n"))
	rep.StepEnd(2, "success", now)
	id := func(step int) string {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		return rep.steps[step].id
	}
	// 第 1 步（页面上的第 2 步）取不到上传地址，第 2 步（页面上的第 3 步）上传时服务端一直出错：
	// 这两步的日志放弃，各只记一行；作业日志与步骤状态照常。
	f.failSteps[id(1)] = true
	f.mu.Lock()
	f.fail["PUT /blob/"+id(2)] = 100
	f.mu.Unlock()
	finish(t, rep)

	if len(*logs) != 2 || !strings.Contains((*logs)[0], "第 2 步的日志") || !strings.Contains((*logs)[1], "第 3 步的日志") {
		t.Errorf("logs = %q", *logs)
	}
	if got := len(f.putsTo("/blob/" + id(1))); got != 0 {
		t.Errorf("step 1: %d blocks sent", got)
	}
	if got := len(f.putsTo("/blob/" + id(2))); got != blobTries {
		t.Errorf("step 2: %d blocks sent, want %d", got, blobTries)
	}
	if got := len(f.of("POST", pathStepLogDone)); got != 0 {
		t.Errorf("step log metadata sent: %d", got)
	}
	if got := len(f.putsTo("/blob/job")); got != 1 {
		t.Errorf("job log blocks = %d", got)
	}
	if got := len(f.of("POST", pathJobLogDone)); got != 1 {
		t.Errorf("job log metadata = %d", got)
	}
}

// settled 等到上报器把到此刻为止的步骤状态报上去（之后它手头没有别的事）。
func settled(t *testing.T, f *fakeResults, updates int) {
	t.Helper()
	waitFor(t, func() bool { return len(f.of("POST", pathStepsUpdate)) == updates })
}

func TestReporterRetriesFinalStatus(t *testing.T) {
	shortRetries(t)
	f := newFakeResults(t)
	rep, logs := newReporter(t, f)
	now := time.Now()
	rep.StepStart(1, "Run build", now)
	settled(t, f, 1)
	rep.StepEnd(1, "success", now)
	settled(t, f, 2)
	// 作业结束时的那次上报先报不上去（每次上报内部试 3 次）：作业结束后隔一会儿再试，试到为止。
	f.mu.Lock()
	f.fail["POST "+testStepsUpdatePath] = resultsTries + 2
	f.mu.Unlock()
	finish(t, rep)
	if got := len(f.of("POST", pathStepsUpdate)); got != 2+resultsTries+3 {
		t.Errorf("status updates = %d, want %d", got, 2+resultsTries+3)
	}
	if len(*logs) != 1 {
		t.Errorf("logs = %q", *logs)
	}

	// 一直报不上去：试满几轮就收工，不拖住作业的收尾。
	f = newFakeResults(t)
	rep, logs = newReporter(t, f)
	rep.StepStart(1, "Run build", now)
	settled(t, f, 1)
	rep.StepEnd(1, "success", now)
	settled(t, f, 2)
	f.mu.Lock()
	f.fail["POST "+testStepsUpdatePath] = 100
	f.mu.Unlock()
	finish(t, rep)
	if got := len(f.of("POST", pathStepsUpdate)); got != 2+resultsTries*(finalRounds+1) {
		t.Errorf("status updates = %d, want %d", got, 2+resultsTries*(finalRounds+1))
	}
	if !strings.Contains(strings.Join(*logs, "\n"), "上报步骤状态没有成功") {
		t.Errorf("logs = %q", *logs)
	}
}

func TestReporterFinishWithoutStepEnd(t *testing.T) {
	f := newFakeResults(t)
	rep, _ := newReporter(t, f)
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	rep.StepStart(1, "Run build", base)
	rep.StepOutput(1, []byte("half a line"))
	finish(t, rep)

	// 作业没有走到这一步的结束：它按已取消记下，没写完的最后一行也传上去。
	results := rep.StepResults()
	if len(results) != 1 || results[0].Conclusion != ConclusionCanceled || results[0].CompletedAt == "" {
		t.Fatalf("step results = %+v", results)
	}
	updates := decodeUpdates(t, f.of("POST", pathStepsUpdate))
	last := updates[len(updates)-1].Steps[0]
	if last.Status != resultStatusCompleted || last.Conclusion != resultConclusionCancelled || last.CompletedAt == "" {
		t.Errorf("last step status = %+v", last)
	}
	lines := splitLog(t, f.putsTo("/blob/" + results[0].ExternalID)[0].Body)
	if len(lines) != 1 || !strings.HasSuffix(lines[0], " half a line") {
		t.Errorf("step log = %q", lines)
	}
	// 步骤编号的形状、每一步的编号都比步骤序号大一。
	if !stepIDShape.MatchString(results[0].ExternalID) || *results[0].Number != 2 {
		t.Errorf("step id = %q, number = %d", results[0].ExternalID, *results[0].Number)
	}
}

func TestReporterWithoutOutput(t *testing.T) {
	f := newFakeResults(t)
	rep, _ := newReporter(t, f)
	now := time.Now()
	rep.StepStart(1, "Run build", now)
	rep.StepEnd(1, "skipped", now)
	finish(t, rep)
	// 一步输出都没有：不取上传地址，也不上传空日志（同官方客户端）。
	if got := len(f.of("POST", pathStepLogURL)) + len(f.of("POST", pathJobLogURL)) + len(f.puts()); got != 0 {
		t.Errorf("log requests = %d", got)
	}
	if got := decodeUpdates(t, f.of("POST", pathStepsUpdate)); len(got) == 0 {
		t.Error("no status update was sent")
	} else if s := got[len(got)-1].Steps[0]; s.Conclusion != resultConclusionSkipped {
		t.Errorf("step = %+v", s)
	}
}

// 空的 *StepReporter 当执行器的观察者用（没有结果服务的作业）：每个方法都什么也不做，不出错。
func TestNilReporterDoesNothing(t *testing.T) {
	var rep *StepReporter
	var observer executor.StepObserver = rep
	at := time.Now()
	observer.StepStart(0, "Set up job", at)
	observer.StepOutput(0, []byte("line\n"))
	observer.StepEnd(0, "success", at)
	if err := rep.Finish(context.Background()); err != nil {
		t.Fatalf("Finish = %v", err)
	}
	if rep.StepResults() != nil {
		t.Errorf("StepResults = %+v，应该是空", rep.StepResults())
	}
}

// 上传跟不上输出时，内存里攒下的日志有上限：超出的输出不留在内存里，传走的块末尾有一行说明（算进行数）；
// 上传恢复之后照常传。
func TestReporterDropsOutputItCannotKeepUpWith(t *testing.T) {
	f := newFakeResults(t)
	// 一行是 24 个字符的时刻、一个空格、9 个字符的文字和一个换行，共 35 字节；十行算一块，内存里最多攒二十行。
	fastReporter(t, 340)
	f.holdPut = make(chan struct{})
	rep, _ := newReporter(t, f)
	rep.StepStart(1, "Run build", time.Now())
	for i := 1; i <= 10; i++ {
		rep.StepOutput(1, []byte(fmt.Sprintf("line-%04d\n", i)))
	}
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.held >= 1 })
	// 上传一直卡着，这时又来了一百行：留在内存里的不超过上限，其余的只计数。
	for i := 11; i <= 110; i++ {
		rep.StepOutput(1, []byte(fmt.Sprintf("line-%04d\n", i)))
	}
	rep.StepEnd(1, "success", time.Now())
	rep.mu.Lock()
	pending := rep.steps[1].log.buf.Len()
	rep.mu.Unlock()
	if pending > 20*35 {
		t.Fatalf("这一步的日志在内存里留了 %d 字节，至多 %d 字节", pending, 20*35)
	}
	close(f.holdPut)
	finish(t, rep)

	results := rep.StepResults()
	puts := f.putsTo("/blob/" + results[0].ExternalID)
	if len(puts) < 2 {
		t.Fatalf("step log blocks = %d", len(puts))
	}
	lines := splitLog(t, puts[len(puts)-1].Body)
	last := lines[len(lines)-1]
	// 后来的九百字节（九十行，每行十个字节）里留下二十行，其余八十行（八百字节）没有留下
	if !strings.HasSuffix(last, " The runner dropped 800 bytes of log output because it could not be uploaded to GitHub fast enough.") {
		t.Errorf("最后一块的末尾应该说明丢掉了多少输出：%q", last)
	}
	if len(lines) != 21 { // 留下的二十行加一行说明
		t.Errorf("最后一块有 %d 行，应该是 21 行", len(lines))
	}
	assertMetadata(t, f.of("POST", pathStepLogDone)[0].Body, map[string]any{
		"workflow_run_backend_id": "plan-1", "workflow_job_run_backend_id": "job-1", "step_backend_id": results[0].ExternalID,
		"line_count": float64(10 + 21)})
	// 作业的日志同样有上限：卡住的那段时间里留下的不超过二十行，末尾有一行说明
	jobPuts := f.putsTo("/blob/job")
	jobLines := splitLog(t, jobPuts[len(jobPuts)-1].Body)
	if len(jobLines) > 21 || !strings.Contains(jobLines[len(jobLines)-1], "The runner dropped") {
		t.Errorf("作业日志的最后一块 = %q", jobLines)
	}
}

// 作业结束之后到达的输出不再收（留着只会占内存）。
func TestReporterIgnoresOutputAfterFinish(t *testing.T) {
	f := newFakeResults(t)
	rep, _ := newReporter(t, f)
	now := time.Now()
	rep.StepStart(1, "Run build", now)
	rep.StepOutput(1, []byte("bye\n"))
	rep.StepEnd(1, "success", now)
	finish(t, rep)
	puts := len(f.puts())

	rep.StepOutput(1, []byte("late\n"))
	rep.mu.Lock()
	step, job := rep.steps[1].log.buf.Len(), rep.jobLog.buf.Len()
	rep.mu.Unlock()
	if step != 0 || job != 0 {
		t.Errorf("作业结束后到达的输出被留了下来：这一步 %d 字节，作业 %d 字节", step, job)
	}
	if got := len(f.puts()); got != puts {
		t.Errorf("作业结束后又上传了 %d 块", got-puts)
	}
}
