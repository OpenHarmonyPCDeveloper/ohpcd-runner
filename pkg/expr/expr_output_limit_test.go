// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

/* ───────── 结果长度的上限 ─────────
 *
 * 表达式产生的字符串至多 MaxOutput 字节。产生字符串的运算只有四处：format、join、toJSON、字符串模板，
 * 每一处都是拼之前或边拼边判断，不会先拼出超长的文本再量。审计复现用例是嵌套的 format('{0}{0}{0}{0}', …)：
 * 一层放大四倍，第 8 层 512 KiB，第 10 层 8 MiB（修复前 257 个字符的模板照样渲染得出 8 MiB）。
 */

// nestedFormat 是审计用例的写法：depth 层 format('{0}{0}{0}{0}', …)，最里面是 'abcdefgh'。
func nestedFormat(depth int) string {
	src := "'abcdefgh'"
	for range depth {
		src = "format('{0}{0}{0}{0}', " + src + ")"
	}
	return src
}

// nestedToJSON 是嵌套的 toJSON：depth 层，最里面是一个引号很多的字面量（quotes 个双引号）。
// 每一层把引号与反斜杠各转义成两个字符：第 n 层的长度是 (quotes + 2) * 2^n - 2。
func nestedToJSON(depth, quotes int) string {
	src := "'" + strings.Repeat(`"`, quotes) + "'"
	for range depth {
		src = "toJSON(" + src + ")"
	}
	return src
}

// manyZeros 是 2^doublings 个 0、用逗号隔开的文本（嵌套的 format 自己放大出来的，不靠上下文里的值）。
func manyZeros(doublings int) string {
	src := "0"
	for range doublings {
		src = "format('{0},{0}', " + src + ")"
	}
	return src
}

// nestedArrayText 是 depth 层数组套数组、最里面是 leaf 的 toJSON 结果（缩进随层数增加）。
func nestedArrayText(depth int, leaf string) string {
	var b strings.Builder
	for k := 0; k < depth; k++ {
		b.WriteString("[\n" + strings.Repeat("  ", k) + "  ")
	}
	b.WriteString(leaf)
	for k := depth - 1; k >= 0; k-- {
		b.WriteString("\n" + strings.Repeat("  ", k) + "]")
	}
	return b.String()
}

