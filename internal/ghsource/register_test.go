// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// 测试用的假令牌与假地址：只在这份测试文件里出现。
const (
	testRegToken   = "reg-token-" + "00000000000000000000"
	testTenantTok  = "tenant-token-" + "111111111111111111"
	testClientID   = "client-0001"
	testBrokerBase = "https://broker.actions.githubusercontent.com/abc"
	testAuthURL    = "https://vstoken.actions.githubusercontent.com/?tenantId=t"
)

// fakeGitHub 记下收到的请求，并按「方法 路径」给出应答。
type fakeGitHub struct {
	mu       sync.Mutex
	requests []recordedRequest
	routes   map[string]http.HandlerFunc
}

type recordedRequest struct {
	Method string
	Path   string
	Query  string
	Auth   string
	UA     string
	Header http.Header
	Body   []byte
}

// route 登记一条应答规则：请求的方法与路径对应到哪个处理函数。
func (f *fakeGitHub) route(method, path string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.routes == nil {
		f.routes = map[string]http.HandlerFunc{}
	}
	f.routes[method+" "+path] = h
}

func (f *fakeGitHub) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		Auth: r.Header.Get("Authorization"), UA: r.Header.Get("User-Agent"), Header: r.Header.Clone(), Body: body,
	})
	h, ok := f.routes[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no route"}`))
		return
	}
	h(w, r)
}

// serve 起假服务，并给出一个只能访问本机回环地址的客户端（见 loopbackOnly）。
func (f *fakeGitHub) serve(t *testing.T) (*httptest.Server, *http.Client) {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(s.Close)
	return s, loopbackOnly(s.Client())
}

func (f *fakeGitHub) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.requests))
	for _, r := range f.requests {
		out = append(out, r.Method+" "+r.Path)
	}
	return out
}

func (f *fakeGitHub) at(i int) recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[i]
}

// loopbackOnly 给测试用的 HTTP 客户端加上一道限制：只允许访问本机回环地址。
// 测试里只要有一处没有接到假服务上，请求就会在这里被拦下并报错，不会发到 GitHub 上去。
func loopbackOnly(base *http.Client) *http.Client {
	inner := base.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	c := *base
	c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		host := r.URL.Hostname()
		if host != "127.0.0.1" && host != "::1" {
			return nil, fmt.Errorf("测试不允许访问本机以外的地址（%s）", host)
		}
		return inner.RoundTrip(r)
	})
	return &c
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonHandler(status int, body any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}

// withToken 把登记令牌填进登记输入。
func withToken(opt RegisterOptions, token string) RegisterOptions {
	opt.Token = token
	return opt
}

// publicKeyOf 读回登记请求体里的公钥（.NET 的 RSAKeyValue 写法）。
func publicKeyOf(t *testing.T, xml string) *rsa.PublicKey {
	t.Helper()
	const open, mid, close = "<RSAKeyValue><Modulus>", "</Modulus><Exponent>", "</Exponent></RSAKeyValue>"
	if !strings.HasPrefix(xml, open) || !strings.HasSuffix(xml, close) {
		t.Fatalf("unexpected public key shape: %.40s", xml)
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(xml, open), close), mid)
	pub, err := ParsePublicKeyXML(parts[0], parts[1])
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// fakeToken 造第 n 枚假访问令牌。长度要够——打码器不登记短于 6 个字符的值。
func fakeToken(n int) string {
	return "access-token-" + "000000000000000000" + string(rune('0'+n))
}

// tokenEndpoint 是换访问令牌的假服务：交回发出的次数与最近一次的表单内容。
// status 与 body 都为零值时，应答一枚正常的令牌。
type tokenEndpoint struct {
	mu     sync.Mutex
	calls  int
	form   url.Values
	status int
	body   string
	srv    *httptest.Server
	client *http.Client
}

