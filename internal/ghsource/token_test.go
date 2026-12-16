// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// decodeInputs 造一条只有一步的消息，这一步的 inputs 换成给定的写法。
func decodeInputs(t *testing.T, inputs string) (*JobMessage, error) {
	t.Helper()
	return DecodeJobMessage([]byte(`{"jobId":"job-1","plan":{"planId":"plan-1","scopeIdentifier":"proj-1"},
	  "timeline":{"id":"tl-1"},"steps":[{"type":"action","inputs":` + inputs + `}]}`))
}

func TestMappingReadsTemplateTokens(t *testing.T) {
	// 键值对与类型标记不分大小写；只差大小写的两个键算一个，后面的为准。表达式记号的 expr 不带 ${{ }}，
	// 读成 ${{ 表达式 }} 交给执行器（位置信息 file、line、col 不读）
	msg, err := decodeInputs(t, `{"Type":2,"Map":[{"key":"First","value":"one"},{"Key":"first","Value":{"type":0,"lit":"two"}},
	  {"Key":"expr","Value":{"type":3,"expr":"github.sha","file":"w.yml","line":3,"col":5}},
	  {"Key":"fmt","Value":{"type":3,"expr":"format('echo {0} ''q'' {{x}}', inputs.who)"}},
	  {"Key":"num","Value":12},
	  {"Key":"yes","Value":{"Type":5,"Bool":true}},{"Key":"none","Value":{"type":7}},{"Key":"str","Value":{"lit":"no marker"}}]}`)
	if err != nil {
		t.Fatalf("DecodeJobMessage：%v", err)
	}
	want := mapping{"first": "two", "expr": "${{ github.sha }}", "fmt": "${{ format('echo {0} ''q'' {{x}}', inputs.who) }}",
		"num": "12", "yes": "true", "none": "", "str": "no marker"}
	got := msg.Steps[0].Inputs
	if len(got) != len(want) {
		t.Errorf("读到的键：%#v，want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestMappingReadsObjectsWrittenAsKeyValue(t *testing.T) {
	// 回放与测试里的写法：直接写键值的对象，值是标量；没有内容与 null 都是空对象
	msg, err := decodeInputs(t, `{"script":"echo hi","n":1.50,"flag":true,"none":null}`)
	if err != nil {
		t.Fatalf("DecodeJobMessage：%v", err)
	}
	if got := msg.Steps[0].Inputs; got["script"] != "echo hi" || got["n"] != "1.5" || got["flag"] != "true" || got["none"] != "" {
		t.Errorf("直接写键值的对象：%#v", got)
	}
	for _, empty := range []string{`null`, `{"type":2}`, `{"type":2,"map":[]}`} {
		msg, err := decodeInputs(t, empty)
		if err != nil {
			t.Errorf("inputs %s：%v", empty, err)
			continue
		}
		if got := msg.Steps[0].Inputs; got == nil || len(got) != 0 {
			t.Errorf("inputs %s：读成 %#v，应该是空对象", empty, got)
		}
	}
}

func TestMappingRejectsWhatItCannotRead(t *testing.T) {
	cases := map[string]string{
		"值是数组记号":      `{"type":2,"map":[{"Key":"a","Value":{"type":1,"seq":["x"]}}]}`,
		"值是对象记号":      `{"type":2,"map":[{"Key":"a","Value":{"type":2,"map":[]}}]}`,
		"值是插入表达式":     `{"type":2,"map":[{"Key":"a","Value":{"type":4,"directive":"x"}}]}`,
		"类型标记不认识":     `{"type":2,"map":[{"Key":"a","Value":{"type":9}}]}`,
		"不是映射记号":      `{"type":1,"seq":[]}`,
		"类型标记是文字":     `{"type":"x","a":"b"}`,
		"map 不是数组":    `{"type":2,"map":{"a":"b"}}`,
		"键值对缺 Value":  `{"type":2,"map":[{"Key":"a"}]}`,
		"键值对缺 Key":    `{"type":2,"map":[{"Value":"a"}]}`,
		"不是对象":        `[1,2]`,
		"直接写的对象里嵌了对象": `{"a":{"b":1}}`,
	}
	for name, inputs := range cases {
		if _, err := decodeInputs(t, inputs); !errors.Is(err, ErrBadJobMessage) {
			t.Errorf("%s：inputs %s 得到 %v，应当读不出来", name, inputs, err)
		}
	}
}

// defaults 的每一层与它里面的每一段都是映射记号（段下面直接是值）；run 没有值（null）时那一层把 run 的缺省值清空。
func TestDefaultsLayerReadsTemplateTokens(t *testing.T) {
	raw := `{"jobId":"job-1","plan":{"planId":"plan-1","scopeIdentifier":"proj-1"},"timeline":{"id":"tl-1"},"steps":[],
	  "defaults":[
	    {"type":2,"map":[{"Key":"steps","Value":{"type":2,"map":[{"Key":"run","Value":"x"}]}}]},
	    {"type":2,"map":[{"Key":"run","Value":null}]},
	    {"type":2,"map":[{"Key":"run","Value":{"type":2,"map":[{"Key":"shell","Value":"bash"}]}}]},
	    {"type":2,"map":[{"Key":"run","Value":{"type":2,"map":[{"Key":"shell","Value":{"type":3,"expr":"matrix.shell"}},
	      {"Key":"working-directory","Value":"src"}]}}]},
	    null]}`
	msg, err := DecodeJobMessage([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeJobMessage：%v", err)
	}
	layers := msg.Defaults
	if len(layers) != 5 {
		t.Fatalf("读到的层数：%d，want 5", len(layers))
	}
	if got := layers[0]["steps"]; got["run"] != "x" {
		t.Errorf("steps 段：%#v", got)
	}
	if got := layers[0]["run"]; got != nil {
		t.Errorf("这一层没有 run 段，读成了 %#v", got)
	}
	if got := layers[1]["run"]; got == nil || len(got) != 0 {
		t.Errorf("run 没有值时应当是空对象：%#v", got)
	}
	if got := layers[2]["run"]; got["shell"] != "bash" {
		t.Errorf("第三层：%#v", got)
	}
	last := layers[3]["run"]
	if last["shell"] != "${{ matrix.shell }}" || last["working-directory"] != "src" {
		t.Errorf("第四层：%#v", last)
	}
	if got := layers[4]; got == nil || len(got) != 0 {
		t.Errorf("没有内容的层应当是空对象：%#v", got)
	}
	if run := jobRunDefaults(layers); run["shell"] != "${{ matrix.shell }}" || run["working-directory"] != "src" {
		t.Errorf("jobRunDefaults：%#v", run)
	}
	if run := jobRunDefaults(append(layers, defaultsLayer{"run": {}})); len(run) != 0 {
		t.Errorf("后面一层 run 没有值时应当清空：%#v", run)
	}
	for name, defaults := range map[string]string{
		"层是数组":     `[["x"]]`,
		"层是别的记号":   `[{"type":3,"expr":"x"}]`,
		"run 是数组":  `[{"type":2,"map":[{"Key":"run","Value":["x"]}]}]`,
		"run 是表达式": `[{"type":2,"map":[{"Key":"run","Value":{"type":3,"expr":"x"}}]}]`,
		"值下面还有一层":  `[{"type":2,"map":[{"Key":"run","Value":{"type":2,"map":[{"Key":"shell","Value":{"type":2,"map":[]}}]}}]}]`,
	} {
		_, err := DecodeJobMessage([]byte(`{"jobId":"job-1","plan":{"planId":"p","scopeIdentifier":"s"},"timeline":{"id":"t"},"defaults":` + defaults + `}`))
		if !errors.Is(err, ErrBadJobMessage) {
			t.Errorf("%s：得到 %v，应当读不出来", name, err)
		}
	}
}

// GitHub 现在下发的消息里 plan 没有 scopeIdentifier（只有旧版的接口用它），不算读不出来；planId 必须有。
func TestDecodeJobMessageWithoutScopeIdentifier(t *testing.T) {
	msg, err := DecodeJobMessage([]byte(`{"jobId":"job-1","plan":{"planId":"plan-1","planType":"Plan","version":8},"timeline":{"id":"tl-1"}}`))
	if err != nil || msg == nil || msg.Plan.PlanID != "plan-1" || msg.Plan.ScopeIdentifier != "" {
		t.Errorf("没有 scopeIdentifier 的消息应当读得出来：%v", err)
	}
	if _, err := DecodeJobMessage([]byte(`{"jobId":"job-1","plan":{"planType":"Plan"},"timeline":{"id":"tl-1"}}`)); !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("没有 planId 应当读不出来，得到 %v", err)
	}
}

func TestTokenValueReadsScalarsAndExpressions(t *testing.T) {
	raw := `{"jobId":"job-1","plan":{"planId":"plan-1","scopeIdentifier":"proj-1"},"timeline":{"id":"tl-1"},"steps":[
	  {"type":"action","displayNameToken":{"type":0,"lit":"Run ${{ inputs.who }}"},"continueOnError":{"type":3,"expr":"false"},
	   "timeoutInMinutes":{"type":6,"num":5}},
	  {"type":"action","displayNameToken":"Run plain","continueOnError":true,"timeoutInMinutes":2.5},
	  {"type":"action","displayNameToken":{"type":3,"expr":"format('Run {0}', inputs.who)"},"continueOnError":"always()","timeoutInMinutes":null}]}`
	msg := mustDecode(t, raw)
	first, second, third := msg.Steps[0], msg.Steps[1], msg.Steps[2]
	if got := first.DisplayNameToken.Value(); got != "Run ${{ inputs.who }}" {
		t.Errorf("带类型标记的字符串记号：%#v", got)
	}
	// continueOnError 的表达式记号留下表达式原文：执行器把这个位置上的字符串直接当表达式求
	if got := first.ContinueOnError.Value(); got != "false" {
		t.Errorf("表达式记号：%#v", got)
	}
	if got := first.TimeoutInMinutes.Value(); got != float64(5) {
		t.Errorf("带类型标记的数字记号：%#v", got)
	}
	if got := second.DisplayNameToken.Value(); got != "Run plain" {
		t.Errorf("直接的字符串：%#v", got)
	}
	if got := second.ContinueOnError.Value(); got != true {
		t.Errorf("直接的布尔：%#v", got)
	}
	if got := second.TimeoutInMinutes.Value(); got != float64(2.5) {
		t.Errorf("直接的数字：%#v", got)
	}
	if got := third.TimeoutInMinutes.Value(); got != nil {
		t.Errorf("null：%#v", got)
	}
	// 展示名的表达式记号读成模板，执行器按模板求值
	if got := third.DisplayNameToken.Value(); got != "${{ format('Run {0}', inputs.who) }}" {
		t.Errorf("展示名的表达式记号：%#v", got)
	}
	if !msg.Steps[0].IsEnabled() || msg.Steps[1].DisplayNameToken.Value() != "Run plain" {
		t.Errorf("读出来的值不对：%#v", msg.Steps[1].DisplayNameToken.Value())
	}

	_, err := DecodeJobMessage([]byte(`{"jobId":"job-1","plan":{"planId":"p","scopeIdentifier":"s"},"timeline":{"id":"t"},
	  "steps":[{"type":"action","continueOnError":{"type":1,"seq":[]}}]}`))
	if !errors.Is(err, ErrBadJobMessage) {
		t.Errorf("只要一个值的位置上是数组记号时应当读不出来，得到 %v", err)
	}
}

// 表达式记号的原文缺失或不是字符串：读不出来。以前悄悄还原成空的 ${{  }}，整条消息照常读入，到执行时才以语法错误结束。
func TestMappingRejectsExpressionWithoutText(t *testing.T) {
	for name, inputs := range map[string]string{
		"表达式记号没有 expr":       `{"type":2,"map":[{"Key":"a","Value":{"type":3}}]}`,
		"表达式记号的 expr 不是字符串":  `{"type":2,"map":[{"Key":"a","Value":{"type":3,"expr":7}}]}`,
		"表达式记号的 expr 是 null": `{"type":2,"map":[{"Key":"a","Value":{"type":3,"expr":null}}]}`,
		"值的位置上是空的表达式记号":      `{"type":3}`,
	} {
		if _, err := decodeInputs(t, inputs); !errors.Is(err, ErrBadJobMessage) {
			t.Errorf("%s：inputs %s 得到 %v，应当读不出来", name, inputs, err)
		}
	}
	// 字符串记号没有 lit 时当作空串（同官方客户端读到 null 的情形）。
	msg, err := decodeInputs(t, `{"a":{"type":0},"b":{"type":0,"lit":null}}`)
	if err != nil {
		t.Fatalf("字符串记号没有 lit：%v", err)
	}
	if got := msg.Steps[0].Inputs; got["a"] != "" || got["b"] != "" {
		t.Errorf("字符串记号没有 lit：读成 %#v，应当是空串", got)
	}
}

// 应答到了读取的上限（4 MiB）：消息过大，错误里写明原因——不然只看得到「不是 JSON」。
func TestRunServiceAcquireReportsOversizedMessage(t *testing.T) {
	f, s := newTestRunService(t)
	f.route("POST", "/run/acquirejob", rawHandler(200, `{"pad":"`+strings.Repeat("x", 4<<20)+`"}`))
	_, err := s.AcquireJob(context.Background(), AcquireJobRequest{JobMessageID: "rr-1", RunnerOS: "Linux"})
	if !errors.Is(err, ErrBadJobMessage) || !strings.Contains(err.Error(), "消息过大") || strings.Contains(err.Error(), "不是 JSON") {
		t.Errorf("应答过大时的错误 = %v，应当写明消息过大", err)
	}
}

func TestAcquireJobReportsMessageShape(t *testing.T) {
	f, s := newTestRunService(t)
	// 消息读不出来：错误里带上消息的形状——看得出是哪里与约定的写法不同，并且不带任何值
	body := `{"messageType":"PipelineAgentJobRequest","jobId":"job-secret-id","plan":{"planId":"plan-1"},
	  "steps":[{"type":"action","inputs":{"type":2,"map":[{"Key":"script","Value":{"type":9}}]}}],
	  "variables":{"system.github.token":{"value":"value-must-not-show","isSecret":true}}}`
	f.route("POST", "/run/acquirejob", rawHandler(200, body))
	_, err := s.AcquireJob(context.Background(), AcquireJobRequest{JobMessageID: "rr-1", RunnerOS: "Linux"})
	if err == nil {
		t.Fatal("AcquireJob：消息读不出来时应当报错")
	}
	text := err.Error()
	if !errors.Is(err, ErrBadJobMessage) || !strings.Contains(text, "消息的形状") ||
		!strings.Contains(text, "inputs:{map:[1]{{script:") {
		t.Errorf("错误里应当带消息的形状：%v", err)
	}
	for _, value := range []string{"job-secret-id", "value-must-not-show"} {
		if strings.Contains(text, value) {
			t.Errorf("错误里带出了消息里的值 %q：%v", value, err)
		}
	}
}
