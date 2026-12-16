// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"net/url"
	"strings"
	"testing"
)

// 展示与上报用的地址写法（Redacted）：地址里带着用户信息时，口令按标准库的写法打码（url.URL.Redacted），
// 别的部分不动；不带用户信息的地址原样返回；不是控制面地址写法的字符串不往外写。
func TestRedactedHidesPassword(t *testing.T) {
	const (
		user = "placeholder-user"
		pass = "placeholder-password"
	)
	cases := map[string]string{
		"https://" + user + ":" + pass + "@control.example.com:8443/api?x=1": "https://" + user + ":xxxxx@control.example.com:8443/api?x=1",
		"  https://" + user + ":" + pass + "@Control.Example.com/  ":         "https://" + user + ":xxxxx@Control.Example.com/",
		"HTTP://" + user + ":" + pass + "@127.0.0.1:8091":                    "http://" + user + ":xxxxx@127.0.0.1:8091", // 带用户信息时就是标准库 Redacted 的写法
		"https://" + user + "@control.example.com":                           "https://" + user + "@control.example.com", // 只有用户名：不变
		"https://control.example.com:8443/":                                  "https://control.example.com:8443/",        // 没有用户信息：原样
		"https://control.example.com/u@example":                              "https://control.example.com/u@example",    // 路径里的 @ 不是用户信息
		"http://[::1]:8080":                                                  "http://[::1]:8080",
	}
	for raw, want := range cases {
		if got := Redacted(raw); got != want {
			t.Errorf("Redacted(%q) = %q，应为 %q", raw, got, want)
		}
		if strings.Contains(Redacted(raw), pass) {
			t.Errorf("Redacted(%q) 里还有口令：%q", raw, Redacted(raw))
		}
	}
	// 带口令的写法与标准库 url.URL.Redacted 的结果一字不差
	raw := "https://" + user + ":" + pass + "@control.example.com:8443/path"
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := Redacted(raw); got != u.Redacted() {
		t.Errorf("Redacted(%q) = %q，标准库的写法是 %q", raw, got, u.Redacted())
	}
	// 不是控制面地址写法的字符串不往外写：解析不了的、没写协议的（「用户:口令@主机」）、协议不对的
	for _, bad := range []string{
		"", "   ", "https://" + user + ":" + pass + "@control.example.com/x\ny",
		user + ":" + pass + "@control.example.com", "ftp://" + user + ":" + pass + "@control.example.com",
	} {
		if got := Redacted(bad); got != "" {
			t.Errorf("Redacted(%q) 应返回空串，实际 %q", bad, got)
		}
	}
}

// 控制面地址的比较要宽松：规范化之后只比较协议（小写）、主机（小写）、有效端口（https 缺省 443、http 缺省 80，
// 去掉末尾斜杠）。写法上的差异不算「地址变了」——只有协议、主机、端口里真有一样不同才算。
func TestSameEndpointIgnoresSpellingDifferences(t *testing.T) {
	cases := []struct {
		name string
		a, b string
	}{
		{"只差大小写", "https://Control.Example.COM", "https://control.example.com"},
		{"协议只差大小写", "HTTPS://control.example.com", "https://control.example.com"},
		{"只差末尾斜杠", "https://control.example.com", "https://control.example.com/"},
		{"只差缺省端口（https）", "https://control.example.com", "https://control.example.com:443"},
		{"只差缺省端口（http）", "http://control.example.com", "http://control.example.com:80"},
		{"缺省端口与末尾斜杠", "https://control.example.com/", "https://control.example.com:443/"},
		{"带路径、查询串、用户信息", "https://control.example.com", "https://placeholder-user:placeholder-password@control.example.com/api/v1?x=1#frag"},
		{"地址前后有空格", "  https://control.example.com  ", "https://control.example.com"},
		{"IPv6 的缩写与展开", "http://[::1]:8080", "http://[0:0:0:0:0:0:0:1]:8080"},
		{"IPv6 只差大小写", "http://[2001:DB8::1]:8080", "http://[2001:db8::1]:8080"},
		{"IPv4 地址与缺省端口", "http://192.0.2.1", "http://192.0.2.1:80/"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !SameEndpoint(c.a, c.b) || !SameEndpoint(c.b, c.a) {
				t.Errorf("%q 与 %q 是同一个地址，应判为相同（规范化后分别是 %q 与 %q）", c.a, c.b, EndpointOf(c.a), EndpointOf(c.b))
			}
			if EndpointOf(c.a) != EndpointOf(c.b) {
				t.Errorf("规范化之后应相同，实际 %q 与 %q", EndpointOf(c.a), EndpointOf(c.b))
			}
		})
	}
}

// 协议、主机、端口里真有一样不同，就是不同的地址（两个方向都如此）。
func TestSameEndpointDetectsRealDifferences(t *testing.T) {
	cases := []struct {
		name string
		a, b string
	}{
		{"主机不同", "https://a.example.com", "https://b.example.com"},
		{"主机只差一个点（子域）", "https://control.example.com", "https://api.control.example.com"},
		{"端口不同", "https://control.example.com:8443", "https://control.example.com:444"},
		{"协议不同", "http://control.example.com:443", "https://control.example.com:443"},
		{"一个是缺省端口、另一个不是", "https://control.example.com", "https://control.example.com:8443"},
		{"http 的 80 与 https 的 80", "http://control.example.com", "https://control.example.com:80"},
		{"IPv6 地址不同", "http://[::1]:8080", "http://[::2]:8080"},
		{"主机名与 IP 不是同一个地址", "https://control.example.com", "https://192.0.2.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if SameEndpoint(c.a, c.b) || SameEndpoint(c.b, c.a) {
				t.Errorf("%q 与 %q 不是同一个地址，却判成了相同", c.a, c.b)
			}
		})
	}
}

// 不合法的地址不能冒充成与某个合法地址相同；两个都不合法也不相同。
func TestSameEndpointRejectsInvalidAddresses(t *testing.T) {
	for _, bad := range []string{"", "control.example.com", "ftp://control.example.com", "https://", "https://control.example.com:bad", "https://control.example.com:0", "https://control.example.com:70000"} {
		if EndpointOf(bad) != "" {
			t.Errorf("%q 不合法，EndpointOf 应返回空串，实际 %q", bad, EndpointOf(bad))
		}
		if SameEndpoint(bad, "https://control.example.com") || SameEndpoint("https://control.example.com", bad) {
			t.Errorf("不合法的地址 %q 不应与合法地址判成相同", bad)
		}
	}
	if SameEndpoint("", "") || SameEndpoint("ftp://x", "ftp://x") {
		t.Error("两个都不合法的地址不应判成相同")
	}
}

// 身份记录里写的是规范化之后的地址：协议、主机、端口，没有路径、查询串与用户信息。
func TestEndpointOfOutputShape(t *testing.T) {
	cases := map[string]string{
		"HTTPS://Control.Example.com:443/api?x=1":                           "https://control.example.com",
		"https://placeholder-user:placeholder-password@Control.Example.com": "https://control.example.com",
		"http://Control.Example.com/":                                       "http://control.example.com",
		"http://control.example.com:3100":                                   "http://control.example.com:3100",
		"http://[2001:DB8::1]:8080":                                         "http://[2001:db8::1]:8080",
		"https://192.0.2.1":                                                 "https://192.0.2.1",
	}
	for raw, want := range cases {
		if got := EndpointOf(raw); got != want {
			t.Errorf("EndpointOf(%q) = %q，应为 %q", raw, got, want)
		}
	}
}
