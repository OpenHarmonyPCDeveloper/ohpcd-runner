// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package netcheck

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTestCert 生成一张自签名的证书（PEM），只给测试用。
func newTestCert(t *testing.T, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// fakeEnv 是测试用的环境变量。
func fakeEnv(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

// kv 把输出读成一张表（后面的同名键覆盖前面的；检查项的键都带编号，不会重名）。
func kv(lines []string) map[string]string {
	m := map[string]string{}
	for _, l := range lines {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		m[k] = v
	}
	return m
}

// TestScanFindsCertsInDirectory：证书目录里有证书（也有不是证书的文件与子目录）时，报出这个目录与证书的数量。
func TestScanFindsCertsInDirectory(t *testing.T) {
	dir := t.TempDir()
	a, b := newTestCert(t, "test-root-a"), newTestCert(t, "test-root-b")
	mustWrite(t, filepath.Join(dir, "a.pem"), a)
	mustWrite(t, filepath.Join(dir, "b.pem"), b)
	mustWrite(t, filepath.Join(dir, "notes.txt"), []byte("not a certificate"))
	mustWrite(t, filepath.Join(dir, "dup.pem"), a) // 同一张证书出现两次：只算一次
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := Scan(Layout{Dirs: []string{dir}})
	if len(got) != 1 || !got[0].Dir || got[0].Path != dir {
		t.Fatalf("应报告这一个目录，实际 %+v", got)
	}
	if got[0].Certs != 2 || got[0].Files != 3 {
		t.Errorf("应有 2 张证书、3 个文件里有证书，实际 %+v", got[0])
	}
	if got[0].Err != "" {
		t.Errorf("读取不应出错，实际 %q", got[0].Err)
	}
}

// TestScanEmptyDirectoryReportsZero：目录为空时报告 0 张证书。
func TestScanEmptyDirectoryReportsZero(t *testing.T) {
	dir := t.TempDir()
	got := Scan(Layout{Dirs: []string{dir}})
	if len(got) != 1 || got[0].Certs != 0 || got[0].Files != 0 || got[0].Err != "" {
		t.Errorf("空目录应报告 0 张证书，实际 %+v", got)
	}
}

// TestScanIgnoresMissingLocations：不存在的位置不算来源。
func TestScanIgnoresMissingLocations(t *testing.T) {
	base := t.TempDir()
	got := Scan(Layout{
		Files: []string{filepath.Join(base, "nope.pem")},
		Dirs:  []string{filepath.Join(base, "no-dir")},
	})
	if len(got) != 0 {
		t.Errorf("不存在的位置不应列出，实际 %+v", got)
	}
}

// TestLayoutForEnvPointsElsewhere：环境变量把证书位置改到别处时，按环境变量报告（第三种情况）。
func TestLayoutForEnvPointsElsewhere(t *testing.T) {
	base := t.TempDir()
	other := filepath.Join(base, "other-certs")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(other, "root.pem"), newTestCert(t, "elsewhere-root"))
	single := filepath.Join(base, "one.pem")
	mustWrite(t, single, newTestCert(t, "single-root"))

	getenv := fakeEnv(map[string]string{CertFileEnv: single, CertDirEnv: other})
	l := LayoutFor(getenv)
	if len(l.Files) != 1 || l.Files[0] != single || len(l.Dirs) != 1 || l.Dirs[0] != other {
		t.Fatalf("位置应按环境变量来，实际 %+v", l)
	}
	got := Scan(l)
	var files, dirs int
	for _, s := range got {
		if s.Certs != 1 {
			t.Errorf("%s 应有 1 张证书，实际 %+v", s.Path, s)
		}
		if s.Dir {
			dirs++
		} else {
			files++
		}
	}
	if files != 1 || dirs != 1 {
		t.Errorf("应报告环境变量指定的一个文件与一个目录，实际 %+v", got)
	}

	// 不设环境变量时取默认位置
	if d := LayoutFor(fakeEnv(nil)); len(d.Files) != len(DefaultCertFiles) || len(d.Dirs) != len(DefaultCertDirs) {
		t.Errorf("没有环境变量时应取默认位置，实际 %+v", d)
	}
}

// TestScanStopsAtFirstFile：默认的几个文件按顺序找，读到第一个就停（与 Go 的做法一致）。
func TestScanStopsAtFirstFile(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "first.pem"), filepath.Join(base, "second.pem")
	mustWrite(t, first, newTestCert(t, "first"))
	mustWrite(t, second, newTestCert(t, "second"))
	got := Scan(Layout{Files: []string{filepath.Join(base, "missing.pem"), first, second}})
	if len(got) != 1 || got[0].Path != first || got[0].Certs != 1 {
		t.Errorf("应只报告找到的第一个文件，实际 %+v", got)
	}
}

