// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// 取消息服务（broker）。新流程的登记之后，Runner 在这里建一个会话，长轮询等 GitHub 派下来的消息：
// 多数时候是空的；有任务时是一条任务引用（RunnerJobRequest）；作业被取消时是一条取消消息（JobCancellation）。
// 做法对照官方客户端 2.339.0 的 BrokerHttpClient 与 BrokerMessageListener。

// 消息类型。
const (
	MessageJobRequest = "RunnerJobRequest"
	MessageJobCancel  = "JobCancellation"
	// MessageForceTokenRefresh：服务端要求换一枚新的访问令牌。
	MessageForceTokenRefresh = "ForceTokenRefresh"
)

// Runner 的状态，取消息时带上（官方客户端的 TaskAgentStatus）：空闲时是 Online，收到任务、正在处理或跑作业时是 Busy
// （处理完再换回 Online）。Busy 的 runner 不会再收到新的任务引用，取消消息照常送来。
// Offline 是服务端在会话结束后给 runner 记的状态，取消息时带上它服务端会拒绝（invalid runner status）。
const (
	RunnerStatusOnline = "Online"
	RunnerStatusBusy   = "Busy"
)

// 取消息服务的应答体里写的错误种类（errorKind）。
const (
	brokerErrRunnerNotFound         = "RunnerNotFound"
	brokerErrSessionInvalid         = "RunnerSessionInvalid"
	brokerErrVersionTooOld          = "RunnerVersionTooOld"
	brokerErrHostedDeprovisioned    = "HostedRunnerDeprovisioned"
	brokerErrAcknowledgeJobNotFound = "AcknowledgeJobNotFound"
)

var (
	// ErrRunnerNotFound：GitHub 上已经没有这个 runner 的登记（被删除，或长期没有连接被自动清理）。
	ErrRunnerNotFound = errors.New("GitHub 上已经没有这个 runner 的登记，需要重新登记")
	// ErrSessionExpired：会话已经失效；重新建会话之后可以接着取。
	ErrSessionExpired = errors.New("取任务的会话已经失效，需要重新建会话")
	// ErrVersionTooOld：GitHub 认为这个 runner 的版本太旧，不再派任务给它。
	ErrVersionTooOld = errors.New("GitHub 认为这个 runner 的版本太旧，不再派任务给它")
	// ErrSessionConflict：GitHub 上已经有这个 runner 的会话。
	ErrSessionConflict = errors.New("GitHub 上已经有这个 runner 的会话——可能有另一个 runner 正用着同一份登记在运行")
	// ErrSessionDenied：GitHub 拒绝为这个 runner 建会话（HTTP 403）。官方客户端对这种情况不再重试。
	ErrSessionDenied = errors.New("GitHub 拒绝为这个 runner 建会话")
	// ErrRequestJobNotFound：要确认收到的那个任务已经不在了。
	ErrRequestJobNotFound = errors.New("要确认收到的这个任务已经不在了")
)

// BrokerError 是取消息服务给出的错误（应答体里带错误种类的那一类）。
type BrokerError struct {
	Kind    string
	Message string
	Status  int
}

func (e *BrokerError) Error() string {
	return "取消息服务出错（" + e.Kind + "，HTTP " + strconv.Itoa(e.Status) + "）—— " + e.Message
}

// Is 让 errors.Is 认得上面几个有名的错误。
func (e *BrokerError) Is(target error) bool {
	switch target {
	case ErrRunnerNotFound:
		return e.Kind == brokerErrRunnerNotFound
	case ErrSessionExpired:
		return e.Kind == brokerErrSessionInvalid
	case ErrVersionTooOld:
		return e.Kind == brokerErrVersionTooOld
	case ErrRequestJobNotFound:
		return e.Kind == brokerErrAcknowledgeJobNotFound
	}
	return false
}

