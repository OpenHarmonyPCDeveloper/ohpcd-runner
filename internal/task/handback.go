// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package task

// 交还工位与任务树接口（协议 1.1，PROTOCOL §3.16–3.19、§3.22）。
//
// 作业（ci.job 的步骤，或外部执行器的处理程序）经回环任务接口发出委派 / 向人提问 / 申请审批 / 交还工位：请求体
// 原样转给控制面，控制面的应答（data，或者被拒绝时的 error）原样带回去，Runner 不改写。
//
// 其中「向人提问」「交还工位」一经成功，租约就从这一刻起不在工位手里；「申请审批」的应答是 open、auto_rejected，
// 或者 state 不认识、缺失时也一样——只有 not_required 不交还。Runner 把任务标记为已交还：当前这一步跑完后不再执行
// 后面的步骤，不发 /result、/fail，释放并发占用，清理工作目录。
// 委派成功也不交还——父任务继续执行，可以连续委派多个，最后再交还。

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// markHanded 记下「租约已经交还控制面」，只生效一次。此后这个任务的 409 不再按租约丢失处理，
// 回环接口与一切回写也一律停手。
func (r *run) markHanded(why string) bool {
	if !r.handedFlag.CompareAndSwap(false, true) {
		return false
	}
	r.handWhy.Store(why)
	return true
}

// handBack：租约已经交还控制面（协议 1.1）。除了 markHanded，还做三件事：关上交给执行器的通道
// （ci.job 跑完当前这一步就不再往下走）、停止任务心跳、给当前这一步一个收尾的宽限期——交还之后工位的
// 并发占用应当尽快释放，执行器迟迟不结束就强制停止（同取消的宽限期）。
func (r *run) handBack(why string) {
	if !r.markHanded(why) {
		return
	}
	r.log.Info("task 已交还控制面：当前这一步跑完后停止，不再回写结果", r.kv("why", why)...)
	r.stopHeartbeats()
	close(r.handed)
	grace := r.deps.HandBackGrace
	if grace <= 0 {
		grace = r.deps.CancelGrace
	}
	if grace <= 0 {
		grace = defaultCancelGrace
	}
	r.graceMu.Lock()
	defer r.graceMu.Unlock()
	if r.graceOver {
		return // 执行器已经返回：不必再计时
	}
	time.AfterFunc(grace, r.forceStop)
}

// finishHandedBack 是已交还的任务的收场：停心跳、清工作目录。不发 /result、/fail，也不发最后一次进度——
// 租约已经不在工位手里，发了也是 409。并发占用由调用方（主循环）在本函数返回之后释放。
func (r *run) finishHandedBack() *Result {
	r.endCancelGrace() // 执行器已经返回：交还后的宽限期到此为止
	r.stopHeartbeats()
	cleaned := r.cleanup()
	r.running.Store(false)
	why, _ := r.handWhy.Load().(string)
	extra := r.kv("why", why, "cleaned", cleaned)
	if r.cleanErr != "" {
		// 没能清掉任务目录：这里不发进度，原因只记在日志里
		extra = append(extra, "clean_error", r.cleanErr)
	}
	// 目录交给 Runner 之后由它隔一段时间再清；清掉之前工位不接新任务
	msg := "task 已交还控制面，本地已清理"
	if !cleaned {
		msg = "task 已交还控制面，任务目录没能清掉：交给 Runner 稍后再清，清掉之前工位不接新任务"
	}
	r.log.Info(msg, extra...)
	return &Result{TaskID: r.task.TaskID, Outcome: HandedBack, HandBack: why}
}

