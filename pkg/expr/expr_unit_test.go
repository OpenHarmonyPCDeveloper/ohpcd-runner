// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

// 下面这些是语料没有覆盖、由 Runner 自己的单测钉住的行为。期望值都对着控制面的 runs/expr.py 核对过。

// mustEval 解析并求值，出错就让测试失败。
func mustEval(t *testing.T, src string, ctx map[string]any, opt EvalOptions) any {
	t.Helper()
	v, err := evaluateSource(src, ctx, opt)
	if err != nil {
		t.Fatalf("%s：求值出错：%v", src, err)
	}
	return v
}

// evalErr 返回表达式的错误（不是 *Error 就是 nil）。
func evalErr(src string, ctx map[string]any, opt EvalOptions) *Error {
	_, err := evaluateSource(src, ctx, opt)
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

func noRoots(status Status) EvalOptions { return EvalOptions{Status: status} }

var okStatus = Status{Success: true}

func text(t *testing.T, src string) string {
	t.Helper()
	return ToText(mustEval(t, src, nil, noRoots(okStatus)))
}

func TestUnitArithmeticIsPlainSyntaxError(t *testing.T) {
	// GitHub 表达式没有算术：这些写法就是语法错误（不再是「GitHub 合法、本引擎没做」）
	for _, src := range []string{"1 + 2", "1 - 2", "1 * 2", "1 / 2", "1 % 2", "a * b", "1 + +2", "1.5 + 1",
		"true + 1", "(1) + (2)", "1.5 - 1", "1 +2", "1 -2", "-x", "+x", "1 +"} {
		if e := evalErr(src, nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
			t.Errorf("%s：应该是语法错误，得到 %v", src, e)
		}
	}
	// 以 - / + 开头的记号只有是数字才合法：!-1 是「取反 负一」
	if got := text(t, "!-1"); got != "false" {
		t.Errorf("!-1：期望 false，得到 %s", got)
	}
	if got := mustEval(t, "-Infinity", nil, noRoots(okStatus)); got != math.Inf(-1) {
		t.Errorf("-Infinity：期望 -Inf，得到 %v", got)
	}
}

func TestUnitArityCheckedAtParse(t *testing.T) {
	// 参数个数在解析时按函数表检查，少了或多了都是 argument 错误（求值时走不到也算）
	cases := map[string]string{
		"contains('a')":                  string(CodeArgument),
		"contains('a', 'b', 'c')":        string(CodeArgument),
		"format()":                       string(CodeArgument),
		"fromJSON('1', '2')":             string(CodeArgument),
		"join()":                         string(CodeArgument),
		"join(fromJSON('[]'), ',', 'x')": string(CodeArgument),
		"toJSON()":                       string(CodeArgument),
		"toJSON(1, 2)":                   string(CodeArgument),
		"startsWith('a')":                string(CodeArgument),
		"endsWith('a', 'b', 'c')":        string(CodeArgument),
		"success(1)":                     string(CodeArgument),
		"always()":                       "",
		"failure()":                      "",
		"case(true, 1)":                  string(CodeArgument),
		"case(true, 1, 2, 3)":            string(CodeArgument),
		"case(true, 1, 2)":               "",
		"false && contains('a')":         string(CodeArgument),
		"hashFiles()":                    string(CodeArgument),
	}
	for src, code := range cases {
		e := evalErr(src, nil, noRoots(okStatus))
		switch {
		case code == "" && e != nil:
			t.Errorf("%s：不该报错，得到 %v", src, e)
		case code != "" && (e == nil || string(e.Code) != code):
			t.Errorf("%s：期望错误类别 %s，得到 %v", src, code, e)
		}
	}
	// hashFiles 的参数上限是 255 个
	many := "hashFiles(" + strings.TrimSuffix(strings.Repeat("'a',", 255), ",") + ")"
	if e := evalErr(many, nil, noRoots(okStatus)); e != nil {
		t.Errorf("255 个参数的 hashFiles 不该在解析时报错，得到 %v", e)
	}
	tooMany := "hashFiles(" + strings.TrimSuffix(strings.Repeat("'a',", 256), ",") + ")"
	if e := evalErr(tooMany, nil, noRoots(okStatus)); e == nil || e.Code != CodeArgument {
		t.Errorf("256 个参数的 hashFiles：期望 argument 错误，得到 %v", e)
	}
}

func TestUnitLimits(t *testing.T) {
	// 长度上限 21000 个字符（按字符数计）
	base := "1 "
	if _, err := Parse(base + strings.Repeat(" ", MaxLength-len(base))); err != nil {
		t.Errorf("%d 个字符的表达式不该报错，得到 %v", MaxLength, err)
	}
	if e := evalErr(base+strings.Repeat(" ", MaxLength-len(base)+1), nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
		t.Errorf("超过 %d 个字符：期望语法错误，得到 %v", MaxLength, e)
	}
	if e := evalErr(strings.Repeat("界", MaxLength/2+1), nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
		t.Errorf("超过 %d 个字符（多字节字符）：期望语法错误，得到 %v", MaxLength, e)
	}
	// 嵌套深度上限 50 层：括号、函数参数、下标各算一层
	if _, err := Parse(strings.Repeat("(", MaxDepth) + "1" + strings.Repeat(")", MaxDepth)); err != nil {
		t.Errorf("%d 层括号不该报错，得到 %v", MaxDepth, err)
	}
	if e := evalErr(strings.Repeat("(", MaxDepth+1)+"1"+strings.Repeat(")", MaxDepth+1), nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
		t.Errorf("%d 层括号：期望语法错误，得到 %v", MaxDepth+1, e)
	}
	// 函数参数、下标也各算一层
	nestedCall := func(depth int) string {
		src := "1"
		for range depth {
			src = "format('{0}', " + src + ")"
		}
		return src
	}
	if _, err := Parse(nestedCall(MaxDepth)); err != nil {
		t.Errorf("%d 层函数参数不该报错，得到 %v", MaxDepth, err)
	}
	if e := evalErr(nestedCall(MaxDepth+1), nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
		t.Errorf("%d 层函数参数：期望语法错误，得到 %v", MaxDepth+1, e)
	}
	ctx := map[string]any{"a": []any{1.0}}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	// 每写一层 a[a[…]] 是两层下标（外面的 a[…] 和里面的 a[…]）
	nestedIndex := func(levels int) string { return strings.Repeat("a[a[", levels) + "0" + strings.Repeat("]]", levels) }
	if v, err := evaluateSource(nestedIndex(MaxDepth/2), ctx, opt); err != nil || v != nil {
		t.Errorf("%d 层下标不该报错（里面的 a[0] 是数字，再取成员得 null），得到 %#v（%v）", MaxDepth, v, err)
	}
	if e := evalErr(nestedIndex(MaxDepth/2+1), ctx, opt); e == nil || e.Code != CodeSyntax {
		t.Errorf("%d 层下标：期望语法错误，得到 %v", MaxDepth+2, e)
	}
}

func TestUnitValidateWholeExpressionFirst(t *testing.T) {
	// 整棵表达式先校验再求值：写错的上下文名、函数名即使位于求值时走不到的分支，也在校验时报出来
	ctx := map[string]any{"a": "x"}
	allowed := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	cases := map[string]Code{
		"false && nope.x":                     CodeRoot,
		"true || nope.x":                      CodeRoot,
		"a == 'x' && bogus()":                 CodeFunction,
		"case(false, 1, true, nope.x, 2)":     CodeRoot,
		"case(true, 1, false, bogus(), 2)":    CodeFunction,
		"fromJSON('bad') && nope.x":           CodeRoot, // 校验先于求值：解析失败的 fromJSON 还没轮到
		"format('{1}', fromJSON('bad'), 'x')": "",       // 用不到的参数不求值
		"format('{1}', nope.x, 'x')":          CodeRoot, // 但用不到的参数里写错了也要报
		"Contains('abc', 'B')":                "",       // 函数名不分大小写
		"BOGUS()":                             CodeFunction,
	}
	for src, code := range cases {
		e := evalErr(src, ctx, allowed)
		if code == "" {
			if e != nil {
				t.Errorf("%s：不该报错，得到 %v", src, e)
			}
			continue
		}
		if e == nil || e.Code != code {
			t.Errorf("%s：期望错误类别 %s，得到 %v", src, code, e)
		}
	}
	// 校验时报的上下文名照写法按码点排序
	e := evalErr("Zeta.x || alpha.y", ctx, allowed)
	if e == nil || e.Code != CodeRoot || e.Msg != "此处不可用的上下文：Zeta, alpha" {
		t.Errorf("未知上下文的报错：得到 %v", e)
	}
	// 求值时才发现的上下文不存在（不经 Validate 的路径）也是 root 错误
	if e := evalErr("a && nope", ctx, EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}); e == nil || e.Code != CodeRoot {
		t.Errorf("短路之后才取到的未知上下文：期望 root 错误，得到 %v", e)
	}
}

