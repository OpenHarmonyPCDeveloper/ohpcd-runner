// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package netcheck 是网络自检（`ohpcd-runner netcheck`）：给鸿蒙工位核对「系统根证书读到了多少、从哪里读的」
// 以及「到某个地址的解析、连接、TLS 握手能不能通过」。只做核对，不发任何请求、不带任何凭据。
package netcheck

import (
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"crypto/x509"
)

// Go 在类 Unix 平台上读取系统根证书时看的默认位置（crypto/x509 的 root_linux.go 一带；这里是 Linux 的那一份）。
// 文件按顺序找，读到第一个就停；目录里的文件全部读。
//
//	SSL_CERT_FILE 设了就只读这一个文件（不再看默认的六个）；
//	SSL_CERT_DIR 设了就只读这里面列的目录（用「:」分开），不再看默认的两个。
var (
	DefaultCertFiles = []string{
		"/etc/ssl/certs/ca-certificates.crt",                // Debian / Ubuntu / Gentoo
		"/etc/pki/tls/certs/ca-bundle.crt",                  // Fedora / RHEL 6
		"/etc/ssl/ca-bundle.pem",                            // openSUSE
		"/etc/pki/tls/cacert.pem",                           // OpenELEC
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", // CentOS / RHEL 7
		"/etc/ssl/cert.pem",                                 // Alpine
	}
	DefaultCertDirs = []string{
		"/etc/ssl/certs",     // openSUSE / SLES
		"/etc/pki/tls/certs", // Fedora / RHEL
	}
)

// CertFileEnv / CertDirEnv 是覆盖上面两个位置的环境变量。
const (
	CertFileEnv = "SSL_CERT_FILE"
	CertDirEnv  = "SSL_CERT_DIR"
)

// Source 是一个提供了证书的位置：一个文件，或者一个目录（证书数是目录里各文件之和）。
type Source struct {
	Path  string // 位置（文件或目录）的路径
	Dir   bool   // true = 目录
	Files int    // 目录里读到证书的文件数（文件位置上是 1 或 0）
	Certs int    // 这个位置里能分析的证书数（同一个位置里重复的只算一次，与 Go 的做法一致）
	Err   string // 非空 = 这个位置存在，但读取出了问题（权限等）
}

// Layout 是「这次会去读的位置」。
type Layout struct {
	Files []string
	Dirs  []string
}

// LayoutFor 按环境变量得出这次会去读的位置：SSL_CERT_FILE 非空时文件只有它一个；SSL_CERT_DIR 非空时目录只有它列出的
// 那些个（按平台的方式分开，类 Unix 上用「:」）。其余情况取默认位置。getenv 为空时读真实的环境变量。
func LayoutFor(getenv func(string) string) Layout {
	l := Layout{Files: DefaultCertFiles, Dirs: DefaultCertDirs}
	if getenv == nil {
		getenv = os.Getenv
	}
	if f := strings.TrimSpace(getenv(CertFileEnv)); f != "" {
		l.Files = []string{f}
	}
	if d := getenv(CertDirEnv); strings.TrimSpace(d) != "" {
		l.Dirs = filepath.SplitList(d)
	}
	return l
}

// Scan 按顺序看一遍这些位置。不存在的位置不列出来（它们没有提供证书）；列出来的顺序就是 Go 读取的顺序。
// 文件找到一个能读的就停，与 Go 一致（它后面的那几个不会再去读）。
func Scan(l Layout) []Source {
	var out []Source
	for _, file := range l.Files {
		data, err := os.ReadFile(file)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				out = append(out, Source{Path: file, Err: cleanError(err)})
			}
			continue
		}
		s := Source{Path: file, Certs: countCerts(data)}
		if s.Certs > 0 {
			s.Files = 1
		}
		out = append(out, s)
		break // 文件只读找到的第一个
	}
	for _, dir := range l.Dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				out = append(out, Source{Path: dir, Dir: true, Err: cleanError(err)})
			}
			continue
		}
		s := Source{Path: dir, Dir: true}
		pool := x509.NewCertPool()
		for _, e := range ents {
			if e.IsDir() {
				continue // Go 也会去读它、读不成再跳过：结果一样
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue // 这个条目已经不在了，或者读不了：Go 也是跳过
			}
			n := countCerts(data)
			if n > 0 {
				s.Files++
				pool.AppendCertsFromPEM(data)
			}
		}
		s.Certs = len(pool.Subjects())
		out = append(out, s)
	}
	return out
}

// countCerts 数一段 PEM 内容里能分析的证书个数（与 x509.CertPool.AppendCertsFromPEM 认的范围相同）。
func countCerts(data []byte) int {
	n := 0
	for len(data) > 0 {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err == nil {
			n++
		}
	}
	return n
}

// CountCerts 数一个证书文件里的证书个数；读不了文件时返回错误。
func CountCerts(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return countCerts(data), nil
}

// SystemRootCount 是 Go 的标准库这次读到的系统根证书个数（x509.SystemCertPool）。
// Windows 与 macOS 的根证书在系统密钥库里，标准库不给个数：那里返回 ok=false。
func SystemRootCount() (n int, ok bool) {
	switch runtime.GOOS {
	case "windows", "darwin", "ios":
		return 0, false
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		return 0, true
	}
	return len(pool.Subjects()), true
}

// SystemCertPool 是系统根证书池（握手校验用）。标准库读不到时返回 nil = 用标准库的默认行为。
func SystemCertPool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil
	}
	return pool
}

// oneLine 把多行的文字并成一行。
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
