// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// renewAhead：离过期还有这么久时就去换新的令牌，免得请求发到一半过期。
const renewAhead = 30 * time.Second

// tokenSource 用长期私钥换访问令牌，并在过期之前缓存同一枚。
type tokenSource struct {
	api      *api
	key      *Key
	clientID string
	authURL  string
	pss      bool // 自签 JWT 用 PS256 还是 RS256

	now   func() time.Time
	mu    sync.Mutex
	token string
	exp   time.Time
}

func newTokenSource(a *api, key *Key, clientID, authURL string, pss bool) *tokenSource {
	return &tokenSource{api: a, key: key, clientID: clientID, authURL: authURL, pss: pss, now: time.Now}
}

type oauthResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int    `json:"expires_in"`
	TokenType        string `json:"token_type"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// Invalidate 丢掉缓存的访问令牌，下一次取令牌时重新换（服务端要求刷新时用）。
func (t *tokenSource) Invalidate() {
	t.mu.Lock()
	t.token = ""
	t.mu.Unlock()
}

// Token 给出一枚可以用的访问令牌：还在有效期内的直接用缓存，否则重新换。
func (t *tokenSource) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if t.token != "" && now.Add(renewAhead).Before(t.exp) {
		return t.token, nil
	}
	assertion, err := clientAssertion(t.key, t.pss, t.clientID, t.authURL, now)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {t.clientID},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.authURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if t.api.ua != "" {
		req.Header.Set("User-Agent", t.api.ua)
	}
	resp, err := t.api.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("连不上 GitHub（POST %s）—— %s", pathOf(t.authURL), t.api.scrub(err.Error()))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var parsed oauthResponse
	// 服务端在参数不对时返回 400，说明写在 JSON 应答里；其余状态码按失败处理。
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
		return "", &HTTPError{Status: resp.StatusCode, Op: "POST " + pathOf(t.authURL), Message: t.api.scrub(string(body))}
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("看不懂换令牌的应答—— %w", err)
	}
	if parsed.Error != "" {
		return "", &OAuthError{Status: resp.StatusCode, Code: parsed.Error, Description: t.api.scrub(parsed.ErrorDescription)}
	}
	if parsed.AccessToken == "" || parsed.ExpiresIn <= 0 {
		return "", fmt.Errorf("换令牌的应答里没有可用的令牌（状态码 %d）", resp.StatusCode)
	}
	if t.api.red != nil {
		t.api.red.Forget(t.token)
		t.api.red.Add(parsed.AccessToken)
	}
	t.token, t.exp = parsed.AccessToken, now.Add(time.Duration(parsed.ExpiresIn)*time.Second)
	return t.token, nil
}