func TestUnitHashFiles(t *testing.T) {
	// 没有宿主能力：hashFiles(...) 的结果是空串（引擎自己不读文件）
	none := EvalOptions{Status: okStatus}
	for src, want := range map[string]any{
		"hashFiles('**/*.go')":                       "",
		"hashFiles('--follow-symbolic-links', '**')": "",
		"true && hashFiles('x')":                     "",
		"false && hashFiles('x')":                    false,
		"hashFiles('a', 'b') == ''":                  true,
	} {
		if got := mustEval(t, src, nil, none); !same(got, want) {
			t.Errorf("%s：期望 %#v，得到 %#v", src, want, got)
		}
	}
	// 选项写错了、参数个数不对，有没有宿主能力都是 argument 错误
	for _, src := range []string{"hashFiles('--nope')", "hashFiles('--follow-symlink', 'a')", "hashFiles('--')"} {
		if e := evalErr(src, nil, none); e == nil || e.Code != CodeArgument {
			t.Errorf("%s：期望 argument 错误，得到 %v", src, e)
		}
	}
	// 只有一个 - 的不是选项，是普通的模式
	if got := mustEval(t, "hashFiles('-', '--follow-symbolic-links')", nil, none); got != "" {
		t.Errorf("hashFiles('-')：期望空串，得到 %#v", got)
	}

	// 有宿主能力：每个参数按 ToText 转成文本作为匹配模式；选项不分大小写
	type callRecord struct {
		patterns []string
		follow   bool
	}
	var records []callRecord
	host := HashFilesFunc(func(patterns []string, follow bool) (string, error) {
		records = append(records, callRecord{patterns, follow})
		return "deadbeef", nil
	})
	opt := EvalOptions{Status: okStatus, HashFiles: host}
	ctx := map[string]any{"a": []any{1.0, 2.0}}
	allowed := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}, HashFiles: host}
	if got := mustEval(t, "hashFiles(1, true, null, '-Infinity', a)", ctx, allowed); got != "deadbeef" {
		t.Errorf("有宿主能力时的结果：得到 %#v", got)
	}
	want := []callRecord{
		{[]string{"1", "true", "", "-Infinity", "Array"}, false},
	}
	if len(records) != 1 || strings.Join(records[0].patterns, "|") != strings.Join(want[0].patterns, "|") || records[0].follow {
		t.Errorf("交给宿主能力的参数：得到 %#v", records)
	}
	records = nil
	mustEval(t, "hashFiles('--FOLLOW-SYMBOLIC-LINKS', 'a', '--b')", ctx, opt)
	if len(records) != 1 || !records[0].follow || strings.Join(records[0].patterns, ",") != "a,--b" {
		t.Errorf("带 --follow-symbolic-links 的调用：得到 %#v", records)
	}
	// 只有第一个参数以 -- 开头才算选项
	records = nil
	mustEval(t, "hashFiles('a', '--follow-symbolic-links')", ctx, opt)
	if len(records) != 1 || records[0].follow || strings.Join(records[0].patterns, ",") != "a,--follow-symbolic-links" {
		t.Errorf("选项不在第一位时按模式处理：得到 %#v", records)
	}
	// 宿主能力出错（超时、读不了文件）原样返回，这一步失败
	failed := errors.New("hashFiles 超时（上限 120 秒）")
	opt.HashFiles = func([]string, bool) (string, error) { return "", failed }
	if _, err := evaluateSource("hashFiles('**')", ctx, opt); !errors.Is(err, failed) {
		t.Errorf("宿主能力的错误应该原样返回，得到 %v", err)
	}
	// 参数本身求值出错时不再调用宿主能力
	opt.HashFiles = func([]string, bool) (string, error) {
		t.Errorf("参数求值出错时不该调用宿主能力")
		return "", nil
	}
	if e := evalErr("hashFiles(fromJSON('bad'))", ctx, opt); e == nil || e.Code != CodeArgument {
		t.Errorf("hashFiles(fromJSON('bad'))：期望 argument 错误，得到 %v", e)
	}

	// 静态判断：表达式里有没有调用 hashFiles（预检用它拦住不允许的位置）
	for src, want := range map[string]bool{
		"hashFiles('**')":               true,
		"a && HASHFILES('x')":           true,
		"case(true, hashFiles('x'), 1)": true,
		"a || Hash_Files('x')":          false,
		"a":                             false,
		"contains('hashFiles(', 'a')":   false,
		"format('{0}', hashFiles('x'))": true,
	} {
		n, err := Parse(src)
		if err != nil {
			t.Fatalf("%s：%v", src, err)
		}
		if got := Calls(n, "hashFiles"); got != want {
			t.Errorf("Calls(%s, hashFiles)：期望 %v，得到 %v", src, want, got)
		}
	}
	// Runner 实现了 hashFiles：它是认识的函数；别的没听过的函数照旧报 function
	if e := evalErr("hashFiles('x')", nil, none); e != nil {
		t.Errorf("Runner 的引擎应该认识 hashFiles，得到 %v", e)
	}
	if e := evalErr("bogus('x')", nil, none); e == nil || e.Code != CodeFunction {
		t.Errorf("bogus()：期望 function 错误，得到 %v", e)
	}
}

