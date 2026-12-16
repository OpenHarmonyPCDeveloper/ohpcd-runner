// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 连接复用的参数：池里最多 4 条，空闲连接的存活时间明显短于控制面的 120 秒，建连与握手各有超时。
func TestClientPoolingSettings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rt, ok := c.hc.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("传输层应是 *http.Transport：%T", c.hc.Transport)
	}
	if rt.DisableKeepAlives {
		t.Error("应当复用连接（DisableKeepAlives 应为 false）")
	}
	if rt.MaxIdleConns != 4 || rt.MaxIdleConnsPerHost != 4 {
		t.Errorf("连接池上限应为 4：%d / %d", rt.MaxIdleConns, rt.MaxIdleConnsPerHost)
	}
	if rt.IdleConnTimeout <= 0 || rt.IdleConnTimeout >= 60*time.Second {
		t.Errorf("空闲连接的存活时间应明显短于控制面的 120 秒：%s", rt.IdleConnTimeout)
	}
	if rt.TLSHandshakeTimeout <= 0 {
		t.Errorf("握手应有超时：%s", rt.TLSHandshakeTimeout)
	}
	if rt.Proxy != nil {
		t.Error("不应读环境里的代理设置")
	}
}

// 同一个客户端连发几个请求只建立一条连接（在测试服务器一侧数新连接）。
func TestClientReusesOneConnection(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"ok":true,"data":{}}`)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if _, err := c.Renew(ctx, "worker-token-placeholder"); err != nil {
			t.Fatalf("第 %d 个请求：%v", i, err)
		}
	}
	if got := conns.Load(); got != 1 {
		t.Errorf("5 个连续请求建立了 %d 条连接（应为 1 条）", got)
	}
}

// rawServer 是一个自己写的最小 HTTP/1.1 服务，用来精确控制「什么时候关连接」：
// 每条连接上依次读请求，交给 handle 决定怎么处理。
type rawServer struct {
	ln       net.Listener
	requests atomic.Int32
	conns    atomic.Int32
	handle   func(n int32, r *http.Request) int

	mu     sync.Mutex
	bodies map[int32][]byte // 第 n 个请求的正文（最多记 4 MiB）
}

const (
	rawRespond      = iota // 回一个成功的信封，连接留着继续用
	rawRespondClose        // 回一个成功的信封，然后立刻关掉连接
	rawSilentClose         // 请求收下了，但不回应，直接关连接
)

func startRawServer(t *testing.T, handle func(n int32, r *http.Request) int) *rawServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &rawServer{ln: ln, handle: handle, bodies: map[int32][]byte{}}
	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *rawServer) URL() string { return "http://" + s.ln.Addr().String() }

// body 返回第 n 个请求的正文（没有记下时返回 nil）。
func (s *rawServer) body(n int32) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[n]
}

func (s *rawServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.conns.Add(1)
		go func() {
			defer conn.Close()
			br := bufio.NewReader(conn)
			for {
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				body, _ := io.ReadAll(io.LimitReader(req.Body, 4<<20))
				n := s.requests.Add(1)
				s.mu.Lock()
				s.bodies[n] = body
				s.mu.Unlock()
				switch s.handle(n, req) {
				case rawSilentClose:
					return
				case rawRespondClose:
					_, _ = io.WriteString(conn, rawResponse())
					return
				default:
					if _, err := io.WriteString(conn, rawResponse()); err != nil {
						return
					}
				}
			}
		}()
	}
}

func rawResponse() string {
	const body = `{"ok":true,"data":{}}`
	return "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
}

// 对端在第一个应答之后立刻关掉空闲连接（第二个请求还没发出）：第二个请求要么换一条新连接、恰好被处理一次，
// 要么按失败返回；不管哪种，被处理的次数都不是两次。
func TestClientIdleConnClosedRightAfterFirstResponse(t *testing.T) {
	s := startRawServer(t, func(n int32, r *http.Request) int {
		if n == 1 {
			return rawRespondClose
		}
		return rawRespond
	})
	c, err := New(s.URL(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.Renew(ctx, "worker-token-placeholder"); err != nil {
		t.Fatalf("第一个请求应成功：%v", err)
	}
	_, err2 := c.Renew(ctx, "worker-token-placeholder")
	// 客户端这边可能还没发现连接被关了：写出去收不到应答，按失败返回；也可能已经发现，换了新连接
	if err2 != nil && !IsTransport(err2) {
		t.Errorf("第二种情况应当是「请求没有完成」：%v", err2)
	}
	time.Sleep(300 * time.Millisecond)
	// 第二个请求没送到对端时（客户端发现连接被关了、按失败返回）对端只收到 1 个，也算对；要拦的是被处理了两次
	if got := s.requests.Load(); got > 2 {
		t.Errorf("对端一共收到 %d 个请求（第二个请求最多被处理一次：至多 2 个）", got)
	}
}

// 对端把第二个请求收下来了却不回应、直接关连接（「请求已经写出去、没有收到应答」）：
// 客户端按请求失败返回，不自动重发——认领这样的请求不会被送到两次。
func TestClientDoesNotReplayRequestThatWasSent(t *testing.T) {
	calls := map[string]func(c *Client, ctx context.Context) error{
		"renew": func(c *Client, ctx context.Context) error {
			_, err := c.Renew(ctx, "worker-token-placeholder")
			return err
		},
		"claim": func(c *Client, ctx context.Context) error {
			_, err := c.Claim(ctx, "worker-token-placeholder", "workspace", nil, 1, 0)
			return err
		},
		"result": func(c *Client, ctx context.Context) error {
			return c.Result(ctx, "worker-token-placeholder", "task-1", 1, ResultBody{ResultSummary: map[string]any{"ok": true}})
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			s := startRawServer(t, func(n int32, r *http.Request) int {
				if n >= 2 {
					return rawSilentClose
				}
				return rawRespond
			})
			c, err := New(s.URL(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := call(c, ctx); err != nil {
				t.Fatalf("第一个请求应成功：%v", err)
			}
			if err := call(c, ctx); err == nil {
				t.Fatal("第二个请求没有收到应答，应当按失败返回")
			} else if !IsTransport(err) {
				t.Errorf("应当是「请求没有完成」：%v", err)
			}
			time.Sleep(500 * time.Millisecond)
			if got := s.requests.Load(); got != 2 {
				t.Errorf("对端一共收到 %d 个请求（应正好 2 个：第二个没有被重发）", got)
			}
		})
	}
}

// opaque 把一个流包成标准库认不出来的类型：标准库只给 *bytes.Buffer、*bytes.Reader、*strings.Reader 这三种请求体
// 自动配上可重放的 GetBody，从文件里读的流不在其中——产物与作业日志的上传就是这种情况。
type opaque struct{ io.Reader }

// 请求的拼装：内存里的字节（JSON 请求体、raw）标准库自动带上 GetBody，可以重放；流式请求体带 Content-Length，
// 只有调用方给了「从头再读一份」的办法（reopen）才带 GetBody。
func TestBuildRequestReplayableBodies(t *testing.T) {
	c, err := New("http://127.0.0.1:1/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// JSON 请求体
	req, err := buildRequest(c, ctx, http.MethodPost, "/runners/renew", reqOpts{token: "worker-token-placeholder", body: map[string]any{"a": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if req.GetBody == nil || req.Header.Get("Authorization") != "Bearer worker-token-placeholder" ||
		req.Header.Get("Content-Type") != "application/json" {
		t.Errorf("JSON 请求体的请求不对：GetBody=%v 鉴权头=%q 类型=%q", req.GetBody != nil, req.Header.Get("Authorization"), req.Header.Get("Content-Type"))
	}
	first, err := req.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(first)
	if string(b1) != `{"a":1}` {
		t.Errorf("重放用的请求体不对：%s", b1)
	}

	// 流式请求体，没有 reopen：不重放
	req, err = buildRequest(c, ctx, http.MethodPut, "/runners/tasks/t1/logs", reqOpts{stream: opaque{strings.NewReader("abc")}, size: 3})
	if err != nil {
		t.Fatal(err)
	}
	if req.ContentLength != 3 || req.GetBody != nil || req.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("没有 reopen 的流式请求体：Content-Length=%d GetBody=%v 类型=%q", req.ContentLength, req.GetBody != nil, req.Header.Get("Content-Type"))
	}

	// 流式请求体，带 reopen：可以重放，重放时重新取一份
	opens := 0
	reopen := func() (io.Reader, error) { opens++; return strings.NewReader("abc"), nil }
	req, err = buildRequest(c, ctx, http.MethodPut, "/runners/tasks/t1/artifact", reqOpts{
		token: "worker-token-placeholder", fencing: AsFencing(7), stream: opaque{strings.NewReader("abc")}, size: 3, reopen: reopen,
		headers: map[string]string{"X-Ohpcd-Sha256": "ff"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if req.ContentLength != 3 || req.GetBody == nil || req.Header.Get("X-Ohpcd-Fencing-Token") != "7" || req.Header.Get("X-Ohpcd-Sha256") != "ff" {
		t.Fatalf("带 reopen 的流式请求体：Content-Length=%d GetBody=%v fencing=%q sha=%q", req.ContentLength, req.GetBody != nil,
			req.Header.Get("X-Ohpcd-Fencing-Token"), req.Header.Get("X-Ohpcd-Sha256"))
	}
	for i := 0; i < 2; i++ {
		rc, err := req.GetBody()
		if err != nil {
			t.Fatalf("第 %d 次 GetBody：%v", i+1, err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(b) != "abc" {
			t.Errorf("第 %d 次重放用的请求体不对：%s", i+1, b)
		}
	}
	if opens != 2 {
		t.Errorf("每次重放应重新取一份，实际取了 %d 次", opens)
	}

	// reopen 自己出错：按错误返回，不给出半份请求体
	req, err = buildRequest(c, ctx, http.MethodPut, "/runners/tasks/t1/artifact", reqOpts{
		stream: opaque{strings.NewReader("abc")}, size: 3,
		reopen: func() (io.Reader, error) { return nil, errors.New("文件已经不在了") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := req.GetBody(); err == nil || !strings.Contains(err.Error(), "文件已经不在了") {
		t.Errorf("重新取请求体失败时应返回那个错误，实际 %v", err)
	}
}

// 产物上传的请求体是文件流，读过了就不能再读。两种断法之下，对端收到的完整内容都只有一份：
//   - 第一个应答之后连接立刻被关，第二个请求可能正好拿到这条旧连接：要么换一条新连接重发成功
//     （用的是重新打开的那一份），要么按失败返回；
//   - 第二个请求已经写出去、对端不回应就关连接：按失败返回，不重发。
func TestClientStreamUploadNeverDeliveredTwice(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	sum := Sha256Hex(payload)
	upload := func(c *Client, ctx context.Context, reopen func() (io.Reader, error)) error {
		_, err := c.UploadArtifact(ctx, "worker-token-placeholder", "task-1", 1, opaque{bytes.NewReader(payload)}, int64(len(payload)), sum, reopen)
		return err
	}
	reopen := func() (io.Reader, error) { return bytes.NewReader(payload), nil }

	t.Run("旧连接在第一个应答之后被关", func(t *testing.T) {
		s := startRawServer(t, func(n int32, r *http.Request) int {
			if n == 1 {
				return rawRespondClose
			}
			return rawRespond
		})
		c, err := New(s.URL(), Options{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := c.Renew(ctx, "worker-token-placeholder"); err != nil {
			t.Fatalf("第一个请求应成功：%v", err)
		}
		err = upload(c, ctx, reopen)
		if err != nil && !IsTransport(err) {
			t.Errorf("第二种情况应当是「请求没有完成」：%v", err)
		}
		time.Sleep(300 * time.Millisecond)
		if got := s.requests.Load(); got != 2 {
			t.Errorf("对端一共收到 %d 个请求（应正好 2 个：产物最多被完整送出一次）", got)
		}
		if err == nil && !bytes.Equal(s.body(2), payload) {
			t.Errorf("换连接重发的那一份应与原文件一致：收到 %d 字节", len(s.body(2)))
		}
	})

	t.Run("请求已经写出去却没有应答", func(t *testing.T) {
		s := startRawServer(t, func(n int32, r *http.Request) int {
			if n >= 2 {
				return rawSilentClose
			}
			return rawRespond
		})
		c, err := New(s.URL(), Options{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := c.Renew(ctx, "worker-token-placeholder"); err != nil {
			t.Fatalf("第一个请求应成功：%v", err)
		}
		if err := upload(c, ctx, reopen); err == nil {
			t.Fatal("第二个请求没有收到应答，应当按失败返回")
		} else if !IsTransport(err) {
			t.Errorf("应当是「请求没有完成」：%v", err)
		}
		time.Sleep(500 * time.Millisecond)
		if got := s.requests.Load(); got != 2 {
			t.Errorf("对端一共收到 %d 个请求（应正好 2 个：产物没有被重发）", got)
		}
	})
}

// 两个并发请求（任务级请求与心跳同时发出）互不阻塞、各自正确：心跳的应答要等任务级请求处理完才回，
// 所以两条请求必须各走一条连接。
func TestClientConcurrentRequestsDoNotBlock(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/start"):
			close(started)
			_, _ = io.WriteString(w, `{"ok":true,"data":{}}`)
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			<-started
			_, _ = io.WriteString(w, `{"ok":true,"data":{"renewed":false}}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"data":{}}`)
		}
	}))
	defer srv.Close()
	c, err := New(srv.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type res struct {
		name string
		err  error
	}
	tid := "task-1"
	results := make(chan res, 2)
	go func() { results <- res{"start", c.Start(ctx, "worker-token-placeholder", "task-1", 1)} }()
	go func() {
		_, err := c.Heartbeat(ctx, "worker-token-placeholder", HeartbeatBody{TaskID: &tid})
		results <- res{"heartbeat", err}
	}()
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			if r.err != nil {
				t.Errorf("%s 不该失败：%v", r.name, r.err)
			}
		case <-ctx.Done():
			t.Fatalf("两个并发请求互相卡住了：%v", ctx.Err())
		}
	}
}
