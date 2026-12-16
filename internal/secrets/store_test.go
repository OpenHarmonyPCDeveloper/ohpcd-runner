// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package secrets

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func sample() *Identity {
	return &Identity{
		WorkerID: "wk-1", TenantID: "t", WorkerToken: "wtok-" + strings.Repeat("x", 20), ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		HeartbeatIntervalSec: 45, Hostname: "h", IsolationLevel: "degraded", Version: "runner-protocol/1.0", RegisteredAt: "now", RegFingerprint: "abc",
	}
}

func TestMemoryStore(t *testing.T) {
	m := &MemoryStore{}
	if id, err := m.Load(); id != nil || err != nil {
		t.Fatalf("空存储应返回 (nil, nil)：%v %v", id, err)
	}
	id := sample()
	if err := m.Save(id); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Load()
	if got.WorkerID != "wk-1" || got == id {
		t.Error("MemoryStore 应保存副本")
	}
	_ = m.Clear()
	if got, _ := m.Load(); got != nil {
		t.Error("Clear 后应为空")
	}
}

func TestFileStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "worker.json")
	fs := &FileStore{Path: path}
	if id, err := fs.Load(); id != nil || err != nil {
		t.Fatalf("没有文件应返回 (nil, nil)：%v %v", id, err)
	}
	id := sample()
	if err := fs.Save(id); err != nil {
		t.Fatal(err)
	}
	if isWindows() == false {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm()&0o777 != 0o600 {
			t.Errorf("身份文件应为 0600：%v %v", st.Mode().Perm(), err)
		}
	}
	got, err := fs.Load()
	if err != nil || got.WorkerToken != id.WorkerToken || got.RegFingerprint != "abc" || got.HeartbeatIntervalSec != 45 {
		t.Fatalf("读回的身份不对：%+v %v", got, err)
	}
	if err := fs.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("Clear 应删除文件")
	}
	// 状态目录里不留下临时文件
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 0 {
		t.Errorf("不该留下临时文件：%v", entries)
	}
}

func TestFileStoreRejectsUnusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.json")
	fs := &FileStore{Path: path}

	_ = os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := fs.Load(); !IsUnusable(err) {
		t.Errorf("坏 JSON 应判不可用：%v", err)
	}

	// 旧格式（早期身份文件没有 isolation_level）
	_ = os.WriteFile(path, []byte(`{"worker_id":"wk","tenant_id":"t","worker_token":"w","expires_at":"2099-01-01T00:00:00Z","heartbeat_interval_sec":45,"hostname":"h"}`), 0o600)
	if _, err := fs.Load(); !IsUnusable(err) || !strings.Contains(err.Error(), "isolation_level") {
		t.Errorf("缺字段应判不可用并说明缺哪一项：%v", err)
	}

	if !isWindows() {
		_ = os.WriteFile(path, []byte(`{"worker_id":"wk","tenant_id":"t","worker_token":"w","expires_at":"2099-01-01T00:00:00Z","heartbeat_interval_sec":45,"hostname":"h","isolation_level":"degraded"}`), 0o600)
		_ = os.Chmod(path, 0o644) // chmod 不受 umask 影响（root 的 umask 可能是 077）
		if _, err := fs.Load(); !IsUnusable(err) || !strings.Contains(err.Error(), "权限过宽") {
			t.Errorf("权限过宽应拒绝使用：%v", err)
		}
	}

	_ = os.WriteFile(path, []byte(`{"worker_id":"wk","tenant_id":"t","worker_token":"w","expires_at":"2099-01-01T00:00:00Z","heartbeat_interval_sec":0,"hostname":"h","isolation_level":"degraded"}`), 0o600)
	if _, err := fs.Load(); !IsUnusable(err) {
		t.Errorf("heartbeat_interval_sec 非法应判不可用：%v", err)
	}

	if err := fs.Save(&Identity{WorkerID: "x"}); !IsUnusable(err) {
		t.Errorf("Save 不合法身份应拒绝：%v", err)
	}
}

