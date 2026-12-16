// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghsource"
)

// 测试用的假登记令牌（只在这份测试文件里出现）。
const testGithubToken = "github-registration-" + "00000000000000000000"

// fakeGithubRegister 是 github register 在测试里用的替换件：不联网，记下登记时收到的输入。
type fakeGithubRegister struct {
	opts   ghsource.RegisterOptions
	calls  int
	result *ghsource.Registration
	err    error
	hidden int
}

func (f *fakeGithubRegister) deps() githubRegisterDeps {
	return githubRegisterDeps{
		resolve: func(string) (ghsource.Endpoint, error) {
			return ghsource.Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: "https://api.github.com"}, nil
		},
		register: func(_ context.Context, opt ghsource.RegisterOptions) (*ghsource.Registration, error) {
			f.calls++
			f.opts = opt
			if f.err != nil {
				return nil, f.err
			}
			if f.result == nil {
				f.result = &ghsource.Registration{Endpoint: opt.Endpoint, RunnerID: 42, Name: opt.Name, Flow: ghsource.FlowV2,
					Version: ghsource.CompatVersion, OSLabel: effectiveLabel(opt.OSLabel, ghsource.DefaultOSLabel), ArchLabel: effectiveLabel(opt.ArchLabel, ghsource.DefaultArchLabel),
					Labels: opt.Labels, ServerURL: "https://broker.actions.githubusercontent.com/abc",
					AuthURL: "https://vstoken.actions.githubusercontent.com/?tenantId=t", ClientID: "client-0001", UsePSS: true}
			}
			return f.result, nil
		},
		newKey: ghsource.NewKey,
		hide:   func() error { f.hidden++; return nil },
		remove: os.Remove,
	}
}

