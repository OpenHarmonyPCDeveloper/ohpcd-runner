// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package miniyaml

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, src string) *Node {
	t.Helper()
	n, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse：%v\n%s", err, src)
	}
	return n
}

func mustFail(t *testing.T, src string, want ...string) {
	t.Helper()
	_, err := Parse([]byte(src))
	if err == nil {
		t.Fatalf("应该解析失败，却成功了：\n%s", src)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("错误里缺 %q：%v", w, err)
		}
	}
}

// wantValue：把子树换成通用值之后与 want 相等（数字按原文比）。
func wantValue(t *testing.T, n *Node, want any, what string) {
	t.Helper()
	got := n.Value()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s：\n got %#v\nwant %#v", what, got, want)
	}
}

func TestParseCompositeActionManifest(t *testing.T) {
	// GitHub 文档「创建复合操作」里的示例 action.yml（原文照抄，只改了缩进风格）
	n := mustParse(t, `name: 'Hello World'
description: 'Greet someone'
inputs:
  who-to-greet:  # 谁会被问候
    description: 'Who to greet'
    required: true
    default: 'World'
outputs:
  random-number:
    description: "Random Number"
    value: ${{ steps.random-number-generator.outputs.random-id }}
runs:
  using: "composite"
  steps:
    - run: echo Hello ${{ inputs.who-to-greet }}.
      shell: bash
    - id: random-number-generator
      run: echo "randomNumber=$(echo $RANDOM)" >> $GITHUB_OUTPUT
      shell: bash
`)
	if n.Kind() != Mapping || n.Len() != 5 {
		t.Fatalf("根应是 5 个键的映射：%d %d", n.Kind(), n.Len())
	}
	var keys []string
	for i := 0; i < n.Len(); i++ {
		keys = append(keys, n.Key(i))
	}
	if want := []string{"name", "description", "inputs", "outputs", "runs"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("键的顺序要保留：%v，want %v", keys, want)
	}
	if name, _ := n.Get("name"); name.Text() != "Hello World" {
		t.Errorf("单引号：%q", name.Text())
	}
	inputs, _ := n.Get("inputs")
	if inputs.Kind() != Mapping || inputs.Len() != 1 || inputs.Key(0) != "who-to-greet" {
		t.Fatalf("inputs 不对：%+v", inputs)
	}
	who := inputs.At(0)
	wantValue(t, who, map[string]any{"description": "Who to greet", "required": true, "default": "World"}, "inputs.who-to-greet")
	runs, _ := n.Get("runs")
	if runs.At(0).Text() != "composite" {
		t.Errorf("using：%q", runs.At(0).Text())
	}
	steps, _ := runs.Get("steps")
	if steps.Kind() != Sequence || steps.Len() != 2 {
		t.Fatalf("runs.steps 不对：%+v", steps)
	}
	wantValue(t, steps.At(0), map[string]any{"run": "echo Hello ${{ inputs.who-to-greet }}.", "shell": "bash"}, "steps[0]")
	wantValue(t, steps.At(1), map[string]any{
		"id": "random-number-generator", "run": "echo \"randomNumber=$(echo $RANDOM)\" >> $GITHUB_OUTPUT", "shell": "bash",
	}, "steps[1]")
	out, _ := n.Get("outputs")
	v, _ := out.At(0).Get("value")
	if v.Text() != "${{ steps.random-number-generator.outputs.random-id }}" {
		t.Errorf("outputs 的 value：%q", v.Text())
	}
}