func newTokenEndpoint(t *testing.T) *tokenEndpoint {
	t.Helper()
	e := &tokenEndpoint{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, err := url.ParseQuery(string(body))
		if err != nil {
			t.Errorf("form does not parse: %v", err)
		}
		e.mu.Lock()
		e.calls++
		n := e.calls
		e.form = form
		status, resp := e.status, e.body
		e.mu.Unlock()
		if status == 0 {
			status, resp = http.StatusOK, `{"access_token":"`+fakeToken(n)+`","expires_in":3600,"token_type":"Bearer"}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(e.srv.Close)
	e.client = loopbackOnly(e.srv.Client())
	return e
}

func (e *tokenEndpoint) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func (e *tokenEndpoint) lastForm() url.Values {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.form
}

func newTestTokenSource(t *testing.T, e *tokenEndpoint, key *Key, pss bool) *tokenSource {
	t.Helper()
	a := &api{client: e.client, red: logx.NewRedactor(), ua: "ua-test"}
	return newTokenSource(a, key, testClientID, e.srv.URL+"/token", pss)
}

func TestParseRepoURL(t *testing.T) {
	ep, err := ParseRepoURL("https://github.com/OpenHarmonyPCDeveloper/ohpcd-action-runner-test")
	if err != nil {
		t.Fatal(err)
	}
	want := Endpoint{Owner: "OpenHarmonyPCDeveloper", Repo: "ohpcd-action-runner-test",
		RepoURL: "https://github.com/OpenHarmonyPCDeveloper/ohpcd-action-runner-test", APIBase: "https://api.github.com"}
	if ep != want {
		t.Fatalf("got %+v", ep)
	}
	for _, ok := range []string{"https://github.com/o/r.git", "https://github.com/o/r/", "https://GitHub.com/o/r"} {
		if _, err := ParseRepoURL(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"http://github.com/o/r", "https://github.com/o", "https://gitcode.com/o/r", "https://github.com/o/r/tree/main"} {
		if _, err := ParseRepoURL(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestKeyPublicKeyRoundTrip(t *testing.T) {
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := publicKeyOf(t, k.PublicKeyXML())
	if pub.E != 65537 || pub.N.Cmp(k.Public().N) != 0 {
		t.Fatal("public key does not round-trip")
	}
	// 会话密钥的解法——服务端用公钥加密（OAEP、SHA-1），runner 用私钥解开。
	secret := []byte("0123456789abcdef" + "0123456789abcdef")
	ct, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := k.decrypt(ct)
	if err != nil {
		t.Fatal(err)
	}
	if string(pt) != string(secret) {
		t.Fatal("decrypt mismatch")
	}
}

func TestBuildLabels(t *testing.T) {
	got := buildLabels("", "", []string{"ohpcd", "device"})
	want := []agentLabel{
		{"self-hosted", "system"}, {DefaultOSLabel, "system"}, {DefaultArchLabel, "system"},
		{"ohpcd", "user"}, {"device", "user"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got := buildLabels("HarmonyOS", "ARM64", nil); len(got) != 3 || got[1] != (agentLabel{"HarmonyOS", "user"}) || got[2] != (agentLabel{"ARM64", "system"}) {
		t.Fatalf("got %+v", got)
	}
}

// 操作系统标签：官方的三个名字算缺省标签（名字不分大小写），别的名字算自定义标签。
func TestOSLabelType(t *testing.T) {
	for name, want := range map[string]string{
		"Linux": "system", "macOS": "system", "WINDOWS": "system", "linux": "system",
		"HarmonyOS": "user", "harmonyos": "user", "": "user",
	} {
		if got := osLabelType(name); got != want {
			t.Errorf("osLabelType(%q) = %q，应为 %q", name, got, want)
		}
	}
	// 鸿蒙工位登记的标签里没有 Linux：runs-on: linux 选不中它。
	for _, l := range buildLabels("HarmonyOS", "ARM64", []string{"ohpcd"}) {
		if strings.EqualFold(l.Name, "linux") {
			t.Fatalf("鸿蒙工位不该带 Linux 标签：%+v", l)
		}
	}
}

// registrationStep1 是登记第一步的应答：给出租户地址、访问租户用的令牌、走哪条流程。
func registrationStep1(tenantURL string, v2 bool) http.HandlerFunc {
	return jsonHandler(200, map[string]any{
		"url": tenantURL, "token": testTenantTok, "token_schema": "OAuthAccessToken", "use_v2_flow": v2})
}

func TestRegisterV2(t *testing.T) {
	f := &fakeGitHub{}
	f.route("POST", "/actions/runner-registration", registrationStep1("https://pipelines.actions.githubusercontent.com/tenant-1", true))
	f.route("GET", "/repos/o/r/actions/runner-groups", jsonHandler(200, map[string]any{
		"total_count": 2, "runner_groups": []map[string]any{{"id": 7, "name": "other", "default": false}, {"id": 1, "name": "Default", "default": true}}}))
	f.route("GET", "/repos/o/r/actions/runners", jsonHandler(200, map[string]any{"total_count": 0, "runners": []any{}}))
	f.route("POST", "/actions/runners/register", jsonHandler(201, map[string]any{
		"id": 42, "name": "ohpcd-test", "authorization": map[string]any{
			"server_url": testBrokerBase + "/", "authorization_url": testAuthURL, "client_id": testClientID}}))
	srv, client := f.serve(t)

	key, _ := NewKey()
	red := logx.NewRedactor()
	opt := withToken(RegisterOptions{
		Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: srv.URL},
		Name:     "ohpcd-test", Labels: []string{"ohpcd"}, UserAgent: "ohpcd-runner test",
		Key: key, Client: client, Redactor: red,
	}, testRegToken)
	reg, err := Register(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	want := &Registration{
		Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: srv.URL},
		RunnerID: 42, Name: "ohpcd-test", Version: CompatVersion, OSLabel: DefaultOSLabel, ArchLabel: DefaultArchLabel,
		Labels: []string{"ohpcd"}, Flow: FlowV2,
		ServerURL: testBrokerBase, AuthURL: testAuthURL, ClientID: testClientID, UsePSS: true,
	}
	if !reflect.DeepEqual(reg, want) {
		t.Fatalf("got %+v", reg)
	}
	wantPaths := []string{
		"POST /actions/runner-registration", "GET /repos/o/r/actions/runner-groups",
		"GET /repos/o/r/actions/runners", "POST /actions/runners/register",
	}
	if got := f.paths(); !reflect.DeepEqual(got, wantPaths) {
		t.Fatalf("paths = %v", got)
	}
	for i := range wantPaths {
		r := f.at(i)
		if r.Auth != "RemoteAuth "+testRegToken {
			t.Errorf("request %d auth = %q", i, r.Auth)
		}
		if r.UA != "ohpcd-runner test" {
			t.Errorf("request %d user agent = %q", i, r.UA)
		}
	}
	if q := f.at(2).Query; q != "name=ohpcd-test" {
		t.Errorf("query = %q", q)
	}
	if ct := f.at(0).Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type = %q", ct)
	}
	var step1 map[string]string
	if err := json.Unmarshal(f.at(0).Body, &step1); err != nil {
		t.Fatal(err)
	}
	if step1["url"] != "https://github.com/o/r" || step1["runner_event"] != "register" {
		t.Errorf("step 1 body = %v", step1)
	}

	// 登记请求体：公钥要能读回、要与私钥配对。
	var body map[string]any
	if err := json.Unmarshal(f.at(3).Body, &body); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"url": "https://github.com/o/r", "group_id": float64(1), "name": "ohpcd-test",
		"version": CompatVersion, "updates_disabled": false, "ephemeral": false} {
		if body[k] != want {
			t.Errorf("body[%s] = %v", k, body[k])
		}
	}
	labels := body["labels"].([]any)
	first, _ := labels[0].(map[string]any)
	last, _ := labels[3].(map[string]any)
	if len(labels) != 4 || first["name"] != "self-hosted" || first["type"] != "system" || last["type"] != "user" || last["name"] != "ohpcd" {
		t.Errorf("labels = %v", body["labels"])
	}
	if pub := publicKeyOf(t, body["public_key"].(string)); pub.N.Cmp(key.Public().N) != 0 {
		t.Error("public key in the body does not match the private key")
	}
	// 登记令牌与租户令牌都要登记进打码表，错误信息里才不会带出来。
	if !red.Registered(testRegToken) || !red.Registered(testTenantTok) {
		t.Error("tokens should be registered for redaction")
	}
	// 登记结果连同私钥落盘再读回：内容一致，私钥还是原来那一把。
	if reg2, key2, err := roundTrip(t, reg, key); err != nil || !reflect.DeepEqual(reg2, reg) || key2.Public().N.Cmp(key.Public().N) != 0 {
		t.Fatalf("stored registration does not round-trip: %v", err)
	}
}

func TestRegisterV2Errors(t *testing.T) {
	key, _ := NewKey()
	base := RegisterOptions{Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r"}, Name: "n1", Key: key}
	const step1 = "/actions/runner-registration"
	t.Run("rejected token", func(t *testing.T) {
		// 调用方没有给遮蔽器：登记令牌也不能出现在错误信息里。
		f := &fakeGitHub{}
		f.route("POST", step1, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials, token was ` + testRegToken + `"}`))
		})
		srv, client := f.serve(t)
		opt := base
		opt.Endpoint.APIBase, opt.Client = srv.URL, client
		_, err := Register(context.Background(), withToken(opt, testRegToken))
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusUnauthorized {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(err.Error(), testRegToken) || !strings.Contains(err.Error(), "Bad credentials") {
			t.Fatalf("token leaked or message lost: %v", err)
		}
	})
	t.Run("same name exists", func(t *testing.T) {
		f := &fakeGitHub{}
		f.route("POST", step1, registrationStep1("https://pipelines.actions.githubusercontent.com/tenant-1", true))
		f.route("GET", "/repos/o/r/actions/runner-groups", jsonHandler(200, map[string]any{"runner_groups": []map[string]any{{"id": 1, "default": true}}}))
		f.route("GET", "/repos/o/r/actions/runners", jsonHandler(200, map[string]any{"total_count": 1, "runners": []map[string]any{{"id": 9, "name": "N1"}}}))
		f.route("POST", "/actions/runners/register", jsonHandler(201, map[string]any{}))
		srv, client := f.serve(t)
		opt := base
		opt.Endpoint.APIBase, opt.Client = srv.URL, client
		_, err := Register(context.Background(), withToken(opt, testRegToken))
		if !errors.Is(err, ErrExists) {
			t.Fatalf("err = %v", err)
		}
		if n := len(f.paths()); n != 3 {
			t.Fatalf("register must not be called, requests = %d", n)
		}
	})
	t.Run("incomplete answer", func(t *testing.T) {
		f := &fakeGitHub{}
		f.route("POST", step1, registrationStep1("https://pipelines.actions.githubusercontent.com/tenant-1", true))
		f.route("GET", "/repos/o/r/actions/runner-groups", jsonHandler(200, map[string]any{"runner_groups": []map[string]any{{"id": 1, "default": true}}}))
		f.route("GET", "/repos/o/r/actions/runners", jsonHandler(200, map[string]any{}))
		f.route("POST", "/actions/runners/register", jsonHandler(201, map[string]any{"id": 1, "authorization": map[string]any{"server_url": "https://b"}}))
		srv, client := f.serve(t)
		opt := base
		opt.Endpoint.APIBase, opt.Client = srv.URL, client
		if _, err := Register(context.Background(), withToken(opt, testRegToken)); err == nil || !strings.Contains(err.Error(), "缺少") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("validation", func(t *testing.T) {
		for _, mutate := range []func(*RegisterOptions){
			func(o *RegisterOptions) { o.Name = "bad name" },
			func(o *RegisterOptions) { o.Labels = []string{"a b"} },
			func(o *RegisterOptions) { o.OSLabel = "x y" },
			func(o *RegisterOptions) { o.Endpoint = Endpoint{} },
		} {
			opt := base
			mutate(&opt)
			if _, err := Register(context.Background(), withToken(opt, testRegToken)); err == nil {
				t.Errorf("expected a validation error")
			}
		}
		for _, missing := range []func(*RegisterOptions){
			func(o *RegisterOptions) { o.Key = nil },
		} {
			opt := base
			missing(&opt)
			if _, err := Register(context.Background(), withToken(opt, testRegToken)); err == nil {
				t.Errorf("expected a validation error")
			}
		}
		// 没有登记令牌。
		if _, err := Register(context.Background(), base); err == nil {
			t.Errorf("expected a validation error")
		}
	})
}

func TestRegisterLegacy(t *testing.T) {
	// 第一步交回的租户地址要指向假服务，后面的请求才不会发到 GitHub 上去。
	f := &fakeGitHub{}
	srv, client := f.serve(t)
	f.route("POST", "/actions/runner-registration", registrationStep1(srv.URL+"/tenant-1", false))
	f.route("GET", "/tenant-1/_apis/distributedtask/pools", jsonHandler(200, map[string]any{
		"count": 2, "value": []map[string]any{{"id": 1, "isHosted": true}, {"id": 4, "isHosted": false, "isInternal": true}}}))
	f.route("POST", "/tenant-1/_apis/distributedtask/pools/4/agents", jsonHandler(200, map[string]any{
		"id": 77, "authorization": map[string]any{"clientId": testClientID, "authorizationUrl": testAuthURL},
		"properties": map[string]any{"RequireFipsCryptography": map[string]any{"$type": "System.String", "$value": "true"}}}))

	key, _ := NewKey()
	opt := withToken(RegisterOptions{
		Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: srv.URL},
		Name:     "legacy-1", Key: key, Client: client, UserAgent: "ohpcd-runner test",
	}, testRegToken)
	reg, err := Register(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	tenant := srv.URL + "/tenant-1"
	if reg.Flow != FlowLegacy || reg.PoolID != 4 || reg.RunnerID != 77 || reg.ClientID != testClientID || reg.UsePSS ||
		reg.TenantURL != tenant || reg.AuthURL != testAuthURL {
		t.Fatalf("got %+v", reg)
	}
	if auth := f.at(1).Auth; auth != "Bearer "+testTenantTok {
		t.Errorf("pools auth = %q", auth)
	}
	if q := f.at(2).Query; q != "api-version=6.0-preview.2" {
		t.Errorf("query = %q", q)
	}
	var body map[string]any
	if err := json.Unmarshal(f.at(2).Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["Name"] != "legacy-1" || body["Version"] != CompatVersion || body["MaxParallelism"] != float64(1) ||
		body["Enabled"] != true || body["ProvisioningState"] != "Provisioned" || body["OSDescription"] != "ohpcd-runner test" {
		t.Fatalf("body = %v", body)
	}
	pk := body["Authorization"].(map[string]any)["PublicKey"].(map[string]any)
	pub, err := ParsePublicKeyXML(pk["Modulus"].(string), pk["Exponent"].(string))
	if err != nil || pub.N.Cmp(key.Public().N) != 0 {
		t.Fatalf("public key does not match (%v)", err)
	}
	if n := len(body["Labels"].([]any)); n != 3 {
		t.Errorf("labels = %d", n)
	}
}

func TestRegisterLegacyRejectsBadTenantURL(t *testing.T) {
	// 旧流程的租户地址来自第一步的应答。写法不对时登记失败，只向 GitHub 的接口发过第一步那一个请求。
	for _, bad := range []string{"", "tenant.example.invalid", "http://tenant.example.invalid", "https://someone@tenant.example.invalid"} {
		f := &fakeGitHub{}
		srv, client := f.serve(t)
		f.route("POST", "/actions/runner-registration", registrationStep1(bad, false))
		key, _ := NewKey()
		opt := withToken(RegisterOptions{
			Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: srv.URL},
			Name:     "legacy-3", Key: key, Client: client,
		}, testRegToken)
		_, err := Register(context.Background(), opt)
		if err == nil || !strings.Contains(err.Error(), "租户地址不能用") {
			t.Errorf("租户地址 %q：err = %v", bad, err)
		}
		if bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("出错文字里带出了地址 %q：%v", bad, err)
		}
		if paths := f.paths(); len(paths) != 1 {
			t.Errorf("租户地址 %q：发出的请求 %v", bad, paths)
		}
	}
}

