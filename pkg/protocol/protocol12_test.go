// Copyright 2026 OpenHarmonyPCDeveloper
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
	"strings"
	"testing"
)

// 协议次版本 1.2（PROTOCOL §3.23）：认领应答里的 source、换取限时下载地址、结果上报里的 source。

// 认领应答里的 source：有就解出来；没有（或为 null）按转发处理；写坏了不让认领失败，按没有处理。
func TestClaimResponseSource12(t *testing.T) {
	const src = `{"mode":"direct","provider":"github","method":"archive","url":"https://%s/o/r/tar.gz/%s","fallback":"relay"}`
	dec := func(data string) (*ClaimResponse, error) {
		var c ClaimResponse
		err := json.Unmarshal([]byte(data), &c)
		return &c, err
	}

	c, err := dec(`{"task":{"task_id":"t1","type":"ci.actions"},"lease":{"fencing_token":3},"grants":[],"source":` +
		strings.ReplaceAll(src, "%s", "x") + `}`)
	if err != nil {
		t.Fatalf("带 source 的认领应答解不开：%v", err)
	}
	s := c.Source
	if s == nil || !s.IsDirect() || s.Problem() != nil {
		t.Fatalf("source 应当解出来并判为直连：%+v", s)
	}
	if s.Mode != SourceModeDirect || s.Provider != "github" || s.Method != SourceMethodArchive || s.Fallback != SourceFallbackRelay ||
		!strings.HasPrefix(s.URL, "https://x/o/r/tar.gz/") {
		t.Errorf("字段不对：%+v", s)
	}
	// 不带 fallback = 允许退回；只有明确写了 none 才不退回
	if !FallbackAllowed("") || !FallbackAllowed("relay") || !FallbackAllowed("别的取值") || FallbackAllowed(SourceFallbackNone) {
		t.Errorf("FallbackAllowed 的判断不对")
	}

	for name, data := range map[string]string{
		"没有 source 字段":  `{"task":{"task_id":"t1"},"lease":{"fencing_token":3},"grants":[]}`,
		"source 为 null": `{"task":{"task_id":"t1"},"lease":{"fencing_token":3},"grants":[],"source":null}`,
	} {
		c, err := dec(data)
		if err != nil || c.Task == nil || c.Task.TaskID != "t1" {
			t.Fatalf("%s：认领应答应当照常解开：%+v %v", name, c, err)
		}
		if c.Source != nil || c.Source.IsDirect() {
			t.Errorf("%s：Source 应当为 nil（按转发处理）：%+v", name, c.Source)
		}
	}
	// mode 不是 direct 的：原样解出来，但不直连
	c, err = dec(`{"task":{"task_id":"t1"},"lease":{},"source":{"mode":"relay"}}`)
	if err != nil || c.Source == nil || c.Source.IsDirect() || c.Source.Mode != SourceModeRelay {
		t.Fatalf("mode = relay：%+v %v", c.Source, err)
	}
	// 写坏了：不是对象、字段类型不对——按没有处理（不直连），认领本身不受影响，原因留在 Problem 里。
	// （整份应答不是 JSON 的情形不在此列：那是整个认领应答解不开，由认领那一路按传输错误处理。）
	for name, data := range map[string]string{
		"不是对象":       `{"task":{"task_id":"t1"},"lease":{},"source":"direct"}`,
		"mode 的类型不对": `{"task":{"task_id":"t1"},"lease":{},"source":{"mode":"direct","url":5}}`,
		"是个数组":       `{"task":{"task_id":"t1"},"lease":{},"source":["direct"]}`,
	} {
		c, err := dec(data)
		if err != nil || c.Task == nil || c.Task.TaskID != "t1" {
			t.Fatalf("%s：写坏的 source 不该让认领失败：%+v %v", name, c, err)
		}
		if c.Source == nil || c.Source.Problem() == nil || c.Source.IsDirect() {
			t.Errorf("%s：应当记下原因并按转发处理：%+v", name, c.Source)
		}
	}

	// source 再序列化：字段名不变，没有的键不带（控制面的 Go 模块复用这个类型）
	b, err := json.Marshal(&Source{Mode: SourceModeDirect, Method: SourceMethodGit, URL: "https://x.invalid/o/r", Fallback: SourceFallbackNone})
	if err != nil || string(b) != `{"mode":"direct","method":"git","url":"https://x.invalid/o/r","fallback":"none"}` {
		t.Errorf("Source 序列化：%s %v", b, err)
	}
}