// effectiveLabel 给出登记时实际报出去的标签（空则取缺省值）。
func effectiveLabel(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// savedRegistration 是一份完整的登记结果（不联网）。
func savedRegistration() *ghsource.Registration {
	return &ghsource.Registration{
		Endpoint: ghsource.Endpoint{Owner: "o", Repo: "r", RepoURL: "https://github.com/o/r", APIBase: "https://api.github.com"},
		RunnerID: 7, Name: "old-1", Flow: ghsource.FlowV2, ServerURL: "https://b", AuthURL: "https://a", ClientID: "c",
	}
}

func mustKey(t *testing.T) *ghsource.Key {
	t.Helper()
	key, err := ghsource.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func writeGithubToken(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "registration.token")
	if err := os.WriteFile(path, []byte(testGithubToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGithubRegisterCommand(t *testing.T) {
	dir := t.TempDir()
	tokenFile := writeGithubToken(t, dir)
	f := &fakeGithubRegister{}
	p := githubRegisterParams{repo: "https://github.com/o/r", name: "box-1", labels: "ohpcd, arm", osLabel: "Linux", archLabel: "ARM64",
		tokenFile: tokenFile, stateDir: filepath.Join(dir, "state"), logLevel: "info"}
	var out, errOut strings.Builder
	if code := githubRegister(context.Background(), p, f.deps(), &out, &errOut); code != exitOK {
		t.Fatalf("code = %d\n%s%s", code, out.String(), errOut.String())
	}
	if f.calls != 1 || f.hidden != 1 {
		t.Fatalf("calls = %d, hidden = %d", f.calls, f.hidden)
	}
	// 登记时收到的输入。
	o := f.opts
	if o.Name != "box-1" || o.Token != testGithubToken || len(o.Labels) != 2 || o.Labels[1] != "arm" || o.OSLabel != "Linux" ||
		o.ArchLabel != "ARM64" || o.Key == nil || o.Client != nil || o.Redactor == nil || !strings.HasPrefix(o.UserAgent, "ohpcd-runner/") ||
		o.Endpoint.RepoURL != "https://github.com/o/r" {
		t.Errorf("register options = %+v", o)
	}
	// 令牌文件登记成功即删；登记结果落在状态目录里，能读回来。
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Errorf("the token file should be removed: %v", err)
	}
	statePath := filepath.Join(p.stateDir, ghsource.CredentialFileName)
	reg, key, err := ghsource.LoadRegistration(statePath)
	if err != nil || reg == nil || key == nil || reg.Name != "box-1" || reg.Labels[1] != "arm" {
		t.Fatalf("stored registration = %+v %v", reg, err)
	}
	for _, text := range []string{out.String(), errOut.String()} {
		if strings.Contains(text, testGithubToken) {
			t.Error("the registration token appeared in the output")
		}
	}
	if text := out.String(); !strings.Contains(text, "box-1") || !strings.Contains(text, "self-hosted, Linux, ARM64, ohpcd, arm") || !strings.Contains(text, statePath) {
		t.Errorf("stdout = %q", text)
	}
	if key.Public().N.Cmp(o.Key.Public().N) != 0 {
		t.Error("the stored private key is not the one registered")
	}

	// --json：结构化输出。
	f2 := &fakeGithubRegister{}
	tokenFile = writeGithubToken(t, dir)
	p.tokenFile, p.json, p.stateDir = tokenFile, true, filepath.Join(dir, "state-json")
	out.Reset()
	errOut.Reset()
	if code := githubRegister(context.Background(), p, f2.deps(), &out, &errOut); code != exitOK {
		t.Fatalf("code = %d: %s", code, errOut.String())
	}
	var js map[string]any
	if err := json.Unmarshal([]byte(out.String()), &js); err != nil {
		t.Fatalf("stdout = %q (%v)", out.String(), err)
	}
	if js["registered"] != true || js["name"] != "box-1" || js["flow"] != ghsource.FlowV2 || js["repo"] != "https://github.com/o/r" {
		t.Errorf("json = %v", js)
	}
}

func TestGithubRegisterCommandRefuses(t *testing.T) {
	dir := t.TempDir()
	base := githubRegisterParams{repo: "https://github.com/o/r", name: "box-1", osLabel: "Linux", archLabel: "X64",
		stateDir: filepath.Join(dir, "state"), logLevel: "info"}
	var out, errOut strings.Builder

	// 必填的三个参数缺一个：用法错误，不发请求。
	for _, drop := range []func(*githubRegisterParams){
		func(p *githubRegisterParams) { p.repo = "" },
		func(p *githubRegisterParams) { p.name = "" },
		func(p *githubRegisterParams) { p.tokenFile = "" },
	} {
		p := base
		drop(&p)
		f := &fakeGithubRegister{}
		if code := githubRegister(context.Background(), p, f.deps(), &out, &errOut); code != exitUsage || f.calls != 0 {
			t.Errorf("code = %d, calls = %d", code, f.calls)
		}
	}

	// 日志级别不认识。
	p := base
	p.logLevel, p.tokenFile = "loud", writeGithubToken(t, dir)
	if code := githubRegister(context.Background(), p, (&fakeGithubRegister{}).deps(), &out, &errOut); code != exitConfig {
		t.Errorf("code = %d", code)
	}

	// 令牌文件：不存在、是目录、是空的、不止一行，都是本地环境不对；不发请求。
	for name, setup := range map[string]func() string{
		"missing": func() string { return filepath.Join(dir, "nope.token") },
		"empty": func() string {
			path := filepath.Join(dir, "empty.token")
			_ = os.WriteFile(path, nil, 0o600)
			return path
		},
		"two lines": func() string {
			path := filepath.Join(dir, "two.token")
			_ = os.WriteFile(path, []byte("first\nsecond\n"), 0o600)
			return path
		},
		"too big": func() string {
			path := filepath.Join(dir, "big.token")
			_ = os.WriteFile(path, []byte(strings.Repeat("a", githubTokenFileMax+1)), 0o600)
			return path
		},
	} {
		p := base
		p.tokenFile = setup()
		f := &fakeGithubRegister{}
		errOut.Reset()
		if code := githubRegister(context.Background(), p, f.deps(), &out, &errOut); code != exitConfig || f.calls != 0 {
			t.Errorf("%s: code = %d, calls = %d", name, code, f.calls)
		}
	}
	p = base
	p.tokenFile = dir
	if code := githubRegister(context.Background(), p, (&fakeGithubRegister{}).deps(), &out, &errOut); code != exitConfig {
		t.Errorf("directory as token file: code = %d", code)
	}
	// 令牌文件是符号链接：不读（链接指向哪里不由这里把关）。建不了符号链接的平台上没有这一条。
	if link := filepath.Join(dir, "link.token"); os.Symlink(writeGithubToken(t, dir), link) == nil {
		p := base
		p.tokenFile = link
		f := &fakeGithubRegister{}
		if code := githubRegister(context.Background(), p, f.deps(), &out, &errOut); code != exitConfig || f.calls != 0 {
			t.Errorf("symlinked token file: code = %d, calls = %d", code, f.calls)
		}
	} else {
		t.Log("cannot create a symlink on this platform; the symlink case is not exercised")
	}
	if runtime.GOOS != "windows" {
		p := base
		p.tokenFile = writeGithubToken(t, dir)
		if err := os.Chmod(p.tokenFile, 0o644); err != nil {
			t.Fatal(err)
		}
		if code := githubRegister(context.Background(), p, (&fakeGithubRegister{}).deps(), &out, &errOut); code != exitConfig || !strings.Contains(errOut.String(), "644") {
			t.Errorf("wide token file: code = %d, stderr = %q", code, errOut.String())
		}
	}

	// 状态目录里已经有一份登记：不再登记，令牌文件留着。
	p = base
	p.tokenFile = writeGithubToken(t, dir)
	if err := ghsource.SaveRegistration(filepath.Join(p.stateDir, ghsource.CredentialFileName), savedRegistration(), mustKey(t)); err != nil {
		t.Fatal(err)
	}
	f := &fakeGithubRegister{}
	if code := githubRegister(context.Background(), p, f.deps(), &out, &errOut); code != exitConfig || f.calls != 0 || f.hidden != 0 {
		t.Fatalf("code = %d, calls = %d", code, f.calls)
	}
	if _, err := os.Stat(p.tokenFile); err != nil {
		t.Errorf("the token file should be kept: %v", err)
	}
	if !strings.Contains(errOut.String(), "github forget") {
		t.Errorf("stderr should say how to start over: %q", errOut.String())
	}
}

func TestGithubRegisterCommandFailures(t *testing.T) {
	dir := t.TempDir()
	// GitHub 上已有同名 runner：令牌文件留着（换一个名字就能重试）。
	p := githubRegisterParams{repo: "https://github.com/o/r", name: "box-1", osLabel: "Linux", archLabel: "X64",
		stateDir: filepath.Join(dir, "state-a"), logLevel: "error"}
	p.tokenFile = writeGithubToken(t, dir)
	var out, errOut strings.Builder
	f := &fakeGithubRegister{err: ghsource.ErrExists}
	if code := githubRegister(context.Background(), p, f.deps(), &out, &errOut); code != exitInfra || !strings.Contains(errOut.String(), "同名") {
		t.Fatalf("code = %d, stderr = %q", code, errOut.String())
	}
	if _, err := os.Stat(p.tokenFile); err != nil {
		t.Errorf("the token file should be kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.stateDir, ghsource.CredentialFileName)); !os.IsNotExist(err) {
		t.Errorf("nothing should be saved: %v", err)
	}
	// 输入不合法（名字、标签）：算配置问题。
	f = &fakeGithubRegister{err: errors.Join(ghsource.ErrInvalidInput, errors.New("bad label"))}
	if code := githubRegister(context.Background(), p, f.deps(), &out, &errOut); code != exitConfig {
		t.Fatalf("code = %d", code)
	}
	// 隐藏进程失败只告警，登记照做。
	f = &fakeGithubRegister{}
	f2 := f.deps()
	f2.hide = func() error { return errors.New("prctl failed") }
	if code := githubRegister(context.Background(), p, f2, &out, &errOut); code != exitOK {
		t.Fatalf("code = %d, stderr = %q", code, errOut.String())
	}
}

func TestGithubForgetCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ghsource.CredentialFileName)
	var out, errOut strings.Builder
	// 本来就没有登记。
	if code := githubForget(path, false, os.Remove, &out, &errOut); code != exitOK || !strings.Contains(out.String(), "没有") {
		t.Fatalf("code = %d, stdout = %q", code, out.String())
	}
	out.Reset()
	if code := githubForget(path, true, os.Remove, &out, &errOut); code != exitOK || !strings.Contains(out.String(), `"registered":false`) {
		t.Fatalf("code = %d, stdout = %q", code, out.String())
	}
	// 有登记：删除。
	key := mustKey(t)
	if err := ghsource.SaveRegistration(path, savedRegistration(), key); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := githubForget(path, false, os.Remove, &out, &errOut); code != exitOK || !strings.Contains(out.String(), "old-1") {
		t.Fatalf("code = %d, stdout = %q", code, out.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the file should be gone: %v", err)
	}
	// 删不掉：报失败。
	if err := ghsource.SaveRegistration(path, savedRegistration(), key); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if code := githubForget(path, false, func(string) error { return errors.New("disk full") }, &out, &errOut); code != exitInfra {
		t.Errorf("code = %d", code)
	}
	// 读不出来的登记文件：不删；说明怎么办（不然 github register 那边的提示指回这里，两条提示互相指向）。
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if code := githubForget(path, false, func(string) error { return errors.New("must not be called") }, &out, &errOut); code != exitConfig {
		t.Errorf("code = %d", code)
	}
	if text := errOut.String(); !strings.Contains(text, "手工删除") || !strings.Contains(text, path) || !strings.Contains(text, "0600") {
		t.Errorf("读不出来的登记文件没有说明怎么办：%q", text)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{}" {
		t.Errorf("读不出来的登记文件被改动了：%q %v", data, err)
	}
}

// 保存登记时被强行结束留下的临时文件（里面有私钥）：忘记登记时一并删掉；本来就没有登记时也删。
func TestGithubForgetRemovesLeftoverTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ghsource.CredentialFileName)
	left := filepath.Join(dir, ghsource.CredentialFileName+".123.tmp")
	if err := os.WriteFile(left, []byte("half of a registration"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if code := githubForget(path, false, os.Remove, &out, &errOut); code != exitOK {
		t.Fatalf("code = %d", code)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("the leftover temporary file should be gone: %v", err)
	}
	if err := os.WriteFile(left, []byte("half of a registration"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ghsource.SaveRegistration(path, savedRegistration(), mustKey(t)); err != nil {
		t.Fatal(err)
	}
	if code := githubForget(path, false, os.Remove, &out, &errOut); code != exitOK {
		t.Fatalf("code = %d", code)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("the leftover temporary file should be gone: %v", err)
	}
}

// 重新登记时也删掉保存登记留下的临时文件：只有 github forget 清理的话，再次登记成功之后上一次留下的那份原样留着。
func TestGithubRegisterRemovesLeftoverTempFiles(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	left := filepath.Join(stateDir, ghsource.CredentialFileName+".123.tmp")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(left, []byte("half of a registration"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := githubRegisterParams{repo: "https://github.com/o/r", name: "box-1", osLabel: "Linux", archLabel: "X64",
		tokenFile: writeGithubToken(t, dir), stateDir: stateDir, logLevel: "info"}
	var out, errOut strings.Builder
	if code := githubRegister(context.Background(), p, (&fakeGithubRegister{}).deps(), &out, &errOut); code != exitOK {
		t.Fatalf("code = %d\n%s%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Errorf("重新登记之后，上一次留下的临时文件应该删掉：%v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, ghsource.CredentialFileName)); err != nil {
		t.Errorf("登记结果没有保存：%v", err)
	}
	// 删不掉只提示，登记照做（换一个还没有登记的状态目录）。
	stateDir = filepath.Join(dir, "state-2")
	left = filepath.Join(stateDir, ghsource.CredentialFileName+".123.tmp")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(left, []byte("half of a registration"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.stateDir = stateDir
	p.tokenFile = writeGithubToken(t, dir)
	deps := (&fakeGithubRegister{}).deps()
	realRemove := deps.remove
	deps.remove = func(name string) error {
		if strings.HasSuffix(name, ".tmp") {
			return errors.New("disk full")
		}
		return realRemove(name)
	}
	out.Reset()
	errOut.Reset()
	if code := githubRegister(context.Background(), p, deps, &out, &errOut); code != exitOK {
		t.Fatalf("code = %d\n%s%s", code, out.String(), errOut.String())
	} else if !strings.Contains(errOut.String(), "没有删掉保存登记时留下的临时文件") {
		t.Errorf("删不掉时没有提示：%q", errOut.String())
	}
}

func TestGithubDispatch(t *testing.T) {
	var out, errOut strings.Builder
	for _, args := range [][]string{{"github"}, {"github", "nope"}} {
		if code := run(args, &out, &errOut); code != exitUsage {
			t.Errorf("%v: code = %d", args, code)
		}
	}
	if code := run([]string{"github", "register"}, &out, &errOut); code != exitUsage {
		t.Errorf("register without flags: code = %d", code)
	}
}
