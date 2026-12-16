// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// External 是宿主应用挂进来的外部执行器（--executor 类型=命令行）。
//
// 这是「随时在其他应用中集成」的接口：任何语言写的处理程序都行，只要遵守下面这套约定——
//
//	启动：  /bin/sh -c <命令行>，cwd = 一次性任务目录，整体上限 ExternalTimeout
//	输入：  标准输入是一份 JSON：{"task": {...认领到的任务...}, "lease": {...}, "grants": [{"label": "..."}]}
//	       （不含任何令牌；凭证经回环接口换，见下）
//	环境：  PATH/LANG/TERM/CI 基础变量 + OHPCD_TASK_ID / OHPCD_TASK_TYPE / OHPCD_TASK_DIR
//	       + OHPCD_TASK_API / OHPCD_TASK_TOKEN（本任务的回环接口与一次性令牌）
//	接口：  `ohpcd-runner tasktool report|secret|approval|llm-key …`（自动读上面的环境变量），
//	       或直接 HTTP：POST {OHPCD_TASK_API}/report|/secret|/approval|/llm-key，
//	       头 Authorization: Bearer {OHPCD_TASK_TOKEN}，体为 JSON
//	输出：  标准输出的最后一段 JSON 对象：{"result": {...}, "tests": {...}|null, "artifact_path": "相对任务目录", "cost": {...}}
//	退出码：0 = 成功（按上面的 JSON 上报结果）；3 = 基础设施失败（不计次）；其它 = 任务失败（信息 = stderr 尾部）
type External struct {
	taskType string
	command  string
	timeout  time.Duration
}

// NewExternal 按任务类型与命令行建一个外部执行器。timeout 是一次执行的整体上限（配置里的 --external-timeout）。
func NewExternal(taskType, command string, timeout time.Duration) *External {
	return &External{taskType: taskType, command: command, timeout: timeout}
}

func (e *External) Type() string { return e.taskType }

// FullTokenAccess 实现 FullTokenAccess：外部执行器的处理程序是工位应用自带的，回环令牌的权限与从前一样（完整）。
func (e *External) FullTokenAccess() bool { return true }

const (
	// ExitInfra：外部执行器用这个退出码声明「基础设施失败」。
	ExitInfra = 3
	extTail   = 2000
)

// taskInput 是喂给外部执行器的任务描述（不含令牌）。
type taskInput struct {
	Task   *protocol.ClaimedTask `json:"task"`
	Lease  *protocol.Lease       `json:"lease"`
	Grants []grantLabel          `json:"grants"`
}

type grantLabel struct {
	Label string `json:"label"`
}

type extOutcome struct {
	Result       map[string]any `json:"result"`
	Tests        *TestSummary   `json:"tests"`
	ArtifactPath string         `json:"artifact_path"`
	Cost         map[string]any `json:"cost"`
}

// lastJSON 取标准输出的最后一段顶层 JSON 对象：处理程序可以随意打印日志，只要最后吐出结果。
//
// 从后往前找 '{' 逐个试解析：第一个能解析、且后面不紧跟 '}' / ',' / ']'（说明它只是外层对象的一部分）
// 的就是答案。不数括号——字符串里的括号会让计数出错。
func lastJSON(text string) (map[string]any, bool) {
	for i := len(text) - 1; i >= 0; i-- {
		if text[i] != '{' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			continue
		}
		rest := strings.TrimLeft(text[i+int(dec.InputOffset()):], " \t\r\n")
		if len(rest) > 0 && (rest[0] == '}' || rest[0] == ',' || rest[0] == ']') {
			continue
		}
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		return m, true
	}
	return nil, false
}

