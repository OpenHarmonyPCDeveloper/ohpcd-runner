// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 结果服务的假地址：作业消息里给的是 <假服务>/results/，接口路径接在它之后（接的规则与运行服务相同）。
const (
	testStepsUpdatePath = "/results/" + pathStepsUpdate
	testStepLogURLPath  = "/results/" + pathStepLogURL
	testJobLogURLPath   = "/results/" + pathJobLogURL
	testStepLogDonePath = "/results/" + pathStepLogDone
	testJobLogDonePath  = "/results/" + pathJobLogDone
)

// newTestResults 在假服务上起一个结果服务：作业消息里带上它的地址，凭据用的是样例消息里 SystemVssConnection 端点的那一份。
func newTestResults(t *testing.T) (*fakeGitHub, *Results, string) {
	t.Helper()
	srv, f, b := newTestBroker(t)
	rs, err := NewRunService(b, srv.URL+"/run/")
	if err != nil {
		t.Fatal(err)
	}
	msg := decodeSample(t)
	msg.Variables[ResultsVariable] = Variable{Value: srv.URL + "/results/"}
	res, err := (&JobRun{Service: rs, Message: msg}).Results()
	if err != nil || res == nil {
		t.Fatalf("Results() = %v, %v", res, err)
	}
	return f, res, srv.URL
}

// shortRetries 把结果服务请求两次尝试之间的等待缩到最短。
func shortRetries(t *testing.T) {
	t.Helper()
	old := resultsRetryWait
	resultsRetryWait = time.Millisecond
	t.Cleanup(func() { resultsRetryWait = old })
}

func TestJobRunResults(t *testing.T) {
	_, _, b := newTestBroker(t)
	rs, err := NewRunService(b, "https://runs.example/run")
	if err != nil {
		t.Fatal(err)
	}
	msg := decodeSample(t)
	run := &JobRun{Service: rs, Message: msg}

	// 消息里没有结果服务的地址：这个作业没有结果服务。
	if res, err := run.Results(); err != nil || res != nil {
		t.Fatalf("without the variable: %v, %v", res, err)
	}
	// 凭据取自 SystemVssConnection 端点授权参数里的 AccessToken（官方客户端按这个名字取，这里不分大小写）；
	// 它不是 runner 自己的访问令牌。
	msg.Variables[ResultsVariable] = Variable{Value: "https://results.example/abc/"}
	res, err := run.Results()
	if err != nil || res == nil || res.auth != "endpoint-auth-two" || res.plan != "plan-1" || res.jobID != "job-1" {
		t.Fatalf("Results() = %+v, %v", res, err)
	}
	if got := res.resolve(pathStepsUpdate); got != "https://results.example/abc/twirp/github.actions.results.api.v1.WorkflowStepUpdateService/WorkflowStepsUpdate" {
		t.Errorf("resolve = %q", got)
	}
	ep := msg.Resources.Endpoint(EndpointNameSystem)
	cred := ep.Authorization.Parameters["AccessToken"]
	delete(ep.Authorization.Parameters, "AccessToken")
	ep.Authorization.Parameters["accesstoken"] = cred
	if res, err := run.Results(); err != nil || res == nil {
		t.Fatalf("with the key in another case: %v, %v", res, err)
	}
	// 端点里没有凭据：同样没有结果服务。
	delete(ep.Authorization.Parameters, "accesstoken")
	if res, err := run.Results(); err != nil || res != nil {
		t.Fatalf("without the credential: %v, %v", res, err)
	}
	// 地址不合法：报错。
	ep.Authorization.Parameters["AccessToken"] = "x"
	msg.Variables[ResultsVariable] = Variable{Value: "http://results.example/abc"}
	if _, err := run.Results(); err == nil {
		t.Error("an insecure address should be rejected")
	}
}

