// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghjob

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghsource"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// 假服务器上各个接口的路径：换访问令牌、上报作业结果（运行服务）、步骤状态与日志（结果服务）。
const (
	pathToken    = "/token"
	pathComplete = "/run/completejob"
	pathSteps    = "/results/twirp/github.actions.results.api.v1.WorkflowStepUpdateService/WorkflowStepsUpdate"
	pathLogURL   = "/results/twirp/results.services.receiver.Receiver/GetStepLogsSignedBlobURL"
	pathLogDone  = "/results/twirp/results.services.receiver.Receiver/CreateStepLogsMetadata"
	pathJobURL   = "/results/twirp/results.services.receiver.Receiver/GetJobLogsSignedBlobURL"
	pathJobDone  = "/results/twirp/results.services.receiver.Receiver/CreateJobLogsMetadata"
	pathBlob     = "/blob/log"

	// 结果服务里一步的状态与结论（线上发数字）。
	statusDone   = 6
	conclOK      = 2
	conclFailure = 3

	testJobName = "ohpcd-test"
)

// 作业消息里的作业令牌与一个密钥变量：都是编出来的占位值，用来核对打码。
const (
	testJobAuth   = "job-token-" + "22222222222222222222"
	testJobSecret = "deploy-key-" + "33333333333333333333"
)

// recorded 是假服务器收到的的一个请求。
type recorded struct {
	Method string
	Path   string
	Body   []byte
}

// fakeServer 记下收到的请求，并按「方法 路径」给出应答（做法同 ghsource 包内的测试）：换访问令牌的服务、
// 运行服务、结果服务都由它扮演。
type fakeServer struct {
	mu       sync.Mutex
	requests []recorded
	routes   map[string]http.HandlerFunc
}

func (f *fakeServer) route(method, path string, h http.HandlerFunc) {
	if f.routes == nil {
		f.routes = map[string]http.HandlerFunc{}
	}
	f.routes[method+" "+path] = h
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recorded{Method: r.Method, Path: r.URL.Path, Body: body})
	h := f.routes[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if h == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no route"}`))
		return
	}
	h(w, r)
}

// under 给出到目前为止打到某个接口上的全部请求。
func (f *fakeServer) under(method, path string) []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recorded
	for _, r := range f.requests {
		if r.Method == method && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeServer) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r.Path, prefix) {
			n++
		}
	}
	return n
}

func jsonReply(status int, body any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}

// loopbackOnly 给测试用的 HTTP 客户端加上一道限制：只允许访问本机回环地址——
// 测试里只要有一处没有接到假服务器上，请求就会在这里被拦下，不会发到 GitHub 上去。
func loopbackOnly(base *http.Client) *http.Client {
	inner := base.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	c := *base
	c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if host := r.URL.Hostname(); host != "127.0.0.1" && host != "::1" {
			return nil, fmt.Errorf("测试不允许访问本机以外的地址（%s）", host)
		}
		return inner.RoundTrip(r)
	})
	return &c
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// nestedSource 是「给出的源码压缩包外面带一层包装目录」的取源码通道（同 GitHub 给的压缩包）。
type nestedSource struct{ executor.SourceFetcher }

func (*nestedSource) NestedArchive() bool { return true }

var (
	keyOnce sync.Once
	key     *ghsource.Key
	keyErr  error
)

// testKey 给出测试用的私钥（整个包的测试共用一把：生成一把要花一点时间）。
func testKey() (*ghsource.Key, error) {
	keyOnce.Do(func() { key, keyErr = ghsource.NewKey() })
	return key, keyErr
}

// probeBackend 在真的隔离后端外面记下运行一步这件事：started 在第一次运行一步时关上（测试挑时机），
// running 是此刻正在运行的步数、busiest 是同时运行过的最多步数。crash 为真时运行一步就出错（模拟执行器崩溃），
// noDir 为真时任务目录建不出来。
type probeBackend struct {
	isolation.Backend
	started chan struct{}
	once    sync.Once
	crash   bool
	noDir   bool

	running atomic.Int32
	busiest atomic.Int32
}

func (p *probeBackend) Prepare(taskID string) (*isolation.TaskDir, error) {
	if p.noDir {
		return nil, errors.New("no space left on device")
	}
	return p.Backend.Prepare(taskID)
}

func (p *probeBackend) Run(ctx context.Context, dir *isolation.TaskDir, spec isolation.RunSpec) (*isolation.RunResult, error) {
	p.once.Do(func() { close(p.started) })
	if p.crash {
		panic("the backend crashed on purpose")
	}
	n := p.running.Add(1)
	for {
		old := p.busiest.Load()
		if n <= old || p.busiest.CompareAndSwap(old, n) {
			break
		}
	}
	defer p.running.Add(-1)
	return p.Backend.Run(ctx, dir, spec)
}

type fixture struct {
	t      *testing.T
	fake   *fakeServer
	base   string // 假服务器的地址
	rs     *ghsource.RunService
	probe  *probeBackend
	logs   *bytes.Buffer // 运行记录（runner.log）
	runner *Runner
}