func (e *External) Run(c *Context) (*Outcome, error) {
	shell := isolation.Shell()
	if shell == "" {
		return nil, Infra("没有 /bin/sh：这个平台起不了外部执行器")
	}
	grants := make([]grantLabel, 0, len(c.Task.CredentialsScope))
	for _, l := range c.Task.CredentialsScope {
		grants = append(grants, grantLabel{Label: l})
	}
	input, err := json.Marshal(taskInput{Task: c.Task, Lease: c.Lease, Grants: grants})
	if err != nil {
		return nil, Infra("任务描述序列化失败：" + err.Error())
	}
	env := append([]string(nil), c.Backend.BaseEnv()...)
	taskDir, _ := c.Dir.TaskPath(".") // 任务进程眼里的路径：沙箱里宿主路径不存在
	env = append(env,
		"OHPCD_TASK_ID="+c.Task.TaskID,
		"OHPCD_TASK_TYPE="+c.Task.Type,
		"OHPCD_TASK_DIR="+taskDir,
		"OHPCD_TASK_API="+c.TaskAPIURL,
		"OHPCD_TASK_TOKEN="+c.TaskAPIToken,
	)
	if c.ResumeFile != "" {
		// 续做（协议 1.1）：上一次的进度在任务目录的 .ohpcd-resume/resume.json 里；不是续做的任务不带这两个变量
		env = append(env, "OHPCD_RESUME_FILE="+c.ResumeFile, "OHPCD_RESUME_KIND="+c.ResumeKind)
	}
	c.Log.Info("外部执行器启动", "type", e.taskType)
	// 宿主通道里外部执行器只有一步（名称用任务类型）；处理程序的环境里有完整的任务接口令牌，输出里要换成 ***
	liveStarted(c, 1, e.taskType)
	tap := newLiveTap(c.Live, 1, newMasker(c.TaskAPIToken))
	r, err := c.Backend.Run(c.Ctx, c.Dir, isolation.RunSpec{
		Command: []string{shell, "-c", e.command}, Env: env, Timeout: e.timeout, Stdin: input, Output: tap,
		// 外部执行器的处理程序不是作业步骤，而且它本来就拿到完整的工位令牌（见 FullTokenAccess）：不给它装系统调用过滤
		NoSeal: true,
	})
	tap.release()
	if err != nil {
		liveFinished(c, 1, e.taskType, "failure")
		return nil, Infra("外部执行器启动失败：" + err.Error())
	}
	conclusion := "success"
	switch {
	case r.Aborted:
		conclusion = "cancelled"
	case r.TimedOut:
		conclusion = "timed_out"
	case r.Code != 0:
		conclusion = "failure"
	}
	liveFinished(c, 1, e.taskType, conclusion)
	if r.Aborted {
		return nil, c.Ctx.Err()
	}
	so, se := string(r.Stdout), string(r.Stderr)
	tail := logx.Tail(se, extTail) // 进审计的是尾部：处理程序的报错在最后几行
	if r.TimedOut {
		return nil, &Failure{Msg: fmt.Sprintf("外部执行器超时（上限 %s）", e.timeout), Detail: map[string]any{"stderr_tail": tail}}
	}
	if r.Code == ExitInfra {
		return nil, Infra("外部执行器报告基础设施失败：" + firstLine(se))
	}
	if r.Code != 0 {
		how := fmt.Sprintf("exit %d", r.Code)
		if r.Code < 0 && r.Signal != "" {
			how = "signal " + r.Signal
		}
		return nil, &Failure{Msg: fmt.Sprintf("外部执行器失败（%s）：%s", how, firstLine(se)), Detail: map[string]any{"stderr_tail": tail}}
	}
	// 进程正常结束了，但交回的结果不合约定：这一步按失败记
	badResult := func(err error) (*Outcome, error) {
		liveFinished(c, 1, e.taskType, "failure")
		return nil, err
	}
	m, ok := lastJSON(so)
	if !ok {
		return badResult(Fail("外部执行器没有在标准输出末尾给出结果 JSON"))
	}
	raw, _ := json.Marshal(m)
	var out extOutcome
	if err := json.Unmarshal(raw, &out); err != nil {
		return badResult(Fail("外部执行器的结果 JSON 不合约定：" + err.Error()))
	}
	if out.Result == nil {
		return badResult(Fail("外部执行器的结果 JSON 缺少 result 对象"))
	}
	cost := out.Cost
	if cost == nil {
		cost = map[string]any{"token_in": 0, "token_out": 0, "money": 0}
	}
	return &Outcome{Result: out.Result, Tests: out.Tests, ArtifactPath: safeArtifactPath(out.ArtifactPath), Cost: cost}, nil
}

// safeArtifactPath 只接受相对路径（产物必须落在任务目录里）；绝对路径 / 越界当作没有产物。
func safeArtifactPath(p string) string {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "..") {
		return ""
	}
	return p
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "（stderr 为空）"
	}
	return logx.Clip(s, 300)
}

var _ Executor = (*External)(nil)