func TestRegisterLegacyFollowsServerHints(t *testing.T) {
	f := &fakeGitHub{}
	srv, client := f.serve(t)
	f.route("POST", "/actions/runner-registration", registrationStep1(srv.URL+"/tenant-1/", false))
	f.route("GET", "/tenant-1/_apis/distributedtask/pools", jsonHandler(200, map[string]any{
		"value": []map[string]any{{"id": 2, "isHosted": false}}}))
	f.route("POST", "/tenant-1/_apis/distributedtask/pools/2/agents", jsonHandler(200, map[string]any{
		"id": 5, "authorization": map[string]any{"clientId": testClientID, "authorizationUrl": testAuthURL},
		"properties": map[string]any{
			"RequireFipsCryptography": map[string]any{"$type": "System.Boolean", "$value": true},
			"ServerUrlV2":             map[string]any{"$type": "System.String", "$value": testBrokerBase},
		}}))

	key, _ := NewKey()
	opt := withToken(RegisterOptions{
		Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: srv.URL},
		Name:     "legacy-2", Key: key, Client: client,
	}, testRegToken)
	reg, err := Register(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Flow != FlowV2 || reg.ServerURL != testBrokerBase || !reg.UsePSS || reg.PoolID != 2 || reg.TenantURL != srv.URL+"/tenant-1" {
		t.Fatalf("got %+v", reg)
	}
}

