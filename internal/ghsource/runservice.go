// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// 运行服务（run service）：一个作业一个地址，取任务详情、续租、上报结果都在它上面，但取任务详情与其余两处用的地址和凭据不同
// （做法对照官方客户端 2.339.0 的 Runner.cs 与 JobDispatcher 的 GetRunServerAsync）：
//   - 取任务详情走任务引用里的地址（run_service_url），用这台 runner 的会话凭据；
//   - 续租与上报结果走作业消息里 SystemVssConnection 端点的地址，用那个端点的访问令牌——运行服务在这两处只认作业自己的凭据，
//     拿会话凭据去会被拒绝（401 Not authorized for this job）。

var (
	// ErrJobNotFound：任务已经不在了（被取消或撤回之后又超时）。
	ErrJobNotFound = errors.New("任务已经不在了")
	// ErrJobAlreadyTaken：任务已经被别的 runner 领走。
	ErrJobAlreadyTaken = errors.New("任务已经被别的 runner 领走")
	// ErrJobUnprocessable：GitHub 认为这个任务现在处理不了。
	ErrJobUnprocessable = errors.New("GitHub 认为这个任务现在处理不了")

	// errNoJobCredentials：还没有记下作业自己的凭据（见 RunService.UseJobCredentials）就去续租或上报结果。
	errNoJobCredentials = errors.New("这个作业的凭据还没有记下，不能续租或上报结果")
)

// AcquireJobRequest 是取任务详情的请求体。
type AcquireJobRequest struct {
	JobMessageID   string `json:"jobMessageId"`
	RunnerOS       string `json:"runnerOS"`
	BillingOwnerID string `json:"billingOwnerId,omitempty"`
}

// JobConclusion 是上报作业结果时用的结论。
type JobConclusion string

// 作业的结论。写法照官方客户端实际发出来的：它的序列化设置会把枚举名转成小驼峰
// （C# 里的 Succeeded 发到线上是 succeeded）。
const (
	ConclusionSucceeded           JobConclusion = "succeeded"
	ConclusionSucceededWithIssues JobConclusion = "succeededWithIssues"
	ConclusionFailed              JobConclusion = "failed"
	ConclusionCanceled            JobConclusion = "canceled"
	ConclusionSkipped             JobConclusion = "skipped"
	ConclusionAbandoned           JobConclusion = "abandoned"
)

// StepStatus 是一步的状态（官方客户端的 TimelineRecordState，线上同样写成小驼峰）。
type StepStatus string

// 步骤的状态。
const (
	StepPending   StepStatus = "pending"
	StepRunning   StepStatus = "inProgress"
	StepCompleted StepStatus = "completed"
	StepDelayed   StepStatus = "delayed"
)

// CompleteJobRequest 是上报作业结果的请求体。
type CompleteJobRequest struct {
	PlanID      string              `json:"planId"`
	JobID       string              `json:"jobId"`
	Conclusion  JobConclusion       `json:"conclusion"`
	Outputs     map[string]Variable `json:"outputs,omitempty"`
	StepResults []StepResult        `json:"stepResults,omitempty"`
	Annotations []Annotation        `json:"annotations,omitempty"`
	// EnvironmentURL 是部署类作业给出的环境地址；这一版不用。
	EnvironmentURL string `json:"environmentUrl,omitempty"`
	// BillingOwnerID 与 InfrastructureFailureCategory 照任务引用和实际情况带上；不用时留空。
	BillingOwnerID                string `json:"billingOwnerId,omitempty"`
	InfrastructureFailureCategory string `json:"infrastructureFailureCategory,omitempty"`
}

