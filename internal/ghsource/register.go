// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// nameRule 与 labelRule：runner 名字与标签里允许的字符（与 GitHub 的规定一致）。
var (
	nameRule  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	labelRule = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// RegisterOptions 是登记需要的全部输入。
type RegisterOptions struct {
	Endpoint  Endpoint
	Name      string
	Labels    []string // 用户标签；缺省标签（self-hosted、系统、架构）总会带上
	OSLabel   string   // 系统标签；空则取 DefaultOSLabel
	ArchLabel string   // 架构标签；空则取 DefaultArchLabel
	Version   string   // 报给 GitHub 的版本号；空则取 CompatVersion
	UserAgent string   // 请求头 User-Agent
	Token     string   // 登记令牌（一小时后失效）
	Key       *Key     // 长期身份
	Client    *http.Client
	Redactor  *logx.Redactor // 可以为空；用来把令牌从错误信息里去掉
}

// Registration 是一次登记的结果。它可以落盘保存（文件模式，见 store.go），所以带 JSON 标签。
type Registration struct {
	// 登记到了哪里。
	Endpoint Endpoint `json:"endpoint"`

	RunnerID int64  `json:"runner_id"`
	Name     string `json:"name"`

	// 登记时报给 GitHub 的版本号、标签（再次登记或自检时原样报出去）。
	Version   string   `json:"version"`
	OSLabel   string   `json:"os_label"`
	ArchLabel string   `json:"arch_label"`
	Labels    []string `json:"labels,omitempty"` // 用户标签；self-hosted、系统、架构三个缺省标签不在这里

	// Flow 取 v2 或 legacy：GitHub 在登记的第一步里说明走哪条流程。
	Flow string `json:"flow"`

	// 新流程（runner-admin + broker）：取消息走 ServerURL，访问令牌向 AuthURL 换。
	ServerURL     string `json:"server_url,omitempty"`
	AuthURL       string `json:"auth_url,omitempty"`
	LegacyAuthURL string `json:"legacy_auth_url,omitempty"` // 可选：服务端同时给出的旧地址

	// 旧流程：取消息走租户地址 TenantURL 下的 runner 池 PoolID。
	TenantURL string `json:"tenant_url,omitempty"`
	PoolID    int    `json:"pool_id,omitempty"`

	// 两种流程共用：换访问令牌时表明身份的客户端编号。
	ClientID string `json:"client_id"`

	// 自签 JWT 的签名算法：PS256（真）或 RS256（假）。
	UsePSS bool `json:"use_pss"`
}

const (
	FlowV2     = "v2"
	FlowLegacy = "legacy"
)

// V2 报告这条登记是不是新流程。
func (r *Registration) V2() bool { return r.Flow == FlowV2 }

func (o RegisterOptions) validate() error {
	// 输入不合法的错误都带着 ErrInvalidInput：调用方据此区分「本地输入不对」与「GitHub 那边没有成功」。
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w—— %s", ErrInvalidInput, fmt.Sprintf(format, args...))
	}
	if o.Endpoint.APIBase == "" || o.Endpoint.Owner == "" {
		return invalid("没有指明登记到哪个仓库")
	}
	if !nameRule.MatchString(o.Name) {
		return invalid("runner 的名字只能由字母、数字、下划线、连字符组成，长度 1 到 64")
	}
	for _, l := range append(append([]string{}, o.Labels...), o.OSLabel, o.ArchLabel) {
		if l != "" && !labelRule.MatchString(l) {
			return invalid("标签 %q 不合法：只能由字母、数字、下划线、连字符组成，长度 1 到 64", l)
		}
	}
	if o.Token == "" {
		return invalid("没有登记令牌")
	}
	if o.Key == nil {
		return invalid("没有长期身份的私钥")
	}
	return nil
}

// LabelNames 列出这个 runner 在 GitHub 上的全部标签：self-hosted、系统、架构在前，用户标签在后。
func (r *Registration) LabelNames() []string {
	names := []string{"self-hosted", r.OSLabel, r.ArchLabel}
	return append(names, r.Labels...)
}