func TestUnitNamesAreCaseInsensitive(t *testing.T) {
	obj := NewObject()
	obj.Set("Event_Name", "push")
	ctx := map[string]any{"github": obj}
	allowed := EvalOptions{Status: okStatus, AllowedRoots: []string{"github"}}
	for src, want := range map[string]any{
		"GITHUB.EVENT_NAME":                      "push",
		"github.event_name":                      "push",
		"GitHub['EVENT_NAME']":                   "push",
		"CONTAINS('abc', 'B')":                   true,
		"TOJSON(1)":                              "1",
		"STARTSWITH('abc', 'AB')":                true,
		"ALWAYS()":                               true,
		"github.event_name == 'PUSH'":            true,
		"github.EVENT_NAME == github.event_NAME": true,
	} {
		if got := mustEval(t, src, ctx, allowed); !same(got, want) {
			t.Errorf("%s：期望 %#v，得到 %#v", src, want, got)
		}
	}
	// 关键字精确匹配：True / nan / inf 不是字面量，是上下文名（这里没有这个上下文 → root 错误）
	for _, src := range []string{"True", "nan", "inf", "NULL", "NAN", "INFINITY"} {
		if e := evalErr(src, ctx, allowed); e == nil || e.Code != CodeRoot {
			t.Errorf("%s：期望 root 错误，得到 %v", src, e)
		}
	}
	// true 是字面量：true() 是字面量后面多了一个括号（语法错误），不是函数调用
	if e := evalErr("true()", ctx, allowed); e == nil || e.Code != CodeSyntax {
		t.Errorf("true()：期望语法错误，得到 %v", e)
	}
	// . 之后的关键字是属性名
	obj.Set("true", "yes")
	if got := mustEval(t, "github.true", ctx, allowed); got != "yes" {
		t.Errorf("github.true：期望 yes，得到 %#v", got)
	}
}