func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

/* ───────── Run ───────── */

// tlsServer 起一个只做 TLS 握手的本地测试服务，返回它的地址与证书（PEM）。
func tlsServer(t *testing.T) (addr string, certPEM []byte) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.TLS.Certificates[0].Certificate[0]})
}

// TestRunHandshakeTrustedWithBundle：本地 TLS 测试服务的证书放进 --ca-bundle 时，握手通过证书校验。
func TestRunHandshakeTrustedWithBundle(t *testing.T) {
	addr, cert := tlsServer(t)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	mustWrite(t, bundle, cert)
	rep := Run(Options{CABundlePath: bundle, Hosts: []string{addr}, Timeout: 5 * time.Second, Getenv: fakeEnv(nil)})
	m := kv(rep.Lines)
	if m["check_1_target"] != "https://"+addr || m["check_1_connect"] != "ok" {
		t.Errorf("应连上测试服务，实际输出：%s", strings.Join(rep.Lines, "\n"))
	}
	if !strings.HasPrefix(m["check_1_tls"], "ok ") {
		t.Errorf("证书在根证书文件里，握手应通过，实际 %q（全部输出：%s）", m["check_1_tls"], strings.Join(rep.Lines, "\n"))
	}
	if m["ca_bundle_certs"] != "1" || m["trust"] != "ca-bundle" || m["roots_ok"] != "true" {
		t.Errorf("信任应来自根证书文件，实际 %s", strings.Join(rep.Lines, "\n"))
	}
	if !rep.OK || m["failed"] != "0" {
		t.Errorf("应全部通过，实际 %+v", rep)
	}
}

// TestRunHandshakeUntrustedWithoutBundle：同一服务，不信任它的证书时握手不通过，退出码为非 0。
func TestRunHandshakeUntrustedWithoutBundle(t *testing.T) {
	addr, _ := tlsServer(t)
	rep := Run(Options{URLs: []string{"https://" + addr + "/api?x=1"}, Timeout: 5 * time.Second, Getenv: fakeEnv(nil)})
	m := kv(rep.Lines)
	if m["check_1_connect"] != "ok" {
		t.Errorf("连接应成功，实际 %s", strings.Join(rep.Lines, "\n"))
	}
	if _, ok := m["check_1_tls_error"]; !ok || m["check_1_tls"] == "ok" {
		t.Errorf("证书不受信任时握手应失败，实际 %s", strings.Join(rep.Lines, "\n"))
	}
	if rep.OK || m["ok"] != "false" || m["failed"] == "0" {
		t.Errorf("有不通过的项时不应通过，实际 %+v", rep)
	}
}

// TestRunHandshakeVerifiesHostName：地址里写的是域名时，按证书里的域名校验——名字对得上就通过，对不上就不通过。
// （本地测试服务的证书是签给 example.com 的；解析与连接由测试替换，都指到本地测试服务。）
func TestRunHandshakeVerifiesHostName(t *testing.T) {
	addr, cert := tlsServer(t)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	mustWrite(t, bundle, cert)
	run := func(host string) Report {
		return Run(Options{
			CABundlePath: bundle, Hosts: []string{host}, Timeout: 5 * time.Second, Getenv: fakeEnv(nil),
			LookupIP: func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
			},
			Dial: func(ctx context.Context, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", addr)
			},
		})
	}
	if m := kv(run("example.com").Lines); !strings.HasPrefix(m["check_1_tls"], "ok ") || m["check_1_addresses"] != "1" {
		t.Errorf("域名与证书一致时握手应通过，实际 %s", strings.Join(run("example.com").Lines, "\n"))
	}
	bad := run("wrong.example")
	m := kv(bad.Lines)
	_, tlsFailed := m["check_1_tls_error"]
	if m["check_1_connect"] != "ok" || !tlsFailed || bad.OK {
		t.Errorf("域名与证书不一致时握手应失败，实际 %s", strings.Join(bad.Lines, "\n"))
	}
}