// agentLabel 是登记时的一个标签：名字，加上它是缺省标签（system）还是用户标签（user）。
type agentLabel struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// buildLabels 拼出登记时上报的标签：self-hosted、系统、架构三个缺省标签在前，用户标签在后。
// 操作系统那一个标签只认官方客户端的三个名字（Linux / Windows / macOS）；别的名字——鸿蒙电脑的
// HarmonyOS——按自定义标签登记。所以鸿蒙工位登记的标签里没有 Linux，runs-on: linux 选不中它。
func buildLabels(osLabel, archLabel string, user []string) []agentLabel {
	if osLabel == "" {
		osLabel = DefaultOSLabel
	}
	if archLabel == "" {
		archLabel = DefaultArchLabel
	}
	labels := []agentLabel{
		{Name: "self-hosted", Type: "system"},
		{Name: osLabel, Type: osLabelType(osLabel)},
		{Name: archLabel, Type: "system"},
	}
	for _, l := range user {
		labels = append(labels, agentLabel{Name: l, Type: "user"})
	}
	return labels
}

// osLabelType 说操作系统标签算缺省标签（system）还是自定义标签（user）：名字不分大小写。
func osLabelType(name string) string {
	switch strings.ToLower(name) {
	case "linux", "windows", "macos":
		return "system"
	}
	return "user"
}

// Register 向 GitHub 登记这个 runner。登记令牌只在这次调用里使用，不保存。
//
// GitHub 在第一步的应答里说明走新流程还是旧流程（use_v2_flow），两条流程这里都实现了；
// 之后取任务、上报的做法随流程不同而不同。
func Register(ctx context.Context, opt RegisterOptions) (*Registration, error) {
	if err := opt.validate(); err != nil {
		return nil, err
	}
	a := &api{client: opt.Client, ua: opt.UserAgent, red: opt.Redactor, maxBody: 4 << 20}
	if a.client == nil {
		// 调用方没有给客户端时自建一个，与 github register 子命令用的相同：不读环境里的代理设置、不跟随跳转。
		// 不用 http.DefaultClient——它会按 HTTP_PROXY 这类环境变量经第三方转发请求，登记令牌也在请求里。
		client, err := NewClient(nil)
		if err != nil {
			return nil, err
		}
		a.client = client
	}
	if a.red == nil {
		// 调用方没有给遮蔽器时自建一个：登记令牌无论如何不能出现在错误信息里。
		a.red = logx.NewRedactor()
	}
	a.red.Add(opt.Token)
	remote := "RemoteAuth " + opt.Token
	if opt.Version == "" {
		opt.Version = CompatVersion
	}

	// 第一步：用登记令牌换租户信息——租户地址、访问租户用的令牌、走哪条流程。
	var tenant struct {
		URL         string `json:"url"`
		TokenSchema string `json:"token_schema"`
		Token       string `json:"token"`
		UseV2       bool   `json:"use_v2_flow"`
	}
	if err := a.call(ctx, http.MethodPost, opt.Endpoint.APIBase+"/actions/runner-registration", remote,
		map[string]string{"url": opt.Endpoint.RepoURL, "runner_event": "register"}, &tenant); err != nil {
		return nil, fmt.Errorf("登记的第一步失败—— %w", err)
	}
	a.red.Add(tenant.Token)
	if tenant.Token == "" {
		return nil, errors.New("GitHub 没有给出访问租户用的令牌")
	}
	if tenant.UseV2 {
		return registerV2(ctx, a, opt, remote, opt.Version)
	}
	// 旧流程后面每一步都带着访问租户用的凭据发往第一步给出的地址。它来自 GitHub 的接口，仍然先核对写法，
	// 与保存登记时对它的要求相同；不满足时后面的请求一个也不发。
	if err := serviceBase(tenant.URL); err != nil {
		return nil, fmt.Errorf("GitHub 给出的租户地址不能用—— %w", err)
	}
	return registerLegacy(ctx, a, opt, tenant.URL, tenant.Token, opt.Version)
}

// runnerAuthorization 是新流程登记应答里关于访问凭据的部分。
type runnerAuthorization struct {
	ServerURL     string `json:"server_url"`
	AuthURL       string `json:"authorization_url"`
	ClientID      string `json:"client_id"`
	LegacyAuthURL string `json:"legacy_authorization_url"`
}