// taskAPIKinds 返回认领应答允许作业经回环任务接口调用的任务树请求种类（task.protocol.task_api，协议 1.1）。
// 没有 task.protocol——或者它写坏了——返回 nil：作业拿不到接口地址与令牌，行为与 1.0 完全一样。
// 只放行认得下的种类；secret / approval / llm-key 不是任务树请求，永远不会经这张表放行。
func (r *run) taskAPIKinds() []string {
	p := r.task.Protocol
	if p == nil || p.Problem() != nil {
		return nil
	}
	var kinds []string
	for _, k := range p.TaskAPI {
		if protocol.IsTreeAPIKind(k) {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

// resolvePendingConflict 在一次任务树请求结束之后调用。这次请求没有让租约交还，而它在途的时候别的调用
// （进度、换明文、心跳）吃到过 409——那个 409 不是这次请求造成的，是真的租约丢失。
// 还有别的请求在途中时不下结论，由最后返回的那一次来定。
func (r *run) resolvePendingConflict() bool {
	if r.handedFlag.Load() || r.handPending.Load() > 0 {
		return false
	}
	if r.conflictPending.Swap(false) {
		if r.credentialToken() != "" {
			// 在途期间吃到 409 的那些请求用的也是任务级凭据：控制面拒的是它（协议 1.3），按凭据被拒处理
			r.rejectCredential(fmt.Errorf("%w（任务树请求在途期间别的请求收到 409）", errLeaseLost))
			return true
		}
		r.lose(errLeaseLost)
		return true
	}
	return false
}

// relayedError 是控制面对任务树接口那次请求的拒绝，原样带回作业：status 是控制面的 HTTP 状态，
// raw 是它的 error 对象（委派被拒时的 delegation_id 与 rule_check 都在里面）。回环接口按原样的状态码回应答。
type relayedError struct {
	status int
	raw    json.RawMessage
	err    error
}

func (e *relayedError) Error() string { return e.err.Error() }
func (e *relayedError) Unwrap() error { return e.err }

// handleTree 是回环任务接口里任务树请求（delegate / ask / request-approval / return）的后端：请求体原样转给
// 控制面，应答的 data 原样带回；控制面拒绝时带上 *relayedError（状态码与 error 对象都是控制面的）。
// 申请审批被拒绝（422 入参不合法、409 not_in_tree）同样原样带回：租约还在工位手里，作业可以据此分支。
func (r *run) handleTree(kind string, body []byte) (any, error) {
	if r.handedFlag.Load() {
		// 已经交还过了：租约不在手里，再发也是 409
		return nil, errHandedBack
	}
	if !json.Valid(body) {
		return nil, executor.Fail(logx.Clip(kind, 32) + " 的请求体不是合法的 JSON")
	}
	send := r.deps.Client.Delegate
	switch kind {
	case protocol.TreeAPIAsk:
		send = r.deps.Client.Ask
	case protocol.TreeAPIReturn:
		send = r.deps.Client.Return
	case protocol.TreeAPIRequestApproval:
		send = r.deps.Client.RequestApprovalRaw
	}
	// 从这里到下面减掉「在途」计数为止，别的调用吃到 409 都先记下、不下结论（见 guard）
	r.handPending.Add(1)
	data, err := send(r.abort, r.taskToken(), r.task.TaskID, r.lease.FencingToken, body)
	err = r.scoped(err)
	if err == nil {
		// 先按应答判断这次请求有没有把租约交还，判断完再减「在途」计数。
		// 反过来的话，减完计数到标记交还之间有一个窗口：这期间别处（心跳、进度）的 409 看到「没有请求在途、
		// 也没有交还」，会把它记成租约丢失——其实租约是这次请求自己交回去的，那个 409 是交还的正常结果。
		// 标记交还不看「在途」计数，所以放在计数里做不会自己等自己。
		r.handBackFromReply(kind, data)
	}
	r.handPending.Add(-1)
	err = r.guardTree(err)
	if r.resolvePendingConflict() {
		if r.credRejected.Load() {
			return nil, errCredentialRejected
		}
		return nil, errLeaseLost
	}
	if err != nil {
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) || errors.Is(err, errHandedBack) || errors.Is(err, errCredentialRejected) {
			return nil, err
		}
		var rej *protocol.RejectedError
		switch {
		case errors.As(err, &rej):
			// 控制面拒绝了这次请求（委派被拒、交还时没有未结束的委派……）：租约还在手里，作业可以据此分支。
			// 原样带回，不改写
			err = &relayedError{status: rej.Status, raw: rej.ErrorJSON(), err: rej}
		case protocol.IsTransport(err):
			err = executor.Infra("控制面不可达，请求没有完成：" + errMessage(err))
		}
		return nil, err
	}
	return data, nil
}

// treeStateUnknown 是成功应答里的 state 不认识、缺失或解不出来时，交还原因里的标记（ask:unknown、request-approval:unknown）。
const treeStateUnknown = "unknown"

// treeReply 是任务树接口的成功应答里，判断是否交还用得上的部分。
type treeReply struct {
	State      string `json:"state"`
	TaskStatus string `json:"task_status"`
}

// parseTreeReply 解出成功应答里的 state 与 task_status。解不动（不是 JSON 对象、是 null、是空的）时两样都是空串，
// 交给 handBackReasonOf 按不认识的 state 处理。
func parseTreeReply(data json.RawMessage) treeReply {
	var reply treeReply
	if len(data) == 0 || json.Unmarshal(data, &reply) != nil {
		return treeReply{}
	}
	return reply
}

// handBackReason 看任务树接口的成功应答，判断租约是不是就此交还了控制面（PROTOCOL §3.17–3.19）。空串 = 没有交还。
// 回环任务接口与执行器接口都经 handBackFromReply 调它，判定只有这一份。
func handBackReason(kind string, data json.RawMessage) string {
	reply := parseTreeReply(data)
	return handBackReasonOf(kind, reply.State, reply.TaskStatus)
}

// handBackReasonOf 是判断本身：输入解出来的 state 与 task_status，返回交还的原因（空串 = 没有交还）。
//
// 判断偏保守——需要人回答或批准的这一关，宁可停下也不放行：应答里有不认识的 state（将来的控制面可能加新的取值）、
// 没有带 state、甚至解不出来，一律按已交还处理，作业不会把它们当成「可以继续」。
//
//   - ask：成功即交还，没有一种「提问成功了但作业可以继续」的情况。state 为 open（等人回答）或
//     auto_rejected（疑似提示词注入，任务已终结）时原因是 ask:<state>；别的取值、缺失的 state 是 ask:unknown
//   - request-approval（PROTOCOL §3.18）：只有 state 为 not_required（不需要批准）时不交还，作业继续；open、
//     auto_rejected 以及任何不认识或缺失的 state 都按已交还处理，原因是 request-approval:<state> 或 request-approval:unknown
//   - return：成功即交还（应答的 task_status 是 waiting_children）；别的取值也按交还处理——PROTOCOL §3.19 写明应答 200 租约就此结束
//   - delegate：不交还，父任务继续执行
func handBackReasonOf(kind, state, taskStatus string) string {
	known := state == protocol.TreeStateOpen || state == protocol.TreeStateAutoRejected
	switch kind {
	case protocol.TreeAPIAsk:
		if known {
			return kind + ":" + state
		}
		return kind + ":" + treeStateUnknown
	case protocol.TreeAPIRequestApproval:
		if state == protocol.TreeStateNotRequired {
			return ""
		}
		if known {
			return kind + ":" + state
		}
		return kind + ":" + treeStateUnknown
	case protocol.TreeAPIReturn:
		if taskStatus == "" {
			taskStatus = protocol.StatusWaitingChildren
		}
		return kind + ":" + taskStatus
	}
	return ""
}

// handBackFromReply：任务树接口这次请求成功了，按应答（data 的原文）判断租约是不是就此交还；是就标记为已交还
// （见 handBack）。回环任务接口（handleTree）与执行器接口（requestApproval）都经它。返回交还的原因，空串 = 没有交还。
// 应答里有不认识或缺失的 state 时另记一条日志，把原值留下来便于排查。
func (r *run) handBackFromReply(kind string, data json.RawMessage) string {
	why := handBackReason(kind, data)
	if why == "" {
		return ""
	}
	if strings.HasSuffix(why, ":"+treeStateUnknown) {
		reply := parseTreeReply(data)
		r.log.Warn("task 任务树接口的应答里有不认识或缺失的 state，按已交还处理",
			r.kv("kind", kind, "state", logx.Clip(reply.State, 64), "task_status", logx.Clip(reply.TaskStatus, 64))...)
	}
	r.handBack(why)
	return why
}

// requestApproval 申请审批（协议 1.1，PROTOCOL §3.18）。与 AskApproval（1.0，工位不释放）是两件事。
// 判定与作业经回环任务接口调用时是同一份（handBackReasonOf）：
//
//   - open：需要人批准，任务转入 waiting_answer，租约就此交还——返回 ErrHandedBack，作业必须停下；
//     批准后任务重新排队、被认领后续做（认领应答带 resume，answer.status 为 approved）
//   - auto_rejected：文本疑似提示词注入，任务已终结——同样停下
//   - 不认识或缺失的 state：同样停下（宁可停，不可放行），返回 ErrHandedBack
//   - not_required：不需要批准，返回 nil，作业继续
func (r *run) requestApproval(req protocol.RequestApprovalBody) (*protocol.RequestApprovalReply, error) {
	if r.handedFlag.Load() {
		return nil, errHandedBack
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, executor.Infra("申请审批的请求体序列化失败：" + errMessage(err))
	}
	// 请求体与应答都用原文：应答怎么解、怎么判断交还，与回环任务接口那一条路完全一样（在途计数的做法也相同）
	r.handPending.Add(1)
	data, err := r.deps.Client.RequestApprovalRaw(r.abort, r.taskToken(), r.task.TaskID, r.lease.FencingToken, body)
	err = r.scoped(err)
	if err == nil {
		r.handBackFromReply(protocol.TreeAPIRequestApproval, data)
	}
	r.handPending.Add(-1)
	err = r.guardTree(err)
	if err != nil {
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) || errors.Is(err, errHandedBack) || errors.Is(err, errCredentialRejected) {
			return nil, err
		}
		var pe *protocol.ProtocolError
		if errors.As(err, &pe) {
			// 控制面拒绝了这次申请（入参不合法之类）：租约还在手里，是任务自己的失败
			return nil, executor.Fail(fmt.Sprintf("申请审批被拒：%s %s", pe.Code, pe.Message))
		}
		return nil, executor.Infra("申请审批失败：" + errMessage(err))
	}
	// 应答解不动也不算错：state 留空，按不认识的 state 处理（见 handBackReasonOf）
	var reply protocol.RequestApprovalReply
	_ = json.Unmarshal(data, &reply)
	if r.handBackFromReply(protocol.TreeAPIRequestApproval, data) != "" {
		return &reply, errHandedBack
	}
	if r.resolvePendingConflict() {
		if r.credRejected.Load() {
			return nil, errCredentialRejected
		}
		return nil, errLeaseLost
	}
	return &reply, nil
}