// newFixture 起假服务器，选一个真的隔离后端（任务目录在测试的临时目录里），造执行 GitHub 作业的一方。
func newFixture(t *testing.T) *fixture {
	t.Helper()
	skipWithoutBash(t)
	f := &fakeServer{}
	f.route(http.MethodPost, pathToken, jsonReply(200, map[string]any{
		"access_token": "access-" + "token-0001", "expires_in": 3600, "token_type": "Bearer"}))
	f.route(http.MethodPost, pathSteps, jsonReply(200, map[string]any{"ok": true}))
	f.route(http.MethodPost, pathLogURL, func(w http.ResponseWriter, r *http.Request) {
		jsonReply(200, map[string]any{"logs_url": "http://" + r.Host + pathBlob + "?sig=s1",
			"blob_storage_type": "BLOB_STORAGE_TYPE_UNSPECIFIED"})(w, r)
	})
	f.route(http.MethodPost, pathLogDone, jsonReply(200, map[string]any{"ok": true}))
	// 整个作业的日志：上传地址与各步的分开，内容各算各的。
	f.route(http.MethodPost, pathJobURL, func(w http.ResponseWriter, r *http.Request) {
		jsonReply(200, map[string]any{"logs_url": "http://" + r.Host + pathBlob + "?sig=j1",
			"blob_storage_type": "BLOB_STORAGE_TYPE_UNSPECIFIED"})(w, r)
	})
	f.route(http.MethodPost, pathJobDone, jsonReply(200, map[string]any{"ok": true}))
	f.route(http.MethodPut, pathBlob, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	f.route(http.MethodPost, pathComplete, jsonReply(200, map[string]any{"ok": true}))
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	key, err := testKey()
	if err != nil {
		t.Fatal(err)
	}
	b, err := ghsource.NewBroker(&ghsource.Registration{
		RunnerID: 42, Name: testJobName, Version: ghsource.CompatVersion,
		OSLabel: ghsource.DefaultOSLabel, ArchLabel: ghsource.DefaultArchLabel,
		Flow: ghsource.FlowV2, ServerURL: srv.URL + "/broker/", AuthURL: srv.URL + pathToken, ClientID: "client-0001",
	}, key, ghsource.BrokerOptions{Client: loopbackOnly(srv.Client()), UserAgent: "ohpcd-runner test", SessionName: "box (PID: 7)"})
	if err != nil {
		t.Fatal(err)
	}
	rs, err := ghsource.NewRunService(b, srv.URL+"/run/")
	if err != nil {
		t.Fatal(err)
	}

	// 任务子进程的 PATH：类 Unix 用 Runner 的缺省值；Windows 上把 bash、sh 所在的目录放进去。
	var dirs []string
	if runtime.GOOS == "windows" {
		for _, name := range []string{"bash", "sh"} {
			if exe, err := exec.LookPath(name); err == nil {
				dirs = append(dirs, filepath.Dir(exe))
			}
		}
	}
	backend, err := isolation.New(filepath.Join(t.TempDir(), "work"),
		strings.Join(dirs, string(os.PathListSeparator)), "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	probe := &probeBackend{Backend: backend, started: make(chan struct{})}
	logs := &bytes.Buffer{}
	runner, err := New(Options{Backend: probe, Log: logx.New(logs, logx.Debug, nil), RunnerName: testJobName})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, fake: f, base: srv.URL, rs: rs, probe: probe, logs: logs, runner: runner}
}

// skipWithoutBash：PATH 上要有可用的 bash（脚本步骤靠它运行）。
func skipWithoutBash(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("PATH 上没有 bash")
	}
	out, err := exec.Command("bash", "-c", "uname -s").Output()
	if err != nil || (runtime.GOOS == "windows" && !strings.Contains(string(out), "MSYS") && !strings.Contains(string(out), "MINGW")) {
		t.Skip("PATH 上的 bash 不能用（Windows 上 WSL 入口不算）")
	}
}

type messageOptions struct {
	sha       string            // github.sha；空 = abc123
	container bool              // 作业要求在容器里运行（这一版的执行器做不了）
	results   bool              // 作业消息里带结果服务的地址
	outputs   map[string]string // 作业的输出（jobOutputs：作业结束后还能读到的输出变量）
}

