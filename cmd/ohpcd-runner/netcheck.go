// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package main

// 网络自检子命令（`ohpcd-runner netcheck`）与 Runner 启动时写进日志的根证书情况。
// 检查的内容、输出里每个键的含义见 internal/netcheck 与模块 README 的「网络自检」一节。

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/netcheck"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// exitNetcheckFailed：网络自检有没有通过的项。
const exitNetcheckFailed = 1

// cmdNetcheck 输出一行一个「键=值」；全部通过退出 0，有不通过的项退出 1，用法错误退出 2。
//
// --ca-bundle 的缺省值与启动参数一致（取环境变量 OHPCD_RUNNER_CA_BUNDLE）：给了它，握手就只信这个文件里的证书，
// 与 Runner 连控制面时的做法相同。
func cmdNetcheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("netcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	caBundle := fs.String("ca-bundle", config.FromEnv().CABundlePath, "根证书 PEM 文件（缺省取环境变量 OHPCD_RUNNER_CA_BUNDLE）；给了它，握手只信这个文件里的证书")
	var urls, hosts multiFlag
	fs.Var(&urls, "url", "要检查的控制面地址，写法同 --url（可重复）：域名解析、连接、TLS 握手（只握手，不发请求）")
	fs.Var(&hosts, "host", "要检查的主机名[:端口]（可重复），缺省端口 443")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "ohpcd-runner netcheck: 多余的参数：", strings.Join(fs.Args(), " "))
		return exitUsage
	}
	rep := netcheck.Run(netcheck.Options{CABundlePath: *caBundle, URLs: urls, Hosts: hosts})
	for _, l := range rep.Lines {
		fmt.Fprintln(stdout, l)
	}
	if !rep.OK {
		return exitNetcheckFailed
	}
	return exitOK
}

// logRootCerts 在 Runner 启动时把系统根证书的情况写进日志：读到了多少个、是从哪些位置读到的。
// 一个都没有时写告警（到控制面的 https 连接会握手失败，并说明怎样用 --ca-bundle 指定证书文件）；
// 配了 --ca-bundle 时不依赖系统根证书，那一条只是说明。
func logRootCerts(log *logx.Logger, caBundle string) {
	count, known := netcheck.SystemRootCount()
	var sources []string
	for _, s := range netcheck.Scan(netcheck.LayoutFor(nil)) {
		switch {
		case s.Err != "":
			sources = append(sources, s.Path+"（读取失败："+s.Err+"）")
		case s.Certs > 0:
			sources = append(sources, fmt.Sprintf("%s（%d 个）", s.Path, s.Certs))
		}
	}
	shown := "未知"
	if known {
		shown = fmt.Sprint(count)
	}
	kv := []any{"system_roots", shown, "sources", strings.Join(sources, ", "), "ssl_cert_file", os.Getenv(netcheck.CertFileEnv), "ssl_cert_dir", os.Getenv(netcheck.CertDirEnv)}
	switch {
	case caBundle != "":
		log.Info("连接控制面只信 --ca-bundle 指定的根证书文件（下面是系统根证书的情况，仅供参考）", append(kv, "ca_bundle", caBundle)...)
	case !known:
		log.Info("系统根证书在系统密钥库里，数量未知", kv...)
	case count == 0:
		log.Warn("没有读到系统根证书：到控制面的 https 连接会失败。可以用 --ca-bundle（或环境变量 OHPCD_RUNNER_CA_BUNDLE）指定一个根证书 PEM 文件", kv...)
	default:
		log.Info("系统根证书", kv...)
	}
}
