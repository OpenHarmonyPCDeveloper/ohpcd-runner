// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 控制面地址的协议规则（安全复查 R5-07）落到命令行上：
//   - 不在本机的控制面用明文 http：没放行是配置错误（退出码 4，见 TestRunRefusesPlainHTTPOffTheLoopback）；
//   - 用 --allow-insecure-http 或 OHPCD_RUNNER_ALLOW_INSECURE_HTTP=1 放行：能启动，启动日志里有一条警告；
//   - https、本机（回环地址）上的 http：照常启动，没有这条警告——放行开关对它们没有影响。
//
// 启动日志走 stderr（没给 --log-file 时）；它是异步写的，组装完要把队列关掉才全部写出。
func TestInsecureHTTPWarningIsLoggedWhenAllowed(t *testing.T) {
	for _, k := range []string{"URL", "ALLOW_INSECURE_HTTP", "STATE_DIR", "WORK_ROOT", "LOG_LEVEL", "EXECUTOR", "TASK_TYPES", "HOSTNAME"} {
		os.Unsetenv(config.EnvPrefix + k)
	}
	const warning = "控制面不在本机，却用着明文 http"
	cases := []struct {
		name     string
		url      string
		allowEnv string // OHPCD_RUNNER_ALLOW_INSECURE_HTTP 的值；空 = 不设这个变量
		extra    []string
		wantWarn bool
	}{
		{name: "局域网 http，参数放行", url: "http://10.20.30.40:3100", extra: []string{"--allow-insecure-http"}, wantWarn: true},
		{name: "局域网 http，环境变量放行", url: "http://10.20.30.40:3100", allowEnv: "1", wantWarn: true},
		{name: "局域网 https", url: "https://10.20.30.40:3100"},
		{name: "局域网 https，带着放行开关", url: "https://10.20.30.40:3100", extra: []string{"--allow-insecure-http"}},
		{name: "本机 http", url: "http://127.0.0.1:8091"},
		{name: "本机 http，带着放行开关", url: "http://127.0.0.1:8091", extra: []string{"--allow-insecure-http"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			os.Unsetenv(config.EnvPrefix + "ALLOW_INSECURE_HTTP")
			if c.allowEnv != "" {
				t.Setenv(config.EnvPrefix+"ALLOW_INSECURE_HTTP", c.allowEnv)
			}
			dir := t.TempDir()
			args := append([]string{"--url", c.url, "--state-dir", dir, "--work-root", filepath.Join(dir, "work")}, c.extra...)

			// 启动日志写进一根管道，另一头收下来
			pipeRead, pipeWrite, err := os.Pipe()
			if err != nil {
				t.Fatalf("建管道: %v", err)
			}
			stderr := os.Stderr
			os.Stderr = pipeWrite
			cli, err := newCLI("run", args)
			var st *stack
			if err == nil {
				st, err = cli.assemble(true)
			}
			os.Stderr = stderr
			var logged bytes.Buffer
			written := make(chan struct{})
			go func() {
				_, _ = io.Copy(&logged, pipeRead)
				close(written)
			}()
			if err != nil {
				_ = pipeWrite.Close()
				<-written
				_ = pipeRead.Close()
				t.Fatalf("组装: %v", err)
			}
			st.cleanup() // 日志队列关掉，后面的行才全部写完；写完之前管道的写端不能关
			_ = pipeWrite.Close()
			<-written
			_ = pipeRead.Close()
			if !strings.Contains(logged.String(), "隔离后端已选定") { // 每次启动都有的那一行：证明确实收到了启动日志
				t.Fatalf("没有收到启动日志：%q", logged.String())
			}
			if got := strings.Contains(logged.String(), warning); got != c.wantWarn {
				t.Errorf("启动日志里有没有警告 = %v（要 %v）。日志： %s", got, c.wantWarn, logged.String())
			}
		})
	}
}

