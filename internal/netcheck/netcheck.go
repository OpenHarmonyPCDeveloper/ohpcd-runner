// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package netcheck

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// DefaultTimeout 是每一次解析、连接、握手各自的上限。
const DefaultTimeout = 10 * time.Second

// Options 是一次自检的内容（对应命令行参数）。
type Options struct {
	// CABundlePath：--ca-bundle，根证书 PEM 文件。给了它，握手校验就只信这个文件里的证书（与 Runner 连控制面时一样），
	// 不再用系统根证书。
	CABundlePath string
	// URLs：--url，控制面地址的写法（http(s)://主机[:端口]…）。按与 Runner 启动参数相同的规则检查。
	URLs []string
	// Hosts：--host，主机名[:端口]（缺省端口 443）。
	Hosts []string
	// Timeout 是每一次解析、连接、握手各自的上限；<= 0 取 DefaultTimeout。
	Timeout time.Duration

	// 下面三项给测试替换。Getenv 为空时读真实的环境变量。
	Getenv   func(string) string
	LookupIP func(ctx context.Context, host string) ([]net.IPAddr, error)
	Dial     func(ctx context.Context, addr string) (net.Conn, error)

	// systemRoots 给测试替换「系统根证书读到了多少」（标准库在一个进程里只读一次，没法用环境变量把它改成 0）。
	// 只有不导出的字段，产品代码不设它：一律读真实情况。
	systemRoots func() (n int, known bool, pool *x509.CertPool)
}

// roots 是系统根证书的数量、能不能数出来、证书池。
func (o Options) roots() (int, bool, *x509.CertPool) {
	if o.systemRoots != nil {
		return o.systemRoots()
	}
	n, known := SystemRootCount()
	if !known {
		return n, false, nil
	}
	return n, true, SystemCertPool()
}

// Report 是一次自检的结果：Lines 是输出（一行一个「键=值」），OK 是「全部通过」。
type Report struct {
	Lines []string
	OK    bool
}

// line 是输出的一行。bad 为 true 的行是一项没有通过的检查（它的键以 _error 结尾）。
type line struct {
	key, value string
	bad        bool
}

type builder struct {
	lines []line
}

func (b *builder) add(key, value string) { b.lines = append(b.lines, line{key: key, value: value}) }
func (b *builder) bad(key, value string) {
	b.lines = append(b.lines, line{key: key, value: value, bad: true})
}

func (b *builder) report() Report {
	failed := 0
	for _, l := range b.lines {
		if l.bad {
			failed++
		}
	}
	// 汇总放在最后：先看到各项，再看到总数与结论
	b.add("failed", strconv.Itoa(failed))
	b.add("ok", strconv.FormatBool(failed == 0))
	out := make([]string, 0, len(b.lines))
	for _, l := range b.lines {
		out = append(out, l.key+"="+l.value)
	}
	return Report{Lines: out, OK: failed == 0}
}

// target 是一个要检查的地址。shown 是输出里写的写法：只有协议、主机、端口——地址里的用户信息、路径、查询串都不写。
type target struct {
	kind      string // url / host
	shown     string
	scheme    string
	host      string
	port      string
	ipLiteral bool // 地址里写的就是 IP：不用解析
}