// TestRunFailureKeysMatchExit：每一项失败都有一个 *_error 键，failed 的个数与它们一样，ok 与之一致。
func TestRunFailureKeysMatchExit(t *testing.T) {
	addr, _ := tlsServer(t)
	bad := Options{URLs: []string{"https://" + addr}, Hosts: []string{"127.0.0.1:1"}, Timeout: 2 * time.Second, Getenv: fakeEnv(nil), systemRoots: fakeRoots(1)}
	bad.Dial = func(context.Context, string) (net.Conn, error) { return nil, errors.New("模拟：连不上") }
	rep := Run(bad)
	m := kv(rep.Lines)
	for _, k := range []string{"check_1_connect_error", "check_2_connect_error"} {
		if v, ok := m[k]; !ok || !strings.Contains(v, "模拟：连不上") {
			t.Errorf("应有 %s（连不上的原因），实际 %s", k, strings.Join(rep.Lines, "\n"))
		}
	}
	n := 0
	for k := range m {
		if strings.HasPrefix(k, "check_") && strings.HasSuffix(k, "_error") {
			n++
		}
	}
	if n == 0 || m["failed"] != strconv.Itoa(n) || rep.OK != (n == 0) || m["ok"] != strconv.FormatBool(n == 0) {
		t.Errorf("failed 应与检查项的失败数一致（%d），实际 %s", n, strings.Join(rep.Lines, "\n"))
	}
	if m["check_1_tls"] != "skipped" || m["check_2_tls"] != "skipped" {
		t.Errorf("连不上时不做握手，实际 %s", strings.Join(rep.Lines, "\n"))
	}
}

// TestRunDnsFailure：域名解析不到时写 dns_error，后面两项不做。
func TestRunDnsFailure(t *testing.T) {
	rep := Run(Options{
		Hosts:  []string{"no-such-host.invalid"},
		Getenv: fakeEnv(nil),
		LookupIP: func(context.Context, string) ([]net.IPAddr, error) {
			return nil, errors.New("模拟：解析不到")
		},
	})
	m := kv(rep.Lines)
	if !strings.Contains(m["check_1_dns_error"], "解析不到") || m["check_1_connect"] != "skipped" || m["check_1_tls"] != "skipped" || rep.OK {
		t.Errorf("解析失败时应只报解析这一项，实际 %s", strings.Join(rep.Lines, "\n"))
	}
}

// TestRunDnsCountsAddresses：解析到的地址个数要报出来。
func TestRunDnsCountsAddresses(t *testing.T) {
	rep := Run(Options{
		Hosts:  []string{"worker.example:443"},
		Getenv: fakeEnv(nil),
		LookupIP: func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}, {IP: net.ParseIP("192.0.2.11")}}, nil
		},
		Dial: func(context.Context, string) (net.Conn, error) { return nil, errors.New("模拟：连不上") },
	})
	if m := kv(rep.Lines); m["check_1_addresses"] != "2" || m["check_1_dns"] != "ok" {
		t.Errorf("应报出解析到 2 个地址，实际 %s", strings.Join(rep.Lines, "\n"))
	}
}

// TestRunHidesUserInfoAndPath：输出里只有协议、主机、端口——地址里的用户信息、路径、查询串都不写。
func TestRunHidesUserInfoAndPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	raw := "http://placeholder-user:placeholder-password@" + srv.Listener.Addr().String() + "/private/path?token=placeholder-token"
	rep := Run(Options{URLs: []string{raw}, Timeout: 5 * time.Second, Getenv: fakeEnv(nil)})
	all := strings.Join(rep.Lines, "\n")
	for _, secret := range []string{"placeholder-user", "placeholder-password", "private/path", "placeholder-token"} {
		if strings.Contains(all, secret) {
			t.Errorf("输出里不应出现 %q：%s", secret, all)
		}
	}
	if m := kv(rep.Lines); m["check_1_target"] != "http://"+srv.Listener.Addr().String() || m["check_1_tls"] != "skipped" || !rep.OK {
		t.Errorf("明文 http 地址只做连接，实际 %s", all)
	}
}

// TestRunRejectsBadAddressWithoutEcho：地址写法不对时只说哪一部分不对（解析与连接都不做）。
func TestRunRejectsBadAddressWithoutEcho(t *testing.T) {
	lookups := 0
	rep := Run(Options{
		URLs:   []string{"ftp://placeholder-user:placeholder-password@host.example/x"},
		Hosts:  []string{"host.example:not-a-port", "", "[::1"},
		Getenv: fakeEnv(nil),
		LookupIP: func(context.Context, string) ([]net.IPAddr, error) {
			lookups++
			return nil, errors.New("不应解析")
		},
	})
	all := strings.Join(rep.Lines, "\n")
	m := kv(rep.Lines)
	for _, secret := range []string{"placeholder-user", "placeholder-password"} {
		if strings.Contains(all, secret) {
			t.Errorf("输出里不应出现 %q：%s", secret, all)
		}
	}
	if !strings.Contains(m["check_1_error"], "协议不对") || !strings.Contains(m["check_2_error"], "端口不对") || !strings.Contains(m["check_3_error"], "主机名") || !strings.Contains(m["check_4_error"], "写法不对") {
		t.Errorf("应分别指出协议、端口、主机名、方括号的问题，实际 %s", all)
	}
	if rep.OK || m["checks"] != "4" || lookups != 0 {
		t.Errorf("有不合法的地址时不应通过、四个地址各占一个编号、都不去解析，实际 ok=%v checks=%q 解析 %d 次：%s", rep.OK, m["checks"], lookups, all)
	}
}

