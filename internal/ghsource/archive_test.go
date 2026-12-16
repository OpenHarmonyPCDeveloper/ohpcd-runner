// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
)

// 取压缩包的既当取源码的，也当下载动作包的。
var (
	_ executor.SourceFetcher     = (*ArchiveFetcher)(nil)
	_ executor.ArchiveDownloader = (*ArchiveFetcher)(nil).Download
)

// archiveTestToken 是测试用的作业令牌（占位值）。
const archiveTestToken = "job-token-for-tests"

type replyFunc func(w http.ResponseWriter, r *http.Request)

// fakeArchive 是假的 GitHub：api 当接口，codeload 当压缩包主机，extra 用来冒充别的主机。
type fakeArchive struct {
	api, codeload, extra *httptest.Server

	mu            sync.Mutex
	auth          map[string][]string // 每个主机收到的 Authorization 头，按次序（空串 = 没带）
	paths         map[string][]string // 每个主机收到的路径，按次序
	accept        map[string][]string // 每个主机收到的 Accept 头，按次序
	apiReply      replyFunc           // 为空 = 回 302 到压缩包主机
	codeloadReply replyFunc           // 为空 = 回 200 加一个压缩包
}

func newFakeArchive(t *testing.T) *fakeArchive {
	t.Helper()
	f := &fakeArchive{auth: map[string][]string{}, paths: map[string][]string{}, accept: map[string][]string{}}
	f.api = f.serve(t, "api")
	f.codeload = f.serve(t, "codeload")
	f.extra = f.serve(t, "extra")
	return f
}

func (f *fakeArchive) serve(t *testing.T, name string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.record(name, r)
		switch name {
		case "api":
			if f.apiReply != nil {
				f.apiReply(w, r)
				return
			}
			// 同线上的接口：只接受表示要 JSON 的 Accept，其余回 415。
			if r.Header.Get("Accept") != "application/vnd.github+json" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnsupportedMediaType)
				_, _ = w.Write([]byte(`{"message":"Unsupported 'Accept' header"}`))
				return
			}
			// /repos/<owner>/<repo>/tarball/<版本> 跳到压缩包主机。
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			w.Header().Set("Location", f.codeload.URL+"/"+parts[1]+"/"+parts[2]+"/legacy.tar.gz/"+strings.Join(parts[4:], "/"))
			w.WriteHeader(http.StatusFound)
		case "codeload":
			if f.codeloadReply != nil {
				f.codeloadReply(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/x-gzip")
			_, _ = w.Write(gzBytes(t, "archive-bytes"))
		default:
			_, _ = w.Write([]byte("should not be reached"))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (f *fakeArchive) record(name string, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth[name] = append(f.auth[name], r.Header.Get("Authorization"))
	f.paths[name] = append(f.paths[name], r.URL.Path)
	if f.accept == nil {
		f.accept = map[string][]string{}
	}
	f.accept[name] = append(f.accept[name], r.Header.Get("Accept"))
}

func (f *fakeArchive) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.paths[name])
}

func (f *fakeArchive) auths(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auth[name]...)
}

func (f *fakeArchive) accepts(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.accept[name]...)
}

func (f *fakeArchive) lastPath(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.paths[name])
	if n == 0 {
		return ""
	}
	return f.paths[name][n-1]
}

// fetcher 把取压缩包的接到假 GitHub 上；发请求用的连接只能访问本机回环地址，重试前几乎不等待。
func (f *fakeArchive) fetcher(tok func() string) *ArchiveFetcher {
	a := NewArchiveFetcher(tok)
	a.apiHost = strings.TrimPrefix(f.api.URL, "http://")
	a.codeloadHost = strings.TrimPrefix(f.codeload.URL, "http://")
	a.retryWait = time.Millisecond
	a.tr = loopbackOnly(f.api.Client()).Transport
	return a
}

