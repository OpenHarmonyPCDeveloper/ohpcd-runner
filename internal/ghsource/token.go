// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// 作业消息里的模板记号（官方客户端的 TemplateToken）。作业级环境变量的每一层、缺省值的每一层与它里面的 run、步骤的
// with 与 env、作业的输出、步骤的展示名、continueOnError 与 timeoutInMinutes，在线上都是记号，不直接是文字：工作流里的值
// 留到工位上才求值，所以它可以是一个标量，也可以是一个表达式。
//
// 线上写法由官方客户端的 TemplateTokenJsonConverter 定：
//   - 字符串、数字、布尔、null 直接写成 JSON 标量；
//   - 其余写成带类型标记的对象，type 是整数（下面的 tok… 常量）：3 是表达式，表达式原文在 expr 里（不带 ${{ }}）；
//     2 是对象，map 里是键值对 [{"Key":<键的记号>,"Value":<值的记号>},…]；1 是数组（seq）；4 是插入表达式（directive）；
//     5、6、7 是布尔、数字、null，值在 bool、num 里；
//   - 不带类型标记的对象是一个字符串记号，值在 lit 里；
//   - 带类型标记的对象里还可以带着这个记号在工作流文件里的位置（file、line、col），读取时不管它们。
//
// 工作流里带 ${{ }} 的值，GitHub 在服务端已经处理成记号：值里只有表达式时是表达式记号；文字与表达式混排时
// （run 步骤的脚本最常见）整个值是一个表达式记号，写法是 format('…{0}…{1}…', 各表达式)——花括号在格式串里写成
// {{ 与 }}，单引号写成两个（2026-12-13 实测）。官方客户端把这些记号当表达式在工位上求值。
//
// 这里的执行器收的是工作流文件里的写法——文字里带 ${{ }} 的模板：所以标量记号写成文字（数字与布尔同 GitHub 的写法，
// null 是空串），表达式记号写成 ${{ 表达式 }}（见 tokenText），交给执行器求值。只要一个值的位置上是数组或对象记号时
// 读不出来。只要一个值的位置上是表达式原文（continueOnError、timeoutInMinutes，执行器把它们直接当表达式求）的记号
// 另按原来的类型留下，见 tokenValue。

// 模板记号的类型标记（官方客户端的 TokenType）。
const (
	tokString     = 0
	tokSequence   = 1
	tokMapping    = 2
	tokExpression = 3
	tokInsert     = 4
	tokBoolean    = 5
	tokNumber     = 6
	tokNull       = 7
)

// tokenText 把一个记号的值写成交给执行器的文字：表达式记号是 ${{ 表达式 }}，其余标量记号是文字。
func tokenText(v any) (string, error) {
	if expr, ok := expressionOf(v); ok {
		return wrapExpression(expr), nil
	}
	scalar, err := tokenScalar(v)
	if err != nil {
		return "", err
	}
	return scalarText(scalar)
}

// expressionOf：这个记号是不是表达式记号（type 3）；是的话给出表达式原文。原文缺失或者不是字符串时不算表达式记号——
// 那样的记号读不出来，由 tokenScalar 报错，不让它悄悄变成一个空表达式。
func expressionOf(v any) (string, bool) {
	obj, ok := v.(map[string]any)
	if !ok {
		return "", false
	}
	marker, marked := tokenMember(obj, "type")
	kind, isNumber := marker.(float64)
	if !marked || !isNumber || kind != tokExpression {
		return "", false
	}
	expr, _ := tokenMember(obj, "expr")
	text, isText := expr.(string)
	if !isText {
		return "", false
	}
	return text, true
}

// wrapExpression 把表达式原文写成执行器认的模板。
func wrapExpression(expr string) string {
	return "${{ " + strings.TrimSpace(expr) + " }}"
}

// tokenScalar 把一个记号的值按原来的类型留下：字符串、数字、布尔，或者 nil（没有内容）；表达式记号收成表达式原文。
// 只要一个值的位置上是数组或对象记号时读不出来。
func tokenScalar(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string, bool, float64:
		return x, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("值是一个数组")
	}
	marker, marked := tokenMember(obj, "type")
	if !marked {
		// 不带类型标记的对象是字符串记号，值在 lit 里
		lit, has := tokenMember(obj, "lit")
		if !has {
			return nil, errors.New("值是一个对象，既没有类型标记也没有 lit")
		}
		text, isText := lit.(string)
		if !isText {
			return nil, fmt.Errorf("lit 是%s，不是字符串", jsonKind(lit))
		}
		return text, nil
	}
	kind, ok := marker.(float64)
	if !ok || kind != math.Trunc(kind) {
		return nil, fmt.Errorf("类型标记是 %s，不是整数", jsonKind(marker))
	}
	value, _ := tokenMember(obj, tokenField(int(kind)))
	switch int(kind) {
	case tokString, tokExpression:
		text, isText := value.(string)
		// 字符串记号没有 lit 时当作空串（同官方客户端读到 null 的情形）；表达式记号的原文不是字符串时读不出来。
		if kind == tokExpression && !isText {
			return nil, fmt.Errorf("记号的值是%s，不是表达式原文", jsonKind(value))
		}
		return text, nil
	case tokBoolean, tokNumber:
		switch value.(type) {
		case bool, float64, nil:
			return value, nil
		}
		return nil, fmt.Errorf("记号的值是%s，不是数字或布尔", jsonKind(value))
	case tokNull:
		return nil, nil
	case tokMapping:
		return nil, errors.New("值是一个对象")
	case tokSequence:
		return nil, errors.New("值是一个数组")
	case tokInsert:
		return nil, errors.New("值是一个插入表达式")
	}
	return nil, fmt.Errorf("类型标记 %d 不认识", int(kind))
}

