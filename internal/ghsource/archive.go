// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

const (
	// archiveAPIHost：取压缩包时带凭据访问的主机（GitHub 的接口）。
	archiveAPIHost = "api.github.com"
	// archiveCodeloadHost：接口跳转过去取压缩包的主机；这一跳不带凭据。
	archiveCodeloadHost = "codeload.github.com"

	// archiveRetries：遇到网络错误、限流或服务端错误时最多再试几次（官方客户端是最多重试 2 次）。
	archiveRetries = 2
	// archiveMaxRetryWait：按 Retry-After 等待的上限。
	archiveMaxRetryWait = 30 * time.Second
	// archiveErrorBytes：出错时最多读多少应答体来找说明。
	archiveErrorBytes = 2 << 10
)

var (
	// archiveNameRe：仓库地址里 owner 与名字各一段的写法。
	archiveNameRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)
	// archiveCommitRe：提交号的写法（SHA-1 是 40 位，SHA-256 是 64 位）。
	archiveCommitRe = regexp.MustCompile(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)
	// archiveRefRe：分支、标签这些版本名的写法。
	archiveRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

// ArchiveFetcher 经 GitHub 的接口取仓库某个版本的压缩包（tar.gz）。GitHub 任务来源的作业里，
// 内置 checkout 取源码（executor.SourceFetcher）与下载远端动作（executor.ArchiveDownloader）都用它。
//
// 带凭据的请求只发给 api.github.com，
// 凭据是 Basic，用户名固定 x-access-token；接口回一个跳转，跳转的目标只认 https://codeload.github.com，
// 取的时候不再带凭据。工位上没有 git、连不上 github.com 也能取。官方客户端 2.339.0 下载动作已经改用 git，
// 接口这一段的线上写法以 2026-12-13 的实测为准。
type ArchiveFetcher struct {
	// Token 现取作业令牌；nil 或取到空串时不带凭据，只能取公开仓库。
	Token func() string
	// UserAgent 请求头 User-Agent；空 = ohpcd-runner。
	UserAgent string

	// tr 发请求用的连接设置；不读环境里的代理设置（带凭据的请求不该经第三方转发）。
	// 包内的测试把它换成只能访问本机回环地址的。
	tr http.RoundTripper
	// 下面三项包内的测试会改：把两个主机换成假服务器、把重试前的等待缩短。
	apiHost      string
	codeloadHost string
	retryWait    time.Duration
}

// NewArchiveFetcher 造一个取压缩包的。token 现取作业令牌，可以为空。
func NewArchiveFetcher(token func() string) *ArchiveFetcher {
	// 连接设置与 NewClient 的相同；没有给根证书包时 newTransport 不会出错。
	tr, _ := newTransport(nil)
	return &ArchiveFetcher{
		Token:        token,
		tr:           tr,
		apiHost:      archiveAPIHost,
		codeloadHost: archiveCodeloadHost,
		retryWait:    time.Second,
	}
}

// NewArchiveTransport 是取源码包与动作包用的连接设置，与 NewClient 的相同：不读环境里的代理设置；
// 给了根证书包（PEM）时只信任包里的根证书，不给时用系统里的根证书。
// 根证书包不合法时返回错误。
func NewArchiveTransport(caPEM []byte) (http.RoundTripper, error) {
	return newTransport(caPEM)
}

// SetTransport 换掉发请求用的连接设置；取包器建好之后、开始用之前调用。rt 为空时不换。
// github run 的 --ca-bundle 要同时作用于取任务与取包，调用方用 NewArchiveTransport 按同一份根证书包建好交进来。
func (f *ArchiveFetcher) SetTransport(rt http.RoundTripper) {
	if rt != nil {
		f.tr = rt
	}
}

// Open 实现 executor.SourceFetcher：按仓库与版本取源码包。版本优先用提交号，其次用 ref。
// 找不到、被拒绝 → executor.Fail（checkout 那一步失败）；连不上、限流、服务端出错 → executor.Infra；
// 取消 → 原样返回取消的原因。
func (f *ArchiveFetcher) Open(ctx context.Context, _ string, spec executor.SourceSpec) (io.ReadCloser, int64, error) {
	owner, repo, err := splitRepository(spec.Repository)
	if err != nil {
		return nil, -1, err
	}
	version := strings.TrimSpace(spec.Sha)
	if version != "" {
		if !archiveCommitRe.MatchString(version) {
			return nil, -1, executor.Fail("提交号的写法不对")
		}
	} else {
		version = strings.TrimSpace(spec.Ref)
	}
	if p := versionProblem(version); p != "" {
		return nil, -1, executor.Fail(p)
	}
	return f.open(ctx, owner, repo, version)
}