func TestUnitNumbersAndStrings(t *testing.T) {
	cases := map[string]any{
		".5": .5, "0x1a": 26.0, "0xFFFFFFFF": -1.0, "0x80000000": -2147483648.0, "0o17": 15.0,
		"0o77777777777": -1.0, "1e3": 1000.0, "25E-1": 2.5, "1.": 1.0, "-.5": -.5, "+5": 5.0,
		"1e400": math.Inf(1), "0x7FFFFFFF": 2147483647.0, "0o37777777777": -1.0,
	}
	for src, want := range cases {
		got, ok := mustEval(t, src, nil, noRoots(okStatus)).(float64)
		if !ok || got != want {
			t.Errorf("%s：期望 %v，得到 %v", src, want, got)
		}
	}
	for _, src := range []string{"0X1a", "0O17", "0o8", "0x1FFFFFFFF", "0b101", "1_000", "1..5", "1.x", "+Infinity", "-NaN", "1e", "--1"} {
		if e := evalErr(src, nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
			t.Errorf("%s：期望语法错误，得到 %v", src, e)
		}
	}
	// 字符串字面量：反斜杠是普通字符，连续两个相同引号表示一个引号
	for src, want := range map[string]string{
		`'it''s'`:         "it's",
		`"say ""hi"""`:    `say "hi"`,
		`'a\nb'`:          `a\nb`,
		`"a\\b"`:          `a\\b`,
		`'单引号'`:           "单引号",
		`'a$b'`:           "a$b",
		`''`:              "",
		`'它''''们'`:        `它''们`,
		`'${{'`:           "${{",
		`format('{{0}}')`: "{0}",
		`format('}}')`:    "}",
		`format('{{ }}')`: "{ }",
	} {
		if got := text(t, src); got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
	for _, src := range []string{`'unclosed`, `"a'`, `'a"`, `'it's'`} {
		if e := evalErr(src, nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
			t.Errorf("%s：期望语法错误，得到 %v", src, e)
		}
	}
}

func TestUnitFormatNumber(t *testing.T) {
	// 数字转文本：15 位有效数字，-5 ≤ 指数 ≤ 14 用定点写法，其余用科学计数法（指数至少两位）
	cases := []struct {
		number float64
		want   string
	}{
		{0, "0"}, {math.Copysign(0, -1), "0"}, {1, "1"}, {1e14, "100000000000000"}, {1e15, "1E+15"},
		{1e20, "1E+20"}, {1e-5, "0.00001"}, {1e-6, "1E-06"}, {123456789012345678, "1.23456789012346E+17"},
		{0.1 + 0.2, "0.3"}, {2.5, "2.5"}, {0.125, "0.125"}, {-1234.5, "-1234.5"}, {123456.789, "123456.789"},
		{1e21, "1E+21"}, {9007199254740992, "9.00719925474099E+15"}, {1e100, "1E+100"}, {math.Inf(1), "Infinity"},
		{math.Inf(-1), "-Infinity"}, {math.NaN(), "NaN"}, {-1e-7, "-1E-07"}, {100.5, "100.5"},
		{0.0001234567890123456789, "0.000123456789012346"},
	}
	for _, c := range cases {
		if got := formatNumber(c.number); got != c.want {
			t.Errorf("formatNumber(%v)：期望 %s，得到 %s", c.number, c.want, got)
		}
	}
	// 上下文里的整数、json.Number 也按同样的写法转文本
	ctx := map[string]any{"a": map[string]any{"i": 7, "n": json.Number("2.50"), "big": int64(1) << 60}}
	got := ToText(mustEval(t, "format('{0}/{1}/{2}', a.i, a.n, a.big)", ctx, EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}))
	if got != "7/2.5/1.15292150460685E+18" {
		t.Errorf("整数与 json.Number 的文本：得到 %q", got)
	}
}

func TestUnitEqualityAndOrdering(t *testing.T) {
	// 先做类型转换再比较；NaN 不等于任何值；字符串不分大小写；数组、对象只在是同一个对象时相等
	for src, want := range map[string]bool{
		"null == ''":                             true,
		"null == 0":                              true,
		"null == false":                          true,
		"'' == 0":                                true,
		"true == '1'":                            true,
		"true == 'true'":                         false,
		"NaN == NaN":                             false,
		"NaN != NaN":                             true,
		"'A' == 'a'":                             true,
		"'10' < '9'":                             true,
		"fromJSON('[1]') == fromJSON('[1]')":     false,
		"fromJSON('{}') != fromJSON('{}')":       true,
		"false < true":                           true,
		"true > false":                           true,
		"1 < '2'":                                true,
		"'a' < 1":                                false,
		"1 <= NaN":                               false,
		"NaN >= NaN":                             false,
		"null < 1":                               true,
		"null == null":                           true,
		"null != 0":                              false,
		"false != ''":                            false,
		"'1' == '01'":                            false,
		"true == 2":                              false,
		"true == ' 1 '":                          true,
		"' 1 ' == 1":                             true,
		"'0x10' == 16":                           true,
		"'abc' == NaN":                           false,
		"fromJSON('[1,2]') == fromJSON('[1,2]')": false,
	} {
		if got := mustEval(t, src, nil, noRoots(okStatus)); got != want {
			t.Errorf("%s：期望 %v，得到 %#v", src, want, got)
		}
	}
	obj := NewObject()
	obj.Set("items", []any{1.0})
	ctx := map[string]any{"github": obj}
	allowed := EvalOptions{Status: okStatus, AllowedRoots: []string{"github"}}
	for src, want := range map[string]bool{
		"github == github":                 true,
		"github.items == github['ITEMS']":  true,
		"github.items == github.items":     true,
		"github.items.* == github.items.*": false, // a.* 每次都产生新数组
		"github.* == github.*":             false,
		"github.items != github.items":     false,
	} {
		if got := mustEval(t, src, ctx, allowed); got != want {
			t.Errorf("%s：期望 %v，得到 %#v", src, want, got)
		}
	}
}

