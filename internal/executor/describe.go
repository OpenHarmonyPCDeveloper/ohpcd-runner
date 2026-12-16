// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
)

// DescribeTask 从任务载荷里取任务开始时就知道的信息：宿主通道的第一条记录与 task_started 事件用它。
//
// 只读载荷，不求任何表达式——步骤的显示名取原文，没写 name 的用缺省名（与作业运行时显示名可能差一点：带表达式的名字
// 运行时才求出来）。载荷解不开，或者这类任务没有作业结构时，返回的 Info 里只有来源与任务类型。
// source 是这个任务的来源（transcript.SourceControlPlane 或 SourceGitHub）；能打开的运行地址由调用方给出（runURL，没有就传空）。
func DescribeTask(source, taskType string, payload map[string]any, runURL string) transcript.Info {
	info := transcript.Info{Source: source, TaskType: taskType, RunURL: runURL}
	switch taskType {
	case config.CIActions:
		job, err := parseActionsJob(payload)
		if err != nil {
			return info
		}
		info.JobName = job.name
		if job.source != nil {
			info.Repository, info.Ref, info.SHA = job.source.repository, job.source.ref, job.source.sha
		}
		if g, ok := job.context["github"].(map[string]any); ok {
			info.RunID = text(g["run_id"])
			info.RunNumber = number(g["run_number"])
			info.RunAttempt = number(g["run_attempt"])
			info.EventName = text(g["event_name"])
			if v := text(g["workflow"]); v != "" {
				info.Workflow = v
			}
			if v := text(g["repository"]); v != "" {
				info.Repository = v
			}
			if v := text(g["ref"]); v != "" {
				info.Ref = v
			}
			if v := text(g["sha"]); v != "" {
				info.SHA = v
			}
		}
		// 步骤清单与作业日志的编号相同：0 是 Set up job，1 起是工作流里的步骤，最后一个是 Complete job
		info.Steps = make([]transcript.Step, 0, len(job.steps)+2)
		info.Steps = append(info.Steps, transcript.Step{Index: 0, Name: jobLogSetup})
		for i, st := range job.steps {
			name := st.name
			if name == "" {
				name = st.defaultName
			}
			info.Steps = append(info.Steps, transcript.Step{Index: i + 1, Name: clipRunes(name, 300)})
		}
		info.Steps = append(info.Steps, transcript.Step{Index: len(job.steps) + 1, Name: jobLogComplete})
	case config.CIJob:
		// ci.job 只有真实的步骤，从 1 起编号（与它的进度上报相同）；没写 name 的用执行器的缺省名 step-<序号>
		job, _ := payload["job"].(map[string]any)
		if steps, ok := job["steps"].([]any); ok {
			for i, v := range steps {
				m, _ := v.(map[string]any)
				name := strings.TrimSpace(text(m["name"]))
				if name == "" {
					name = fmt.Sprintf("step-%d", i+1)
				}
				info.Steps = append(info.Steps, transcript.Step{Index: i + 1, Name: clipRunes(name, 300)})
			}
		}
	}
	return info
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

func number(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}
