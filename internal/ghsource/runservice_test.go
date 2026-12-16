// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTestRunService 在取消息服务的同一套假服务上再起一个运行服务。
func newTestRunService(t *testing.T) (*fakeGitHub, *RunService) {
	t.Helper()
	srv, f, b := newTestBroker(t)
	s, err := NewRunService(b, srv.URL+"/run/")
	if err != nil {
		t.Fatal(err)
	}
	return f, s
}

// sampleJobAt 是样例消息，其中 SystemVssConnection 端点的地址换成 base（续租与上报结果走作业消息里这个端点的地址）。
func sampleJobAt(base string) string {
	return strings.Replace(sampleJob, "https://pipelines.actions.githubusercontent.com/tenant", base, 1)
}

// giveJobCredentials 按样例消息给 s 记下作业的凭据；作业端点的地址取 s 取任务详情用的地址
// （样例消息里是一个固定的外部地址，不能真的去连）。
func giveJobCredentials(t *testing.T, s *RunService) {
	t.Helper()
	msg := decodeSample(t)
	msg.Resources.Endpoint(EndpointNameSystem).URL = s.base.String()
	if err := s.UseJobCredentials(msg); err != nil {
		t.Fatal(err)
	}
}

// authsOf 给出一批请求带的身份凭据。
func authsOf(reqs []recordedRequest) []string {
	out := make([]string, len(reqs))
	for i, r := range reqs {
		out[i] = r.Auth
	}
	return out
}

