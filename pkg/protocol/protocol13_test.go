// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

// 协议 1.3：版本常量、登记请求带的 protocol_version、认领应答与带任务编号的心跳应答里可缺省的 task_credential。

import (
	"encoding/json"
	"testing"
)

func TestProtocol13Constants(t *testing.T) {
	if Version13 != "runner-protocol/1.3" || ProtocolVersion13 != "1.3" {
		t.Errorf("协议 1.3 的版本常量不对：Version13=%q ProtocolVersion13=%q", Version13, ProtocolVersion13)
	}
	// 旧的常量一个都不动：控制面的 Go 模块复用这个包，门槛判断处继续用它们
	if Version11 != "runner-protocol/1.1" || ProtocolVersion11 != "1.1" {
		t.Errorf("1.1 的常量不该变：Version11=%q ProtocolVersion11=%q", Version11, ProtocolVersion11)
	}
	if CodeWorkerTokenNotAllowed != "worker_token_not_allowed" || CodeLineageExpired != "auth_token_lineage_expired" {
		t.Errorf("1.3 的出错码不对：%q %q", CodeWorkerTokenNotAllowed, CodeLineageExpired)
	}
}

// 登记请求带 protocol_version "1.3"（纯版本号，不是 runner-protocol/1.3）；version 仍是二进制版本。
func TestRegisterBodyCarriesProtocolVersion13(t *testing.T) {
	b, err := json.Marshal(RegisterBody{Hostname: "h", ProtocolVersion: ProtocolVersion13, Version: "0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["protocol_version"] != "1.3" {
		t.Errorf("protocol_version 应为 1.3：%s", b)
	}
	if v, ok := m["protocol_version"].(string); !ok || v == Version13 {
		t.Errorf("protocol_version 应是纯版本号：%s", b)
	}
	if m["version"] != "0.0.1" {
		t.Errorf("version 应仍是二进制版本：%s", b)
	}
}

// 认领应答里的 task_credential 可缺省：有就解出来，没有、为 null、写坏了都是 nil（照旧用工位令牌）。
func TestClaimResponseTaskCredentialOptional(t *testing.T) {
	const head = `{"task":{"task_id":"t1","type":"ci.job","mode":"inline","priority":1,"payload":{}},"lease":{"fencing_token":1,"lease_expires_at":"2099-01-01T00:00:00Z","lease_ttl_sec":60}`
	for _, tc := range []struct {
		name string
		raw  string
		want *TaskCredential
	}{
		{"带着凭据", head + `,"task_credential":{"token":"tcred-PLACEHOLDER-0001","expires_at":"2099-01-01T00:00:00Z"}}`,
			&TaskCredential{Token: "tcred-PLACEHOLDER-0001", ExpiresAt: "2099-01-01T00:00:00Z"}},
		{"没有这个字段", head + `}`, nil},
		{"为 null", head + `,"task_credential":null}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c ClaimResponse
			if err := json.Unmarshal([]byte(tc.raw), &c); err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.want == nil && c.TaskCredential != nil:
				t.Errorf("不该解出凭据：%+v", c.TaskCredential)
			case tc.want != nil && (c.TaskCredential == nil || *c.TaskCredential != *tc.want):
				t.Errorf("凭据不对：%+v，want %+v", c.TaskCredential, tc.want)
			}
		})
	}
	// 字段写坏了（不是对象、没有 token）：不当成有凭据，认领应答照常解得出来
	for _, raw := range []string{head + `,"task_credential":"oops"}`, head + `,"task_credential":{"expires_at":"x"}}`} {
		var c ClaimResponse
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			t.Fatalf("写坏的 task_credential 不该让认领应答解不出来：%v", err)
		}
		if c.TaskCredential.Usable() {
			t.Errorf("写坏的 task_credential 不该当成有凭据：%+v", c.TaskCredential)
		}
	}
}

// 带任务编号的心跳应答里可带一张新的任务级凭据；不带任务编号的心跳应答里没有这个字段。
func TestHeartbeatResponseTaskCredentialOptional(t *testing.T) {
	with := `{"renewed":true,"task_credential":{"token":"tcred-PLACEHOLDER-0002","expires_at":"2099-01-02T00:00:00Z"}}`
	var hb HeartbeatResponse
	if err := json.Unmarshal([]byte(with), &hb); err != nil {
		t.Fatal(err)
	}
	if hb.TaskCredential == nil || hb.TaskCredential.Token != "tcred-PLACEHOLDER-0002" || hb.TaskCredential.ExpiresAt != "2099-01-02T00:00:00Z" {
		t.Errorf("新的任务级凭据没有解出来：%+v", hb.TaskCredential)
	}
	var idle HeartbeatResponse
	if err := json.Unmarshal([]byte(`{"renewed":true}`), &idle); err != nil {
		t.Fatal(err)
	}
	if idle.TaskCredential != nil {
		t.Errorf("没有这个字段时应为 nil：%+v", idle.TaskCredential)
	}
}

func TestProtocol13ErrorHelpers(t *testing.T) {
	notAllowed := &ProtocolError{Status: 401, Code: CodeWorkerTokenNotAllowed}
	expired := &ProtocolError{Status: 401, Code: CodeLineageExpired}
	other := &ProtocolError{Status: 409, Code: "fencing_conflict"}
	if !notAllowed.IsWorkerTokenNotAllowed() || notAllowed.IsLineageExpired() {
		t.Error("worker_token_not_allowed 应只认自己")
	}
	if !expired.IsLineageExpired() || expired.IsWorkerTokenNotAllowed() {
		t.Error("auth_token_lineage_expired 应只认自己")
	}
	if other.IsWorkerTokenNotAllowed() || other.IsLineageExpired() {
		t.Error("409 fencing_conflict 不是 1.3 的这两种 401")
	}
	var nilErr *ProtocolError
	if nilErr.IsWorkerTokenNotAllowed() || nilErr.IsLineageExpired() {
		t.Error("nil 上调用应返回 false")
	}
}
