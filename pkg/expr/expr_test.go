// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 一致性语料（protocol/expr-cases.json，v2）：同一份喂给控制面的 Go 实现和这里，每一条都必须给出同样的结果。
// 断言只看类别码，不看报错原文。

// corpusSensitiveRoots：GitHub 的 env 上下文在 Linux / macOS 工位上第一层的键区分大小写，其余上下文都不区分。
var corpusSensitiveRoots = []string{"env"}

type corpusCase struct {
	name   string
	raw    any
	expect any
	code   string
	status Status
}

func readCorpus(t *testing.T) (*Object, map[string]any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "protocol", "expr-cases.json"))
	if err != nil {
		t.Fatalf("读语料：%v", err)
	}
	root, err := Decode(data)
	if err != nil {
		t.Fatalf("语料不是合法 JSON：%v", err)
	}
	doc, ok := root.(*Object)
	if !ok {
		t.Fatalf("语料的顶层应该是对象，得到 %s", typeName(root))
	}
	if version, _ := doc.Get("version"); version != float64(2) {
		t.Fatalf("语料应该是第 2 版，得到 %v", version)
	}
	ctxObj, _ := doc.Get("context")
	ctx := map[string]any{}
	obj, ok := ctxObj.(*Object)
	if !ok {
		t.Fatalf("语料的 context 应该是对象，得到 %s", typeName(ctxObj))
	}
	for i := 0; i < obj.Len(); i++ {
		key, val := obj.At(i)
		ctx[key] = val
	}
	return doc, ctx
}

func readCases(t *testing.T, doc *Object, listKey, rawKey string) []corpusCase {
	t.Helper()
	list, ok := doc.Get(listKey)
	if !ok {
		t.Fatalf("语料缺 %s 一节", listKey)
	}
	items, ok := list.([]any)
	if !ok {
		t.Fatalf("语料的 %s 应该是数组", listKey)
	}
	out := make([]corpusCase, 0, len(items))
	for _, item := range items {
		entry, ok := item.(*Object)
		if !ok {
			t.Fatalf("语料 %s 里的条目应该是对象", listKey)
		}
		name, _ := entry.Get("name")
		raw, _ := entry.Get(rawKey)
		c := corpusCase{name: name.(string), raw: raw, status: Status{Success: true}}
		if st, exists := entry.Get("status"); exists {
			// 语料里只写与缺省不同的那几项
			stObj := st.(*Object)
			for i := 0; i < stObj.Len(); i++ {
				key, val := stObj.At(i)
				switch key {
				case "success":
					c.status.Success = val.(bool)
				case "failure":
					c.status.Failure = val.(bool)
				case "cancelled":
					c.status.Cancelled = val.(bool)
				}
			}
		}
		if expect, exists := entry.Get("expect"); exists {
			c.expect = expect
		}
		if code, exists := entry.Get("error"); exists {
			c.code = code.(string)
		}
		out = append(out, c)
	}
	return out
}

// corpusOptions 是语料测试的求值参数：语料 context 的每个根都可以引用，env 的第一层键区分大小写，
// 没有 hashFiles 的宿主能力（它不在共用语料里）。
func corpusOptions(status Status) EvalOptions {
	return EvalOptions{Status: status, AllowedRoots: corpusRoots, CaseSensitiveRoots: corpusSensitiveRoots}
}

var corpusRoots = func() []string {
	root, err := Decode(mustReadCorpus())
	if err != nil {
		panic(err)
	}
	doc, ok := root.(*Object)
	if !ok {
		panic("语料的顶层不是对象")
	}
	ctx, _ := doc.Get("context")
	keys := ctx.(*Object).Keys()
	for i := range keys {
		keys[i] = strings.ToLower(keys[i])
	}
	return keys
}()

func mustReadCorpus() []byte {
	data, err := os.ReadFile(filepath.Join("..", "..", "protocol", "expr-cases.json"))
	if err != nil {
		panic(err)
	}
	return data
}

// same 是「值相等」：布尔与数值分开比（true 不算等于 1），数值按值比（1 与 1.0 不分），
// 对象按键比、不看顺序，数组按顺序逐项比。
func same(actual, expected any) bool {
	if isBool(actual) || isBool(expected) {
		a, okA := actual.(bool)
		b, okB := expected.(bool)
		return okA && okB && a == b
	}
	if isNumber(actual) || isNumber(expected) {
		if !isNumber(actual) || !isNumber(expected) {
			return false
		}
		x, _ := toFloat(actual)
		y, _ := toFloat(expected)
		return x == y
	}
	switch a := actual.(type) {
	case nil:
		return expected == nil
	case string:
		b, ok := expected.(string)
		return ok && a == b
	case []any, filtered:
		x, _ := asList(actual)
		y, ok := expected.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !same(x[i], y[i]) {
				return false
			}
		}
		return true
	case *Object, map[string]any:
		if memberCount(a) != memberCount(expected) {
			return false
		}
		equal := true
		eachMember(expected, func(key string, val any) bool {
			found, ok := dictGet(a, key, true)
			if !ok || !same(found, val) {
				equal = false
			}
			return equal
		})
		return equal
	}
	return false
}

