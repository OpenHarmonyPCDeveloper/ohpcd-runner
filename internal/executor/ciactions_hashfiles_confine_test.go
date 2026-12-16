// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// hashFiles 只读任务目录之内的文件（ciactions_hashfiles.go 的 hashFilesDir）：找完文件之后、读文件之前，
// 任务里的代码把中间的目录换成指向任务目录外面的链接，读到的不能是外面的文件。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hashOfOneFile 是只匹配到一个文件（内容 body）时 hashFiles 的结果：文件内容摘要的摘要
func hashOfOneFile(t *testing.T, body string) string {
	t.Helper()
	inner := sha256.Sum256([]byte(body))
	outer := sha256.Sum256(inner[:])
	return hex.EncodeToString(outer[:])
}

func TestHashFilesDirConfinedToTask(t *testing.T) {
	task := t.TempDir()
	outside := t.TempDir()
	root := filepath.Join(task, "ws")
	writeHashFixture(t, root, map[string]string{"d/f.txt": "inside\n"})
	// 任务目录之外放着同样的目录结构：链接换上去之后，路径 ws/d/f.txt 在外面也存在
	writeHashFixture(t, outside, map[string]string{"d/f.txt": "outside\n"})
	symlinkOrSkip(t, outside, filepath.Join(task, "probe")) // 这台机器上建不了符号链接就不测
	dir, moved := filepath.Join(root, "d"), filepath.Join(root, "d.real")
	wantInside, wantOutside := hashOfOneFile(t, "inside\n"), hashOfOneFile(t, "outside\n")
	for _, follow := range []bool{false, true} {
		// 找完文件之后：把 ws/d 这个目录挪走，原处换成一个指向任务目录之外的链接
		hashFilesAfterWalk = func() {
			if err := os.Rename(dir, moved); err != nil {
				t.Errorf("挪走目录：%v", err)
				return
			}
			if err := os.Symlink(filepath.Join(outside, "d"), dir); err != nil {
				t.Errorf("建链接：%v", err)
			}
		}
		got, err := hashFilesDir(context.Background(), root, task, []string{"d/*"}, follow)
		hashFilesAfterWalk = nil
		// 还原，下一轮从真实目录开始
		_ = os.Remove(dir)
		if err := os.Rename(moved, dir); err != nil {
			t.Fatalf("还原目录：%v", err)
		}
		if got == wantOutside {
			t.Errorf("follow=%v：读到了任务目录之外的文件", follow)
		}
		// 原来的路径现在经链接指到外面：从任务目录里打不开，按读文件失败处理
		if err == nil || !strings.Contains(err.Error(), "读文件失败") {
			t.Errorf("follow=%v：应报读文件失败，得到 %q, %v", follow, got, err)
		}
	}
	// 没有改动时照常
	if got, err := hashFilesDir(context.Background(), root, task, []string{"d/*"}, false); err != nil || got != wantInside {
		t.Errorf("没有改动：%q, %v；want %q", got, err, wantInside)
	}
}