// tokenField 是各类记号放值的那个键。
func tokenField(kind int) string {
	switch kind {
	case tokString:
		return "lit"
	case tokExpression:
		return "expr"
	case tokInsert:
		return "directive"
	case tokBoolean:
		return "bool"
	case tokNumber:
		return "num"
	case tokSequence:
		return "seq"
	case tokMapping:
		return "map"
	}
	return ""
}

// tokenMember 按名字取对象里的一项，不分大小写（官方客户端读消息时不分大小写）。
func tokenMember(obj map[string]any, name string) (any, bool) {
	if v, ok := obj[name]; ok {
		return v, true
	}
	for k, v := range obj {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return nil, false
}

// jsonKind 是一个 JSON 值在报错里叫什么（只写类型，不写值）。
func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "布尔"
	case float64:
		return "数字"
	case string:
		return "字符串"
	case []any:
		return "数组"
	}
	return "对象"
}

// mappingPair 是映射记号里的一对。
type mappingPair struct {
	key   string
	value any
}

// mappingPairs 把一个映射读成键值对：带类型标记的映射记号，或者直接写键值的对象（回放与测试里的写法）。
// 只差大小写的键值对算重复，后面的为准（同官方客户端的映射：键不分大小写、不重复）。
func mappingPairs(v any) ([]mappingPair, error) {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("值是%s，不是对象", jsonKind(v))
	}
	marker, marked := tokenMember(obj, "type")
	if !marked {
		out := make([]mappingPair, 0, len(obj))
		for k, item := range obj {
			out = append(out, mappingPair{key: k, value: item})
		}
		return out, nil
	}
	kind, ok := marker.(float64)
	if !ok || kind != tokMapping {
		return nil, fmt.Errorf("类型标记是%s，不是映射", jsonKind(marker))
	}
	items, _ := tokenMember(obj, "map")
	if items == nil {
		return nil, nil
	}
	list, ok := items.([]any)
	if !ok {
		return nil, fmt.Errorf("map 是%s，不是数组", jsonKind(items))
	}
	out := make([]mappingPair, 0, len(list))
	for _, item := range list {
		pair, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("map 里的一项是%s，不是键值对", jsonKind(item))
		}
		rawKey, hasKey := tokenMember(pair, "key")
		value, hasValue := tokenMember(pair, "value")
		if !hasKey || !hasValue {
			return nil, errors.New("键值对里缺少 Key 或 Value")
		}
		key, err := tokenText(rawKey)
		if err != nil {
			return nil, fmt.Errorf("键的记号读不出来—— %v", err)
		}
		replaced := false
		for i := range out {
			if strings.EqualFold(out[i].key, key) {
				out[i] = mappingPair{key: key, value: value}
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, mappingPair{key: key, value: value})
		}
	}
	return out, nil
}

// isNullToken 判断这个值是不是没有内容——JSON 的 null，或者带类型标记的 null 记号。
func isNullToken(v any) bool {
	if v == nil {
		return true
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return false
	}
	marker, marked := tokenMember(obj, "type")
	kind, isNumber := marker.(float64)
	return marked && isNumber && kind == tokNull
}

// tokenValue 是一个只要它原来的值的记号（continueOnError、timeoutInMinutes）：解码之后是它的标量（字符串、数字、布尔；
// 没有就是 nil）。字符串是表达式原文（执行器把这两个位置上的字符串直接当表达式求，不带 ${{ }}）。
type tokenValue struct {
	value any
}

func (t *tokenValue) UnmarshalJSON(b []byte) error {
	var raw any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	value, err := tokenScalar(raw)
	if err != nil {
		return err
	}
	t.value = value
	return nil
}

// Value 是解码之后的值：字符串、数字、布尔，或者 nil。
func (t tokenValue) Value() any { return t.value }

// templateValue 是一个交给执行器按模板求值的记号（步骤的展示名）：解码之后是文字——字符串记号是原文，
// 表达式记号是 ${{ 表达式 }}，其余标量记号是文字；没有内容时是空串。
type templateValue struct {
	text string
}

func (t *templateValue) UnmarshalJSON(b []byte) error {
	var raw any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if isNullToken(raw) {
		t.text = ""
		return nil
	}
	text, err := tokenText(raw)
	if err != nil {
		return err
	}
	t.text = text
	return nil
}

// Value 是交给执行器的文字；没有内容时是 nil。
func (t templateValue) Value() any {
	if t.text == "" {
		return nil
	}
	return t.text
}
