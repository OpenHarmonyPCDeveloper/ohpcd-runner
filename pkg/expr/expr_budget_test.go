// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

/* ───────── 一次求值的总预算 ─────────
 *
 * MaxOutput 管的是单个运算的结果，这里管一次求值的总量：函数调用的次数（MaxCalls）、产生的字符串的累计长度
 * （MaxTotalOutput）。上限与计法必须与控制面的实现相同：budgetCases 这张表两边各有一份一模一样的（控制面在
 * internal/control/runs 的 expr_budget_test.go），每一条在两边的结果都必须相同——那边的表改了，这边要跟着改。
 */

// budgetCalls：n 次 success() 用 && 串起来。success() 为真，所以每一次都会求值。
func budgetCalls(n int) string {
	return strings.TrimSuffix(strings.Repeat("success() && ", n), " && ")
}

// budgetChain：n 个 piece 用 && 串起来（表里的 piece 结果都是真值，所以都会求值）。
func budgetChain(n int, piece string) string {
	return strings.TrimSuffix(strings.Repeat(piece+" && ", n), " && ")
}

// budgetCase 是两边共用的一条用例，字段依次是：名字；上下文（根 a 下的值，nil 表示没有）；src 是不是模板文本；
// 表达式或模板文本；期望的结果（布尔、较短的字符串按值比，整数表示「正好这么长、内容全是 v 的字符串」，出错时为 nil）；
// 期望用完的预算（"calls" 是函数调用次数，"output" 是字符串总长度，为空表示应当正常返回）。
type budgetCase struct {
	name     string
	ctx      map[string]int
	template bool
	src      string
	want     any
	wantErr  string
}

// 表里用到的上下文：根 a 下的值（名字 → 字节数，内容全是 v）。
var (
	// budgetBig：big 是 5 MiB，比字符串总预算还长。
	budgetBig = map[string]int{"big": 5 << 20}
	// budgetFull：full 正好 1 MiB。
	budgetFull = map[string]int{"full": 1 << 20}
	// budgetQuarter：q 是 1/4 MiB。
	budgetQuarter = map[string]int{"q": 1 << 18}
	// budgetTail：q 是 1/4 MiB，tail 比 1/4 MiB 少 64 个字节。
	budgetTail = map[string]int{"q": 1 << 18, "tail": 1<<18 - 64}
)

// budgetPart：模板里的一个片段。里面的 format 返回 1/4 MiB 的字符串（计入字符串长度），片段渲染出 4 个字节（true）。
var budgetPart = "${{ contains(format('{0}', a.q), 'v') }}"