// 续租与上报结果用的是作业自己的凭据：作业消息里 SystemVssConnection 端点的地址与访问令牌。
// 还没有记下作业的凭据时不发请求。
func TestUseJobCredentials(t *testing.T) {
	f, s := newTestRunService(t)
	ctx := context.Background()
	if _, err := s.RenewJob(ctx, "plan-1", "job-1"); !errors.Is(err, errNoJobCredentials) {
		t.Fatalf("renew without job credentials: %v", err)
	}
	req := CompleteJobRequest{PlanID: "plan-1", JobID: "job-1", Conclusion: ConclusionSucceeded}
	if err := s.CompleteJobRetry(req); !errors.Is(err, errNoJobCredentials) {
		t.Fatalf("complete without job credentials: %v", err)
	}
	if n := len(f.all()); n != 0 {
		t.Fatalf("%d requests were sent without job credentials", n)
	}

	// 端点地址不带结尾的斜杠：续租与上报结果落在上一级上（与官方客户端的地址解析相同）。
	msg := decodeSample(t)
	msg.Resources.Endpoint(EndpointNameSystem).URL = strings.TrimSuffix(s.base.String(), "run/") + "tenant"
	if err := s.UseJobCredentials(msg); err != nil {
		t.Fatal(err)
	}
	f.route("POST", "/renewjob", rawHandler(200, `{"lockedUntil":"2026-12-12T09:00:00Z"}`))
	f.route("POST", "/completejob", emptyHandler)
	if _, err := s.RenewJob(ctx, "plan-1", "job-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteJob(ctx, req); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range f.all() {
		got = append(got, r.Method+" "+r.Path+" "+r.Auth)
	}
	want := []string{"POST /renewjob Bearer endpoint-auth-two", "POST /completejob Bearer endpoint-auth-two"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests:\n got %v\nwant %v", got, want)
	}

	// 消息里没有这个端点、地址不合法、没有访问令牌：都读不出来，原来记下的不变。
	for name, change := range map[string]func(*JobMessage){
		"no endpoint": func(m *JobMessage) { m.Resources.Endpoints = nil },
		"bad address": func(m *JobMessage) { m.Resources.Endpoint(EndpointNameSystem).URL = "http://runs.example/abc" },
		"no access token": func(m *JobMessage) {
			delete(m.Resources.Endpoint(EndpointNameSystem).Authorization.Parameters, "AccessToken")
		},
	} {
		bad := decodeSample(t)
		change(bad)
		if err := s.UseJobCredentials(bad); !errors.Is(err, ErrBadJobMessage) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.RenewJob(ctx, "plan-1", "job-1"); err != nil {
		t.Errorf("renew after rejected messages: %v", err)
	}
}

func TestRunServiceAcquire(t *testing.T) {
	f, s := newTestRunService(t)
	f.route("POST", "/run/acquirejob", rawHandler(200, sampleJob))
	ctx := context.Background()

	msg, err := s.AcquireJob(ctx, AcquireJobRequest{JobMessageID: "rr-1", RunnerOS: "Linux"})
	if err != nil || !reflect.DeepEqual(msg, decodeSample(t)) {
		t.Fatalf("job = %v, err = %v", msg, err)
	}
	reqs := under(f, "/run/acquirejob")
	if len(reqs) != 1 {
		t.Fatalf("requests = %d", len(reqs))
	}
	if reqs[0].Auth != "Bearer "+fakeToken(1) || reqs[0].UA != "ohpcd-runner test" {
		t.Errorf("auth = %q, user agent = %q", reqs[0].Auth, reqs[0].UA)
	}
	if got := string(reqs[0].Body); got != `{"jobMessageId":"rr-1","runnerOS":"Linux"}` {
		t.Errorf("body = %s", got)
	}

	// 计费归属照任务引用带上。
	if _, err := s.AcquireJob(ctx, AcquireJobRequest{JobMessageID: "rr-2", RunnerOS: "Linux", BillingOwnerID: "o/r"}); err != nil {
		t.Fatal(err)
	}
	if got := string(under(f, "/run/acquirejob")[1].Body); got != `{"jobMessageId":"rr-2","runnerOS":"Linux","billingOwnerId":"o/r"}` {
		t.Errorf("body = %s", got)
	}
}

func TestRunServiceAcquireErrors(t *testing.T) {
	serviceError := func(status int) string {
		return `{"source":"actions-run-service","statusCode":` + strconv.Itoa(status) + `,"errorMessage":"job is gone"}`
	}
	cases := []struct {
		name   string
		status int
		body   string
		check  func(error) bool
	}{
		{"not found", http.StatusNotFound, serviceError(404), func(err error) bool {
			return errors.Is(err, ErrJobNotFound) && strings.Contains(err.Error(), "job is gone")
		}},
		{"already taken", http.StatusConflict, serviceError(409), func(err error) bool {
			return errors.Is(err, ErrJobAlreadyTaken)
		}},
		{"unprocessable", http.StatusUnprocessableEntity, serviceError(422), func(err error) bool {
			return errors.Is(err, ErrJobUnprocessable)
		}},
		{"status in the body wins", http.StatusBadRequest, serviceError(404), func(err error) bool {
			return errors.Is(err, ErrJobNotFound)
		}},
		{"no service body", http.StatusNotFound, `{"message":"Not Found"}`, func(err error) bool {
			return errors.Is(err, ErrJobNotFound)
		}},
		{"other source", http.StatusNotFound, `{"source":"other","statusCode":500,"errorMessage":"x"}`, func(err error) bool {
			return errors.Is(err, ErrJobNotFound) && !strings.Contains(err.Error(), `"source"`)
		}},
		{"server error", http.StatusServiceUnavailable, `upstream`, func(err error) bool {
			return IsStatus(err, 503) && !errors.Is(err, ErrJobNotFound)
		}},
		{"bad message", http.StatusOK, `not json`, func(err error) bool {
			return errors.Is(err, ErrBadJobMessage)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, s := newTestRunService(t)
			f.route("POST", "/run/acquirejob", rawHandler(c.status, c.body))
			msg, err := s.AcquireJob(context.Background(), AcquireJobRequest{JobMessageID: "rr-1", RunnerOS: "Linux"})
			if err == nil || msg != nil || !c.check(err) {
				t.Fatalf("msg = %v, err = %v", msg, err)
			}
		})
	}
}

func TestRunServiceRenew(t *testing.T) {
	f, s := newTestRunService(t)
	giveJobCredentials(t, s)
	ctx := context.Background()
	for _, c := range []struct {
		body string
		want time.Time
	}{
		{`{"lockedUntil":"2026-12-12T09:00:00.1234567+00:00"}`, time.Date(2026, 12, 12, 9, 0, 0, 123456700, time.UTC)},
		{`{"lockedUntil":"2026-12-12T09:00:00Z"}`, time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)},
		{`{"lockedUntil":"2026-12-12T17:00:00.5+08:00"}`, time.Date(2026, 12, 12, 9, 0, 0, 500000000, time.UTC)},
		{`{"lockedUntil":"2026-12-12T09:00:00"}`, time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)},
	} {
		f.route("POST", "/run/renewjob", rawHandler(200, c.body))
		until, err := s.RenewJob(ctx, "plan-1", "job-1")
		if err != nil || !until.Equal(c.want) {
			t.Fatalf("RenewJob(%s) = %v, %v", c.body, until, err)
		}
	}
	reqs := under(f, "/run/renewjob")
	if len(reqs) != 4 {
		t.Fatalf("requests = %d", len(reqs))
	}
	for i, r := range reqs {
		if r.Auth != "Bearer endpoint-auth-two" || string(r.Body) != `{"jobId":"job-1","planId":"plan-1"}` {
			t.Errorf("request %d: %q %s", i, r.Auth, r.Body)
		}
	}

	// 应答里没有可认的时间、任务已经不在了：都是错误。
	f.route("POST", "/run/renewjob", rawHandler(200, `{"lockedUntil":"later"}`))
	if _, err := s.RenewJob(ctx, "plan-1", "job-1"); err == nil {
		t.Error("expected an error for an unreadable time")
	}
	f.route("POST", "/run/renewjob", rawHandler(http.StatusNotFound, `{"source":"actions-run-service","statusCode":404,"errorMessage":"Job not found"}`))
	if _, err := s.RenewJob(ctx, "plan-1", "job-1"); !errors.Is(err, ErrJobNotFound) {
		t.Errorf("renew a missing job: %v", err)
	}
	f.route("POST", "/run/renewjob", rawHandler(http.StatusServiceUnavailable, `upstream`))
	if _, err := s.RenewJob(ctx, "plan-1", "job-1"); !IsStatus(err, 503) || errors.Is(err, ErrJobNotFound) {
		t.Errorf("server error: %v", err)
	}
}

