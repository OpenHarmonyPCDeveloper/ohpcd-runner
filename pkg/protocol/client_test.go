// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// reqRecord 记录一次到达的请求。
type reqRecord struct {
	method, path, auth, fencing, sha, contentType string
	body                                          []byte
	length                                        int64 // Content-Length（-1 = 没带，分块传输）
}

func recorder(records *[]reqRecord) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := reqRecord{method: r.Method, path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization"),
			fencing: r.Header.Get("X-Ohpcd-Fencing-Token"), sha: r.Header.Get("X-Ohpcd-Sha256")}
		rec.body, _ = io.ReadAll(r.Body)
		*records = append(*records, rec)
		switch {
		case strings.HasSuffix(r.URL.Path, "/claim"):
			_, _ = w.Write([]byte(`{"ok":true,"data":{"task":{"task_id":"a/b c","type":"ci.job"},"lease":{"fencing_token":7},"grants":[{"label":"npm-token","token":"grant-1"}]}}`))
		case strings.HasSuffix(r.URL.Path, "/register"):
			_, _ = w.Write([]byte(`{"ok":true,"data":{"worker_id":"wk-1","worker_token":"wtok-1","expires_at":"2099-01-01T00:00:00Z","heartbeat_interval_sec":45}}`))
		case strings.HasSuffix(r.URL.Path, "/artifact"):
			_, _ = w.Write([]byte(`{"ok":true,"data":{"result_ref":"artifact://t","bytes":7}}`))
		case strings.HasSuffix(r.URL.Path, "/ask-approval"):
			_, _ = w.Write([]byte(`{"ok":true,"data":{"request_id":"req-1","status":"pending","task_status":"awaiting_approval"}}`))
		case strings.HasSuffix(r.URL.Path, "/llm-key"):
			_, _ = w.Write([]byte(`{"ok":true,"data":{"key":"sk-1","key_id":"k1"}}`))
		case strings.HasSuffix(r.URL.Path, "/credentials/resolve"):
			_, _ = w.Write([]byte(`{"ok":true,"data":{"label":"npm-token","value":"v"}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"data":{"renewed":true}}`))
		}
	}
}