func wantCode(t *testing.T, name string, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != Code(code) {
		t.Errorf("%s：期望错误类别 %s，得到 %v", name, code, err)
	}
}

func TestCorpusEvaluate(t *testing.T) {
	doc, ctx := readCorpus(t)
	cases := readCases(t, doc, "cases", "expr")
	if len(cases) != 366 {
		t.Errorf("语料的 cases 应该有 366 条，得到 %d 条", len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, err := evaluateSource(c.expr(), ctx, corpusOptions(c.status))
			if c.code != "" {
				wantCode(t, c.name, err, c.code)
				return
			}
			if err != nil {
				t.Fatalf("%s：求值出错：%v", c.name, err)
			}
			if !same(v, c.expect) {
				t.Errorf("%s：期望 %#v，得到 %#v", c.name, c.expect, v)
			}
		})
	}
}

// evaluateSource：解析再求值（解析出错与求值出错一样，按类别码断言）。
func evaluateSource(src string, ctx map[string]any, opt EvalOptions) (any, error) {
	n, err := Parse(src)
	if err != nil {
		return nil, err
	}
	return Evaluate(n, ctx, opt)
}

func (c corpusCase) expr() string { return c.raw.(string) }

func mustParse(t *testing.T, src string) *Node {
	t.Helper()
	n, err := Parse(src)
	if err != nil {
		t.Fatalf("%s：解析出错：%v", src, err)
	}
	return n
}

func TestCorpusRenderTemplate(t *testing.T) {
	doc, ctx := readCorpus(t)
	cases := readCases(t, doc, "templates", "text")
	if len(cases) != 43 {
		t.Errorf("语料的 templates 应该有 43 条，得到 %d 条", len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := RenderTemplate(c.raw.(string), ctx, corpusOptions(c.status))
			if c.code != "" {
				wantCode(t, c.name, err, c.code)
				return
			}
			if err != nil {
				t.Fatalf("%s：渲染出错：%v", c.name, err)
			}
			if got != c.expect.(string) {
				t.Errorf("%s：期望 %q，得到 %q", c.name, c.expect.(string), got)
			}
		})
	}
}

func TestCorpusCondition(t *testing.T) {
	doc, ctx := readCorpus(t)
	cases := readCases(t, doc, "conditions", "raw")
	if len(cases) != 31 {
		t.Errorf("语料的 conditions 应该有 31 条，得到 %d 条", len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := EvaluateCondition(c.raw, ctx, corpusOptions(c.status))
			if c.code != "" {
				wantCode(t, c.name, err, c.code)
				return
			}
			if err != nil {
				t.Fatalf("%s：求值出错：%v", c.name, err)
			}
			if got != c.expect.(bool) {
				t.Errorf("%s：期望 %v，得到 %v", c.name, c.expect, got)
			}
		})
	}
}

// corpusCopies 是语料在别的仓里的副本，必须与正本逐字节相同；这个仓单独发布，没有副本。
func corpusCopies() map[string]string {
	return map[string]string{}
}

func TestCorpusCopyInSync(t *testing.T) {
	canonical := mustReadCorpus()
	for name, path := range corpusCopies() {
		if _, err := os.Stat(path); err != nil {
			continue // 拆成两个仓之后这个仓里就没有那一份了
		}
		copy, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读 %s 的语料副本：%v", name, err)
		}
		// 按内容比较，不比行尾：Windows 检出（core.autocrlf=true）会把 LF 换成 CRLF
		if lf(copy) != lf(canonical) {
			t.Errorf("%s 的语料副本与 protocol/expr-cases.json 不一致", name)
		}
	}
}

func lf(b []byte) string { return strings.ReplaceAll(string(b), "\r\n", "\n") }

func TestCorpusCoversEveryContextRoot(t *testing.T) {
	doc, _ := readCorpus(t)
	used := map[string]bool{}
	for _, c := range readCases(t, doc, "cases", "expr") {
		n, err := Parse(c.expr())
		if err != nil {
			continue // 语法不对的用例没有根可数
		}
		CollectRoots(n, func(root string) { used[strings.ToLower(root)] = true })
	}
	for _, root := range corpusRoots {
		if !used[root] {
			t.Errorf("语料没覆盖到的上下文根：%s", root)
		}
	}
}

func TestCorpusValidateTemplate(t *testing.T) {
	if err := ValidateTemplate("v${{ nope.x }}", corpusRoots); err == nil || err.(*Error).Code != CodeRoot {
		t.Errorf("引用未知上下文应该是 root 错误，得到 %v", err)
	}
	// Runner 实现了 hashFiles：它在这里是认识的函数（控制面才把它当作不认识的函数）
	if err := ValidateTemplate("v${{ hashFiles('**') }}", corpusRoots); err != nil {
		t.Errorf("Runner 的引擎应该认识 hashFiles，得到 %v", err)
	}
	if err := ValidateTemplate("v${{ matrix.node }}", corpusRoots); err != nil {
		t.Errorf("合法的模板不该报错，得到 %v", err)
	}
	if err := ValidateTemplate("plain text", nil); err != nil {
		t.Errorf("没有表达式的文本不该报错，得到 %v", err)
	}
}