// Download 实现 executor.ArchiveDownloader：按执行器拼好的地址取动作包。
// 执行器对 github.com 拼的是 codeload.github.com/<owner>/<repo>/tar.gz/<版本>，不带凭据时只能取公开仓库的动作；
// 这里改成经接口去取，带上作业令牌之后私有仓库的动作也取得到。
func (f *ArchiveFetcher) Download(ctx context.Context, rawURL string) (io.ReadCloser, int64, error) {
	owner, repo, version, err := f.splitArchiveURL(rawURL)
	if err != nil {
		return nil, -1, err
	}
	return f.open(ctx, owner, repo, version)
}

// NestedArchive 实现 executor.SourceArchiveNested：GitHub 的仓库压缩包外面带一层包装目录
// （<owner>-<repo>-<版本>/，官方客户端的注释是 repository archive from github always contains a nested folder），
// 内置 checkout 解包时把这一层去掉。
func (f *ArchiveFetcher) NestedArchive() bool { return true }

// open 向接口要压缩包：带凭据的请求发给接口，接口跳转到压缩包主机后再不带凭据取一次。
func (f *ArchiveFetcher) open(ctx context.Context, owner, repo, version string) (io.ReadCloser, int64, error) {
	target := &url.URL{
		Scheme: f.scheme(f.apiHost),
		Host:   f.apiHost,
		Path:   "/repos/" + owner + "/" + repo + "/tarball/" + version,
	}
	var auth string
	if f.Token != nil {
		if tok := f.Token(); tok != "" {
			auth = "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok))
		}
	}
	resp, err := f.get(ctx, target, auth)
	if err != nil {
		return nil, -1, err
	}
	if isRedirect(resp.StatusCode) {
		next, problem := f.redirectTarget(resp.Header.Get("Location"))
		_ = resp.Body.Close()
		if problem != "" {
			return nil, -1, executor.Infra(problem)
		}
		resp, err = f.get(ctx, next, "")
		if err != nil {
			return nil, -1, err
		}
		if isRedirect(resp.StatusCode) {
			_ = resp.Body.Close()
			return nil, -1, executor.Infra("取压缩包时 GitHub 又跳转了一次，没有继续跟")
		}
	}
	body, err := gzipBody(ctx, resp)
	if err != nil {
		_ = resp.Body.Close()
		return nil, -1, err
	}
	return body, resp.ContentLength, nil
}

// get 发请求；可以重试的失败最多再试 archiveRetries 次。
func (f *ArchiveFetcher) get(ctx context.Context, u *url.URL, auth string) (*http.Response, error) {
	wait := f.retryWait
	if wait <= 0 {
		wait = time.Second
	}
	for attempt := 0; ; attempt++ {
		resp, err := f.once(ctx, u, auth)
		if err == nil {
			return resp, nil
		}
		var retry archiveRetry
		if attempt >= archiveRetries || !errors.As(err, &retry) {
			return nil, err
		}
		d := wait * time.Duration(attempt+1)
		if retry.after > 0 {
			d = retry.after
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d):
		}
	}
}

// once 发一次请求。应答是 2xx 或跳转时交回去（应答体由调用方关闭）；其余情形在这里读完出错说明并关闭应答体。
// 带回来的错误要么是 *executor.Failure（不重试），要么是 archiveRetry（可以重试）。
func (f *ArchiveFetcher) once(ctx context.Context, u *url.URL, auth string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, executor.Infra("取压缩包的地址不合法")
	}
	// 接口只接受表示要 JSON 的 Accept（2026-12-13 实测：带 application/octet-stream 会被拒绝，回 415
	// 「Unsupported 'Accept' header … Must accept 'application/json'」）；出错时它也用 JSON 说明原因。
	req.Header.Set("Accept", "application/vnd.github+json")
	ua := f.UserAgent
	if ua == "" {
		ua = "ohpcd-runner"
	}
	req.Header.Set("User-Agent", ua)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	client := &http.Client{
		Transport: f.tr,
		// 不跟随跳转：跳转去哪里由 redirectTarget 逐个核对。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, archiveRetry{Failure: executor.Infra("连不上 GitHub（" + safeURL(u) + "）—— " + netErrorText(err))}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 || isRedirect(resp.StatusCode) {
		return resp, nil
	}
	msg := statusMessage(resp)
	_ = resp.Body.Close()
	return nil, statusFailure(u, resp.StatusCode, resp.Header, msg)
}