// budgetCases：两份实现共用的用例表（控制面一侧有一张一模一样的）。
var budgetCases = []budgetCase{
	// 引用上下文的值不经过求值器：不计入，也不受上限约束
	{"上下文里的值不计入", budgetBig, false, "a.big", 5 << 20, ""},

	// 函数调用返回的字符串计入总长度：新拼出来的（format）与原样返回参数的（join 的标量）一样
	{"四次调用各返回 1 MiB，正好用完", budgetFull, false, budgetChain(4, "format('{0}', a.full)"), 1 << 20, ""},
	{"四次调用各返回 1 MiB，再多一个字节", budgetFull, false, budgetChain(4, "format('{0}', a.full)") + " && format('x')", nil, "output"},
	{"五次调用各返回 1 MiB", budgetFull, false, budgetChain(5, "format('{0}', a.full)"), nil, "output"},
	{"原样返回参数的调用也计入", budgetFull, false, budgetChain(4, "join(a.full)"), 1 << 20, ""},
	{"原样返回参数的调用再多一个字节", budgetFull, false, budgetChain(4, "join(a.full)") + " && format('x')", nil, "output"},
	{"fromJSON 返回的字符串也计入", budgetFull, false, budgetChain(4, "format('{0}', a.full)") + " && fromJSON('\"x\"')", nil, "output"},
	{"返回布尔的调用不产生字符串", budgetFull, false, budgetChain(4, "contains(format('{0}', a.full), 'v')"), true, ""},

	// 函数调用的次数：正好 1000 次通过，第 1001 次报错；求值时走不到的调用不算
	{"正好 1000 次调用", nil, false, budgetCalls(1000), true, ""},
	{"第 1001 次调用", nil, false, budgetCalls(1001), nil, "calls"},
	{"短路掉的一边不求值，不计", nil, false, "false && " + budgetCalls(1001), false, ""},
	{"case 没选中的值不求值，不计", nil, false, "case(true, 'hit', " + budgetCalls(1001) + ")", "hit", ""},
	{"次数先用完：那一次调用不执行，它的结果也不计入", budgetFull, false, budgetCalls(1000) + " && format('{0}', a.full)", nil, "calls"},

	// 模板：各个片段共用一份预算。混排渲染出的文本计入；整段是一个表达式时模板没有拼出新的字符串，不计
	{"整段是一个表达式的模板：只有里面的调用计入", budgetFull, true, "${{ " + budgetChain(4, "contains(format('{0}', a.full), 'v')") + " }}", true, ""},
	{"同样的调用，后面多一个字符成了混排：渲染出的文本也计入", budgetFull, true, "${{ " + budgetChain(4, "contains(format('{0}', a.full), 'v')") + " }}x", nil, "output"},
	{"混排模板：片段里的调用与渲染出的文本合计正好用完", budgetTail, true, strings.Repeat(budgetPart, 15) + strings.Replace(budgetPart, "a.q", "a.tail", 1), strings.Repeat("true", 16), ""},
	{"混排模板：多一个字符", budgetTail, true, strings.Repeat(budgetPart, 15) + strings.Replace(budgetPart, "a.q", "a.tail", 1) + "x", nil, "output"},
	{"混排模板：多一个片段", budgetQuarter, true, strings.Repeat(budgetPart, 16), nil, "output"},

	// 审查报告里的写法：许多个「结果正好 1 MiB」的运算串在一起。以前每个运算都把 1 MiB 的字符串真正拼出来，
	// 现在第 5 个运算就到了总预算
	{"许多个各返回 1 MiB 的运算串在一起", budgetQuarter, false, budgetChain(677, "format('{0}{0}{0}{0}', a.q)"), nil, "output"},
}

// budgetMessages：两种预算用完时的说明（与控制面的相同）。
var budgetMessages = map[string]string{
	"calls":  "一次求值里的函数调用超过 1000 次",
	"output": "一次求值里产生的字符串合计太长了（上限 4194304 字节）",
}

// budgetOptions 是表里用例的求值参数：上下文只有根 a，a 下放着给出的值（名字 → 字节数，内容全是 v）。
// 根名、键名与控制面的测试相同，表里的表达式才能两边通用。
func budgetOptions(values map[string]int) (map[string]any, EvalOptions) {
	a := make(map[string]any, len(values))
	for name, size := range values {
		a[name] = strings.Repeat("v", size)
	}
	return map[string]any{"a": a}, EvalOptions{Status: okStatus, AllowedRoots: []string{"a"}}
}

// wantBudget 断言 e 是用完 kind 这一种预算（"calls" / "output"）的 argument 错误，说明里写明了是哪一种、上限多少。
func wantBudget(t *testing.T, what string, e *Error, kind string) {
	t.Helper()
	if e == nil || e.Code != CodeArgument || e.Msg != budgetMessages[kind] {
		t.Errorf("%s：期望「%s」的 argument 错误，得到 %v", what, budgetMessages[kind], e)
	}
}

// budgetSame 报告结果与期望是否相同：期望是布尔、短字符串时按值比；是整数时，结果应当是一个正好这么长、内容全是 v 的字符串。
func budgetSame(got, want any) bool {
	switch want := want.(type) {
	case int:
		s, ok := got.(string)
		return ok && len(s) == want && strings.Trim(s, "v") == ""
	case string:
		s, ok := got.(string)
		return ok && s == want
	case bool:
		b, ok := got.(bool)
		return ok && b == want
	}
	return false
}