// registerV2 走新流程：runner 组、同名检查、登记都在 api.github.com 上，用登记令牌鉴权。
func registerV2(ctx context.Context, a *api, opt RegisterOptions, remote, version string) (*Registration, error) {
	scope := opt.Endpoint.APIBase + "/repos/" + opt.Endpoint.Owner + "/" + opt.Endpoint.Repo + "/actions"

	// runner 组：优先进缺省组。
	var groups struct {
		RunnerGroups []struct {
			ID       int  `json:"id"`
			Default  bool `json:"default"`
			IsHosted bool `json:"is_hosted"`
		} `json:"runner_groups"`
	}
	if err := a.call(ctx, http.MethodGet, scope+"/runner-groups", remote, nil, &groups); err != nil {
		return nil, fmt.Errorf("取 runner 组失败—— %w", err)
	}
	poolID := 0
	for _, g := range groups.RunnerGroups {
		if g.Default {
			poolID = g.ID
			break
		}
	}
	if poolID == 0 {
		for _, g := range groups.RunnerGroups {
			if !g.IsHosted {
				poolID = g.ID
				break
			}
		}
	}
	if poolID == 0 {
		return nil, errors.New("这个仓库下没有可以用的 runner 组")
	}

	// 同名检查：已经有一个同名 runner 时不再登记，免得 GitHub 上留下两份分不清的记录。
	var list struct {
		Runners []struct {
			Name string `json:"name"`
		} `json:"runners"`
	}
	if err := a.call(ctx, http.MethodGet, scope+"/runners?name="+url.QueryEscape(opt.Name), remote, nil, &list); err != nil {
		return nil, fmt.Errorf("查同名 runner 失败—— %w", err)
	}
	for _, r := range list.Runners {
		if strings.EqualFold(r.Name, opt.Name) {
			return nil, fmt.Errorf("%w（%s）", ErrExists, opt.Name)
		}
	}

	body := map[string]any{
		"url":              opt.Endpoint.RepoURL,
		"group_id":         poolID,
		"name":             opt.Name,
		"version":          version,
		"updates_disabled": false,
		"ephemeral":        false,
		"labels":           buildLabels(opt.OSLabel, opt.ArchLabel, opt.Labels),
		"public_key":       opt.Key.PublicKeyXML(),
	}
	var runner struct {
		ID            int64               `json:"id"`
		Name          string              `json:"name"`
		Authorization runnerAuthorization `json:"authorization"`
	}
	if err := a.call(ctx, http.MethodPost, opt.Endpoint.APIBase+"/actions/runners/register", remote, body, &runner); err != nil {
		return nil, fmt.Errorf("登记失败—— %w", err)
	}
	if runner.Authorization.ServerURL == "" || runner.Authorization.AuthURL == "" || runner.Authorization.ClientID == "" {
		return nil, errors.New("GitHub 的登记应答里缺少取消息的地址、换令牌的地址或客户端编号")
	}
	reg := newRegistration(opt, version)
	reg.RunnerID, reg.Name = runner.ID, runner.Name
	reg.Flow = FlowV2
	reg.ServerURL = strings.TrimSuffix(runner.Authorization.ServerURL, "/")
	reg.AuthURL = runner.Authorization.AuthURL
	reg.LegacyAuthURL = runner.Authorization.LegacyAuthURL
	reg.ClientID = runner.Authorization.ClientID
	reg.UsePSS = true
	return reg, nil
}

// newRegistration 是登记结果的公共部分：登记到了哪里，用什么名字、版本、标签登记的。
func newRegistration(opt RegisterOptions, version string) *Registration {
	reg := &Registration{Endpoint: opt.Endpoint, Name: opt.Name, Version: version, Labels: opt.Labels}
	if reg.OSLabel = opt.OSLabel; reg.OSLabel == "" {
		reg.OSLabel = DefaultOSLabel
	}
	if reg.ArchLabel = opt.ArchLabel; reg.ArchLabel == "" {
		reg.ArchLabel = DefaultArchLabel
	}
	return reg
}

