// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"encoding/json"
	"strings"
	"testing"
)

// task_finished 事件的 JSON 形状：带作业结论的任务写出 conclusion，没有作业结论的不带这一项
// （宿主给事件着色时按这一项有没有值来区分「作业成功」「作业没成功」「不是作业」）。
func TestEventConclusionJSON(t *testing.T) {
	b, err := json.Marshal(Event{Event: "task_finished", TaskID: "t-1", Outcome: "reported", Conclusion: "failure"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, `"outcome":"reported"`) || !strings.Contains(s, `"conclusion":"failure"`) {
		t.Errorf("带作业结论的事件应写出 conclusion：%s", s)
	}
	b, err = json.Marshal(Event{Event: "task_finished", TaskID: "t-2", Outcome: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "conclusion") {
		t.Errorf("没有作业结论的事件不应带 conclusion：%s", b)
	}
}
