// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"os"
	"path/filepath"
	"testing"
)

// present 说明路径上有没有东西（不跟随符号链接）。
func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// 工作目录指到别的程序的目录上时（里面以 task- 开头的项不是本 Runner 建的，也没有本 Runner 的标记文件）：看不出是作业目录
// 的项不动，只清看得出是作业目录的；没有剩下的可疑项时补上标记文件，之后以 task- 开头的项都当作本 Runner 建的。
func TestSweepStaleLeavesForeignTaskEntries(t *testing.T) {
	root := t.TempDir()
	// 别的程序的目录：一个以 task- 开头的目录（里面没有作业目录该有的东西）、一个同开头的文件
	foreignDir := filepath.Join(root, "task-report")
	if err := os.MkdirAll(filepath.Join(foreignDir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	foreignFile := filepath.Join(root, "task-notes.txt")
	if err := os.WriteFile(foreignFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 升级之前留下的作业目录：没有标记文件，但看得出是作业目录（里面有作业的主目录）
	old := filepath.Join(root, "task-old1")
	for _, sub := range []string{taskHomeName, "workspace"} {
		if err := os.MkdirAll(filepath.Join(old, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if present(filepath.Join(root, workRootMark)) {
		t.Fatal("工作目录里已经有以 task- 开头的项时不该直接放下标记文件")
	}
	res := b.SweepStale()
	if res.Directories != 1 || res.Skipped != 2 {
		t.Errorf("应清掉 1 个作业目录、跳过 2 个不是本 Runner 建的项，实际 %+v", res)
	}
	if present(old) {
		t.Error("升级之前留下的作业目录应已清掉")
	}
	if !present(foreignDir) || !present(filepath.Join(foreignDir, "data")) || !present(foreignFile) {
		t.Error("不是本 Runner 建的项不该被动")
	}
	if present(filepath.Join(root, workRootMark)) {
		t.Error("还有可疑的项时不该放下标记文件")
	}

	// 可疑的项被（人工）清掉之后：这一遍没有跳过的项，补上标记文件
	if err := os.RemoveAll(foreignDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(foreignFile); err != nil {
		t.Fatal(err)
	}
	if res := b.SweepStale(); res.Directories != 0 || res.Processes != 0 || res.Skipped != 0 || len(res.Failed) != 0 {
		t.Errorf("这一遍应该什么都不做，实际 %+v", res)
	}
	if !present(filepath.Join(root, workRootMark)) {
		t.Error("没有可疑的项之后应补上标记文件")
	}
	// 有了标记文件：以 task- 开头的项都是本 Runner 建的（作业进程可能把任务目录里的东西删得只剩一个空目录）
	empty := filepath.Join(root, "task-abc")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if res := b.SweepStale(); res.Directories != 1 || res.Skipped != 0 {
		t.Errorf("应清掉那个空目录，实际 %+v", res)
	}
}

// 标记文件在第一次建作业目录之前才放下：新建的工作目录从建出来起还没有它，建第一个作业目录时补上；被拒绝的任务号不留任何东西。
func TestFreshWorkRootIsMarked(t *testing.T) {
	root := filepath.Join(t.TempDir(), "work")
	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if present(filepath.Join(root, workRootMark)) {
		t.Error("还没有建过作业目录时不该有标记文件")
	}
	if _, err := b.Prepare("../outside"); err == nil {
		t.Fatal("不合法的任务号应被拒绝")
	}
	if present(filepath.Join(root, workRootMark)) {
		t.Error("被拒绝的任务号不该在工作目录里留下任何东西")
	}
	if _, err := b.Prepare("abc"); err != nil {
		t.Fatal(err)
	}
	if !present(filepath.Join(root, workRootMark)) {
		t.Error("建第一个作业目录时应放下标记文件")
	}
	// 工作目录里已经有以 task- 开头的项、没有标记文件时（升级之前留下的，而且启动清理没有运行过）不补：那些项可能不是本 Runner 建的
	old := filepath.Join(t.TempDir(), "work2")
	if err := os.MkdirAll(filepath.Join(old, "task-x"), 0o755); err != nil {
		t.Fatal(err)
	}
	b2, err := New(old, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	// 照常建作业目录，标记文件仍然不放
	if _, err := b2.Prepare("abc"); err != nil {
		t.Fatal(err)
	}
	if present(filepath.Join(old, workRootMark)) {
		t.Error("工作目录里已有以 task- 开头的项时不该放下标记文件")
	}
}