// 身份文件是符号链接时不读（读的必须是状态目录里的这个文件，不是链接指到的别处）；保存时不跟着链接写出去。
// 本机不能创建符号链接时这一条不成立，跳过。
func TestFileStoreRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "elsewhere")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	id := sample()
	target := filepath.Join(other, "identity.json")
	if err := (&FileStore{Path: target}).Save(id); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "worker.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("本机不能创建符号链接：%v", err)
	}
	fs := &FileStore{Path: link}
	if got, err := fs.Load(); !IsUnusable(err) || got != nil {
		t.Errorf("身份文件是符号链接时不该读：%v %v", got, err)
	}
	renewed := sample()
	renewed.WorkerToken = "wtok-renewed-" + strings.Repeat("y", 20)
	if err := fs.Save(renewed); err != nil {
		t.Fatal(err)
	}
	if got, err := fs.Load(); err != nil || got.WorkerToken != renewed.WorkerToken {
		t.Errorf("保存之后应能读回新身份：%v", err)
	}
	// 别处那份没有被改写
	if got, err := (&FileStore{Path: target}).Load(); err != nil || got.WorkerToken != id.WorkerToken {
		t.Errorf("链接原来指到的文件不应被改写：%v", err)
	}
}

// 身份文件比一份身份该有的大小大得多时不去读它，按不可用处理。
func TestFileStoreRefusesOversized(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.json")
	_ = os.WriteFile(path, []byte(`{"worker_id":"`+strings.Repeat("a", identityFileMax)), 0o600)
	if _, err := (&FileStore{Path: path}).Load(); !IsUnusable(err) || !strings.Contains(err.Error(), "文件过大") {
		t.Errorf("过大的身份文件应判不可用：%v", err)
	}
}

// Aside 把当前的身份文件改名留底（worker.json.prev），只留最近一份；没有文件时什么也不做。
func TestFileStoreAsideKeepsOnlyLatest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "worker.json")
	prev := path + PrevSuffix
	fs := &FileStore{Path: path}
	if err := fs.Aside(); err != nil { // 没有身份文件
		t.Fatalf("没有身份文件时 Aside 不该报错：%v", err)
	}
	if _, err := os.Stat(prev); !os.IsNotExist(err) {
		t.Fatalf("没有身份文件时不应产生留底文件，实际 err=%v", err)
	}
	// 第一份留底
	first := sample()
	first.WorkerID = "wk-first"
	if err := fs.Save(first); err != nil {
		t.Fatal(err)
	}
	if err := fs.Aside(); err != nil {
		t.Fatal(err)
	}
	if id, err := fs.Load(); err != nil || id != nil {
		t.Errorf("留底之后身份文件应不在了，实际 %+v %v", id, err)
	}
	if got, _ := (&FileStore{Path: prev}).Load(); got == nil || got.WorkerID != "wk-first" {
		t.Fatalf("留底文件里应是原来那份身份，实际 %+v", got)
	}
	// 第二次留底替换第一份：状态目录里始终只有 worker.json（如果有）与 worker.json.prev
	second := sample()
	second.WorkerID = "wk-second"
	if err := fs.Save(second); err != nil {
		t.Fatal(err)
	}
	if err := fs.Aside(); err != nil {
		t.Fatal(err)
	}
	if got, _ := (&FileStore{Path: prev}).Load(); got == nil || got.WorkerID != "wk-second" {
		t.Errorf("留底文件里应只有最近的一份，实际 %+v", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "worker.json.prev" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("状态目录里应只有一个留底文件，实际 %v", names)
	}
}

func TestTTL(t *testing.T) {
	id := sample()
	if ttl := id.TTL(); ttl <= 0 || ttl > time.Hour {
		t.Errorf("TTL 不对：%s", ttl)
	}
	id.ExpiresAt = "2000-01-01T00:00:00Z"
	if id.TTL() >= 0 {
		t.Error("过期的身份 TTL 应为负")
	}
	id.ExpiresAt = "garbage"
	if id.TTL() >= 0 {
		t.Error("解析不了的时间应返回负数")
	}
}

func TestStableHostID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "st")
	a, err := StableHostID(dir)
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(a) {
		t.Fatalf("StableHostID = %q %v", a, err)
	}
	b, _ := StableHostID(dir)
	if a != b {
		t.Error("同一目录应返回同一 id")
	}
	c, _ := StableHostID(filepath.Join(t.TempDir(), "other"))
	if c == a {
		t.Error("不同目录应得到不同 id")
	}
	if _, err := os.Stat(filepath.Join(dir, HostIDFile)); err != nil {
		t.Errorf("id 应落盘：%v", err)
	}
}
