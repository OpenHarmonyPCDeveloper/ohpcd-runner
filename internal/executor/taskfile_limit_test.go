// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

// readTaskFileLimited：正好等于上限的读得出来；多一个字节的不读内容；其它失败原样返回（文件不在了、不是普通文件）。
func TestReadTaskFileLimited(t *testing.T) {
	host := t.TempDir()
	dir := &isolation.TaskDir{TaskID: "limit-check", Host: host}
	defer dir.CloseRoot()
	for name, size := range map[string]int{"exact": 1024, "one-more": 1025} {
		if err := os.WriteFile(filepath.Join(host, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := readTaskFileLimited(dir, "exact", 1024)
	if err != nil || len(data) != 1024 {
		t.Errorf("正好等于上限：%d 字节，%v", len(data), err)
	}
	if data, err = readTaskFileLimited(dir, "one-more", 1024); !errors.Is(err, errTaskFileTooBig) || data != nil {
		t.Errorf("多一个字节：%d 字节，%v", len(data), err)
	}
	if _, err = readTaskFileLimited(dir, "missing", 1024); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("文件不在了：%v", err)
	}
	if err := os.Mkdir(filepath.Join(host, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	var pe *isolation.TaskPathError
	if _, err = readTaskFileLimited(dir, "sub", 1024); !errors.As(err, &pe) {
		t.Errorf("目录：%v", err)
	}
}