func TestRunServiceComplete(t *testing.T) {
	f, s := newTestRunService(t)
	giveJobCredentials(t, s)
	f.route("POST", "/run/completejob", emptyHandler)
	n := 1
	req := CompleteJobRequest{
		PlanID: "plan-1", JobID: "job-1", Conclusion: ConclusionSucceeded,
		StepResults: []StepResult{{
			ExternalID: "step-1", Number: &n, Name: "build", Type: "run", Status: StepCompleted, Conclusion: ConclusionSucceeded,
			StartedAt: "2026-12-12T09:00:00.0000000Z", CompletedAt: "2026-12-12T09:00:05.0000000Z",
		}},
	}
	if err := s.CompleteJob(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	got := under(f, "/run/completejob")[0]
	if got.Auth != "Bearer endpoint-auth-two" {
		t.Errorf("auth = %q", got.Auth)
	}
	var body map[string]any
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{"outputs", "annotations", "billingOwnerId", "environmentUrl", "infrastructureFailureCategory"} {
		if _, ok := body[absent]; ok {
			t.Errorf("body has %q", absent)
		}
	}
	step := body["stepResults"].([]any)[0].(map[string]any)
	for k, want := range map[string]any{"external_id": "step-1", "number": float64(1), "name": "build", "type": "run",
		"status": "completed", "conclusion": "succeeded", "started_at": "2026-12-12T09:00:00.0000000Z"} {
		if step[k] != want {
			t.Errorf("step[%s] = %v", k, step[k])
		}
	}
	if body["planId"] != "plan-1" || body["jobId"] != "job-1" || body["conclusion"] != "succeeded" {
		t.Errorf("body = %s", got.Body)
	}

	// 用到的字段都带上：计费归属、输出、作业说明、基础设施问题的分类。
	f.route("POST", "/run/completejob", rawHandler(http.StatusNotFound, `{"source":"actions-run-service","statusCode":404,"errorMessage":"Job not found"}`))
	secret := Variable{Value: "1.2"}
	secret.IsSecret = true
	outputs := map[string]Variable{"ver": secret}
	err := s.CompleteJob(context.Background(), CompleteJobRequest{
		PlanID: "plan-1", JobID: "job-1", Conclusion: ConclusionFailed, BillingOwnerID: "o/r",
		Outputs:                       outputs,
		Annotations:                   []Annotation{{Level: AnnotationFailure, Message: "boom", Path: "a.c", IsInfra: true, StartLine: &n, StepNumber: &n}},
		InfrastructureFailureCategory: "WorkerUnavailable",
	})
	if !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("err = %v", err)
	}
	var full struct {
		Outputs     map[string]Variable `json:"outputs"`
		Annotations []Annotation        `json:"annotations"`
		StepResults []StepResult        `json:"stepResults"`
		Billing     string              `json:"billingOwnerId"`
		Category    string              `json:"infrastructureFailureCategory"`
	}
	if err := json.Unmarshal(under(f, "/run/completejob")[1].Body, &full); err != nil {
		t.Fatal(err)
	}
	wantAnnotation := Annotation{Level: AnnotationFailure, Message: "boom", Path: "a.c", IsInfra: true, StartLine: &n, StepNumber: &n}
	if len(full.Outputs) != 1 || full.Outputs["ver"].Value != "1.2" || !full.Outputs["ver"].IsSecret ||
		!reflect.DeepEqual(full.Annotations, []Annotation{wantAnnotation}) || full.StepResults != nil ||
		full.Billing != "o/r" || full.Category != "WorkerUnavailable" {
		t.Errorf("body = %+v", full)
	}
}

