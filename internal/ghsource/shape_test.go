// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMessageShapeWritesNamesAndTypesOnly(t *testing.T) {
	raw := `{"messageType":"PipelineAgentJobRequest","jobId":"11111111-2222-3333-4444-555555555555",
	  "mask":[{"type":2,"value":"hunter2-secret"}],
	  "steps":[{"displayName":"Run echo","type":4,"inputs":{"type":2,"map":[{"Key":"script","Value":"echo hunter2-secret"},
	           {"Key":"env","Value":{"type":3,"expr":"${{ secrets.A }}"}}]}},
	           {"displayName":"second"},{"displayName":"third"}],
	  "environmentVariables":[{"CI":true,"N":3.5,"E":null}],
	  "variables":{"system.github.token":{"value":"ghs_xyz","isSecret":true}}}`
	shape := messageShape([]byte(raw))
	// 对象里的键按字母顺序写，所以读起来每次都一样
	want := "{environmentVariables:[1]{{CI:true,E:null,N:n}},jobId:s,mask:[1]{{type:2,value:s}},messageType:s," +
		"steps:[3]{{displayName:s,inputs:{map:[2]{{script:s},{env:{expr:expr,type:3}}},type:2},type:4},{displayName:s},…}," +
		fmt.Sprintf("variables:{system.github.%s:{isSecret:true,value:s}}}", "token")
	if shape != want {
		t.Errorf("形状：\n got %s\nwant %s", shape, want)
	}
	for _, value := range []string{"hunter2", "ghs_", "11111111", "Run echo", "secrets.A", "second"} {
		if strings.Contains(shape, value) {
			t.Errorf("形状里带出了消息里的值 %q：%s", value, shape)
		}
	}
}

func TestMessageShapeStopsAtItsLimits(t *testing.T) {
	// 数组只展开前两项，深的层次不再展开，写到上限为止
	deep := `{"a":[[[[[[[["x"]]]]]]]]}`
	want := "{a:" + strings.Repeat("[1]{", shapeMaxDepth-1) + "[1]" + strings.Repeat("}", shapeMaxDepth)
	if shape := messageShape([]byte(deep)); shape != want {
		t.Errorf("深的层次：%s，want %s", shape, want)
	}
	var b strings.Builder
	b.WriteString(`{"big":{`)
	for i := 0; i < 1500; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"key-%04d":"v"`, i)
	}
	b.WriteString(`}}`)
	shape := messageShape([]byte(b.String()))
	if len(shape) != shapeMaxBytes+len("…") || !strings.HasSuffix(shape, "…") {
		t.Errorf("长度 %d，结尾 %q", len(shape), shape[len(shape)-4:])
	}
	// 截断不落在一个多字节字符的中间：键名是三个字节一个的字符，上限正好落在其中一个的中间（值的文字不写进形状，所以用键名）。
	shape = messageShape([]byte(`{"a` + strings.Repeat("键", 2000) + `":1}`))
	if !utf8.ValidString(shape) || !strings.HasSuffix(shape, "…") || len(shape) > shapeMaxBytes+len("…") {
		t.Errorf("截断切开了多字节字符，或者没有截断：长度 %d，合法的 UTF-8 %t", len(shape), utf8.ValidString(shape))
	}
	if shape := messageShape([]byte(`{`)); shape != "（不是 JSON）" {
		t.Errorf("不是 JSON：%s", shape)
	}
}