// budgetDescribe 是结果或期望值的简短写法（字符串只写长度，不把上 MiB 的内容打印出来）。
func budgetDescribe(v any) string {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("字符串（%d 个字节）", len(s))
	}
	return fmt.Sprintf("%#v", v)
}

// 两边共用的用例表：计法、上限、报错条件与控制面的实现相同。
func TestUnitBudgetRules(t *testing.T) {
	for _, c := range budgetCases {
		ctx, opt := budgetOptions(c.ctx)
		var got any
		var err error
		what := "用例「" + c.name + "」"
		if c.template {
			got, err = EvaluateTemplate(c.src, ctx, opt)
		} else {
			got, err = evaluateSource(c.src, ctx, opt)
		}
		if c.wantErr != "" {
			e, _ := err.(*Error) // 求值出错时一定是 *Error
			wantBudget(t, what, e, c.wantErr)
			continue
		}
		if err != nil {
			t.Errorf("%s：应当正常返回，得到 %v", what, err)
		} else if !budgetSame(got, c.want) {
			t.Errorf("%s：期望 %s，得到 %s", what, budgetDescribe(c.want), budgetDescribe(got))
		}
	}
}

// 正好 1000 次函数调用放得下，第 1001 次是 argument 错误；说明里写明是哪一种预算、上限多少。
func TestUnitCallBudget(t *testing.T) {
	if v := mustEval(t, budgetCalls(MaxCalls), nil, noRoots(okStatus)); v != true {
		t.Errorf("%d 次函数调用：期望 true，得到 %v", MaxCalls, v)
	}
	wantBudget(t, "第 1001 次函数调用", evalErr(budgetCalls(MaxCalls+1), nil, noRoots(okStatus)), "calls")
}

// 求值时走不到的调用不算：&& 短路掉的一边、case 没选中的值。次数用完之后的那一次调用不执行，报的是「调用次数」。
func TestUnitCallBudgetCountsOnlyEvaluatedCalls(t *testing.T) {
	if v := mustEval(t, "false && "+budgetCalls(MaxCalls+1), nil, noRoots(okStatus)); v != false {
		t.Errorf("短路掉的一边：期望 false，得到 %v", v)
	}
	if v := mustEval(t, "case(true, 'hit', "+budgetCalls(MaxCalls+1)+")", nil, noRoots(okStatus)); ToText(v) != "hit" {
		t.Errorf("case 没选中的值：期望 hit，得到 %v", v)
	}
	ctx, opt := budgetOptions(budgetFull)
	wantBudget(t, "次数先用完", evalErr(budgetCalls(MaxCalls)+" && format('{0}', a.full)", ctx, opt), "calls")
}

// hashFiles 也按函数调用计：返回的字符串计入总长度，调用计入次数；次数用完之后的那一次调用不执行，
// 宿主能力不会被它调用到。
func TestUnitBudgetCountsHashFiles(t *testing.T) {
	calls := 0
	ctx, opt := budgetOptions(nil)
	opt.HashFiles = HashFilesFunc(func([]string, bool) (string, error) {
		calls++
		return strings.Repeat("h", MaxOutput), nil
	})
	// 四次各返回 1 MiB：正好用完字符串预算；第五次超过
	if v, err := evaluateSource(budgetChain(4, "hashFiles('x')"), ctx, opt); err != nil || len(ToText(v)) != MaxOutput {
		t.Errorf("四次 hashFiles：应该放得下，得到 %d 字节（%v）", len(ToText(v)), err)
	}
	wantBudget(t, "第五次 hashFiles", evalErr(budgetChain(5, "hashFiles('x')"), ctx, opt), "output")
	// 1001 次调用：前 1000 次执行，第 1001 次不执行。宿主能力改回短结果，这次只让次数先到上限
	opt.HashFiles = HashFilesFunc(func([]string, bool) (string, error) {
		calls++
		return "deadbeef", nil
	})
	calls = 0
	wantBudget(t, "第 1001 次 hashFiles", evalErr(budgetChain(1001, "hashFiles('x')"), ctx, opt), "calls")
	if calls != MaxCalls {
		t.Errorf("超过次数上限的那一次调用不该执行：hashFiles 被调用 %d 次，应该是 %d 次", calls, MaxCalls)
	}
}

