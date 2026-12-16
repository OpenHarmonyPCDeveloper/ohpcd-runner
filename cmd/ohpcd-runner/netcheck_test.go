// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// tlsPEM 起一个只做握手的本地 TLS 测试服务，返回它的地址与证书（PEM）。证书是签给 example.com 与 127.0.0.1 的。
func tlsPEM(t *testing.T) (addr string, certPEM []byte) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// runNetcheck 以给定的参数跑一次 netcheck 子命令，返回退出码、标准输出、标准错误。
func runNetcheck(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := cmdNetcheck(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// TestNetcheckExitCodes：退出码与「有没有不通过的项」一致——全部通过 0；有不通过的项 1；用法错误 2。
func TestNetcheckExitCodes(t *testing.T) {
	withoutRunnerEnv(t)
	addr, cert := tlsPEM(t)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	writeFile(t, bundle, string(cert))

	// 根证书文件里有测试服务的证书：握手通过，退出 0
	code, out, errOut := runNetcheck(t, "--ca-bundle", bundle, "--host", addr)
	if code != exitOK || !strings.Contains(out, "check_1_tls=ok ") || !strings.Contains(out, "ok=true") {
		t.Errorf("受信任时应通过（退出 0），实际退出 %d；输出：%s；stderr：%s", code, out, errOut)
	}
	// 同一服务，不信任它的证书：握手不通过，退出 1
	code, out, errOut = runNetcheck(t, "--host", addr)
	if code != exitNetcheckFailed || !strings.Contains(out, "check_1_tls_error=") || !strings.Contains(out, "ok=false") {
		t.Errorf("不受信任时应不通过（退出 1），实际退出 %d；输出：%s；stderr：%s", code, out, errOut)
	}
	// 地址写法不对：不通过，退出 1
	if code, out, _ := runNetcheck(t, "--url", "ftp://host.example/x"); code != exitNetcheckFailed || !strings.Contains(out, "check_1_error=") {
		t.Errorf("地址不合法时应不通过（退出 1），实际退出 %d；输出：%s", code, out)
	}
	// 用法错误：不认识的参数、多余的参数，退出 2，什么都不检查
	for _, args := range [][]string{{"--no-such-flag"}, {"extra"}, {"--host"}} {
		code, out, errOut := runNetcheck(t, args...)
		if code != exitUsage || out != "" || errOut == "" {
			t.Errorf("%v 应是用法错误（退出 2，输出里说明用法），实际退出 %d；stdout：%q；stderr：%q", args, code, out, errOut)
		}
	}
	// 未知子命令的提示里也带着用法
	var errOut2 bytes.Buffer
	if code := run([]string{"no-such-subcommand"}, io.Discard, &errOut2); code != exitUsage || !strings.Contains(errOut2.String(), "netcheck") {
		t.Errorf("未知子命令应退出 2 并打印用法，实际退出 %d；stderr：%s", code, errOut2.String())
	}
}

// TestNetcheckCaBundleFromEnv：--ca-bundle 的缺省值取环境变量 OHPCD_RUNNER_CA_BUNDLE（与启动参数一致）。
func TestNetcheckCaBundleFromEnv(t *testing.T) {
	withoutRunnerEnv(t)
	addr, cert := tlsPEM(t)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	writeFile(t, bundle, string(cert))
	t.Setenv(config.EnvPrefix+"CA_BUNDLE", bundle)
	code, out, _ := runNetcheck(t, "--host", addr)
	if code != exitOK || !strings.Contains(out, "ca_bundle="+bundle) || !strings.Contains(out, "trust=ca-bundle") {
		t.Errorf("环境变量给的根证书文件应生效（退出 0），实际退出 %d；输出：%s", code, out)
	}
}

// TestNetcheckOutputIsKeyValue：输出一行一个「键=值」；地址里的用户信息、口令、路径、查询串都不出现。
func TestNetcheckOutputIsKeyValue(t *testing.T) {
	withoutRunnerEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	raw := "http://placeholder-user:placeholder-password@" + srv.Listener.Addr().String() + "/private/path?token=placeholder-token"
	code, out, errOut := runNetcheck(t, "--url", raw, "--url", "ftp://placeholder-user:placeholder-password@host.example/x")
	if code != exitNetcheckFailed { // 第二个地址不合法
		t.Errorf("有不通过的项时应退出 1，实际 %d", code)
	}
	line := regexp.MustCompile(`(?m)^[a-z0-9_]+=.*$`)
	if n := len(line.FindAllString(out, -1)); n == 0 || n != len(strings.Split(strings.TrimSuffix(out, "\n"), "\n")) {
		t.Errorf("每一行都应是「键=值」，实际：\n%s", out)
	}
	for _, text := range []string{out, errOut} {
		for _, secret := range []string{"placeholder-user", "placeholder-password", "private/path", "placeholder-token"} {
			if strings.Contains(text, secret) {
				t.Errorf("输出里不应出现 %q：%s", secret, text)
			}
		}
	}
	if !strings.Contains(out, "check_1_target=http://"+srv.Listener.Addr().String()) || !strings.Contains(out, "check_1_tls=skipped") {
		t.Errorf("明文地址只做连接，输出里只有协议、主机、端口：%s", out)
	}
}

// TestLogRootCerts：Runner 启动时写一行系统根证书的情况；配了 --ca-bundle 时说明「只信这个文件」。
func TestLogRootCerts(t *testing.T) {
	var buf bytes.Buffer
	log := logx.New(&buf, logx.Info, nil)
	logRootCerts(log, "")
	if text := buf.String(); !strings.Contains(text, "system_roots") || !strings.Contains(text, "ssl_cert_file") {
		t.Errorf("启动日志里应有系统根证书的数量与来源，实际 %s", text)
	}
	buf.Reset()
	logRootCerts(log, "/example/ca.pem")
	if text := buf.String(); !strings.Contains(text, "--ca-bundle") || !strings.Contains(text, "/example/ca.pem") {
		t.Errorf("配了 --ca-bundle 时启动日志里应说明只信这个文件，实际 %s", text)
	}
}
