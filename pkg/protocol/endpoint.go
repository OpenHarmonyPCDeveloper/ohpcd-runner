// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var schemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

// URLProblem 说明控制面地址哪里不对；地址合法（http(s)://主机[:端口]）时返回空串。
//
// 报错里不回显用户写的地址：地址里可能带着用户名与口令。确实要指出协议时，只写协议名本身
// （协议名在 `://` 之前，只有字母、数字和 `+.-`，写法不合法时连协议名也不写）。要指出主机时用 EndpointOf。
func URLProblem(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "没有填写地址"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "不是合法的地址（应写成 http(s)://主机[:端口]）"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		if schemeRe.MatchString(u.Scheme) {
			return "协议不对：只接受 http 或 https，收到的是 " + u.Scheme
		}
		return "协议不对：只接受 http 或 https（地址应写成 http(s)://主机[:端口]）"
	}
	if u.Hostname() == "" {
		return "缺少主机名（地址应写成 http(s)://主机[:端口]）"
	}
	// url.Parse 不检查端口是不是数字；端口写错时要到发请求才报错，这里提前指出来
	if _, port, err := net.SplitHostPort(u.Host); err == nil {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "端口不对：应是 1..65535 的整数"
		}
	}
	return ""
}

// Redacted 返回可以写进日志、输出与上报内容的控制面地址。
//
// 地址里带着用户信息（https://用户:口令@主机）时，口令按 Go 标准库的写法打码（url.URL.Redacted：口令处写成 xxxxx，
// 用户名保留）；不带用户信息时原样返回。配置里的地址不许带用户信息（config.Validate 会拒绝），这里是兜底：旧的身份
// 文件等处如果还存着带口令的地址，不能经日志、status 的输出带到别处。地址不是 http(s)://主机[:端口] 的写法时返回
// 空串——比如没写协议的「用户:口令@主机」，它里面有没有口令无从判断，不往外写。
func Redacted(raw string) string {
	raw = strings.TrimSpace(raw)
	if URLProblem(raw) != "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.User == nil {
		return raw
	}
	return u.Redacted()
}

// EndpointOf 返回控制面地址里的协议、主机、端口，写成「协议://主机[:端口]」，不带路径、查询串、用户信息。
//
// 它是判断「控制面地址有没有变」的依据（身份记录里存的就是它），所以写法上的差异一律不算数——与工位应用
// 按浏览器的地址解析规则得出的结论一致或更宽松：
//   - 协议与主机不分大小写（主机名本来就不分）；主机写成 IP（包括 IPv6 的各种缩写与展开）时按标准写法；
//   - 协议缺省的端口（http 80、https 443）不写出来：`https://主机`、`https://主机:443`、`HTTPS://主机/` 是同一个地址；
//   - 末尾的斜杠、路径、查询串、用户信息都不看：令牌发往的是同一个「协议 + 主机 + 端口」。
//
// 只有协议、主机、端口里真有一样不同，才是不同的地址。地址不合法时返回空串。
func EndpointOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if URLProblem(raw) != "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String() // IPv6 的各种写法（缩写、展开、大小写）归成一种
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	scheme := strings.ToLower(u.Scheme)
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil && !(scheme == "http" && n == 80) && !(scheme == "https" && n == 443) {
			host += ":" + strconv.Itoa(n)
		}
	}
	return scheme + "://" + host
}

// SameEndpoint：两个控制面地址是不是同一个（按 EndpointOf 的规矩比较）。任何一个不合法都是 false——
// 不合法的地址不能冒充成与某个合法地址相同。
func SameEndpoint(a, b string) bool {
	ea, eb := EndpointOf(a), EndpointOf(b)
	return ea != "" && ea == eb
}
