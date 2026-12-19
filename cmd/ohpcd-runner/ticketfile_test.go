// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 登记票据文件（--ticket-file）读之前先核对它是什么：普通文件、不超过几 KiB、类 Unix 上不让组与其他用户读写；
// 符号链接不跟随。不合规时读到的是错误，不是文件内容。
func TestReadTicketFileChecksWhatItReads(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "ticket")
	if err := os.WriteFile(good, []byte("  placeholder-ticket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := readTicketFile(good)
	if err != nil || string(b) != "  placeholder-ticket\n" {
		t.Fatalf("合规的票据文件应原样读出：data=%q err=%v", b, err)
	}

	if _, err := readTicketFile(filepath.Join(dir, "none")); !os.IsNotExist(err) {
		t.Errorf("文件不存在时返回的错误应能按「还没有票据」识别：%v", err)
	}

	asDir := filepath.Join(dir, "as-dir")
	if err := os.Mkdir(asDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readTicketFile(asDir); err == nil || !strings.Contains(err.Error(), "不是普通文件") {
		t.Errorf("目录不应被当作票据文件读：%v", err)
	}

	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, ticketFileMax+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readTicketFile(big); err == nil || !strings.Contains(err.Error(), "太大") {
		t.Errorf("超过上限的文件不应读：%v", err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Skipf("本机建不了符号链接（%v），这一项验证不了", err)
	}
	if _, err := readTicketFile(link); err == nil || !strings.Contains(err.Error(), "不是普通文件") {
		t.Errorf("符号链接不应被当作票据文件读（不跟随）：%v", err)
	}

	if runtime.GOOS != "windows" {
		open := filepath.Join(dir, "open")
		if err := os.WriteFile(open, []byte("placeholder-ticket"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readTicketFile(open); err == nil || !strings.Contains(err.Error(), "权限太宽") {
			t.Errorf("别的用户也读得到的票据文件不应读：%v", err)
		}
	}
}