// run 子命令：不在本机的明文地址没放行 → 配置错误，退出码 4，报错里说清楚怎么办，并且不回显地址。
func TestRunRefusesPlainHTTPOffTheLoopback(t *testing.T) {
	os.Unsetenv(config.EnvPrefix + "ALLOW_INSECURE_HTTP")
	os.Unsetenv(config.EnvPrefix + "URL")
	var stderr strings.Builder
	code := run([]string{"run", "--url", "http://control.internal:3100", "--state-dir", t.TempDir()}, io.Discard, &stderr)
	if code != exitConfig {
		t.Errorf("退出码 = %d（要 %d）；stderr：%s", code, exitConfig, stderr.String())
	}
	text := stderr.String()
	if !strings.Contains(text, "https") || !strings.Contains(text, "--allow-insecure-http") {
		t.Errorf("报错里没说清楚怎么办：%s", text)
	}
	if strings.Contains(text, "control.internal") {
		t.Errorf("报错不该回显控制面地址：%s", text)
	}
	// 同一条命令带上放行开关就不是配置错误了（后面才会因为控制面连不上而退出，与这里无关）
	cli, err := newCLI("run", []string{"--url", "http://control.internal:3100", "--state-dir", t.TempDir(), "--allow-insecure-http", "--log-level", "error"})
	if err != nil {
		t.Fatalf("解析参数: %v", err)
	}
	if _, err := cli.assemble(true); err != nil {
		t.Errorf("带了 --allow-insecure-http 不该是配置错误：%v", err)
	}
}

// 用法里写着这条规则和放行的办法。
func TestUsageMentionsTheHTTPSRule(t *testing.T) {
	var w strings.Builder
	usage(&w)
	for _, word := range []string{"--allow-insecure-http", config.EnvPrefix + "ALLOW_INSECURE_HTTP=1", "必须用 https"} {
		if !strings.Contains(w.String(), word) {
			t.Errorf("用法里没有 %q", word)
		}
	}
}

// 直连取源码允许名单里追加的主机（协议 §3.23）：环境变量 OHPCD_RUNNER_SOURCE_HOSTS 给缺省值，--source-hosts 覆盖它；
// 写法不对是配置错误（退出码 4）；用法里写着这个参数与缺省的那几个主机名。
func TestSourceHostsFlag(t *testing.T) {
	t.Setenv(config.EnvPrefix+"SOURCE_HOSTS", "git.example.com:8443, Forge.Example")
	args := func(extra ...string) []string {
		return append([]string{"--url", "https://control:8091", "--state-dir", t.TempDir()}, extra...)
	}
	cli, err := newCLI("run", args())
	if err != nil {
		t.Fatalf("解析参数: %v", err)
	}
	if err := cli.cfg.Validate(true); err != nil {
		t.Fatalf("合法配置不该报错：%v", err)
	}
	if !reflect.DeepEqual(cli.cfg.SourceHosts, []string{"git.example.com:8443", "forge.example"}) {
		t.Errorf("环境变量给的追加项不对：%v", cli.cfg.SourceHosts)
	}
	cli, err = newCLI("run", args("--source-hosts", "a.example.com, b.example.com"))
	if err != nil {
		t.Fatalf("解析参数: %v", err)
	}
	if err := cli.cfg.Validate(true); err != nil {
		t.Fatalf("合法配置不该报错：%v", err)
	}
	if !reflect.DeepEqual(cli.cfg.SourceHosts, []string{"a.example.com", "b.example.com"}) {
		t.Errorf("命令行参数应覆盖环境变量：%v", cli.cfg.SourceHosts)
	}
	// 写法不对：配置错误，退出码 4，报错里说这一项怎么写
	var stderr strings.Builder
	code := run([]string{"run", "--url", "https://control:8091", "--state-dir", t.TempDir(), "--source-hosts", "https://git.example.com"},
		io.Discard, &stderr)
	if code != exitConfig {
		t.Errorf("退出码 = %d（要 %d）；stderr：%s", code, exitConfig, stderr.String())
	}
	if text := stderr.String(); !strings.Contains(text, "--source-hosts") || !strings.Contains(text, "主机名") {
		t.Errorf("报错里没说清楚这一项怎么写：%s", text)
	}
	var w strings.Builder
	usage(&w)
	for _, word := range []string{"--source-hosts", config.EnvPrefix + "SOURCE_HOSTS", "github.com", "codeload.github.com", "atomgit.com"} {
		if !strings.Contains(w.String(), word) {
			t.Errorf("用法里没有 %q", word)
		}
	}
}

