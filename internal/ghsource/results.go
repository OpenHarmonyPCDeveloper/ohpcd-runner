// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 结果服务（results service）：一个作业的步骤状态与日志交到这里，GitHub 页面上看到的就是这些。
// 地址在任务消息的变量 system.github.results_endpoint 里，凭据是任务消息里 SystemVssConnection 端点的访问令牌
// （与运行服务用的不是同一份）。做法对照官方客户端 2.339.0 的 ResultsHttpClient、JobServerQueue 与 Logging。
//
// 这个服务的线上写法与运行服务、取消息服务不同：字段名是下划线写法，状态与结论发数字。官方客户端给这些类型
// 挂的是 SnakeCaseNamingStrategy，发请求用的又是普通的 JSON 格式器（不转字段名、枚举写成整数）。

// ErrResultsRejected：结果服务收下了请求，但应答里 ok 不为真。
var ErrResultsRejected = errors.New("结果服务没有接受这次上报")

const (
	// ResultsVariable 是任务消息里放着结果服务地址的变量。
	ResultsVariable = "system.github.results_endpoint"
	// resultsCredential 是 SystemVssConnection 端点的授权参数里放访问令牌的键。
	resultsCredential = "AccessToken"
)

// 结果服务里一步的状态与结论（官方客户端的枚举，线上发数字）。
const (
	resultStatusUnknown    = 0
	resultStatusInProgress = 3
	resultStatusPending    = 5
	resultStatusCompleted  = 6

	resultConclusionUnknown   = 0
	resultConclusionSuccess   = 2
	resultConclusionFailure   = 3
	resultConclusionCancelled = 4
	resultConclusionSkipped   = 7
)

const (
	resultsReceiver = "twirp/results.services.receiver.Receiver/"
	// 结果服务的各个接口（路径接在服务地址之后，接的规则与运行服务相同）。
	pathStepLogURL  = resultsReceiver + "GetStepLogsSignedBlobURL"
	pathJobLogURL   = resultsReceiver + "GetJobLogsSignedBlobURL"
	pathStepLogDone = resultsReceiver + "CreateStepLogsMetadata"
	pathJobLogDone  = resultsReceiver + "CreateJobLogsMetadata"
	pathStepsUpdate = "twirp/github.actions.results.api.v1.WorkflowStepUpdateService/WorkflowStepsUpdate"

	// resultsTimeout 是一次结果服务请求的上限（官方客户端的网络超时是 30 秒）。
	resultsTimeout = 30 * time.Second
	// resultsTries 是接口请求在服务端出错、限流、网络不通时一共试几次；blobTries 是上传日志块时一共试几次
	// （官方客户端给块存储的重试是 3 次）。
	resultsTries = 3
	blobTries    = 4
)

// resultsRetryWait 是结果服务的请求两次尝试之间等多久。
var resultsRetryWait = time.Second