func TestUnitMemberAccess(t *testing.T) {
	obj := NewObject()
	obj.Set("x", 1.0)
	obj.Set("X", 2.0) // 与 x 只差大小写：不分大小写的根里取后写入的那个
	obj.Set("n", nil)
	obj.Set("s", "str")
	obj.Set("arr", []any{10.0, 20.0})
	obj.Set("star", "*")
	list := []any{
		map[string]any{"a": []any{1.0, 2.0}}, map[string]any{"a": []any{3.0}}, 5.0, nil,
	}
	obj.Set("list", list)
	env := NewObject()
	env.Set("FOO", "x")
	env.Set("foo", "y")
	ctx := map[string]any{"a": obj, "env": env}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a", "env"}, CaseSensitiveRoots: []string{"env"}}
	for src, want := range map[string]string{
		"a.x":                    "2",
		"a.X":                    "2",
		"a['x']":                 "2",
		"a[a.star]":              "", // 通配符只认写出来的 *：下标的值是 "*" 也按普通的键处理
		"a.n":                    "",
		"a.MISSING":              "",
		"a.s.x":                  "",
		"a.s[0]":                 "",
		"a.n.x":                  "",
		"a.n.* == a.n.*":         "false",
		"toJSON(a.n.*)":          "[]",
		"toJSON(a.s.*)":          "[]",
		"toJSON(a.arr.*)":        "[\n  10,\n  20\n]",
		"toJSON(a.arr[*])":       "[\n  10,\n  20\n]",
		"toJSON(a.arr.*.*)":      "[]", // 筛选结果上再筛选：标量元素跳过
		"a.arr['1']":             "20",
		"a.arr[1.9]":             "20",
		"a.arr[true]":            "20",
		"a.arr[null]":            "10",
		"a.arr[-1]":              "",
		"a.arr['a']":             "",
		"a.arr[2147483647]":      "",
		"a.arr[2147483648]":      "",
		"a.arr[a.arr]":           "",
		"('a').b":                "",
		"(1)[0]":                 "",
		"toJSON(a.list.a)":       "null",
		"toJSON(a.list.*.a)":     "[\n  [\n    1,\n    2\n  ],\n  [\n    3\n  ]\n]",
		"toJSON(a.list.a[1])":    "null",
		"toJSON(a.list[*].a[1])": "[\n  2\n]",
		"toJSON(a.*.x)":          "[]", // a.* 取的是值，值里没有对象
		"toJSON(a.list.*)":       "[\n  {\n    \"a\": [\n      1,\n      2\n    ]\n  },\n  {\n    \"a\": [\n      3\n    ]\n  },\n  5,\n  null\n]",
	} {
		got := ToText(mustEval(t, src, ctx, opt))
		if got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
	// env 这个根按「第一层的键区分大小写」传给引擎
	for src, want := range map[string]string{"env.FOO": "x", "env.foo": "y", "env.Foo": "", "env['FOO']": "x"} {
		if got := ToText(mustEval(t, src, ctx, opt)); got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
	// 第二层起照旧不分大小写；第一层只认一样的键
	deep := NewObject()
	inner := NewObject()
	inner.Set("Key", "v")
	deep.Set("Env", inner)
	ctx2 := map[string]any{"env": deep}
	for src, want := range map[string]string{"env.Env.KEY": "v", "env.env.KEY": ""} {
		if got := ToText(mustEval(t, src, ctx2, opt)); got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
}

func TestUnitExecutorStyleContext(t *testing.T) {
	// 执行器的上下文是 map[string]any（没有顺序）与 json.Number：引擎也要认
	ctx := map[string]any{
		"github": map[string]any{"event_name": "push", "run_number": json.Number("7")},
		"matrix": map[string]any{"node": []any{json.Number("18"), json.Number("20")}},
		"env":    map[string]any{"A": "1", "a": "2", "B": "3"},
	}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"github", "matrix", "env"}, CaseSensitiveRoots: []string{"env"}}
	for src, want := range map[string]string{
		"github.EVENT_NAME":        "push",
		"github.RUN_NUMBER":        "7",
		"github.run_number == '7'": "true",
		"toJSON(matrix.node)":      "[\n  18,\n  20\n]",
		"join(matrix.node, '.')":   "18.20",
		"join(matrix.node.*)":      "18,20",
		"join(matrix.*)":           "Array", // matrix.* 取的是值，只有一个值：数组 [18, 20]
		"env.A":                    "1",
		"env.a":                    "2",
		"env.B":                    "3",
		"env.b":                    "",
		// map 没有写入顺序：输出按键的字节序排（控制面的上下文有顺序，照写入顺序输出）
		"toJSON(env)": "{\n  \"A\": \"1\",\n  \"B\": \"3\",\n  \"a\": \"2\"\n}",
	} {
		got := ToText(mustEval(t, src, ctx, opt))
		if got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
	// 不区分大小写的 map 里只差大小写的两个键没有「后写入的」可查：取字节序最大的那个键，结果才是确定的
	// （小写字母的字节排在大写之后，所以是 k 的值）。
	flat := map[string]any{"k": "lower", "K": "upper"}
	ctx2 := map[string]any{"a": flat}
	opt2 := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	for _, src := range []string{"a.k", "a.K"} {
		if got := ToText(mustEval(t, src, ctx2, opt2)); got != "lower" {
			t.Errorf("%s：期望 lower，得到 %q", src, got)
		}
	}
	// 有顺序的对象按控制面的规则：后写入的那个为准
	ordered := NewObject()
	ordered.Set("K", "upper")
	ordered.Set("k", "lower")
	ctx3 := map[string]any{"a": ordered}
	for _, src := range []string{"a.k", "a.K"} {
		if got := ToText(mustEval(t, src, ctx3, opt2)); got != "lower" {
			t.Errorf("%s：期望 lower，得到 %q", src, got)
		}
	}
	ordered = NewObject()
	ordered.Set("k", "lower")
	ordered.Set("K", "upper")
	ctx3["a"] = ordered
	for _, src := range []string{"a.k", "a.K"} {
		if got := ToText(mustEval(t, src, ctx3, opt2)); got != "upper" {
			t.Errorf("%s：期望 upper，得到 %q", src, got)
		}
	}
}

func TestUnitFunctions(t *testing.T) {
	cases := map[string]string{
		"contains('abc', 'B')":                               "true",
		"contains(1, 'B')":                                   "false",
		"contains('', '')":                                   "true",
		"contains(fromJSON('[1, \"a\"]'), 'A')":              "true",
		"contains(fromJSON('{}'), 'a')":                      "false",
		"contains(fromJSON('[]'), 'a')":                      "false",
		"contains(fromJSON('[1]'), fromJSON('[1]'))":         "false",
		"join(fromJSON('[1,true,null,{\"a\":1}]'), '-')":     "1-true--Object",
		"join(fromJSON('[]'))":                               "",
		"join(fromJSON('{}'))":                               "",
		"join(fromJSON('{\"a\":1}'))":                        "",
		"join(5)":                                            "5",
		"join(fromJSON('[1]'), fromJSON('[]'))":              "1",
		"join(null)":                                         "",
		"case(false, 1, 2)":                                  "2",
		"toJSON(1.0)":                                        "1",
		"toJSON(-0)":                                         "0",
		"toJSON(NaN)":                                        "NaN",
		"toJSON(Infinity)":                                   "Infinity",
		"toJSON(fromJSON('[-0]'))":                           "[\n  0\n]",
		"toJSON(fromJSON('1e400'))":                          "Infinity",
		"toJSON(fromJSON('123456789012345678901234567890'))": "1.23456789012346E+29",
		"toJSON(null)":                                       "null",
		"toJSON('<&>')":                                      "\"<&>\"",
		`toJSON('a"b\c\nd')`:                                 "\"a\\\"b\\\\c\\\\nd\"",
		"toJSON('x\ty')":                                     "\"x\\ty\"",
		"format('{1}', fromJSON('bad'), 'x')":                "x", // 用不到的参数不求值
		"format('{{{0}}}', 5)":                               "{5}",
		"format('{{}}')":                                     "{}",
		"format('}}')":                                       "}",
		"format('{00}', 'a', 'b')":                           "a",
		"format('{0}', null)":                                "",
		"format('{0}', true)":                                "true",
		"format('{0}', fromJSON('[]'))":                      "Array",
		"case(true, 1, fromJSON('bad'), 2, 3)":               "1",
		"case(fromJSON('[]') == fromJSON('[]'), 1, fromJSON('bad'))": "argument",
	}
	for src, want := range cases {
		e := evalErr(src, nil, noRoots(okStatus))
		if want == "argument" {
			if e == nil || e.Code != CodeArgument {
				t.Errorf("%s：期望 argument 错误，得到 %v", src, e)
			}
			continue
		}
		if got := text(t, src); got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
	for _, src := range []string{
		"format('{')", "format('}')", "format('{0:x}', 5)", "format('{-1}', 5)", "format('{ {0} }', 5)",
		"format('{5}', 5)", "format('{007}', 'a', 'b')", "format('{99999999999999999999}', 5)",
		"format('{{{}}}')", "format('a}b')", "format('{ }', 5)", "format('{0', 5)",
		"case(fromJSON('[]'), 1, 2)", "case(1, 2, 3)",
	} {
		if e := evalErr(src, nil, noRoots(okStatus)); e == nil || e.Code != CodeArgument {
			t.Errorf("%s：期望 argument 错误，得到 %v", src, e)
		}
	}
	// fromJSON：参数先转成文本再解析；只差大小写的键算同一个（后写入的生效，保留先写入的写法）；
	// NaN / Infinity 这类非标准写法不算合法 JSON
	for src, want := range map[string]string{
		"fromJSON(5)":                                   "5",
		"fromJSON(' null ')":                            "",
		"toJSON(fromJSON('{\"a\":1,\"A\":2}'))":         "{\n  \"a\": 2\n}",
		"fromJSON('{\"x\":{\"a\":1,\"A\":2}}').x.a":     "2",
		"toJSON(fromJSON('{\"a\":1,\"A\":2,\"b\":3}'))": "{\n  \"a\": 2,\n  \"b\": 3\n}",
		"toJSON(fromJSON('{\"a\":1,\"a\":2}'))":         "{\n  \"a\": 2\n}",
		"toJSON(fromJSON('[{\"B\":1,\"b\":2}]'))":       "[\n  {\n    \"B\": 2\n  }\n]",
		"toJSON(fromJSON('\"\\u0041\"'))":               "\"A\"",
	} {
		if got := text(t, src); got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
	for _, src := range []string{
		"fromJSON('NaN')", "fromJSON('{\"a\": Infinity}')", "fromJSON('')", "fromJSON('[1,]')",
		"fromJSON(' 1 x')", "fromJSON('{\"a\":1')", "fromJSON(\"'a'\")", "fromJSON('01')", "fromJSON('\ufeff1')",
	} {
		if e := evalErr(src, nil, noRoots(okStatus)); e == nil || e.Code != CodeArgument {
			t.Errorf("%s：期望 argument 错误，得到 %v", src, e)
		}
	}
	// toJSON 不认识的值 → argument 错误
	if _, err := toJSON(struct{ A int }{1}, 0); err == nil {
		t.Errorf("toJSON 不支持的值应该报错")
	}
}

func TestUnitLogicReturnsOperands(t *testing.T) {
	// && / || 返回操作数的值并短路；真值表里只有 null、false、等于 0 的数字、空串为假
	for src, want := range map[string]any{
		"true && NaN":           math.NaN(),
		"NaN || 'x'":            "x",
		"'' || 0":               0.0,
		"0 && 'a'":              0.0,
		"fromJSON('[]') && 'a'": "a",
		"fromJSON('{}') || 'a'": map[string]any{},
		"null || null":          nil,
		"'a' && 'b'":            "b",
		"1 < 2 == true":         true,
		"1 < 2 < 3":             true,
		"true == 1 < 2":         true,
		"!0":                    true,
		"!''":                   true,
		"!fromJSON('[]')":       false,
		"!!'a'":                 true,
		"!true == false":        true,
		"!(1 == 1) == false":    true,
	} {
		got := mustEval(t, src, nil, noRoots(okStatus))
		if f, ok := want.(float64); ok && math.IsNaN(f) {
			if g, ok := got.(float64); !ok || !math.IsNaN(g) {
				t.Errorf("%s：期望 NaN，得到 %#v", src, got)
			}
			continue
		}
		if _, ok := want.(map[string]any); ok {
			if !isList(got) && !isObject(got) {
				t.Errorf("%s：期望一个对象，得到 %#v", src, got)
			}
			continue
		}
		if !same(got, want) {
			t.Errorf("%s：期望 %#v，得到 %#v", src, want, got)
		}
	}
}

func TestUnitConditionAndTemplates(t *testing.T) {
	// if 的写法：布尔、整段 ${{ }}、裸表达式；混排 → mixed；空的 → 语法错误；非字符串非布尔 → 语法错误
	run, err := EvaluateCondition(true, nil, noRoots(okStatus))
	if err != nil || !run {
		t.Errorf("if: true：期望 true，得到 %v %v", run, err)
	}
	if run, err := EvaluateCondition(false, nil, noRoots(okStatus)); err != nil || run {
		t.Errorf("if: false：期望 false，得到 %v %v", run, err)
	}
	for raw, code := range map[any]Code{
		"":                  CodeSyntax,
		"   ":               CodeSyntax,
		"${{ }}":            CodeSyntax,
		nil:                 CodeSyntax,
		3:                   CodeSyntax,
		"x }} y":            CodeMixed,
		"${{ x }} y":        CodeMixed,
		"y ${{ x }}":        CodeMixed,
		"${{ 1 }} ${{ 2 }}": CodeSyntax, // 两头都是 ${{ }}，中间那段不是表达式
		"1 +":               CodeSyntax,
	} {
		_, err := EvaluateCondition(raw, nil, noRoots(okStatus))
		var e *Error
		if !errors.As(err, &e) || e.Code != code {
			t.Errorf("if %#v：期望错误类别 %s，得到 %v", raw, code, err)
		}
	}
	for raw, want := range map[any]bool{"${{ 1 == 1 }}": true, "1 == 1": true, "${{ 0 }}": false, " ${{ 1 }} ": true} {
		if got, err := EvaluateCondition(raw, nil, noRoots(okStatus)); err != nil || got != want {
			t.Errorf("if %#v：期望 %v，得到 %v %v", raw, want, got, err)
		}
	}
	// 没写状态函数的 if 等价于 success() && (条件)：作业已经失败时不再成立；写了状态函数的照常求值
	failed := Status{}
	if got, _ := EvaluateCondition("1 == 1", nil, noRoots(failed)); got {
		t.Errorf("作业失败后 if: 1 == 1 应该不成立")
	}
	if got, _ := EvaluateCondition("true", nil, noRoots(failed)); got {
		t.Errorf("作业失败后 if: true 应该不成立")
	}
	if got, _ := EvaluateCondition("always() && 1 == 1", nil, noRoots(failed)); !got {
		t.Errorf("作业失败后 if: always() && 1 == 1 应该成立")
	}
	if got, _ := EvaluateCondition("failure() || 1 == 1", nil, noRoots(failed)); !got {
		t.Errorf("作业失败后 if: failure() || 1 == 1 应该成立（短路掉的状态函数也算写了）")
	}
	if got, _ := EvaluateCondition("false && failure()", nil, noRoots(failed)); got {
		t.Errorf("if: false && failure() 应该不成立")
	}

	// 模板：字符串字面量里的 }} 不结束表达式；结尾的空字面量不占片段；$ {{ }} 不是表达式
	for text, want := range map[string]int{
		"${{ 'a}}b' }}":      1,
		"${{ 1 }}":           1,
		"${{ 1 }} ":          2,
		"a${{ 1 }}b${{ 2 }}": 4,
		"${{ 'a''b' }}x":     2,
		"$ {{ 1 }}":          1,
		"}}":                 1,
		"":                   1,
		"${{ 1 }}${{ 2 }}":   2,
	} {
		parts, err := ParseTemplate(text)
		if err != nil || len(parts) != want {
			t.Errorf("ParseTemplate(%q)：期望 %d 段，得到 %d（%v）", text, want, len(parts), err)
			continue
		}
		if text == "" || text == "$ {{ 1 }}" || text == "}}" {
			if parts[0].Node != nil || parts[0].Literal != text {
				t.Errorf("ParseTemplate(%q)：应该是它自己这一段字面量，得到 %#v", text, parts[0])
			}
		}
	}
	for _, text := range []string{"${{ }}", "${{", "${{ 1 }", "${{ 'a' }} ${{"} {
		if _, err := ParseTemplate(text); err == nil {
			t.Errorf("ParseTemplate(%q)：应该报错", text)
		}
	}
	// EvaluateTemplate：整段恰好是一个表达式时保留原来的类型；与文字混排时是字符串
	ctx := map[string]any{"a": map[string]any{"b": 1.0}}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	for text, want := range map[string]string{
		"${{ 'a}}b' }}":           "a}}b",
		"${{ 'it''s' }}":          "it's",
		`${{ 'a\nb' }}`:           `a\nb`,
		"${{ 1 }} ":               "1 ",
		"a${{ 1 }}b${{ 2 }}":      "a1b2",
		"${{ true }}${{ false }}": "truefalse",
		"$ {{ 1 }}":               "$ {{ 1 }}",
		"x${{ a }}y":              "xObjecty",
		"x${{ a.b }}y":            "x1y",
	} {
		if got, err := RenderTemplate(text, ctx, opt); err != nil || got != want {
			t.Errorf("RenderTemplate(%q)：期望 %q，得到 %q（%v）", text, want, got, err)
		}
	}
	if got, err := EvaluateTemplate("${{ 1 }}", nil, noRoots(okStatus)); err != nil || got != 1.0 {
		t.Errorf("EvaluateTemplate(${{ 1 }})：期望数字 1，得到 %#v（%v）", got, err)
	}
	if got, err := EvaluateTemplate("${{ a }}", ctx, opt); err != nil || memberCount(got) != 1 {
		t.Errorf("EvaluateTemplate(${{ a }})：期望原来的对象，得到 %#v（%v）", got, err)
	}
	if got, err := EvaluateTemplate("${{ fromJSON('[1]') }}", ctx, opt); err != nil || !isList(got) {
		t.Errorf("EvaluateTemplate(${{ fromJSON('[1]') }})：期望数组，得到 %#v（%v）", got, err)
	}
	if got, err := EvaluateTemplate("${{ true }}", nil, noRoots(okStatus)); err != nil || got != true {
		t.Errorf("EvaluateTemplate(${{ true }})：期望布尔 true，得到 %#v（%v）", got, err)
	}
	// 字符串位置上出现数组、对象 → argument 错误（null → 空串，数字、布尔 → 文本）
	for _, text := range []string{"${{ a }}", "${{ fromJSON('[]') }}"} {
		_, err := RenderTemplate(text, ctx, opt)
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeArgument {
			t.Errorf("RenderTemplate(%q)：期望 argument 错误，得到 %v", text, err)
		}
	}
	for text, want := range map[string]string{"${{ null }}": "", "${{ true }}": "true", "${{ 1.0 }}": "1", "${{ 1e15 }}": "1E+15"} {
		if got, err := RenderTemplate(text, nil, noRoots(okStatus)); err != nil || got != want {
			t.Errorf("RenderTemplate(%q)：期望 %q，得到 %q（%v）", text, want, got, err)
		}
	}
	// 模板的静态校验与求值一样先查整棵表达式
	for text, code := range map[string]Code{"v${{ nope.x }}": CodeRoot, "v${{ bogus() }}": CodeFunction, "v${{ contains(1) }}": CodeArgument} {
		err := ValidateTemplate(text, []string{"a"})
		var e *Error
		if !errors.As(err, &e) || e.Code != code {
			t.Errorf("ValidateTemplate(%q)：期望错误类别 %s，得到 %v", text, code, err)
		}
	}
	if err := ValidateTemplate("v${{ a.b }} v${{ hashFiles('x') }}", []string{"a"}); err != nil {
		t.Errorf("合法的模板不该报错，得到 %v", err)
	}
}

func TestUnitDecodeKeepsOrder(t *testing.T) {
	// Decode 保持键的写入顺序；同名的键后写入的生效、位置按先写入的算；数字一律是 float64
	v, err := Decode([]byte(`{"b": 1, "a": [true, null, "x"], "b": 2, "big": 12345678901234567890}`))
	if err != nil {
		t.Fatalf("Decode：%v", err)
	}
	obj := v.(*Object)
	if got := strings.Join(obj.Keys(), ","); got != "b,a,big" {
		t.Errorf("键的顺序：得到 %s", got)
	}
	if b, _ := obj.Get("b"); b != 2.0 {
		t.Errorf("同名的键：后写入的应该生效，得到 %#v", b)
	}
	if big, _ := obj.Get("big"); big != 1.2345678901234567e19 {
		t.Errorf("大整数按双精度解析，得到 %#v", big)
	}
	if _, err := Decode([]byte(`1 2`)); err == nil {
		t.Errorf("值之后还有内容应该报错")
	}
	if v, err := Decode([]byte(`[]`)); err != nil || len(v.([]any)) != 0 {
		t.Errorf("空数组：得到 %#v（%v）", v, err)
	}
}

func TestUnitLiteralNeedsParenthesesForMemberAccess(t *testing.T) {
	// 取属性、取下标只能接在上下文名、函数调用、括号、下标、*、属性名之后
	for _, src := range []string{"'a'.b", "1.x", "null.x", "true[0]", "NaN.x", "Infinity.x", "'a'['b']"} {
		if e := evalErr(src, nil, noRoots(okStatus)); e == nil || e.Code != CodeSyntax {
			t.Errorf("%s：期望语法错误，得到 %v", src, e)
		}
	}
	obj := NewObject()
	ctx := map[string]any{"a": obj, "b": NewObject()}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a", "b"}}
	// 括号里的字面量可以取成员（取不到是 null）；动态下标、对象筛选都支持
	for src, want := range map[string]string{
		"('a').b":              "",
		"(fromJSON('{}')).x":   "",
		"toJSON((1).x)":        "null",
		"a[b]":                 "",
		"a[0]":                 "",
		"toJSON(a.*.c)":        "[]",
		"toJSON(a[*].c)":       "[]",
		"fromJSON('{}').x.y.z": "",
		"toJSON(fromJSON('{\"a\":{\"b\":[1]}}').a['b'][0])": "1",
		"toJSON(fromJSON('[1,2]')[a])":                      "null", // 下标是对象 → NaN → 取不到
	} {
		e := evalErr(src, ctx, opt)
		if e != nil {
			t.Errorf("%s：不该报错，得到 %v", src, e)
			continue
		}
		if got := ToText(mustEval(t, src, ctx, opt)); got != want {
			t.Errorf("%s：期望 %q，得到 %q", src, want, got)
		}
	}
	for _, src := range []string{"a..b", "a.0", "a.'b'", "a[", "a[0", "a[]", "a.*.**", "(a", "a)", "a b", "a.", ".a", "a[0]b", "fromJSON('1').a()"} {
		if e := evalErr(src, ctx, opt); e == nil || e.Code != CodeSyntax {
			t.Errorf("%s：期望语法错误，得到 %v", src, e)
		}
	}
}

func TestUnitToTextAndTruthy(t *testing.T) {
	list := []any{}
	table := []struct {
		value any
		text  string
		truth bool
	}{
		{nil, "", false}, {true, "true", true}, {false, "false", false}, {1.5, "1.5", true},
		{math.NaN(), "NaN", false}, {"s", "s", true}, {"", "", false}, {" ", " ", true},
		{list, "Array", true}, {NewObject(), "Object", true}, {map[string]any{}, "Object", true},
		{json.Number("3"), "3", true}, {json.Number("0.0"), "0", false}, {7, "7", true}, {int64(8), "8", true},
		{0.0, "0", false}, {math.Copysign(0, -1), "0", false}, {-1.0, "-1", true}, {math.Inf(-1), "-Infinity", true},
	}
	for _, row := range table {
		if got := ToText(row.value); got != row.text {
			t.Errorf("ToText(%#v)：期望 %q，得到 %q", row.value, row.text, got)
		}
		if got := Truthy(row.value); got != row.truth {
			t.Errorf("Truthy(%#v)：期望 %v，得到 %v", row.value, row.truth, got)
		}
	}
}