// 控制面地址里带着用户名与口令（安全审计 R-06）：按配置错误拒绝（退出码 4），报错里说清楚地址该怎么写；
// 标准输出（文本与 JSON）和标准错误里都不出现地址里的口令。用例里的口令是占位值，不是真实口令。
func TestControlURLWithUserInfoIsConfigError(t *testing.T) {
	withoutRunnerEnv(t)
	const placeholder = "PLACEHOLDER-NOT-A-REAL-PASSWORD"
	raw := "https://placeholder-admin:" + placeholder + "@control.example.invalid"
	for _, sub := range []string{"status", "register", "self-check", "run"} {
		t.Run(sub, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run([]string{sub, "--url", raw, "--state-dir", t.TempDir(), "--work-root", filepath.Join(t.TempDir(), "work"), "--hostname", "test-host"}, &out, &errOut)
			if code != exitConfig {
				t.Errorf("退出码 = %d（要 %d）；stdout：%s；stderr：%s", code, exitConfig, out.String(), errOut.String())
			}
			for name, text := range map[string]string{"stdout": out.String(), "stderr": errOut.String()} {
				if strings.Contains(text, placeholder) {
					t.Errorf("%s 里出现了地址里的口令：%s", name, text)
				}
			}
			if text := errOut.String(); !strings.Contains(text, "用户名与口令") || !strings.Contains(text, "http(s)://主机[:端口]") {
				t.Errorf("报错里没说清楚地址该怎么写：%s", text)
			}
		})
	}
}

// 旧的身份文件里如果存着带口令的地址（配置校验拒绝这种写法之前的版本留下的），status 的文本输出与 --json 输出里
// 口令都打了码；没有用户信息的地址原样给出。
func TestStatusRedactsControlAddress(t *testing.T) {
	withoutRunnerEnv(t)
	const (
		user        = "placeholder-user"
		placeholder = "placeholder-password"
	)
	state := filepath.Join(t.TempDir(), "state")
	recorded := "https://" + user + ":" + placeholder + "@old-control.example.invalid"
	if err := (&secrets.FileStore{Path: filepath.Join(state, "worker.json")}).Save(&secrets.Identity{
		WorkerID: "wk-old", TenantID: "tenant-test", WorkerToken: "placeholder-old-worker-token",
		ExpiresAt: time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339), HeartbeatIntervalSec: 1,
		Hostname: "test-host", IsolationLevel: "none",
		Version: protocol.Version13, RegisteredAt: time.Now().UTC().Format(time.RFC3339), ControlEndpoint: recorded,
	}); err != nil {
		t.Fatal(err)
	}
	const now = "https://new-control.example.invalid"
	var text, errOut bytes.Buffer
	if code := cmdStatus([]string{"--url", now, "--state-dir", state, "--work-root", filepath.Join(t.TempDir(), "work"), "--hostname", "test-host"}, &text, &errOut); code != exitOK {
		t.Fatalf("status 的退出码应为 %d，实际 %d；stderr：%s", exitOK, code, errOut.String())
	}
	if out := text.String(); !strings.Contains(out, "控制面   "+now) || !strings.Contains(out, "身份记录里是 https://"+user+":xxxxx@old-control.example.invalid") {
		t.Errorf("status 的文本输出不对：%s", out)
	}
	if strings.Contains(text.String(), placeholder) || strings.Contains(errOut.String(), placeholder) {
		t.Errorf("status 的输出里出现了身份记录里的口令：%s", text.String())
	}

	var out bytes.Buffer
	code := cmdStatus([]string{"--json", "--url", now, "--state-dir", state, "--work-root", filepath.Join(t.TempDir(), "work"), "--hostname", "test-host"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("status --json 的退出码应为 %d，实际 %d；stderr：%s", exitOK, code, errOut.String())
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("status --json 的输出不是 JSON：%v", err)
	}
	if m["control_url"] != now {
		t.Errorf("control_url 应为 %q，实际 %#v", now, m["control_url"])
	}
	if strings.Contains(out.String(), placeholder) {
		t.Errorf("status --json 的输出里出现了身份记录里的口令：%s", out.String())
	}
}