// StepResult 是一步的结果，上报作业结果时随结论一起交上去。
type StepResult struct {
	ExternalID string        `json:"external_id,omitempty"`
	Number     *int          `json:"number,omitempty"`
	Name       string        `json:"name,omitempty"`
	ActionName string        `json:"action_name,omitempty"`
	Ref        string        `json:"ref,omitempty"`
	Type       string        `json:"type,omitempty"`
	Status     StepStatus    `json:"status"`
	Conclusion JobConclusion `json:"conclusion"`
	// StartedAt、CompletedAt 用 serviceTime 写。
	StartedAt   string `json:"started_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	// CompletedLogURL、CompletedLogLines：这一步的日志地址与行数，不用时留空。
	CompletedLogURL   string       `json:"completed_log_url,omitempty"`
	CompletedLogLines *int64       `json:"completed_log_lines,omitempty"`
	Annotations       []Annotation `json:"annotations,omitempty"`
	IsBackground      bool         `json:"is_background,omitempty"`
}

// 说明的级别（官方客户端的 AnnotationLevel，线上写成小驼峰）。
const (
	AnnotationNotice  = "notice"
	AnnotationWarning = "warning"
	AnnotationFailure = "failure"
)

// Annotation 是作业说明里的一条（出错、告警一类），上报作业结果时一起交上去。
type Annotation struct {
	Level     string `json:"level,omitempty"`
	Message   string `json:"message,omitempty"`
	Title     string `json:"title,omitempty"`
	Path      string `json:"path,omitempty"`
	IsInfra   bool   `json:"isInfrastructureIssue,omitempty"`
	StartLine *int   `json:"startLine,omitempty"`
	// StepNumber：这条说明属于哪一步；空 = 属于整个作业。
	StepNumber *int `json:"stepNumber,omitempty"`
}

// RunService 是一个作业的运行服务。
type RunService struct {
	base *url.URL // 取任务详情的地址（任务引用里的）
	api  *api
	tok  *tokenSource
	// jobBase、jobAuth：续租与上报结果用的地址与凭据（作业消息里 SystemVssConnection 端点的）。
	// 取到任务详情之后由 UseJobCredentials 记下。
	jobBase *url.URL
	jobAuth string
}

// NewRunService 按任务引用里的地址造运行服务；取任务详情用的凭据与取消息的会话共用。
func NewRunService(b *Broker, rawURL string) (*RunService, error) {
	base, err := serviceURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("运行服务的地址不合法—— %w", err)
	}
	return &RunService{base: base, api: b.api, tok: b.tok}, nil
}

func (s *RunService) resolve(name string) string {
	return s.base.ResolveReference(&url.URL{Path: name}).String()
}

// UseJobCredentials 记下续租与上报结果用的地址与凭据：作业消息里 SystemVssConnection 端点的地址，与它授权参数里的
// 访问令牌（同官方客户端 JobDispatcher 的 GetRunServerAsync）。取到任务详情之后调用。
// 消息里没有这个端点、地址不合法或者没有访问令牌时带回 ErrBadJobMessage，原有的记下不变。
func (s *RunService) UseJobCredentials(msg *JobMessage) error {
	ep := msg.Resources.Endpoint(EndpointNameSystem)
	if ep == nil {
		return fmt.Errorf("%w：消息里没有 %s 端点", ErrBadJobMessage, EndpointNameSystem)
	}
	base, err := serviceURL(ep.URL)
	if err != nil {
		return fmt.Errorf("%w：%s 端点的地址不合法—— %v", ErrBadJobMessage, EndpointNameSystem, err)
	}
	cred := ep.Authorization.Parameters.getFold(resultsCredential)
	if cred == "" {
		return fmt.Errorf("%w：%s 端点没有访问令牌", ErrBadJobMessage, EndpointNameSystem)
	}
	s.jobBase, s.jobAuth = base, "Bearer "+cred
	return nil
}

// jobRequest 发出一次续租或上报结果：走作业端点的地址，带作业自己的凭据。
func (s *RunService) jobRequest(ctx context.Context, name string, body, out any) error {
	if s.jobBase == nil {
		return errNoJobCredentials
	}
	return s.api.call(ctx, http.MethodPost, s.jobBase.ResolveReference(&url.URL{Path: name}).String(), s.jobAuth, body, out)
}

// AcquireJob 取任务详情（GitHub 下发的作业消息）。404、409、422 分别带回 ErrJobNotFound、
// ErrJobAlreadyTaken、ErrJobUnprocessable；看不懂的消息带回 ErrBadJobMessage。
func (s *RunService) AcquireJob(ctx context.Context, req AcquireJobRequest) (*JobMessage, error) {
	tok, err := s.tok.Token(ctx)
	if err != nil {
		return nil, err
	}
	buf, err := s.api.callRaw(ctx, http.MethodPost, s.resolve("acquirejob"), "Bearer "+tok, req)
	if err != nil {
		return nil, s.classify(err)
	}
	// 应答读到了上限（4 MiB）说明消息过大、被截断了：同样算读不出来，但写明原因（不然只看得到「不是 JSON」）。
	if int64(len(buf)) >= s.api.maxBody {
		return nil, fmt.Errorf("%w：应答到了 %d 字节的上限，消息过大", ErrBadJobMessage, s.api.maxBody)
	}
	msg, err := DecodeJobMessage(buf)
	if err != nil {
		// 消息的形状（只有键名与类型）一起报出来：作业消息读不出来时，看得出是哪里与约定的写法不同
		return nil, fmt.Errorf("%w；消息的形状 %s", err, messageShape(buf))
	}
	return msg, nil
}

// RenewJob 给作业续租，返回这一回租到什么时候。要先调用 UseJobCredentials。
func (s *RunService) RenewJob(ctx context.Context, planID, jobID string) (time.Time, error) {
	var out struct {
		LockedUntil string `json:"lockedUntil"`
	}
	if err := s.jobRequest(ctx, "renewjob", map[string]string{"planId": planID, "jobId": jobID}, &out); err != nil {
		return time.Time{}, s.classify(err)
	}
	until, err := parseServiceTime(out.LockedUntil)
	if err != nil {
		return time.Time{}, fmt.Errorf("续租的应答里没有可认的时间—— %w", err)
	}
	return until, nil
}

// parseServiceTime 读运行服务给出的时刻：ISO 8601 的写法（小数部分有几位都认）；
// 结尾不带时区的按 UTC 算。
func parseServiceTime(text string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05", text)
}

// serviceTime 把一个时刻写成运行服务认的写法：UTC、小数部分固定七位（官方客户端发出的就是这种写法）。
func serviceTime(t time.Time) string {
	return t.UTC().Truncate(100 * time.Nanosecond).Format("2006-01-02T15:04:05.0000000Z")
}

// CompleteJob 上报作业结果一次。官方客户端对这一步最多试 5 次，重试见 CompleteJobRetry。要先调用 UseJobCredentials。
func (s *RunService) CompleteJob(ctx context.Context, req CompleteJobRequest) error {
	return s.classify(s.completeOnce(ctx, req))
}

// completeTries 与 completeRetryWait：上报作业结果一共试几次、两次之间等多久（与官方客户端相同）。
const (
	completeTries     = 5
	completeRetryWait = time.Second
	completeTimeout   = 30 * time.Second
)

// CompleteJobRetry 上报作业结果，服务端出错或网络不通时再试，一共至多 5 次。
// 它不用调用方的上下文：调用时作业多半已经结束或者被取消，那个上下文不能再用来发请求。
func (s *RunService) CompleteJobRetry(req CompleteJobRequest) error {
	var err error
	for tries := completeTries; tries > 0; tries-- {
		ctx, cancel := context.WithTimeout(context.Background(), completeTimeout)
		err = s.completeOnce(ctx, req)
		cancel()
		if err == nil || errors.Is(err, errNoJobCredentials) || !retryableRequest(err) {
			break
		}
		if tries > 1 {
			time.Sleep(completeRetryWait)
		}
	}
	return s.classify(err)
}

func (s *RunService) completeOnce(ctx context.Context, req CompleteJobRequest) error {
	return s.jobRequest(ctx, "completejob", req, nil)
}

// retryableRequest 判断一个失败的请求值不值得再试：网络不通、限流与服务端出错值得，其余不值得。
func retryableRequest(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status == http.StatusTooManyRequests || he.Status >= 500
	}
	var oe *OAuthError
	return !errors.As(err, &oe)
}

// classify 认出运行服务给的错误。它的应答体是 {"source":"actions-run-service","statusCode":404,"errorMessage":"…"}
// （字段名照官方客户端的 RunServiceError）；带了状态码就以它为准，没带就看应答的状态码。
func (s *RunService) classify(err error) error {
	if err == nil {
		return nil
	}
	var he *HTTPError
	if !errors.As(err, &he) {
		return err
	}
	status, detail := he.Status, ""
	var body struct {
		Source       string `json:"source"`
		StatusCode   int    `json:"statusCode"`
		Code         int    `json:"code"` // 另一种写法，也认
		ErrorMessage string `json:"errorMessage"`
		Message      string `json:"message"`
	}
	if json.Unmarshal([]byte(he.Message), &body) == nil && body.Source == "actions-run-service" {
		if body.StatusCode != 0 {
			status = body.StatusCode
		} else if body.Code != 0 {
			status = body.Code
		}
		if body.ErrorMessage != "" {
			detail = logx.Clip(body.ErrorMessage, 300)
		} else {
			detail = logx.Clip(body.Message, 300)
		}
	}
	switch status {
	case http.StatusNotFound:
		return fmt.Errorf("%w—— %s", ErrJobNotFound, detail)
	case http.StatusConflict:
		return fmt.Errorf("%w—— %s", ErrJobAlreadyTaken, detail)
	case http.StatusUnprocessableEntity:
		return fmt.Errorf("%w—— %s", ErrJobUnprocessable, detail)
	}
	return err
}