func gzBytes(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func statusWithJSON(status int, header map[string]string) replyFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"nope"}`))
	}
}

// actionURL 是执行器拼出的那种动作地址，这里指向假的压缩包主机。
func (f *fakeArchive) actionURL() string {
	return f.codeload.URL + "/octo/hello-world/tar.gz/v1.2.3"
}

func TestArchiveFetcherDownloadsWithToken(t *testing.T) {
	f := newFakeArchive(t)
	a := f.fetcher(func() string { return archiveTestToken })
	body, n, err := a.Download(context.Background(), f.actionURL())
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("读取压缩包: %v", err)
	}
	if want := gzBytes(t, "archive-bytes"); !bytes.Equal(got, want) {
		t.Fatalf("拿到的内容不对：长度 %d，应当是 %d", len(got), len(want))
	}
	if n != int64(len(got)) {
		t.Fatalf("长度报成了 %d，应当是 %d", n, len(got))
	}
	if p := f.lastPath("api"); p != "/repos/octo/hello-world/tarball/v1.2.3" {
		t.Fatalf("接口收到的路径是 %q", p)
	}
	if p := f.lastPath("codeload"); p != "/octo/hello-world/legacy.tar.gz/v1.2.3" {
		t.Fatalf("压缩包主机收到的路径是 %q", p)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+archiveTestToken))
	if got := f.auths("api"); len(got) != 1 || got[0] != wantAuth {
		t.Fatalf("接口上的凭据不对：共 %d 个请求", len(got))
	}
	if got := f.auths("codeload"); len(got) != 1 || got[0] != "" {
		t.Fatalf("压缩包主机上不该带凭据：共 %d 个请求", len(got))
	}
	// 接口只接受表示要 JSON 的 Accept（线上带 application/octet-stream 会被拒绝，回 415）。
	if got := f.accepts("api"); len(got) != 1 || got[0] != "application/vnd.github+json" {
		t.Fatalf("接口收到的 Accept 不对：共 %d 个请求", len(got))
	}
}

func TestArchiveFetcherPublicWithoutToken(t *testing.T) {
	f := newFakeArchive(t)
	for name, a := range map[string]*ArchiveFetcher{
		"没有取令牌的函数": f.fetcher(nil),
		"取到空串":     f.fetcher(func() string { return "" }),
	} {
		body, _, err := a.Download(context.Background(), f.actionURL())
		if err != nil {
			t.Fatalf("%s: Download: %v", name, err)
		}
		_ = body.Close()
	}
	if got := f.auths("api"); len(got) != 2 || got[0] != "" || got[1] != "" {
		t.Fatalf("不带令牌时不该带凭据：共 %d 个请求", len(got))
	}
}

func TestArchiveFetcherOpenSource(t *testing.T) {
	f := newFakeArchive(t)
	a := f.fetcher(func() string { return archiveTestToken })
	sha := strings.Repeat("ab", 20)
	cases := []struct {
		name string
		spec executor.SourceSpec
		path string
	}{
		{"按提交号", executor.SourceSpec{Repository: "octo/hello-world", Ref: "refs/heads/main", Sha: sha}, "/repos/octo/hello-world/tarball/" + sha},
		{"按分支", executor.SourceSpec{Repository: "octo/hello-world", Ref: "refs/heads/main"}, "/repos/octo/hello-world/tarball/refs/heads/main"},
		{"按标签", executor.SourceSpec{Repository: "octo/hello-world", Ref: "v1"}, "/repos/octo/hello-world/tarball/v1"},
	}
	for _, c := range cases {
		body, _, err := a.Open(context.Background(), "task-1", c.spec)
		if err != nil {
			t.Fatalf("%s: Open: %v", c.name, err)
		}
		_ = body.Close()
		if p := f.lastPath("api"); p != c.path {
			t.Fatalf("%s: 接口收到的路径是 %q，应当是 %q", c.name, p, c.path)
		}
	}
	bad := []executor.SourceSpec{
		{Repository: "octo", Ref: "main"},
		{Repository: "octo/hello-world", Sha: "not-a-commit"},
		{Repository: "octo/hello-world"},
		{Repository: "octo/hello-world", Ref: "a/../b"},
		{Repository: "octo/hello-world", Ref: "main?x=1"},
	}
	before := f.count("api")
	for i, spec := range bad {
		_, _, err := a.Open(context.Background(), "task-1", spec)
		failure, ok := executor.AsFailure(err)
		if !ok || failure.IsInfra {
			t.Fatalf("第 %d 个规格应当按任务失败报错，得到 %v", i, err)
		}
	}
	if got := f.count("api") - before; got != 0 {
		t.Fatalf("规格不对时不该发请求，发了 %d 个", got)
	}
}

// GitHub 给的源码压缩包外面带一层包装目录：取压缩包的部件要向内置 checkout 说明这一点（执行器据此在解包时剥掉这一层）。
func TestArchiveFetcherDeclaresNestedArchive(t *testing.T) {
	var nested executor.SourceArchiveNested = NewArchiveFetcher(nil)
	if !nested.NestedArchive() {
		t.Error("GitHub 的仓库压缩包外面带一层包装目录，NestedArchive 应当说明这一点")
	}
}

func TestArchiveFetcherDownloadURL(t *testing.T) {
	f := newFakeArchive(t)
	a := f.fetcher(nil)
	good := map[string]string{
		f.codeload.URL + "/octo/hello-world/tar.gz/v4":          "/repos/octo/hello-world/tarball/v4",
		f.api.URL + "/repos/octo/hello-world/tarball/v4":        "/repos/octo/hello-world/tarball/v4",
		f.codeload.URL + "/octo/hello-world/tar.gz/feature/x/y": "/repos/octo/hello-world/tarball/feature/x/y",
	}
	for raw, path := range good {
		body, _, err := a.Download(context.Background(), raw)
		if err != nil {
			t.Fatalf("%s: Download: %v", raw, err)
		}
		_ = body.Close()
		if p := f.lastPath("api"); p != path {
			t.Fatalf("%s: 接口收到的路径是 %q，应当是 %q", raw, p, path)
		}
	}
	bad := []string{
		"https://example.com/octo/hello-world/tar.gz/v1",
		"https://api.github.com/other",
		"https://codeload.github.com/octo/hello-world/tar.gz/a/../b",
		"https://codeload.github.com/octo/hello-world/tar.gz",
		"https://user:pw@codeload.github.com/octo/hello-world/tar.gz/v1",
		"https://codeload.github.com/octo/hello-world/tar.gz/v1?x=1",
		"http://codeload.github.com/octo/hello-world/tar.gz/v1",
		"https://" + a.codeloadHost + "/octo/hello-world/tar.gz/v1",
	}
	before := f.count("api") + f.count("codeload")
	for i, raw := range bad {
		_, _, err := a.Download(context.Background(), raw)
		failure, ok := executor.AsFailure(err)
		if !ok || failure.IsInfra {
			t.Fatalf("第 %d 个地址应当按任务失败报错，得到 %v", i, err)
		}
		if strings.Contains(err.Error(), "pw@") {
			t.Fatalf("第 %d 个地址的报错里带出了地址里的用户信息", i)
		}
	}
	if got := f.count("api") + f.count("codeload") - before; got != 0 {
		t.Fatalf("地址不认识时不该发请求，发了 %d 个", got)
	}
}

// 主机名不分大小写：写成大写的 GitHub 主机也认得。
func TestArchiveFetcherHostCaseInsensitive(t *testing.T) {
	f := newFakeArchive(t)
	a := f.fetcher(nil)
	a.codeloadHost = "CODELOAD.github.com"
	_, _, err := a.Download(context.Background(), "https://codeload.github.com/octo/hello-world/tar.gz/v4")
	failure, ok := executor.AsFailure(err)
	// 压缩包主机认成了 GitHub 的，接口跳转回来的地址是假服务器，所以这一步会停在跳转的核对上；
	// 要看的是地址已经被认出来并交给了接口。
	if !ok || !failure.IsInfra || !strings.Contains(err.Error(), "跳转地址不对") {
		t.Fatalf("得到 %v", err)
	}
	if p := f.lastPath("api"); p != "/repos/octo/hello-world/tarball/v4" {
		t.Fatalf("接口收到的路径是 %q", p)
	}

	b := f.fetcher(nil)
	b.apiHost = "api.github.com"
	before := f.count("api")
	_, _, err = b.Download(context.Background(), "https://API.github.com/repos/octo/hello-world/tarball/v4")
	failure, ok = executor.AsFailure(err)
	// 接口的主机认成了 GitHub 的，测试的连接发不出去——报错里是拼给接口的路径。
	if !ok || !failure.IsInfra || !strings.Contains(err.Error(), "repos/octo/hello-world/tarball/v4") {
		t.Fatalf("得到 %v", err)
	}
	if f.count("api") != before {
		t.Fatal("认成 GitHub 接口的请求不该发给假服务器")
	}
}

func TestArchiveFetcherRedirectRules(t *testing.T) {
	cases := []struct {
		name   string
		setUp  func(f *fakeArchive)
		wantIn string
	}{
		{"跳到别的主机", func(f *fakeArchive) {
			f.apiReply = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", f.extra.URL+"/octo/hello-world/legacy.tar.gz/v1")
				w.WriteHeader(http.StatusFound)
			}
		}, "跳转地址不对"},
		{"跳转地址里带用户信息", func(f *fakeArchive) {
			f.apiReply = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "http://someone@"+strings.TrimPrefix(f.codeload.URL, "http://")+"/octo/hello-world/legacy.tar.gz/v1")
				w.WriteHeader(http.StatusFound)
			}
		}, "跳转地址不对"},
		{"跳转地址与压缩包主机的协议不一致", func(f *fakeArchive) {
			f.apiReply = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://"+strings.TrimPrefix(f.codeload.URL, "http://")+"/octo/hello-world/legacy.tar.gz/v1")
				w.WriteHeader(http.StatusFound)
			}
		}, "跳转地址不对"},
		{"没有跳转地址", func(f *fakeArchive) {
			f.apiReply = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) }
		}, "没有给出压缩包的跳转地址"},
		{"压缩包主机又跳转", func(f *fakeArchive) {
			f.codeloadReply = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", f.extra.URL+"/again")
				w.WriteHeader(http.StatusFound)
			}
		}, "又跳转了一次"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeArchive(t)
			c.setUp(f)
			body, _, err := f.fetcher(func() string { return archiveTestToken }).Download(context.Background(), f.actionURL())
			if err == nil {
				_ = body.Close()
				t.Fatal("应当报错")
			}
			failure, ok := executor.AsFailure(err)
			if !ok || !failure.IsInfra {
				t.Fatalf("应当按基础设施问题报错，得到 %v", err)
			}
			if !strings.Contains(err.Error(), c.wantIn) {
				t.Fatalf("报错是 %q，应当包含 %q", err.Error(), c.wantIn)
			}
			if f.count("extra") != 0 {
				t.Fatal("不该向别的主机发请求")
			}
			if got := f.auths("codeload"); len(got) > 0 && got[0] != "" {
				t.Fatal("压缩包主机上不该带凭据")
			}
		})
	}
}

func TestArchiveFetcherStatuses(t *testing.T) {
	cases := []struct {
		name   string
		where  string
		status int
		header map[string]string
		infra  bool
		tries  int
		wantIn string
	}{
		{"接口 404", "api", http.StatusNotFound, nil, false, 1, "HTTP 404"},
		{"接口 401", "api", http.StatusUnauthorized, nil, false, 1, "HTTP 401"},
		{"接口 403", "api", http.StatusForbidden, nil, false, 1, "HTTP 403"},
		{"接口 400", "api", http.StatusBadRequest, nil, false, 1, "HTTP 400"},
		{"接口限流（403 且额度用完）", "api", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Limit": "60"}, true, 3, "HTTP 403"},
		{"接口 429", "api", http.StatusTooManyRequests, nil, true, 3, "HTTP 429"},
		{"接口 500", "api", http.StatusInternalServerError, nil, true, 3, "HTTP 500"},
		{"压缩包主机 404", "codeload", http.StatusNotFound, nil, false, 1, "HTTP 404"},
		{"压缩包主机 500", "codeload", http.StatusInternalServerError, nil, true, 3, "HTTP 500"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeArchive(t)
			if c.where == "api" {
				f.apiReply = statusWithJSON(c.status, c.header)
			} else {
				f.codeloadReply = statusWithJSON(c.status, c.header)
			}
			body, _, err := f.fetcher(func() string { return archiveTestToken }).Download(context.Background(), f.actionURL())
			if err == nil {
				_ = body.Close()
				t.Fatal("应当报错")
			}
			failure, ok := executor.AsFailure(err)
			if !ok || failure.IsInfra != c.infra {
				t.Fatalf("归类不对，得到 %v", err)
			}
			for _, want := range []string{c.wantIn, "nope"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("报错是 %q，应当包含 %q", err.Error(), want)
				}
			}
			if got := f.count(c.where); got != c.tries {
				t.Fatalf("%s 一共收到 %d 个请求，应当是 %d 个", c.where, got, c.tries)
			}
			for _, auth := range f.auths("codeload") {
				if auth != "" {
					t.Fatal("压缩包主机上不该带凭据")
				}
			}
		})
	}
}

// 作业令牌读不了仓库内容（工作流里 permissions 没有给 contents: read）：GitHub 回 403 加这句说明，
// 报错里要带一句怎么改，并且不重试。
func TestArchiveFetcherTokenWithoutPermission(t *testing.T) {
	f := newFakeArchive(t)
	f.apiReply = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
	}
	body, _, err := f.fetcher(func() string { return archiveTestToken }).Download(context.Background(), f.actionURL())
	if err == nil {
		_ = body.Close()
		t.Fatal("应当报错")
	}
	if failure, ok := executor.AsFailure(err); !ok || failure.IsInfra {
		t.Fatalf("应当是步骤失败（不重试），得到 %v", err)
	}
	for _, want := range []string{"Resource not accessible by integration", "contents: read"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("报错是 %q，应当包含 %q", err.Error(), want)
		}
	}
	if got := f.count("api"); got != 1 {
		t.Fatalf("接口一共收到 %d 个请求，应当是 1 个", got)
	}
}

func TestArchiveFetcherNotGzip(t *testing.T) {
	f := newFakeArchive(t)
	f.codeloadReply = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":"not an archive"}`))
	}
	body, _, err := f.fetcher(nil).Download(context.Background(), f.actionURL())
	if body != nil {
		_ = body.Close()
	}
	failure, ok := executor.AsFailure(err)
	if !ok || !failure.IsInfra || !strings.Contains(err.Error(), "不是压缩包") {
		t.Fatalf("应当报「不是压缩包」，得到 %v", err)
	}
	if strings.Contains(err.Error(), "not an archive") {
		t.Fatal("报错里不该带出应答体的内容")
	}
}

