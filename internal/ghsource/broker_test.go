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
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTestBroker 起一套假服务：取消息服务与换令牌在同一个假服务器的不同路径下。
func newTestBroker(t *testing.T) (*httptest.Server, *fakeGitHub, *Broker) {
	t.Helper()
	f := &fakeGitHub{}
	srv, client := f.serve(t)
	f.route("POST", "/token", jsonHandler(200, map[string]any{
		"access_token": fakeToken(1), "expires_in": 3600, "token_type": "Bearer"}))
	key, _ := NewKey()
	reg := &Registration{
		RunnerID: 42, Name: "ohpcd-test", Version: CompatVersion, OSLabel: DefaultOSLabel, ArchLabel: DefaultArchLabel,
		Flow: FlowV2, ServerURL: srv.URL + "/broker/", AuthURL: srv.URL + "/token", ClientID: testClientID, UsePSS: true,
	}
	b, err := NewBroker(reg, key, BrokerOptions{Client: client, UserAgent: "ohpcd-runner test", SessionName: "box (PID: 7)"})
	if err != nil {
		t.Fatal(err)
	}
	return srv, f, b
}

// under 取出打到某个路径上的请求。
func under(f *fakeGitHub, path string) []recordedRequest {
	var out []recordedRequest
	for _, r := range f.all() {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// all 给出到目前为止收到的全部请求。
func (f *fakeGitHub) all() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

// rawHandler 按给定的状态码与原文应答。
func rawHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func emptyHandler(w http.ResponseWriter, _ *http.Request) {}

func TestBrokerSessionLifecycle(t *testing.T) {
	_, f, b := newTestBroker(t)
	f.route("POST", "/broker/session", jsonHandler(200, map[string]any{"sessionId": "sess-0001"}))
	f.route("GET", "/broker/message", emptyHandler)
	f.route("POST", "/broker/acknowledge", emptyHandler)
	f.route("DELETE", "/broker/session", emptyHandler)
	ctx := context.Background()

	if err := b.CreateSession(ctx); err != nil {
		t.Fatal(err)
	}
	if b.SessionID() != "sess-0001" {
		t.Fatalf("session id = %q", b.SessionID())
	}
	reqs := under(f, "/broker/session")
	if len(reqs) != 1 {
		t.Fatalf("session requests = %d", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodPost || r.Auth != "Bearer "+fakeToken(1) || r.UA != "ohpcd-runner test" {
		t.Errorf("session request: %s %q %q", r.Method, r.Auth, r.UA)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type = %q", ct)
	}
	var body struct {
		OwnerName     string         `json:"ownerName"`
		BrokerSession bool           `json:"brokerSession"`
		Agent         map[string]any `json:"agent"`
	}
	if err := json.Unmarshal(r.Body, &body); err != nil {
		t.Fatal(err)
	}
	wantAgent := map[string]any{"id": float64(42), "name": "ohpcd-test", "version": CompatVersion, "osDescription": "ohpcd-runner test"}
	if body.OwnerName != "box (PID: 7)" || !body.BrokerSession || !reflect.DeepEqual(body.Agent, wantAgent) {
		t.Errorf("session body = %s", r.Body)
	}

	// 没有消息：应答是空的。
	msg, err := b.GetMessage(ctx, RunnerStatusOnline)
	if err != nil || msg != nil {
		t.Fatalf("empty message: %v %v", msg, err)
	}
	mreq := under(f, "/broker/message")[0]
	if mreq.Method != http.MethodGet || mreq.Auth != "Bearer "+fakeToken(1) {
		t.Errorf("message request: %s %q", mreq.Method, mreq.Auth)
	}
	q, err := url.ParseQuery(mreq.Query)
	if err != nil {
		t.Fatal(err)
	}
	wantQuery := url.Values{"sessionId": {"sess-0001"}, "status": {"Online"}, "runnerVersion": {CompatVersion},
		"os": {"Linux"}, "architecture": {"X64"}, "disableUpdate": {"false"}}
	if !reflect.DeepEqual(q, wantQuery) {
		t.Errorf("message query = %v", q)
	}

	// 有消息：一条任务引用。
	f.route("GET", "/broker/message", jsonHandler(200, map[string]any{
		"messageId": 5, "messageType": "RunnerJobRequest",
		"body": `{"runner_request_id":"rr-1","should_acknowledge":true,"run_service_url":"https://runs.example/abc","billing_owner_id":"o/r"}`}))
	if msg, err = b.GetMessage(ctx, RunnerStatusBusy); err != nil {
		t.Fatal(err)
	}
	if msg.MessageID != 5 || msg.MessageType != MessageJobRequest {
		t.Fatalf("message = %+v", msg)
	}
	ref, err := msg.JobRequest()
	if err != nil || ref.RunnerRequestID != "rr-1" || !ref.ShouldAcknowledge ||
		ref.RunServiceURL != "https://runs.example/abc" || ref.BillingOwnerID != "o/r" {
		t.Fatalf("job request = %+v %v", ref, err)
	}

	// 确认收到：查询串与取消息相同（不带 disableUpdate），请求体里是这条消息的编号。
	if err := b.Acknowledge(ctx, "rr-1"); err != nil {
		t.Fatal(err)
	}
	areq := under(f, "/broker/acknowledge")[0]
	if areq.Method != http.MethodPost || string(areq.Body) != `{"runnerRequestId":"rr-1"}` {
		t.Errorf("acknowledge request: %s %s", areq.Method, areq.Body)
	}
	if aq, err := url.ParseQuery(areq.Query); err != nil {
		t.Fatal(err)
	} else {
		wantAck := url.Values{"sessionId": {"sess-0001"}, "status": {"Online"}, "runnerVersion": {CompatVersion},
			"os": {"Linux"}, "architecture": {"X64"}}
		if !reflect.DeepEqual(aq, wantAck) {
			t.Errorf("acknowledge query = %v", aq)
		}
	}

	// 结束会话；之后再取消息要先重建会话，重复结束不发请求。
	if err := b.DeleteSession(ctx); err != nil {
		t.Fatal(err)
	}
	dreq := under(f, "/broker/session")[1]
	if dreq.Method != http.MethodDelete || dreq.Query != "sessionId=sess-0001" {
		t.Errorf("delete request: %s %q", dreq.Method, dreq.Query)
	}
	if b.SessionID() != "" {
		t.Errorf("session id after delete = %q", b.SessionID())
	}
	if _, err := b.GetMessage(ctx, RunnerStatusOnline); !errors.Is(err, ErrSessionExpired) {
		t.Errorf("get message without a session: %v", err)
	}
	if err := b.DeleteSession(ctx); err != nil || len(under(f, "/broker/session")) != 2 {
		t.Errorf("second delete: %v, requests = %d", err, len(under(f, "/broker/session")))
	}
}

func TestBrokerCreateSessionErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		check  func(error) bool
	}{
		{"denied", http.StatusForbidden, `{"message":"denied by policy"}`, func(err error) bool {
			return errors.Is(err, ErrSessionDenied) && strings.Contains(err.Error(), "denied by policy")
		}},
		{"conflict", http.StatusConflict, `{"message":"session already exists"}`, func(err error) bool {
			return errors.Is(err, ErrSessionConflict) && strings.Contains(err.Error(), "session already exists")
		}},
		{"runner gone", http.StatusNotFound,
			`{"source":"actions-broker-listener","errorKind":"RunnerNotFound","statusCode":404,"errorMessage":"runner was removed"}`,
			func(err error) bool { return errors.Is(err, ErrRunnerNotFound) }},
		{"server error", http.StatusServiceUnavailable, `upstream`, func(err error) bool {
			return IsStatus(err, 503) && !errors.Is(err, ErrSessionDenied) && !errors.Is(err, ErrSessionConflict)
		}},
		{"no session id", http.StatusOK, `{}`, func(err error) bool {
			return err != nil && !IsStatus(err, 200)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, f, b := newTestBroker(t)
			f.route("POST", "/broker/session", rawHandler(c.status, c.body))
			err := b.CreateSession(context.Background())
			if err == nil || !c.check(err) {
				t.Fatalf("err = %v", err)
			}
			if b.SessionID() != "" {
				t.Errorf("session id = %q", b.SessionID())
			}
		})
	}
}

func TestBrokerMessageErrors(t *testing.T) {
	brokerError := func(kind string) string {
		return `{"source":"actions-broker-listener","errorKind":"` + kind + `","statusCode":400,"errorMessage":"why"}`
	}
	cases := []struct {
		name   string
		status int
		body   string
		check  func(error) bool
	}{
		{"runner not found", http.StatusNotFound, brokerError("RunnerNotFound"), func(err error) bool {
			return errors.Is(err, ErrRunnerNotFound)
		}},
		{"session invalid", http.StatusUnauthorized, brokerError("RunnerSessionInvalid"), func(err error) bool {
			return errors.Is(err, ErrSessionExpired)
		}},
		{"version too old", http.StatusForbidden, brokerError("RunnerVersionTooOld"), func(err error) bool {
			return errors.Is(err, ErrVersionTooOld)
		}},
		{"other kind", http.StatusBadRequest, brokerError("HostedRunnerDeprovisioned"), func(err error) bool {
			var be *BrokerError
			return errors.As(err, &be) && be.Kind == "HostedRunnerDeprovisioned" && be.Status == 400 &&
				!errors.Is(err, ErrRunnerNotFound) && !errors.Is(err, ErrSessionExpired)
		}},
		{"plain error", http.StatusServiceUnavailable, `{"message":"slow down"}`, func(err error) bool {
			var be *BrokerError
			return IsStatus(err, 503) && !errors.As(err, &be)
		}},
		{"other source", http.StatusBadRequest, `{"source":"other","errorKind":"RunnerNotFound"}`, func(err error) bool {
			return IsStatus(err, 400) && !errors.Is(err, ErrRunnerNotFound)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, f, b := newTestBroker(t)
			f.route("POST", "/broker/session", jsonHandler(200, map[string]any{"sessionId": "sess-0001"}))
			f.route("GET", "/broker/message", rawHandler(c.status, c.body))
			if err := b.CreateSession(context.Background()); err != nil {
				t.Fatal(err)
			}
			msg, err := b.GetMessage(context.Background(), RunnerStatusOnline)
			if err == nil || msg != nil || !c.check(err) {
				t.Fatalf("msg = %v, err = %v", msg, err)
			}
		})
	}

	// 确认时任务已经不在了：带回 ErrRequestJobNotFound。
	t.Run("acknowledge job not found", func(t *testing.T) {
		_, f, b := newTestBroker(t)
		f.route("POST", "/broker/session", jsonHandler(200, map[string]any{"sessionId": "sess-0001"}))
		f.route("POST", "/broker/acknowledge", rawHandler(http.StatusNotFound, brokerError("AcknowledgeJobNotFound")))
		if err := b.CreateSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := b.Acknowledge(context.Background(), "rr-9"); !errors.Is(err, ErrRequestJobNotFound) {
			t.Fatalf("err = %v", err)
		}
	})

	// 失败应答里如果带回了令牌，交回去之前要去掉。
	t.Run("token is scrubbed", func(t *testing.T) {
		_, f, b := newTestBroker(t)
		f.route("POST", "/broker/session", jsonHandler(200, map[string]any{"sessionId": "sess-0001"}))
		f.route("GET", "/broker/message", func(w http.ResponseWriter, r *http.Request) {
			rawHandler(http.StatusInternalServerError,
				`{"source":"actions-broker-listener","errorKind":"Other","statusCode":500,"errorMessage":"token `+
					r.Header.Get("Authorization")+`"}`)(w, r)
		})
		if err := b.CreateSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, err := b.GetMessage(context.Background(), RunnerStatusOnline)
		if err == nil || strings.Contains(err.Error(), fakeToken(1)) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestBrokerAcknowledgeTimeout(t *testing.T) {
	_, f, b := newTestBroker(t)
	b.session = "sess-0001"
	b.ackTimeout = 200 * time.Millisecond
	done := make(chan struct{})
	f.route("POST", "/broker/acknowledge", func(_ http.ResponseWriter, r *http.Request) {
		defer close(done)
		select {
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
		}
	})
	start := time.Now()
	err := b.Acknowledge(context.Background(), "rr-1")
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("acknowledge took %s", time.Since(start))
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the server side of the request is still waiting")
	}
}

func TestBrokerServiceURL(t *testing.T) {
	for _, raw := range []string{
		"http://h.example/run", "https://user:pw@h.example/run", "https://h.example/run?x=1", "https://h.example/run#f",
		"h.example/run", "", "https:///run", "ftp://127.0.0.1/run",
	} {
		if _, err := serviceURL(raw); err == nil {
			t.Errorf("serviceURL(%q) should fail", raw)
		}
	}
	for _, raw := range []string{"https://h.example/a/b", "http://127.0.0.1:1234/run", "http://[::1]:9/run", "https://h.example"} {
		if _, err := serviceURL(raw); err != nil {
			t.Errorf("serviceURL(%q): %v", raw, err)
		}
	}

	// 相对路径按官方客户端的规则接到基址上：基址结尾有没有斜杠，结果不同。
	for _, c := range []struct{ base, want string }{
		{"https://h.example/abc/", "https://h.example/abc/message"},
		{"https://h.example/abc", "https://h.example/message"},
		{"https://h.example", "https://h.example/message"},
	} {
		u, err := serviceURL(c.base)
		if err != nil {
			t.Fatal(err)
		}
		if got := (&Broker{base: u}).resolve("message"); got != c.want {
			t.Errorf("resolve(%q) = %q, want %q", c.base, got, c.want)
		}
	}
}

func TestNewBrokerRejects(t *testing.T) {
	_, _, good := newTestBroker(t)
	key, _ := NewKey()
	legacy := &Registration{Flow: FlowLegacy, ServerURL: good.base.String(), AuthURL: "https://a.example/token"}
	for name, reg := range map[string]*Registration{"nil": nil, "legacy flow": legacy} {
		if _, err := NewBroker(reg, key, BrokerOptions{}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	for name, reg := range map[string]*Registration{
		"no server url": {Flow: FlowV2, AuthURL: "https://a.example/token"},
		"no auth url":   {Flow: FlowV2, ServerURL: good.base.String()},
	} {
		if _, err := NewBroker(reg, key, BrokerOptions{}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := NewBroker(&Registration{Flow: FlowV2, ServerURL: good.base.String(), AuthURL: "https://a.example/token"},
		nil, BrokerOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("nil key: %v", err)
	}
}

func TestBrokerDefaultSessionName(t *testing.T) {
	srv, _, _ := newTestBroker(t)
	key, _ := NewKey()
	reg := &Registration{Flow: FlowV2, ServerURL: srv.URL + "/broker/", AuthURL: srv.URL + "/token", ClientID: testClientID}
	b, err := NewBroker(reg, key, BrokerOptions{Client: loopbackOnly(srv.Client())})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.owner, "(PID: "+strconv.Itoa(os.Getpid())+")") {
		t.Errorf("session name = %q", b.owner)
	}
	if host, err := os.Hostname(); err == nil && !strings.HasPrefix(b.owner, host+" ") {
		t.Errorf("session name = %q, hostname = %q", b.owner, host)
	}
	// 登记结果里没有版本号与系统标签时用缺省值。
	if b.agent["version"] != CompatVersion || b.osName != DefaultOSLabel || b.arch != DefaultArchLabel || b.ackTimeout != defaultAckTimeout {
		t.Errorf("defaults: %v %q %q %s", b.agent["version"], b.osName, b.arch, b.ackTimeout)
	}
}

func TestBrokerMessageDecode(t *testing.T) {
	if _, err := (&BrokerMessage{MessageType: MessageJobRequest}).JobRequest(); !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("empty body: %v", err)
	}
	for _, body := range []string{`not json`, `{}`, `{"runner_request_id":""}`} {
		if _, err := (&BrokerMessage{Body: body}).JobRequest(); !errors.Is(err, ErrBadJobMessage) {
			t.Errorf("JobRequest(%q): %v", body, err)
		}
	}

	cancel := func(body string) (*CancelNotice, error) {
		return (&BrokerMessage{MessageType: MessageJobCancel, Body: body}).Cancel()
	}
	for _, body := range []string{`not json`, `{}`, `{"JobId":"job-1","Timeout":"later"}`, `{"JobId":"job-1","Timeout":"0:0"}`} {
		if _, err := cancel(body); !errors.Is(err, ErrBadJobMessage) {
			t.Errorf("Cancel(%q): %v", body, err)
		}
	}
	for _, c := range []struct {
		body string
		want time.Duration
	}{
		{`{"JobId":"job-1","Timeout":"0:00:05"}`, 5 * time.Second},
		{`{"JobId":"job-1","Timeout":"00:00:05.5000000"}`, 5500 * time.Millisecond},
		{`{"JobId":"job-1","Timeout":"00:01:00"}`, time.Minute},
		{`{"JobId":"job-1","Timeout":"1.00:00:00"}`, 24 * time.Hour},
		{`{"JobId":"job-1","Timeout":30}`, 30 * time.Second},
		{`{"JobId":"job-1"}`, 0},
	} {
		n, err := cancel(c.body)
		if err != nil || n.JobID != "job-1" || n.Timeout != c.want {
			t.Errorf("Cancel(%q) = %+v, %v", c.body, n, err)
		}
	}
}