// message 按线上写法拼一份作业消息：端点、变量、github 上下文都齐，步骤由调用方给。
func (fx *fixture) message(t *testing.T, opt messageOptions, steps ...string) *ghsource.JobMessage {
	t.Helper()
	sha := opt.sha
	if sha == "" {
		sha = "abc123"
	}
	variables := map[string]any{
		"system.github.token": map[string]any{"value": testJobAuth, "isSecret": true},
		"DEPLOY_KEY":          map[string]any{"value": testJobSecret, "isSecret": true},
	}
	if opt.results {
		variables[ghsource.ResultsVariable] = map[string]any{"value": fx.base + "/results/"}
	}
	var container any
	if opt.container {
		container = map[string]any{"image": "alpine:3"}
	}
	jobOutputs := any(map[string]string{})
	if len(opt.outputs) > 0 {
		jobOutputs = opt.outputs
	}
	raw, err := json.Marshal(map[string]any{
		"messageType":    "RunnerJobRequest",
		"plan":           map[string]any{"scopeIdentifier": "proj-1", "planId": "plan-1", "planType": "Plan", "version": 8},
		"timeline":       map[string]any{"id": "tl-1", "changeId": 1},
		"jobId":          "job-1",
		"jobDisplayName": "build",
		"jobName":        "build",
		"requestId":      7,
		"jobContainer":   container,
		"jobOutputs":     jobOutputs,
		"resources": map[string]any{"endpoints": []any{
			map[string]any{"name": "github", "url": "https://github.com", "data": map[string]string{"workflow": "CI"}},
			map[string]any{"name": ghsource.EndpointNameSystem, "url": fx.base + "/run/", "isShared": true, "isReady": true,
				"authorization": map[string]any{"scheme": "OAuth", "parameters": map[string]string{"AccessToken": "endpoint-auth-two"}}},
		}},
		"contextData": map[string]any{"github": map[string]any{"t": 2, "d": []any{
			map[string]any{"k": "repository", "v": "octo/hello"},
			map[string]any{"k": "ref", "v": "refs/heads/main"},
			map[string]any{"k": "sha", "v": sha},
		}}},
		"variables": variables,
		"steps":     json.RawMessage("[" + strings.Join(steps, ",") + "]"),
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ghsource.DecodeJobMessage(raw)
	if err != nil {
		t.Fatalf("DecodeJobMessage：%v", err)
	}
	return msg
}

// scriptStep 拼一步脚本步骤（没有 id）：condition 是这一步的条件（空 = 没有条件），script 是脚本正文。
func scriptStep(name, condition, script string) string {
	return scriptStepID("", name, condition, script)
}

// scriptStepID 同 scriptStep；id 是这一步在 steps 上下文里的名字（空 = 没有 id，别的步骤引用不到它的输出）。
func scriptStepID(id, name, condition, script string) string {
	cond := ""
	if condition != "" {
		cond = `,"condition":` + mustJSON(condition)
	}
	context := id
	if context == "" {
		context = contextName(name)
	}
	return `{"displayName":` + mustJSON(name) + `,"type":"action","reference":{"type":"script"},"contextName":` +
		mustJSON(context) + `,"inputs":{"script":` + mustJSON(script) + `,"shell":"sh"}` + cond + `}`
}

// checkoutStep 是内置的 actions/checkout：取源码经 Runner 给的通道（Context.Source）。
const checkoutStep = `{"displayName":"Run actions/checkout@v4","type":4,` +
	`"reference":{"type":1,"name":"actions/checkout","ref":"v4","repositoryType":"github"},` +
	`"contextName":"checkout-step","condition":"success()"}`

// contextName 给一步起 steps 上下文里的名字：字母与数字保留，其余换成下划线。
func contextName(name string) string {
	var b strings.Builder
	b.WriteString("__")
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// run 跑一个作业并上报结果。上报结果要用作业自己的凭据，先按作业消息记下。
func (fx *fixture) run(ctx context.Context, msg *ghsource.JobMessage) *ghsource.JobRun {
	fx.t.Helper()
	if err := fx.rs.UseJobCredentials(msg); err != nil {
		fx.t.Fatal(err)
	}
	run := &ghsource.JobRun{Service: fx.rs, Message: msg}
	fx.runner.RunJob(ctx, run)
	return run
}

type stepRecord struct {
	Number     int    `json:"number"`
	Name       string `json:"name"`
	Status     int    `json:"status"`
	Conclusion int    `json:"conclusion"`
}

type stepsUpdate struct {
	ChangeOrder int          `json:"change_order"`
	Steps       []stepRecord `json:"steps"`
}

type completeRequest struct {
	PlanID      string                       `json:"planId"`
	JobID       string                       `json:"jobId"`
	Conclusion  ghsource.JobConclusion       `json:"conclusion"`
	Outputs     map[string]ghsource.Variable `json:"outputs"`
	StepResults []ghsource.StepResult        `json:"stepResults"`
	Annotations []ghsource.Annotation        `json:"annotations"`
}

// complete 解出上报作业结果的那一个请求（一个作业只报一次）。
func (fx *fixture) complete(t *testing.T) completeRequest {
	t.Helper()
	reqs := fx.fake.under(http.MethodPost, pathComplete)
	if len(reqs) != 1 {
		t.Fatalf("上报作业结果的请求数 = %d，应该是 1", len(reqs))
	}
	var out completeRequest
	if err := json.Unmarshal(reqs[0].Body, &out); err != nil {
		t.Fatalf("上报作业结果的请求读不出来：%v", err)
	}
	if out.PlanID != "plan-1" || out.JobID != "job-1" {
		t.Errorf("上报的作业不对：plan %q，job %q", out.PlanID, out.JobID)
	}
	return out
}

// lastSteps 解出最后一次上报步骤状态的请求（到那时为止的全部步骤）。
func (fx *fixture) lastSteps(t *testing.T) stepsUpdate {
	t.Helper()
	reqs := fx.fake.under(http.MethodPost, pathSteps)
	if len(reqs) == 0 {
		t.Fatal("没有上报过步骤状态")
	}
	var out stepsUpdate
	if err := json.Unmarshal(reqs[len(reqs)-1].Body, &out); err != nil {
		t.Fatalf("上报步骤状态的请求读不出来：%v", err)
	}
	return out
}

// uploadedLogs 给出传到日志块存储上的全部内容（各次上传按先后接起来）。
func (fx *fixture) uploadedLogs() string {
	var b strings.Builder
	for _, r := range fx.fake.under(http.MethodPut, pathBlob) {
		b.Write(r.Body)
	}
	return b.String()
}

func annotationLevels(list []ghsource.Annotation) map[string]int {
	out := map[string]int{}
	for _, a := range list {
		out[a.Level+" "+a.Message]++
	}
	return out
}

// waitFor 等到条件成立；超过时限按失败处理。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等不到：%s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func closed(ch <-chan struct{}) func() bool {
	return func() bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
}

func TestNewRequiresBackendAndLog(t *testing.T) {
	if _, err := New(Options{}); !errors.Is(err, ghsource.ErrInvalidInput) {
		t.Errorf("没有隔离后端和运行记录：New = %v，应该带着 ErrInvalidInput", err)
	}
	backend, err := isolation.New(filepath.Join(t.TempDir(), "work"), "", "auto", isolation.Workspace)
	if err != nil {
		t.Skipf("这台机器上用不了工作目录后端：%v", err)
	}
	if _, err := New(Options{Backend: backend}); !errors.Is(err, ghsource.ErrInvalidInput) {
		t.Errorf("没有运行记录：New = %v，应该带着 ErrInvalidInput", err)
	}
	if _, err := New(Options{Log: logx.New(io.Discard, logx.Info, nil)}); !errors.Is(err, ghsource.ErrInvalidInput) {
		t.Errorf("没有隔离后端：New = %v，应该带着 ErrInvalidInput", err)
	}
}

// 根证书包：New 按它建好取源码包与动作包用的连接设置；包不合法时报 ErrInvalidInput（不悄悄改用系统的根证书）。
func TestNewBuildsArchiveTransport(t *testing.T) {
	backend, err := isolation.New(filepath.Join(t.TempDir(), "work"), "", "auto", isolation.Workspace)
	if err != nil {
		t.Skipf("这台机器上用不了工作目录后端：%v", err)
	}
	log := logx.New(io.Discard, logx.Info, nil)
	if _, err := New(Options{Backend: backend, Log: log, CABundle: []byte("this is not a certificate")}); !errors.Is(err, ghsource.ErrInvalidInput) {
		t.Fatalf("New = %v，应该带着 ErrInvalidInput", err)
	}
	if _, err := New(Options{Backend: backend, Log: log}); err != nil {
		t.Fatalf("没有给根证书包时 New = %v", err)
	}
}

// 作业取源码包走的是 Runner 建好的那份连接设置（--ca-bundle 就是这样作用到取包上的）。
func TestCheckoutUsesRunnerTransport(t *testing.T) {
	fx := newFixture(t)
	fx.runner.tr = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		// 回一个不用重试的失败，说明里带一句认得出来的话。
		return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(`{"message":"archive transport under test"}`))}, nil
	})
	msg := fx.message(t, messageOptions{results: true, sha: strings.Repeat("ab", 20)}, checkoutStep)

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	got := fx.complete(t)
	if got.Conclusion != ghsource.ConclusionFailed {
		t.Fatalf("conclusion = %q，应该是 failed；运行记录：\n%s", got.Conclusion, fx.logs.String())
	}
	// 取不到源码包的说明作为注释报给 GitHub：其中带着假服务器给的那句话，说明请求走的是交给 Runner 的连接设置。
	notes, _ := json.Marshal(got.Annotations)
	if !strings.Contains(string(notes), "archive transport under test") {
		t.Fatalf("取源码包的请求没有走 Runner 的连接设置；说明：%s", notes)
	}
}

func TestRunJobIgnoresEmptyRun(t *testing.T) {
	fx := newFixture(t)
	fx.runner.RunJob(context.Background(), nil)
	run := &ghsource.JobRun{}
	fx.runner.RunJob(context.Background(), run)
	if run.Completed() || fx.fake.count(pathComplete) != 0 {
		t.Error("没有作业时不该上报结果")
	}
}

