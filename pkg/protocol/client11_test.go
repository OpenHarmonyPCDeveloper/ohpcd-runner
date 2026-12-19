// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// 协议 1.1 的端点与类型（PROTOCOL.md §3.16–3.21）：与 1.0 兼容，1.0 的方法原样不动。

func TestTreeEndpointsSendRawBodies(t *testing.T) {
	type seen struct {
		method, path, auth, fencing, ctype, accept string
		body                                       []byte
	}
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, seen{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("X-Ohpcd-Fencing-Token"),
			r.Header.Get("Content-Type"), r.Header.Get("Accept"), b})
		// 应答里带以后才会有的字段：原样带回，调用方想读什么自己解
		_, _ = w.Write([]byte(`{"ok":true,"data":{"delegation_id":"del-1","state":"open","future":{"x":1}}}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	body := json.RawMessage("{\n  \"future_field\": 1,\n  \"requirement\": {\"title\": \"t\", \"payload\": {\"steps\": []}}\n}")
	want := json.RawMessage(`{"delegation_id":"del-1","state":"open","future":{"x":1}}`)
	for _, tc := range []struct {
		name string
		call func() (json.RawMessage, error)
		path string
	}{
		{"delegate", func() (json.RawMessage, error) { return c.Delegate(ctx, "wtok", "t-1", 7, body) }, "/v1/runners/tasks/t-1/delegate"},
		{"ask", func() (json.RawMessage, error) { return c.Ask(ctx, "wtok", "t-1", 7, body) }, "/v1/runners/tasks/t-1/ask"},
		{"return", func() (json.RawMessage, error) { return c.Return(ctx, "wtok", "t-1", 7, body) }, "/v1/runners/tasks/t-1/return"},
		{"request-approval", func() (json.RawMessage, error) {
			return c.RequestApprovalRaw(ctx, "wtok", "t-1", 7, body)
		}, "/v1/runners/tasks/t-1/request-approval"},
	} {
		data, err := tc.call()
		if err != nil {
			t.Fatalf("%s：%v", tc.name, err)
		}
		if string(data) != string(want) {
			t.Errorf("%s：应答的 data 应原样带回：%s", tc.name, data)
		}
		if len(got) == 0 {
			t.Fatalf("%s：请求没有发出", tc.name)
		}
		g := got[len(got)-1]
		if g.method != http.MethodPost || g.path != tc.path || g.auth != "Bearer wtok" || g.fencing != "7" || g.accept != "application/json" {
			t.Errorf("%s：请求形状不对：%+v", tc.name, g)
		}
		if g.body == nil || string(g.body) != string(body) {
			t.Errorf("%s：请求体应一个字节都不改：%s", tc.name, g.body)
		}
	}
}

func TestTreeEndpointsRejectedKeepsRawError(t *testing.T) {
	rawErr := `{"code":"delegation_rejected","message":"已达到最大深度 4","delegation_id":"del-9","rule_check":[{"rule":"max_depth","ok":false}]}`
	cases := []struct {
		name                  string
		status                int
		body                  string
		code                  string
		raw                   string // ErrorJSON 应给出的原文（"" = 按 code / message 拼）
		fencing, unauthorized bool
	}{
		{"按信封回的拒绝", 422, `{"ok":false,"data":null,"error":` + rawErr + `}`, "delegation_rejected", rawErr, false, false},
		{"交还时没有未结束的委派", 409, `{"ok":false,"data":null,"error":{"code":"no_open_delegation","message":"no open delegation"}}`, "no_open_delegation", `{"code":"no_open_delegation","message":"no open delegation"}`, false, false},
		{"租约已不在本工位", 409, `{"ok":false,"error":{"code":"fencing_conflict","message":"lease moved"}}`, "fencing_conflict", `{"code":"fencing_conflict","message":"lease moved"}`, true, false},
		{"令牌失效", 401, `{"ok":false,"error":{"code":"unauthorized","message":"token expired"}}`, "unauthorized", `{"code":"unauthorized","message":"token expired"}`, false, true},
		{"没按信封回的拒绝（裸的状态码）", 500, `{"detail":"internal error"}`, "HTTP_500", `{"code":"HTTP_500","message":"\"internal error\""}`, false, false},
		{"ok 为假但没有 error 段", 403, `{"ok":false}`, "HTTP_403", `{"code":"HTTP_403","message":""}`, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c, err := New(srv.URL, Options{})
			if err != nil {
				t.Fatal(err)
			}
			data, err := c.Delegate(context.Background(), "wtok", "t-1", 7, json.RawMessage(`{}`))
			if data != nil {
				t.Errorf("被拒绝时不该有 data：%s", data)
			}
			var rej *RejectedError
			if !errors.As(err, &rej) {
				t.Fatalf("应返回 *RejectedError，实际 %T：%v", err, err)
			}
			if rej.Status != tc.status || rej.Code != tc.code {
				t.Errorf("状态码 / 错误码：got %d %q，want %d %q", rej.Status, rej.Code, tc.status, tc.code)
			}
			var pe *ProtocolError
			if !errors.As(err, &pe) || pe != rej.ProtocolError {
				t.Errorf("RejectedError 应能当 ProtocolError 判别：%v", err)
			}
			if string(rej.ErrorJSON()) != tc.raw {
				t.Errorf("error 原文：got %s，want %s", rej.ErrorJSON(), tc.raw)
			}
			if IsFencingConflict(err) != tc.fencing || IsUnauthorized(err) != tc.unauthorized {
				t.Errorf("判别：fencing_conflict=%v unauthorized=%v", IsFencingConflict(err), IsUnauthorized(err))
			}
			if IsTransport(err) {
				t.Error("控制面的明确拒绝不是传输错误")
			}
		})
	}
}

func TestTreeEndpointsTransportErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"裸的错误页", 502, "<html>bad gateway</html>"},
		{"2xx 但不是信封", 200, `{"delegation_id":"del-1"}`},
		{"跳转", 302, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c, err := New(srv.URL, Options{})
			if err != nil {
				t.Fatal(err)
			}
			// 跟不跟跳转都一样：这里的 HTTP 客户端不跟随（与 1.0 相同）
			c.HTTPClient().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			for _, call := range []func() (json.RawMessage, error){
				func() (json.RawMessage, error) {
					return c.Ask(context.Background(), "wtok", "t-1", 7, json.RawMessage(`{}`))
				},
				func() (json.RawMessage, error) {
					return c.Return(context.Background(), "wtok", "t-1", 7, json.RawMessage(`{}`))
				},
				func() (json.RawMessage, error) {
					return c.Delegate(context.Background(), "wtok", "t-1", 7, json.RawMessage(`{}`))
				},
				func() (json.RawMessage, error) {
					return c.RequestApprovalRaw(context.Background(), "wtok", "t-1", 7, json.RawMessage(`{}`))
				},
			} {
				_, err := call()
				if !IsTransport(err) {
					t.Errorf("没拿到信封应按传输错误（请求没有完成）：%T %v", err, err)
				}
				var rej *RejectedError
				if errors.As(err, &rej) {
					t.Errorf("没拿到信封不是控制面的拒绝：%v", err)
				}
			}
		})
	}
	// 控制面不可达
	c, err := New("http://127.0.0.1:1", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Delegate(context.Background(), "wtok", "t-1", 7, json.RawMessage(`{}`)); !IsTransport(err) {
		t.Errorf("连不上应按传输错误：%v", err)
	}
}

func TestRequestApprovalClient(t *testing.T) {
	var gotPath, gotMethod, gotFencing string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotFencing = r.URL.Path, r.Method, r.Header.Get("X-Ohpcd-Fencing-Token")
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"question_id":"q-1","state":"open","task_status":"waiting_answer","deadline_at":"2026-12-10T00:00:00Z","future":1}}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := c.RequestApproval(context.Background(), "wtok", "t-1", 7, RequestApprovalBody{Action: RequestApprovalAction{
		Category: "publish_external", Action: "npm publish", Target: "registry/ohpcd", Reason: "发布适配包",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/runners/tasks/t-1/request-approval" || gotFencing != "7" {
		t.Errorf("请求形状：%s %s fencing=%s", gotMethod, gotPath, gotFencing)
	}
	// 请求体：action 对象；deadline_at 没给就不带
	var sent map[string]any
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("请求体：%s", gotBody)
	}
	action, _ := sent["action"].(map[string]any)
	if action["category"] != "publish_external" || action["action"] != "npm publish" || action["target"] != "registry/ohpcd" || action["reason"] != "发布适配包" {
		t.Errorf("请求体的 action 不对：%s", gotBody)
	}
	if _, has := action["deadline_at"]; has {
		t.Errorf("没给 deadline_at 就不该带：%s", gotBody)
	}
	if len(sent) != 1 {
		t.Errorf("请求体应只有 action 一项：%s", gotBody)
	}
	if reply == nil || reply.QuestionID == nil || *reply.QuestionID != "q-1" || reply.State != "open" || reply.TaskStatus != "waiting_answer" ||
		reply.DeadlineAt == nil || *reply.DeadlineAt != "2026-12-10T00:00:00Z" {
		t.Errorf("应答应解出来：%+v", reply)
	}

	// 带截止时间
	deadline := "2026-12-11T08:00:00Z"
	if _, err := c.RequestApproval(context.Background(), "wtok", "t-1", 7, RequestApprovalBody{Action: RequestApprovalAction{Category: "other", Action: "x", DeadlineAt: &deadline}}); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(gotBody, &sent)
	action, _ = sent["action"].(map[string]any)
	if action["deadline_at"] != deadline {
		t.Errorf("带了截止时间就应发出：%s", gotBody)
	}

	// 控制面拒绝：是任务自己的失败，不是传输错误
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(422)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"approval_not_required_for_action","message":"这类操作不需要批准"}}`))
	}))
	defer srv2.Close()
	c2, _ := New(srv2.URL, Options{})
	_, err = c2.RequestApproval(context.Background(), "wtok", "t-1", 7, RequestApprovalBody{})
	var pe *ProtocolError
	if !errors.As(err, &pe) || pe.Code != "approval_not_required_for_action" || IsTransport(err) {
		t.Errorf("被拒绝应给出 ProtocolError：%v", err)
	}
	// 应答的 data 解不出来：按传输错误
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":"not-an-object"}`))
	}))
	defer srv3.Close()
	c3, _ := New(srv3.URL, Options{})
	if _, err := c3.RequestApproval(context.Background(), "wtok", "t-1", 7, RequestApprovalBody{}); !IsTransport(err) {
		t.Errorf("data 解不出来应按传输错误：%v", err)
	}
}

