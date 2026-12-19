// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package protocol

// 协议 1.4：工位级心跳里的 runner_version 与 cleaning。

import (
	"encoding/json"
	"strings"
	"testing"
)

func heartbeatJSON(t *testing.T, b HeartbeatBody) map[string]any {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("心跳体不是 JSON 对象：%v（%s）", err, raw)
	}
	return m
}

// 工位级心跳（不带任务号）带上 1.4 的两个字段：runner_version 是二进制版本，cleaning 为 true 时出现。
func TestWorkerHeartbeatCarriesRunnerVersionAndCleaning(t *testing.T) {
	m := heartbeatJSON(t, HeartbeatBody{RunningTasks: 0, Available: false, RunnerVersion: "0.0.4", Cleaning: true})
	if m["runner_version"] != "0.0.4" || m["cleaning"] != true {
		t.Errorf("工位级心跳应带 runner_version 与 cleaning：%v", m)
	}
	// 1.0 的四个字段都在，写法与 1.0 相同
	if _, has := m["task_id"]; !has || m["task_id"] != nil {
		t.Errorf("不带任务号时 task_id 应为 null：%v", m)
	}
	for _, k := range []string{"fencing_token", "running_tasks", "available"} {
		if _, has := m[k]; !has {
			t.Errorf("心跳体缺 %s：%v", k, m)
		}
	}
}

// 两个字段都是可缺省的：工位不在「清理未完成」时没有 cleaning；没给版本号时没有 runner_version。
// 只讲 1.3 的控制面收到的请求体与 1.3 的写法逐字相同。
func TestWorkerHeartbeatOmitsAbsent14Fields(t *testing.T) {
	m := heartbeatJSON(t, HeartbeatBody{RunningTasks: 1, Available: true, RunnerVersion: "0.0.4"})
	if _, has := m["cleaning"]; has {
		t.Errorf("cleaning 为 false 时不应出现：%v", m)
	}
	m = heartbeatJSON(t, HeartbeatBody{RunningTasks: 0, Available: true})
	if _, has := m["runner_version"]; has {
		t.Errorf("没有版本号时不应出现 runner_version：%v", m)
	}
	if _, has := m["cleaning"]; has {
		t.Errorf("cleaning 为 false 时不应出现：%v", m)
	}
}

// 带任务号的心跳（续租那一种）里不出现这两个字段：调用方填了也不发。
func TestTaskHeartbeatNeverCarries14Fields(t *testing.T) {
	task, fencing := "t-1", 7
	m := heartbeatJSON(t, HeartbeatBody{TaskID: &task, FencingToken: &fencing, RunningTasks: 1, Available: true,
		RunnerVersion: "0.0.4", Cleaning: true})
	for _, k := range []string{"runner_version", "cleaning"} {
		if _, has := m[k]; has {
			t.Errorf("带任务号的心跳里不应有 %s：%v", k, m)
		}
	}
	if m["task_id"] != "t-1" || m["fencing_token"] != float64(7) || m["running_tasks"] != float64(1) || m["available"] != true {
		t.Errorf("带任务号的心跳其余字段不对：%v", m)
	}
	// 线上格式也不带：按字符串再核对一次
	raw, _ := json.Marshal(HeartbeatBody{TaskID: &task, FencingToken: &fencing, RunnerVersion: "0.0.4", Cleaning: true})
	if strings.Contains(string(raw), "runner_version") || strings.Contains(string(raw), "cleaning") {
		t.Errorf("带任务号的心跳的 JSON 里不应出现这两个键：%s", raw)
	}
}

// 解码不受影响：控制面把心跳体解成这个类型时，多出来的字段解得出来，没有就是零值。
func TestHeartbeatBodyDecodes14Fields(t *testing.T) {
	var idle, task HeartbeatBody
	if err := json.Unmarshal([]byte(`{"task_id":null,"fencing_token":null,"running_tasks":0,"available":false,"runner_version":"0.0.4","cleaning":true}`), &idle); err != nil {
		t.Fatal(err)
	}
	if idle.RunnerVersion != "0.0.4" || !idle.Cleaning || idle.TaskID != nil {
		t.Errorf("工位级心跳没有解对：%+v", idle)
	}
	if err := json.Unmarshal([]byte(`{"task_id":"t-1","fencing_token":7,"running_tasks":1,"available":true}`), &task); err != nil {
		t.Fatal(err)
	}
	if task.RunnerVersion != "" || task.Cleaning || task.TaskID == nil || *task.FencingToken != 7 {
		t.Errorf("带任务号的心跳没有解对：%+v", task)
	}
}

// 登记时协议版本号取 1.3，而不是 1.4：控制面的登记只接受到 1.3。
func TestRegistrationStillSays13(t *testing.T) {
	b, err := json.Marshal(RegisterBody{Hostname: "h", ProtocolVersion: ProtocolVersion13, Version: "0.0.4"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"protocol_version":"1.3"`) {
		t.Errorf("登记请求里的 protocol_version 仍应是 1.3：%s", b)
	}
}