// decodeAssertion 用这把私钥换一次令牌，核对发出的自签 JWT：头部、签名、负载里的各项声明，连同表单项。
func decodeAssertion(t *testing.T, key *Key, wantAlg string, now time.Time) {
	t.Helper()
	e := newTokenEndpoint(t)
	ts := newTestTokenSource(t, e, key, wantAlg == "PS256")
	ts.now = func() time.Time { return now }
	audience := e.srv.URL + "/token"
	if _, err := ts.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	form := e.lastForm()
	if len(form["client_assertion"]) != 1 {
		t.Fatalf("client_assertion = %v", form["client_assertion"])
	}
	parts := strings.Split(form.Get("client_assertion"), ".")
	if len(parts) != 3 {
		t.Fatalf("assertion is not a JWT")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var header map[string]string
	if err := json.Unmarshal(hb, &header); err != nil || header["alg"] != wantAlg || header["typ"] != "JWT" {
		t.Fatalf("header = %v (%v), want alg %s", header, err, wantAlg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	pub := key.Public()
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if wantAlg == "PS256" {
		err = rsa.VerifyPSS(pub, crypto.SHA256, digest[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	} else {
		err = rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig)
	}
	if err != nil {
		t.Fatalf("signature does not verify with the public key GitHub holds: %v", err)
	}
	pb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err := json.Unmarshal(pb, &claims); err != nil {
		t.Fatal(err)
	}
	for c, want := range map[string]any{"iss": testClientID, "sub": testClientID, "aud": audience,
		"iat": float64(now.Unix()), "nbf": float64(now.Unix()), "exp": float64(now.Add(assertionLifetime).Unix())} {
		if claims[c] != want {
			t.Errorf("claim %s = %v, want %v", c, claims[c], want)
		}
	}
	if id, _ := claims["jti"].(string); len(id) != 32 {
		t.Errorf("jti = %v", claims["jti"])
	}
	if form.Get("grant_type") != "client_credentials" || form.Get("client_id") != testClientID ||
		form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" || form.Has("client_secret") {
		t.Errorf("form = %v", form)
	}
	if e.count() != 1 || !ts.api.red.Registered(fakeToken(1)) {
		t.Errorf("calls = %d", e.count())
	}
}

func TestClientAssertion(t *testing.T) {
	key, _ := NewKey()
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	for _, alg := range []string{"PS256", "RS256"} {
		decodeAssertion(t, key, alg, now)
	}
	// 两次签发的 jti 不相同。
	a1, _ := clientAssertion(key, false, testClientID, testAuthURL, now)
	a2, _ := clientAssertion(key, false, testClientID, testAuthURL, now)
	if a1 == a2 {
		t.Error("two assertions should differ")
	}
}

func TestTokenSourceCachesAndRenews(t *testing.T) {
	e := newTokenEndpoint(t)
	key, _ := NewKey()
	ts := newTestTokenSource(t, e, key, true)
	clock := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	ts.now = func() time.Time { return clock }

	tok1, err := ts.Token(context.Background())
	if err != nil || tok1 != fakeToken(1) {
		t.Fatalf("first token: %q %v", tok1, err)
	}
	if _, err := ts.Token(context.Background()); err != nil || e.count() != 1 {
		t.Fatalf("second call should reuse the cached token, calls=%d err=%v", e.count(), err)
	}
	clock = clock.Add(time.Hour - 10*time.Second) // 离过期不到 30 秒：换新的
	tok2, err := ts.Token(context.Background())
	if err != nil || tok2 != fakeToken(2) || e.count() != 2 {
		t.Fatalf("calls=%d tok=%q err=%v", e.count(), tok2, err)
	}
	if ts.api.red.Registered(tok1) || !ts.api.red.Registered(tok2) {
		t.Error("redactor should follow the current token")
	}
	// 换令牌失败时，手里这枚只要还没过期就继续用。
	e.status, e.body = http.StatusServiceUnavailable, "upstream"
	ts.token, ts.exp = tok2, clock.Add(5*time.Minute)
	if got, err := ts.Token(context.Background()); err != nil || got != fakeToken(2) || e.count() != 2 {
		t.Fatalf("a fresh token should still be used: got=%q calls=%d err=%v", got, e.count(), err)
	}
	e.status, e.body = 0, ""
	// 并发取令牌只换一次。
	ts.token = ""
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ts.Token(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if e.count() != 3 {
		t.Fatalf("calls = %d, want 3", e.count())
	}
}

func TestTokenSourceErrors(t *testing.T) {
	key, _ := NewKey()
	cases := []struct {
		name   string
		status int
		body   string
		check  func(error) bool
	}{
		{"revoked", http.StatusBadRequest, `{"error":"invalid_client","error_description":"The runner registration was removed."}`,
			func(err error) bool {
				var oe *OAuthError
				return errors.As(err, &oe) && oe.Code == "invalid_client" && IsStatus(err, 400) && errors.Is(err, ErrRevoked)
			}},
		{"other oauth error", http.StatusBadRequest, `{"error":"invalid_request"}`, func(err error) bool { var oe *OAuthError; return errors.As(err, &oe) }},
		{"server error", http.StatusServiceUnavailable, `upstream`, func(err error) bool { return IsStatus(err, 503) }},
		{"empty token", http.StatusOK, `{"expires_in":60}`, func(err error) bool { return err != nil }},
		{"garbage", http.StatusOK, `not json`, func(err error) bool { return err != nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newTokenEndpoint(t)
			e.status, e.body = c.status, c.body
			_, err := newTestTokenSource(t, e, key, false).Token(context.Background())
			if err == nil || !c.check(err) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// 调用方没有给客户端时 Register 自建一个，它与 github register 子命令用的相同：不跟随跳转。
// http.DefaultClient 会跟着跳转：第一步的应答要是被引到别处，带着登记令牌的请求也会跟过去。
func TestRegisterDefaultClientDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Add(1)
			_, _ = w.Write([]byte(`{"token":"x"}`))
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	key, _ := NewKey()
	_, err := Register(context.Background(), withToken(RegisterOptions{
		Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: srv.URL},
		Name:     "n1", Key: key,
	}, testRegToken))
	if err == nil {
		t.Fatal("expected an error: the first step answered with a redirect")
	}
	if followed.Load() != 0 {
		t.Errorf("the redirect was followed %d time(s)", followed.Load())
	}
	if strings.Contains(err.Error(), testRegToken) {
		t.Error("the registration token leaked into the error")
	}
}
