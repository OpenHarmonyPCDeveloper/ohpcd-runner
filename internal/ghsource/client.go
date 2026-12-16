// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"time"
)

const (
	// handshakeTimeout：一次 TLS 握手的上限。
	handshakeTimeout = 15 * time.Second
	// dialTimeout：建立一条连接的上限。
	dialTimeout = 15 * time.Second
	// idleConnLifetime：连接池里空闲连接的存活时间。
	idleConnLifetime = 90 * time.Second
)

// NewClient 造访问 GitHub 用的 HTTP 客户端。caPEM 不为空时只信这些根证书，否则用系统根证书。
//
// 与连控制面的客户端约定相同（见 pkg/protocol）：不读环境里的代理设置——带令牌的请求不该经第三方转发；
// 不跟随跳转——令牌不该被送到第二个地址（跳转按失败状态处理）。取消息的长轮询要等上一分钟左右，
// 所以客户端不设整体超时，由每次请求自己带期限。
func NewClient(caPEM []byte) (*http.Client, error) {
	tr, err := newTransport(caPEM)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: tr,
		// 不跟随跳转：带令牌的请求只发到指定的地址（跳转的应答按失败状态交回去）。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// newTransport 是访问 GitHub 用的连接设置。caPEM 不为空时只信这些根证书，否则用系统根证书。
func newTransport(caPEM []byte) (*http.Transport, error) {
	tr := &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     idleConnLifetime,
		TLSHandshakeTimeout: handshakeTimeout,
		DialContext:         (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
	}
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("根证书包里没有可用的 PEM 证书")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return tr, nil
}