func TestJobSucceeds(t *testing.T) {
	fx := newFixture(t)
	// 作业的输出（jobOutputs）在作业结束时按各步的输出求值：v 取自 set_outputs 这一步写到 $GITHUB_OUTPUT 的值。
	msg := fx.message(t, messageOptions{results: true, outputs: map[string]string{"v": "${{ steps.set_outputs.outputs.v }}"}},
		scriptStep("Say hello", "", "echo hello-from-job\necho runner=$RUNNER_NAME"),
		scriptStepID("set_outputs", "Set outputs", "",
			"echo \"v=1.2\" >> \"$GITHUB_OUTPUT\"\necho \"::warning title=Slow step::careful\""))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	done := fx.complete(t)
	if done.Conclusion != ghsource.ConclusionSucceeded {
		t.Errorf("conclusion = %q，应该是 succeeded", done.Conclusion)
	}
	if v := done.Outputs["v"]; v.Value != "1.2" || v.IsSecret {
		t.Errorf("outputs.v = %+v，应该是 1.2（不是密钥）", v)
	}
	if got := annotationLevels(done.Annotations); got["warning careful"] != 1 {
		t.Errorf("annotations = %+v，应该有一条告警 careful", done.Annotations)
	}

	// GitHub 页面上的步骤：Set up job、两步、Complete job，都是已完成、成功。
	steps := fx.lastSteps(t).Steps
	var names []string
	for _, s := range steps {
		names = append(names, s.Name)
		if s.Status != statusDone || s.Conclusion != conclOK {
			t.Errorf("步骤 %+v 应该是已完成、成功", s)
		}
	}
	if want := "Set up job,Say hello,Set outputs,Complete job"; strings.Join(names, ",") != want {
		t.Errorf("步骤 = %v，应该是 %s", names, want)
	}
	// 随作业结果交上去的每一步结果：序号 1 起，名字相同。
	if len(done.StepResults) != len(steps) {
		t.Fatalf("stepResults 有 %d 条，步骤状态报了 %d 条", len(done.StepResults), len(steps))
	}
	for i, s := range done.StepResults {
		if s.Number == nil || *s.Number != i+1 || s.Name != steps[i].Name || s.Conclusion != ghsource.ConclusionSucceeded {
			t.Errorf("stepResults[%d] = %+v，与上报的步骤对不上", i, s)
		}
	}

	logs := fx.uploadedLogs()
	for _, text := range []string{"hello-from-job", "runner=" + testJobName, "careful"} {
		if !strings.Contains(logs, text) {
			t.Errorf("传上去的日志里没有 %q", text)
		}
	}
	// 有输出的步骤各登记了一次日志行数（Say hello、Set outputs）；没有输出的步骤（Set up job、Complete job）不传日志，
	// 同官方客户端（日志文件在第一次写的时候才建，见 Runner.Common/Logging.cs）。整个作业的日志登记了一次。
	if n := len(fx.fake.under(http.MethodPost, pathLogDone)); n != 2 {
		t.Errorf("登记各步日志行数的请求数 = %d，应该是 2（有输出的两步各一次）", n)
	}
	if n := len(fx.fake.under(http.MethodPost, pathJobDone)); n != 1 {
		t.Errorf("登记整个作业日志行数的请求数 = %d，应该是 1", n)
	}
	updates := fx.fake.under(http.MethodPost, pathSteps)
	for i := 1; i < len(updates); i++ {
		var prev, cur stepsUpdate
		_ = json.Unmarshal(updates[i-1].Body, &prev)
		_ = json.Unmarshal(updates[i].Body, &cur)
		if cur.ChangeOrder <= prev.ChangeOrder {
			t.Errorf("第 %d 次上报步骤状态的序号 = %d，应该比前一次的 %d 大", i, cur.ChangeOrder, prev.ChangeOrder)
		}
	}
}

