// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package isolation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 作业把任务目录里的文件换成了命名管道：Runner 打开它的读端时不会一直等写端（那里没有超时），而是立即按「不是普通文件」处理。
func TestTaskDirOpenFileDoesNotBlockOnFIFO(t *testing.T) {
	host := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(host, "pipe"), 0o600); err != nil {
		t.Skipf("建不了命名管道：%v", err)
	}
	dir := &TaskDir{TaskID: "1", Host: host}
	done := make(chan error, 1)
	go func() {
		_, err := dir.OpenFile("pipe")
		done <- err
	}()
	select {
	case err := <-done:
		var pe *TaskPathError
		if !errors.As(err, &pe) || pe.Escape || err.Error() != "pipe 不是普通文件" {
			t.Fatalf("命名管道应按「不是普通文件」处理：%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("打开命名管道时阻塞了：没有写端接上来，也应在超时之前返回")
	}
	root, err := os.OpenRoot(host)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := OpenRegularFile(root, "pipe"); err == nil {
		t.Fatal("OpenRegularFile 不该打开命名管道")
	}
}

// 真实的文件系统错误：上级是个普通文件、位置上是个目录、作业改了目录的权限——都是作业的失败，不是基础设施错误。
func TestTaskDirJobCausedFaultsAreTaskPathErrors(t *testing.T) {
	host := t.TempDir()
	dir := &TaskDir{TaskID: "1", Host: host}
	var pe *TaskPathError
	if err := os.WriteFile(filepath.Join(host, "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dir.MkdirAll("a/b", 0o755); !errors.As(err, &pe) || pe.Escape || err.Error() != "a/b 的上级不是目录" {
		t.Errorf("上级是普通文件：%v", err)
	}
	if err := os.Mkdir(filepath.Join(host, "destdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := dir.WriteFile("src", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dir.Rename("src", "destdir"); !errors.As(err, &pe) || pe.Escape || err.Error() != "destdir 不是普通文件" {
		t.Errorf("改名到目录上：%v", err)
	}
	if os.Geteuid() == 0 {
		return // root 不受目录权限的限制，这一段验证不了
	}
	locked := filepath.Join(host, "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Create("locked/x", 0o600); !errors.As(err, &pe) || pe.Escape || !strings.Contains(err.Error(), "没有访问权限") {
		t.Errorf("作业改了目录的权限：%v", err)
	}
}