func TestServiceTime(t *testing.T) {
	// 官方客户端发的时刻是 UTC、小数部分七位；这里发出的写法与它一致。
	in := time.Date(2026, 12, 12, 17, 5, 9, 123456789, time.FixedZone("CST", 8*3600))
	if got := serviceTime(in); got != "2026-12-12T09:05:09.1234567Z" {
		t.Errorf("serviceTime = %q", got)
	}
	for _, raw := range []string{"2026-12-12T09:05:09.1234567Z", "2026-12-12T09:05:09Z", "2026-12-12T17:05:09.5+08:00", "2026-12-12T09:05:09"} {
		if _, err := parseServiceTime(raw); err != nil {
			t.Errorf("parseServiceTime(%q): %v", raw, err)
		}
	}
	if _, err := parseServiceTime("2026-12-12 09:05:09"); err == nil {
		t.Error("parseServiceTime should reject a space-separated timestamp")
	}
}

func TestNewRunServiceURL(t *testing.T) {
	_, _, b := newTestBroker(t)
	for _, raw := range []string{"", "http://runs.example/run", "https://user:pw@runs.example/run", "https://runs.example/run?x=1"} {
		if _, err := NewRunService(b, raw); err == nil {
			t.Errorf("NewRunService(%q) should fail", raw)
		}
	}
	s, err := NewRunService(b, "https://runs.example/abc")
	if err != nil {
		t.Fatal(err)
	}
	// 基址不带结尾的斜杠时，路径落在上一级——与官方客户端的解析规则相同。
	if got := s.resolve("completejob"); got != "https://runs.example/completejob" {
		t.Errorf("resolve = %q", got)
	}
}