// brokerErrorOf 从请求带回来的错误里认出取消息服务给的错误种类。
func brokerErrorOf(err error) (*BrokerError, bool) {
	var he *HTTPError
	if !errors.As(err, &he) {
		return nil, false
	}
	var body struct {
		Source string `json:"source"`
		Kind   string `json:"errorKind"`
		Status int    `json:"statusCode"`
		Msg    string `json:"errorMessage"`
	}
	if json.Unmarshal([]byte(he.Message), &body) != nil || body.Source != "actions-broker-listener" || body.Kind == "" {
		return nil, false
	}
	return &BrokerError{Kind: body.Kind, Message: logx.Clip(body.Msg, 300), Status: he.Status}, true
}

// BrokerMessage 是取消息服务给出的一条消息。
type BrokerMessage struct {
	MessageID   int64  `json:"messageId"`
	MessageType string `json:"messageType"`
	Body        string `json:"body"`
}

// JobRequestRef 是任务引用（RunnerJobRequest 消息的 body）。
type JobRequestRef struct {
	ID                string `json:"id"`
	RunnerRequestID   string `json:"runner_request_id"`
	ShouldAcknowledge bool   `json:"should_acknowledge"`
	RunServiceURL     string `json:"run_service_url"`
	BillingOwnerID    string `json:"billing_owner_id"`
}

// JobRequest 把任务引用的消息体解出来。
func (m *BrokerMessage) JobRequest() (*JobRequestRef, error) {
	var ref JobRequestRef
	if m.Body == "" {
		return nil, fmt.Errorf("%w：消息体是空的", ErrBadJobMessage)
	}
	if err := json.Unmarshal([]byte(m.Body), &ref); err != nil {
		return nil, fmt.Errorf("%w：任务引用看不懂—— %v", ErrBadJobMessage, err)
	}
	if ref.RunnerRequestID == "" {
		return nil, fmt.Errorf("%w：任务引用里没有 runner_request_id", ErrBadJobMessage)
	}
	return &ref, nil
}

// CancelNotice 是取消消息（JobCancellation 的 body）：取消哪个作业，以及宽限多久之后强制结束。
type CancelNotice struct {
	JobID   string
	Timeout time.Duration
}

// Cancel 把取消消息的消息体解出来。
func (m *BrokerMessage) Cancel() (*CancelNotice, error) {
	var body struct {
		JobID   string          `json:"JobId"`
		Timeout json.RawMessage `json:"Timeout"`
	}
	if err := json.Unmarshal([]byte(m.Body), &body); err != nil {
		return nil, fmt.Errorf("%w：取消消息看不懂—— %v", ErrBadJobMessage, err)
	}
	if body.JobID == "" {
		return nil, fmt.Errorf("%w：取消消息里没有作业编号", ErrBadJobMessage)
	}
	timeout, err := parseTimeSpan(body.Timeout)
	if err != nil {
		return nil, fmt.Errorf("%w：取消消息里的宽限时间看不懂", ErrBadJobMessage)
	}
	return &CancelNotice{JobID: body.JobID, Timeout: timeout}, nil
}

