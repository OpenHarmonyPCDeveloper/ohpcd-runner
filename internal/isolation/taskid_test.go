// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"os"
	"strings"
	"testing"
)

func TestValidTaskID(t *testing.T) {
	for _, id := range []string{"x", "run-1", "abc123", "task_XYZ-1234", "selfcheck-1733900000000000000",
		"11111111-1111-4111-8111-111111111111", strings.Repeat("a", 128)} {
		if !ValidTaskID(id) {
			t.Errorf("ValidTaskID(%q) = false，应当接受", id)
		}
	}
	for _, id := range []string{"", strings.Repeat("a", 129), "../escape", "a/b", `a\b`, "a.b", "a b", ".", "..",
		"任务", "a\nb", "a\x00b"} {
		if ValidTaskID(id) {
			t.Errorf("ValidTaskID(%q) = true，应当拒绝", id)
		}
	}
}

// 任务号不合规时工作目录后端不得创建任何目录：检查要在建目录之前。
func TestPrepareRejectsInvalidTaskID(t *testing.T) {
	root := t.TempDir()
	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../escape", "a/b", "", "a.b"} {
		if _, err := b.Prepare(id); err == nil {
			t.Fatalf("Prepare(%q) 没有拒绝不合规的任务号", id)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("被拒绝的任务号仍然在工作根目录里留下了内容：%d 项", len(entries))
	}
	// 清理同样不做任何事
	if b.Cleanup(&TaskDir{TaskID: "../escape", Host: root}) {
		t.Fatal("Cleanup 对不合规的任务号报告了成功")
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("Cleanup 动了不合规任务号指向的目录：%v", err)
	}
}