func TestResultsUpdateSteps(t *testing.T) {
	f, res, _ := newTestResults(t)
	f.route("POST", testStepsUpdatePath, rawHandler(200, `{"ok":true}`))
	steps := []ResultStep{
		{ExternalID: "step-a", Number: 1, Name: "Set up job", Status: resultStatusCompleted,
			StartedAt: "2026-12-12T09:00:00.000Z", CompletedAt: "2026-12-12T09:00:01.000Z", Conclusion: resultConclusionSuccess},
		{ExternalID: "step-b", Number: 2, Name: "Run build", Status: resultStatusInProgress},
	}
	if err := res.UpdateSteps(context.Background(), steps, 3); err != nil {
		t.Fatal(err)
	}
	reqs := under(f, testStepsUpdatePath)
	if len(reqs) != 1 || reqs[0].Auth != "Bearer endpoint-auth-two" || reqs[0].UA != "ohpcd-runner test" {
		t.Fatalf("requests = %d, auth = %q", len(reqs), reqs[0].Auth)
	}
	// 字段名是下划线写法，状态与结论是数字；没开始、没结束的时刻不带。
	want := `{"workflow_run_backend_id":"plan-1","workflow_job_run_backend_id":"job-1","change_order":3,"steps":[` +
		`{"external_id":"step-a","number":1,"name":"Set up job","status":6,"started_at":"2026-12-12T09:00:00.000Z",` +
		`"completed_at":"2026-12-12T09:00:01.000Z","conclusion":2},` +
		`{"external_id":"step-b","number":2,"name":"Run build","status":3,"conclusion":0}]}`
	if got := string(reqs[0].Body); got != want {
		t.Errorf("body = %s", got)
	}

	// 应答里 ok 不为真：算失败。
	f.route("POST", testStepsUpdatePath, rawHandler(200, `{"ok":false}`))
	if err := res.UpdateSteps(context.Background(), steps, 4); !errors.Is(err, ErrResultsRejected) {
		t.Errorf("ok=false: %v", err)
	}
}

