// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package isolation

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// resetACLs 见 cleanup.go 的 restoreOwnerAccess。只有 Windows 有这一组访问控制：类 Unix 上没有可以恢复的东西，直接说没做过。// resetACLs 用系统自带的 icacls 把 p 与它之下各项的权限恢复成从上级继承来的（/reset /T）：作业可以改自己建出来的目录的权限，
// 改成不让本用户删除它；建这个目录的用户是它的所有者，有权把权限改回来。只动 p 与它之下的项，不碰它的上级。
// 一分钟内做不完、或者 icacls 报错时返回 false——不当作错误，删不删得掉由调用方再看。
func resetACLs(p string) bool {
	exe := "icacls"
	if root := os.Getenv("SystemRoot"); root != "" {
		exe = filepath.Join(root, "System32", "icacls.exe")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, p, "/reset", "/T", "/C", "/Q")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run() == nil
}