// allocatedWhile 返回 fn 执行期间一共分配了多少字节。
func allocatedWhile(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// wantTooLong 断言 e 是「结果太长」的 argument 错误。
func wantTooLong(t *testing.T, what string, e *Error) {
	t.Helper()
	if e == nil || e.Code != CodeArgument || e.Msg != what+"太长了（上限 1048576 字节）" {
		t.Errorf("%s：期望「%s太长了」的 argument 错误，得到 %v", what, what, e)
	}
}

// 放大不到上限的表达式结果不变；到了上限是 argument 错误，并且是写着写着就停（不会先拼出整个结果）。
func TestUnitFormatOutputLimit(t *testing.T) {
	for _, depth := range []int{4, 8} {
		want := strings.Repeat("abcdefgh", 1<<uint(2*depth))
		if got := text(t, nestedFormat(depth)); got != want {
			t.Errorf("第 %d 层：期望 %d 字节，得到 %d 字节", depth, len(want), len(got))
		}
	}
	// 第 9 层是 2 MiB：超过上限
	e := evalErr(nestedFormat(9), nil, noRoots(okStatus))
	if e == nil || e.Code != CodeArgument {
		t.Errorf("第 9 层：期望 argument 错误，得到 %v", e)
	}
	if want := "format 的结果太长了（上限 1048576 字节）"; e == nil || e.Msg != want {
		t.Errorf("说明里写明是哪个结果、上限多少：得到 %v", e)
	}
	// 第 10 层（审计用例的规模）：修复前拼出 8 MiB；现在到了上限就停。只给宽松的时间上限，慢机器上也不该误报
	start := time.Now()
	if e := evalErr(nestedFormat(10), nil, noRoots(okStatus)); e == nil || e.Code != CodeArgument {
		t.Errorf("第 10 层：期望 argument 错误，得到 %v", e)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("第 10 层应该一到上限就停，用了 %s", d)
	}

	// 上限是「至多 MaxOutput 字节」：正好这么长放得下，多一个字节就不行
	ctx := map[string]any{"a": map[string]any{"s": strings.Repeat("v", MaxOutput)}}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	for src, want := range map[string]int{
		"format('{0}', a.s)":    MaxOutput,
		"format('{0}}', a.s)":   MaxOutput + 1, // }} 是转义：多写出一个 }
		"format('{0}{0}', a.s)": 2 * MaxOutput,
	} {
		v, err := evaluateSource(src, ctx, opt)
		if want <= MaxOutput {
			if err != nil || v != strings.Repeat("v", want) {
				t.Errorf("%s：正好是上限的结果应该放得下，得到 %d 字节（%v）", src, len(ToText(v)), err)
			}
		} else if e := evalErr(src, ctx, opt); e == nil || e.Code != CodeArgument {
			t.Errorf("%s：超过上限应该是 argument 错误，得到 %v", src, e)
		}
	}
	// 格式串自己是字面量、不放大的写法不受影响
	if got := text(t, "format('{{{0}}}', 5)"); got != "{5}" {
		t.Errorf("format('{{{0}}}', 5)：期望 {5}，得到 %s", got)
	}
}

// 格式串里反复引用同一个参数时只求值一次：参数里的 hashFiles（宿主能力）被调用的次数不跟着放大；
// 用不到的参数照样不求值。
func TestUnitFormatArgumentEvaluatedOnce(t *testing.T) {
	calls := 0
	host := HashFilesFunc(func(patterns []string, follow bool) (string, error) {
		calls++
		return "deadbeef", nil
	})
	opt := EvalOptions{Status: okStatus, HashFiles: host}
	// 最里面是 hashFiles 的 8 层嵌套（结果 512 KiB，在上限之内）：修复前它被重新求值 4 的 8 次方（65536）次
	nested := "hashFiles('x')"
	for range 8 {
		nested = "format('{0}{0}{0}{0}', " + nested + ")"
	}
	for src, want := range map[string]int{
		"format('{0} {0} {0}', hashFiles('x'))":         1,
		"format('{0}{0}{0}{0}', hashFiles('x'))":        1,
		nested:                                          1,
		"format('x', hashFiles('x'))":                   0, // 用不到的参数不求值
		"format('{0}', hashFiles('x'), hashFiles('y'))": 1,
	} {
		calls = 0
		mustEval(t, src, nil, opt)
		if calls != want {
			t.Errorf("%s：hashFiles 被调用 %d 次，应该是 %d 次", src, calls, want)
		}
	}
}

// 字符串模板的结果同样至多 MaxOutput 字节：与文字混排时边拼边判断（outputBuilder），写满就停——后面的片段不再求值；
// 整段是一个表达式而结果是字符串时，字符串本身不能超过上限；数组、对象原样返回，不受这个限制。
func TestUnitTemplateOutputLimit(t *testing.T) {
	full := strings.Repeat("v", MaxOutput)
	ctx := map[string]any{"a": map[string]any{"s": full}}
	big := ctx["a"].(map[string]any)
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	// 正好是上限的值原样放得下（一整个步骤输出放进模板）
	if v, err := EvaluateTemplate("${{ a.s }}", ctx, opt); err != nil || v != full {
		t.Errorf("正好是上限的结果：得到 %d 字节（%v）", len(ToText(v)), err)
	}
	if got, err := RenderTemplate("${{ a.s }}", ctx, opt); err != nil || got != full {
		t.Errorf("RenderTemplate：得到 %d 字节（%v）", len(got), err)
	}
	// 混排的模板算上文字一共正好是上限：放得下
	big["s"] = strings.Repeat("v", MaxOutput-1)
	if got, err := RenderTemplate("x${{ a.s }}", ctx, opt); err != nil || got != "x"+big["s"].(string) {
		t.Errorf("正好是上限的混排模板：得到 %d 字节（%v）", len(got), err)
	}
	// 同一个模板，表达式的结果多一个字节：多出来的那一个字节放不下
	big["s"] = full
	if e := evalTemplateErr("x${{ a.s }}", ctx, opt); e == nil || e.Code != CodeArgument || e.Msg != "字符串模板的结果太长了（上限 1048576 字节）" {
		t.Errorf("多一个字节的混排模板：期望 argument 错误，得到 %v", e)
	}
	// 超过上限：混排的模板与单个表达式都是 argument 错误
	big["s"] = strings.Repeat("v", MaxOutput+1)
	if e := evalTemplateErr("${{ a.s }}", ctx, opt); e == nil || e.Code != CodeArgument || e.Msg != "表达式的结果太长了（上限 1048576 字节）" {
		t.Errorf("单个表达式的结果超过上限：得到 %v", e)
	}
	if _, err := RenderTemplate("${{ a.s }}", ctx, opt); err == nil {
		t.Error("RenderTemplate：超过上限应该报错")
	}
	big["s"] = strings.Repeat("v", 600<<10)
	for _, tmpl := range []string{"${{ a.s }}${{ a.s }}", "${{ a.s }}${{ a.s }}x", "${{ a.s }} ${{ a.s }}"} {
		if e := evalTemplateErr(tmpl, ctx, opt); e == nil || e.Code != CodeArgument || e.Msg != "字符串模板的结果太长了（上限 1048576 字节）" {
			t.Errorf("%s：期望 argument 错误，得到 %v", tmpl, e)
		}
	}
	// 写满就停：第二个片段已经超限，第三个片段不再求值（hashFiles 没有被调用）
	calls := 0
	opt.HashFiles = HashFilesFunc(func([]string, bool) (string, error) { calls++; return "deadbeef", nil })
	big["s"] = full
	if e := evalTemplateErr("${{ a.s }}${{ a.s }}${{ hashFiles('x') }}", ctx, opt); e == nil || e.Code != CodeArgument || calls != 0 {
		t.Errorf("超限的片段之后不该再求值：得到 %v，hashFiles 被调用 %d 次", e, calls)
	}
	// 很多片段、每个都很大：第二个片段就超限，不会先把 64 个片段都渲染出来（修复前是 64 MiB）
	start := time.Now()
	many := strings.Repeat("${{ a.s }}", 64)
	if e := evalTemplateErr(many, ctx, opt); e == nil || e.Code != CodeArgument {
		t.Errorf("64 个大片段的模板：期望 argument 错误，得到 %v", e)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("超限之后应该立刻停，用了 %s", d)
	}
	// 没超限的模板每个片段都求值
	big["s"] = strings.Repeat("v", 1024)
	calls = 0
	if e := evalTemplateErr("${{ a.s }}${{ hashFiles('x') }}", ctx, opt); e != nil || calls != 1 {
		t.Errorf("没有超限的模板：得到 %v，hashFiles 被调用 %d 次", e, calls)
	}
	// 只有字面量的超长模板同样放不下；数组、对象原样返回
	if e := evalTemplateErr(strings.Repeat("a", MaxOutput+1), ctx, opt); e == nil || e.Code != CodeArgument {
		t.Errorf("超过上限的字面量模板：得到 %v", e)
	}
	if v, err := EvaluateTemplate("${{ fromJSON('[1, 2]') }}", ctx, opt); err != nil || !isList(v) {
		t.Errorf("数组应该原样返回：%#v %v", v, err)
	}
}

// evalTemplateErr 是模板求值的错误（不是 *Error 就是 nil）。
func evalTemplateErr(text string, ctx map[string]any, opt EvalOptions) *Error {
	_, err := EvaluateTemplate(text, ctx, opt)
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// join 的结果至多 MaxOutput 字节。它的长度是「元素个数 × 分隔符的长度」，所以 join 是拼之前先算总长度：
// 正好是上限放得下，多一个字节是 argument 错误；元素很多、分隔符很长时算到超过上限就停，不拼接。
func TestUnitJoinOutputLimit(t *testing.T) {
	if got := text(t, `join(fromJSON('["a","b","c"]'), ' - ')`); got != "a - b - c" {
		t.Errorf("上限之内的结果不变：得到 %q", got)
	}
	big := map[string]any{"sep": strings.Repeat("s", MaxOutput-2)}
	ctx := map[string]any{"a": big}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	src := "join(fromJSON('[0,0]'), a.sep)"
	// 两个元素各 1 个字节，中间是分隔符：正好是上限
	if v, err := evaluateSource(src, ctx, opt); err != nil || v != "0"+big["sep"].(string)+"0" {
		t.Errorf("正好是上限的结果应该放得下：得到 %d 字节（%v）", len(ToText(v)), err)
	}
	big["sep"] = strings.Repeat("s", MaxOutput-1)
	wantTooLong(t, "join 的结果", evalErr(src, ctx, opt))
	// 分隔符是表达式自己放大出来的（嵌套的 format）、元素很多：一样受上限约束
	selfMade := "join(fromJSON('[" + strings.Repeat("0,", 63) + "0]'), format('{0}{0}{0}{0}', '" + strings.Repeat("x", 9000) + "'))"
	wantTooLong(t, "join 的结果", evalErr(selfMade, nil, noRoots(okStatus)))
	// 放大：65536 个元素、1 MiB 的分隔符。修复前要拼出 64 GiB（进程会被内存不足终止）；现在算到第二个元素就停
	big["sep"] = strings.Repeat("s", MaxOutput)
	src = "join(fromJSON(format('[{0}]', " + manyZeros(16) + ")), a.sep)"
	var e *Error
	start := time.Now()
	allocated := allocatedWhile(func() { e = evalErr(src, ctx, opt) })
	wantTooLong(t, "join 的结果", e)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("算到超过上限就该停，用了 %s", d)
	}
	if allocated > 64<<20 {
		t.Errorf("不拼接：期间应该只分配上限的常数倍，实际分配了 %d 字节", allocated)
	}
	// 不经拼接的分支不受影响：标量原样返回，对象是空串
	if got := text(t, `join('abc')`); got != "abc" {
		t.Errorf("join('abc')：期望 abc，得到 %q", got)
	}
	if got := text(t, `join(fromJSON('{}'))`); got != "" {
		t.Errorf("join(空对象)：期望空串，得到 %q", got)
	}
}

// toJSON 的结果至多 MaxOutput 字节。嵌套的 toJSON(toJSON(…)) 每一层把引号与反斜杠各转义成两个字符，字符串里
// 引号多时每层大约翻倍。toJSON 是边拼边判断：整棵树写进同一个限长的拼装器，写满就停。
func TestUnitToJSONOutputLimit(t *testing.T) {
	// 一万个引号的字面量：第 6 层 640126 字节，结果与逐层按 JSON 的规则转义相同；第 7 层 1280254 字节，超过上限
	if src := nestedToJSON(7, 10000); len(src) > MaxLength {
		t.Fatalf("测试用的表达式应该在长度上限之内：%d 个字符", len(src))
	}
	want := strings.Repeat(`"`, 10000)
	for range 6 {
		quoted, _ := json.Marshal(want)
		want = string(quoted)
	}
	if got := text(t, nestedToJSON(6, 10000)); got != want {
		t.Errorf("第 6 层：%d 字节（期望 %d 字节）", len(got), len(want))
	}
	wantTooLong(t, "toJSON 的结果", evalErr(nestedToJSON(7, 10000), nil, noRoots(okStatus)))
	// 第 20 层（修复前是 10 GB）：写着写着就停，期间分配的字节数是上限的常数倍
	var e *Error
	start := time.Now()
	allocated := allocatedWhile(func() { e = evalErr(nestedToJSON(20, 10000), nil, noRoots(okStatus)) })
	wantTooLong(t, "toJSON 的结果", e)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("写到上限就该停，用了 %s", d)
	}
	if allocated > 64<<20 {
		t.Errorf("先拼完再判断的话这里会是 10 GB：实际分配了 %d 字节", allocated)
	}

	big := map[string]any{"s": strings.Repeat("v", MaxOutput-2)}
	ctx := map[string]any{"a": big}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	// 正好是上限放得下，多一个字节不行：字符串的两头各加一个引号
	if v, err := evaluateSource("toJSON(a.s)", ctx, opt); err != nil || v != `"`+big["s"].(string)+`"` {
		t.Errorf("正好是上限的结果应该放得下：得到 %d 字节（%v）", len(ToText(v)), err)
	}
	big["s"] = strings.Repeat("v", MaxOutput-1)
	wantTooLong(t, "toJSON 的结果", evalErr("toJSON(a.s)", ctx, opt))
	// 数组另有缩进与换行：一个元素的数组是「[\n  元素\n]」，比元素的文本多 6 个字节
	big["list"] = []any{strings.Repeat("v", MaxOutput-8)}
	if v, err := evaluateSource("toJSON(a.list)", ctx, opt); err != nil || v != "[\n  \""+big["list"].([]any)[0].(string)+"\"\n]" {
		t.Errorf("正好是上限的数组：得到 %d 字节（%v）", len(ToText(v)), err)
	}
	big["list"] = []any{strings.Repeat("v", MaxOutput-7)}
	wantTooLong(t, "toJSON 的结果", evalErr("toJSON(a.list)", ctx, opt))
	delete(big, "list")
	// 嵌套很深的数组：缩进随层数增长，总长度大约是层数的平方。723 层正好还在上限之内（1048350 字节），724 层超过
	deep := func(depth int) string {
		return "toJSON(fromJSON('" + strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth) + "'))"
	}
	if got := text(t, deep(723)); got != nestedArrayText(723, "0") {
		t.Errorf("723 层的数组：%d 字节（期望 %d 字节）", len(got), len(nestedArrayText(723, "0")))
	}
	start = time.Now()
	wantTooLong(t, "toJSON 的结果", evalErr(deep(724), nil, noRoots(okStatus)))
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("写到上限就该停，用了 %s", d)
	}
	// 转义会让长度变长：全是换行的字符串每个字节变成两个，同样受上限约束
	big["s"] = strings.Repeat("\n", MaxOutput/2-1)
	if v, err := evaluateSource("toJSON(a.s)", ctx, opt); err != nil || len(v.(string)) != MaxOutput {
		t.Errorf("正好是上限的转义结果：得到 %d 字节（%v）", len(ToText(v)), err)
	}
	big["s"] = strings.Repeat("\n", MaxOutput/2)
	wantTooLong(t, "toJSON 的结果", evalErr("toJSON(a.s)", ctx, opt))
}