func TestClientSendsProtocolShapes(t *testing.T) {
	var records []reqRecord
	srv := httptest.NewServer(recorder(&records))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	reg, err := c.Register(ctx, RegisterBody{TicketSecret: "ticket", Hostname: "h", TaskTypes: []string{"ci.job"}})
	if err != nil || reg.WorkerToken != "wtok-1" || reg.HeartbeatIntervalSec != 45 {
		t.Fatalf("Register = %+v %v", reg, err)
	}
	var rec *reqRecord
	if len(records) != 1 {
		t.Fatalf("注册应只发一次请求：%d", len(records))
	}
	rec = &records[0]
	if rec.method != http.MethodPost || rec.path != "/v1/runners/register" || rec.auth != "" {
		t.Errorf("注册请求不对：%+v", *rec)
	}
	for _, want := range []string{`"ticket_secret":"ticket"`, `"task_types":["ci.job"]`} {
		if !strings.Contains(string(rec.body), want) {
			t.Errorf("注册体缺 %s：%s", want, rec.body)
		}
	}

	claim, err := c.Claim(ctx, "wtok-1", "degraded", []string{"harmonyos"}, 2, 0)
	if err != nil || claim.Task == nil || claim.Task.TaskID != "a/b c" || claim.Lease.FencingToken != 7 || len(claim.Grants) != 1 {
		t.Fatalf("Claim = %+v %v", claim, err)
	}
	rec = &records[len(records)-1]
	if rec.auth != "Bearer wtok-1" || !strings.Contains(string(rec.body), `"available_slots":2`) ||
		!strings.Contains(string(rec.body), `"isolation_level":"degraded"`) || !strings.Contains(string(rec.body), `"capabilities":["harmonyos"]`) {
		t.Errorf("认领请求不对：%+v", *rec)
	}
	if strings.Contains(string(rec.body), "wait_ms") {
		t.Errorf("没开长轮询时认领体不该带 wait_ms（与旧版本逐字节一致）：%s", rec.body)
	}

	id, f := claim.Task.TaskID, claim.Lease.FencingToken
	if err := c.Start(ctx, "wtok-1", id, f); err != nil {
		t.Fatal(err)
	}
	rec = &records[len(records)-1]
	if rec.path != "/v1/runners/tasks/a%2Fb%20c/start" || rec.fencing != "7" {
		t.Errorf("任务路径应转义、fencing 应进头：%+v", *rec)
	}
	if err := c.Report(ctx, "wtok-1", id, f, map[string]any{"step": 1}); err != nil {
		t.Fatal(err)
	}
	rec = &records[len(records)-1]
	if !strings.Contains(string(rec.body), `"progress":{"step":1}`) || rec.fencing != "7" {
		t.Errorf("进度请求不对：%+v", *rec)
	}
	payload := []byte("payload")
	reopen := func() (io.Reader, error) { return bytes.NewReader(payload), nil }
	art, err := c.UploadArtifact(ctx, "wtok-1", id, f, bytes.NewReader(payload), int64(len(payload)), Sha256Hex(payload), reopen)
	if err != nil || art.ResultRef != "artifact://t" {
		t.Fatalf("UploadArtifact = %+v %v", art, err)
	}
	rec = &records[len(records)-1]
	if rec.method != http.MethodPut || string(rec.body) != "payload" || rec.sha != Sha256Hex(payload) || rec.fencing != "7" {
		t.Errorf("产物请求不对：%+v", *rec)
	}
	if err := c.Result(ctx, "wtok-1", id, f, ResultBody{ResultSummary: map[string]any{"ok": true}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Fail(ctx, "wtok-1", id, f, FailBody{Error: "x", IsInfraError: true}); err != nil {
		t.Fatal(err)
	}
	rec = &records[len(records)-1]
	if !strings.Contains(string(rec.body), `"is_infra_error":true`) {
		t.Errorf("失败请求体不对：%s", rec.body)
	}
	hb, err := c.Heartbeat(ctx, "wtok-1", HeartbeatBody{RunningTasks: 1, Available: true})
	if err != nil || !hb.Renewed {
		t.Fatalf("Heartbeat = %+v %v", hb, err)
	}
	rec = &records[len(records)-1]
	if rec.fencing != "" || !strings.Contains(string(rec.body), `"task_id":null`) || !strings.Contains(string(rec.body), `"available":true`) {
		t.Errorf("空闲心跳：fencing 在体里不在头里：%+v", *rec)
	}
	sec, err := c.ResolveSecret(ctx, "grant-1")
	if err != nil || sec.Label != "npm-token" || sec.Value != "v" {
		t.Fatalf("ResolveSecret = %+v %v", sec, err)
	}
	rec = &records[len(records)-1]
	if rec.auth != "Bearer grant-1" || rec.path != "/v1/credentials/resolve" {
		t.Errorf("换明文应使用 scoped token：%+v", *rec)
	}
	ap, err := c.AskApproval(ctx, "wtok-1", id, f, AskApprovalBody{Action: "deploy"})
	if err != nil || ap.Status != "pending" || ap.RequestID != "req-1" {
		t.Fatalf("AskApproval = %+v %v", ap, err)
	}
	key, err := c.LLMKey(ctx, "wtok-1", id, f)
	if err != nil || key.Key != "sk-1" || key.KeyID != "k1" {
		t.Fatalf("LLMKey = %+v %v", key, err)
	}
	// 所有任务级写操作都带 fencing 头；注册除外
	for _, r := range records {
		if strings.HasPrefix(r.path, "/v1/runners/tasks/") && r.fencing != "7" {
			t.Errorf("%s 没带 fencing 头", r.path)
		}
	}
}

func TestClientErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		check  func(error) bool
	}{
		{"409 fencing", 409, `{"ok":false,"error":{"code":"fencing_conflict","message":"gone"}}`, IsFencingConflict},
		{"409 其它不算", 409, `{"ok":false,"error":{"code":"task_not_running"}}`, func(e error) bool { return !IsFencingConflict(e) && e != nil && !IsTransport(e) }},
		{"401", 401, `{"ok":false,"error":{"code":"unauthorized"}}`, IsUnauthorized},
		{"429", 429, `{"ok":false,"error":{"code":"at_capacity"}}`, IsAtCapacity},
		{"200 但 ok=false", 200, `{"ok":false,"error":{"code":"weird"}}`, func(e error) bool { return e != nil && !IsTransport(e) }},
		{"HTML 错误页", 502, `<html>bad gateway</html>`, IsTransport},
		{"裸 JSON detail", 422, `{"detail":[{"loc":["body","x"],"msg":"field required"}]}`, func(e error) bool {
			var pe *ProtocolError
			return errors.As(e, &pe) && pe.Status == 422 && strings.Contains(pe.Message, "field required")
		}},
		{"空体 500", 500, ``, IsTransport},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		cl, _ := New(srv.URL, Options{})
		err := cl.Start(context.Background(), "tok", "t1", 1)
		if err == nil || !c.check(err) {
			t.Errorf("%s：分类不对：%v", c.name, err)
		}
		srv.Close()
	}
}

