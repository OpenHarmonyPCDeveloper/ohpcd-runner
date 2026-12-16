// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// sampleRegistration 是一份完整的新流程登记结果（不联网）。
func sampleRegistration() *Registration {
	return &Registration{
		Endpoint: Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: "https://api.github.com"},
		RunnerID: 42, Name: "sample-1", Version: CompatVersion, OSLabel: DefaultOSLabel, ArchLabel: DefaultArchLabel,
		Labels: []string{"ohpcd"}, Flow: FlowV2,
		ServerURL: testBrokerBase, AuthURL: testAuthURL, ClientID: testClientID, UsePSS: true,
	}
}

// roundTrip 把登记结果与私钥写进临时目录再读回。
func roundTrip(t *testing.T, reg *Registration, key *Key) (*Registration, *Key, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state", CredentialFileName)
	if err := SaveRegistration(path, reg, key); err != nil {
		return nil, nil, err
	}
	return LoadRegistration(path)
}

func TestRegistrationFile(t *testing.T) {
	key, _ := NewKey()
	reg := sampleRegistration()
	path := filepath.Join(t.TempDir(), CredentialFileName)

	// 还没有登记：两个指针都是空，不报错。
	if r, k, err := LoadRegistration(path); err != nil || r != nil || k != nil {
		t.Fatalf("a missing file should load as nothing: %v %v %v", r, k, err)
	}
	if err := SaveRegistration(path, reg, key); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", st.Mode().Perm())
	}
	// 文件里只有登记结果、私钥、保存时刻三项。
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), testRegToken) {
		t.Error("the registration token must not be stored")
	}
	// 登记结果的各项平铺在最外层（见 CredentialFile 的内嵌写法）。
	var cf map[string]any
	if err := json.Unmarshal(b, &cf); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"endpoint", "runner_id", "name", "flow", "server_url", "auth_url", "client_id", "private_key", "saved_at"} {
		if _, ok := cf[k]; !ok {
			t.Errorf("field %q is missing from the stored file", k)
		}
	}
	got, gotKey, err := LoadRegistration(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, reg) {
		t.Fatalf("got %+v", got)
	}
	if gotKey.Public().N.Cmp(key.Public().N) != 0 {
		t.Error("private key does not round-trip")
	}
	if names := got.LabelNames(); !reflect.DeepEqual(names, []string{"self-hosted", "Linux", "X64", "ohpcd"}) {
		t.Errorf("labels = %v", names)
	}

	// 再登记一次：覆盖，不留下临时文件。
	next := sampleRegistration()
	next.RunnerID = 43
	if err := SaveRegistration(path, next, key); err != nil {
		t.Fatal(err)
	}
	if r, _, err := LoadRegistration(path); err != nil || r.RunnerID != 43 {
		t.Fatalf("got %+v %v", r, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestRegistrationFileRejected(t *testing.T) {
	key, _ := NewKey()
	path := filepath.Join(t.TempDir(), CredentialFileName)

	// 不完整的登记结果不保存。
	for name, mutate := range map[string]func(*Registration){
		"no client id":   func(r *Registration) { r.ClientID = "" },
		"no auth url":    func(r *Registration) { r.AuthURL = "" },
		"no server url":  func(r *Registration) { r.ServerURL = "" },
		"no repo":        func(r *Registration) { r.Endpoint = Endpoint{} },
		"no runner id":   func(r *Registration) { r.RunnerID = 0 },
		"unknown flow":   func(r *Registration) { r.Flow = "v3" },
		"legacy no pool": func(r *Registration) { r.Flow, r.PoolID = FlowLegacy, 0 },
	} {
		reg := sampleRegistration()
		mutate(reg)
		if err := SaveRegistration(path, reg, key); err == nil {
			t.Errorf("%s: should not be saved", name)
		}
	}

	// 文件内容不对：读的时候报出来，原因带着 ErrUnusableCredential。
	write := func(mutate func(map[string]any)) {
		t.Helper()
		b, _ := json.Marshal(CredentialFile{Registration: *sampleRegistration()})
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mutate(m)
		b, _ = json.Marshal(m)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, mutate := range map[string]func(map[string]any){
		"missing client id":  func(m map[string]any) { delete(m, "client_id") },
		"private key empty":  func(m map[string]any) { m["private_key"] = "" },
		"private key junk":   func(m map[string]any) { m["private_key"] = "not base64!" },
		"private key wrong":  func(m map[string]any) { m["private_key"] = "AAAA" },
		"flow unknown":       func(m map[string]any) { m["flow"] = "v3" },
		"auth url over http": func(m map[string]any) { m["auth_url"] = "http://auth.example.com/" },
	} {
		write(mutate)
		if _, _, err := LoadRegistration(path); !errors.Is(err, ErrUnusableCredential) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadRegistration(path); !errors.Is(err, ErrUnusableCredential) {
		t.Errorf("garbage: err = %v", err)
	}

	// 旧流程的登记结果：要求有租户地址与 runner 池。
	legacy := sampleRegistration()
	legacy.Flow, legacy.ServerURL = FlowLegacy, ""
	if err := SaveRegistration(path, legacy, key); err == nil {
		t.Error("legacy registration without a tenant should not be saved")
	}
	legacy.TenantURL, legacy.PoolID = "https://pipelines.actions.githubusercontent.com/tenant-1", 4
	legacy.Labels = nil
	if r, _, err := loadAfterSave(t, path, legacy, key); err != nil || !reflect.DeepEqual(r, legacy) {
		t.Fatalf("got %+v %v", r, err)
	}

	if runtime.GOOS == "windows" {
		return
	}
	// 权限过宽的文件不读。
	if err := SaveRegistration(path, sampleRegistration(), key); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadRegistration(path); !errors.Is(err, ErrUnusableCredential) || !strings.Contains(err.Error(), "644") {
		t.Errorf("wide permissions: err = %v", err)
	}
}

// loadAfterSave 保存之后立刻读回。
func loadAfterSave(t *testing.T, path string, reg *Registration, key *Key) (*Registration, *Key, error) {
	t.Helper()
	if err := SaveRegistration(path, reg, key); err != nil {
		return nil, nil, err
	}
	return LoadRegistration(path)
}

// 登记结果里的各个服务地址都要是合规矩的地址（见 serviceBase）：登记文件被改成明文连接、或者地址里带着
// 用户名口令时不拿它去连。查询串不拒绝：换令牌的地址本来就带着一个。
func TestRegistrationRejectsOddServiceURLs(t *testing.T) {
	key, _ := NewKey()
	path := filepath.Join(t.TempDir(), CredentialFileName)
	for name, mutate := range map[string]func(*Registration){
		"auth over http":       func(r *Registration) { r.AuthURL = "http://auth.example.com/" },
		"auth with userinfo":   func(r *Registration) { r.AuthURL = "https://someone@auth.example.com/" },
		"auth without host":    func(r *Registration) { r.AuthURL = "https:/token" },
		"server over http":     func(r *Registration) { r.ServerURL = "http://pipelines.example.com/abc" },
		"tenant with userinfo": func(r *Registration) { r.TenantURL = "https://someone@pipelines.example.com/abc" },
	} {
		reg := sampleRegistration()
		mutate(reg)
		if err := SaveRegistration(path, reg, key); err == nil {
			t.Errorf("%s: should not be saved", name)
		}
	}
	// 旧流程的登记结果里的租户地址同样要查。
	legacy := sampleRegistration()
	legacy.Flow, legacy.ServerURL, legacy.PoolID = FlowLegacy, "", 4
	legacy.TenantURL = "http://pipelines.example.com/abc"
	if err := SaveRegistration(path, legacy, key); err == nil {
		t.Error("legacy registration with a tenant address over http should not be saved")
	}
	// 本机回环地址的 http 可以（包内测试的假服务器）：保存、读回都不受影响。
	reg := sampleRegistration()
	reg.AuthURL = "http://127.0.0.1:8080/token"
	if r, _, err := loadAfterSave(t, path, reg, key); err != nil || !reflect.DeepEqual(r, reg) {
		t.Fatalf("got %+v %v", r, err)
	}
}

// 登记文件不是普通文件（目录、符号链接），或者大得不像登记文件时不读；保存失败时不留临时文件。
func TestRegistrationFileShape(t *testing.T) {
	key, _ := NewKey()
	dir := t.TempDir()
	path := filepath.Join(dir, CredentialFileName)
	unusable := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrUnusableCredential) {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err := LoadRegistration(path)
	unusable("directory", err)
	// 保存到这个位置：报错，临时文件也删掉。
	if err := SaveRegistration(path, sampleRegistration(), key); err == nil {
		t.Error("saving onto a directory should fail")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	big := make([]byte, credentialFileMax+1)
	for i := range big {
		big[i] = ' '
	}
	if err := os.WriteFile(path, big, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = LoadRegistration(path)
	unusable("oversized", err)

	if runtime.GOOS == "windows" {
		return
	}
	// 符号链接：登记文件必须是普通文件，指向别处的不认。
	target := filepath.Join(dir, "elsewhere.json")
	if err := SaveRegistration(target, sampleRegistration(), key); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	_, _, err = LoadRegistration(path)
	unusable("symlink", err)
}