// 「原样返回的值不查」说的是求值器内部：引用上下文里的值、字面量直接返回，不在每个节点求值之后量长度；
// 产生字符串的运算（format、join、toJSON、混排的模板）才受上限约束。字符串模板的边界同第一轮：整段是一个表达式、
// 结果是字符串且超过上限时是 argument 错误，数组、对象原样返回。
func TestUnitEvaluatorDoesNotMeasurePassThrough(t *testing.T) {
	huge := strings.Repeat("v", 2*MaxOutput)
	one := strings.Repeat("v", MaxOutput)
	big := map[string]any{"s": huge, "list": []any{huge, huge}, "json": `["` + one + `"]`} // json 是比上限长的 JSON 文本
	ctx := map[string]any{"a": big}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	for src, want := range map[string]any{
		"a.s":                    huge,
		"a.list[1]":              huge,
		"contains(a.s, 'v')":     true,
		"startsWith(a.s, 'v')":   true,
		"endsWith(a.s, 'v')":     true,
		"a.s == a.s":             true,
		"case(false, 'no', a.s)": huge,
		"join(a.s)":              huge, // join 的参数是标量：原样返回的分支
		"fromJSON(a.json)[0]":    one,
	} {
		if v, err := evaluateSource(src, ctx, opt); err != nil || !same(v, want) {
			t.Errorf("%s：%v（%d 字节）", src, err, len(ToText(v)))
		}
	}
	// 同样的值交给产生字符串的运算，运算的结果就受上限约束
	wantTooLong(t, "format 的结果", evalErr("format('{0}', a.s)", ctx, opt))
	wantTooLong(t, "join 的结果", evalErr("join(a.list)", ctx, opt))
	wantTooLong(t, "toJSON 的结果", evalErr("toJSON(a.s)", ctx, opt))
	// 字符串模板的边界同第一轮：整段是一个表达式而结果是超长的字符串时是 argument 错误；数组、对象原样返回
	wantTooLong(t, "表达式的结果", evalTemplateErr("${{ a.s }}", ctx, opt))
	wantTooLong(t, "字符串模板的结果", evalTemplateErr("${{ a.list[0] }}${{ a.list[0] }}", ctx, opt))
	if e := evalTemplateErr("${{ a.list }}", ctx, opt); e != nil {
		t.Errorf("数组、对象原样返回，不受上限约束：%v", e)
	}
}