// fakeRoots 是测试用的「系统根证书读到了 n 个」。证书池的内容在这里用不到（这些用例里没有走系统根证书的握手）。
func fakeRoots(n int) func() (int, bool, *x509.CertPool) {
	return func() (int, bool, *x509.CertPool) { return n, true, x509.NewCertPool() }
}

// TestRunWithoutChecksPassesWhenRootsExist：不带地址时只看根证书：有根证书就通过。
func TestRunWithoutChecksPassesWhenRootsExist(t *testing.T) {
	rep := Run(Options{Getenv: fakeEnv(nil), systemRoots: fakeRoots(12)})
	m := kv(rep.Lines)
	if m["system_roots"] != "12" || m["roots_ok"] != "true" || !rep.OK || m["checks"] != "0" || m["failed"] != "0" {
		t.Errorf("应报告系统根证书的数量并通过，实际 %s", strings.Join(rep.Lines, "\n"))
	}
}

// TestRunWithoutRootsFails：一个系统根证书都没有读到时，roots_ok 失败并说明怎么办；信任来自 --ca-bundle 时不受影响。
func TestRunWithoutRootsFails(t *testing.T) {
	base := t.TempDir()
	env := fakeEnv(map[string]string{CertFileEnv: filepath.Join(base, "none.pem"), CertDirEnv: filepath.Join(base, "empty")})
	if err := os.Mkdir(filepath.Join(base, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	rep := Run(Options{Getenv: env, systemRoots: fakeRoots(0)})
	m := kv(rep.Lines)
	if m["ssl_cert_file"] != filepath.Join(base, "none.pem") || m["ssl_cert_dir"] != filepath.Join(base, "empty") {
		t.Errorf("应报出环境变量指定的位置，实际 %s", strings.Join(rep.Lines, "\n"))
	}
	if m["cert_sources"] != "0" || m["system_roots"] != "0" {
		t.Errorf("空目录不应提供证书，实际 %s", strings.Join(rep.Lines, "\n"))
	}
	if !strings.Contains(m["roots_ok"], "--ca-bundle") || rep.OK || m["failed"] != "1" {
		t.Errorf("没有根证书时 roots_ok 应失败并提示 --ca-bundle，实际 %s", strings.Join(rep.Lines, "\n"))
	}

	// 同样没有系统根证书，但给了根证书文件：信任来自它，这一项通过
	addr, cert := tlsServer(t)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	mustWrite(t, bundle, cert)
	rep = Run(Options{CABundlePath: bundle, Getenv: env, systemRoots: fakeRoots(0), Hosts: []string{addr}, Timeout: 5 * time.Second})
	if m := kv(rep.Lines); m["trust"] != "ca-bundle" || m["roots_ok"] != "true" || !rep.OK {
		t.Errorf("给了根证书文件时不应因没有系统根证书而失败，实际 %s", strings.Join(rep.Lines, "\n"))
	}
}

// TestRunReportedSourcesMatchGoOrder：来源清单里每一项都写了路径；目录来源写了文件数。
func TestRunReportedSourcesMatchGoOrder(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "root.pem"), newTestCert(t, "source-root"))
	mustWrite(t, filepath.Join(dir, "zz.txt"), []byte("junk"))
	rep := Run(Options{Getenv: fakeEnv(map[string]string{CertFileEnv: filepath.Join(dir, "none.pem"), CertDirEnv: dir})})
	m := kv(rep.Lines)
	if m["cert_sources"] != "1" || m["cert_source_1_path"] != dir || m["cert_source_1_dir"] != "true" || m["cert_source_1_files"] != "1" || m["cert_source_1_certs"] != "1" {
		t.Errorf("来源清单不对，实际 %s", strings.Join(rep.Lines, "\n"))
	}
	if m["system_roots"] == "" || m["trust"] != "system" || m["failed"] == "" || m["ok"] == "" {
		t.Errorf("应有 system_roots、trust、failed、ok 这几个键，实际 %s", strings.Join(rep.Lines, "\n"))
	}
}