func TestResultsCallRetries(t *testing.T) {
	shortRetries(t)
	f, res, _ := newTestResults(t)
	left := 2
	f.route("POST", testStepsUpdatePath, func(w http.ResponseWriter, _ *http.Request) {
		if left > 0 {
			left--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	if err := res.UpdateSteps(context.Background(), nil, 1); err != nil {
		t.Fatalf("after two server errors: %v", err)
	}
	if got := len(under(f, testStepsUpdatePath)); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
	// 请求本身被拒绝（400）：不再试。
	f.route("POST", testStepsUpdatePath, rawHandler(http.StatusBadRequest, `{"message":"bad"}`))
	err := res.UpdateSteps(context.Background(), nil, 2)
	if !IsStatus(err, http.StatusBadRequest) || len(under(f, testStepsUpdatePath)) != 4 {
		t.Errorf("err = %v, requests = %d", err, len(under(f, testStepsUpdatePath)))
	}
}

func TestResultsLogUpload(t *testing.T) {
	shortRetries(t)
	f, res, base := newTestResults(t)
	ctx := context.Background()
	f.route("POST", testStepLogURLPath, jsonHandler(200, map[string]any{
		"logs_url": base + "/blob/one?sig=s1", "blob_storage_type": "BLOB_STORAGE_TYPE_UNSPECIFIED", "soft_size_limit": 4096}))
	f.route("POST", testStepLogDonePath, rawHandler(200, `{"ok":true}`))
	f.route("PUT", "/blob/one", emptyHandler)

	target, err := res.logTarget(ctx, "step-a")
	if err != nil || target == nil || target.azure || !strings.HasPrefix(target.url, base+"/blob/one?") {
		t.Fatalf("logTarget = %+v, %v", target, err)
	}
	if got := string(under(f, testStepLogURLPath)[0].Body); got != `{"workflow_job_run_backend_id":"job-1","workflow_run_backend_id":"plan-1","step_backend_id":"step-a"}` {
		t.Errorf("body = %s", got)
	}

	// 只有一块：整块直接上传。上传地址自带凭据，请求里不带 Authorization。
	if err := res.uploadBlock(ctx, target, []byte("a\nb\n"), true, true); err != nil {
		t.Fatal(err)
	}
	puts := under(f, "/blob/one")
	if len(puts) != 1 || puts[0].Auth != "" || puts[0].Query != "sig=s1" || string(puts[0].Body) != "a\nb\n" ||
		puts[0].Header.Get("Content-Type") != "text/plain" || puts[0].Header.Get("X-Ms-Blob-Type") != "" {
		t.Fatalf("single block: %+v", puts)
	}
	if err := res.stepLogDone(ctx, "step-a", 2); err != nil {
		t.Fatal(err)
	}
	assertMetadata(t, under(f, testStepLogDonePath)[0].Body, map[string]any{
		"workflow_run_backend_id": "plan-1", "workflow_job_run_backend_id": "job-1", "step_backend_id": "step-a", "line_count": float64(2)})

	// 分三块：第一块先建一个空的追加块存储再追加内容，中间一块只追加，最后一块追加之后封口。
	for i, c := range []struct {
		data   string
		first  bool
		final  bool
		query  string
		create bool
	}{
		{"1\n", true, false, "sig=s1&comp=appendblock", true},
		{"2\n", false, false, "sig=s1&comp=appendblock", false},
		{"3\n", false, true, "sig=s1&comp=appendblock&seal=true", false},
	} {
		if err := res.uploadBlock(ctx, target, []byte(c.data), c.first, c.final); err != nil {
			t.Fatalf("block %d: %v", i, err)
		}
		puts = under(f, "/blob/one")
		n := len(puts) - 1
		if c.create {
			if puts[n-1].Query != "sig=s1" || len(puts[n-1].Body) != 0 {
				t.Errorf("block %d: the append blob is not created first: %+v", i, puts[n-1])
			}
		}
		if puts[n].Query != c.query || string(puts[n].Body) != c.data || puts[n].Header.Get("X-Ms-Blob-Sealed") != "" {
			t.Errorf("block %d: query = %q, body = %q", i, puts[n].Query, puts[n].Body)
		}
	}

	// Azure 块存储：按它的要求带上请求头。
	f.route("POST", testJobLogURLPath, jsonHandler(200, map[string]any{
		"logs_url": base + "/blob/job?sig=j1", "blob_storage_type": "BLOB_STORAGE_TYPE_AZURE"}))
	f.route("POST", testJobLogDonePath, rawHandler(200, `{"ok":true}`))
	f.route("PUT", "/blob/job", emptyHandler)
	job, err := res.logTarget(ctx, "")
	if err != nil || !job.azure {
		t.Fatalf("job log target = %+v, %v", job, err)
	}
	if got := string(under(f, testJobLogURLPath)[0].Body); got != `{"workflow_job_run_backend_id":"job-1","workflow_run_backend_id":"plan-1"}` {
		t.Errorf("body = %s", got)
	}
	if err := res.uploadBlock(ctx, job, []byte("x\n"), true, true); err != nil {
		t.Fatal(err)
	}
	if err := res.uploadBlock(ctx, job, []byte("y\n"), false, true); err != nil {
		t.Fatal(err)
	}
	puts = under(f, "/blob/job")
	if puts[0].Header.Get("X-Ms-Blob-Type") != "BlockBlob" || puts[1].Header.Get("X-Ms-Blob-Sealed") != "true" ||
		puts[1].Query != "sig=j1&comp=appendblock&seal=true" {
		t.Errorf("azure headers: %q, %q, %q", puts[0].Header.Get("X-Ms-Blob-Type"), puts[1].Header.Get("X-Ms-Blob-Sealed"), puts[1].Query)
	}
	if err := res.jobLogDone(ctx, 5); err != nil {
		t.Fatal(err)
	}
	assertMetadata(t, under(f, testJobLogDonePath)[0].Body, map[string]any{
		"workflow_run_backend_id": "plan-1", "workflow_job_run_backend_id": "job-1", "line_count": float64(5)})
}

// assertMetadata 核对一条日志登记请求：want 里的字段都要对上，uploaded_at 是结果服务的时刻写法，没有别的字段。
func assertMetadata(t *testing.T, body []byte, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if !metadataTime.MatchString(got["uploaded_at"].(string)) {
		t.Errorf("uploaded_at = %v", got["uploaded_at"])
	}
	delete(got, "uploaded_at")
	if len(got) != len(want) {
		t.Errorf("body = %s", body)
		return
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

var metadataTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`)

func TestResultsRejectsBadUploadURL(t *testing.T) {
	shortRetries(t)
	f, res, base := newTestResults(t)
	// 上传地址要用 https（本机回环地址除外）、不带用户名密码与片段；不能用时不上传，错误里也不带出地址。
	for _, bad := range []string{"", "http://blob.example/x?sig=s1", "https://user:pw@blob.example/x", "https://blob.example/x#frag", "ftp://blob.example/x"} {
		before := len(f.all())
		err := res.put(context.Background(), bad, []byte("x"), nil)
		if err == nil || strings.Contains(err.Error(), "sig=") || strings.Contains(err.Error(), "user:pw") {
			t.Errorf("put(%q) = %v", bad, err)
		}
		if len(f.all()) != before {
			t.Errorf("put(%q) sent a request", bad)
		}
	}
	// 本机回环地址的 http 可以用（测试与官方客户端在本机上运行时的情况相同）。
	f.route("PUT", "/blob/loop", emptyHandler)
	if err := res.put(context.Background(), base+"/blob/loop?sig=l", []byte("x"), nil); err != nil {
		t.Errorf("loopback upload: %v", err)
	}
	// 上传时服务端出错：再试，一共至多 blobTries 次。
	left := blobTries + 5
	f.route("PUT", "/blob/retry", func(w http.ResponseWriter, _ *http.Request) {
		if left > 0 {
			left--
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	if err := res.put(context.Background(), base+"/blob/retry?sig=r", []byte("x"), nil); !IsStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("err = %v", err)
	}
	if got := len(under(f, "/blob/retry")); got != blobTries {
		t.Errorf("requests = %d, want %d", got, blobTries)
	}
}

func TestResultsTimeAndStepID(t *testing.T) {
	// 结果服务的时刻是 UTC、小数部分三位（与运行服务的七位不同）。
	in := time.Date(2026, 12, 12, 17, 5, 9, 123456789, time.FixedZone("CST", 8*3600))
	if got := resultsTime(in); got != "2026-12-12T09:05:09.123Z" {
		t.Errorf("resultsTime = %q", got)
	}
	// 步骤编号是随机的小写 UUID（第三段以 4 开头，第四段开头是 8、9、a、b 之一），各步不同。
	seen := map[string]bool{}
	for range 50 {
		id, err := newStepID()
		if err != nil || !stepIDShape.MatchString(id) {
			t.Fatalf("newStepID() = %q, %v", id, err)
		}
		seen[id] = true
	}
	if len(seen) != 50 {
		t.Errorf("distinct ids = %d", len(seen))
	}
	// 执行器的步骤结论与结果服务的数字结论互换。
	for conclusion, want := range map[string]int{
		"success": resultConclusionSuccess, "skipped": resultConclusionSkipped, "cancelled": resultConclusionCancelled,
		"failure": resultConclusionFailure, "timed_out": resultConclusionFailure, "": resultConclusionFailure,
	} {
		if got := resultConclusion(conclusion); got != want {
			t.Errorf("resultConclusion(%q) = %d", conclusion, got)
		}
		if string(jobConclusion(want)) == "" {
			t.Errorf("jobConclusion(%d) is empty", want)
		}
	}
	if jobConclusion(resultConclusionSuccess) != ConclusionSucceeded || jobConclusion(resultConclusionFailure) != ConclusionFailed ||
		jobConclusion(resultConclusionCancelled) != ConclusionCanceled || jobConclusion(resultConclusionSkipped) != ConclusionSkipped {
		t.Error("jobConclusion does not round-trip")
	}
}

var stepIDShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