func TestArchiveFetcherCancelled(t *testing.T) {
	f := newFakeArchive(t)
	started := make(chan struct{})
	f.apiReply = func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done() // 等请求被取消
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := f.fetcher(nil)
	done := make(chan error, 1)
	go func() {
		body, _, err := a.Download(ctx, f.actionURL())
		if body != nil {
			_ = body.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("请求没有发出去")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消之后应当原样带回取消的原因，得到 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消之后没有返回")
	}
}

// flakyTransport 第一次发请求时报网络错误，之后照常。
type flakyTransport struct {
	http.RoundTripper
	calls int32
}

func (f *flakyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if atomic.AddInt32(&f.calls, 1) == 1 {
		return nil, errors.New("connection reset by peer")
	}
	return f.RoundTripper.RoundTrip(r)
}

func TestArchiveFetcherRetriesNetworkError(t *testing.T) {
	f := newFakeArchive(t)
	a := f.fetcher(nil)
	a.tr = &flakyTransport{RoundTripper: a.tr}
	body, _, err := a.Download(context.Background(), f.actionURL())
	if err != nil {
		t.Fatalf("网络错误之后应当重试成功，得到 %v", err)
	}
	_ = body.Close()
	if got := f.count("api"); got != 1 {
		t.Fatalf("接口应当只收到重试的那 1 个请求，收到 %d 个", got)
	}
}

func TestArchiveRetryAfter(t *testing.T) {
	cases := map[string]time.Duration{
		"":      0,
		"abc":   0,
		"0":     0,
		"-5":    0,
		"5":     5 * time.Second,
		" 7 ":   7 * time.Second,
		"99999": archiveMaxRetryWait,
	}
	for raw, want := range cases {
		h := http.Header{}
		h.Set("Retry-After", raw)
		if got := retryAfter(h); got != want {
			t.Fatalf("Retry-After %q 得到 %v，应当是 %v", raw, got, want)
		}
	}
}