func TestClientRejectsRedirect(t *testing.T) {
	leaked := make(chan string, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	}))
	defer target.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer src.Close()
	c, _ := New(src.URL, Options{})
	err := c.Start(context.Background(), "secret-token", "t1", 1)
	if !IsTransport(err) {
		t.Fatalf("重定向应按「请求没完成」处理：%v", err)
	}
	select {
	case v := <-leaked:
		t.Fatalf("带令牌的请求不该跟着跳转把令牌送到第二个地址（对方收到 %q）", v)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestClientRejectsNonEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, Options{})
	if err := c.Start(context.Background(), "tok", "t1", 1); !IsTransport(err) {
		t.Fatalf("缺 ok 字段的 200 响应不该当成功：%v", err)
	}
}

func TestClientTransportErrors(t *testing.T) {
	dead := httptest.NewServer(nil)
	dead.Close()
	c, _ := New(dead.URL, Options{})
	if err := c.Start(context.Background(), "tok", "t1", 1); !IsTransport(err) {
		t.Fatalf("连不上应判传输错误：%v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // 挂住直到客户端放弃
	}))
	defer srv.Close()
	slow, _ := New(srv.URL, Options{Timeout: 200 * time.Millisecond})
	if err := slow.Start(context.Background(), "tok", "t1", 1); !IsTransport(err) || !strings.Contains(ErrMessage(err), "超时") {
		t.Fatalf("超时应判传输错误并说明原因：%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Start(ctx, "tok", "t1", 1); !IsTransport(err) {
		t.Fatalf("已取消的上下文应判传输错误：%v", err)
	}
}

