// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 任务级凭据（协议 1.3）。
//
// 控制面在认领应答里下发按任务的短期凭据时，这个任务的任务级请求（进度、结果、失败、产物、作业日志、换明文、
// 模型 key、审批、任务树请求、源码直连换地址、续做取产物）都改用它；带任务编号的心跳、不带任务编号的心跳、
// 认领、续期始终用工位令牌。认领应答里没有凭据时，一切照旧用工位令牌。
//
// 凭据只放在进程内存里：进日志脱敏表，不写任务目录、日志、产物，不交给作业步骤（环境变量、回环接口的受限令牌）。
// 任务结束（上报了结果或失败、被取消、交还、丢弃本地状态）后从内存里清掉。
//
// 被拒绝时按这次请求用的是哪种令牌分开处理：
//   - 用工位令牌的请求收到 401：照旧（工位令牌失效，主循环清除身份、重新登记）；
//   - 用任务级凭据的请求收到 401 或 409：停下这个任务、丢弃本地状态、不再重试；不清除工位身份，也不重新登记。

// errCredentialRejected：任务级凭据被控制面拒绝，任务已停止。
var errCredentialRejected = errors.New("task credential rejected")

// credentialErr 给「用任务级凭据发出的请求」得到的错误做标记：guard 看到它就按凭据被拒处理，
// 而不是当成工位令牌失效或租约丢失。
type credentialErr struct{ error }

func (e credentialErr) Unwrap() error { return e.error }

// useCredential 记下认领应答里的任务级凭据（没有就是 nil），并把令牌登记进日志脱敏表。
func (r *run) useCredential(tc *protocol.TaskCredential) {
	if tc == nil || tc.Token == "" {
		return
	}
	r.credMu.Lock()
	defer r.credMu.Unlock()
	r.cred = tc
	r.credSeen = append(r.credSeen, tc.Token)
	r.deps.Log.Redactor().Add(tc.Token)
}

// rotateCredential：心跳应答里带了新的任务级凭据时换用新的。换新之前已经发出去的请求不受影响
// （旧的那张到它自己的到期时间之前仍然有效）。
func (r *run) rotateCredential(tc *protocol.TaskCredential) {
	if tc == nil || tc.Token == "" {
		return
	}
	r.credMu.Lock()
	defer r.credMu.Unlock()
	if r.cred != nil && r.cred.Token == tc.Token {
		return
	}
	r.cred = tc
	r.credSeen = append(r.credSeen, tc.Token)
	r.deps.Log.Redactor().Add(tc.Token)
	r.log.Info("task 换用新的任务级凭据", r.kv("expires_at", tc.ExpiresAt)...)
}

// forgetCredentials 在任务结束时把用过的任务级凭据从内存与脱敏表里清掉。
func (r *run) forgetCredentials() {
	r.credMu.Lock()
	defer r.credMu.Unlock()
	for _, tok := range r.credSeen {
		r.deps.Log.Redactor().Forget(tok)
	}
	r.cred, r.credSeen = nil, nil
}

// taskToken 返回任务级请求该用的令牌：有任务级凭据用它，没有用工位令牌。
func (r *run) taskToken() string {
	if tok := r.credentialToken(); tok != "" {
		return tok
	}
	return r.deps.Token()
}

// credentialToken 返回当前的任务级凭据；没有返回空串。
func (r *run) credentialToken() string {
	r.credMu.Lock()
	defer r.credMu.Unlock()
	if r.cred == nil {
		return ""
	}
	return r.cred.Token
}

// scoped 给一次任务级请求的错误打标记：这次请求用的是任务级凭据时，返回包着 credentialErr 的错误。
// 用的是工位令牌时原样返回，照旧处理。
func (r *run) scoped(err error) error {
	if err == nil || r.credentialToken() == "" {
		return err
	}
	return credentialErr{err}
}

// rejectCredential：用任务级凭据发出的请求被控制面拒绝（401 或 409）。只做一次：记日志、取消任务上下文
// （作业停下来，本地状态由收尾清理丢弃）。不清除工位身份，不重新登记，不再用这张凭据重试。
func (r *run) rejectCredential(cause error) error {
	if r.credRejected.CompareAndSwap(false, true) {
		r.log.Warn("task 的任务级凭据被控制面拒绝：停止这个任务、丢弃本地状态，不再重试",
			r.kv("status", peStatus(cause), "code", protocolCode(cause))...)
		r.cancel()
	}
	return errCredentialRejected
}

func peStatus(err error) int {
	var pe *protocol.ProtocolError
	if errors.As(err, &pe) && pe != nil {
		return pe.Status
	}
	return 0
}

// credentialRejectedResult 是凭据被拒之后的结论：任务已停止、没有上报（租约到期后由控制面回收）。
func (r *run) credentialRejectedResult() *Result {
	return &Result{
		TaskID: r.task.TaskID, Outcome: Unreported, Err: "任务级凭据被控制面拒绝，任务已停止", IsInfra: true,
		CredentialRejected: true, RanSteps: r.ranStep.Load(),
	}
}

// stepCountingBackend 包在隔离后端外面：执行器每启动一步，就记下「这个任务启动过作业步骤」。
// 隔离方式（进程、权限、系统调用过滤）都还是原来那个后端的，这里只多数一步。
type stepCountingBackend struct {
	isolation.Backend
	ran *atomic.Bool
}

func (b stepCountingBackend) Run(ctx context.Context, dir *isolation.TaskDir, spec isolation.RunSpec) (*isolation.RunResult, error) {
	b.ran.Store(true)
	return b.Backend.Run(ctx, dir, spec)
}