// ResultStep 是结果服务里的一步。
type ResultStep struct {
	ExternalID string `json:"external_id"`
	Number     int    `json:"number"`
	Name       string `json:"name"`
	Status     int    `json:"status"`
	// StartedAt、CompletedAt 用 resultsTime 写；没开始、没结束的不带。
	StartedAt   string `json:"started_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	Conclusion  int    `json:"conclusion"`
}

type stepsUpdateRequest struct {
	WorkflowRunBackendID    string       `json:"workflow_run_backend_id"`
	WorkflowJobRunBackendID string       `json:"workflow_job_run_backend_id"`
	ChangeOrder             int          `json:"change_order"`
	Steps                   []ResultStep `json:"steps"`
}

type signedURLRequest struct {
	WorkflowJobRunBackendID string `json:"workflow_job_run_backend_id"`
	WorkflowRunBackendID    string `json:"workflow_run_backend_id"`
	StepBackendID           string `json:"step_backend_id,omitempty"`
}

type signedURLResponse struct {
	LogsURL         string `json:"logs_url"`
	BlobStorageType string `json:"blob_storage_type"`
}

type logMetadata struct {
	WorkflowRunBackendID    string `json:"workflow_run_backend_id"`
	WorkflowJobRunBackendID string `json:"workflow_job_run_backend_id"`
	StepBackendID           string `json:"step_backend_id,omitempty"`
	UploadedAt              string `json:"uploaded_at"`
	LineCount               int64  `json:"line_count"`
}

// Results 是一个作业的结果服务。
type Results struct {
	api   *api
	base  *url.URL
	auth  string // 访问令牌（任务消息里 SystemVssConnection 端点的）
	plan  string
	jobID string
}

// Results 按作业消息给出这个作业的结果服务。作业消息里没有结果服务的地址、或者没有访问它的凭据时返回 (nil, nil)：
// 这个作业没有结果服务，步骤状态与日志没有地方可报。
func (r *JobRun) Results() (*Results, error) {
	msg := r.Message
	ep := msg.Resources.Endpoint(EndpointNameSystem)
	cred := ""
	if ep != nil {
		cred = ep.Authorization.Parameters.getFold(resultsCredential)
	}
	addr := msg.variable(ResultsVariable)
	if addr == "" || cred == "" {
		return nil, nil
	}
	base, err := serviceURL(addr)
	if err != nil {
		return nil, fmt.Errorf("结果服务的地址不合法—— %w", err)
	}
	out := &Results{api: r.Service.api, base: base, plan: msg.Plan.PlanID, jobID: msg.JobID}
	out.auth = cred
	return out, nil
}

func (r *Results) resolve(path string) string {
	return r.base.ResolveReference(&url.URL{Path: path}).String()
}

// getFold 按名字取一个授权参数（不分大小写）；没有返回空串。
func (m mapping) getFold(name string) string {
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// resultsTime 把一个时刻写成结果服务认的写法：UTC、小数部分三位（官方客户端是 yyyy-MM-dd'T'HH:mm:ss.fffK）。
func resultsTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// UpdateSteps 上报步骤状态：steps 是这个作业到此刻为止的全部步骤，一次全带上；changeOrder 是这次上报的序号，
// 每次加一。应答里 ok 不为真时带回 ErrResultsRejected。
func (r *Results) UpdateSteps(ctx context.Context, steps []ResultStep, changeOrder int) error {
	var out struct {
		OK bool `json:"ok"`
	}
	err := r.call(ctx, pathStepsUpdate, stepsUpdateRequest{
		WorkflowRunBackendID: r.plan, WorkflowJobRunBackendID: r.jobID, ChangeOrder: changeOrder, Steps: steps,
	}, &out)
	if err != nil {
		return err
	}
	if !out.OK {
		return fmt.Errorf("%w（WorkflowStepsUpdate）", ErrResultsRejected)
	}
	return nil
}

// logTarget 取一份日志的上传位置。stepID 为空是整个作业的日志。
func (r *Results) logTarget(ctx context.Context, stepID string) (*logTarget, error) {
	path := pathJobLogURL
	if stepID != "" {
		path = pathStepLogURL
	}
	var out signedURLResponse
	if err := r.call(ctx, path, signedURLRequest{
		WorkflowJobRunBackendID: r.jobID, WorkflowRunBackendID: r.plan, StepBackendID: stepID,
	}, &out); err != nil {
		return nil, err
	}
	u, err := uploadURL(out.LogsURL)
	if err != nil {
		return nil, fmt.Errorf("结果服务给的上传地址不能用—— %w", err)
	}
	return &logTarget{url: u.String(), azure: out.BlobStorageType == "BLOB_STORAGE_TYPE_AZURE"}, nil
}

// stepLogDone 登记一步的日志传完了；lines 是这一步日志到此刻的行数。
func (r *Results) stepLogDone(ctx context.Context, stepID string, lines int64) error {
	return r.logDone(ctx, pathStepLogDone, logMetadata{
		WorkflowRunBackendID: r.plan, WorkflowJobRunBackendID: r.jobID, StepBackendID: stepID,
		UploadedAt: resultsTime(time.Now()), LineCount: lines,
	})
}

// jobLogDone 登记整个作业的日志传完了；lines 是整份日志的行数。
func (r *Results) jobLogDone(ctx context.Context, lines int64) error {
	return r.logDone(ctx, pathJobLogDone, logMetadata{
		WorkflowRunBackendID: r.plan, WorkflowJobRunBackendID: r.jobID,
		UploadedAt: resultsTime(time.Now()), LineCount: lines,
	})
}

func (r *Results) logDone(ctx context.Context, path string, meta logMetadata) error {
	var out struct {
		OK bool `json:"ok"`
	}
	if err := r.call(ctx, path, meta, &out); err != nil {
		return err
	}
	if !out.OK {
		return fmt.Errorf("%w（%s）", ErrResultsRejected, path[strings.LastIndex(path, "/")+1:])
	}
	return nil
}

// call 发一个结果服务的请求，应答的 JSON 读进 out。服务端出错、限流、网络不通时再试，一共至多 resultsTries 次。
func (r *Results) call(ctx context.Context, path string, req any, out any) error {
	target := r.resolve(path)
	var err error
	for tries := resultsTries; tries > 0; tries-- {
		tctx, cancel := context.WithTimeout(ctx, resultsTimeout)
		var buf []byte
		buf, err = r.api.callRaw(tctx, http.MethodPost, target, "Bearer "+r.auth, req)
		cancel()
		if err == nil {
			if out != nil && len(bytes.TrimSpace(buf)) > 0 {
				if err = json.Unmarshal(buf, out); err != nil {
					return fmt.Errorf("看不懂结果服务的应答（%s）—— %w", path, err)
				}
			}
			return nil
		}
		if ctx.Err() != nil || tries == 1 || !retryableRequest(err) {
			return err
		}
		if err := pause(ctx, resultsRetryWait); err != nil {
			return err
		}
	}
	return err
}

// logTarget 是一份日志的上传位置。地址自带凭据（在查询串里）：发到这里的请求不带 Authorization，地址也不写进任何记录。
type logTarget struct {
	url   string
	azure bool // blob_storage_type 是 BLOB_STORAGE_TYPE_AZURE
}

// uploadBlock 上传一块日志。first 说明这是不是这份日志的第一块，finalize 说明是不是最后一块（同官方客户端的
// UploadLogFile）：只有一块时整块直接上传；分几块时第一块先建一个空的追加块存储、再追加内容，之后每块追加一次，
// 最后一块追加之后封口。
func (r *Results) uploadBlock(ctx context.Context, t *logTarget, data []byte, first, finalize bool) error {
	text := map[string]string{"Content-Type": "text/plain"}
	if first && finalize {
		if t.azure {
			text["x-ms-blob-type"] = "BlockBlob"
		}
		return r.put(ctx, t.url, data, text)
	}
	if first {
		create := map[string]string{"Content-Type": "text/plain"}
		if t.azure {
			create["x-ms-blob-type"] = "AppendBlob"
		}
		if err := r.put(ctx, t.url, nil, create); err != nil {
			return err
		}
		return r.put(ctx, withParam(t.url, "comp", "appendblock"), data, text)
	}
	target := withParam(t.url, "comp", "appendblock")
	if finalize {
		target = withParam(target, "seal", "true")
		if t.azure {
			text["x-ms-blob-sealed"] = "true"
		}
	}
	return r.put(ctx, target, data, text)
}

// put 把 body 用 PUT 发到日志的上传地址；网络不通、限流、服务端出错时再试，一共至多 blobTries 次。
func (r *Results) put(ctx context.Context, target string, body []byte, header map[string]string) error {
	u, err := uploadURL(target)
	if err != nil {
		return err
	}
	op := http.MethodPut + " " + u.Path
	var last error
	for tries := blobTries; tries > 0; tries-- {
		if last = r.putOnce(ctx, u.String(), body, header, op); last == nil {
			return nil
		}
		if ctx.Err() != nil || tries == 1 || !retryableRequest(last) {
			return last
		}
		if err := pause(ctx, resultsRetryWait); err != nil {
			return err
		}
	}
	return last
}

func (r *Results) putOnce(ctx context.Context, target string, body []byte, header map[string]string, op string) error {
	tctx, cancel := context.WithTimeout(ctx, resultsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodPut, target, bytes.NewReader(body))
	if err != nil {
		return errors.New("上传地址不合法")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := r.api.client.Do(req)
	if err != nil {
		if tctx.Err() != nil {
			return tctx.Err()
		}
		// 错误里原样带着地址，地址的查询串里有凭据：只留下底层的那句说明，再过一遍打码。
		return fmt.Errorf("上传日志没有成功（%s）—— %s", op, r.api.scrub(netMessage(err)))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{Status: resp.StatusCode, Op: op}
	}
	return nil
}

// netMessage 是网络错误的说明里去掉地址之后剩下的那一句。
func netMessage(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return err.Error()
}

// uploadURL 检查结果服务给的上传地址：https（本机回环地址可以是 http，测试用），不带用户名密码与片段。
func uploadURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("上传地址不能用")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) {
		return nil, errors.New("上传地址不是 https")
	}
	return u, nil
}

// withParam 给上传地址加一个查询参数。原来的查询串原样保留（官方客户端也是直接在地址后面接 &comp=…）。
func withParam(raw, key, value string) string {
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return raw + sep + key + "=" + value
}

// newStepID 造一步在结果服务里的编号：随机的 UUID，写成小写、带连字符（同官方客户端的 Guid）。
func newStepID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	out := make([]byte, 36)
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:], b[10:16])
	return string(out), nil
}

// resultConclusion 把执行器的步骤结论换成结果服务的数字。
func resultConclusion(conclusion string) int {
	switch conclusion {
	case "success":
		return resultConclusionSuccess
	case "skipped":
		return resultConclusionSkipped
	case "cancelled":
		return resultConclusionCancelled
	default: // failure、timed_out
		return resultConclusionFailure
	}
}

// jobConclusion 把结果服务的数字结论换回上报作业结果时用的写法。
func jobConclusion(c int) JobConclusion {
	switch c {
	case resultConclusionSuccess:
		return ConclusionSucceeded
	case resultConclusionSkipped:
		return ConclusionSkipped
	case resultConclusionCancelled:
		return ConclusionCanceled
	default:
		return ConclusionFailed
	}
}