func TestClientTLSWithCABundle(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{"ok":true}}`))
	}))
	defer srv.Close()
	pemBytes := pemCert(t, srv)
	if _, err := New(srv.URL, Options{CABundle: []byte("not a pem")}); err == nil {
		t.Error("不是 PEM 的根证书包应报错")
	}
	c, err := New(srv.URL, Options{CABundle: pemBytes})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background(), "tok", "t1", 1); err != nil {
		t.Fatalf("带根证书应能通过 TLS：%v", err)
	}
	plain, _ := New(srv.URL, Options{})
	if err := plain.Start(context.Background(), "tok", "t1", 1); !IsTransport(err) {
		t.Fatalf("测试证书不在系统根里，不带根证书包应失败：%v", err)
	}
}

func pemCert(t *testing.T, srv *httptest.Server) []byte {
	t.Helper()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

func TestNewRejectsBadURL(t *testing.T) {
	for _, bad := range []string{"", "ftp://x", "http://", "control:8091", "://x"} {
		if _, err := New(bad, Options{}); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
	c, err := New("http://control:8091///", Options{})
	if err != nil || c.BaseURL() != "http://control:8091" {
		t.Errorf("地址应规范化：%q %v", c.BaseURL(), err)
	}
	if c.HTTPClient() == nil {
		t.Error("HTTPClient 不该为空")
	}
}

func TestClientUploadsJobLog(t *testing.T) {
	// 作业日志上传（§3.14）：PUT …/logs，原始字节体直接从盘上流着发——Content-Length 已知（不分块），
	// Content-Type 是 NDJSON，带 sha256、工位令牌与 fencing 头；响应 {bytes, sha256}。
	var rec reqRecord
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.body, _ = io.ReadAll(r.Body)
		rec = reqRecord{method: r.Method, path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization"),
			fencing: r.Header.Get("X-Ohpcd-Fencing-Token"), sha: r.Header.Get("X-Ohpcd-Sha256"),
			contentType: r.Header.Get("Content-Type"), body: rec.body, length: r.ContentLength}
		if te := r.Header.Get("Transfer-Encoding"); te != "" {
			t.Errorf("日志上传应带 Content-Length，不该用分块传输：%s", te)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"bytes":` + strconv.Itoa(len(rec.body)) + `,"sha256":"` + rec.sha + `"}}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 3<<20) // 3 MiB，比一遍缓冲大得多：内容对得上才说明是原样流过去的
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "job-log.ndjson")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sum := Sha256Hex(payload)
	got, err := c.UploadJobLog(context.Background(), "wtok-1", "a/b c", 7, f, int64(len(payload)), sum)
	if err != nil || got.Bytes != int64(len(payload)) || got.Sha256 != sum {
		t.Fatalf("UploadJobLog = %+v %v", got, err)
	}
	if rec.method != http.MethodPut || rec.path != "/v1/runners/tasks/a%2Fb%20c/logs" {
		t.Errorf("请求行不对：%s %s", rec.method, rec.path)
	}
	if rec.auth != "Bearer wtok-1" || rec.fencing != "7" || rec.sha != sum {
		t.Errorf("鉴权 / fencing / 摘要头不对：%+v", rec)
	}
	if rec.contentType != "application/x-ndjson" {
		t.Errorf("Content-Type 应是 application/x-ndjson：%q", rec.contentType)
	}
	if rec.length != int64(len(payload)) || !bytes.Equal(rec.body, payload) {
		t.Errorf("请求体应原样到达：%d 字节声明，%d 字节收到，一致=%t", rec.length, len(rec.body), bytes.Equal(rec.body, payload))
	}
	// 其它调用不受影响：请求体该多长还是多长，也还是没有分块传输
	if err := c.Start(context.Background(), "wtok-1", "a/b c", 7); err != nil {
		t.Fatal(err)
	}
	if rec.method != http.MethodPost || rec.path != "/v1/runners/tasks/a%2Fb%20c/start" || rec.length != 0 {
		t.Errorf("没有请求体的调用不该被流式改动影响：%+v", rec)
	}
}

// 日志上传被控制面拒绝：413 log_too_large / 422（sha256 不符）/ 503 storage_error 都是明确的拒绝，
// 带着状态码与错误码回来（调用方据此不当成基础设施错误），不重试。
func TestClientUploadJobLogRejections(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		code   string // 协议点名的错误码；422 的码协议没有规定，只看状态
	}{
		{"413 日志过大", 413, `{"ok":false,"error":{"code":"log_too_large","message":"job log exceeds the limit"}}`, "log_too_large"},
		{"422 摘要不符", 422, `{"ok":false,"error":{"code":"sha256_mismatch","message":"sha256 does not match"}}`, ""},
		{"503 存储故障", 503, `{"ok":false,"error":{"code":"storage_error","message":"disk full"}}`, "storage_error"},
	}
	for _, c := range cases {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		cl, _ := New(srv.URL, Options{})
		body := `{"v":1}` + "\n"
		_, err := cl.UploadJobLog(context.Background(), "tok", "t1", 1, strings.NewReader(body), int64(len(body)), "00")
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.Status != c.status || IsTransport(err) || IsFencingConflict(err) {
			t.Errorf("%s：应是一次明确的拒绝（HTTP %d），实际 %v", c.name, c.status, err)
		}
		if c.code != "" && (pe == nil || pe.Code != c.code) {
			t.Errorf("%s：错误码应是 %s，实际 %+v", c.name, c.code, pe)
		}
		if calls != 1 {
			t.Errorf("%s：被拒不重试，实际发了 %d 次", c.name, calls)
		}
		srv.Close()
	}
	// 409 fencing_conflict 与别的调用一样可以判别（任务层据此立刻停手）
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"fencing_conflict","message":"gone"}}`))
	}))
	defer srv.Close()
	cl, _ := New(srv.URL, Options{})
	if _, err := cl.UploadJobLog(context.Background(), "tok", "t1", 1, strings.NewReader("x"), 1, "00"); !IsFencingConflict(err) {
		t.Errorf("日志上传的 409 应能判别为租约丢失：%v", err)
	}
	// 声明的长度与实际内容不一致：请求发不完整，按「没完成」处理，不会把半截日志当成传上去了
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"bytes":1,"sha256":"x"}}`))
	}))
	defer srv2.Close()
	cl2, _ := New(srv2.URL, Options{})
	if _, err := cl2.UploadJobLog(context.Background(), "tok", "t1", 1, strings.NewReader("x"), 5, "00"); !IsTransport(err) {
		t.Errorf("长度对不上应是传输错误：%v", err)
	}
}

func TestEnvelopeShape(t *testing.T) {
	// 逐字段对齐协议正本：字段名不能漂
	b, _ := json.Marshal(RegisterBody{TicketSecret: "t", Hostname: "h", OS: "o", Capabilities: []string{"c"},
		MaxConcurrentTask: 2, Version: "v", IsolationLevel: "degraded", TaskTypes: []string{"ci.job"}})
	for _, want := range []string{`"ticket_secret":"t"`, `"hostname":"h"`, `"os":"o"`, `"capabilities":["c"]`,
		`"max_concurrent_tasks":2`, `"version":"v"`, `"isolation_level":"degraded"`, `"task_types":["ci.job"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("RegisterBody 缺 %s：%s", want, b)
		}
	}
	b, _ = json.Marshal(HeartbeatBody{RunningTasks: 1, Available: true})
	for _, want := range []string{`"task_id":null`, `"fencing_token":null`, `"running_tasks":1`, `"available":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("HeartbeatBody 缺 %s：%s", want, b)
		}
	}
	b, _ = json.Marshal(ClaimedTask{TaskID: "t", Type: "ci.job", CredentialsScope: []string{"a"}, IsolationRequirement: "degraded"})
	for _, want := range []string{`"task_id":"t"`, `"type":"ci.job"`, `"credentials_scope":["a"]`, `"isolation_requirement":"degraded"`, `"payload":null`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("ClaimedTask 缺 %s：%s", want, b)
		}
	}
	var env Envelope
	if err := json.Unmarshal([]byte(`{"ok":true,"data":{"a":1},"error":null}`), &env); err != nil || !env.OK || string(env.Data) != `{"a":1}` {
		t.Errorf("信封解析不对：%+v %v", env, err)
	}
}

// 认领长轮询（PROTOCOL §3.2）：请求带 wait_ms；空应答里的 claim_wait_ms 说明控制面确实等了，
// 旧控制面不带这个字段——两种应答都要能解析。
func TestClaimLongPollShapes(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		if strings.Contains(string(body), `"wait_ms"`) {
			_, _ = w.Write([]byte(`{"ok":true,"data":{"task":null,"lease":null,"grants":[],"claim_wait_ms":8000}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"task":null,"lease":null,"grants":[]}}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := c.Claim(ctx, "wtok-1", "degraded", nil, 1, 8*time.Second)
	if err != nil || got.Task != nil || got.ClaimWaitMS != 8000 {
		t.Fatalf("长轮询的空应答 = %+v %v", got, err)
	}
	if !strings.Contains(string(body), `"wait_ms":8000`) || !strings.Contains(string(body), `"available_slots":1`) {
		t.Errorf("长轮询请求体不对：%s", body)
	}
	// 不带等待时间 = 旧控制面看到的请求一模一样；它的空应答里也没有 claim_wait_ms
	got, err = c.Claim(ctx, "wtok-1", "degraded", nil, 1, 0)
	if err != nil || got.Task != nil || got.ClaimWaitMS != 0 {
		t.Fatalf("普通认领的空应答 = %+v %v", got, err)
	}
	if strings.Contains(string(body), "wait_ms") {
		t.Errorf("wait = 0 时不该带 wait_ms：%s", body)
	}
}

// 长轮询的请求会被控制面挂住：它的超时必须跟着等待时长放宽，否则普通的 15 秒先到期。
func TestClaimLongPollOutlivesNormalTimeout(t *testing.T) {
	hold := 600 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		time.Sleep(hold)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"task":{"task_id":"t1","type":"ci.job"},"lease":{"fencing_token":1},"grants":[]}}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{Timeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := c.Claim(ctx, "wtok-1", "degraded", nil, 1, 5*time.Second)
	if err != nil || got.Task == nil || got.Task.TaskID != "t1" {
		t.Fatalf("挂住 %s 后的应答应能收到：%+v %v", hold, got, err)
	}
	// 不带等待时间：请求超时仍是普通超时
	if _, err := c.Claim(ctx, "wtok-1", "degraded", nil, 1, 0); !IsTransport(err) || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("普通认领挂过超时应报超时：%v", err)
	}
}
