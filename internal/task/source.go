// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// maxArchiveRedirects 是下载动作包时允许的跳转次数（github.com/<o>/<r>/archive/<ref>.tar.gz 会跳到 codeload）。
const maxArchiveRedirects = 3

// source 取任务的源码包（PROTOCOL §3.15）：内置 actions/checkout 经它拿压缩字节流。下载在 Runner 宿主侧进行——
// 沙箱里没有网络，文件由执行器经任务目录交给沙箱。
//
// 错误归类与换凭证明文一致：控制面拒绝（4xx）是这一步的失败（executor.Fail）；控制面不可达 / 5xx 是基础设施问题
// （executor.Infra）；租约丢失 / 令牌失效原样返回，执行器停下即可（任务上下文此时已取消）。
// 限流（429）也算基础设施问题：过一会儿重排再取就行，不该让这次构建因为取源码太频繁而失败。
func (r *run) source(ctx context.Context, taskID string, spec executor.SourceSpec) (io.ReadCloser, int64, error) {
	if ctx == nil {
		ctx = r.abort
	}
	if taskID != "" && taskID != r.task.TaskID {
		return nil, -1, executor.Fail("源码包只能取本任务的：" + logx.Clip(taskID, 100))
	}
	body, n, err := r.deps.Client.OpenSourceArchive(ctx, r.taskToken(), r.task.TaskID, r.lease.FencingToken, spec.Ref, spec.Sha)
	err = r.guard(r.scoped(err))
	if err != nil {
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) || errors.Is(err, errCredentialRejected) {
			return nil, -1, err
		}
		var pe *protocol.ProtocolError
		if errors.As(err, &pe) {
			detail := ""
			if pe.Message != "" {
				detail = "：" + logx.Clip(pe.Message, 300)
			}
			switch {
			case pe.Status == http.StatusTooManyRequests:
				return nil, -1, executor.Infra(fmt.Sprintf("取源码被限流，稍后重试（HTTP %d %s）%s", pe.Status, pe.Code, detail))
			case pe.Status >= 500:
				return nil, -1, executor.Infra(fmt.Sprintf("控制面取源码出错（HTTP %d %s）%s", pe.Status, pe.Code, detail))
			}
			return nil, -1, executor.Fail(fmt.Sprintf("控制面没有给出源码包（HTTP %d %s）%s", pe.Status, pe.Code, detail))
		}
		return nil, -1, executor.Infra("控制面不可达，取不到源码：" + errMessage(err))
	}
	r.log.Info("task 取到源码包", r.kv("repository", logx.Clip(spec.Repository, 200), "ref", logx.Clip(spec.Ref, 200), "bytes", n)...)
	return body, n, nil
}

// downloadArchive 按 Runner 拼好、校验过的地址下载动作包（远端 uses 动作）。请求不带任何令牌；
// 只收 https；跳转最多 maxArchiveRedirects 次，而且只能留在同一个站点（按域名末两段比）——动作地址来自工作流，
// 不能借跳转把工位变成访问内网任意地址的通道。404 = 没有这个动作（这一步失败）；其余非 200 / 连不上是基础设施问题。
func (r *run) downloadArchive(ctx context.Context, rawURL string) (io.ReadCloser, int64, error) {
	if ctx == nil {
		ctx = r.abort
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, -1, executor.Fail("动作地址必须是 https 地址：" + safeURL(rawURL))
	}
	site := siteOf(u.Host)
	for hops := 0; ; hops++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, -1, executor.Fail("动作地址非法：" + safeURL(rawURL))
		}
		req.Header.Set("Accept", "application/gzip")
		resp, err := r.deps.Client.HTTPClient().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, -1, ctx.Err()
			}
			return nil, -1, executor.Infra("下载动作失败：" + netErrorText(err, u.String()))
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			next, perr := u.Parse(loc)
			if loc == "" || perr != nil || hops >= maxArchiveRedirects || next.Scheme != "https" || next.Host == "" ||
				next.User != nil || siteOf(next.Host) != site {
				return nil, -1, executor.Fail("动作地址的跳转不被允许（只能跳到同一站点的 https 地址，最多 3 次）：" + safeURL(rawURL))
			}
			u = next
			continue
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			return nil, -1, executor.Fail("找不到这个动作（HTTP 404）：" + safeURL(rawURL))
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, -1, executor.Infra(fmt.Sprintf("下载动作返回 HTTP %d：%s", resp.StatusCode, safeURL(rawURL)))
		}
		return resp.Body, resp.ContentLength, nil
	}
}

// siteOf 取域名的「站点」：末两段（codeload.github.com → github.com）。IPv6 字面量没有点，原样返回。
func siteOf(host string) string {
	host = strings.ToLower(host)
	if i := strings.LastIndexByte(host, ')'); i >= 0 { // [::1]:443
		return host[:i+1]
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 { // 去掉端口
		host = host[:i]
	}
	parts := strings.Split(host, ".")
	if len(parts) > 2 {
		return strings.Join(parts[len(parts)-2:], ".")
	}
	return host
}

// netErrorText 把网络错误写成一行：地址只留 scheme://host/path（url.Error 的句子里带完整地址）。
func netErrorText(err error, rawURL string) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return safeURL(rawURL) + "：" + logx.Clip(ue.Err.Error(), 300)
	}
	return logx.Clip(err.Error(), 300)
}