func TestParseBlockStyles(t *testing.T) {
	n := mustParse(t, "steps:\n- run: a\n  shell: bash\n- run: b\nother:\n  - - x\n    - y\n  -\n    k: v\nempty:\nlist: []\nmap: {}\n")
	steps, _ := n.Get("steps")
	if steps.Kind() != Sequence || steps.Len() != 2 {
		t.Fatalf("与键同级的序列：%+v", steps)
	}
	wantValue(t, steps.At(0), map[string]any{"run": "a", "shell": "bash"}, "steps[0]")
	wantValue(t, steps.At(1), map[string]any{"run": "b"}, "steps[1]")
	other, _ := n.Get("other")
	if other.Kind() != Sequence || other.Len() != 2 || other.At(0).Kind() != Sequence || other.At(0).Len() != 2 ||
		other.At(0).At(1).Text() != "y" || other.At(1).Kind() != Mapping {
		t.Errorf("嵌套序列 / 「-」后面是块：%+v", other)
	}
	if e, _ := n.Get("empty"); !e.IsNull() {
		t.Errorf("没写值 = null：%+v", e)
	}
	for _, k := range []string{"list", "map"} {
		if v, _ := n.Get(k); v.Len() != 0 {
			t.Errorf("%s 应是空的流式集合：%+v", k, v)
		}
	}
}

func TestParseScalars(t *testing.T) {
	n := mustParse(t, `int: 1
neg: -5
dec: 3.10
exp: 1e5
plus: +2
yes: yes
bool: true
nul: null
tilde: ~
str: hello world
quoted-number: '42'
double: "a\tb\n\"q\" \\ \u00e9 \x41"
single: 'it''s'
trailing:   value with spaces
hash: a#b
comment: value  # 不是内容
quoted-hash: "a # b"
multi: first
  second

  third
`)
	want := map[string]any{
		"int": json.Number("1"), "neg": json.Number("-5"), "dec": json.Number("3.10"), "exp": "1e5", "plus": json.Number("+2"),
		"yes": "yes", "bool": true, "nul": nil, "tilde": nil, "str": "hello world", "quoted-number": "42",
		"double": "a\tb\n\"q\" \\ é A", "single": "it's", "trailing": "value with spaces", "hash": "a#b",
		"comment": "value", "quoted-hash": "a # b", "multi": "first second\nthird",
	}
	wantValue(t, n, want, "标量")
}

func TestParseBlockScalar(t *testing.T) {
	n := mustParse(t, "run: |\n  echo a\n    echo b\n\n  echo c\nnext: 1\n")
	run, _ := n.Get("run")
	if run.Text() != "echo a\n  echo b\n\necho c\n" {
		t.Errorf("字面块： %q", run.Text())
	}
	if v, _ := n.Get("next"); v.Text() != "1" {
		t.Errorf("块标量之后回到上一级：%q", v.Text())
	}
	n = mustParse(t, "a: |-\n  x\n  y\nb: |+\n  z\n\n\nc: >\n  one\n  two\n\n  three\n    more\nd: |2\n    k\n")
	if v, _ := n.Get("a"); v.Text() != "x\ny" {
		t.Errorf("|- 去掉末尾换行：%q", v.Text())
	}
	if v, _ := n.Get("b"); v.Text() != "z\n\n\n" {
		t.Errorf("|+ 保留末尾换行：%q", v.Text())
	}
	if v, _ := n.Get("c"); v.Text() != "one two\nthree\n  more\n" {
		t.Errorf("> 折叠：%q", v.Text())
	}
	if v, _ := n.Get("d"); v.Text() != "  k\n" {
		t.Errorf("缩进指示（|2：内容从第 2 列算起，多出来的是内容本身）：%q", v.Text())
	}
	n = mustParse(t, "- |\n  only\n- |-\n  stripped\n")
	if n.Kind() != Sequence || n.At(0).Text() != "only\n" || n.At(1).Text() != "stripped" {
		t.Errorf("序列项里的块标量：%q %q", n.At(0).Text(), n.At(1).Text())
	}
}

func TestParseQuotedAcrossLines(t *testing.T) {
	n := mustParse(t, "a: \"first\n  second\"\nb: 'x\n\n  y'\nc:\n  \"escaped\\\n  continuation\"\n")
	if v, _ := n.Get("a"); v.Text() != "first second" {
		t.Errorf("双引号折行：%q", v.Text())
	}
	if v, _ := n.Get("b"); v.Text() != "x\ny" {
		t.Errorf("空行变换行：%q", v.Text())
	}
	if v, _ := n.Get("c"); v.Text() != "escapedcontinuation" {
		t.Errorf("行尾的反斜杠续行：%q", v.Text())
	}
}

