// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

// Package ghsource：Runner 直接作为 GitHub Actions 的自托管 runner 接入 GitHub（「GitHub 任务来源」）。
//
// 这条来源不经过控制面：Runner 用登记令牌向 GitHub 登记自己，之后自己向 GitHub 取任务、上报步骤状态和日志、
// 上报结果。接口没有公开文档，也没有兼容性承诺，GitHub 调整之后这里要跟着改。
//
// 做法对照官方客户端 actions/runner 的源码写成；对照真实服务核对过的线上写法记在本包各文件的注释里。
//
// 长期身份是一把 RSA 私钥（Key）：登记时只交公钥；私钥跨次运行时保存在状态目录的 0600 文件里（见 store.go）。
package ghsource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// CompatVersion 是登记时报给 GitHub 的版本号。
//
// GitHub 按这个版本号拦旧客户端（取消息时回 RunnerVersionTooOld），它表示的是「按哪一版官方客户端的协议
// 来实现」，不是本程序的版本号；本程序的版本号放在 User-Agent 里。换对照的官方客户端版本时一起更新。
const CompatVersion = "2.339.0"

// 缺省的系统标签与架构标签：与官方客户端的写法一致（Linux / macOS / Windows，X64 / ARM64）。
// 这是调用方没有另给系统标签时的兜底；命令行的缺省值按构建与机器定（鸿蒙电脑的构建是 HarmonyOS），
// 见 cmd/ohpcd-runner 的 defaultOSLabel。
const (
	DefaultOSLabel   = "Linux"
	DefaultArchLabel = "X64"
)

var (
	// ErrInvalidInput：登记的输入不合法（地址、名字、标签、令牌、私钥）。
	ErrInvalidInput = errors.New("登记的输入不合法")

	// ErrRevoked：这条登记已经被 GitHub 删除，要重新登记才能继续用。
	ErrRevoked = errors.New("GitHub 上的登记已被删除，需要重新登记")

	// ErrExists：同名 runner 已经登记过。
	ErrExists = errors.New("GitHub 上已有同名的 runner")
)

// HTTPError：GitHub 的接口返回了失败状态。
type HTTPError struct {
	Status  int    // HTTP 状态码
	Op      string // 哪个请求：方法与路径
	Message string // 应答里的说明（已去掉敏感值，可能为空）
}

func (e *HTTPError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("GitHub 接口返回 %d（%s）", e.Status, e.Op)
	}
	return fmt.Sprintf("GitHub 接口返回 %d（%s）—— %s", e.Status, e.Op, e.Message)
}

// OAuthError：换访问令牌时服务端在应答里给出了错误码（如 invalid_client）。
type OAuthError struct {
	Status      int    // HTTP 状态码
	Code        string // 应答里的错误码，如 invalid_client
	Description string // 应答里的说明（已去掉敏感值）
}

func (e *OAuthError) Error() string {
	if e.Description == "" {
		return "换取访问令牌失败—— " + e.Code
	}
	return "换取访问令牌失败—— " + e.Code + "：" + e.Description
}

// Is：错误码是 invalid_client 时，这个错误同时算作 ErrRevoked。
func (e *OAuthError) Is(target error) bool {
	return target == ErrRevoked && strings.EqualFold(e.Code, "invalid_client")
}

// IsStatus 判断错误是不是某个 HTTP 状态码（换令牌时的 OAuthError 也按它的状态码算）。
func IsStatus(err error, status int) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status == status
	}
	var oe *OAuthError
	if errors.As(err, &oe) {
		return oe.Status == status
	}
	return false
}

// Endpoint：登记到的位置。现在只支持 github.com（及 *.ghe.com）上的仓库级 runner。
type Endpoint struct {
	Owner   string `json:"owner"`
	Repo    string `json:"repo"`
	RepoURL string `json:"repo_url"` // https://github.com/{owner}/{repo}
	APIBase string `json:"api_base"` // https://api.github.com
}

// ParseRepoURL 解析仓库地址，允许末尾带 .git 或多余的斜杠。
func ParseRepoURL(raw string) (Endpoint, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return Endpoint{}, errors.New("仓库地址要以 https:// 开头")
	}
	host := strings.ToLower(u.Hostname())
	path := strings.Trim(u.Path, "/")
	path = strings.TrimSuffix(path, ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Endpoint{}, errors.New("仓库地址要指到某个仓库，如 https://github.com/{组织}/{仓库}")
	}
	ep := Endpoint{Owner: parts[0], Repo: parts[1], RepoURL: "https://" + host + "/" + parts[0] + "/" + parts[1]}
	switch {
	case host == "github.com" || strings.HasSuffix(host, ".ghe.com"):
		ep.APIBase = "https://api." + host
	default:
		return Endpoint{}, errors.New("暂只支持 github.com 上的仓库")
	}
	return ep, nil
}

// api 是发 JSON 请求的公共部分：统一的 User-Agent、应答大小上限、出错时的错误格式。
type api struct {
	client  *http.Client
	ua      string
	red     *logx.Redactor // 可以为空
	maxBody int64          // 应答最多读多少字节
}

func (a *api) scrub(s string) string {
	if a.red != nil {
		return a.red.Scrub(s)
	}
	return s
}

// call 发一个请求。auth 是完整的 Authorization 取值（空表示不带）；body 为空表示没有请求体；
// out 不为空时把应答的 JSON 解进去。
func (a *api) call(ctx context.Context, method, rawURL, auth string, body, out any) error {
	buf, err := a.callRaw(ctx, method, rawURL, auth, body)
	if err != nil || out == nil {
		return err
	}
	if len(bytes.TrimSpace(buf)) == 0 {
		return nil
	}
	if err := json.Unmarshal(buf, out); err != nil {
		return fmt.Errorf("看不懂 GitHub 的应答（%s）—— %w", method+" "+pathOf(rawURL), err)
	}
	return nil
}

// callRaw 发一个请求并把应答体读回来（至多 maxBody 字节）。
func (a *api) callRaw(ctx context.Context, method, rawURL, auth string, body any) ([]byte, error) {
	op := method + " " + pathOf(rawURL)
	var rd io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("编码请求体失败—— %w", err)
		}
		rd = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if a.ua != "" {
		req.Header.Set("User-Agent", a.ua)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		// 请求被取消或者超时：原样交回去，调用方据此区分「停下」与「网络出了问题」。
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// 网络错误里可能带着地址，不含令牌；照原样交回去之前仍然过一遍打码。
		return nil, fmt.Errorf("连不上 GitHub（%s）—— %s", op, a.scrub(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		return nil, &HTTPError{Status: resp.StatusCode, Op: op, Message: strings.TrimSpace(a.scrub(string(msg)))}
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, a.maxBody))
	if err != nil {
		return nil, fmt.Errorf("读取应答失败（%s）—— %w", op, err)
	}
	return buf, nil
}

func pathOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return u.Path
}
