// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package runner

// 控制面地址里的用户信息（安全审计 R-06）。配置里的地址现在不许带用户名与口令（config.Validate 会拒绝），这里查的是兜底：
// 配置对象或旧的身份记录里如果还带着口令的地址，状态输出、日志、标准错误里都不能出现口令，续期一次之后身份记录里也不再有它。
// 用例里的口令是占位值，不是真实口令。

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

const placeholderPassword = "placeholder-password-not-real"

// status 的 control_url 按脱敏后的写法给出（文本输出与 --json 都用这一份）。
func TestStatusRedactsControlURL(t *testing.T) {
	f := newFixture(t)
	f.cfg.BaseURL = strings.Replace(f.cfg.BaseURL, "://", "://placeholder-user:"+placeholderPassword+"@", 1)
	f.rebuild(f.fc.Ticket())
	s := f.r.Status()
	if want := strings.Replace(f.cfg.BaseURL, placeholderPassword, "xxxxx", 1); s.ControlURL != want {
		t.Errorf("control_url = %q，应为 %q", s.ControlURL, want)
	}
	if s.ControlURL == "" || protocol.EndpointOf(s.ControlURL) != protocol.EndpointOf(f.cfg.BaseURL) {
		t.Errorf("脱敏不应改变地址的协议、主机、端口：%q", s.ControlURL)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), placeholderPassword) {
		t.Errorf("status 的 JSON 输出里出现了地址里的口令：%s", raw)
	}
}

// 旧的身份记录里存着带口令的地址（与现在的控制面是同一个，只是写法上带着用户信息）：身份照常可用，不重新登记；
// 日志与标准错误里不出现口令；续期一次之后，写回的身份记录里只留下协议、主机、端口。
func TestOldIdentityWithPasswordInEndpointIsHiddenAndDroppedOnRenew(t *testing.T) {
	f := newFixture(t)
	u, err := url.Parse(f.cfg.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	fs := &secrets.FileStore{Path: filepath.Join(t.TempDir(), "state", "worker.json")}
	// wk-0 是假控制面里这枚令牌的工位号；令牌还剩 48 小时，续期窗口设成 72 小时，一启动就该续期
	old := f.validIdentity("wk-0", f.fc.WorkerToken(), u.Scheme+"://placeholder-user:"+placeholderPassword+"@"+u.Host)
	old.RenewBeforeSec = 72 * 3600
	if err := fs.Save(old); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	f.r = build13(t, f, fs, func() (string, error) { return f.fc.Ticket(), nil }, &stderr, f.execs)
	f.runUntilRenewed(t)
	if n := len(f.fc.Registers()); n != 0 {
		t.Errorf("同一个控制面地址只是写法上带着用户信息，不应重新登记，实际登记 %d 次", n)
	}
	cur, err := fs.Load()
	if err != nil || cur == nil {
		t.Fatalf("续期之后应有一份身份记录：%v", err)
	}
	if cur.ControlEndpoint != protocol.EndpointOf(f.cfg.BaseURL) {
		t.Errorf("续期写回的控制面地址应改成规范写法 %q，实际 %q", protocol.EndpointOf(f.cfg.BaseURL), cur.ControlEndpoint)
	}
	if text, err := os.ReadFile(fs.Path); err != nil || strings.Contains(string(text), placeholderPassword) {
		t.Errorf("续期之后身份文件里不应再有口令：%s（err=%v）", text, err)
	}
	for name, text := range map[string]string{"日志": f.logs.String(), "标准错误": stderr.String()} {
		if strings.Contains(text, placeholderPassword) {
			t.Errorf("%s里出现了身份记录里的口令：%s", name, text)
		}
	}
}

// 旧的身份记录里存着另一个控制面的地址、写法上带着口令：说明「为什么要重新登记」的文字里口令打码。
// 身份记录里的地址不是控制面地址的写法（比如没写协议）时只说无法识别，不照抄。
func TestReasonForOldEndpointWithPasswordIsRedacted(t *testing.T) {
	f := newFixture(t)
	fs := &secrets.MemoryStore{}
	if err := fs.Save(f.validIdentity("wk-old", oldWorkerToken, "https://placeholder-user:"+placeholderPassword+"@old-control.example")); err != nil {
		t.Fatal(err)
	}
	f.r = build13(t, f, fs, func() (string, error) { return f.fc.Ticket(), nil }, nil, f.execs)
	ok, reason := f.r.NeedsRegister()
	if !ok {
		t.Fatal("控制面地址变了，应当需要重新登记")
	}
	if !strings.Contains(reason, "https://placeholder-user:xxxxx@old-control.example") {
		t.Errorf("原因里应写出打码之后的旧地址：%s", reason)
	}
	if strings.Contains(reason, placeholderPassword) {
		t.Errorf("原因里出现了口令：%s", reason)
	}
	if s := f.r.Status(); s.Registered || !strings.Contains(s.Reason, "placeholder-user:xxxxx@") || strings.Contains(s.Reason, placeholderPassword) {
		t.Errorf("status 里的原因不对：%+v", s)
	}
	if shown := shownEndpoint("placeholder-user:" + placeholderPassword + "@old-control.example"); shown != "（无法识别的地址）" {
		t.Errorf("不是控制面地址写法的记录不应照抄，实际 %q", shown)
	}
	if shown := shownEndpoint(""); shown != "（没有记录）" {
		t.Errorf("没有记录时应说明没有记录，实际 %q", shown)
	}
}
