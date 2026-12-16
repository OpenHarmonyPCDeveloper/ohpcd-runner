// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"os"
	"path/filepath"
	"testing"
)

// 工作目录与任务子进程的主目录换成绝对路径：任务目录是作业步骤的当前目录，交给作业步骤的路径（步骤脚本就在
// 任务目录里）必须是从根算起的。2026-12-14 在鸿蒙电脑上用相对的工作目录启动 GitHub 任务来源的 Runner，
// 第一个 run 步骤找不到自己的脚本（退出码 127）。
func TestWorkspaceBackendUsesAbsolutePaths(t *testing.T) {
	t.Chdir(t.TempDir())
	b, err := New("work", "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	b.SetTaskHome("home")
	if !filepath.IsAbs(b.taskHome) {
		t.Errorf("任务子进程的主目录应是绝对路径：%q", b.taskHome)
	}
	dir, err := b.Prepare("rel-1")
	if err != nil {
		t.Fatal(err)
	}
	script, err := dir.TaskPath(".ohpcd-ci/steps/01.sh")
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"任务目录": dir.Host, "辅助目录": dir.AuxDir(), "步骤脚本": script} {
		if !filepath.IsAbs(p) {
			t.Errorf("%s应是绝对路径：%q", name, p)
		}
	}
	// 作业步骤在任务目录里启动：换到任务目录之后，按这个路径仍然读得到任务目录里的文件。
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir.Host)
	if data, err := os.ReadFile(script); err != nil || len(data) == 0 {
		t.Errorf("在任务目录里按步骤脚本的路径读不到文件：%v", err)
	}
}
