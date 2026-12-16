// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package expr

import "strings"

// TemplatePart 是字符串模板里的一段：要么是字面量（Node 为 nil），要么是一个表达式。
type TemplatePart struct {
	Literal string
	Node    *Node
}

// ParseTemplate 把带 `${{ … }}` 的字符串拆成交替的片段：字面量与表达式。没有表达式的字符串就是它自己这一段字面量。
// 字符串字面量里的 `}}` 不结束表达式（`${{ 'a}}b' }}` 渲染成 `a}}b`）；`$ {{ }}` 中间有空格的不是表达式，原样保留。
// 结尾那段字面量为空时不占片段：整段恰好是一个表达式的模板只有表达式这一个片段。
func ParseTemplate(text string) ([]TemplatePart, error) {
	var parts []TemplatePart
	i := 0
	for {
		start := strings.Index(text[i:], "${{")
		if start < 0 {
			break
		}
		start += i
		end, err := templateEnd(text, start+3)
		if err != nil {
			return nil, err
		}
		if start > i {
			parts = append(parts, TemplatePart{Literal: text[i:start]})
		}
		n, err := Parse(text[start+3 : end])
		if err != nil {
			return nil, err
		}
		parts = append(parts, TemplatePart{Node: n})
		i = end + 2
	}
	if tail := text[i:]; tail != "" || len(parts) == 0 {
		parts = append(parts, TemplatePart{Literal: tail})
	}
	return parts, nil
}

// templateEnd 从 start 起找表达式收尾的 `}}`——字符串字面量里的 `}}` 不算；找不到是语法错误。
func templateEnd(text string, start int) (int, error) {
	var quote byte
	for i := start; i < len(text); i++ {
		c := text[i]
		switch {
		case quote != 0:
			if c == quote {
				if i+1 < len(text) && text[i+1] == quote {
					i++ // 字符串里连续两个引号是一个引号
					continue
				}
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '}' && i+1 < len(text) && text[i+1] == '}':
			return i, nil
		}
	}
	return 0, newErr(CodeSyntax, "${{ 没有对应的 }}")
}

// ValidateTemplate 是模板的静态校验：每个表达式都要只引用 allowedRoots 里的上下文根、只调用认识的函数。
func ValidateTemplate(text string, allowedRoots []string) error {
	parts, err := ParseTemplate(text)
	if err != nil {
		return err
	}
	for _, part := range parts {
		if part.Node != nil {
			if err := Validate(part.Node, allowedRoots); err != nil {
				return err
			}
		}
	}
	return nil
}

// EvaluateTemplate 求值一个模板。整段恰好是一个表达式时保留它原来的类型（数组、对象也是原样返回）；
// 与文字混排时每个表达式的结果转成文本后拼起来（数组 → Array，对象 → Object），返回字符串。
//
// 字符串模板的结果至多 MaxOutput 字节，两个分支都是，超过是 argument 错误：
//   - 整段是一个表达式而结果是字符串时，字符串本身不能超过上限（数组、对象不转文本，不受这个限制）；
//   - 与文字混排时字面量与各表达式的文本写进 outputBuilder（边拼边判断），写满就停，后面的片段不再求值。
//
// 总预算（MaxCalls、MaxTotalOutput）按整个模板一份计：各个片段里的表达式共用，所以片段多、每个片段各自不超限的
// 模板同样受约束。混排的文本是模板自己拼出来的，渲染完按它的长度计入 MaxTotalOutput；整段是一个表达式时模板
// 没有拼出新的字符串（结果里的字符串来自表达式里的函数调用，已经计入过），不再计。
func EvaluateTemplate(text string, ctx map[string]any, opt EvalOptions) (any, error) {
	parts, err := ParseTemplate(text)
	if err != nil {
		return nil, err
	}
	// 一次最外层求值一份总预算：各个片段共用
	total := &budget{}
	if len(parts) == 1 && parts[0].Node != nil {
		v, err := evaluateWithBudget(parts[0].Node, ctx, opt, total)
		if err != nil {
			return nil, err
		}
		if s, ok := v.(string); ok && len(s) > MaxOutput {
			return nil, outputTooLong("表达式的结果")
		}
		return v, nil
	}
	b := newOutput("字符串模板的结果")
	for _, part := range parts {
		if b.err != nil {
			return nil, b.err // 写满了：后面的片段不再求值
		}
		if part.Node == nil {
			b.write(part.Literal)
			continue
		}
		v, err := evaluateWithBudget(part.Node, ctx, opt, total)
		if err != nil {
			return nil, err
		}
		b.write(ToText(v))
	}
	if b.err != nil {
		return nil, b.err
	}
	if err := total.chargeString(b.text()); err != nil {
		return nil, err
	}
	return b.text(), nil
}

// RenderTemplate 把 `${{ … }}` 与字面量混排的字符串渲染成字符串，用在要字符串的地方（run、env、with、name……）：
// 整段是一个表达式而结果是数组或对象时是 argument 错误；其余结果按 ToText 转成文本（null → 空串，数字、布尔 → 文本）。
func RenderTemplate(text string, ctx map[string]any, opt EvalOptions) (string, error) {
	v, err := EvaluateTemplate(text, ctx, opt)
	if err != nil {
		return "", err
	}
	if isComposite(v) {
		return "", newErr(CodeArgument, "这里需要一个字符串，表达式的结果是数组或对象")
	}
	return ToText(v), nil
}