// Run 做一次自检。
//
//  1. 系统根证书：标准库读到了多少个、从哪些位置读的（按它读取的顺序自己列一遍）、环境变量有没有把位置改到别处；
//  2. 给了 --ca-bundle 时：这个文件里有多少个证书；之后握手的信任来自它而不是系统根证书；
//  3. 每一个 --url / --host：域名解析、TCP 连接、TLS 握手（只握手，不发请求；校验用的主机名取地址里的主机名）。
func Run(opts Options) Report {
	b := &builder{}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	/* 系统根证书：数量与来源 */
	rootCount, rootKnown, rootPool := opts.roots()
	if rootKnown {
		b.add("system_roots", strconv.Itoa(rootCount))
	} else {
		b.add("system_roots", "unknown")
		b.add("system_roots_note", "根证书在系统密钥库里，数量未知（证书位置的清单只适用于类 Unix 系统）")
	}
	if f := strings.TrimSpace(getenv(CertFileEnv)); f != "" {
		b.add("ssl_cert_file", f)
	} else {
		b.add("ssl_cert_file", "unset")
	}
	if d := strings.TrimSpace(getenv(CertDirEnv)); d != "" {
		b.add("ssl_cert_dir", strings.Join(filepath.SplitList(d), string(os.PathListSeparator)))
	} else {
		b.add("ssl_cert_dir", "unset")
	}
	sources := Scan(LayoutFor(getenv))
	provided := 0
	for _, s := range sources {
		if s.Err != "" || s.Certs > 0 {
			provided++
		}
	}
	b.add("cert_sources", strconv.Itoa(provided))
	for i, s := range sources {
		p := "cert_source_" + strconv.Itoa(i+1) + "_"
		b.add(p+"path", s.Path)
		if s.Err != "" {
			b.bad(p+"error", s.Err)
			continue
		}
		if s.Certs == 0 {
			continue // 位置存在，但里面没有证书：不算一个来源
		}
		if s.Dir {
			b.add(p+"dir", "true")
			b.add(p+"files", strconv.Itoa(s.Files))
		}
		b.add(p+"certs", strconv.Itoa(s.Certs))
	}

	/* 握手的信任来自哪里 */
	var roots *x509.CertPool
	if opts.CABundlePath != "" {
		b.add("ca_bundle", opts.CABundlePath)
		data, err := os.ReadFile(opts.CABundlePath)
		switch {
		case err != nil:
			b.bad("ca_bundle_error", cleanError(err))
		case countCerts(data) == 0:
			b.bad("ca_bundle_error", "根证书文件里没有可用的 PEM 证书")
		default:
			b.add("ca_bundle_certs", strconv.Itoa(countCerts(data)))
			roots = x509.NewCertPool()
			roots.AppendCertsFromPEM(data)
		}
		b.add("trust", "ca-bundle")
		if roots == nil {
			b.bad("roots_ok", "根证书文件不可用：到控制面的 https 连接会失败")
		} else {
			b.add("roots_ok", "true")
		}
	} else {
		roots = rootPool
		b.add("trust", "system")
		// 没有读到系统根证书时，到控制面的 https 连接会失败（握手校验不过）
		if rootKnown {
			if rootCount > 0 && roots != nil {
				b.add("roots_ok", "true")
			} else {
				b.bad("roots_ok", "没有读到系统根证书：到控制面的 https 连接会失败，可用 --ca-bundle 指定根证书文件")
			}
		} else {
			b.add("roots_ok", "skipped")
		}
	}

	/* 逐个地址 */
	targets := parseTargets(opts, b)
	for i, t := range targets {
		if t.host == "" {
			continue // 地址不合法：上面已经写了原因
		}
		probe(b, "check_"+strconv.Itoa(i+1)+"_", t, roots, opts, timeout)
	}
	b.add("checks", strconv.Itoa(len(targets)))
	return b.report()
}

// parseTargets 把 --url / --host 整理成要检查的地址。写法不合法的也占一个编号：原因写成 check_<编号>_error。
func parseTargets(opts Options, b *builder) []target {
	var targets []target
	reject := func(kind, reason string) {
		p := "check_" + strconv.Itoa(len(targets)+1) + "_"
		b.add(p+"kind", kind)
		b.bad(p+"error", reason)
		targets = append(targets, target{})
	}
	defaultPort := map[string]string{"http": "80", "https": "443"}
	for _, raw := range opts.URLs {
		raw = strings.TrimSpace(raw)
		if problem := protocol.URLProblem(raw); problem != "" {
			reject("url", problem) // 只说哪一部分不对，不回显地址
			continue
		}
		u, _ := url.Parse(raw)
		t := target{kind: "url", scheme: strings.ToLower(u.Scheme), host: u.Hostname(), port: u.Port()}
		t.ipLiteral = net.ParseIP(t.host) != nil
		if t.port == "" {
			t.port = defaultPort[t.scheme]
		}
		t.shown = t.scheme + "://" + net.JoinHostPort(t.host, t.port)
		targets = append(targets, t)
	}
	for _, raw := range opts.Hosts {
		raw = strings.TrimSpace(raw)
		t := target{kind: "host", scheme: "https", port: "443"}
		host := raw
		if h, p, err := net.SplitHostPort(raw); err == nil {
			host, t.port = h, p
		} else if strings.HasPrefix(raw, "[") || strings.Contains(raw, "]") {
			reject("host", "主机名写法不对：应写成 主机名[:端口]，IPv6 地址要放在方括号里")
			continue
		}
		t.host = host
		t.ipLiteral = net.ParseIP(host) != nil
		if host == "" {
			reject("host", "没有填写主机名")
			continue
		}
		if n, err := strconv.Atoi(t.port); err != nil || n < 1 || n > 65535 {
			reject("host", "端口不对：应是 1..65535 的整数")
			continue
		}
		t.shown = "https://" + net.JoinHostPort(host, t.port)
		targets = append(targets, t)
	}
	return targets
}