// parseTimeSpan 读 .NET 写时间的几种写法："0:00:05"、"0:00:05.5000000" 这样的时分秒，
// 超过一天时在前面用句点接一段天数（"1.00:00:00" 是一天）；也认秒数。没有这个字段时算 0。
func parseTimeSpan(raw json.RawMessage) (time.Duration, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		text = strings.TrimSpace(text)
		days := 0.0
		// 句点出现在第一个冒号之前，说明前面是天数；出现在最后一段里是小数的秒。
		if head, rest, ok := strings.Cut(text, "."); ok && strings.Contains(rest, ":") {
			if days, err = strconv.ParseFloat(head, 64); err != nil {
				return 0, err
			}
			text = rest
		}
		parts := strings.Split(text, ":")
		if len(parts) != 3 {
			return 0, errors.New("不是时分秒的写法")
		}
		hms := make([]float64, 3)
		for i, p := range parts {
			if hms[i], err = strconv.ParseFloat(p, 64); err != nil {
				return 0, err
			}
		}
		secs := days*86400 + hms[0]*3600 + hms[1]*60 + hms[2]
		return time.Duration(secs * float64(time.Second)), nil
	}
	var secs float64
	if err := json.Unmarshal(raw, &secs); err != nil {
		return 0, errors.New("既不是时分秒也不是秒数")
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// BrokerOptions 是建会话之外还要给的输入。
type BrokerOptions struct {
	Client      *http.Client // nil = NewClient 造的一个
	UserAgent   string       // 请求头 User-Agent
	SessionName string       // 建会话时报的名字；空 = 「<主机名> (PID: <进程号>)」，同官方客户端
}

// Broker 是取消息服务上的会话。
type Broker struct {
	base    *url.URL
	api     *api
	tok     *tokenSource
	owner   string
	agent   map[string]any
	osName  string
	arch    string
	session string
	// ackTimeout：确认收到任务引用这一次请求的上限（官方客户端是 5 秒）。
	ackTimeout time.Duration

	// 取任务循环（见 listener.go）用的状态：正在处理的任务引用、正在跑的作业、连续跳过的任务引用，以及打断当前这次长轮询的办法。
	mu          sync.Mutex
	jobs        map[string]*runningJob
	dispatching map[string]struct{} // 正在处理的任务引用（按 runner_request_id），同一条重复送来时不再处理
	wake        context.CancelFunc
	skips       skipBackoff // 只在取消息的循环里用
}

type runningJob struct {
	cancel context.CancelFunc
	done   chan struct{} // 作业结束时关闭
}

// NewBroker 按登记结果造一个取消息的会话。只有新流程的登记能从这里取任务。
func NewBroker(reg *Registration, key *Key, opt BrokerOptions) (*Broker, error) {
	if reg == nil || key == nil {
		return nil, ErrInvalidInput
	}
	if !reg.V2() || reg.ServerURL == "" || reg.AuthURL == "" {
		return nil, errors.New("这个登记不是新流程的，不能从取消息服务取任务")
	}
	base, err := serviceURL(reg.ServerURL)
	if err != nil {
		return nil, fmt.Errorf("取消息服务的地址不合法—— %w", err)
	}
	a := &api{client: opt.Client, ua: opt.UserAgent, red: logx.NewRedactor(), maxBody: 4 << 20}
	if a.client == nil {
		if a.client, err = NewClient(nil); err != nil {
			return nil, err
		}
	}
	owner := opt.SessionName
	if owner == "" {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "RUNNER"
		}
		owner = fmt.Sprintf("%s (PID: %d)", host, os.Getpid())
	}
	version := reg.Version
	if version == "" {
		version = CompatVersion
	}
	osName, arch := reg.OSLabel, reg.ArchLabel
	if osName == "" {
		osName = DefaultOSLabel
	}
	if arch == "" {
		arch = DefaultArchLabel
	}
	return &Broker{
		base:   base,
		api:    a,
		tok:    newTokenSource(a, key, reg.ClientID, reg.AuthURL, reg.UsePSS),
		owner:  owner,
		agent:  map[string]any{"id": reg.RunnerID, "name": reg.Name, "version": version, "osDescription": opt.UserAgent},
		osName: osName,
		arch:   arch,

		ackTimeout: defaultAckTimeout,
	}, nil
}

// SessionID 给出会话编号；空 = 还没有建会话。
func (b *Broker) SessionID() string { return b.session }

// resolve 按官方客户端的办法把相对路径接到基址上（基址结尾有没有斜杠，结果不同，这里保持同样的算法）。
func (b *Broker) resolve(name string) string {
	return b.base.ResolveReference(&url.URL{Path: name}).String()
}

func (b *Broker) auth(ctx context.Context) (string, error) {
	tok, err := b.tok.Token(ctx)
	if err != nil {
		return "", err
	}
	return "Bearer " + tok, nil
}

// CreateSession 建会话。GitHub 拒绝（403）或已有会话（409）时带回相应的错误；其余错误照原样带回。
func (b *Broker) CreateSession(ctx context.Context) error {
	auth, err := b.auth(ctx)
	if err != nil {
		return err
	}
	var out struct {
		SessionID string `json:"sessionId"`
	}
	err = b.api.call(ctx, http.MethodPost, b.resolve("session"), auth,
		map[string]any{"ownerName": b.owner, "agent": b.agent, "brokerSession": true}, &out)
	if err != nil {
		return sessionError(err)
	}
	if out.SessionID == "" {
		return errors.New("取消息服务没有给出会话编号")
	}
	b.session = out.SessionID
	return nil
}