// redirectTarget 检查接口给的跳转地址：必须与压缩包主机同协议、不带用户名口令、主机就是压缩包主机。
// 别的一律不跟——凭据只交给接口这一个主机，所以跳转过去的请求也不带凭据。
func (f *ArchiveFetcher) redirectTarget(location string) (*url.URL, string) {
	u, err := url.Parse(location)
	if err != nil || location == "" || u.Path == "" {
		return nil, "GitHub 没有给出压缩包的跳转地址"
	}
	if u.User != nil || u.Scheme != f.scheme(f.codeloadHost) || !hostMatches(u, f.codeloadHost) {
		return nil, "GitHub 给出的压缩包跳转地址不对（应当是 https://codeload.github.com），没有继续取"
	}
	return u, ""
}

// splitArchiveURL 认两种地址，都拆成 owner、仓库与版本；别的不认（也不发请求）。
//   - https://codeload.github.com/<owner>/<repo>/tar.gz/<版本>（执行器拼的）
//   - https://api.github.com/repos/<owner>/<repo>/tarball/<版本>
func (f *ArchiveFetcher) splitArchiveURL(rawURL string) (string, string, string, error) {
	unknown := func() (string, string, string, error) {
		return "", "", "", executor.Fail("动作的下载地址不认识：" + safeURLText(rawURL))
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != f.scheme(u.Host) {
		return unknown()
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	var version string
	first := 0 // owner 从第几段开始（接口形状的地址前面多一段 repos）
	switch {
	case hostMatches(u, f.codeloadHost) && len(parts) >= 4 && parts[2] == "tar.gz":
		version = strings.Join(parts[3:], "/")
	case hostMatches(u, f.apiHost) && len(parts) >= 5 && parts[0] == "repos" && parts[3] == "tarball":
		version = strings.Join(parts[4:], "/")
		first = 1
	default:
		return unknown()
	}
	owner, repo, err := splitRepository(parts[first] + "/" + parts[first+1])
	if err != nil {
		return unknown()
	}
	if p := versionProblem(version); p != "" {
		return unknown()
	}
	return owner, repo, version, nil
}

// scheme 是访问某个主机用的协议：GitHub 的两个主机用 https；包内测试的假服务器是本机回环地址，用 http。
func (f *ArchiveFetcher) scheme(host string) string {
	if ip := net.ParseIP(hostName(host)); ip != nil && ip.IsLoopback() {
		return "http"
	}
	return "https"
}

// hostMatches 判断地址的主机与端口是不是 host（主机不分大小写；host 不带端口时地址也不能带，
// https 的默认端口 443 除外）。
func hostMatches(u *url.URL, host string) bool {
	if !strings.EqualFold(u.Hostname(), hostName(host)) {
		return false
	}
	port, want := u.Port(), hostPort(host)
	if port == "443" && u.Scheme == "https" {
		port = ""
	}
	return port == want
}

func hostName(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

func hostPort(host string) string {
	if _, p, err := net.SplitHostPort(host); err == nil {
		return p
	}
	return ""
}

// archiveRetry 是可以重试的失败。
type archiveRetry struct {
	*executor.Failure
	after time.Duration // 按 Retry-After 应当等待的时长；0 = 按缺省的等待
}

func (r archiveRetry) Error() string { return r.Failure.Error() }

func (r archiveRetry) Unwrap() error { return r.Failure }

// statusFailure 按应答状态归类。找不到、凭据不被接受、被拒绝 → 不重试；限流与其余 403、服务端出错 → 重试。
func statusFailure(u *url.URL, status int, h http.Header, msg string) error {
	detail := ""
	if msg != "" {
		detail = "——" + msg
	}
	switch {
	case status == http.StatusNotFound:
		return executor.Fail("GitHub 上没有这个仓库或版本（HTTP 404）" + detail)
	case status == http.StatusUnauthorized:
		return executor.Fail("GitHub 不接受这份凭据（HTTP 401）" + detail)
	case status == http.StatusForbidden && !rateLimited(h):
		return executor.Fail("GitHub 拒绝取这个仓库的压缩包（HTTP 403）" + detail + tokenHint(msg))
	case status == http.StatusTooManyRequests || status == http.StatusForbidden || status >= 500:
		return archiveRetry{
			Failure: executor.Infra(fmt.Sprintf("GitHub 暂时取不到压缩包（HTTP %d）%s", status, detail)),
			after:   retryAfter(h),
		}
	default:
		return executor.Fail(fmt.Sprintf("取压缩包被拒绝（HTTP %d）%s", status, detail))
	}
}

// tokenHint：作业令牌读不了仓库内容时 GitHub 的说明是 Resource not accessible by integration（2026-12-13 实测）。
// 这时补一句怎么改——工作流里 permissions 没有给 contents: read（或者整个设成了空）时，私有仓库的源码取不到。
func tokenHint(msg string) string {
	if strings.Contains(strings.ToLower(msg), "not accessible by integration") {
		return "。作业令牌没有读取这个仓库内容的权限：私有仓库要在工作流的 permissions 里给 contents: read"
	}
	return ""
}

// statusMessage 读出错时应答体里 GitHub 给的说明（一段 JSON 的 message 字段）；读完关闭应答体。
func statusMessage(resp *http.Response) string {
	defer resp.Body.Close()
	buf, err := io.ReadAll(io.LimitReader(resp.Body, archiveErrorBytes))
	if err != nil {
		return ""
	}
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(buf, &body) != nil {
		return ""
	}
	return logx.Clip(strings.Join(strings.Fields(body.Message), " "), 200)
}

// rateLimited：403 且额度用完（GitHub 限流时回 403 加这两个头）。
func rateLimited(h http.Header) bool {
	return h.Get("X-RateLimit-Remaining") == "0" && h.Get("X-RateLimit-Limit") != ""
}

// retryAfter 读 Retry-After（秒），超过 archiveMaxRetryWait 的按上限算。
func retryAfter(h http.Header) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || secs <= 0 {
		return 0
	}
	if d := time.Duration(secs) * time.Second; d < archiveMaxRetryWait {
		return d
	}
	return archiveMaxRetryWait
}

// gzipBody 在第一次读之前核对压缩包的开头两个字节：接口出错时可能回 200 加一段别的说明，
// 这里认出来，不把它当成压缩包交给解包器。
func gzipBody(ctx context.Context, resp *http.Response) (io.ReadCloser, error) {
	br := bufio.NewReader(resp.Body)
	head, err := br.Peek(2)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, executor.Infra("压缩包是空的或者没有开始传—— " + logx.Clip(err.Error(), 200))
	}
	if head[0] != 0x1f || head[1] != 0x8b {
		return nil, executor.Infra("拿到的不是压缩包（HTTP 200，内容类型 " + logx.Clip(resp.Header.Get("Content-Type"), 100) + "）")
	}
	return &archiveBody{Reader: br, Closer: resp.Body}, nil
}

// archiveBody：读的时候经过开头的核对，关闭时关掉应答体。
type archiveBody struct {
	io.Reader
	io.Closer
}

// splitRepository 把 owner/name 拆开并核对写法。
func splitRepository(repository string) (string, string, error) {
	owner, repo, ok := strings.Cut(strings.TrimSpace(repository), "/")
	if !ok || !archiveNameRe.MatchString(owner) || !archiveNameRe.MatchString(repo) {
		return "", "", executor.Fail("仓库的写法不对（应当是 owner/name）—— " + logx.Clip(repository, 100))
	}
	return owner, repo, nil
}

// versionProblem 核对版本的写法；空串表示没有问题。
func versionProblem(version string) string {
	switch {
	case version == "":
		return "没有说明要取哪个版本"
	case strings.Contains(version, "..") || strings.Contains(version, "//") || !archiveRefRe.MatchString(version):
		return "版本的写法不对—— " + logx.Clip(version, 100)
	}
	return ""
}

func isRedirect(status int) bool {
	return status >= 300 && status < 400
}

// netErrorText 取网络错误里的原因，不带地址。
func netErrorText(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return logx.Clip(err.Error(), 300)
}

// safeURL 只留协议、主机与路径。
func safeURL(u *url.URL) string {
	return u.Scheme + "://" + u.Host + u.Path
}

// safeURLText 同 safeURL，给还没解析的地址用；解析不了就不带原样。
func safeURLText(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "（地址不合法）"
	}
	return safeURL(u)
}