func TestJobStepFails(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{results: true},
		scriptStep("Run tests", "", "echo starting the tests\necho \"::error::the tests failed\"\nexit 1"),
		scriptStep("After tests", "", "echo should-not-run"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	done := fx.complete(t)
	if done.Conclusion != ghsource.ConclusionFailed {
		t.Errorf("conclusion = %q，应该是 failed", done.Conclusion)
	}
	if got := annotationLevels(done.Annotations); got["failure the tests failed"] != 1 {
		t.Errorf("annotations = %+v，应该有一条出错说明 the tests failed", done.Annotations)
	}
	steps := fx.lastSteps(t).Steps
	if len(steps) != 4 || steps[1].Name != "Run tests" || steps[1].Conclusion != conclFailure {
		t.Fatalf("步骤 = %+v：Run tests 这一步应该是失败", steps)
	}
	if logs := fx.uploadedLogs(); strings.Contains(logs, "should-not-run") {
		t.Error("上一步失败之后，后面的步骤不该运行")
	}
}

// 作业消息里有这台 runner 做不了的东西（要求在容器里运行）：作业按失败上报，
// GitHub 页面上留下「Set up job 失败并带一行原因」和「Complete job」两条记录。
func TestJobUnsupportedIsReportedAsSetupFailure(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{results: true, container: true}, scriptStep("Run", "", "echo hi"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	done := fx.complete(t)
	if done.Conclusion != ghsource.ConclusionFailed || len(done.Annotations) != 1 || !strings.Contains(done.Annotations[0].Message, "容器") {
		t.Errorf("上报的结果 = %+v，应该是 failed，带一条说明作业要求在容器里运行", done)
	}
	steps := fx.lastSteps(t).Steps
	if len(steps) != 2 || steps[0].Name != "Set up job" || steps[0].Conclusion != conclFailure ||
		steps[1].Name != "Complete job" || steps[1].Conclusion != conclOK {
		t.Errorf("步骤 = %+v，应该是 Set up job 失败、Complete job 成功", steps)
	}
	if logs := fx.uploadedLogs(); !strings.Contains(logs, "##[error]") || !strings.Contains(logs, "容器") {
		t.Errorf("传上去的日志里应该有出错的那一行：%q", logs)
	}
	if fx.probe.busiest.Load() != 0 {
		t.Error("作业没有交给执行器，不该运行任何一步")
	}
}

// 作业消息里没有结果服务的地址时（GitHub 没有给）：作业照常执行，只是不上报步骤状态与日志。
func TestJobWithoutResultsService(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{}, scriptStep("Say hello", "", "echo hello-without-results"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	done := fx.complete(t)
	if done.Conclusion != ghsource.ConclusionSucceeded || len(done.StepResults) != 0 {
		t.Errorf("上报的结果 = %+v，应该是 succeeded，不带步骤结果", done)
	}
	if fx.fake.count("/results/") != 0 {
		t.Error("作业消息里没有结果服务的地址，不该向结果服务发任何请求")
	}
}

func TestTaskDirectoryFailure(t *testing.T) {
	fx := newFixture(t)
	fx.probe.noDir = true
	msg := fx.message(t, messageOptions{results: true}, scriptStep("Run", "", "echo hi"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	done := fx.complete(t)
	if done.Conclusion != ghsource.ConclusionFailed || len(done.Annotations) != 1 ||
		!strings.HasPrefix(done.Annotations[0].Message, "任务目录创建失败") {
		t.Errorf("上报的结果 = %+v，应该是 failed，原因写在说明里", done)
	}
	if steps := fx.lastSteps(t).Steps; len(steps) != 2 || steps[0].Name != "Set up job" || steps[0].Conclusion != conclFailure {
		t.Errorf("步骤 = %+v，应该是 Set up job 失败", steps)
	}
}

// 作业只报一次结果：一个作业跑完之后 RunJob 不会再被同一个 JobRun 调用（这里核对 Complete 的保护）。
func TestResultIsReportedOnce(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{results: true}, scriptStep("Run", "", "echo hi"))
	run := fx.run(context.Background(), msg)
	if err := run.Complete(ghsource.JobResult{Conclusion: ghsource.ConclusionFailed}); err != nil || !run.Completed() {
		t.Fatalf("第二次上报 = %v，应该什么也不做", err)
	}
	if fx.fake.count(pathComplete) != 1 {
		t.Errorf("上报作业结果的请求数 = %d，应该是 1", fx.fake.count(pathComplete))
	}
}

// 执行一个作业时交给宿主两条通知：占到位时一条「开始」，上报结果之后一条「结束」（带作业的结论与有没有报上去）。
func TestRunJobNotifiesStartAndFinish(t *testing.T) {
	fx := newFixture(t)
	var mu sync.Mutex
	var events []Event
	// 结束的通知发出来的时候，上报结果的那一个请求已经发过了。
	reportedWhenFinished := -1
	r, err := New(Options{Backend: fx.probe, Log: logx.New(fx.logs, logx.Debug, nil), RunnerName: testJobName,
		OnEvent: func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
			if e.Finished {
				reportedWhenFinished = fx.fake.count(pathComplete)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	msg := fx.message(t, messageOptions{results: true}, scriptStep("Say hello", "", "echo hello-events"))
	if err := fx.rs.UseJobCredentials(msg); err != nil {
		t.Fatal(err)
	}
	r.RunJob(context.Background(), &ghsource.JobRun{Service: fx.rs, Message: msg})

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0].Finished || !events[1].Finished {
		t.Fatalf("通知 = %+v，应该是开始、结束各一条", events)
	}
	start, finish := events[0], events[1]
	if start.TaskID != taskID(msg.JobID) || start.JobID != msg.JobID || start.JobName != msg.JobDisplayName ||
		start.Conclusion != "" || start.Err != "" {
		t.Errorf("开始的通知 = %+v", start)
	}
	if reportedWhenFinished != 1 {
		t.Errorf("结束的通知发出来时上报结果的请求数 = %d，应该是 1（结果报完之后才通知）", reportedWhenFinished)
	}
	if !finish.Reported || finish.Conclusion != ghsource.ConclusionSucceeded || finish.Err != "" ||
		finish.TaskID != start.TaskID || finish.JobName != start.JobName {
		t.Errorf("结束的通知 = %+v，应该是已上报、succeeded", finish)
	}
}

// 结果报不上去时，「结束」的通知说明没有报上去和原因：宿主不能把它显示成「结果已经交上去」。
func TestRunJobFinishNoticeReportsUnreported(t *testing.T) {
	fx := newFixture(t)
	// 上报结果被拒（400，不再重试）。
	fx.fake.route(http.MethodPost, pathComplete, jsonReply(400, map[string]any{"message": "rejected on purpose"}))
	var mu sync.Mutex
	var events []Event
	r, err := New(Options{Backend: fx.probe, Log: logx.New(fx.logs, logx.Debug, nil), RunnerName: testJobName,
		OnEvent: func(e Event) { mu.Lock(); events = append(events, e); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	msg := fx.message(t, messageOptions{}, scriptStep("Say hello", "", "echo hello-events"))
	if err := fx.rs.UseJobCredentials(msg); err != nil {
		t.Fatal(err)
	}
	r.RunJob(context.Background(), &ghsource.JobRun{Service: fx.rs, Message: msg})

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || !events[1].Finished {
		t.Fatalf("通知 = %+v，应该是开始、结束各一条", events)
	}
	if finish := events[1]; finish.Reported || finish.Conclusion != ghsource.ConclusionSucceeded || !strings.Contains(finish.Err, "rejected on purpose") {
		t.Errorf("结束的通知 = %+v，应该是没有报上去（原因里带服务端的话）、作业本身是 succeeded", finish)
	}
}

// GitHub 取消作业：正在跑的步骤被终止，收尾步骤（if: always()）跑完，结果按取消上报。
func TestJobCanceledByGitHub(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{results: true},
		scriptStep("Long", "", "sleep 40"),
		scriptStep("Cleanup", "always()", "echo cleanup done"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *ghsource.JobRun, 1)
	go func() { done <- fx.run(ctx, msg) }()
	waitFor(t, "第一步开始运行", closed(fx.probe.started))
	cancel()
	select {
	case run := <-done:
		if !run.Completed() {
			t.Error("作业被取消之后，结果仍要报上去")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("GitHub 取消作业之后，作业没有结束")
	}

	got := fx.complete(t)
	if got.Conclusion != ghsource.ConclusionCanceled {
		t.Errorf("conclusion = %q，应该是 canceled", got.Conclusion)
	}
	var cleanup *ghsource.StepResult
	for i := range got.StepResults {
		if got.StepResults[i].Name == "Cleanup" {
			cleanup = &got.StepResults[i]
		}
	}
	if cleanup == nil || cleanup.Conclusion != ghsource.ConclusionSucceeded {
		t.Errorf("stepResults = %+v：收尾这一步应该跑完并成功", got.StepResults)
	}
	if logs := fx.uploadedLogs(); !strings.Contains(logs, "cleanup done") {
		t.Errorf("传上去的日志里没有收尾这一步的输出：%q", logs)
	}
	for _, a := range got.Annotations {
		if strings.Contains(a.Message, "cancel grace period") {
			t.Errorf("收尾在宽限期之内结束了，不该有强制停止的说明：%q", a.Message)
		}
	}
	// 说明只有被终止的那一步留下的那一句：作业级的「操作已被取消」不再另记一条（同 actions/runner）
	if levels := annotationLevels(got.Annotations); len(levels) != 1 || levels["failure "+executor.NoteCancelled] != 1 {
		t.Errorf("annotations = %+v，应该只有一条 %q", got.Annotations, executor.NoteCancelled)
	}
	if logs := fx.uploadedLogs(); !strings.Contains(logs, "##[error]"+executor.NoteCancelled) {
		t.Errorf("传上去的日志里没有被终止的那一步的说明：%q", logs)
	}
}

// GitHub 取消作业之后收尾步骤迟迟不结束：过了宽限期（CancelGrace）强制停止，同样按取消上报，并说明是强制停止的。
func TestJobForcedAfterGrace(t *testing.T) {
	fx := newFixture(t)
	fx.runner.grace = 300 * time.Millisecond
	msg := fx.message(t, messageOptions{results: true},
		scriptStep("Long", "", "sleep 40"),
		scriptStep("Cleanup", "always()", "sleep 40"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *ghsource.JobRun, 1)
	go func() { done <- fx.run(ctx, msg) }()
	waitFor(t, "第一步开始运行", closed(fx.probe.started))
	cancel()
	select {
	case run := <-done:
		if !run.Completed() {
			t.Error("作业被强制停止之后，结果仍要报上去")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("过了宽限期，作业还没有被强制停止")
	}

	got := fx.complete(t)
	if got.Conclusion != ghsource.ConclusionCanceled {
		t.Errorf("conclusion = %q，应该是 canceled", got.Conclusion)
	}
	const forced = "failure The runner canceled the job: the cleanup steps did not finish within the cancel grace period."
	if levels := annotationLevels(got.Annotations); levels[forced] != 1 {
		t.Errorf("annotations = %+v，应该有一条说明是强制停止的", got.Annotations)
	}
}

// 执行器在作业中途出错（崩溃）：作业按失败上报，runner 本身不崩。
func TestExecutorCrashFailsTheJob(t *testing.T) {
	fx := newFixture(t)
	fx.probe.crash = true
	msg := fx.message(t, messageOptions{results: true}, scriptStep("Run", "", "echo hi"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	done := fx.complete(t)
	if done.Conclusion != ghsource.ConclusionFailed || len(done.Annotations) != 1 ||
		!strings.Contains(done.Annotations[0].Message, "internal error") {
		t.Errorf("上报的结果 = %+v，应该是 failed，带一条说明 runner 内部出错", done)
	}
	if !strings.Contains(fx.logs.String(), "执行 GitHub 作业时出错") {
		t.Error("运行记录里应该有一行说明执行作业时出错")
	}

	// 之后的作业照常执行。
	fx.probe.crash = false
	msg = fx.message(t, messageOptions{}, scriptStep("Run again", "", "echo back-again"))
	fx.fake.mu.Lock()
	fx.fake.requests = nil
	fx.fake.mu.Unlock()
	fx.run(context.Background(), msg)
	if got := fx.complete(t); got.Conclusion != ghsource.ConclusionSucceeded {
		t.Errorf("出错之后的作业 conclusion = %q，应该是 succeeded", got.Conclusion)
	}
}

// 内置的 actions/checkout 经 Runner 给的通道取源码包，解出来的文件后面的步骤读得到。
// GitHub 给的源码压缩包外面带一层目录（<owner>-<repo>-<版本>/）：通道说明了这一点，检出的文件落在工作目录的根下。
func TestCheckoutFetchesArchive(t *testing.T) {
	fx := newFixture(t)
	sha := strings.Repeat("ab", 20)
	var spec executor.SourceSpec
	fx.runner.src = &nestedSource{executor.SourceFetcherFunc(func(_ context.Context, _ string, s executor.SourceSpec) (io.ReadCloser, int64, error) {
		spec = s
		return io.NopCloser(bytes.NewReader(tarGZ(t, "octo-hello-abc123/hello.txt", "from-the-archive\n"))), -1, nil
	})}
	msg := fx.message(t, messageOptions{sha: sha}, checkoutStep,
		scriptStep("Read the file", "", "cat hello.txt"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	if got := fx.complete(t); got.Conclusion != ghsource.ConclusionSucceeded {
		t.Fatalf("conclusion = %q，应该是 succeeded；运行记录：\n%s", got.Conclusion, fx.logs.String())
	}
	if spec != (executor.SourceSpec{Repository: "octo/hello", Ref: "refs/heads/main", Sha: sha}) {
		t.Errorf("取源码包的参数 = %+v", spec)
	}
}

// 作业消息里正则形式的掩码提示：步骤输出里与它匹配的部分不进传给 GitHub 的日志，也不进结果里的说明。
func TestJobAppliesRegexMasks(t *testing.T) {
	fx := newFixture(t)
	const hidden = "code-hunter-4242"
	msg := fx.message(t, messageOptions{results: true},
		scriptStep("Echo", "", "echo value="+hidden+" end"),
		scriptStep("Fail", "", "echo seen-"+hidden+" >&2; exit 1"))
	msg.Mask = []ghsource.MaskHint{{Type: "regex", Value: `code-[a-z]+-[0-9]{4}`}}

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	if got := fx.uploadedLogs(); strings.Contains(got, hidden) || !strings.Contains(got, "value=*** end") {
		t.Errorf("传给 GitHub 的日志里正则匹配的部分没有打码：%q", got)
	}
	got := fx.complete(t)
	notes, _ := json.Marshal(got.Annotations)
	if strings.Contains(string(notes), hidden) {
		t.Errorf("结果里的说明带着没有打码的内容：%s", notes)
	}
}

// 密钥与作业令牌不出现在运行记录里，也不出现在传给 GitHub 的日志里。
func TestSecretsStayOutOfLogs(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{results: true},
		scriptStep("Print", "", "echo begin-secrets\necho \"secret=${{ secrets.DEPLOY_KEY }}\"\necho end-secrets"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	logs := fx.uploadedLogs()
	if !strings.Contains(logs, "begin-secrets") || !strings.Contains(logs, "end-secrets") {
		t.Fatalf("传上去的日志里没有这一步的输出：%q", logs)
	}
	if !strings.Contains(logs, "secret=***") {
		t.Errorf("密钥变量的值应该在输出里被打码：%q", logs)
	}
	for _, text := range []string{testJobSecret, testJobAuth, "endpoint-auth-two"} {
		if strings.Contains(logs, text) {
			t.Error("传给 GitHub 的日志里出现了一个不该出现的值")
		}
		if strings.Contains(fx.logs.String(), text) {
			t.Error("运行记录里出现了一个不该出现的值")
		}
	}
	for _, req := range fx.fake.requests {
		if strings.Contains(string(req.Body), testJobSecret) {
			t.Errorf("发给 %s 的请求体里出现了一个不该出现的值", req.Path)
		}
	}
	// 作业结束之后这些值不再登记打码（下一个作业会登记它自己的）。
	fx.runner.log().Info("after the job", "value", testJobSecret)
	if !strings.Contains(fx.logs.String(), testJobSecret) {
		t.Error("作业结束之后应该注销打码登记")
	}
}

// 作业期间登记打码的值留到上报结果与「作业结束」的通知之后才注销：这两处的文字（上报出错的运行记录、通知里的原因）
// 如果带着作业密钥，也要被打码。以前注销得早于上报，上报出错时的文字已经不打码。
func TestSecretsStayMaskedUntilResultIsReported(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{}, scriptStep("Print", "", "echo done"))
	var atFinish string
	// 「作业结束」的通知在上报之后才发：这时写的运行记录还在注销之前。
	fx.runner.opt.OnEvent = func(e Event) {
		if !e.Finished {
			return
		}
		fx.runner.log().Info("while the job is being reported", "value", testJobSecret)
		atFinish = fx.logs.String()
	}
	fx.run(context.Background(), msg)
	if atFinish == "" {
		t.Fatal("没有收到作业结束的通知")
	}
	if strings.Contains(atFinish, testJobSecret) {
		t.Error("上报结果与「作业结束」的通知之前，运行记录里的密钥应当被打码")
	}
	fx.runner.log().Info("after RunJob returned", "value", testJobSecret)
	if !strings.Contains(fx.logs.String(), testJobSecret) {
		t.Error("RunJob 返回之后应该已经注销打码登记")
	}
}

// 一个 runner 一次只跑一个作业：先后到的作业排队。
func TestJobsRunOneAtATime(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{}, scriptStep("Wait", "", "sleep 1"))

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fx.run(context.Background(), msg)
		}()
	}
	wg.Wait()
	if n := fx.probe.busiest.Load(); n != 1 {
		t.Errorf("同时运行过的作业步骤最多 %d 个，应该是 1", n)
	}
	if n := fx.fake.count(pathComplete); n != 3 {
		t.Errorf("上报作业结果的请求数 = %d，应该是 3", n)
	}
}

func TestTaskID(t *testing.T) {
	for in, want := range map[string]string{
		"job-1":                  "gh-job-1",
		"a/b c:d":                "gh-abcd",
		"../x;rm -rf":            "gh-xrm-rf",
		strings.Repeat("j", 200): "gh-" + strings.Repeat("j", 61),
	} {
		if got := taskID(in); got != want {
			t.Errorf("taskID(%q) = %q，应该是 %q", in, got, want)
		}
	}
	// 作业编号里一个能用的字符都没有：用它的摘要。
	got := taskID("///")
	if len(got) != len("gh-")+16 || !strings.HasPrefix(got, "gh-") {
		t.Errorf("taskID(\"///\") = %q，应该是前缀加 16 位十六进制", got)
	}
	if got := taskID("///"); got == taskID("???") {
		t.Error("不同的作业编号应该得到不同的任务号")
	}
	for _, in := range []string{"job-1", "a/b c:d", "///", strings.Repeat("j", 200), ""} {
		if !isolation.ValidTaskID(taskID(in)) {
			t.Errorf("taskID(%q) = %q 不是合法的任务号", in, taskID(in))
		}
	}
}

// 上报的说明里，作业级的错误只在「那一步自己没有留过同一句话」时才另记一条。
func TestResultOfJobErrorNotes(t *testing.T) {
	// 结果文件里注解的键名（annotation_level）
	cancelledStep := map[string]any{"annotation_level": "failure", "message": executor.NoteCancelled, "source": "runner", "step": float64(3)}
	exitStep := func(code int) map[string]any {
		return map[string]any{"annotation_level": "failure", "message": fmt.Sprintf(executor.NoteExitCode, code), "source": "runner", "step": float64(3)}
	}
	cases := []struct {
		name, conclusion, why string
		notes                 []any
		want                  []string
	}{
		{"被取消终止的那一步已经留了说明", "cancelled", executor.JobErrorCancelled, []any{cancelledStep},
			[]string{"failure " + executor.NoteCancelled}},
		{"任何一步被终止之前作业就被取消", "cancelled", executor.JobErrorCancelled, nil,
			[]string{"failure " + executor.NoteCancelled}},
		{"以非零的退出码结束的那一步已经留了说明", "failure", "步骤 3（Compile and run）以退出码 2 失败", []any{exitStep(2)},
			[]string{"failure " + fmt.Sprintf(executor.NoteExitCode, 2)}},
		{"以非零的退出码结束、但那一步没有留说明时补上", "failure", "步骤 3（x）以退出码 7 失败", nil,
			[]string{"failure " + fmt.Sprintf(executor.NoteExitCode, 7)}},
		{"没有起进程的失败照执行器的文字记", "failure", "步骤 2（x）：run 求值失败：此处不可用的上下文 inputs", nil,
			[]string{"failure 步骤 2（x）：run 求值失败：此处不可用的上下文 inputs"}},
		{"自己的 timeout-minutes 到了的那一步已经留了说明", "failure", "步骤 2（Compile）超时（上限 5 分钟）",
			[]any{map[string]any{"annotation_level": "failure", "message": "The action 'Compile' has timed out after 5 minutes.", "source": "runner", "step": float64(2)}},
			[]string{"failure The action 'Compile' has timed out after 5 minutes."}},
		{"自己的 timeout-minutes 到了、但那一步没有留说明时补上", "failure", "步骤 2（x）超时（上限 90 秒）", nil,
			[]string{"failure The action 'x' has timed out after 1.5 minutes."}},
		{"作业超时：GitHub 的那一句加上执行器的那一句", "timed_out", "作业超时（上限 10m0s）：步骤 2（x）被终止", nil,
			[]string{"failure The job has exceeded the maximum execution time.", "failure 作业超时（上限 10m0s）：步骤 2（x）被终止"}},
	}
	for _, c := range cases {
		doc := map[string]any{"error": c.why}
		if c.notes != nil {
			doc["annotations"] = c.notes
		}
		got := resultOf(&executor.Outcome{Conclusion: c.conclusion, Result: doc}, false)
		var messages []string
		for _, a := range got.Annotations {
			messages = append(messages, a.Level+" "+a.Message)
		}
		if strings.Join(messages, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s：说明 = %q，want %q", c.name, messages, c.want)
		}
	}
	// 作业没有出错时不添任何说明
	if got := resultOf(&executor.Outcome{Conclusion: "success", Result: map[string]any{}}, false); len(got.Annotations) != 0 {
		t.Errorf("成功的作业不该带说明：%+v", got.Annotations)
	}
}

// 某一步自己的 timeout-minutes 到了：这一步的日志里有官方客户端的那一句，上报的说明只有这一条
// （不再另记一条作业级的说明）。
func TestJobStepTimeoutNote(t *testing.T) {
	fx := newFixture(t)
	hang := `{"displayName":"Run hang","type":"action","reference":{"type":"script"},"contextName":"__run",` +
		`"inputs":{"script":"echo started; sleep 3","shell":"sh"},"timeoutInMinutes":0.03}`
	msg := fx.message(t, messageOptions{results: true}, hang, scriptStep("After", "", "echo never"))

	fx.run(context.Background(), msg)
	done := fx.complete(t)
	want := "The action 'Run hang' has timed out after 0.03 minutes."
	if done.Conclusion != ghsource.ConclusionFailed {
		t.Fatalf("conclusion = %q，应该是 failed；运行记录：\n%s", done.Conclusion, fx.logs.String())
	}
	var messages []string
	for _, a := range done.Annotations {
		messages = append(messages, a.Level+" "+a.Message)
	}
	if strings.Join(messages, "\n") != "failure "+want {
		t.Errorf("上报的说明 = %q，want 只有 %q", messages, want)
	}
	if logs := fx.uploadedLogs(); !strings.Contains(logs, "##[error]"+want) || strings.Contains(logs, "echo never") {
		t.Errorf("传给 GitHub 的日志里应该有这一句、后面的步骤不执行：%q", logs)
	}
}

// 作业消息的端点上给了申请身份令牌的地址：步骤进程拿到官方客户端给每一步设置的那两个服务环境变量；run 步骤没有
// 只给 JS 动作步骤的那几个；访问服务的凭据在传给 GitHub 的日志里打码。
func TestJobStepsGetServiceEnv(t *testing.T) {
	fx := newFixture(t)
	msg := fx.message(t, messageOptions{results: true},
		scriptStep("Env", "", `printf 'id=%s runtime=%s\n' "$ACTIONS_ID_TOKEN_REQUEST_URL" "${ACTIONS_RUNTIME_URL:-unset}"; printf 'credential=%s\n' "$ACTIONS_ID_TOKEN_REQUEST_TOKEN"`))
	fx.messageEndpoint(t, msg).Data = map[string]string{"GenerateIdTokenUrl": "https://tokens.example.test/"}

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	if got := fx.complete(t); got.Conclusion != ghsource.ConclusionSucceeded {
		t.Fatalf("conclusion = %q，应该是 succeeded；运行记录：\n%s", got.Conclusion, fx.logs.String())
	}
	logs := fx.uploadedLogs() // 传上去的日志每一行前面带着时间
	for _, want := range []string{" id=https://tokens.example.test/ runtime=unset\n", " credential=***\n"} {
		if !strings.Contains(logs, want) {
			t.Errorf("run 步骤看到的服务环境变量：日志里应该有 %q：%q", want, logs)
		}
	}
	if strings.Contains(logs, "endpoint-auth-two") || strings.Contains(fx.logs.String(), "endpoint-auth-two") {
		t.Error("访问服务的凭据不该出现在传给 GitHub 的日志或运行记录里")
	}
}

// messageEndpoint 给出作业消息里的 SystemVssConnection 端点（测试往上补 data 里的地址）。
func (fx *fixture) messageEndpoint(t *testing.T, msg *ghsource.JobMessage) *ghsource.JobEndpoint {
	t.Helper()
	ep := msg.Resources.Endpoint(ghsource.EndpointNameSystem)
	if ep == nil {
		t.Fatal("测试用的作业消息里没有 SystemVssConnection 端点")
	}
	return ep
}

// 远端动作整条链路：作业消息里的 uses 步骤（别的仓库里的复合动作）→ Runner 的取包器带着作业令牌向接口要压缩包 →
// 接口跳转到压缩包主机、不带凭据再取一次 → 解出来的动作在工作目录里执行，它里面的命令输出进了传给 GitHub 的日志。
// 两个主机上的应答由交给 Runner 的连接设置给出（请求不会发到 GitHub 上去）。
func TestJobRunsRemoteAction(t *testing.T) {
	fx := newFixture(t)
	const (
		apiPath      = "/repos/octo/hello-world/tarball/v1"
		codeloadPath = "/octo/hello-world/legacy.tar.gz/v1"
	)
	var auths = map[string][]string{}
	archive := tarGZ(t, "octo-hello-world-v1/action.yml", "runs:\n  using: composite\n  steps:\n"+
		"    - run: test -f \"$GITHUB_ACTION_PATH/action.yml\" && echo from-the-action\n      shell: sh\n")
	fx.runner.tr = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		key := r.URL.Host + r.URL.Path
		switch key {
		case "api.github.com" + apiPath:
			auths[key] = append(auths[key], r.Header.Get("Authorization"))
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://codeload.github.com" + codeloadPath}},
				Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		case "codeload.github.com" + codeloadPath:
			auths[key] = append(auths[key], r.Header.Get("Authorization"))
			return &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Header: http.Header{},
				Body: io.NopCloser(bytes.NewReader(archive)), Request: r}, nil
		}
		return nil, fmt.Errorf("测试没有料到这个请求：%s %s", r.Method, key)
	})
	uses := `{"displayName":"Run octo/hello-world@v1","type":"action","contextName":"act",` +
		`"reference":{"type":1,"name":"octo/hello-world","ref":"v1","repositoryType":"GitHub"},"inputs":{"who":"ci"}}`
	msg := fx.message(t, messageOptions{results: true}, uses, scriptStep("Check", "", "test -f .ohpcd-ci/_actions/octo/hello-world/v1/action.yml && echo dir-present"))

	if !fx.run(context.Background(), msg).Completed() {
		t.Fatal("作业结果没有报上去")
	}
	if got := fx.complete(t); got.Conclusion != ghsource.ConclusionSucceeded {
		t.Fatalf("conclusion = %q，应该是 succeeded；运行记录：\n%s", got.Conclusion, fx.logs.String())
	}
	logs := fx.uploadedLogs()
	if !strings.Contains(logs, "from-the-action") || !strings.Contains(logs, "dir-present") {
		t.Errorf("动作里的命令没有执行，或者动作没有解到工作目录：%q", logs)
	}
	// 接口上的请求带作业令牌（Basic 写法，登录名固定 x-access-token）；跳转到压缩包主机之后不再带凭据
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testJobAuth))
	if got := auths["api.github.com"+apiPath]; len(got) != 1 || got[0] != wantAuth {
		t.Errorf("接口上的请求应当只有一个、带着作业令牌：%d 个请求", len(got))
	}
	if got := auths["codeload.github.com"+codeloadPath]; len(got) != 1 || got[0] != "" {
		t.Errorf("压缩包主机上的请求应当只有一个、不带凭据：%d 个请求", len(got))
	}
}

// tarGZ 打一个 tar.gz：路径 name 的一个文件，内容是 content。
func tarGZ(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