// sessionError 认出建会话时的失败：取消息服务给了错误种类、GitHub 拒绝（403）、已有会话（409）。
// 其余错误照原样带回。
func sessionError(err error) error {
	if be, ok := brokerErrorOf(err); ok {
		return be
	}
	var he *HTTPError
	if errors.As(err, &he) {
		switch he.Status {
		case http.StatusForbidden:
			return fmt.Errorf("%w（HTTP 403）—— %s", ErrSessionDenied, serviceMessage(he.Message))
		case http.StatusConflict:
			return fmt.Errorf("%w—— %s", ErrSessionConflict, serviceMessage(he.Message))
		}
	}
	return err
}

// serviceMessage 从失败应答里取出说明文字（{"message":"…"} 或 {"errorMessage":"…"}）；取不出时交回原文。
func serviceMessage(raw string) string {
	var body struct {
		Message      string `json:"message"`
		ErrorMessage string `json:"errorMessage"`
	}
	if json.Unmarshal([]byte(raw), &body) == nil {
		if body.Message != "" {
			return logx.Clip(body.Message, 300)
		}
		if body.ErrorMessage != "" {
			return logx.Clip(body.ErrorMessage, 300)
		}
	}
	return logx.Clip(raw, 300)
}

// DeleteSession 结束会话（Runner 退出时调用）。
func (b *Broker) DeleteSession(ctx context.Context) error {
	if b.session == "" {
		return nil
	}
	auth, err := b.auth(ctx)
	if err != nil {
		return err
	}
	err = b.api.call(ctx, http.MethodDelete, b.resolve("session")+"?sessionId="+url.QueryEscape(b.session), auth, nil, nil)
	if err == nil {
		b.session = ""
	}
	return err
}

// GetMessage 取一条消息，没有消息时等在服务端（长轮询）。返回 nil 表示这次没有取到消息。
// status 取 RunnerStatusOnline 或 RunnerStatusBusy。
func (b *Broker) GetMessage(ctx context.Context, status string) (*BrokerMessage, error) {
	if b.session == "" {
		return nil, ErrSessionExpired
	}
	auth, err := b.auth(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"sessionId":     {b.session},
		"status":        {status},
		"runnerVersion": {b.agent["version"].(string)},
		"os":            {b.osName},
		"architecture":  {b.arch},
		"disableUpdate": {"false"},
	}
	var msg *BrokerMessage
	if err := b.api.call(ctx, http.MethodGet, b.resolve("message")+"?"+q.Encode(), auth, nil, &msg); err != nil {
		if be, ok := brokerErrorOf(err); ok {
			return nil, be
		}
		return nil, err
	}
	return msg, nil
}

// Acknowledge 确认收到了一个任务引用。官方客户端把这一步当作尽力而为：5 秒超时，不重试。
func (b *Broker) Acknowledge(ctx context.Context, runnerRequestID string) error {
	if b.session == "" {
		return ErrSessionExpired
	}
	auth, err := b.auth(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, b.ackTimeout)
	defer cancel()
	q := url.Values{
		"sessionId":     {b.session},
		"status":        {RunnerStatusOnline},
		"runnerVersion": {b.agent["version"].(string)},
		"os":            {b.osName},
		"architecture":  {b.arch},
	}
	err = b.api.call(ctx, http.MethodPost, b.resolve("acknowledge")+"?"+q.Encode(), auth,
		map[string]string{"runnerRequestId": runnerRequestID}, nil)
	if be, ok := brokerErrorOf(err); ok {
		return be
	}
	return err
}

// defaultAckTimeout：确认收到任务引用这一次请求的上限，与官方客户端相同。
const defaultAckTimeout = 5 * time.Second

// serviceURL 检查一个 GitHub 服务的地址：https，不带用户名口令、查询串与片段。
// 包内测试的假服务器是本机回环地址，可以是 http。
func serviceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("应当是一个不带查询串的 https 地址")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) {
		return nil, errors.New("应当是一个 https 地址")
	}
	return u, nil
}

func loopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