func TestParseFlow(t *testing.T) {
	n := mustParse(t, "a: [1, 'two', [3, 4], {k: v, \"q\": \"w\"}]\nb: [\n  x,\n  y,\n]\nc: {n: null, e: }\nd: [a, b] # 注释\n")
	wantValue(t, n, map[string]any{
		"a": []any{json.Number("1"), "two", []any{json.Number("3"), json.Number("4")}, map[string]any{"k": "v", "q": "w"}},
		"b": []any{"x", "y"},
		"c": map[string]any{"n": nil, "e": nil},
		"d": []any{"a", "b"},
	}, "流式集合")
}

func TestParseDocumentFraming(t *testing.T) {
	for _, head := range []string{"", "---\n", "%YAML 1.2\n---\n"} {
		n := mustParse(t, head+"name: x\n...\nignored: 1\n")
		if v, _ := n.Get("name"); v.Text() != "x" || v == nil {
			t.Errorf("文档开头 / 结尾标记（%q）：%+v", head, n)
		}
	}
	n := mustParse(t, "\uFEFFa: 1\r\nb: 2\r\n")
	if n.Len() != 2 {
		t.Errorf("BOM 与 CRLF：%+v", n)
	}
}

func TestParseRejects(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"a:\n\tb: 1\n", "缩进不能用制表符"},
		{"run: echo \"a: b\"\n", "标量里出现了「: 」"},
		{"a: 1\na: 2\n", "键重复了"},
		{"a: &anchor 1\nb: *anchor\n", "锚点"},
		{"a: !!str 1\n", "锚点"},
		{"a: \"unterminated\nb: 1\n", "引号没有闭合"},
		{"a: [1, 2\nb: 3\n", "没有闭合"},
		{"a: 1\n---\nb: 2\n", "只能有一个文档"},
		{"a: 1\n? complex\n", "不是「键: 值」"},
		{"? complex\n: v\n", "显式键"},
		{"a: x\n  b: 2\n", "标量里出现了「: 」"},
		{"a: \"x\" y\n", "引号标量后面还有内容"},
		{"a: \"\\q\"\n", "转义"},
		{"a: \"\\u00\"\n", "十六进制"},
		{"a: |\n  x\n  y\n bad\n", "缩进多了一层"},
		{"", "文件是空的"},
	}
	for _, c := range cases {
		mustFail(t, c.src, c.want)
	}
	if _, err := Parse([]byte("a: \x00\n")); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Errorf("NUL：%v", err)
	}
	if _, err := Parse(make([]byte, MaxBytes+1)); err == nil {
		t.Error("超过大小上限应该报错")
	}
}

func TestParseDeepNestingIsBounded(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString(strings.Repeat(" ", i) + "k:\n")
	}
	_, err := Parse([]byte(b.String()))
	if err == nil || !strings.Contains(err.Error(), "嵌套") {
		t.Errorf("嵌套太深应该报错：%v", err)
	}
}

func TestNodeAccessors(t *testing.T) {
	n := mustParse(t, "a: 1\nseq:\n- x\n")
	if _, ok := n.Get("zzz"); ok {
		t.Error("Get 不存在的键")
	}
	if s, _ := n.Get("seq"); s.At(0).Text() != "x" || s.Line() != 3 || s.At(0).Line() != 3 {
		t.Errorf("序列节点的访问器：%+v", s)
	}
	if a, _ := n.Get("a"); a.Text() != "1" || a.Line() != 1 || a.Len() != 0 {
		t.Errorf("标量节点的访问器：%+v", a)
	}
	var typedErr *Error
	if _, ok := interface{}(&Error{}).(*Error); !ok || typedErr != nil {
		t.Error("Error 类型")
	}
	if (&Error{Line: 3, Msg: "x"}).Error() != "第 3 行：x" {
		t.Error("Error 的句子")
	}
}