// 放大到原先会耗尽内存的规模，每一处产生字符串的运算都是到上限就停：很快返回 argument 错误，
// 期间分配的字节数是上限的常数倍（不会先拼出超长的文本再判断）。只给宽松的时间上限，慢机器上也不该误报。
func TestUnitOutputLimitStopsEarly(t *testing.T) {
	big := map[string]any{"s": strings.Repeat("v", MaxOutput), "sep": strings.Repeat("v", MaxOutput)}
	ctx := map[string]any{"a": big}
	opt := EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
	for _, tc := range []struct {
		what string
		run  func() *Error
	}{
		// 修复前：第 10 层就是 8 MiB，第 20 层是 8 TiB（8 × 4 的 20 次方）
		{"format", func() *Error { return evalErr(nestedFormat(20), nil, noRoots(okStatus)) }},
		// 修复前：65536 个元素 × 1 MiB 的分隔符是 64 GiB
		{"join", func() *Error {
			return evalErr("join(fromJSON(format('[{0}]', "+manyZeros(16)+")), a.sep)", ctx, opt)
		}},
		// 修复前：第 20 层是 10 GB
		{"toJSON", func() *Error { return evalErr(nestedToJSON(20, 10000), nil, noRoots(okStatus)) }},
		// 修复前：64 个片段各 1 MiB，先都渲染出来是 64 MiB
		{"字符串模板", func() *Error {
			return evalTemplateErr(strings.Repeat("${{ a.s }}", 64), ctx, opt)
		}},
	} {
		var e *Error
		start := time.Now()
		allocated := allocatedWhile(func() { e = tc.run() })
		if e == nil || e.Code != CodeArgument {
			t.Errorf("%s：期望 argument 错误，得到 %v", tc.what, e)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s：到上限就该停，用了 %s", tc.what, d)
		}
		if allocated > 64<<20 {
			t.Errorf("%s：期间应该只分配上限的常数倍，实际分配了 %d 字节", tc.what, allocated)
		}
	}
}
