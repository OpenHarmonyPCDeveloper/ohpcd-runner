// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

// hashFiles() 读不了目录时的说明只写任务目录里的相对路径和原因，不带那个目录在 Runner 这边的路径（这段说明作业看得到）。
func TestHashFilesErrorOmitsHostPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限的限制，验证不了")
	}
	task := t.TempDir()
	locked := filepath.Join(task, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if err := os.WriteFile(filepath.Join(locked, "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	_, err := hashFilesDir(context.Background(), task, task, []string{"locked/*"}, false)
	if err == nil || !strings.Contains(err.Error(), "hashFiles() 读不了目录（locked）：") {
		t.Fatalf("应报读不了目录：%v", err)
	}
	for _, host := range []string{task, filepath.Dir(task)} {
		if strings.Contains(err.Error(), host) {
			t.Errorf("说明里带了 Runner 这边的路径：%q", err.Error())
		}
	}
}

// 作业日志的正文位置被换成命名管道时（工作目录后端里作业碰得到辅助目录），打开它读不会一直等写端。
func TestJobLogOpenDoesNotBlockOnFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("建不了命名管道：%v", err)
	}
	l := &JobLog{Path: path}
	done := make(chan error, 1)
	go func() {
		rc, err := l.Open()
		if err == nil {
			_ = rc.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "不是普通文件") {
			t.Fatalf("命名管道应按「不是普通文件」处理：%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("打开命名管道时阻塞了")
	}
}

// 作业把动作目录的上级改成不让看：Runner 查不了这个目录，按作业的失败处理（不是基础设施错误），说明里写明原因、
// 不带这个目录在 Runner 这边的路径。
func TestActionDirUnreadableParentIsJobFault(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限的限制，验证不了")
	}
	host := t.TempDir()
	dir := &isolation.TaskDir{TaskID: "1", Host: host}
	t.Cleanup(dir.CloseRoot)
	parent := filepath.Join(host, ".github")
	if err := os.MkdirAll(filepath.Join(parent, "actions", "nope"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	f, ok := AsFailure(actionDir(dir, ".github/actions/nope"))
	if !ok || f.IsInfra || !strings.Contains(f.Msg, "没有访问权限") {
		t.Fatalf("应按作业失败处理并写明原因：%+v", f)
	}
	if strings.Contains(f.Msg, host) {
		t.Errorf("说明里带了 Runner 这边的路径：%q", f.Msg)
	}
}

// 要清的目录被作业换成了指向任务目录之外的链接：不跟出去，外面的东西不动，说明里写明是这个路径。
func TestCleanDirOutsideSymlinkIsNotFollowed(t *testing.T) {
	host := t.TempDir()
	dir := &isolation.TaskDir{TaskID: "1", Host: host}
	t.Cleanup(dir.CloseRoot)
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(host, "target")); err != nil {
		t.Skipf("建不了符号链接：%v", err)
	}
	if got := cleanDir(dir, "target"); !strings.Contains(got, "目录读不了：target 指向了任务目录之外") {
		t.Errorf("应说明这个路径指向了任务目录之外：%q", got)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("任务目录之外的文件被动了：%v", err)
	}
}
