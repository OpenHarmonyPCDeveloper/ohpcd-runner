// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package seal

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// execSelf / execTarget 把失败怎么交回去。成功时它们不会返回（进程映像被替换掉），所以这里给的都是起不来的目标：
// 万一真的执行成功，本测试进程就不存在了，整个测试运行以失败告终，不会悄悄通过。

// TestExecTargetReportsUnknownCommand：PATH 里找不到的命令、路径上不存在的文件——在查找这一步就失败，原因原样返回。
func TestExecTargetReportsUnknownCommand(t *testing.T) {
	t.Setenv("PATH", "")
	if err := execTarget([]string{"ohpcd-no-such-command"}); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("PATH 里找不到的命令应返回 exec.ErrNotFound，实际 %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if err := execTarget([]string{missing}); !errors.Is(err, syscall.ENOENT) {
		t.Errorf("不存在的文件应返回 ENOENT，实际 %v", err)
	}
}

// TestExecTargetReportsUnusableFile：文件有执行权限、但不是可执行的格式——execve 报 ENOEXEC，原样返回。
func TestExecTargetReportsUnusableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-program")
	if err := os.WriteFile(path, []byte("这不是可执行文件\n"), 0o755); err != nil {
		t.Fatalf("准备文件：%v", err)
	}
	if err := execTarget([]string{path}); !errors.Is(err, syscall.ENOEXEC) {
		t.Errorf("不是可执行格式的文件应返回 ENOEXEC，实际 %v", err)
	}
}

// TestExecSelfReportsMissingExecutable：以不存在的程序重新启动自身——ENOENT 原样返回。
func TestExecSelfReportsMissingExecutable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if err := execSelf(missing, []string{missing}); !errors.Is(err, syscall.ENOENT) {
		t.Errorf("不存在的程序应返回 ENOENT，实际 %v", err)
	}
}
