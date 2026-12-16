// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// 源码包接口（§3.15）：路径、查询参数、鉴权头与流式应答的形状。
func TestClientOpensSourceArchive(t *testing.T) {
	var gotMethod, gotPath, gotQuery, gotAuth, gotFencing, gotAccept string
	payload := []byte{0x1f, 0x8b, 0x08, 0x00, 1, 2, 3}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotQuery = r.Method, r.URL.EscapedPath(), r.URL.RawQuery
		gotAuth, gotFencing, gotAccept = r.Header.Get("Authorization"), r.Header.Get("X-Ohpcd-Fencing-Token"), r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	body, n, err := c.OpenSourceArchive(context.Background(), "wtok-1", "a/b c", 7, "main", "")
	if err != nil {
		t.Fatalf("OpenSourceArchive：%v", err)
	}
	defer body.Close()
	b, err := io.ReadAll(body)
	if err != nil || string(b) != string(payload) {
		t.Fatalf("正文要原样流回来：%x %v", b, err)
	}
	if n != int64(len(payload)) {
		t.Errorf("长度取 Content-Length：%d", n)
	}
	if gotMethod != http.MethodGet || gotPath != "/v1/runners/tasks/a%2Fb%20c/source/archive" {
		t.Errorf("请求：%s %s", gotMethod, gotPath)
	}
	if q := gotQuery; q != "ref=main" {
		t.Errorf("查询参数只要出现非空的键：%q", q)
	}
	if gotAuth != "Bearer wtok-1" || gotFencing != "7" {
		t.Errorf("鉴权 / fencing 头：%q %q", gotAuth, gotFencing)
	}
	if gotAccept != "application/gzip" {
		t.Errorf("Accept：%q", gotAccept)
	}

	// 没有 Content-Length 的流（先刷响应头，正文走分块传输）：长度报 -1
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.(http.Flusher).Flush()
		_, _ = w.Write(payload)
	}))
	defer srv2.Close()
	c2, err := New(srv2.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, n, err := c2.OpenSourceArchive(context.Background(), "wtok-1", "t", 1, "", "abc"); err != nil {
		t.Fatal(err)
	} else if n >= 0 {
		t.Errorf("没有 Content-Length 时长度应为 -1：%d", n)
	}
}

// 源码包接口的拒绝：信封里的错误、裸 JSON 的 detail、200 但不是 gzip。
func TestClientOpensSourceArchiveRejections(t *testing.T) {
	cases := []struct {
		what    string
		status  int
		ct      string
		body    string
		code    string
		message string
	}{
		{"信封里的错误", 404, "application/json", `{"ok":false,"error":{"code":"source_unavailable","message":"仓库里没有这个 ref"}}`, "source_unavailable", "仓库里没有这个 ref"},
		{"裸 JSON 的 detail", 422, "application/json", `{"detail":"sha 与 ref 对不上"}`, "HTTP_422", `"sha 与 ref 对不上"`},
		{"只有状态码", 503, "text/plain", `busy`, "HTTP_503", ""},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", c.ct)
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		cl, err := New(srv.URL, Options{})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = cl.OpenSourceArchive(context.Background(), "wtok-1", "t", 1, "", "")
		srv.Close()
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.Status != c.status || pe.Code != c.code || pe.Message != c.message {
			t.Errorf("%s：%+v", c.what, err)
		}
	}
	// 200 但回的是登录页
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>login</html>"))
	}))
	defer srv.Close()
	cl, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cl.OpenSourceArchive(context.Background(), "wtok-1", "t", 1, "", ""); !IsTransport(err) {
		t.Errorf("不是 gzip 的 200 应答要当传输错误：%v", err)
	}
	// 标成 octet-stream 的照收：解包那一侧会验 gzip 的魔数
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "Application/X-Gzip; charset=binary")
		_, _ = w.Write([]byte{0x1f})
	}))
	defer srv3.Close()
	cl3, err := New(srv3.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	body, _, err := cl3.OpenSourceArchive(context.Background(), "wtok-1", "t", 1, "", "")
	if err != nil {
		t.Fatalf("x-gzip（大小写、带参数）：%v", err)
	}
	body.Close()
}
