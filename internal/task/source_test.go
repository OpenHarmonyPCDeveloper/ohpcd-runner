// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 取源码包（§3.15）与下载动作包这两条通道：请求形状、错误归类、跳转限制、contextFor 的注入。
func TestSourceAndArchiveChannels(t *testing.T) {
	f := newFixture(t)
	payload := []byte{0x1f, 0x8b, 0x08, 0x00, 9, 9}
	var sawPath, sawQuery, sawAuth, sawFencing, sawAccept string
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/source/archive"):
			sawPath, sawQuery = r.URL.EscapedPath(), r.URL.RawQuery
			sawAuth, sawFencing, sawAccept = r.Header.Get("Authorization"), r.Header.Get("X-Ohpcd-Fencing-Token"), r.Header.Get("Accept")
			switch r.URL.Query().Get("ref") {
			case "missing":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"source_unavailable","message":"no such ref"}}`))
			case "boom":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"storage_error","message":"object storage down"}}`))
			case "expired":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"unauthorized","message":"token expired"}}`))
			case "conflict":
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"fencing_conflict","message":"lease moved"}}`))
			case "limited":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"archive_rate_limited","message":"slow down"}}`))
			default:
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(payload)
			}
		case strings.HasSuffix(r.URL.Path, "/ok.tar.gz"):
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(payload)
		case strings.HasSuffix(r.URL.Path, "/gone.tar.gz"):
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/broken.tar.gz"):
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/hop.tar.gz"):
			http.Redirect(w, r, srv.URL+"/actions/ok.tar.gz", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/away.tar.gz"):
			http.Redirect(w, r, "https://elsewhere.invalid/x.tar.gz", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/downgrade.tar.gz"):
			http.Redirect(w, r, "http://127.0.0.1/x.tar.gz", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/loop.tar.gz"):
			http.Redirect(w, r, srv.URL+"/actions/loop.tar.gz", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	// 控制面地址就指向这台测试服务器：源码包接口与动作包下载都从它走（下载用的是同一个信任）
	client, err := protocol.New(srv.URL, protocol.Options{CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})})
	if err != nil {
		t.Fatal(err)
	}
	f.deps.Client = client
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask("t-src", nil)))
	defer cleanup()
	ctx := context.Background()

	wantFailure := func(err error, infra bool, text ...string) {
		t.Helper()
		var tf *executor.Failure
		if !errors.As(err, &tf) || tf.IsInfra != infra {
			t.Fatalf("应当是基础设施失败=%t 的任务级失败，实际 %v", infra, err)
		}
		for _, s := range text {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("错误信息应含 %q：%v", s, err)
			}
		}
	}

	// 正常取到：查询参数、鉴权头、fencing 头、正文原样流回
	body, n, err := r.source(ctx, "t-src", executor.SourceSpec{Repository: "o/r", Ref: "main", Sha: "abc"})
	if err != nil {
		t.Fatalf("source：%v", err)
	}
	got, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || string(got) != string(payload) || n != int64(len(payload)) {
		t.Fatalf("正文 / 长度：%x %d %v", got, n, err)
	}
	if sawPath != "/v1/runners/tasks/t-src/source/archive" || sawQuery != "ref=main&sha=abc" {
		t.Errorf("请求形状：%s %s", sawPath, sawQuery)
	}
	if sawAuth != "Bearer "+f.fc.WorkerToken() || sawFencing != strconv.Itoa(int(r.lease.FencingToken)) || sawAccept != "application/gzip" {
		t.Errorf("鉴权 / fencing / Accept：%q %q %q", sawAuth, sawFencing, sawAccept)
	}
	// 只能取本任务的
	_, _, err = r.source(ctx, "other-task", executor.SourceSpec{Ref: "main"})
	wantFailure(err, false, "只能取本任务的")

	_, _, err = r.source(ctx, "t-src", executor.SourceSpec{Ref: "missing"})
	wantFailure(err, false, "控制面没有给出源码包", "source_unavailable", "no such ref")
	_, _, err = r.source(ctx, "t-src", executor.SourceSpec{Ref: "boom"})
	wantFailure(err, true, "控制面取源码出错", "storage_error")
	_, _, err = r.source(ctx, "t-src", executor.SourceSpec{Ref: "limited"})
	wantFailure(err, true, "取源码被限流", "archive_rate_limited", "slow down")
	_, _, err = r.source(ctx, "t-src", executor.SourceSpec{Ref: "expired"})
	if !errors.Is(err, errUnauthorized) {
		t.Errorf("401 应原样返回 errUnauthorized：%v", err)
	}
	_, _, err = r.source(ctx, "t-src", executor.SourceSpec{Ref: "conflict"})
	if !errors.Is(err, errLeaseLost) || !r.leaseLost.Load() {
		t.Errorf("fencing 冲突应判为租约丢失：%v", err)
	}

	// 下载动作包
	get := func(rawURL string) (string, error) {
		body, _, err := r.downloadArchive(context.Background(), rawURL)
		if body != nil {
			defer body.Close()
			b, rerr := io.ReadAll(body)
			return string(b), rerr
		}
		return "", err
	}
	if b, err := get(srv.URL + "/actions/ok.tar.gz"); err != nil || b != string(payload) {
		t.Errorf("正常下载：%x %v", b, err)
	}
	if b, err := get(srv.URL + "/actions/hop.tar.gz"); err != nil || b != string(payload) {
		t.Errorf("同一站点内的跳转应该跟上：%x %v", b, err)
	}
	_, err = get("http://127.0.0.1/actions/ok.tar.gz")
	wantFailure(err, false, "https")
	_, err = get("https://user:pw@127.0.0.1/actions/ok.tar.gz")
	wantFailure(err, false, "https")
	_, err = get(srv.URL + "/actions/gone.tar.gz")
	wantFailure(err, false, "找不到这个动作", "404")
	_, err = get(srv.URL + "/actions/broken.tar.gz")
	wantFailure(err, true, "HTTP 500")
	for _, name := range []string{"away", "downgrade", "loop"} {
		_, err = get(srv.URL + "/actions/" + name + ".tar.gz")
		wantFailure(err, false, "跳转不被允许")
	}
	_, err = get("https://127.0.0.1:1/actions/ok.tar.gz")
	wantFailure(err, true, "下载动作失败")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := r.downloadArchive(cancelled, srv.URL+"/actions/ok.tar.gz"); !errors.Is(err, context.Canceled) {
		t.Errorf("调用方取消：%v", err)
	}

	// contextFor 把两条通道交给执行器
	api, err := startTaskAPI()
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	r.api = api
	c := r.contextFor(nil)
	if c.Source == nil || c.DownloadArchive == nil {
		t.Fatal("contextFor 没有把取源码 / 下载动作的通道交给执行器")
	}
	if body, _, err := c.Source.Open(context.Background(), "t-src", executor.SourceSpec{Ref: "main"}); err != nil {
		t.Errorf("经 Context.Source 取源码：%v", err)
	} else {
		_ = body.Close()
	}
}

func TestSiteOf(t *testing.T) {
	cases := map[string]string{
		"codeload.github.com": "github.com", "github.com": "github.com", "Git.Example.CO.uk": "co.uk",
		"127.0.0.1:8443": "0.1", "[::1]:443": "[::1]", "host.internal": "host.internal",
	}
	for host, want := range cases {
		if got := siteOf(host); got != want {
			t.Errorf("siteOf(%q) = %q，want %q", host, got, want)
		}
	}
}