// 函数调用返回的字符串累计正好 4 MiB（四次调用各 1 MiB）放得下；再多一个字节是 argument 错误。
func TestUnitOutputBudget(t *testing.T) {
	if MaxTotalOutput != 4*MaxOutput {
		t.Fatalf("这个测试按「四个 1 MiB 的结果正好用完预算」写的：预算 %d，单个结果的上限 %d", MaxTotalOutput, MaxOutput)
	}
	ctx, opt := budgetOptions(budgetFull)
	four := budgetChain(4, "format('{0}', a.full)")
	if v, err := evaluateSource(four, ctx, opt); err != nil || v != strings.Repeat("v", MaxOutput) {
		t.Errorf("四次调用各返回 1 MiB：应该放得下，得到 %d 字节（%v）", len(ToText(v)), err)
	}
	wantBudget(t, "四次调用各返回 1 MiB，再多一个字节", evalErr(four+" && format('x')", ctx, opt), "output")
	wantBudget(t, "五次调用各返回 1 MiB", evalErr(budgetChain(5, "format('{0}', a.full)"), ctx, opt), "output")
}

// 模板的各个片段共用一份预算。整段是一个表达式时模板自己不拼字符串，后面的调用返回了多少只有它们自己计入；
// 后面多一个字符就成了混排，渲染出的文本也要计入。
func TestUnitTemplateOutputBudget(t *testing.T) {
	ctx, opt := budgetOptions(budgetFull)
	single := "${{ " + budgetChain(4, "contains(format('{0}', a.full), 'v')") + " }}"
	if v, err := EvaluateTemplate(single, ctx, opt); err != nil || v != true {
		t.Errorf("整段是一个表达式的模板：期望 true，得到 %v（%v）", v, err)
	}
	// 同样的四次调用（共 4 MiB），再加上渲染出的 truex（5 个字节）
	wantBudget(t, "混排的模板", evalTemplateErr(single+"x", ctx, opt), "output")
}

// 预算按一次最外层求值计：下一次求值重新开始，条件求值也各有一份。
func TestUnitBudgetIsPerEvaluation(t *testing.T) {
	for i := 1; i <= 3; i++ {
		if v := mustEval(t, budgetCalls(MaxCalls), nil, noRoots(okStatus)); v != true {
			t.Errorf("第 %d 次求值：期望 true，得到 %v", i, v)
		}
		if got, err := EvaluateCondition(budgetCalls(MaxCalls), nil, noRoots(okStatus)); err != nil || got != true {
			t.Errorf("第 %d 次条件求值：期望 true，得到 %t（%v）", i, got, err)
		}
	}
}

// 审查报告里的写法：677 个「结果正好 1 MiB」的 format 用 && 串起来（没有超过长度上限）。以前每个运算都把 1 MiB 的
// 字符串真正拼出来；现在第 5 个运算就到了总预算。只给宽松的时间上限，慢机器上也不该误报。
func TestUnitOutputBudgetStopsEarly(t *testing.T) {
	src := budgetChain(677, "format('{0}{0}{0}{0}', a.q)")
	if len(src) > MaxLength {
		t.Fatalf("测试用的表达式应该在长度上限之内：%d 个字符", len(src))
	}
	ctx, opt := budgetOptions(budgetQuarter)
	start := time.Now()
	wantBudget(t, "677 个运算串在一起", evalErr(src, ctx, opt), "output")
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("到总预算就该停，用了 %s", d)
	}
}