// taskAgent 是旧流程登记时上报的 runner 描述。字段名沿用官方客户端的写法。
type taskAgent struct {
	Authorization struct {
		PublicKey struct {
			Exponent string `json:"Exponent"`
			Modulus  string `json:"Modulus"`
		} `json:"PublicKey"`
	} `json:"Authorization"`
	Labels            []agentLabel `json:"Labels"`
	MaxParallelism    int          `json:"MaxParallelism"`
	Name              string       `json:"Name"`
	Version           string       `json:"Version"`
	OSDescription     string       `json:"OSDescription"`
	Enabled           bool         `json:"Enabled"`
	ProvisioningState string       `json:"ProvisioningState"`
	CreatedOn         string       `json:"CreatedOn"`
}

// propertyValue 是旧流程应答里 runner 的一个属性—— $type 说明类型，$value 是取值。
type propertyValue struct {
	Type  string `json:"$type"`
	Value any    `json:"$value"`
}

// dotNetTime 把时刻写成 .NET「O」格式的通用时间写法（七位小数，末尾 Z）。
func dotNetTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.0000000Z")
}

// registerLegacy 走旧流程：在租户地址下选 runner 池、登记 runner，用第一步拿到的令牌鉴权。
func registerLegacy(ctx context.Context, a *api, opt RegisterOptions, tenantURL, tenantToken, version string) (*Registration, error) {
	tenantURL = strings.TrimSuffix(tenantURL, "/")
	bearer := "Bearer " + tenantToken

	var pools struct {
		Value []struct {
			ID       int  `json:"id"`
			IsHosted bool `json:"isHosted"`
			Internal bool `json:"isInternal"`
		} `json:"value"`
	}
	if err := a.call(ctx, http.MethodGet, tenantURL+"/_apis/distributedtask/pools", bearer, nil, &pools); err != nil {
		return nil, fmt.Errorf("取 runner 池失败—— %w", err)
	}
	poolID := 0
	for _, p := range pools.Value {
		if p.Internal {
			poolID = p.ID
			break
		}
	}
	if poolID == 0 {
		for _, p := range pools.Value {
			if !p.IsHosted {
				poolID = p.ID
				break
			}
		}
	}
	if poolID == 0 {
		return nil, errors.New("租户下没有可以用的 runner 池")
	}

	pub := opt.Key.Public()
	body := taskAgent{
		Labels:            buildLabels(opt.OSLabel, opt.ArchLabel, opt.Labels),
		MaxParallelism:    1,
		Name:              opt.Name,
		Version:           version,
		OSDescription:     opt.UserAgent,
		Enabled:           true,
		ProvisioningState: "Provisioned",
		CreatedOn:         dotNetTime(time.Now()),
	}
	body.Authorization.PublicKey.Modulus = base64.StdEncoding.EncodeToString(pub.N.Bytes())
	body.Authorization.PublicKey.Exponent = base64.StdEncoding.EncodeToString(exponentBytes(pub.E))
	var agent struct {
		ID            int64 `json:"id"`
		Authorization struct {
			ClientID string `json:"clientId"`
			AuthURL  string `json:"authorizationUrl"`
		} `json:"authorization"`
		Properties map[string]propertyValue `json:"properties"`
	}
	if err := a.call(ctx, http.MethodPost,
		fmt.Sprintf("%s/_apis/distributedtask/pools/%d/agents?api-version=6.0-preview.2", tenantURL, poolID),
		bearer, body, &agent); err != nil {
		return nil, fmt.Errorf("登记失败—— %w", err)
	}
	if agent.Authorization.ClientID == "" || agent.Authorization.AuthURL == "" {
		return nil, errors.New("GitHub 的登记应答里缺少换令牌的地址或客户端编号")
	}
	reg := newRegistration(opt, version)
	reg.RunnerID, reg.Flow = agent.ID, FlowLegacy
	reg.TenantURL, reg.PoolID = tenantURL, poolID
	reg.AuthURL, reg.ClientID = agent.Authorization.AuthURL, agent.Authorization.ClientID
	if fips, ok := agent.Properties["RequireFipsCryptography"]; ok {
		if b, ok := fips.Value.(bool); ok {
			reg.UsePSS = b
		}
	}
	// 服务端可以指定这个 runner 改走新流程。
	if v, ok := agent.Properties["ServerUrlV2"]; ok {
		if s, ok := v.Value.(string); ok && s != "" {
			reg.Flow = FlowV2
			reg.ServerURL = strings.TrimSuffix(s, "/")
			reg.UsePSS = true
		}
	}
	return reg, nil
}