// probe 对一个地址依次做解析、连接、握手。前一项没通过时，后面的几项记成 skipped。
func probe(b *builder, p string, t target, roots *x509.CertPool, opts Options, timeout time.Duration) {
	b.add(p+"kind", t.kind)
	b.add(p+"target", t.shown)
	step := func(name string, fn func(ctx context.Context) (string, error)) bool {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		v, err := fn(ctx)
		if err != nil {
			b.bad(p+name+"_error", cleanError(err))
			return false
		}
		if v == "" {
			v = "ok"
		}
		b.add(p+name, v)
		return true
	}
	var resolved = t.ipLiteral // 地址里写的就是 IP：不用解析
	if resolved {
		b.add(p+"dns", "skipped")
		b.add(p+"addresses", "1")
	} else {
		lookup := opts.LookupIP
		if lookup == nil {
			lookup = net.DefaultResolver.LookupIPAddr
		}
		var addresses []net.IPAddr
		if step("dns", func(ctx context.Context) (string, error) {
			var err error
			if addresses, err = lookup(ctx, t.host); err != nil {
				return "", err
			}
			if len(addresses) == 0 {
				return "", errNoAddress
			}
			return "", nil
		}) {
			b.add(p+"addresses", strconv.Itoa(len(addresses)))
			resolved = true
		}
	}
	if !resolved {
		// 解析不到就不连接：否则连接这一步会再用系统解析器查一遍，结果与上面看到的不一致
		b.add(p+"connect", "skipped")
		b.add(p+"tls", "skipped")
		return
	}
	dial := opts.Dial
	if dial == nil {
		dial = func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		}
	}
	var conn net.Conn
	if !step("connect", func(ctx context.Context) (string, error) {
		var err error
		conn, err = dial(ctx, net.JoinHostPort(t.host, t.port))
		return "", err
	}) {
		b.add(p+"tls", "skipped")
		return
	}
	defer conn.Close()
	if t.scheme != "https" {
		b.add(p+"tls", "skipped")
		b.add(p+"tls_note", "这个地址不是 https，不做握手")
		return
	}
	step("tls", func(ctx context.Context) (string, error) {
		// 只握手，不发任何请求。RootCAs 为空 = 用系统根证书。校验用的名字就是地址里的主机：
		// 是域名时按证书里的域名校验，是 IP 时标准库按证书里的 IP 校验（ServerName 留空它不答应）。
		tc := tls.Client(conn, &tls.Config{ServerName: t.host, RootCAs: roots, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			return "", err
		}
		return "ok " + tls.VersionName(tc.ConnectionState().Version), nil
	})
}

var errNoAddress = &simpleError{"域名解析不到任何地址"}

type simpleError struct{ s string }

func (e *simpleError) Error() string { return e.s }

// cleanError 把错误写成一行并截短（不超过 300 个字符）。超时的错误前面点明「超时」。
func cleanError(err error) string {
	s := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		s = "超时：" + s
	}
	s = oneLine(s)
	if r := []rune(s); len(r) > 300 {
		s = string(r[:299]) + "…"
	}
	return s
}