// TestRequestApprovalRaw：回环任务接口与 tasktool 用的那个——请求体与应答都是原文，三种应答（state 为 open /
// not_required / auto_rejected）都是成功，由调用方读 data 里的 state；被控制面拒绝时给出 *RejectedError。
func TestRequestApprovalRaw(t *testing.T) {
	const body = "{\n  \"action\": {\"category\": \"publish_external\", \"action\": \"npm publish\", \"target\": \"registry/ohpcd\", \"reason\": \"发布适配包\", \"deadline_at\": null, \"future\": [1]},\n  \"zzz\": 9}\n"
	replies := map[string]string{
		"open":          `{"question_id":"qa-1","state":"open","task_status":"waiting_answer","deadline_at":"2026-12-10T00:00:00Z"}`,
		"not_required":  `{"question_id":null,"state":"not_required","task_status":"running"}`,
		"auto_rejected": `{"question_id":"qa-1","state":"auto_rejected","task_status":"dead_letter"}`,
	}
	for state, data := range replies {
		t.Run(state, func(t *testing.T) {
			var gotPath, gotMethod, gotAuth, gotFencing string
			var gotBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotMethod, gotAuth, gotFencing = r.URL.Path, r.Method, r.Header.Get("Authorization"), r.Header.Get("X-Ohpcd-Fencing-Token")
				gotBody, _ = io.ReadAll(r.Body)
				_, _ = w.Write([]byte(`{"ok":true,"data":` + data + `}`))
			}))
			defer srv.Close()
			c, err := New(srv.URL, Options{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.RequestApprovalRaw(context.Background(), "wtok", "t-1", 7, json.RawMessage(body))
			// 三种 state 都是成功：不做判断，应答的 data 原样交给调用方
			if err != nil {
				t.Fatalf("state 为 %s 应是成功：%v", state, err)
			}
			if string(got) != data {
				t.Errorf("应答的 data 应原样带回：got %s，want %s", got, data)
			}
			if gotMethod != http.MethodPost || gotPath != "/v1/runners/tasks/t-1/request-approval" || gotAuth != "Bearer wtok" || gotFencing != "7" {
				t.Errorf("请求形状：%s %s auth=%q fencing=%q", gotMethod, gotPath, gotAuth, gotFencing)
			}
			if string(gotBody) != body {
				t.Errorf("请求体应一个字节都不改：%s", gotBody)
			}
		})
	}

	// 被控制面拒绝（422 入参不合法、409 not_in_tree）：*RejectedError 带着 error 的原文，不是传输错误
	rawErr := `{"code":"not_in_tree","message":"任务不在任务树里","task_id":"t-1"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"ok":false,"data":null,"error":` + rawErr + `}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.RequestApprovalRaw(context.Background(), "wtok", "t-1", 7, json.RawMessage(`{"action":{"category":"other","action":"x"}}`))
	if got != nil {
		t.Errorf("被拒绝时不该有 data：%s", got)
	}
	var rej *RejectedError
	if !errors.As(err, &rej) || rej.Status != 409 || rej.Code != "not_in_tree" || string(rej.ErrorJSON()) != rawErr {
		t.Errorf("被拒绝应返回 *RejectedError（状态码与 error 原文都在）：%T %v", err, err)
	}
	if IsTransport(err) {
		t.Error("控制面的明确拒绝不是传输错误")
	}
}

func TestFetchResumeArtifact(t *testing.T) {
	content := []byte("the artifact of the child task")
	sha := Sha256Hex(content)
	var gotPath, gotAuth, gotFencing, gotAccept string
	status := 200
	declared := ""
	var served []byte
	codes := map[int]string{404: "artifact_not_found", 503: "storage_error", 409: "fencing_conflict", 401: "unauthorized"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotFencing, gotAccept = r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("X-Ohpcd-Fencing-Token"), r.Header.Get("Accept")
		if status != 200 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"` + codes[status] + `","message":"拒绝"}}`))
			return
		}
		if declared != "" {
			w.Header().Set("X-Ohpcd-Sha256", declared)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(served)))
		_, _ = w.Write(served)
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	served = content
	declared = sha
	art, err := c.FetchResumeArtifact(context.Background(), "wtok", "t-1", 7, "child-a", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if string(art.Data) != string(content) || art.Sha256 != sha || art.Bytes != int64(len(content)) {
		t.Errorf("产物：bytes=%d sha=%q", art.Bytes, art.Sha256)
	}
	if gotPath != "/v1/runners/tasks/t-1/resume-artifacts/child-a" || gotAuth != "Bearer wtok" || gotFencing != "7" || gotAccept != "application/octet-stream" {
		t.Errorf("请求形状：%s auth=%q fencing=%q accept=%q", gotPath, gotAuth, gotFencing, gotAccept)
	}
	// 没给摘要头：Sha256 为空，由调用方按认领应答里的 sha256 核对
	declared, served = "", content
	if art, err = c.FetchResumeArtifact(context.Background(), "wtok", "t-1", 7, "child-a", 1<<20); err != nil || art.Sha256 != "" {
		t.Errorf("没有摘要头时 Sha256 应为空：%+v %v", art, err)
	}
	// 控制面拒绝：各按状态码给出 ProtocolError（调用方按码决定重试还是失败）
	for _, tc := range []struct {
		status int
		code   string
	}{{404, "artifact_not_found"}, {503, "storage_error"}, {409, "fencing_conflict"}, {401, "unauthorized"}} {
		status = tc.status
		_, err := c.FetchResumeArtifact(context.Background(), "wtok", "t-1", 7, "child-a", 1<<20)
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.Status != tc.status || pe.Code != tc.code || IsTransport(err) {
			t.Errorf("HTTP %d 应给出 ProtocolError：%v", tc.status, err)
		}
	}
	status = 200
	// 超过大小上限：不读进内存，按传输错误
	_, err = c.FetchResumeArtifact(context.Background(), "wtok", "t-1", 7, "child-a", int64(len(content)-1))
	var te *TransportError
	if !errors.As(err, &te) || !strings.Contains(err.Error(), "大小上限") {
		t.Errorf("超过上限：%v", err)
	}
	// 没传完：长度对不上
	c.HTTPClient().Transport = &truncatingTransport{base: http.DefaultTransport}
	_, err = c.FetchResumeArtifact(context.Background(), "wtok", "t-1", 7, "child-a", 1<<20)
	if !errors.As(err, &te) || !strings.Contains(err.Error(), "没有传完") {
		t.Errorf("应答被截断：%v", err)
	}
	// 子任务编号里的特殊字符：转义后仍是路径里的一段
	c.HTTPClient().Transport = http.DefaultTransport
	if _, err := c.FetchResumeArtifact(context.Background(), "wtok", "t-1", 7, "a/b c", 1<<20); err != nil || gotPath != "/v1/runners/tasks/t-1/resume-artifacts/a%2Fb%20c" {
		t.Errorf("子任务编号应转义：path=%q err=%v", gotPath, err)
	}
}