// 换取限时下载地址（§3.23）：POST、路径、工位令牌与 fencing 头、不带请求体；应答解成 SourceTicket；拒绝时是 ProtocolError。
func TestClientSourceTicket(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotFencing, gotAccept string
	var gotLength int64
	status, code := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.EscapedPath()
		gotAuth, gotFencing, gotAccept = r.Header.Get("Authorization"), r.Header.Get("X-Ohpcd-Fencing-Token"), r.Header.Get("Accept")
		body, _ := io.ReadAll(r.Body)
		gotLength = int64(len(body))
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ok":false,"data":null,"error":{"code":"` + code + `","message":"nope"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"method":"archive","url":"https://codeload.example.invalid/o/r/tar.gz/` +
			strings.Repeat("a", 40) + `?token=PLACEHOLDER-TICKET-VALUE","expires_at":"2026-12-09T13:00:00Z","fallback":"relay"},"error":null}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := c.SourceTicket(context.Background(), "wtok-1", "t/1", 9)
	if err != nil {
		t.Fatalf("SourceTicket：%v", err)
	}
	if ticket.Method != "archive" || !strings.HasPrefix(ticket.URL, "https://codeload.example.invalid/o/r/tar.gz/") ||
		ticket.ExpiresAt != "2026-12-09T13:00:00Z" || ticket.Fallback != "relay" {
		t.Errorf("应答不对：%+v", ticket)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/runners/tasks/t%2F1/source-ticket" {
		t.Errorf("请求：%s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer wtok-1" || gotFencing != "9" {
		t.Errorf("鉴权 / fencing 头：%q %q", gotAuth, gotFencing)
	}
	if gotLength != 0 {
		t.Errorf("这个接口不带请求体，实收 %d 字节", gotLength)
	}
	if gotAccept != "application/json" {
		t.Errorf("Accept：%q", gotAccept)
	}
	// 文字表示里不带地址（限时凭据在地址的查询串里）
	if s := ticket.String(); strings.Contains(s, "PLACEHOLDER") || strings.Contains(s, "https://") {
		t.Errorf("SourceTicket.String() 不该带出地址：%s", s)
	}

	for _, tc := range []struct {
		status int
		code   string
	}{
		{409, "fencing_conflict"}, {409, "source_mode_conflict"}, {502, "upstream_error"}, {401, "unauthorized"},
	} {
		status, code = tc.status, tc.code
		_, err := c.SourceTicket(context.Background(), "wtok-1", "t", 1)
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.Status != tc.status || pe.Code != tc.code {
			t.Errorf("HTTP %d %s：应解成 ProtocolError，实际 %v", tc.status, tc.code, err)
		}
		if IsFencingConflict(err) != (tc.code == "fencing_conflict") {
			t.Errorf("IsFencingConflict(%v) 的判断不对", err)
		}
	}
	// 控制面不可达：传输错误
	status, code = 0, ""
	dead, err := New("http://127.0.0.1:1", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dead.SourceTicket(context.Background(), "wtok-1", "t", 1); !IsTransport(err) {
		t.Errorf("连不上控制面应是传输错误：%v", err)
	}
}

// 结果上报里的 source：不填时不序列化；填了形状是 {mode, method, archive_sha256?, archive_bytes?, fallback, error?}。
func TestResultBodySource12(t *testing.T) {
	b, err := json.Marshal(ResultBody{ResultSummary: map[string]any{"success": true}})
	if err != nil || strings.Contains(string(b), "source") {
		t.Errorf("不填 source 时请求体里不该有这个键：%s %v", b, err)
	}
	b, err = json.Marshal(ResultBody{ResultSummary: map[string]any{}, Source: &ResultSource{
		Mode: SourceModeRelay, Method: SourceMethodControl, Fallback: true, Error: "托管平台返回 HTTP 429",
	}})
	want := `{"result_summary":{},"result_ref":null,"cost":null,"source":{"mode":"relay","method":"control","fallback":true,"error":"托管平台返回 HTTP 429"}}`
	if err != nil || string(b) != want {
		t.Errorf("退回转发时的 source：%s %v", b, err)
	}
	b, _ = json.Marshal(&ResultSource{Mode: SourceModeDirect, Method: SourceMethodArchive, ArchiveSha256: "ab", ArchiveBytes: 12})
	if string(b) != `{"mode":"direct","method":"archive","archive_sha256":"ab","archive_bytes":12,"fallback":false}` {
		t.Errorf("直连成功时的 source：%s", b)
	}
	// 控制面给的请求体解回来也是同样的字段
	var in ResultBody
	if err := json.Unmarshal([]byte(want), &in); err != nil || in.Source == nil || !in.Source.Fallback || in.Source.Method != SourceMethodControl {
		t.Errorf("解回来：%+v %v", in.Source, err)
	}
}
