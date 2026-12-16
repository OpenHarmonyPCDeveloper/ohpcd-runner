// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

import (
	"os"
	"path/filepath"
	"testing"
)

// 管理员事先建好的工作目录权限过宽时，启动时收紧到 0700；新建的工作目录是 0700。
func TestPrivateWorkRoot(t *testing.T) {
	dir := t.TempDir()
	loose := filepath.Join(dir, "work")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil { // mkdir 受 umask 影响（root 的 umask 可能是 077）
		t.Fatal(err)
	}
	if err := privateWorkRoot(loose); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(loose); err != nil || st.Mode().Perm()&0o777 != 0o700 {
		t.Errorf("权限过宽的工作目录应收紧到 0700：%v %v", st.Mode().Perm(), err)
	}
	fresh := filepath.Join(dir, "new", "work")
	if err := privateWorkRoot(fresh); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(fresh); err != nil || st.Mode().Perm()&0o777 != 0o700 {
		t.Errorf("新建的工作目录应是 0700：%v %v", st.Mode().Perm(), err)
	}
}