// truncatingTransport 把应答正文截掉几个字节再交给调用方（模拟连接中途断开）。
type truncatingTransport struct{ base http.RoundTripper }

func (t *truncatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 200 {
		resp.Body = &truncatedBody{Reader: io.LimitReader(resp.Body, int64(len("the artifact")))}
	}
	return resp, nil
}

type truncatedBody struct{ io.Reader }

func (b *truncatedBody) Close() error { return nil }

func TestResultWithStatus(t *testing.T) {
	for _, tc := range []struct {
		status string
		body   string
	}{
		{"verifying", `{"ok":true,"data":{"status":"verifying"}}`},
		{"waiting_children", `{"ok":true,"data":{"status":"waiting_children"}}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(tc.body))
		}))
		c, err := New(srv.URL, Options{})
		if err != nil {
			t.Fatal(err)
		}
		rs, err := c.ResultWithStatus(context.Background(), "wtok", "t-1", 7, ResultBody{ResultSummary: map[string]any{"success": true}})
		if err != nil || rs == nil || rs.Status != tc.status {
			t.Errorf("/result：%+v %v", rs, err)
		}
		// 1.0 的 Result 仍然丢弃应答，照常可用
		if err := c.Result(context.Background(), "wtok", "t-1", 7, ResultBody{}); err != nil {
			t.Errorf("Result：%v", err)
		}
		srv.Close()
	}
	// 1.0 的控制面不带 status：解出来是空串，不算错
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, Options{})
	if rs, err := c.ResultWithStatus(context.Background(), "wtok", "t-1", 7, ResultBody{}); err != nil || rs == nil || rs.Status != "" {
		t.Errorf("没有 status 的应答：%+v %v", rs, err)
	}
}

func TestProtocol11Types(t *testing.T) {
	if Version11 != "runner-protocol/1.1" || ProtocolVersion11 != "1.1" || Version != "runner-protocol/1.0" {
		t.Errorf("协议版本常量：Version=%q Version11=%q ProtocolVersion11=%q", Version, Version11, ProtocolVersion11)
	}
	for _, k := range []string{"delegate", "ask", "return", "request-approval"} {
		if !IsTreeAPIKind(k) {
			t.Errorf("%s 应是任务树请求的种类", k)
		}
	}
	for _, k := range []string{"", "secret", "approval", "llm-key", "ask-approval", "Delegate", "ctx", "report"} {
		if IsTreeAPIKind(k) {
			t.Errorf("%q 不是任务树请求的种类", k)
		}
	}
	for _, s := range []string{"waiting_children", "waiting_answer", "ready_to_resume"} {
		if !IsHandedBackStatus(s) {
			t.Errorf("%s 应是「已交还工位」的任务状态", s)
		}
	}
	for _, s := range []string{"", "cancel_requested", "waiting_human", "running", "verifying"} {
		if IsHandedBackStatus(s) {
			t.Errorf("%s 不该被当成已交还", s)
		}
	}
}

func TestProtocol11LenientDecoding(t *testing.T) {
	// 完整的写法
	var res Resume
	full := `{"kind":"children","own_summary":{"note":"n"},"own_notes":"notes","question":null,"answer":null,
	  "children":[{"task_id":"c1","delegation_id":"d1","state":"completed","summary":{"success":true},"truncated":false,
	    "artifact":{"ref":"artifact://c1","sha256":"` + strings.Repeat("ab", 32) + `","bytes":12}},
	    {"task_id":"c2","delegation_id":"d2","state":"failed","error":"boom"}]}`
	if err := json.Unmarshal([]byte(full), &res); err != nil || res.Problem() != nil {
		t.Fatalf("完整的 resume：%v %v", err, res.Problem())
	}
	if res.Kind != "children" || len(res.Children) != 2 || res.Children[0].Artifact == nil || res.Children[0].Artifact.Bytes != 12 ||
		res.Children[1].State != "failed" || res.Children[1].Error != "boom" || res.OwnNotes == nil || *res.OwnNotes != "notes" {
		t.Errorf("解出来的内容不对：%+v", res)
	}
	if string(res.Raw) != full {
		t.Errorf("Raw 应是 resume 段的原文：%s", res.Raw)
	}
	// 等回答的续做
	var ans Resume
	if err := json.Unmarshal([]byte(`{"kind":"answer","question":{"question_id":"q1","kind":"choice","title":"t","body":"b","options":["a","b"]},
	  "answer":{"status":"answered","value":"b","note":"ok","by":"u1","at":"2026-12-09T00:00:00Z"}}`), &ans); err != nil || ans.Problem() != nil {
		t.Fatalf("answer：%v %v", err, ans.Problem())
	}
	if ans.Kind != "answer" || ans.Question == nil || len(ans.Question.Options) != 2 || ans.Answer == nil || ans.Answer.Value == nil || *ans.Answer.Value != "b" {
		t.Errorf("解出来的内容不对：%+v", ans)
	}
	// resume 写坏了：解出零值并记下原因，不让整个认领应答解码失败。
	// （JSON 本身有语法错误——括号没闭合之类——不在此列：那种应答整体就解不出来，与 1.0 一样按控制面的坏应答处理）
	for _, bad := range []string{
		`{"kind":"children","children":[{"task_id":42}]}`,
		`{"kind":"children","children":"nope"}`,
		`{"kind":"answer","answer":{"status":7}}`,
		`{"kind":"children","children":[{"task_id":"c","artifact":"nope"}]}`,
		`{"kind":"answer","question":"not-an-object"}`,
	} {
		var r Resume
		if err := json.Unmarshal([]byte(bad), &r); err != nil {
			t.Errorf("写坏的 resume 不该让认领失败：%s → %v", bad, err)
			continue
		}
		if r.Problem() == nil {
			t.Errorf("写坏的 resume 应记下原因：%s", bad)
		}
	}
	var r Resume
	if err := json.Unmarshal([]byte(`{"kind":"answer","answer":{"status":"approved"},"extra_after_1_1":{"x":1}}`), &r); err != nil || r.Problem() != nil {
		t.Errorf("以后加的字段不影响：%v %v", err, r.Problem())
	}
	// 类型根本不对（不是一个对象）：同样按写坏处理——不让认领失败，但续做前会因 Problem 报基础设施错误
	if err := json.Unmarshal([]byte(`"a string"`), &r); err != nil || r.Problem() == nil || r.Kind != "" {
		t.Errorf("不是对象的 resume：err=%v problem=%v kind=%q", err, r.Problem(), r.Kind)
	}

	var tree TaskTree
	if err := json.Unmarshal([]byte(`{"tree_id":"t1","depth":3,"parent_task_id":"p1"}`), &tree); err != nil || tree.Problem() != nil || tree.TreeID != "t1" || tree.Depth != 3 || tree.ParentTaskID == nil {
		t.Errorf("task.tree：%+v %v %v", tree, err, tree.Problem())
	}
	if err := json.Unmarshal([]byte(`{"depth":"zero"}`), &tree); err != nil || tree.Problem() == nil || tree.Depth != 0 {
		t.Errorf("写坏的 task.tree：%+v %v %v", tree, err, tree.Problem())
	}
	var p TaskProtocol
	if err := json.Unmarshal([]byte(`{"min_version":"1.1","task_api":["delegate","ask"]}`), &p); err != nil || p.Problem() != nil || p.MinVersion != "1.1" || len(p.TaskAPI) != 2 {
		t.Errorf("task.protocol：%+v %v %v", p, err, p.Problem())
	}
	if err := json.Unmarshal([]byte(`{"task_api":"delegate,ask"}`), &p); err != nil || p.Problem() == nil || p.TaskAPI != nil {
		t.Errorf("写坏的 task.protocol：%+v %v %v", p, err, p.Problem())
	}
	if err := json.Unmarshal([]byte(`{}`), &p); err != nil || p.Problem() != nil || p.TaskAPI != nil {
		t.Errorf("空对象：%+v %v %v", p, err, p.Problem())
	}

	// 认领应答：不带 1.1 的字段（1.0 的控制面）与带 1.1 的字段都解得出来；resume 在顶层
	var claim ClaimResponse
	if err := json.Unmarshal([]byte(`{"task":{"task_id":"t1","type":"ci.job"},"lease":{"fencing_token":7}}`), &claim); err != nil || claim.Task.Tree != nil || claim.Task.Protocol != nil || claim.Resume != nil {
		t.Errorf("1.0 的认领应答：%+v %v", claim, err)
	}
	if err := json.Unmarshal([]byte(`{"task":{"task_id":"t1","tree":{"tree_id":"x","depth":1},"protocol":{"task_api":["delegate"]}},"lease":{},
	  "resume":{"kind":"children","children":[{"task_id":"c"}]}}`), &claim); err != nil || claim.Resume == nil || claim.Resume.Kind != "children" || claim.Task.Tree == nil || claim.Task.Protocol == nil {
		t.Errorf("1.1 的认领应答：%+v %v", claim, err)
	}
}

func TestRegisterBodyProtocolVersionIsAdditive(t *testing.T) {
	b, err := json.Marshal(RegisterBody{Hostname: "h"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "protocol_version") {
		t.Errorf("没设 protocol_version 时不该带这个字段（与 1.0 的请求体一字不差）：%s", b)
	}
	b, _ = json.Marshal(RegisterBody{Hostname: "h", ProtocolVersion: ProtocolVersion11})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m["protocol_version"] != "1.1" {
		t.Errorf("设了应发出：%s", b)
	}
	var back RegisterBody
	_ = json.Unmarshal([]byte(`{"hostname":"h","protocol_version":"1.1"}`), &back)
	if back.ProtocolVersion != "1.1" {
		t.Errorf("解回来：%+v", back)
	}
}
